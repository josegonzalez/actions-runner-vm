// Package server implements the main arvm server.
package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/lxc"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/notify"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	runnerversion "github.com/josegonzalez/actions-runner-vm/internal/runner/version"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// cleanupInterval is how often data older than its retention is deleted.
const cleanupInterval = time.Hour

// Server is the main arvm server.
type Server struct {
	cfg        *config.Config
	log        *logging.Logger
	store      *store.Store
	backends   backends
	poolMgr    *pool.Manager
	runnerMgr  runnerManager
	dispatcher *dispatcher.Dispatcher
	// listeners has one for each configured provider
	listeners []jobListener
	apiServer httpServer
	// watchRunnerVersion warns before GitHub stops accepting the Actions runner,
	// until ctx is done. It is nil without a github section.
	watchRunnerVersion func(ctx context.Context)
	// watchRateLimits is like it, and keeps the metrics of GitHub's rate limits up to
	// date.
	watchRateLimits func(ctx context.Context)
	// reload is nil if the configuration cannot be reloaded
	reload *reloadFile
	// retention is set by a reload, and replaces that of cfg
	retention atomic.Pointer[config.LoggingConfig]
	refill    *refill
	// answers has the providers that are asked for jobs
	answers []answers
	// serverID marks the instances of this server. It is empty if there is none
	serverID string
	// leftoverBackends returns the backends that are searched for leftover instances. If
	// it is nil, there is no search
	leftoverBackends func() map[string]types.Backend
}

// refill makes the listeners look for missing runners when a runner is deleted, while
// global.fast_refill is on.
type refill struct {
	on    atomic.Bool
	wakes []func() // One for each listener. Set before the runner manager is used
}

func (r *refill) freed() {
	if !r.on.Load() {
		return
	}
	// Not always GitHub first, which could then get most of the free places
	for _, i := range rand.Perm(len(r.wakes)) {
		r.wakes[i]()
	}
}

// backends is the part of backend.Coordinator that the server controls.
type backends interface {
	Initialize(ctx context.Context) error
	Retry(ctx context.Context, prepare func(ctx context.Context, name string))
	Maintain(ctx context.Context)
	ReadDisks(ctx context.Context)
	WatchDisks(ctx context.Context)
}

// runnerManager is the part of runner.Manager that the server controls.
type runnerManager interface {
	Start(ctx context.Context) error
	RemoveMoved(ctx context.Context)
	CleanUpBackend(ctx context.Context, name string)
	Stop()
}

// jobListener is the part of github.Listener and gitea.Listener that the server
// controls.
type jobListener interface {
	Start(ctx context.Context) error
	Stop()
}

// httpServer is the part of api.Server that the server controls.
type httpServer interface {
	Handler() http.Handler
	Listen() (net.Listener, error)
	Serve(l net.Listener) error
	Shutdown(ctx context.Context) error
}

// New creates a new Server instance. It returns store.ErrLocked if another
// server uses the same database. Run releases the database. Without a mode from
// backend.ResolveAuthMode in cfg, all requests to the API need a token.
func New(cfg *config.Config, log *logging.Logger) (*Server, error) {
	// Initialize SQLite store, unless another server uses it
	s, err := store.NewLocked(cfg.Database.Path, log.WithComponent("store"))
	if errors.Is(err, store.ErrLocked) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("failed to initialize store: %w", err)
	}

	srv, err := newWithStore(cfg, s, log)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return srv, nil
}

// runnerOptions returns what the runner manager takes from the configuration and from
// GitHub. The client is nil without a github section.
func runnerOptions(cfg *config.Config, ghClient *github.Client) runner.Options {
	actions, _ := config.ParseCachedActions(cfg.Global.CachedActions) // Validate checked them
	options := runner.Options{
		RunnerVersion:        cfg.Global.RunnerVersion,
		GiteaRunnerVersion:   cfg.Gitea.RunnerVersion,
		DataDir:              cfg.Global.DataDir,
		CachedActions:        actions,
		JobLogDetails:        cfg.Global.JobLogDetails,
		ProvisionConcurrency: cfg.Global.DispatchConcurrency,
	}
	if ghClient != nil {
		options.RunnerChecksums = ghClient.RunnerChecksums
	}
	return options
}

// newWithStore creates the parts of a server that uses s.
func newWithStore(cfg *config.Config, s *store.Store, log *logging.Logger) (*Server, error) {
	if err := checkGitHubServer(cfg.GitHub, s); err != nil {
		return nil, err
	}
	if err := checkFiles(cfg.Backends, cfg.Pools); err != nil {
		return nil, err
	}

	id, err := serverID(s, cfg.Database.Path, log)
	if err != nil {
		return nil, err
	}

	m := metrics.New()

	// Initialize backend coordinator
	coord, err := backend.NewCoordinator(cfg.Backends, m, log.WithComponent("backend"))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize backends: %w", err)
	}

	coord.WarnIgnoredSettings(cfg.Pools)

	// Initialize the clients of the configured providers. The interfaces in providers
	// stay nil for the others
	var providers runner.Providers
	var ghClient *github.Client
	if cfg.GitHub.Configured() {
		ghClient, err = github.NewClient(cfg.GitHub, m, log.WithComponent("github"))
		if err != nil {
			return nil, fmt.Errorf("failed to initialize GitHub client: %w", err)
		}
		providers.GitHub = ghClient
	}
	var giteaClient *gitea.Client
	if cfg.Gitea.Configured() {
		giteaClient, err = gitea.NewClient(cfg.Gitea, m)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Gitea client: %w", err)
		}
		providers.Gitea = giteaClient
	}

	for _, p := range cfg.Pools {
		if !p.Ephemeral {
			log.Warn().Str("pool", p.Name).Msg("Runners are always deleted after one job, set ephemeral: true to silence this warning")
		}
	}

	warnKeepFailed(log, cfg)
	if text := cfg.Notifications.Warning(); text != "" {
		log.Warn().Msg(text)
	}

	// Initialize pool manager
	poolMgr := pool.NewManager(cfg.Pools, s, log.WithComponent("pool"))
	poolMgr.WatchBackends(coord.Available)
	poolMgr.WatchDisks(coord.LowOnDisk)

	baseMaxAges, err := baseMaxAges(cfg.Backends)
	if err != nil {
		return nil, err
	}

	lastOld, err := lastOldJob(cfg.GitHub, s)
	if err != nil {
		return nil, err
	}

	fast := &refill{}
	fast.on.Store(cfg.Global.RefillsFast())

	// Initialize runner manager
	options := runnerOptions(cfg, ghClient)
	options.LastOldJob, options.BaseMaxAges, options.Metrics = lastOld, baseMaxAges, m
	options.OnFreed = fast.freed
	options.ServerID = id
	runnerMgr := runner.NewManager(s, coord, providers, poolMgr, options, log.WithComponent("runner"))

	// Initialize job dispatcher
	disp := dispatcher.New(
		cfg.Global.MaxConcurrentRunners,
		runnerMgr,
		poolMgr,
		log.WithComponent("dispatcher"),
	)

	apiServer := api.NewServer(cfg.API, s, runnerMgr, poolMgr, disp, m, log.WithComponent("api"))

	// Initialize the listeners
	var listeners []jobListener
	var watchRunnerVersion, watchRateLimits func(ctx context.Context)
	var asked []answers
	if ghClient != nil {
		listener := github.NewListener(ghClient, cfg.GitHub.ScaleSetPrefix, poolMgr.GroupsOf(config.ProviderGitHub), disp, runnerMgr, log.WithComponent("listener"))
		listeners = append(listeners, listener)
		fast.wakes = append(fast.wakes, listener.Wake)
		apiServer.WatchGitHub(listener.LastResponse)
		asked = append(asked, answers{config.ProviderGitHub, "GitHub", listener.LastResponse, problemAfter})

		installed := cmp.Or(cfg.Global.RunnerVersion, runnerversion.Default)
		watchRunnerVersion = func(ctx context.Context) { ghClient.WatchRunnerVersion(ctx, installed) }
		watchRateLimits = ghClient.WatchRateLimits
	}
	if giteaClient != nil {
		interval, err := cfg.Gitea.Interval()
		if err != nil {
			return nil, fmt.Errorf("invalid gitea.poll_interval: %w", err)
		}
		// Also without a pool, since runners can be left from before
		listener := gitea.NewListener(giteaClient, interval, poolMgr, s, disp, runnerMgr, log.WithComponent("gitea"))
		listeners = append(listeners, listener)
		fast.wakes = append(fast.wakes, listener.Wake)
		if len(poolMgr.GroupsOf(config.ProviderGitea)) > 0 {
			apiServer.WatchGitea(listener.LastResponse, interval)
			last := func() (time.Time, bool) { return listener.LastResponse(), true }
			asked = append(asked, answers{config.ProviderGitea, "Gitea", last, problemAfter + interval})
		}
	}

	runURL, err := runURLs(cfg.GitHub, lastOld)
	if err != nil {
		return nil, err
	}
	apiServer.LinkRuns(runURL)

	return &Server{
		cfg:        cfg,
		log:        log,
		store:      s,
		backends:   coord,
		poolMgr:    poolMgr,
		runnerMgr:  runnerMgr,
		dispatcher: disp,
		listeners:  listeners,
		apiServer:  apiServer,
		answers:    asked,
		refill:     fast,
		serverID:   id,

		leftoverBackends:   func() map[string]types.Backend { return workingBackends(coord) },
		watchRunnerVersion: watchRunnerVersion,
		watchRateLimits:    watchRateLimits,
	}, nil
}

// baseMaxAges returns the backends whose runners are clones, and the age after
// which their bases are rebuilt.
func baseMaxAges(backends []config.BackendConfig) (map[string]time.Duration, error) {
	ages := make(map[string]time.Duration)
	for _, b := range backends {
		if !b.Clone.Enabled {
			continue
		}
		age, err := b.Clone.MaxAge()
		if err != nil {
			return nil, fmt.Errorf("backend %s has an invalid clone.base_max_age: %w", b.Name, err)
		}
		ages[b.Name] = age
	}
	return ages, nil
}

// changingServerDocs explains how to change github.api_url.
const changingServerDocs = "https://github.com/josegonzalez/actions-runner-vm/blob/main/docs/configuration.md#changing-the-server"

// checkGitHubServer returns an error if the runners in s belong to another GitHub
// server than the configured one. The new server would not know them, so arvm
// would delete them during their jobs. It does not change the stored server, since
// the start can still fail, and the old address must work then.
func checkGitHubServer(cfg config.GitHubConfig, s *store.Store) error {
	if !cfg.Configured() {
		return nil // Its runners are kept as they are
	}
	server, err := cfg.Server()
	if err != nil {
		return err
	}
	stored, found, err := s.GetSetting(store.SettingGitHubServer)
	if err != nil {
		return fmt.Errorf("failed to read the GitHub server from the database: %w", err)
	}
	if found && stored != server {
		count, err := s.CountRunnersOf(config.ProviderGitHub)
		if err != nil {
			return fmt.Errorf("failed to count the runners of %s: %w", stored, err)
		}
		if count > 0 {
			runners, gone := fmt.Sprintf("%d runners still belong", count), "they are gone"
			if count == 1 {
				runners, gone = "1 runner still belongs", "it is gone"
			}
			return ChangedServerError(fmt.Sprintf("github.api_url changed from %s to %s, but %s to %s. Start arvm with the old address, run arvmctl pause --wait until %s, and run arvmctl resume after the change, see %s",
				stored, server, runners, stored, gone, changingServerDocs))
		}
	}
	return nil
}

// saveGitHubServer saves the configured GitHub server, unless it is stored
// already. This must happen before runners are created or checked. Without a github
// section, the stored server stays, since the runners in the database still belong to
// it.
func saveGitHubServer(cfg config.GitHubConfig, s *store.Store) error {
	if !cfg.Configured() {
		return nil
	}
	server, err := cfg.Server()
	if err != nil {
		return err
	}
	stored, found, err := s.GetSetting(store.SettingGitHubServer)
	if err != nil {
		return fmt.Errorf("failed to read the GitHub server from the database: %w", err)
	}
	if found && stored == server {
		return nil
	}
	settings := map[string]string{store.SettingGitHubServer: server}
	if found {
		last, err := lastOldJob(cfg, s)
		if err != nil {
			return err
		}
		settings[settingLastOldJob] = strconv.FormatInt(last, 10)
		if err := s.EndOldJobs(config.ProviderGitHub); err != nil {
			return fmt.Errorf("failed to update the jobs of %s: %w", stored, err)
		}
	}
	if err := s.SetSettings(settings); err != nil {
		return fmt.Errorf("failed to save the GitHub server in the database: %w", err)
	}
	return nil
}

// checkFiles returns an error if the user data file, the setup script or a hook of a pool
// cannot be used. Otherwise every runner of the pool would fail.
func checkFiles(backends []config.BackendConfig, pools []config.PoolConfig) error {
	for _, p := range pools {
		err := runner.CheckUserData(p.Instance.UserData)
		if err == nil && usesLXC(backends, p.Backend) {
			_, err = lxc.LaunchConfig(types.InstanceSpec{UserData: p.Instance.UserData})
		}
		if err != nil {
			return hide.FileError("instance.user_data of pool "+p.Name, p.Instance.UserData, err)
		}
		if _, err := runner.ReadSetupScript(p.Instance.SetupScript); err != nil {
			return hide.FileError("instance.setup_script of pool "+p.Name, p.Instance.SetupScript, err)
		}
		for setting, path := range map[string]string{"job_started_hook": p.Instance.JobStartedHook, "job_completed_hook": p.Instance.JobCompletedHook} {
			if path == "" {
				continue
			}
			if _, err := runner.ReadJobHook(path); err != nil {
				return hide.FileError("instance."+setting+" of pool "+p.Name, path, err)
			}
		}
	}
	return nil
}

// usesLXC reports whether a backend is Incus or LXD, which limit the user data.
func usesLXC(backends []config.BackendConfig, name string) bool {
	return slices.ContainsFunc(backends, func(b config.BackendConfig) bool {
		switch types.BackendType(b.Type) {
		case types.BackendIncusVM, types.BackendIncusContainer, types.BackendLXD:
			return b.Name == name
		case types.BackendDocker, types.BackendFirecracker, types.BackendOrbstack:
		}
		return false
	})
}

// Run starts the server and blocks until context is cancelled. When it returns,
// everything has stopped and the database is released.
func (s *Server) Run(ctx context.Context) error {
	// The other deferred calls come first, since nothing may use the store or
	// change instances once another server can have the database
	defer s.shutdown()

	s.log.Info().Msg("Initializing server components")

	// Open the port before anything is changed, in case it is in use
	l, err := s.apiServer.Listen()
	if err != nil {
		return fmt.Errorf("API server error: %w", err)
	}

	// An error must cancel runners that are being set up, like a signal does
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Instances from before a restart may still run, so this does not wait for
	// the backends to be initialized
	stopMaintain := startBackground(ctx, s.backends.Maintain)
	defer stopMaintain()

	// Pools whose backend has too little free disk space get no runners, also not the
	// first ones
	s.backends.ReadDisks(ctx)
	stopDisks := startBackground(ctx, s.backends.WatchDisks)
	defer stopDisks()

	if err := s.start(ctx); err != nil {
		l.Close()
		return err
	}

	// Try again to initialize the backends that do not work
	stopRetry := startBackground(ctx, func(ctx context.Context) { s.backends.Retry(ctx, s.runnerMgr.CleanUpBackend) })
	defer stopRetry()

	// Delete old data
	stopCleanup := s.startCleanup(ctx, cleanupInterval)
	defer stopCleanup()

	for _, watch := range []func(context.Context){s.watchRunnerVersion, s.watchRateLimits, s.watchProblems, s.warnLeftovers} {
		if watch != nil {
			stopWatch := startBackground(ctx, watch)
			defer stopWatch()
		}
	}

	if s.reload != nil {
		stopReload := startBackground(ctx, s.watchReloads)
		defer stopReload()
	}

	// Start API server in goroutine
	apiErrCh := make(chan error, 1)
	go func() {
		apiErrCh <- s.apiServer.Serve(l)
	}()

	s.log.Info().Str("listen", s.cfg.API.Listen).Msg("Server started")

	// Wait for shutdown or error
	select {
	case <-ctx.Done():
		s.log.Info().Msg("Shutting down server")
	case err := <-apiErrCh:
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("API server error: %w", err)
		}
	}
	return nil
}

// start starts everything but the API.
func (s *Server) start(ctx context.Context) error {
	// Initialize backends
	if err := s.backends.Initialize(ctx); err != nil {
		return fmt.Errorf("failed to initialize backends: %w", err)
	}

	// Start pool manager
	if err := s.poolMgr.Start(ctx); err != nil {
		return fmt.Errorf("failed to start pool manager: %w", err)
	}

	// The existing runners belong to this server from now on
	if err := saveGitHubServer(s.cfg.GitHub, s.store); err != nil {
		return err
	}

	// Start runner manager
	if err := s.runnerMgr.Start(ctx); err != nil {
		return fmt.Errorf("failed to start runner manager: %w", err)
	}

	// Make room for the runners of pools that now have another provider
	s.runnerMgr.RemoveMoved(ctx)

	// Start listening for jobs
	for _, l := range s.listeners {
		if err := l.Start(ctx); err != nil {
			return fmt.Errorf("failed to start listening for jobs: %w", err)
		}
	}
	return nil
}

// startBackground runs work in the background. The returned function cancels its
// context and waits for it to end.
func startBackground(ctx context.Context, work func(ctx context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)

	done := make(chan struct{})
	go func() {
		defer close(done)
		work(ctx)
	}()

	return func() {
		cancel()
		<-done
	}
}

// warnKeepFailed logs where kept machines can take all places.
func warnKeepFailed(log *logging.Logger, cfg *config.Config) {
	for _, text := range cfg.KeepFailedWarnings() {
		log.Warn().Str("reason", text).Msg("Kept machines can leave no room for jobs")
	}
}

// watchProblems sends messages about problems to the webhook, if there is one.
func (s *Server) watchProblems(ctx context.Context) {
	address := s.cfg.Notifications.WebhookURL
	if address == "" {
		if err := notify.Forget(s.store); err != nil {
			s.log.Error().Err(err).Msg("Failed to delete which problems were reported")
		}
		return
	}
	started := time.Now()
	statuses := func(now time.Time) []notify.Status { return s.problems(started, now) }
	notify.New(address, statuses, s.store, s.log.WithComponent("notify")).Run(ctx)
}

// startCleanup deletes data older than its retention in the background, now and
// after every interval. The returned function stops this and waits for it to
// end. It can be called more than once.
func (s *Server) startCleanup(ctx context.Context, interval time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			retention := &s.cfg.Logging
			if reloaded := s.retention.Load(); reloaded != nil {
				retention = reloaded
			}
			err := s.store.CleanupOldData(ctx, retention.RunnerLogs.RetentionDays, retention.JobHistory.RetentionDays)
			if err != nil && ctx.Err() == nil {
				s.log.Error().Err(err).Msg("Failed to delete old data")
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	return func() {
		cancel()
		wg.Wait()
	}
}

// shutdown stops all parts, also if only some of them were started.
func (s *Server) shutdown() {
	s.log.Info().Msg("Starting graceful shutdown")

	// Stop accepting new jobs
	for _, l := range s.listeners {
		l.Stop()
	}

	// Stop runner manager. This can take a while, since it deletes the machines
	// of canceled builds.
	s.runnerMgr.Stop()

	// Stop pool manager
	s.poolMgr.Stop()

	// Shutdown API server
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.apiServer.Shutdown(ctx); err != nil {
		s.log.Error().Err(err).Msg("Error shutting down API server")
	}

	// Close store, which also lets another server use the database
	if err := s.store.Close(); err != nil {
		s.log.Error().Err(err).Msg("Error closing store")
	}

	s.log.Info().Msg("Shutdown complete")
}

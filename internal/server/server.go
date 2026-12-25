// Package server implements the main arvm server.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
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
	listener   *github.Listener
	apiServer  httpServer
}

// backends is the part of backend.Coordinator that the server controls.
type backends interface {
	Initialize(ctx context.Context) error
	Maintain(ctx context.Context)
}

// runnerManager is the part of runner.Manager that the server controls.
type runnerManager interface {
	Start(ctx context.Context) error
	Stop()
}

// httpServer is the part of api.Server that the server controls.
type httpServer interface {
	Handler() http.Handler
	ListenAndServe() error
	Shutdown(ctx context.Context) error
}

// New creates a new Server instance.
func New(cfg *config.Config, log *logging.Logger) (*Server, error) {
	if cfg.Gitea.Configured() {
		return nil, errors.New("the configuration has a gitea section, but this version of arvm cannot run Gitea pools yet")
	}

	// Initialize SQLite store
	s, err := store.New(cfg.Database.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize store: %w", err)
	}

	if err := checkUserData(cfg.Pools); err != nil {
		return nil, err
	}

	m := metrics.New()

	// Initialize backend coordinator
	coord, err := backend.NewCoordinator(cfg.Backends, m, log.WithComponent("backend"))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize backends: %w", err)
	}

	coord.WarnIgnoredSettings(cfg.Pools)

	// Initialize GitHub client
	ghClient, err := github.NewClient(cfg.GitHub, m, log.WithComponent("github"))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize GitHub client: %w", err)
	}

	for _, p := range cfg.Pools {
		if !p.Ephemeral {
			log.Warn().Str("pool", p.Name).Msg("Runners are always deleted after one job, set ephemeral: true to silence this warning")
		}
	}

	// Initialize pool manager
	poolMgr := pool.NewManager(cfg.Pools, s, log.WithComponent("pool"))

	baseMaxAges, err := baseMaxAges(cfg.Backends)
	if err != nil {
		return nil, err
	}

	// Initialize runner manager
	runnerMgr := runner.NewManager(s, coord, ghClient, poolMgr, runner.Options{
		RunnerVersion:        cfg.Global.RunnerVersion,
		ProvisionConcurrency: cfg.Global.DispatchConcurrency,
		BaseMaxAges:          baseMaxAges,
		Metrics:              m,
	}, log.WithComponent("runner"))

	// Initialize job dispatcher
	disp := dispatcher.New(
		cfg.Global.MaxConcurrentRunners,
		runnerMgr,
		poolMgr,
		log.WithComponent("dispatcher"),
	)

	// Initialize GitHub listener
	listener := github.NewListener(ghClient, cfg.GitHub.ScaleSetPrefix, poolMgr.Groups(), disp, runnerMgr, log.WithComponent("listener"))

	// Initialize API server
	apiServer := api.NewServer(cfg.API, s, runnerMgr, poolMgr, disp, m, log.WithComponent("api"))

	return &Server{
		cfg:        cfg,
		log:        log,
		store:      s,
		backends:   coord,
		poolMgr:    poolMgr,
		runnerMgr:  runnerMgr,
		dispatcher: disp,
		listener:   listener,
		apiServer:  apiServer,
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

// checkUserData returns an error if the user data file of a pool cannot be
// read. Otherwise every runner of the pool would fail.
func checkUserData(pools []config.PoolConfig) error {
	for _, p := range pools {
		if p.Instance.UserData == "" {
			continue
		}
		if _, err := os.ReadFile(p.Instance.UserData); err != nil {
			return fmt.Errorf("failed to read instance.user_data of pool %s: %w", p.Name, err)
		}
	}
	return nil
}

// Run starts the server and blocks until context is cancelled.
func (s *Server) Run(ctx context.Context) error {
	s.log.Info().Msg("Initializing server components")

	// Instances from before a restart may still run, so this does not wait for
	// the backends to be initialized
	stopMaintain := s.startMaintain(ctx)
	defer stopMaintain()

	// Initialize backends
	if err := s.backends.Initialize(ctx); err != nil {
		return fmt.Errorf("failed to initialize backends: %w", err)
	}

	// Start pool manager
	if err := s.poolMgr.Start(ctx); err != nil {
		return fmt.Errorf("failed to start pool manager: %w", err)
	}

	// Start runner manager
	if err := s.runnerMgr.Start(ctx); err != nil {
		return fmt.Errorf("failed to start runner manager: %w", err)
	}

	// Start listening for jobs (long-poll)
	if err := s.listener.Start(ctx); err != nil {
		return fmt.Errorf("failed to start GitHub listener: %w", err)
	}

	// Delete old data
	stopCleanup := s.startCleanup(ctx, cleanupInterval)
	defer stopCleanup()

	// Start API server in goroutine
	apiErrCh := make(chan error, 1)
	go func() {
		apiErrCh <- s.apiServer.ListenAndServe()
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

	// Graceful shutdown. The cleanup must end before the store is closed.
	stopCleanup()
	return s.shutdown()
}

// startMaintain does the background work of the backends. The returned function
// stops this and waits for it to end.
func (s *Server) startMaintain(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.backends.Maintain(ctx)
	}()

	return func() {
		cancel()
		<-done
	}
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
			err := s.store.CleanupOldData(ctx, s.cfg.Logging.RunnerLogs.RetentionDays, s.cfg.Logging.JobHistory.RetentionDays)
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

func (s *Server) shutdown() error {
	s.log.Info().Msg("Starting graceful shutdown")

	// Stop accepting new jobs
	s.listener.Stop()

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

	// Close store
	if err := s.store.Close(); err != nil {
		s.log.Error().Err(err).Msg("Error closing store")
	}

	s.log.Info().Msg("Shutdown complete")
	return nil
}

// Package runner manages runner lifecycle.
package runner

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner/version"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// State represents the runner state.
type State string

const (
	StatePending      State = "pending"
	StateProvisioning State = "provisioning"
	StateRegistering  State = "registering"
	StateIdle         State = "idle"
	StateBusy         State = "busy"
	StateKept         State = "kept"
	StateDraining     State = "draining"
	StateTerminating  State = "terminating"
	StateCompleted    State = "completed"
	StateFailed       State = "failed"
)

// States lists the states that runners can be in. Draining and completed are
// not used.
var States = []State{
	StatePending, StateProvisioning, StateRegistering, StateIdle, StateBusy, StateKept, StateTerminating, StateFailed,
}

// Runner represents a runner instance.
type Runner struct {
	ID             string
	Name           string
	PoolID         string
	BackendType    string
	Provider       string
	InstanceID     string
	GitHubRunnerID int64 // ID that the provider gave the runner
	State          State
	CurrentJobID   int64
	ErrorMessage   string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	KeptUntil      time.Time // Zero unless the state is StateKept
}

// Backends looks up backends by name.
type Backends interface {
	// Get returns an error that wraps types.ErrBackendNotFound if the backend is
	// not in the configuration, or types.ErrBackendUnavailable if it does not work.
	Get(name string) (types.Backend, error)
	// Configured is like Get, but also returns a backend that does not work. It must
	// only be used for what does not ask the backend's host.
	Configured(name string) (types.Backend, error)
}

// Options configures a Manager.
type Options struct {
	// RunnerVersion is the Actions runner version to install.
	RunnerVersion string
	// GiteaRunnerVersion is the gitea-runner version to install.
	GiteaRunnerVersion string
	// RunnerChecksums returns the checksums of the builds of an Actions runner version,
	// see github.Client. If it is nil, downloads are not checked.
	RunnerChecksums func(ctx context.Context, version string) (map[string]string, error)
	// DataDir is where downloaded runners are kept. If it is empty, instances download them.
	DataDir string
	// CachedActions are downloaded into DataDir and copied into the instances of backends
	// on this host.
	CachedActions []config.CachedAction
	// JobLogDetails shows a runner's pool and image in the log of its job on GitHub.
	JobLogDetails bool
	// LastOldJob is the ID in the database of the last job of an earlier GitHub
	// server, whose IDs the present one can use again.
	LastOldJob int64
	// ProvisionConcurrency limits how many runners are provisioned at once.
	ProvisionConcurrency int
	// LogTimeout limits how long reading logs from an instance may take.
	LogTimeout time.Duration
	// FollowInterval is how often the logs of a runner are read while they are
	// followed.
	FollowInterval time.Duration
	// BaseMaxAges has the backends whose runners are clones of a prepared base,
	// and the age after which such a base is rebuilt.
	BaseMaxAges map[string]time.Duration
	// ServerID marks the instances of this server. If it is empty, they get no mark.
	ServerID string
	// Metrics records jobs and provisioning.
	Metrics *metrics.Metrics
	// OnFreed is called when a missing runner can be created earlier than at the next
	// check: a runner without a job is being deleted, or the instance of a runner is gone.
	// It is not called if the runner may have a job whose end was not reported. The
	// manager is locked, so it must not wait.
	OnFreed func()
}

// limits stop steps that hang, so they are generous. Time in which the host sleeps
// does not count, since Go's timers do not run then.
type limits struct {
	create  time.Duration // Creating an instance without cloning, until it is ready
	ready   time.Duration // Until a new instance is ready
	install time.Duration // From the first install script to the end of the start script
	setup   time.Duration // The setup script of a pool. Added to install, or to the build of a base
	connect time.Duration // From the end of the start script until the runner is connected
	remove  time.Duration // Each attempt to delete an instance
	// late is how long an instance may still appear after the command that creates
	// it was stopped at a limit. Its server can go on, such as with a download.
	late time.Duration
}

// Manager manages runner lifecycle. The store holds the state of runners, so
// that they can be managed after a restart.
type Manager struct {
	store    *store.Store
	backends Backends
	// ghClient and gitea are nil unless they are configured
	ghClient           GitHubClient
	gitea              *giteaProvider
	poolMgr            *pool.Manager
	metrics            *metrics.Metrics
	log                *logging.Logger
	runnerVersion      string
	giteaRunnerVersion string
	lookUpChecksums    func(ctx context.Context, version string) (map[string]string, error) // Can be nil
	checksums          checksums
	downloads          *downloads   // Nil if every instance downloads the runner
	actions            *actionCache // Nil if no actions are kept
	lastOldJob         int64
	serverID           string // Marks instances, may be empty
	jobLogDetails      bool
	onFreed            func()
	provisionSem       chan struct{}
	logTimeout         time.Duration
	followEvery        time.Duration
	deleteTimeout      time.Duration // Limits deletions that a shutdown does not cancel
	limits             limits
	// earlyDeleteInterval is the time between attempts to delete an instance whose
	// creation has not ended.
	earlyDeleteInterval time.Duration
	// requestTimeout limits each question about a runner to its provider.
	requestTimeout time.Duration
	// connectInterval is how often the provider is asked whether a new runner is
	// connected, and connectionRound limits a round of checks of idle runners.
	connectInterval time.Duration
	// drainInterval and drainDelay are those of drainLoop, except in tests
	drainInterval, drainDelay time.Duration
	connectionRound           time.Duration
	now                       func() time.Time
	bases                     *bases
	jitConfigs                sync.Map // func() []string by runner ID, with the secrets to keep out of logs
	stopCh                    chan struct{}
	wg                        sync.WaitGroup

	mu      sync.Mutex // serializes updates of runners and jobs in the store
	running bool
	stopped bool
	ctx     context.Context // For deletions. The context of Start once that was called
	// These have runners by ID, and deleteSlots limits deletions by backend.
	removals    map[string]*removal
	deletions   map[string]*deletion
	deleteSlots map[string]*deleteSlots
	creating    map[string]*creation // Instances that are being created
	mayAppear   map[string]time.Time // When the creation of an instance was stopped at a limit
	settingUp   map[string]bool      // True once the runner got a job
	interrupted map[string]bool      // Registered, but not ready when arvm stopped
	warned      map[string]time.Time // Last warning that the instance is kept
	offline     map[string]bool      // Idle, but not connected at the last check
	// notConnected is like offline, but for checkConnections.
	notConnected map[string]bool
	// returned is when a backend that did not work was usable again. checkNow starts a
	// round of checks then.
	returned   map[string]time.Time
	checkNow   chan struct{}
	endings    map[string]ending // Of runners that are being deleted
	stopping   map[string]bool   // Their job is being stopped at its time limit
	keptOutput map[string]bool   // Kept runners whose output is being saved
	// unknownSince is when a provider first did not know a busy runner whose result can
	// still arrive.
	unknownSince map[string]time.Time
	// jobsChecked is when the last poll began in which Gitea answered.
	jobsChecked time.Time
	// unanswered has the runners about whose job Gitea did not answer in that poll
	unanswered map[string]bool
	// lastAsked is the runner that checkConnections asked about last.
	lastAsked string
	// lastFailed has the runner whose request ended the last round of checks
	// early, by provider.
	lastFailed map[string]string
}

// NewManager creates a new runner manager.
func NewManager(
	s *store.Store,
	backends Backends,
	providers Providers,
	poolMgr *pool.Manager,
	opts Options,
	log *logging.Logger,
) *Manager {
	if opts.RunnerVersion == "" {
		opts.RunnerVersion = version.Default
	}
	if opts.GiteaRunnerVersion == "" {
		opts.GiteaRunnerVersion = version.Gitea
	}
	if opts.LogTimeout <= 0 {
		opts.LogTimeout = 10 * time.Second
	}
	if opts.FollowInterval <= 0 {
		opts.FollowInterval = 2 * time.Second
	}
	if opts.Metrics == nil {
		opts.Metrics = metrics.New()
	}
	for _, p := range poolMgr.Snapshot() {
		opts.Metrics.AddPool(p.Config.Name, p.Config.Backend)
	}
	for backend := range opts.BaseMaxAges {
		opts.Metrics.AddCloning(backend)
	}
	if opts.OnFreed == nil {
		opts.OnFreed = func() {}
	}
	m := &Manager{
		store:              s,
		backends:           backends,
		ghClient:           providers.GitHub,
		poolMgr:            poolMgr,
		metrics:            opts.Metrics,
		log:                log,
		runnerVersion:      opts.RunnerVersion,
		giteaRunnerVersion: opts.GiteaRunnerVersion,
		lookUpChecksums:    opts.RunnerChecksums,
		downloads:          newDownloads(opts.DataDir),
		actions:            newActionCache(opts.DataDir, opts.CachedActions),
		lastOldJob:         opts.LastOldJob,
		serverID:           opts.ServerID,
		jobLogDetails:      opts.JobLogDetails,
		onFreed:            opts.OnFreed,
		provisionSem:       make(chan struct{}, max(1, opts.ProvisionConcurrency)),
		logTimeout:         opts.LogTimeout,
		followEvery:        opts.FollowInterval,
		deleteTimeout:      30 * time.Second,
		limits: limits{
			create:  30 * time.Minute,
			ready:   5 * time.Minute,
			install: 30 * time.Minute,
			setup:   30 * time.Minute,
			connect: 2 * time.Minute,
			remove:  5 * time.Minute,
			late:    30 * time.Minute,
		},

		earlyDeleteInterval: 10 * time.Second,

		requestTimeout:  10 * time.Second,
		connectInterval: 5 * time.Second,
		drainInterval:   drainInterval,
		drainDelay:      drainDelay,
		connectionRound: 30 * time.Second,
		now:             time.Now,
		stopCh:          make(chan struct{}),
		ctx:             context.Background(),
		removals:        make(map[string]*removal),
		deletions:       make(map[string]*deletion),
		deleteSlots:     make(map[string]*deleteSlots),
		creating:        make(map[string]*creation),
		mayAppear:       make(map[string]time.Time),
		settingUp:       make(map[string]bool),
		lastFailed:      make(map[string]string),
		interrupted:     make(map[string]bool),
		warned:          make(map[string]time.Time),
		offline:         make(map[string]bool),
		notConnected:    make(map[string]bool),
		returned:        make(map[string]time.Time),
		checkNow:        make(chan struct{}, 1),
		endings:         make(map[string]ending),
		stopping:        make(map[string]bool),
		keptOutput:      make(map[string]bool),
		unknownSince:    make(map[string]time.Time),
	}
	if providers.Gitea != nil {
		m.gitea = newGiteaProvider(providers.Gitea, s, log)
	}
	m.bases = newBases(m, opts.BaseMaxAges)
	return m
}

// Start starts the runner manager. It deletes unneeded bases before it returns,
// so runners must only be created afterwards.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	// List these before new runners can be created
	interrupted, err := m.listInterrupted()
	if err != nil {
		return err
	}

	m.cleanDownloads()
	m.prepareActions()
	if len(m.bases.maxAges) > 0 {
		m.bases.cleanup(ctx)
	}

	m.running = true
	m.ctx = ctx
	for _, r := range interrupted {
		if r.GitHubRunnerID.Int64 != 0 {
			// It may have a job, so the first check asks its provider
			m.interrupted[r.ID] = true
			continue
		}
		m.log.Warn().Str("runner", r.ID).Str("state", r.State).Msg("Removing runner interrupted by a restart")
		if _, err := m.terminate(r, false); err != nil {
			m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
		}
	}
	m.wg.Add(3)
	go func() {
		defer m.wg.Done()
		m.check(ctx)
		m.cleanupLoop(ctx)
	}()
	go func() {
		defer m.wg.Done()
		m.drainLoop(ctx)
	}()
	go func() {
		defer m.wg.Done()
		m.jobTimeLoop(ctx)
	}()
	if m.actions != nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.actionLoop(ctx)
		}()
	}

	m.log.Info().Msg("Runner manager started")
	return nil
}

// CleanUpBackend deletes the unneeded bases of a backend that did not work when the
// manager was started. It also makes the deletions of its runners due, since those take
// places in its pools until their instances are gone. It must have returned before the backend gets new runners.
func (m *Manager) CleanUpBackend(ctx context.Context, name string) {
	if m.bases.enabled(name) {
		m.bases.cleanupOf(ctx, name)
	}
	m.mu.Lock()
	m.returned[name] = time.Now()
	m.mu.Unlock()
	select {
	case m.checkNow <- struct{}{}:
	default: // A round is due already
	}
}

// Stop stops the runner manager.
func (m *Manager) Stop() {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return
	}
	close(m.stopCh)
	m.running = false
	m.stopped = true
	m.mu.Unlock()

	m.wg.Wait()
	m.log.Info().Msg("Runner manager stopped")
}

func (m *Manager) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.check(ctx)
		case <-m.checkNow:
			m.check(ctx)
		}
	}
}

// listInterrupted returns runners whose provisioning did not finish before
// arvm stopped.
func (m *Manager) listInterrupted() ([]*store.Runner, error) {
	var interrupted []*store.Runner
	for _, state := range []State{StatePending, StateProvisioning, StateRegistering} {
		runners, err := m.store.ListRunners("", string(state))
		if err != nil {
			return nil, fmt.Errorf("failed to list %s runners: %w", state, err)
		}
		interrupted = append(interrupted, runners...)
	}
	return interrupted, nil
}

// CreateRunner records a new runner for the given pool and provisions it in the
// background. jit registers the runner once its instance is ready.
func (m *Manager) CreateRunner(ctx context.Context, poolName string, jit types.JITConfigurer) (string, error) {
	p := m.poolMgr.Get(poolName)
	if p == nil {
		return "", fmt.Errorf("pool not found: %s", poolName)
	}

	runnerID := uuid.New().String()
	runnerName := naming.RunnerName(poolName, runnerID)
	now := time.Now()
	created := m.bases.now()

	r := &store.Runner{
		ID:          runnerID,
		Name:        runnerName,
		PoolID:      poolName,
		BackendType: p.Config.Backend,
		Provider:    p.Config.Provider,
		State:       string(StatePending),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := m.store.CreateRunner(r); err != nil {
		return "", fmt.Errorf("failed to save runner: %w", err)
	}

	m.mu.Lock()
	if m.poolMgr.IsClosed(poolName) && !m.stopped {
		// It was closed a moment ago, and that change may not have seen the runner
		defer m.mu.Unlock()
		_, err := m.terminate(r, false)
		return runnerID, err
	}
	m.settingUp[runnerID] = false
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.settingUp, runnerID)
		}()

		select {
		case m.provisionSem <- struct{}{}:
		case <-ctx.Done():
			// The next start deletes the runner
			return
		}
		start := time.Now()
		err := m.provisionRunner(ctx, runnerID, runnerName, created, p.Config, jit)
		took := time.Since(start)
		<-m.provisionSem

		var works bool
		if err != nil {
			works = m.setupFailed(ctx, runnerID, err)
		} else {
			works = m.waitUntilConnected(ctx, runnerID)
		}
		if !works {
			return
		}
		m.metrics.RunnerProvisioned(poolName, p.Config.Backend, took)
		m.poolMgr.ProvisionSucceeded(poolName)
	}()

	return runnerID, nil
}

// setupFailed handles a runner whose setup ended with an error. If the runner was
// registered, it may have a job in spite of that, so its provider decides. It
// reports whether the setup worked anyway, because the runner is kept or got a
// job. Otherwise the runner failed or was deleted, or arvm stops.
func (m *Manager) setupFailed(ctx context.Context, id string, cause error) bool {
	message := cleanOutput(cause.Error(), m.secrets(id)...)
	if ctx.Err() != nil {
		m.log.Info().Str("error", shorten(message)).Str("runner", id).Msg("Setting up a runner was interrupted")
		return false
	}

	if m.failUnregistered(id, message) {
		return false
	}

	var kept *store.Runner // Failed, but may have a job
	idle := false
	registering := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
	_, err := m.removeUnlessBusy(ctx, id, true, registering, func(r *store.Runner, answer types.Removal, err error) {
		switch {
		case err != nil:
			m.fail(r, message)
			m.warnKept(r, err)
			kept = r
		case answer == types.RemovalDone:
			m.fail(r, message)
			m.startDeletion(r, true)
		default:
			m.keepIdle(r, answer)
			idle = true
		}
	})
	if kept != nil {
		m.saveConsole(ctx, kept)
		return false
	}
	if err != nil && ctx.Err() == nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to remove runner whose setup failed")
	}

	m.mu.Lock()
	works := idle || m.settingUp[id]
	m.mu.Unlock()
	if works {
		m.log.Warn().Str("error", shorten(message)).Str("runner", id).Msg("Setting up a runner failed after it was started")
	}
	return works
}

// failUnregistered marks a runner as failed and deletes its instance, unless it
// was registered or deleted. It reports whether it did.
func (m *Manager) failUnregistered(id, message string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
		return false
	}
	if r == nil {
		m.jitConfigs.Delete(id)
		return false
	}
	if r.State != string(StatePending) && r.State != string(StateProvisioning) {
		return false
	}
	m.fail(r, message)
	m.startDeletion(r, false)
	return true
}

// shorten cuts an error message that has the output of a script. It keeps the
// beginning, which has the reason, and the end of the output.
func shorten(message string) string {
	const start, end, cut = 1 << 10, 3 << 10, "\n(output was cut, see the runner's logs)\n"
	if len(message) <= start+len(cut)+end {
		return message
	}
	return strings.ToValidUTF8(message[:start], "") + cut + strings.ToValidUTF8(message[len(message)-end:], "")
}

// fail marks a runner as failed, delays the next runner of its pool, and records
// the reason so that it stays visible after the runner is cleaned up. The caller
// holds the mutex.
func (m *Manager) fail(r *store.Runner, message string) {
	m.addLog(r.ID, logLevelError, message)
	message = shorten(message)
	// It can have the output of an instance, so it is not the message of the entry
	m.log.Error().Str("error", message).Str("runner", r.ID).Msg("Failed to set up a runner")

	data, _ := json.Marshal(map[string]string{"error": message})
	if err := m.store.AddEvent("runner_failed", "runner", r.ID, string(data), "system"); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to record runner failure")
	}
	m.metrics.ProvisioningFailed(r.PoolID, r.BackendType)
	m.poolMgr.ProvisionFailed(r.PoolID, r.ID)

	r.State = string(StateFailed)
	r.ErrorMessage = sql.NullString{String: message, Valid: true}
	m.save(r)
}

// errRunnerDeleted means that a runner was deleted before it was ready.
var errRunnerDeleted = errors.New("runner was deleted while it was provisioned")

// checkProvisioning returns errRunnerDeleted unless a runner is still being
// provisioned.
func (m *Manager) checkProvisioning(id string) error {
	r, err := m.store.GetRunner(id)
	if err != nil {
		return fmt.Errorf("failed to load runner %s: %w", id, err)
	}
	if r == nil || r.State != string(StateProvisioning) {
		return errRunnerDeleted
	}
	return nil
}

// creation is an instance that is being created.
type creation struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // Closed when the instance was created, or that failed
}

// claimInstance saves the name of a runner's instance just before the instance
// is created, so that it is cleaned up even if that is interrupted. The creation
// must use the context that it returns, and end with instanceCreated. Until then,
// a deletion does not forget the instance. It returns errRunnerDeleted unless the
// runner is still being provisioned.
func (m *Manager) claimInstance(ctx context.Context, id, name string) (context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkProvisioning(id); err != nil {
		return nil, err
	}
	if err := m.updateLocked(id, func(r *store.Runner) bool {
		r.InstanceID = sql.NullString{String: name, Valid: true}
		return true
	}); err != nil {
		return nil, err
	}
	c := &creation{done: make(chan struct{})}
	c.ctx, c.cancel = context.WithCancel(ctx)
	m.creating[id] = c
	return c.ctx, nil
}

// instanceCreated ends the creation of a runner's instance, so that a deletion
// that waits for it goes on. That also deletes what a failed creation left. It
// returns the error of the creation, or errRunnerDeleted.
func (m *Manager) instanceCreated(id string, err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.creating[id]
	if err != nil && errors.Is(c.ctx.Err(), context.DeadlineExceeded) {
		m.mayAppear[id] = m.now()
	}
	c.cancel()
	close(c.done)
	delete(m.creating, id)
	if checkErr := m.checkProvisioning(id); checkErr != nil {
		return checkErr
	}
	return err
}

// limitError returns the error to report for a step that failed with err. The step
// ran with limited, which is ctx with a time limit. If it reached the limit, the
// error says so, since a command that was stopped does not. The log keeps err, which
// can say more about what took so long, but without secrets, which are needed if the
// runner may have been deleted since.
func (m *Manager) limitError(ctx, limited context.Context, limit time.Duration, id string, err error, secrets ...string) error {
	if err == nil || ctx.Err() != nil || !errors.Is(limited.Err(), context.DeadlineExceeded) {
		return err
	}
	m.log.Warn().Str("error", shorten(cleanOutput(err.Error(), append(m.secrets(id), secrets...)...))).Str("runner", id).Stringer("limit", limit).
		Msg("Stopped a step at its time limit")
	if errors.Is(err, context.DeadlineExceeded) {
		return types.TimeLimit(fmt.Errorf("took longer than %s", limit))
	}
	return types.TimeLimit(fmt.Errorf("took longer than %s: %w", limit, err))
}

// explainTimeLimit adds the limits of the speed that a pool has for its runners to an
// error about a time limit, since they can be the reason. Other errors stay as they are.
func explainTimeLimit(err error, b types.Backend, instance config.InstanceConfig) error {
	if !errors.Is(err, types.ErrTimeLimit) {
		return err
	}
	var set []string
	for _, s := range []struct {
		name  types.InstanceSetting
		value int
	}{
		{types.SettingDiskMBPerSecond, instance.DiskMBPerSecond},
		{types.SettingNetworkMbitPerSecond, instance.NetworkMbitPerSecond},
	} {
		if s.value > 0 && slices.Contains(b.InstanceSettings(), s.name) {
			set = append(set, fmt.Sprintf("%s: %d", s.name, s.value))
		}
	}
	if len(set) == 0 {
		return err
	}
	return fmt.Errorf("%w (the pool limits its runners with %s, which also slows down their setup)", err, strings.Join(set, " and "))
}

// instanceSpec returns the instance that a pool's runner needs.
func instanceSpec(name string, p config.PoolConfig) types.InstanceSpec {
	return types.InstanceSpec{
		Name:                 name,
		Image:                p.Instance.Image,
		Arch:                 p.Instance.Arch,
		CPUs:                 p.Instance.CPUs,
		MemoryMB:             p.Instance.MemoryMB,
		DiskGB:               p.Instance.DiskGB,
		DiskMBPerSecond:      p.Instance.DiskMBPerSecond,
		NetworkMbitPerSecond: p.Instance.NetworkMbitPerSecond,
		Network:              p.Instance.Network,
		Profiles:             p.Instance.Profiles,
		PidsLimit:            p.Instance.PidsLimit,
		ShmMB:                p.Instance.ShmMB,
		UserData:             p.Instance.UserData,
		SetupScript:          p.Instance.SetupScript,
		User:                 p.Instance.User,
		Nested:               p.Instance.Nested,

		DockerMirror: p.Instance.DockerMirror,
	}
}

// createInstance creates the instance of a runner and waits until it is ready.
func (m *Manager) createInstance(ctx context.Context, b types.Backend, id, name string, created time.Time, p config.PoolConfig) (*types.Instance, error) {
	spec := instanceSpec(name, p)
	spec.Server = m.serverID
	if m.bases.enabled(p.Backend) {
		instance, err := m.bases.create(ctx, b, p.Backend, id, created, baseSpec{spec, p.Provider})
		if err != nil {
			return nil, fmt.Errorf("failed to create instance: %w", err)
		}
		return instance, m.bases.waitForClone(ctx, b, instance.ID, p.Instance.Nested)
	}

	limited, cancel := context.WithTimeout(ctx, m.limits.create)
	defer cancel()
	creating, err := m.claimInstance(limited, id, name)
	if err != nil {
		return nil, err
	}
	instance, err := b.Create(creating, spec)
	if err = m.instanceCreated(id, err); err != nil {
		return nil, fmt.Errorf("failed to create instance: %w", m.limitError(ctx, limited, m.limits.create, id, err))
	}

	ready, cancelReady := context.WithTimeout(limited, m.limits.ready)
	defer cancelReady()
	if err := b.WaitForReady(ready, instance.ID, m.limits.ready); err != nil {
		err = m.limitError(limited, ready, m.limits.ready, id, err)
		return nil, fmt.Errorf("instance not ready: %w", m.limitError(ctx, limited, m.limits.create, id, err))
	}
	return instance, nil
}

// provisionRunner creates an instance and starts a runner in it.
func (m *Manager) provisionRunner(ctx context.Context, id, name string, created time.Time, p config.PoolConfig, jit types.JITConfigurer) (err error) {
	m.log.Info().Str("runner", id).Str("pool", p.Name).Msg("Provisioning runner")

	b, err := m.backends.Get(p.Backend)
	if err != nil {
		return err
	}
	defer func() { err = explainTimeLimit(err, b, p.Instance) }()

	deleted := false
	if err := m.update(id, func(r *store.Runner) bool {
		if r.State != string(StatePending) {
			deleted = true
			return false
		}
		r.State = string(StateProvisioning)
		return true
	}); err != nil {
		return err
	}
	if deleted {
		return errRunnerDeleted
	}

	instance, err := m.createInstance(ctx, b, id, name, created, p)
	if err != nil {
		return err
	}

	installLimit := m.limits.install
	if p.Instance.SetupScript != "" {
		installLimit += m.limits.setup
	}
	limited, cancel := context.WithTimeout(ctx, installLimit)
	defer cancel()
	limit := func(err error) error { return m.limitError(ctx, limited, installLimit, id, err) }
	sw := m.software(p.Provider)
	variables := jobVariables(p.Instance)
	if !m.bases.enabled(p.Backend) { // A clone has all of it from its base
		if err := m.prepareInstance(limited, b, instance.ID, id, sw, p.Instance, limit); err != nil {
			return err
		}
	} else if setsToolCache(p.Instance) { // Its base does not know the variables
		logOutput := func(output string) { m.addLog(id, logLevelSetup, output) }
		if err := m.giveToUser(limited, b, instance.ID, p.Instance.User, sw, variables, logOutput); err != nil {
			return limit(err)
		}
	}
	if err := m.copyJobHooks(limited, b, instance.ID, p.Instance); err != nil {
		return limit(err)
	}

	// Only GitHub's runner reads the file
	var info string
	if m.jobLogDetails && p.Provider != config.ProviderGitea {
		info = setupInfo(p.Name, b.Type(), p.Instance.Image)
	}
	actions := ""
	if m.copyActions(limited, b, instance.ID, id, p) {
		actions = actionsPath
	}
	m.saveDiskStart(ctx, b, id, instance.ID)

	// Register last, since GitHub expects the runner to connect soon after
	register := func(ctx context.Context) (*types.JITConfig, error) { return jit(ctx, name) }
	var jitConfig *types.JITConfig
	if p.Provider == config.ProviderGitea {
		// It limits itself. A registration that nobody waits for would stay in Gitea
		jitConfig, err = register(limited)
	} else {
		// The client can wait for another request without looking at the context
		jitConfig, err = bounded(limited, installLimit, register)
	}
	if err != nil {
		return fmt.Errorf("failed to register runner: %w", limit(err))
	}
	secrets := append([]string{jitConfig.Encoded}, jitConfig.Secrets...)
	m.jitConfigs.Store(id, func() []string { return secrets })
	err = m.saveRegistration(id, jitConfig.RunnerID)
	if p.Provider == config.ProviderGitea && err == nil && limited.Err() != nil {
		err = fmt.Errorf("failed to start runner: %w", limit(limited.Err()))
	}
	if err != nil {
		// Gitea never removes a runner that had no job, and GitHub only after a day
		m.discardRegistration(ctx, id, name, p.Provider, jitConfig.RunnerID)
		return err
	}

	args := startArgs(info, p.Instance.User, actions, b.Type())
	if err := m.startRunner(limited, b, instance.ID, sw, jitConfig.Encoded, variables, args...); err != nil {
		// Its output can contain the JIT config, which is forgotten if the runner
		// has been deleted since
		err = m.limitError(ctx, limited, installLimit, id, err, secrets...)
		cleaned := errors.New("failed to start runner: " + cleanOutput(err.Error(), secrets...))
		if errors.Is(err, types.ErrTimeLimit) {
			return types.TimeLimit(cleaned)
		}
		return cleaned
	}

	return nil
}

// prepareInstance installs a runner and what it needs in an instance that is not a
// clone, and runs the setup script of its pool. limit adds the time limit to an error.
func (m *Manager) prepareInstance(ctx context.Context, b types.Backend, instanceID, id string, sw software, cfg config.InstanceConfig, limit func(error) error) error {
	logOutput := func(output string) { m.addLog(id, logLevelSetup, output) }
	if err := m.installRunner(ctx, b, instanceID, sw, cfg.User, cfg.DockerMirror, cfg.Nested, false, logOutput); err != nil {
		return fmt.Errorf("failed to install runner: %w", limit(err))
	}
	// Docker may still be starting. Containers have waited for it already if their
	// image has Docker, and otherwise it may never start, as with Kata Containers.
	if cfg.Nested && b.Type() != types.BackendDocker {
		if err := m.bases.waitForDocker(ctx, b, instanceID); err != nil {
			return limit(err)
		}
	}
	script, err := ReadSetupScript(cfg.SetupScript)
	if err != nil {
		return fmt.Errorf("failed to read setup_script: %w", err)
	}
	if script != nil {
		if err := m.runSetupScript(ctx, b, instanceID, script, logOutput); err != nil {
			return limit(err)
		}
	}
	return limit(m.giveToUser(ctx, b, instanceID, cfg.User, sw, jobVariables(cfg), logOutput))
}

// saveRegistration saves the ID that a new runner has at its provider. It returns
// errRunnerDeleted if the runner was deleted meanwhile.
func (m *Manager) saveRegistration(id string, providerID int64) error {
	deleted := false
	if err := m.update(id, func(r *store.Runner) bool {
		r.GitHubRunnerID = sql.NullInt64{Int64: providerID, Valid: true}
		if r.State == string(StateProvisioning) {
			r.State = string(StateRegistering)
		}
		deleted = r.State != string(StateRegistering)
		return true
	}); err != nil {
		return err
	}
	if deleted {
		return errRunnerDeleted
	}
	return nil
}

// discardRegistration removes the registration of a runner that is not going to be
// started, also while arvm stops. It only logs errors. If the runner still has
// a record with its ID then, the registration is removed with that later.
func (m *Manager) discardRegistration(ctx context.Context, id, name, provider string, providerID int64) {
	p := m.provider(provider)
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.deleteTimeout)
	defer cancel()
	answer, err := p.Deregister(ctx, name, providerID)
	if err == nil && answer == types.RemovalHasJob {
		err = errHasJob
	}
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Str("name", name).Int64("provider_id", providerID).
			Msg("Failed to deregister a runner that was not started, so it may be left at " + providerTitle(provider))
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
	}
	if r == nil || r.GitHubRunnerID.Int64 != providerID {
		return
	}
	// It cannot have a job, so nobody has to ask
	r.GitHubRunnerID = sql.NullInt64{}
	if r.State == string(StateRegistering) {
		r.State = string(StateProvisioning)
	}
	m.save(r)
}

// dockerInstallScript installs Docker for nested containers when it is missing.
// It downloads the installer first, since a shell that reads nothing from a
// failed download succeeds.
const dockerInstallScript = `#!/bin/bash
set -e
if command -v docker >/dev/null 2>&1; then exit 0; fi
` + requireRootScript + `if [ -n "$1" ]; then require_root; fi
INSTALLER="$(mktemp)"
curl -fsSL -o "$INSTALLER" https://get.docker.com
sh "$INSTALLER"
rm -f "$INSTALLER"
`

// uncheckedLine is what installScript prints if it installs a download without a check.
const uncheckedLine = "The download of the Actions runner was not checked, since its checksum is not known"

// keepInputScript keeps the input of an install script for its download, so that no other
// command reads it.
const keepInputScript = `if [ "$5" = input ]; then exec 3<&0 </dev/null; fi
`

// installScript downloads the runner build matching the instance architecture.
// Its first argument is the runner version. It uses a runner that the image or base
// already has if it is complete and has exactly that version, and replaces any
// other one. If its second argument is "strict", it fails when the packages that
// the runner needs cannot be installed. Otherwise the image may have them, so only
// a runner that does not start is an error. Its third argument is the user that runs the
// jobs, in whose home the runner is. Without one, that is root. Its fourth argument has the
// checksum of each build as "x64:<checksum> arm64:<checksum>", and an empty one for a build
// whose checksum is not known. Without the argument, none is. The fifth one is askStep,
// inputStep or missing. Errors begin with their reason, and only the output that belongs
// to it is on stderr.
const installScript = `#!/bin/bash
set -e
` + keepInputScript + findUserScript + `RUNNER_VERSION="$1"
case "$(uname -m)" in
  x86_64) RUNNER_ARCH=x64 ;;
  aarch64|arm64) RUNNER_ARCH=arm64 ;;
  armv7l|armv6l) RUNNER_ARCH=arm ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
RUNNER_TARBALL="actions-runner-linux-${RUNNER_ARCH}-${RUNNER_VERSION}.tar.gz"
` + installDirScript + `if ! OUTPUT="$({ mkdir -p actions-runner && cd actions-runner; } 2>&1)"; then
  echo "could not create the directory $PWD/actions-runner: $OUTPUT" >&2
  exit 1
fi
cd actions-runner
# Images can set the variable, which adds the runner's log to the version. The shell
# must start the file itself, since env runs one for another architecture with sh
runner_version() { (unset ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT; ./bin/Runner.Listener --version); }
if [ -e bin/Runner.Listener ]; then
  for NODE in externals/*/bin/node; do [ ! -e "$NODE" ] || break; done
  if ! INSTALLED_VERSION="$(runner_version 2>/dev/null)"; then
    echo "Replacing an Actions runner that does not start with ${RUNNER_VERSION}"
  elif [ "$INSTALLED_VERSION" != "$RUNNER_VERSION" ]; then
    echo "Replacing Actions runner ${INSTALLED_VERSION} with ${RUNNER_VERSION}"
  elif [ ! -x run.sh ] || [ ! -f run-helper.sh.template ] || [ ! -x bin/Runner.Worker ] || [ ! -e "$NODE" ]; then
    echo "Replacing an incomplete Actions runner with ${RUNNER_VERSION}"
  else
    echo "Actions runner ${RUNNER_VERSION} is already installed"
    exit 0
  fi
fi
WANT_SHA256=
if [ -n "$4" ]; then
  case " $4 " in
    *" $RUNNER_ARCH:"*) ;;
    *) echo "GitHub has no build of Actions runner ${RUNNER_VERSION} for $(uname -m)" >&2; exit 1 ;;
  esac
  WANT_SHA256=" $4 "
  WANT_SHA256="${WANT_SHA256#*" $RUNNER_ARCH:"}"
  WANT_SHA256="${WANT_SHA256%% *}"
fi
if [ -n "$WANT_SHA256" ] && ! command -v sha256sum >/dev/null; then
  echo "sha256sum is missing in this image, and arvm checks the download of the Actions runner with it" >&2
  exit 1
fi
if [ "$5" = ask ]; then echo "download $RUNNER_ARCH"; exit 0; fi
RUNNER_URL="https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${RUNNER_TARBALL}"
trap 'rm -f "$RUNNER_TARBALL"' EXIT
rm -f "$RUNNER_TARBALL"
if [ "$5" = input ]; then
  cat <&3 >"$RUNNER_TARBALL" || exit 74
else
  curl -fsSL -o "${RUNNER_TARBALL}" "$RUNNER_URL" --proto "=https"
fi
if [ -n "$WANT_SHA256" ]; then
  GOT_SHA256="$(sha256sum <"$RUNNER_TARBALL")"
  GOT_SHA256="${GOT_SHA256%% *}"
  if [ "$GOT_SHA256" != "$WANT_SHA256" ]; then
    echo "the download of the Actions runner has a wrong checksum: expected $WANT_SHA256, got $GOT_SHA256 for $RUNNER_URL" >&2
    [ "$5" != input ] || exit 75
    exit 1
  fi
else
  echo "` + uncheckedLine + `"
fi
rm -rf bin externals
tar xzf "./${RUNNER_TARBALL}" --no-same-owner
rm -f "$RUNNER_TARBALL"
PACKAGES=installed
PACKAGES_OUTPUT="$(./bin/installdependencies.sh 2>&1)" || PACKAGES=missing
if [ "$PACKAGES" = missing ] && [ "$2" = strict ]; then
  echo "could not install the packages that the Actions runner needs: ${PACKAGES_OUTPUT}" >&2
  exit 1
fi
[ -z "$PACKAGES_OUTPUT" ] || printf '%s\n' "$PACKAGES_OUTPUT"
if ! RUNNER_OUTPUT="$(runner_version 2>&1)"; then
  echo "the Actions runner does not start in this image: ${RUNNER_OUTPUT}" >&2
  exit 1
fi
`

// installRunner installs what a runner needs in an instance. logOutput gets the
// output of each script. strict is for bases, whose clones would all lack the
// packages that could not be installed. mirror is the registry mirror for Docker, if any.
func (m *Manager) installRunner(ctx context.Context, b types.Backend, instanceID string, sw software, user, mirror string, nested, strict bool, logOutput func(output string)) error {
	// Docker reads the mirror when it starts
	hasMirror := false
	if mirror != "" {
		var err error
		if hasMirror, err = m.setDockerMirror(ctx, b, instanceID, mirror, nested, logOutput); err != nil {
			return err
		}
	}

	// Install Docker for nested containers
	if nested {
		cmd := []string{"bash", "-c", dockerInstallScript}
		if user != config.RootUser {
			// Otherwise the installer can fail first, with a reason that is less clear
			cmd = append(cmd, "docker", user)
		}
		if err := m.runSetup(ctx, b, instanceID, "docker install script", cmd, logOutput); err != nil {
			return err
		}
	}
	if hasMirror {
		if err := m.applyDockerMirror(ctx, b, instanceID, mirror, strict, logOutput); err != nil {
			return err
		}
	}

	if user != config.RootUser {
		cmd := []string{"bash", "-c", userScript, "user", user}
		if nested {
			cmd = append(cmd, "nested")
		}
		if err := m.runSetup(ctx, b, instanceID, "user script", cmd, logOutput); err != nil {
			return err
		}
	}

	// Download and install runner
	mode := ""
	if strict {
		mode = "strict"
	}
	args := [4]string{sw.version, mode}
	if user != config.RootUser {
		args[2] = user
	}
	if sw.checked {
		sums, err := m.runnerChecksums(ctx)
		if err != nil {
			return fmt.Errorf("failed to look up the checksum of the runner: %w", err)
		}
		args[3] = sums
	}
	if done, err := m.installFromHost(ctx, b, instanceID, sw, args, logOutput); done || err != nil {
		return err
	}
	return m.runSetup(ctx, b, instanceID, "install script", installCommand(sw, args, ""), logOutput)
}

// installCommand returns the command for an install script, without empty arguments at
// the end.
func installCommand(sw software, args [4]string, step string) []string {
	cmd := append([]string{"bash", "-c", sw.install, "install"}, args[:]...)
	cmd = append(cmd, step)
	for cmd[len(cmd)-1] == "" {
		cmd = cmd[:len(cmd)-1]
	}
	return cmd
}

// runSetup runs a script that prepares an instance and passes its output to
// logOutput.
func (m *Manager) runSetup(ctx context.Context, b types.Backend, instanceID, name string, cmd []string, logOutput func(output string)) error {
	return m.runSetupWith(ctx, b, instanceID, name, cmd, nil, logOutput)
}

// runSetupWith is like runSetup, but the script can read from stdin.
func (m *Manager) runSetupWith(ctx context.Context, b types.Backend, instanceID, name string, cmd []string, stdin io.Reader, logOutput func(output string)) error {
	result, err := m.runScript(ctx, b, instanceID, name, cmd, stdin, logOutput)
	if err != nil {
		return err
	}
	logOutput(joinOutput(result.Stdout, result.Stderr))
	return nil
}

// runScript is like runSetup, but gives the script an input and only passes the output on
// if it fails. With the error of a script that ended, the result is not nil.
func (m *Manager) runScript(ctx context.Context, b types.Backend, instanceID, name string, cmd []string, input io.Reader, logOutput func(output string)) (*types.ExecResult, error) {
	result, err := b.Exec(ctx, instanceID, cmd, input)
	if err != nil {
		return nil, fmt.Errorf("%s failed: %w", name, err)
	}
	if result.ExitCode != 0 {
		// The error has the rest of the output
		logOutput(result.Stdout)
		return result, fmt.Errorf("%s failed with exit code %d: %s", name, result.ExitCode, result.Stderr)
	}
	return result, nil
}

// runnerLogPath is the file in an instance that has the runner's output, whichever
// provider it is for.
const runnerLogPath = "/var/log/arvm-runner.log"

// startScript starts the runner in the background. It reads the JIT config from
// stdin to keep it out of process arguments. The runner's output goes to a file
// so that exec transports such as SSH return instead of waiting on the runner.
// The runner also starts if that file cannot be written. Its second argument is the user
// that runs the runner, or root without one. Root opens the log first. If the first
// argument is not empty, it is written to .setup_info, which the runner prints in the log of its
// job. The runner starts without that too. The third one is for cachedActionsScript,
// and the last one for the script that measures the job. It gets the variables of /etc/environment and
// of its pool last, so that they do not change those of the script, and /opt/hostedtoolcache as its tool
// cache unless something else was chosen, also with the runner's own .env file. It prefers the files of a migrated registration
// to its new one, so those that an image has are deleted.
const startScript = `#!/bin/bash
set -e
read -r ACTIONS_RUNNER_INPUT_JITCONFIG
export ACTIONS_RUNNER_INPUT_JITCONFIG
` + startUserScript + `RUNNER_LOG=` + runnerLogPath + `
{ : >"$RUNNER_LOG"; } 2>/dev/null || RUNNER_LOG=/dev/null
if [ -n "$ARVM_USER" ]; then
  cd "$ARVM_HOME/actions-runner"
else
  export RUNNER_ALLOW_RUNASROOT=1
  cd /home/runner/actions-runner 2>/dev/null || cd /root/actions-runner
fi
rm -rf .runner_migrated .credentials_migrated
# The runner writes its private key into this file and keeps the mode, so that others
# cannot read it if they can enter the home. Actions runner 2.339.1 only accepts it for
# this file. The other files that it writes have to be valid or missing when it starts.
# If this fails, the runner cannot write the file either, and says so in its log
{ rm -f .credentials_rsaparams && (umask 077; : >.credentials_rsaparams) &&
  { [ -z "$ARVM_USER" ] || chown "$ARVM_OWNER" .credentials_rsaparams; }; } 2>/dev/null || true
if [ -n "$1" ]; then
  { rm -f .setup_info && printf '%s\n' "$1" >.setup_info || rm -f .setup_info; } 2>/dev/null || true
  [ -z "$ARVM_USER" ] || [ ! -e .setup_info ] || chown "$ARVM_OWNER" .setup_info
fi
` + environmentScript + startProgramScript + cachedActionsScript + ownToolCacheScript + `if [ -z "$ARVM_TOOL_CACHE" ] && ! own_tool_cache && make_tool_cache; then
  ARVM_VARIABLES+=(RUNNER_TOOL_CACHE=/opt/hostedtoolcache)
fi
(start_program ./run.sh) >"$RUNNER_LOG" 2>&1 </dev/null &
` + jobusage.Start + jobusage.Worker + ` &
`

// startArgs returns the arguments of a start script. info is what GitHub's runner shows
// about its setup, and actions the directory for cachedActionsScript, if there is one.
func startArgs(info, user, actions string, t types.BackendType) []string {
	if user == config.RootUser {
		user = ""
	}
	return []string{info, user, actions, jobusage.Kind(t)}
}

// startRunner runs a start script. variables are the lines of jobVariables, and args are
// from startArgs.
func (m *Manager) startRunner(ctx context.Context, b types.Backend, instanceID string, sw software, jitConfig, variables string, args ...string) error {
	cmd := append([]string{"bash", "-c", sw.start, "start"}, args...)
	result, err := b.Exec(ctx, instanceID, cmd, startInput(jitConfig, variables))
	if err != nil {
		return fmt.Errorf("start script failed: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("start script failed with exit code %d: %s", result.ExitCode, result.Stderr)
	}
	return nil
}

// update changes a runner in the store unless change returns false.
func (m *Manager) update(id string, change func(r *store.Runner) bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updateLocked(id, change)
}

func (m *Manager) updateLocked(id string, change func(r *store.Runner) bool) error {
	r, err := m.store.GetRunner(id)
	if err != nil {
		return fmt.Errorf("failed to load runner %s: %w", id, err)
	}
	if r == nil {
		return fmt.Errorf("runner not found: %s", id)
	}
	if !change(r) {
		return nil
	}
	if err := m.store.UpdateRunner(r); err != nil {
		return fmt.Errorf("failed to save runner %s: %w", id, err)
	}
	return nil
}

// Get returns a runner by ID, or nil if there is none.
func (m *Manager) Get(id string) *Runner {
	r, err := m.store.GetRunner(id)
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
		return nil
	}
	if r == nil {
		return nil
	}
	return m.fromStore(r)
}

func (m *Manager) fromStore(r *store.Runner) *Runner {
	var keptUntil time.Time
	if r.State == string(StateKept) {
		keptUntil, _ = m.keptUntil(r)
	}
	return &Runner{
		ID:             r.ID,
		Name:           r.Name,
		PoolID:         r.PoolID,
		BackendType:    r.BackendType,
		Provider:       r.Provider,
		InstanceID:     r.InstanceID.String,
		GitHubRunnerID: r.GitHubRunnerID.Int64,
		State:          State(r.State),
		CurrentJobID:   r.CurrentJobID.Int64,
		ErrorMessage:   r.ErrorMessage.String,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
		KeptUntil:      keptUntil,
	}
}

// List returns runners matching the given criteria.
func (m *Manager) List(poolID, state string) ([]*Runner, error) {
	runners, err := m.store.ListRunners(poolID, state)
	if err != nil {
		return nil, err
	}

	result := make([]*Runner, 0, len(runners))
	for _, r := range runners {
		result = append(result, m.fromStore(r))
	}
	return result, nil
}

// runnerOf returns the runner of an event, or nil if there is none. A runner of
// another provider can only have the same name by chance.
func (m *Manager) runnerOf(event types.JobEvent) (*store.Runner, error) {
	if event.Provider == config.ProviderGitea {
		return m.giteaRunnerOf(event)
	}
	r, err := m.store.GetRunnerByName(event.RunnerName)
	if err != nil || r == nil || r.Provider != cmp.Or(event.Provider, config.ProviderGitHub) {
		return nil, err
	}
	return r, nil
}

// giteaRunnerOf looks up the runner by its ID, since Gitea forgets the name once the
// job is over. IDs start again after Gitea was installed again, so the newest runner
// counts, and only if nothing says that it is another one.
func (m *Manager) giteaRunnerOf(event types.JobEvent) (*store.Runner, error) {
	if event.RunnerID == 0 {
		return nil, nil
	}
	r, err := m.store.GetRunnerByProviderID(event.Provider, event.RunnerID)
	if err != nil || r == nil {
		return nil, err
	}
	if event.RunnerName != "" {
		if r.Name != event.RunnerName {
			return nil, nil
		}
		return r, nil
	}
	if r.CurrentJobID.Valid && r.CurrentJobID.Int64 != event.RequestID {
		// It only gets one job, so this one ran on an earlier runner
		return nil, nil
	}
	return r, nil
}

// JobStarted records a job and marks its runner as busy. It can be called more
// than once for the same job.
func (m *Manager) JobStarted(event types.JobEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	r, err := m.runnerOf(event)
	if err != nil {
		return fmt.Errorf("failed to load runner %s: %w", event.RunnerName, err)
	}
	if r == nil {
		m.log.Warn().Str("name", event.RunnerName).Int64("provider_id", event.RunnerID).Msg("Job started on an unknown runner")
		return nil
	}

	if event.StartedAt.IsZero() {
		event.StartedAt = time.Now()
	}
	job, err := m.saveJob(r, event, true)
	if err != nil {
		return err
	}
	m.gotJob(r.ID)
	m.noteJob(r.ID)
	if job.CompletedAt.Valid {
		return nil
	}

	m.log.Info().Str("runner", r.ID).Int64("job_id", event.RequestID).Str("job", event.JobName).Msg("Job started")
	return m.updateLocked(r.ID, func(r *store.Runner) bool {
		switch State(r.State) {
		case StateRegistering, StateIdle:
		case StateFailed:
			// Its setup failed after it was started. Without its instance, the
			// message is only late.
			if r.InstanceID.String == "" || m.deletions[r.ID] != nil {
				return false
			}
			r.ErrorMessage = sql.NullString{}
		default:
			return false
		}
		r.State = string(StateBusy)
		r.CurrentJobID = sql.NullInt64{Int64: event.RequestID, Valid: true}
		r.BusyAt = sql.NullTime{Time: time.Now(), Valid: true}
		return true
	})
}

// gotJob notes that a runner got a job, so that its setup worked. The caller holds
// the mutex.
func (m *Manager) gotJob(id string) {
	if _, ok := m.settingUp[id]; ok {
		m.settingUp[id] = true
	}
}

// storedJob returns the record of an event's job, or nil if there is none. r is its
// runner, or nil. Jobs of an earlier GitHub server, another repository or another run
// are other jobs, also with the same ID. Without the repository and the run, a job of
// the same runner comes first, and one that ended on another runner is another job. The
// IDs of Gitea's jobs start again as those of its runners, so they only stand for one
// job together with the runner. starts is set if the event says that the job runs now.
func (m *Manager) storedJob(r *store.Runner, event types.JobEvent, starts bool) (*store.Job, error) {
	switch {
	case event.Provider != config.ProviderGitea:
		unknown := r != nil && event.Repository == "" && event.RunID == 0
		if unknown {
			job, err := m.store.GetJobOfRunner(event.Provider, event.RequestID, r.ID)
			if err != nil || job != nil && job.ID > m.lastOldJob {
				return job, err
			}
		}
		job, err := m.store.GetJobByProviderID(event.Provider, event.RequestID, store.JobMatch{
			LastOld: m.lastOldJob, Repository: event.Repository, RunID: event.RunID,
		})
		if unknown && job != nil && job.CompletedAt.Valid {
			return nil, err
		}
		return job, err
	case r != nil:
		job, err := m.store.GetJobOfRunner(event.Provider, event.RequestID, r.ID)
		if job == nil || !job.CompletedAt.Valid || job.Result.Valid {
			return job, err
		}
		// It may have ended since another job got its ID. The end of a job is not about
		// another one if only the name of the repository changed
		otherRun := event.RunID != 0 && event.RunID != job.GitHubRunID.Int64
		otherName := event.Repository != "" && event.Repository != job.Repository.String
		if otherRun || otherName && (starts || event.RunID == 0) {
			return nil, err
		}
		return job, err
	}
	return m.store.GetUnfinishedJob(event.Provider, event.RequestID)
}

// saveJob returns the record of a job, creating it if needed.
func (m *Manager) saveJob(r *store.Runner, event types.JobEvent, starts bool) (*store.Job, error) {
	job, err := m.storedJob(r, event, starts)
	if err != nil {
		return nil, fmt.Errorf("failed to load job %d: %w", event.RequestID, err)
	}
	if job != nil {
		if job.CompletedAt.Valid || job.RunnerID.String == r.ID {
			return job, nil
		}
		// It starts again on another runner, for example after its first one was lost
		job.Status = "in_progress"
		return job, m.assignJob(job, r, event)
	}

	queuedAt := event.QueuedAt
	if queuedAt.IsZero() {
		queuedAt = time.Now()
	}
	job = &store.Job{
		Provider:     event.Provider,
		GitHubJobID:  event.RequestID,
		GitHubRunID:  sql.NullInt64{Int64: event.RunID, Valid: event.RunID != 0},
		PoolID:       r.PoolID,
		Repository:   sql.NullString{String: event.Repository, Valid: event.Repository != ""},
		WorkflowName: sql.NullString{String: event.WorkflowRef, Valid: event.WorkflowRef != ""},
		JobName:      sql.NullString{String: event.JobName, Valid: event.JobName != ""},
		Labels:       sql.NullString{String: strings.Join(event.Labels, ","), Valid: len(event.Labels) > 0},
		Status:       "in_progress",
		QueuedAt:     queuedAt,
	}
	if err := m.store.CreateJob(job); err != nil {
		return nil, fmt.Errorf("failed to save job %d: %w", event.RequestID, err)
	}
	// Gitea creates a job with its run, also if it still waits for other jobs. Without
	// these times, the wait is unknown
	if event.Provider == config.ProviderGitea {
		if event.Waited != nil {
			m.metrics.JobWaited(r.PoolID, *event.Waited)
		}
	} else if !event.QueuedAt.IsZero() && !event.StartedAt.IsZero() {
		m.metrics.JobWaited(r.PoolID, event.StartedAt.Sub(event.QueuedAt))
	}
	return job, m.assignJob(job, r, event)
}

// assignJob saves that a job runs on a runner, since the reported time or since now.
func (m *Manager) assignJob(job *store.Job, r *store.Runner, event types.JobEvent) error {
	job.RunnerID = sql.NullString{String: r.ID, Valid: true}
	job.AssignedAt = sql.NullTime{Time: event.AssignedAt, Valid: !event.AssignedAt.IsZero()}
	startedAt := time.Now()
	// The message can be late. A start in the future comes from another clock
	if !event.StartedAt.IsZero() && event.StartedAt.Before(startedAt) {
		startedAt = event.StartedAt
	}
	job.StartedAt = sql.NullTime{Time: startedAt, Valid: true}
	if err := m.store.UpdateJob(job); err != nil {
		return fmt.Errorf("failed to save job %d: %w", event.RequestID, err)
	}
	return nil
}

// JobCompleted records a job's result and deletes its runner in the background,
// since a runner only runs one job. If the job failed, its pool can keep the runner for a
// while. The deletion does not end with the context.
// It can be called more than once for the same job.
func (m *Manager) JobCompleted(_ context.Context, event types.JobEvent) error {
	if event.RunnerName == "" && event.Provider != config.ProviderGitea {
		// Canceled or reassigned before a runner picked it up
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	received := time.Now()

	r, err := m.runnerOf(event)
	if err != nil {
		return fmt.Errorf("failed to load runner %s: %w", event.RunnerName, err)
	}

	var job *store.Job
	if r != nil {
		job, err = m.saveJob(r, event, false)
		m.gotJob(r.ID)
	} else {
		job, err = m.storedJob(nil, event, false)
	}
	if err != nil {
		return err
	}
	if job != nil && !job.CompletedAt.Valid {
		finishedAt := jobEnd(event.FinishedAt, received)
		job.Status = "completed"
		job.Result = sql.NullString{String: event.Result, Valid: event.Result != ""}
		job.CompletedAt = sql.NullTime{Time: finishedAt, Valid: true}
		if !event.StartedAt.IsZero() {
			// From the same clock as the end. If that is a little ahead, both move, so that
			// the duration stays the same
			startedAt := event.StartedAt
			if ahead := event.FinishedAt.Sub(finishedAt); ahead > 0 && ahead < 24*time.Hour {
				startedAt = startedAt.Add(-ahead)
			}
			job.StartedAt = sql.NullTime{Time: startedAt, Valid: true}
		} else if !job.StartedAt.Time.Before(received) {
			// arvm missed that the job started
			job.StartedAt = sql.NullTime{}
		}
		if err := m.store.UpdateJob(job); err != nil {
			return fmt.Errorf("failed to save job %d: %w", event.RequestID, err)
		}

		// The job is saved as completed, so it is only counted once
		m.metrics.JobCompleted(job.PoolID, event.Result)
		if job.StartedAt.Valid {
			m.metrics.JobDuration(job.PoolID, finishedAt.Sub(job.StartedAt.Time))
		}
	}

	if event.Result == resultSucceeded {
		if err := m.succeeded(r, event.RunnerName); err != nil {
			return err
		}
	}
	if r == nil || r.State == string(StateKept) {
		return nil
	}
	if !r.JobEndedAt.Valid {
		r.JobEndedAt = sql.NullTime{Time: jobEnd(event.FinishedAt, received), Valid: true}
		if err := m.store.UpdateRunner(r); err != nil {
			return fmt.Errorf("failed to save runner %s: %w", r.ID, err)
		}
	}
	if r.State == string(StateTerminating) {
		return nil
	}
	m.log.Info().Str("runner", r.ID).Int64("job_id", event.RequestID).Str("result", event.Result).Msg("Job completed")
	if event.Result == resultAbandoned {
		m.lose(r.ID) // GitHub ended the job, not the runner
	}
	if event.Result == resultFailed {
		if kept, err := m.keepFailed(r, event.RequestID); err != nil {
			return fmt.Errorf("failed to keep runner %s: %w", r.ID, err)
		} else if kept {
			return nil
		}
	}
	if m.stopped {
		// Delete it after the next start
		r.State = string(StateTerminating)
		return m.store.UpdateRunner(r)
	}
	_, err = m.terminate(r, false)
	return err
}

// Package runner manages runner lifecycle.
package runner

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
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
	StateDraining     State = "draining"
	StateTerminating  State = "terminating"
	StateCompleted    State = "completed"
	StateFailed       State = "failed"
)

// States lists the states that runners can be in. Draining and completed are
// not used.
var States = []State{
	StatePending, StateProvisioning, StateRegistering, StateIdle, StateBusy, StateTerminating, StateFailed,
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
}

// GitHubClient is an interface for GitHub operations.
type GitHubClient interface {
	// RemoveUnlessBusy removes a runner that has no job. The provider must refuse
	// to remove one that has a job. If its name has another ID there, it is
	// unknown. It limits how long it takes. With an error, the runner may have a
	// job.
	RemoveUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error)
	// RunnerExists reports whether GitHub still has a runner with this name.
	RunnerExists(ctx context.Context, name string) (bool, error)
}

// Backends looks up backends by name.
type Backends interface {
	// Get returns an error that wraps types.ErrBackendNotFound if the backend is
	// not in the configuration.
	Get(name string) (types.Backend, error)
}

// Options configures a Manager.
type Options struct {
	// RunnerVersion is the Actions runner version to install.
	RunnerVersion string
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
	// Metrics records jobs and provisioning.
	Metrics *metrics.Metrics
}

// Manager manages runner lifecycle. The store holds the state of runners, so
// that they can be managed after a restart.
type Manager struct {
	store         *store.Store
	backends      Backends
	ghClient      GitHubClient
	poolMgr       *pool.Manager
	metrics       *metrics.Metrics
	log           *logging.Logger
	runnerVersion string
	provisionSem  chan struct{}
	logTimeout    time.Duration
	followEvery   time.Duration
	deleteTimeout time.Duration // Limits deletions that a shutdown does not cancel
	// requestTimeout limits looking up a runner at its provider.
	requestTimeout time.Duration
	now            func() time.Time
	bases          *bases
	jitConfigs     sync.Map // JIT configs by runner ID, to keep them out of logs
	stopCh         chan struct{}
	wg             sync.WaitGroup

	mu      sync.Mutex // serializes updates of runners and jobs in the store
	running bool
	stopped bool
	ctx     context.Context // For deletions. The context of Start once that was called
	// These have runners by ID, and deleteSlots limits deletions by backend.
	removals    map[string]*removal
	deletions   map[string]*deletion
	deleteSlots map[string]chan struct{}
	interrupted map[string]bool      // Registered, but not ready when arvm stopped
	warned      map[string]time.Time // Last warning that the instance is kept
}

// NewManager creates a new runner manager.
func NewManager(
	s *store.Store,
	backends Backends,
	ghClient GitHubClient,
	poolMgr *pool.Manager,
	opts Options,
	log *logging.Logger,
) *Manager {
	if opts.RunnerVersion == "" {
		opts.RunnerVersion = version.Default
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
	m := &Manager{
		store:         s,
		backends:      backends,
		ghClient:      ghClient,
		poolMgr:       poolMgr,
		metrics:       opts.Metrics,
		log:           log,
		runnerVersion: opts.RunnerVersion,
		provisionSem:  make(chan struct{}, max(1, opts.ProvisionConcurrency)),
		logTimeout:    opts.LogTimeout,
		followEvery:   opts.FollowInterval,
		deleteTimeout: 30 * time.Second,

		requestTimeout: 10 * time.Second,
		now:            time.Now,
		stopCh:         make(chan struct{}),
		ctx:            context.Background(),
		removals:       make(map[string]*removal),
		deletions:      make(map[string]*deletion),
		deleteSlots:    make(map[string]chan struct{}),
		interrupted:    make(map[string]bool),
		warned:         make(map[string]time.Time),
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
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.check(ctx)
		m.cleanupLoop(ctx)
	}()

	m.log.Info().Msg("Runner manager started")
	return nil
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

	if err := m.store.CreateRunner(&store.Runner{
		ID:          runnerID,
		Name:        runnerName,
		PoolID:      poolName,
		BackendType: p.Config.Backend,
		Provider:    p.Config.Provider,
		State:       string(StatePending),
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		return "", fmt.Errorf("failed to save runner: %w", err)
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()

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

		if err != nil {
			works, failed := m.setupFailed(ctx, runnerID, err)
			if failed {
				m.metrics.ProvisioningFailed(poolName, p.Config.Backend)
				m.poolMgr.ProvisionFailed(poolName)
			}
			if !works {
				return
			}
		}
		m.metrics.RunnerProvisioned(poolName, p.Config.Backend, took)
		m.poolMgr.ProvisionSucceeded(poolName)
	}()

	return runnerID, nil
}

// setupFailed handles a runner whose setup ended with an error. If the runner was
// registered, it may have a job in spite of that, so its provider decides. works
// means that the runner is kept as if there was no error, and failed that it was
// marked as failed. Neither applies if it was deleted or arvm stops.
func (m *Manager) setupFailed(ctx context.Context, id string, cause error) (works, failed bool) {
	if ctx.Err() != nil {
		m.log.Info().Err(cause).Str("runner", id).Msg("Setting up a runner was interrupted")
		return false, false
	}

	r, failed := m.failUnregistered(id, cause)
	if r == nil || failed {
		return false, failed
	}

	var kept *store.Runner // Failed, but may have a job
	registering := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
	_, err := m.removeUnlessBusy(ctx, id, true, registering, func(r *store.Runner, answer types.Removal, err error) {
		switch {
		case err != nil:
			m.fail(r, cause)
			m.warnKept(r, err)
			failed, kept = true, r
		case answer == types.RemovalDone:
			m.fail(r, cause)
			m.startDeletion(r, true)
			failed = true
		default:
			m.keepIdle(r, answer)
		}
	})
	if err != nil && kept == nil && ctx.Err() == nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to remove runner whose setup failed")
	}
	if kept != nil {
		m.saveConsole(ctx, kept)
	}
	if failed {
		return false, true
	}

	// It may have got a job at any time since it was started
	if r := m.Get(id); r != nil && (r.State == StateIdle || r.State == StateBusy) {
		m.log.Warn().Err(cause).Str("runner", id).Msg("Setting up a runner failed after it was started")
		return true, false
	}
	return false, false
}

// failUnregistered marks a runner as failed and deletes its instance, unless it
// was registered. It returns nil if the runner was deleted.
func (m *Manager) failUnregistered(id string, cause error) (r *store.Runner, failed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
		return nil, false
	}
	if r == nil {
		m.jitConfigs.Delete(id)
		return nil, false
	}
	if r.State != string(StatePending) && r.State != string(StateProvisioning) {
		return r, false
	}
	m.fail(r, cause)
	m.startDeletion(r, false)
	return r, true
}

// fail marks a runner as failed, and records the reason so that it stays visible
// after the runner is cleaned up. The caller holds the mutex.
func (m *Manager) fail(r *store.Runner, cause error) {
	message := cleanOutput(cause.Error(), m.jitConfig(r.ID))
	m.log.Error().Str("runner", r.ID).Msg(message)

	data, _ := json.Marshal(map[string]string{"error": message})
	if err := m.store.AddEvent("runner_failed", "runner", r.ID, string(data), "system"); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to record runner failure")
	}
	m.addLog(r.ID, logLevelError, message)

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

// claimInstance saves the name of a runner's instance just before the instance
// is created, so that it is cleaned up even if that is interrupted. It returns
// errRunnerDeleted unless the runner is still being provisioned.
func (m *Manager) claimInstance(id, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkProvisioning(id); err != nil {
		return err
	}
	return m.updateLocked(id, func(r *store.Runner) bool {
		r.InstanceID = sql.NullString{String: name, Valid: true}
		return true
	})
}

// keepInstance returns the result of creating a runner's instance, unless the
// runner was deleted meanwhile. Nothing else would delete the instance then, so
// it does, and returns errInstanceLeft if that fails. The instance can also exist
// if creating it failed.
func (m *Manager) keepInstance(ctx context.Context, b types.Backend, id, name string, instance *types.Instance, err error) (*types.Instance, error) {
	if checkErr := m.checkProvisioning(id); checkErr != nil {
		if errors.Is(checkErr, errRunnerDeleted) {
			if deleteErr := m.deleteMachine(ctx, b, name); deleteErr != nil {
				m.log.Warn().Err(deleteErr).Str("runner", id).Msg("Failed to delete the instance of a deleted runner")
				checkErr = fmt.Errorf("%w: %w", checkErr, errInstanceLeft)
			}
		}
		return nil, checkErr
	}
	return instance, err
}

// instanceSpec returns the instance that a pool's runner needs.
func instanceSpec(name string, p config.PoolConfig) types.InstanceSpec {
	return types.InstanceSpec{
		Name:     name,
		Image:    p.Instance.Image,
		Arch:     p.Instance.Arch,
		CPUs:     p.Instance.CPUs,
		MemoryMB: p.Instance.MemoryMB,
		DiskGB:   p.Instance.DiskGB,
		UserData: p.Instance.UserData,
		Nested:   p.Instance.Nested,
	}
}

// createInstance creates the instance of a runner and waits until it is ready.
func (m *Manager) createInstance(ctx context.Context, b types.Backend, id, name string, created time.Time, p config.PoolConfig) (*types.Instance, error) {
	spec := instanceSpec(name, p)
	if m.bases.enabled(p.Backend) {
		instance, err := m.bases.create(ctx, b, p.Backend, id, created, spec)
		if err != nil {
			return nil, fmt.Errorf("failed to create instance: %w", err)
		}
		return instance, m.bases.waitForClone(ctx, b, instance.ID, p.Instance.Nested)
	}

	instance, err := b.Create(ctx, spec)
	if instance, err = m.keepInstance(ctx, b, id, name, instance, err); err != nil {
		return nil, fmt.Errorf("failed to create instance: %w", err)
	}
	if err := b.WaitForReady(ctx, instance.ID, 5*time.Minute); err != nil {
		return nil, fmt.Errorf("instance not ready: %w", err)
	}
	return instance, nil
}

func (m *Manager) provisionRunner(ctx context.Context, id, name string, created time.Time, p config.PoolConfig, jit types.JITConfigurer) error {
	m.log.Info().Str("runner", id).Str("pool", p.Name).Msg("Provisioning runner")

	b, err := m.backends.Get(p.Backend)
	if err != nil {
		return err
	}

	// Instances are identified by name. Save it first so that the instance is
	// cleaned up even if creating it is interrupted. A clone claims its name
	// later, since it may first have to wait for a base for a long time.
	deleted := false
	if err := m.update(id, func(r *store.Runner) bool {
		if r.State != string(StatePending) {
			deleted = true
			return false
		}
		r.State = string(StateProvisioning)
		if !m.bases.enabled(p.Backend) {
			r.InstanceID = sql.NullString{String: name, Valid: true}
		}
		return true
	}); err != nil {
		return err
	}
	if deleted {
		return errRunnerDeleted
	}

	instance, err := m.createInstance(ctx, b, id, name, created, p)
	if errors.Is(err, errInstanceLeft) {
		// It may have to wait for another deletion, which must not delay new runners
		m.wg.Go(func() { m.trackLeftover(id, name, p) })
	}
	if err != nil {
		return err
	}
	logOutput := func(output string) { m.addLog(id, logLevelSetup, output) }
	if err := m.installRunner(ctx, b, instance.ID, p.Instance.Nested, false, logOutput); err != nil {
		return fmt.Errorf("failed to install runner: %w", err)
	}

	// Register last, since GitHub expects the runner to connect soon after
	jitConfig, err := jit(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to register runner: %w", err)
	}
	m.jitConfigs.Store(id, jitConfig.Encoded)
	if err := m.update(id, func(r *store.Runner) bool {
		r.GitHubRunnerID = sql.NullInt64{Int64: jitConfig.RunnerID, Valid: true}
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

	if err := m.startRunner(ctx, b, instance.ID, jitConfig.Encoded); err != nil {
		return fmt.Errorf("failed to start runner: %w", err)
	}

	// The runner may already have picked up a job
	if err := m.update(id, func(r *store.Runner) bool {
		if r.State != string(StateRegistering) {
			return false
		}
		r.State = string(StateIdle)
		return true
	}); err != nil {
		return err
	}
	m.log.Info().Str("runner", id).Msg("Runner ready")
	return nil
}

// dockerInstallScript installs Docker for nested containers when it is missing.
// It downloads the installer first, since a shell that reads nothing from a
// failed download succeeds.
const dockerInstallScript = `#!/bin/bash
set -e
if command -v docker >/dev/null 2>&1; then exit 0; fi
INSTALLER="$(mktemp)"
curl -fsSL -o "$INSTALLER" https://get.docker.com
sh "$INSTALLER"
rm -f "$INSTALLER"
`

// installScript downloads the runner build matching the instance architecture.
// Its first argument is the runner version. It does nothing if that version is
// installed. If its second argument is "strict", it fails when the packages that
// the runner needs cannot be installed.
const installScript = `#!/bin/bash
set -e
RUNNER_VERSION="$1"
case "$(uname -m)" in
  x86_64) RUNNER_ARCH=x64 ;;
  aarch64|arm64) RUNNER_ARCH=arm64 ;;
  armv7l|armv6l) RUNNER_ARCH=arm ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
RUNNER_TARBALL="actions-runner-linux-${RUNNER_ARCH}-${RUNNER_VERSION}.tar.gz"
cd /home/runner 2>/dev/null || cd /root
mkdir -p actions-runner && cd actions-runner
if [ "$(./bin/Runner.Listener --version 2>/dev/null)" = "$RUNNER_VERSION" ]; then exit 0; fi
curl -fsSL -o "${RUNNER_TARBALL}" "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${RUNNER_TARBALL}"
tar xzf "./${RUNNER_TARBALL}"
./bin/installdependencies.sh || [ "$2" != strict ]
`

// installRunner installs what a runner needs in an instance. logOutput gets the
// output of each script. strict is for bases, whose clones would all lack the
// packages that could not be installed.
func (m *Manager) installRunner(ctx context.Context, b types.Backend, instanceID string, nested, strict bool, logOutput func(output string)) error {
	// Install Docker for nested containers
	if nested {
		if err := m.runSetup(ctx, b, instanceID, "docker install script", []string{"bash", "-c", dockerInstallScript}, logOutput); err != nil {
			return err
		}
	}

	// Download and install runner
	cmd := []string{"bash", "-c", installScript, "install", m.runnerVersion}
	if strict {
		cmd = append(cmd, "strict")
	}
	return m.runSetup(ctx, b, instanceID, "install script", cmd, logOutput)
}

// runSetup runs a script that prepares an instance and passes its output to
// logOutput.
func (m *Manager) runSetup(ctx context.Context, b types.Backend, instanceID, name string, cmd []string, logOutput func(output string)) error {
	result, err := b.Exec(ctx, instanceID, cmd, nil)
	if err != nil {
		return fmt.Errorf("%s failed: %w", name, err)
	}
	if result.ExitCode != 0 {
		// The error has the rest of the output
		logOutput(result.Stdout)
		return fmt.Errorf("%s failed with exit code %d: %s", name, result.ExitCode, result.Stderr)
	}
	logOutput(joinOutput(result.Stdout, result.Stderr))
	return nil
}

// runnerLogPath is the file in an instance that has the runner's output.
const runnerLogPath = "/var/log/arvm-runner.log"

// startScript starts the runner in the background. It reads the JIT config from
// stdin to keep it out of process arguments. The runner's output goes to a file
// so that exec transports such as SSH return instead of waiting on the runner.
// The runner also starts if that file cannot be written.
const startScript = `#!/bin/bash
set -e
read -r ACTIONS_RUNNER_INPUT_JITCONFIG
export ACTIONS_RUNNER_INPUT_JITCONFIG
export RUNNER_ALLOW_RUNASROOT=1
RUNNER_LOG=` + runnerLogPath + `
{ : >"$RUNNER_LOG"; } 2>/dev/null || RUNNER_LOG=/dev/null
cd /home/runner/actions-runner 2>/dev/null || cd /root/actions-runner
nohup ./run.sh >"$RUNNER_LOG" 2>&1 </dev/null &
`

func (m *Manager) startRunner(ctx context.Context, b types.Backend, instanceID, jitConfig string) error {
	result, err := b.Exec(ctx, instanceID, []string{"bash", "-c", startScript}, strings.NewReader(jitConfig+"\n"))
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
	return fromStore(r)
}

func fromStore(r *store.Runner) *Runner {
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
		result = append(result, fromStore(r))
	}
	return result, nil
}

// runnerOf returns the runner that an event names, or nil if there is none. A
// runner of another provider can only have the same name by chance.
func (m *Manager) runnerOf(event types.JobEvent) (*store.Runner, error) {
	r, err := m.store.GetRunnerByName(event.RunnerName)
	if err != nil || r == nil || r.Provider != cmp.Or(event.Provider, config.ProviderGitHub) {
		return nil, err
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
		m.log.Warn().Str("name", event.RunnerName).Msg("Job started on an unknown runner")
		return nil
	}

	job, err := m.saveJob(r, event)
	if err != nil {
		return err
	}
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

// saveJob returns the record of a job, creating it if needed.
func (m *Manager) saveJob(r *store.Runner, event types.JobEvent) (*store.Job, error) {
	job, err := m.store.GetJobByProviderID(event.Provider, event.RequestID)
	if err != nil {
		return nil, fmt.Errorf("failed to load job %d: %w", event.RequestID, err)
	}
	if job != nil {
		return job, nil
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
	job.RunnerID = sql.NullString{String: r.ID, Valid: true}
	job.AssignedAt = sql.NullTime{Time: event.AssignedAt, Valid: !event.AssignedAt.IsZero()}
	job.StartedAt = sql.NullTime{Time: time.Now(), Valid: true}
	if err := m.store.UpdateJob(job); err != nil {
		return nil, fmt.Errorf("failed to save job %d: %w", event.RequestID, err)
	}
	return job, nil
}

// JobCompleted records a job's result and deletes its runner in the background,
// since a runner only runs one job. The deletion does not end with the context.
// It can be called more than once for the same job.
func (m *Manager) JobCompleted(_ context.Context, event types.JobEvent) error {
	if event.RunnerName == "" {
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
		job, err = m.saveJob(r, event)
	} else {
		job, err = m.store.GetJobByProviderID(event.Provider, event.RequestID)
	}
	if err != nil {
		return err
	}
	if job != nil && !job.CompletedAt.Valid {
		finishedAt := event.FinishedAt
		if finishedAt.IsZero() {
			finishedAt = received
		}
		job.Status = "completed"
		job.Result = sql.NullString{String: event.Result, Valid: event.Result != ""}
		job.CompletedAt = sql.NullTime{Time: finishedAt, Valid: true}
		if err := m.store.UpdateJob(job); err != nil {
			return fmt.Errorf("failed to save job %d: %w", event.RequestID, err)
		}

		// The job is saved as completed, so it is only counted once
		m.metrics.JobCompleted(job.PoolID, event.Result)
		startedAt := event.StartedAt
		if startedAt.IsZero() && job.StartedAt.Time.Before(received) {
			startedAt = job.StartedAt.Time
		}
		// Unknown if arvm missed that the job started
		if !startedAt.IsZero() {
			m.metrics.JobDuration(job.PoolID, finishedAt.Sub(startedAt))
		}
	}

	if r == nil || r.State == string(StateTerminating) {
		return nil
	}
	m.log.Info().Str("runner", r.ID).Int64("job_id", event.RequestID).Str("result", event.Result).Msg("Job completed")
	if m.stopped {
		// Delete it after the next start
		r.State = string(StateTerminating)
		return m.store.UpdateRunner(r)
	}
	_, err = m.terminate(r, false)
	return err
}

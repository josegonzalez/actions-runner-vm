// Package runner manages runner lifecycle.
package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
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

// Runner represents a runner instance.
type Runner struct {
	ID             string
	Name           string
	PoolID         string
	BackendType    string
	InstanceID     string
	GitHubRunnerID int64
	JITConfig      string
	State          State
	CurrentJobID   int64
	ErrorMessage   string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// GitHubClient is an interface for GitHub operations.
type GitHubClient interface {
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// Manager manages runner lifecycle.
type Manager struct {
	store    *store.Store
	backends *backend.Coordinator
	ghClient GitHubClient
	poolMgr  *pool.Manager
	log      *logging.Logger
	runners  map[string]*Runner
	mu       sync.RWMutex
	stopCh   chan struct{}
	running  bool
	wg       sync.WaitGroup
}

// NewManager creates a new runner manager.
func NewManager(
	s *store.Store,
	backends *backend.Coordinator,
	ghClient GitHubClient,
	poolMgr *pool.Manager,
	log *logging.Logger,
) *Manager {
	return &Manager{
		store:    s,
		backends: backends,
		ghClient: ghClient,
		poolMgr:  poolMgr,
		log:      log,
		runners:  make(map[string]*Runner),
		stopCh:   make(chan struct{}),
	}
}

// Start starts the runner manager.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	m.running = true
	m.wg.Add(1)
	go m.cleanupLoop(ctx)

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
	m.mu.Unlock()

	m.wg.Wait()
	m.log.Info().Msg("Runner manager stopped")
}

func (m *Manager) cleanupLoop(ctx context.Context) {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.cleanupStaleRunners(ctx)
		}
	}
}

func (m *Manager) cleanupStaleRunners(ctx context.Context) {
	// Clean up runners that have been terminating or failed for too long.
	// Failed runners are kept briefly so they can be inspected.
	for _, state := range []State{StateTerminating, StateFailed} {
		runners, err := m.store.ListRunners("", string(state))
		if err != nil {
			m.log.Error().Err(err).Str("state", string(state)).Msg("Failed to list runners")
			continue
		}

		for _, r := range runners {
			if time.Since(r.UpdatedAt) > 5*time.Minute {
				m.log.Warn().Str("runner", r.ID).Str("state", string(state)).Msg("Force cleaning stale runner")
				m.forceCleanup(ctx, r.ID)
			}
		}
	}
}

// CreateRunner creates a new runner for the given pool.
func (m *Manager) CreateRunner(ctx context.Context, poolName string, jitConfig string) (string, error) {
	p := m.poolMgr.Get(poolName)
	if p == nil {
		return "", fmt.Errorf("pool not found: %s", poolName)
	}

	runnerID := uuid.New().String()
	runnerName := fmt.Sprintf("arvm-%s-%s", poolName, runnerID[:8])

	runner := &Runner{
		ID:          runnerID,
		Name:        runnerName,
		PoolID:      poolName,
		BackendType: p.Config.Backend,
		JITConfig:   jitConfig,
		State:       StatePending,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	// Save to store
	storeRunner := &store.Runner{
		ID:          runner.ID,
		Name:        runner.Name,
		PoolID:      runner.PoolID,
		BackendType: runner.BackendType,
		JITConfig:   sql.NullString{String: jitConfig, Valid: jitConfig != ""},
		State:       string(runner.State),
		CreatedAt:   runner.CreatedAt,
		UpdatedAt:   runner.UpdatedAt,
	}
	if err := m.store.CreateRunner(storeRunner); err != nil {
		return "", fmt.Errorf("failed to save runner: %w", err)
	}

	m.mu.Lock()
	m.runners[runner.ID] = runner
	m.mu.Unlock()

	// Start provisioning in background
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.provisionRunner(ctx, runner, p)
	}()

	return runner.ID, nil
}

func (m *Manager) provisionRunner(ctx context.Context, runner *Runner, p *pool.Pool) {
	m.log.Info().Str("runner", runner.ID).Str("pool", p.Config.Name).Msg("Provisioning runner")

	// Update state to provisioning
	m.updateState(runner.ID, StateProvisioning)

	// Get backend
	b, err := m.backends.Get(p.Config.Backend)
	if err != nil {
		m.failRunner(runner.ID, fmt.Sprintf("backend not found: %s", err))
		return
	}

	// Create instance
	spec := types.InstanceSpec{
		Name:     runner.Name,
		Image:    p.Config.Instance.Image,
		Arch:     p.Config.Instance.Arch,
		CPUs:     p.Config.Instance.CPUs,
		MemoryMB: p.Config.Instance.MemoryMB,
		DiskGB:   p.Config.Instance.DiskGB,
		Nested:   p.Config.Instance.Nested,
	}

	instance, err := b.Create(ctx, spec)
	if err != nil {
		m.failRunner(runner.ID, fmt.Sprintf("failed to create instance: %s", err))
		return
	}

	// Update instance ID
	m.mu.Lock()
	if r, ok := m.runners[runner.ID]; ok {
		r.InstanceID = instance.ID
	}
	m.mu.Unlock()

	// Persist the instance ID so the instance can be cleaned up after a restart
	if storeRunner, err := m.store.GetRunner(runner.ID); err == nil && storeRunner != nil {
		storeRunner.InstanceID = sql.NullString{String: instance.ID, Valid: true}
		if err := m.store.UpdateRunner(storeRunner); err != nil {
			m.log.Error().Err(err).Str("runner", runner.ID).Msg("Failed to save instance ID")
		}
	}

	// Wait for instance to be ready
	if err := b.WaitForReady(ctx, instance.ID, 5*time.Minute); err != nil {
		m.failRunner(runner.ID, fmt.Sprintf("instance not ready: %s", err))
		return
	}

	// Update state to registering
	m.updateState(runner.ID, StateRegistering)

	// Install and configure runner
	if err := m.installRunner(ctx, b, instance.ID, runner, p.Config.Instance.Nested); err != nil {
		m.failRunner(runner.ID, fmt.Sprintf("failed to install runner: %s", err))
		return
	}

	// Start runner
	if err := m.startRunner(ctx, b, instance.ID); err != nil {
		m.failRunner(runner.ID, fmt.Sprintf("failed to start runner: %s", err))
		return
	}

	// Update state to idle
	m.updateState(runner.ID, StateIdle)
	m.log.Info().Str("runner", runner.ID).Msg("Runner ready")
}

// dockerInstallScript installs Docker for nested containers when it is missing.
const dockerInstallScript = `#!/bin/bash
set -e
command -v docker >/dev/null 2>&1 || curl -fsSL https://get.docker.com | sh
`

// installScript downloads the runner build matching the instance architecture.
const installScript = `#!/bin/bash
set -e
case "$(uname -m)" in
  x86_64) RUNNER_ARCH=x64 ;;
  aarch64|arm64) RUNNER_ARCH=arm64 ;;
  armv7l|armv6l) RUNNER_ARCH=arm ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
RUNNER_TARBALL="actions-runner-linux-${RUNNER_ARCH}-2.311.0.tar.gz"
cd /home/runner || cd /root
mkdir -p actions-runner && cd actions-runner
curl -o "${RUNNER_TARBALL}" -L "https://github.com/actions/runner/releases/download/v2.311.0/${RUNNER_TARBALL}"
tar xzf "./${RUNNER_TARBALL}"
./bin/installdependencies.sh || true
`

func (m *Manager) installRunner(ctx context.Context, b types.Backend, instanceID string, runner *Runner, nested bool) error {
	// Install Docker for nested containers
	if nested {
		result, err := b.Exec(ctx, instanceID, []string{"bash", "-c", dockerInstallScript}, nil)
		if err != nil {
			return fmt.Errorf("docker install script failed: %w", err)
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("docker install script failed with exit code %d: %s", result.ExitCode, result.Stderr)
		}
	}

	// Download and install runner
	result, err := b.Exec(ctx, instanceID, []string{"bash", "-c", installScript}, nil)
	if err != nil {
		return fmt.Errorf("install script failed: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("install script failed with exit code %d: %s", result.ExitCode, result.Stderr)
	}

	// Configure runner with JIT config if available
	if runner.JITConfig != "" {
		configScript := fmt.Sprintf(`#!/bin/bash
set -e
cd /home/runner/actions-runner || cd /root/actions-runner
echo '%s' | base64 -d > .runner
`, runner.JITConfig)

		result, err = b.Exec(ctx, instanceID, []string{"bash", "-c", configScript}, nil)
		if err != nil {
			return fmt.Errorf("config script failed: %w", err)
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("config script failed with exit code %d: %s", result.ExitCode, result.Stderr)
		}
	}

	return nil
}

// startScript starts the runner in the background. Its output is detached so
// that exec transports such as SSH return instead of waiting on the runner.
const startScript = `#!/bin/bash
cd /home/runner/actions-runner || cd /root/actions-runner
nohup ./run.sh >/dev/null 2>&1 </dev/null &
`

func (m *Manager) startRunner(ctx context.Context, b types.Backend, instanceID string) error {
	result, err := b.Exec(ctx, instanceID, []string{"bash", "-c", startScript}, nil)
	if err != nil {
		return fmt.Errorf("start script failed: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("start script failed with exit code %d: %s", result.ExitCode, result.Stderr)
	}
	return nil
}

func (m *Manager) updateState(runnerID string, state State) {
	m.mu.Lock()
	runner, ok := m.runners[runnerID]
	if ok {
		runner.State = state
		runner.UpdatedAt = time.Now()
	}
	m.mu.Unlock()

	// Update store
	if ok {
		storeRunner, err := m.store.GetRunner(runnerID)
		if err == nil && storeRunner != nil {
			storeRunner.State = string(state)
			m.store.UpdateRunner(storeRunner)
		}
	}
}

func (m *Manager) failRunner(runnerID string, message string) {
	m.log.Error().Str("runner", runnerID).Msg(message)

	// Record the reason so it stays visible after the runner is cleaned up
	data, _ := json.Marshal(map[string]string{"error": message})
	if err := m.store.AddEvent("runner_failed", "runner", runnerID, string(data), "system"); err != nil {
		m.log.Error().Err(err).Str("runner", runnerID).Msg("Failed to record runner failure")
	}

	m.mu.Lock()
	runner, ok := m.runners[runnerID]
	if ok {
		runner.State = StateFailed
		runner.ErrorMessage = message
		runner.UpdatedAt = time.Now()
	}
	m.mu.Unlock()

	// Update store
	if ok {
		storeRunner, err := m.store.GetRunner(runnerID)
		if err == nil && storeRunner != nil {
			storeRunner.State = string(StateFailed)
			storeRunner.ErrorMessage = sql.NullString{String: message, Valid: true}
			m.store.UpdateRunner(storeRunner)
		}
	}
}

func (m *Manager) forceCleanup(ctx context.Context, runnerID string) {
	m.mu.RLock()
	runner, ok := m.runners[runnerID]
	m.mu.RUnlock()

	var instanceID, backendName string
	if ok {
		instanceID, backendName = runner.InstanceID, runner.BackendType
	} else {
		// Fall back to the store for runners left over from a previous run
		storeRunner, err := m.store.GetRunner(runnerID)
		if err != nil || storeRunner == nil {
			return
		}
		instanceID, backendName = storeRunner.InstanceID.String, storeRunner.BackendType
	}

	// Try to delete instance
	if instanceID != "" {
		b, err := m.backends.Get(backendName)
		if err == nil {
			b.Delete(ctx, instanceID, true)
		}
	}

	// Delete from store
	m.store.DeleteRunner(runnerID)

	// Remove from memory
	m.mu.Lock()
	delete(m.runners, runnerID)
	m.mu.Unlock()
}

// Get returns a runner by ID.
func (m *Manager) Get(id string) *Runner {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.runners[id]
}

// List returns runners matching the given criteria.
func (m *Manager) List(poolID, state string) ([]*Runner, error) {
	runners, err := m.store.ListRunners(poolID, state)
	if err != nil {
		return nil, err
	}

	result := make([]*Runner, 0, len(runners))
	for _, r := range runners {
		result = append(result, &Runner{
			ID:             r.ID,
			Name:           r.Name,
			PoolID:         r.PoolID,
			BackendType:    r.BackendType,
			InstanceID:     r.InstanceID.String,
			GitHubRunnerID: r.GitHubRunnerID.Int64,
			State:          State(r.State),
			CurrentJobID:   r.CurrentJobID.Int64,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.UpdatedAt,
		})
	}
	return result, nil
}

// Delete terminates a runner.
func (m *Manager) Delete(ctx context.Context, id string) error {
	m.mu.RLock()
	runner, ok := m.runners[id]
	m.mu.RUnlock()

	if !ok {
		return fmt.Errorf("runner not found: %s", id)
	}

	m.updateState(id, StateTerminating)

	// Delete instance
	if runner.InstanceID != "" {
		b, err := m.backends.Get(runner.BackendType)
		if err == nil {
			if err := b.Delete(ctx, runner.InstanceID, true); err != nil {
				m.log.Error().Err(err).Str("runner", id).Msg("Failed to delete instance")
			}
		}
	}

	// Deregister from GitHub
	if runner.GitHubRunnerID > 0 && m.ghClient != nil {
		if err := m.ghClient.RemoveRunner(ctx, runner.GitHubRunnerID); err != nil {
			m.log.Error().Err(err).Str("runner", id).Msg("Failed to deregister runner")
		}
	}

	// Update state
	m.updateState(id, StateCompleted)

	// Remove from memory and store
	m.mu.Lock()
	delete(m.runners, id)
	m.mu.Unlock()
	m.store.DeleteRunner(id)

	m.log.Info().Str("runner", id).Msg("Runner deleted")
	return nil
}

// GetLogs returns logs for a runner.
func (m *Manager) GetLogs(ctx context.Context, id string) (string, error) {
	logs, err := m.store.GetRunnerLogs(id, time.Time{})
	if err != nil {
		return "", err
	}
	return strings.Join(logs, "\n"), nil
}

// MarkBusy marks a runner as busy with a job.
func (m *Manager) MarkBusy(id string, jobID int64) {
	m.mu.Lock()
	if runner, ok := m.runners[id]; ok {
		runner.State = StateBusy
		runner.CurrentJobID = jobID
		runner.UpdatedAt = time.Now()
	}
	m.mu.Unlock()

	storeRunner, err := m.store.GetRunner(id)
	if err == nil && storeRunner != nil {
		storeRunner.State = string(StateBusy)
		storeRunner.CurrentJobID = sql.NullInt64{Int64: jobID, Valid: true}
		storeRunner.BusyAt = sql.NullTime{Time: time.Now(), Valid: true}
		m.store.UpdateRunner(storeRunner)
	}
}

// MarkIdle marks a runner as idle after completing a job.
func (m *Manager) MarkIdle(id string) {
	m.mu.Lock()
	if runner, ok := m.runners[id]; ok {
		runner.State = StateIdle
		runner.CurrentJobID = 0
		runner.UpdatedAt = time.Now()
	}
	m.mu.Unlock()

	storeRunner, err := m.store.GetRunner(id)
	if err == nil && storeRunner != nil {
		storeRunner.State = string(StateIdle)
		storeRunner.CurrentJobID = sql.NullInt64{}
		m.store.UpdateRunner(storeRunner)
	}
}

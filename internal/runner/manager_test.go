package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func setupManagerTest(t *testing.T) (*Manager, *store.Store) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	pools := []config.PoolConfig{
		{
			Name:       "test-pool",
			Backend:    "test-backend",
			Labels:     []string{"self-hosted", "linux"},
			MaxRunners: 10,
			Instance: config.InstanceConfig{
				Image:    "ubuntu:22.04",
				CPUs:     2,
				MemoryMB: 4096,
				DiskGB:   50,
			},
		},
	}

	log := logging.New("debug")
	poolMgr := pool.NewManager(pools, s, log)
	m := NewManager(s, nil, Providers{}, poolMgr, Options{}, log)

	return m, s
}

func TestNewManager(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	if m == nil {
		t.Fatal("Expected manager, got nil")
	}
	if m.store == nil {
		t.Error("Expected store to be set")
	}
	if m.runnerVersion == "" {
		t.Error("Expected a default runner version")
	}
}

func TestManagerStartStop(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := m.Start(ctx); err != nil {
		t.Fatalf("Failed to start: %v", err)
	}

	// Start again should be no-op
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Second start failed: %v", err)
	}

	m.Stop()

	// Stop again should be no-op
	m.Stop()
}

func TestManagerGetNil(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	runner := m.Get("nonexistent")
	if runner != nil {
		t.Error("Expected nil for nonexistent runner")
	}
}

func TestManagerList(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	// Add some runners to the store
	if err := s.CreateRunner(&store.Runner{
		ID:          "r1",
		Name:        "runner-1",
		PoolID:      "test-pool",
		BackendType: "test-backend",
		State:       "idle",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRunner(&store.Runner{
		ID:          "r2",
		Name:        "runner-2",
		PoolID:      "test-pool",
		BackendType: "test-backend",
		State:       "busy",
	}); err != nil {
		t.Fatal(err)
	}

	runners, err := m.List("", "")
	if err != nil {
		t.Fatalf("Failed to list runners: %v", err)
	}
	if len(runners) != 2 {
		t.Errorf("Expected 2 runners, got %d", len(runners))
	}

	// Filter by pool
	runners, err = m.List("test-pool", "")
	if err != nil {
		t.Fatalf("Failed to list runners: %v", err)
	}
	if len(runners) != 2 {
		t.Errorf("Expected 2 runners, got %d", len(runners))
	}

	// Filter by state
	runners, err = m.List("", "idle")
	if err != nil {
		t.Fatalf("Failed to list runners: %v", err)
	}
	if len(runners) != 1 {
		t.Errorf("Expected 1 idle runner, got %d", len(runners))
	}
}

func TestManagerGetLogs(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	// Add a runner and some logs
	if err := s.CreateRunner(&store.Runner{
		ID:     "r1",
		Name:   "runner-1",
		PoolID: "test-pool",
		State:  "idle",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRunnerLog("r1", "info", "log line 1", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRunnerLog("r1", "info", "log line 2", 0); err != nil {
		t.Fatal(err)
	}

	logs, err := m.GetLogs(context.Background(), "r1")
	if err != nil {
		t.Fatalf("Failed to get logs: %v", err)
	}
	if logs == "" {
		t.Error("Expected non-empty logs")
	}
}

func TestStateConstants(t *testing.T) {
	tests := []struct {
		state    State
		expected string
	}{
		{StatePending, "pending"},
		{StateProvisioning, "provisioning"},
		{StateRegistering, "registering"},
		{StateIdle, "idle"},
		{StateBusy, "busy"},
		{StateDraining, "draining"},
		{StateTerminating, "terminating"},
		{StateCompleted, "completed"},
		{StateFailed, "failed"},
	}

	for _, tt := range tests {
		if string(tt.state) != tt.expected {
			t.Errorf("State %s != %s", tt.state, tt.expected)
		}
	}
}

func TestManagerDeleteNotFound(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	err := m.Delete(context.Background(), "nonexistent")
	if err == nil {
		t.Error("Expected error for nonexistent runner")
	}
}

func TestManagerCleanupLoop(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// Start should launch cleanup loop
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// Wait for context to cancel and loop to exit
	time.Sleep(150 * time.Millisecond)

	m.Stop()
}

func TestMain(m *testing.M) {
	// Many tests put a path into a script in the place of one without such characters
	if strings.ContainsAny(os.TempDir(), " '") {
		_ = os.Setenv("TMPDIR", "/tmp")
	}
	os.Exit(m.Run())
}

func TestInstallScriptArch(t *testing.T) {
	if strings.Contains(installScript, "linux-x64-") {
		t.Error("Expected install script not to hardcode the x64 tarball")
	}
	for _, want := range []string{"aarch64|arm64) RUNNER_ARCH=arm64", "x86_64) RUNNER_ARCH=x64", "actions-runner-linux-${RUNNER_ARCH}-"} {
		if !strings.Contains(installScript, want) {
			t.Errorf("Expected install script to contain %q", want)
		}
	}
}

func TestCleanupStaleRunnersRemovesOldFailed(t *testing.T) {
	m, s := setupManagerTest(t)
	defer s.Close()

	coord, err := backend.NewCoordinator(nil, metrics.New(), logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	m.backends = coord

	old := time.Now().Add(-10 * time.Minute)
	if err := s.CreateRunner(&store.Runner{ID: "old-failed", Name: "old-failed", PoolID: "test-pool", BackendType: "test-backend", State: "failed", CreatedAt: old, UpdatedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRunner(&store.Runner{ID: "new-failed", Name: "new-failed", PoolID: "test-pool", BackendType: "test-backend", State: "failed", CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	m.check(context.Background())
	m.wg.Wait()

	if r, _ := s.GetRunner("old-failed"); r != nil {
		t.Error("Expected old failed runner to be removed")
	}
	if r, _ := s.GetRunner("new-failed"); r == nil {
		t.Error("Expected recent failed runner to be kept")
	}
}

func TestInstanceSpec_Options(t *testing.T) {
	spec := instanceSpec("r", config.PoolConfig{Instance: config.InstanceConfig{
		Network: "runners", Profiles: []string{"default", "gpu"}, PidsLimit: 4096, ShmMB: 1024,
		DiskMBPerSecond: 200, NetworkMbitPerSecond: 100,
	}})
	if spec.Network != "runners" || !slices.Equal(spec.Profiles, []string{"default", "gpu"}) || spec.PidsLimit != 4096 || spec.ShmMB != 1024 ||
		spec.DiskMBPerSecond != 200 || spec.NetworkMbitPerSecond != 100 {
		t.Errorf("Expected the options of the pool, got %+v", spec)
	}
}

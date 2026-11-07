package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type mockRunnerCreator struct {
	mu             sync.Mutex
	runnersCreated []string
	idleMarked     []string
	createErr      error
}

func (m *mockRunnerCreator) CreateRunner(ctx context.Context, poolName string, jitConfig string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.createErr != nil {
		return "", m.createErr
	}

	id := "runner-" + poolName
	m.runnersCreated = append(m.runnersCreated, id)
	return id, nil
}

func (m *mockRunnerCreator) MarkIdle(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.idleMarked = append(m.idleMarked, id)
}

func (m *mockRunnerCreator) getCreatedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.runnersCreated)
}

func (m *mockRunnerCreator) getIdleMarkedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.idleMarked)
}

func setupTest(t *testing.T) (*Dispatcher, *mockRunnerCreator, *pool.Manager, *store.Store) {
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
			Enabled:    true,
		},
	}

	log := logging.New("debug")
	poolMgr := pool.NewManager(pools, s, log)

	mock := &mockRunnerCreator{}
	d := New(5, 100, mock, poolMgr, log)

	return d, mock, poolMgr, s
}

func TestNew(t *testing.T) {
	d, _, _, s := setupTest(t)
	defer s.Close()

	if d == nil {
		t.Fatal("Expected dispatcher, got nil")
	}
	if d.maxConcurrent != 5 {
		t.Errorf("Expected maxConcurrent=5, got %d", d.maxConcurrent)
	}
}

func TestStartStop(t *testing.T) {
	d, _, _, s := setupTest(t)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatalf("Failed to start: %v", err)
	}

	// Start again should be no-op
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Second start failed: %v", err)
	}

	d.Stop()

	// Stop again should be no-op
	d.Stop()
}

func TestDispatch(t *testing.T) {
	d, mock, _, s := setupTest(t)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}

	job := &types.Job{
		ID:          1,
		GitHubJobID: 12345,
		Labels:      []string{"self-hosted", "linux"},
		Repository:  "owner/repo",
	}

	d.Dispatch(job)

	// Wait for job to be processed
	time.Sleep(100 * time.Millisecond)

	if mock.getCreatedCount() != 1 {
		t.Errorf("Expected 1 runner created, got %d", mock.getCreatedCount())
	}

	d.Stop()
}

func TestDispatch_SpillsOverToPoolWithCapacity(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	labels := []string{"self-hosted", "linux", "arm64"}
	pools := []config.PoolConfig{
		{Name: "pi-a", Backend: "pi1", Labels: labels, MaxRunners: 1, Enabled: true},
		{Name: "pi-b", Backend: "pi2", Labels: labels, MaxRunners: 1, Enabled: true},
	}

	// Fill pi-a so the job must go to pi-b
	s.CreateRunner(&store.Runner{
		ID:          "r1",
		Name:        "r1",
		PoolID:      "pi-a",
		BackendType: "incus-container",
		State:       "busy",
	})

	log := logging.New("debug")
	mock := &mockRunnerCreator{}
	d := New(1, 100, mock, pool.NewManager(pools, s, log), log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}

	d.Dispatch(&types.Job{
		ID:          1,
		GitHubJobID: 12345,
		Labels:      labels,
		Repository:  "owner/repo",
	})

	// Wait for job to be processed
	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	created := append([]string(nil), mock.runnersCreated...)
	mock.mu.Unlock()

	if len(created) != 1 || created[0] != "runner-pi-b" {
		t.Errorf("Expected runner created in pi-b, got %v", created)
	}

	d.Stop()
}

func TestDispatch_GlobalRunnerLimit(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	labels := []string{"self-hosted", "linux"}
	pools := []config.PoolConfig{
		{Name: "pool-a", Backend: "b1", Labels: labels, MaxRunners: 10, Enabled: true},
		{Name: "pool-b", Backend: "b2", Labels: labels, MaxRunners: 10, Enabled: true},
	}

	// One active runner fills the global limit, failed runners do not count
	s.CreateRunner(&store.Runner{ID: "r1", Name: "r1", PoolID: "pool-a", BackendType: "b1", State: "busy"})
	s.CreateRunner(&store.Runner{ID: "r2", Name: "r2", PoolID: "pool-b", BackendType: "b2", State: "failed"})

	log := logging.New("debug")
	mock := &mockRunnerCreator{}
	d := New(1, 1, mock, pool.NewManager(pools, s, log), log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}

	d.Dispatch(&types.Job{
		ID:          1,
		GitHubJobID: 12345,
		Labels:      labels,
		Repository:  "owner/repo",
	})

	// Wait for job to be processed
	time.Sleep(100 * time.Millisecond)

	if mock.getCreatedCount() != 0 {
		t.Errorf("Expected no runners created at the global limit, got %d", mock.getCreatedCount())
	}

	d.Stop()
}

func TestDispatch_NoMatchingPool(t *testing.T) {
	d, mock, _, s := setupTest(t)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}

	job := &types.Job{
		ID:          1,
		GitHubJobID: 12345,
		Labels:      []string{"self-hosted", "windows"}, // No matching pool
		Repository:  "owner/repo",
	}

	d.Dispatch(job)

	time.Sleep(100 * time.Millisecond)

	if mock.getCreatedCount() != 0 {
		t.Errorf("Expected 0 runners created, got %d", mock.getCreatedCount())
	}

	d.Stop()
}

func TestCompleteJob(t *testing.T) {
	d, mock, _, s := setupTest(t)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}

	job := &types.Job{
		ID:          1,
		GitHubJobID: 12345,
		Labels:      []string{"self-hosted", "linux"},
	}

	d.Dispatch(job)
	time.Sleep(100 * time.Millisecond)

	// Complete the job
	d.CompleteJob(12345)
	time.Sleep(50 * time.Millisecond)

	if mock.getIdleMarkedCount() != 1 {
		t.Errorf("Expected 1 runner marked idle, got %d", mock.getIdleMarkedCount())
	}

	d.Stop()
}

func TestCompleteJob_NotFound(t *testing.T) {
	d, mock, _, s := setupTest(t)
	defer s.Close()

	// Complete job that doesn't exist
	d.CompleteJob(99999)

	if mock.getIdleMarkedCount() != 0 {
		t.Errorf("Expected 0 runners marked idle, got %d", mock.getIdleMarkedCount())
	}
}

func TestGetActiveJobs(t *testing.T) {
	d, _, _, s := setupTest(t)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if d.GetActiveJobs() != 0 {
		t.Errorf("Expected 0 active jobs initially")
	}

	job := &types.Job{
		ID:          1,
		GitHubJobID: 12345,
		Labels:      []string{"self-hosted", "linux"},
	}

	d.Dispatch(job)
	time.Sleep(100 * time.Millisecond)

	if d.GetActiveJobs() != 1 {
		t.Errorf("Expected 1 active job, got %d", d.GetActiveJobs())
	}

	d.Stop()
}

func TestGetQueueSize(t *testing.T) {
	d, _, _, s := setupTest(t)
	defer s.Close()

	// Don't start dispatcher to keep jobs in queue
	if d.GetQueueSize() != 0 {
		t.Errorf("Expected 0 queue size initially")
	}

	for i := 0; i < 5; i++ {
		job := &types.Job{
			ID:          int64(i),
			GitHubJobID: int64(i + 100),
			Labels:      []string{"self-hosted", "linux"},
		}
		d.Dispatch(job)
	}

	if d.GetQueueSize() != 5 {
		t.Errorf("Expected 5 in queue, got %d", d.GetQueueSize())
	}
}

func TestDispatch_QueueFull(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, _ := store.New(dbPath)
	defer s.Close()

	pools := []config.PoolConfig{
		{Name: "test", Backend: "b", Labels: []string{"test"}, MaxRunners: 10, Enabled: true},
	}

	log := logging.New("debug")
	poolMgr := pool.NewManager(pools, s, log)

	// Create dispatcher with tiny queue
	mock := &mockRunnerCreator{}
	d := &Dispatcher{
		maxConcurrent: 1,
		runnerCreator: mock,
		poolMgr:       poolMgr,
		log:           log,
		jobQueue:      make(chan *types.Job, 1), // Queue of 1
		stopCh:        make(chan struct{}),
		activeJobs:    make(map[int64]string),
	}

	// Fill queue
	d.Dispatch(&types.Job{ID: 1, GitHubJobID: 1})

	// This should log warning about full queue
	d.Dispatch(&types.Job{ID: 2, GitHubJobID: 2})

	if d.GetQueueSize() != 1 {
		t.Errorf("Expected queue size 1, got %d", d.GetQueueSize())
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

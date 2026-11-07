package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("Failed to create store: %v", err)
	}
	defer s.Close()

	// Verify tables exist
	tables := []string{"runners", "jobs", "pools", "runner_logs", "events", "api_tokens"}
	for _, table := range tables {
		var count int
		err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count)
		if err != nil {
			t.Errorf("Table %s does not exist: %v", table, err)
		}
	}
}

func TestRunner_CRUD(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Create
	runner := &Runner{
		ID:          "test-id-1",
		Name:        "test-runner-1",
		PoolID:      "pool-1",
		BackendType: "orbstack",
		State:       "pending",
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	if err := s.CreateRunner(runner); err != nil {
		t.Fatalf("Failed to create runner: %v", err)
	}

	// Read
	retrieved, err := s.GetRunner("test-id-1")
	if err != nil {
		t.Fatalf("Failed to get runner: %v", err)
	}
	if retrieved == nil {
		t.Fatal("Expected runner, got nil")
	}
	if retrieved.Name != "test-runner-1" {
		t.Errorf("Expected name=test-runner-1, got %s", retrieved.Name)
	}

	// Update
	retrieved.State = "running"
	retrieved.InstanceID = sql.NullString{String: "instance-123", Valid: true}
	if err := s.UpdateRunner(retrieved); err != nil {
		t.Fatalf("Failed to update runner: %v", err)
	}

	updated, _ := s.GetRunner("test-id-1")
	if updated.State != "running" {
		t.Errorf("Expected state=running, got %s", updated.State)
	}
	if updated.InstanceID.String != "instance-123" {
		t.Errorf("Expected instance_id=instance-123, got %s", updated.InstanceID.String)
	}

	// List
	runners, err := s.ListRunners("", "")
	if err != nil {
		t.Fatalf("Failed to list runners: %v", err)
	}
	if len(runners) != 1 {
		t.Errorf("Expected 1 runner, got %d", len(runners))
	}

	// List with filter
	runners, err = s.ListRunners("pool-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(runners) != 1 {
		t.Errorf("Expected 1 runner for pool-1, got %d", len(runners))
	}

	runners, err = s.ListRunners("", "running")
	if err != nil {
		t.Fatal(err)
	}
	if len(runners) != 1 {
		t.Errorf("Expected 1 running runner, got %d", len(runners))
	}

	// Delete
	if err := s.DeleteRunner("test-id-1"); err != nil {
		t.Fatalf("Failed to delete runner: %v", err)
	}

	deleted, _ := s.GetRunner("test-id-1")
	if deleted != nil {
		t.Error("Expected runner to be deleted")
	}
}

func TestGetRunner_NotFound(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	r, err := s.GetRunner("nonexistent")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if r != nil {
		t.Error("Expected nil for nonexistent runner")
	}
}

func TestJob_CRUD(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	job := &Job{
		GitHubJobID: 12345,
		GitHubRunID: sql.NullInt64{Int64: 67890, Valid: true},
		PoolID:      "pool-1",
		Repository:  sql.NullString{String: "owner/repo", Valid: true},
		Status:      "queued",
		QueuedAt:    time.Now(),
	}

	if err := s.CreateJob(job); err != nil {
		t.Fatalf("Failed to create job: %v", err)
	}

	if job.ID == 0 {
		t.Error("Expected job ID to be set")
	}

	// Update
	job.Status = "completed"
	job.CompletedAt = sql.NullTime{Time: time.Now(), Valid: true}
	if err := s.UpdateJob(job); err != nil {
		t.Fatalf("Failed to update job: %v", err)
	}

	// List
	jobs, err := s.ListJobs(time.Now().Add(-time.Hour), "")
	if err != nil {
		t.Fatalf("Failed to list jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Errorf("Expected 1 job, got %d", len(jobs))
	}

	// List with pool filter
	jobs, err = s.ListJobs(time.Now().Add(-time.Hour), "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Errorf("Expected 1 job for pool-1, got %d", len(jobs))
	}
}

func TestPoolState(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Insert
	ps := &PoolState{
		Name:           "test-pool",
		Enabled:        true,
		CurrentRunners: 5,
	}

	if err := s.UpsertPoolState(ps); err != nil {
		t.Fatalf("Failed to upsert pool state: %v", err)
	}

	// Get
	retrieved, err := s.GetPoolState("test-pool")
	if err != nil {
		t.Fatalf("Failed to get pool state: %v", err)
	}
	if retrieved.CurrentRunners != 5 {
		t.Errorf("Expected 5 runners, got %d", retrieved.CurrentRunners)
	}

	// Update (upsert)
	ps.CurrentRunners = 10
	if err := s.UpsertPoolState(ps); err != nil {
		t.Fatalf("Failed to upsert pool state: %v", err)
	}

	updated, _ := s.GetPoolState("test-pool")
	if updated.CurrentRunners != 10 {
		t.Errorf("Expected 10 runners, got %d", updated.CurrentRunners)
	}

	// Get nonexistent
	missing, err := s.GetPoolState("nonexistent")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if missing != nil {
		t.Error("Expected nil for nonexistent pool")
	}
}

func TestCountActiveRunners(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	runners := []struct{ id, pool, state string }{
		{"a", "pool-1", "idle"},
		{"b", "pool-1", "failed"},
		{"c", "pool-1", "completed"},
		{"d", "pool-2", "busy"},
	}
	for _, r := range runners {
		s.CreateRunner(&Runner{ID: r.id, Name: r.id, PoolID: r.pool, BackendType: "incus-container", State: r.state, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	}

	total, err := s.CountActiveRunners("")
	if err != nil {
		t.Fatalf("Failed to count runners: %v", err)
	}
	if total != 2 {
		t.Errorf("Expected 2 active runners, got %d", total)
	}

	pool1, err := s.CountActiveRunners("pool-1")
	if err != nil {
		t.Fatalf("Failed to count runners: %v", err)
	}
	if pool1 != 1 {
		t.Errorf("Expected 1 active runner in pool-1, got %d", pool1)
	}
}

func TestCountRunnersByState(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Create runners with different states
	states := []string{"pending", "running", "running", "idle"}
	for i, state := range states {
		r := &Runner{
			ID:          "id-" + string(rune('a'+i)),
			Name:        "runner-" + string(rune('a'+i)),
			PoolID:      "pool-1",
			BackendType: "orbstack",
			State:       state,
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
		}
		s.CreateRunner(r)
	}

	counts, err := s.CountRunnersByState("pool-1")
	if err != nil {
		t.Fatalf("Failed to count runners: %v", err)
	}

	if counts["pending"] != 1 {
		t.Errorf("Expected 1 pending, got %d", counts["pending"])
	}
	if counts["running"] != 2 {
		t.Errorf("Expected 2 running, got %d", counts["running"])
	}
	if counts["idle"] != 1 {
		t.Errorf("Expected 1 idle, got %d", counts["idle"])
	}
}

func TestRunnerLogs(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Add logs
	if err := s.AddRunnerLog("runner-1", "info", "Starting"); err != nil {
		t.Fatalf("Failed to add log: %v", err)
	}
	if err := s.AddRunnerLog("runner-1", "debug", "Processing"); err != nil {
		t.Fatalf("Failed to add log: %v", err)
	}

	// Get logs
	logs, err := s.GetRunnerLogs("runner-1", time.Time{})
	if err != nil {
		t.Fatalf("Failed to get logs: %v", err)
	}
	if len(logs) != 2 {
		t.Errorf("Expected 2 logs, got %d", len(logs))
	}
}

func TestAddEvent(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.AddEvent("runner.created", "runner", "runner-1", `{"pool":"pool-1"}`, "system"); err != nil {
		t.Fatalf("Failed to add event: %v", err)
	}

	// Verify event was added
	var count int
	s.db.QueryRow("SELECT COUNT(*) FROM events").Scan(&count)
	if count != 1 {
		t.Errorf("Expected 1 event, got %d", count)
	}
}

func TestCleanupOldData(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Add old log
	_, err = s.db.Exec(`INSERT INTO runner_logs (runner_id, level, message, timestamp) VALUES (?, ?, ?, ?)`,
		"runner-1", "info", "old message", time.Now().AddDate(0, 0, -10))
	if err != nil {
		t.Fatal(err)
	}

	// Add recent log
	s.AddRunnerLog("runner-1", "info", "recent message")

	// Cleanup with 7 day retention
	if err := s.CleanupOldData(7, 30); err != nil {
		t.Fatalf("Failed to cleanup: %v", err)
	}

	logs, _ := s.GetRunnerLogs("runner-1", time.Time{})
	if len(logs) != 1 {
		t.Errorf("Expected 1 log after cleanup, got %d", len(logs))
	}
}

func TestNew_InvalidPath(t *testing.T) {
	// Try to create database in a directory that doesn't exist
	_, err := New("/nonexistent/directory/test.db")
	if err == nil {
		t.Error("Expected error for invalid path")
	}
}

func TestDB(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	db := s.DB()
	if db == nil {
		t.Error("Expected non-nil database connection")
	}
}

func TestClose(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Close(); err != nil {
		t.Errorf("Failed to close: %v", err)
	}

	// Verify connection is closed
	err = s.db.Ping()
	if err == nil {
		t.Error("Expected error after close")
	}
}

func TestCreateRunner_DuplicateName(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	runner := &Runner{
		ID:          "id-1",
		Name:        "same-name",
		PoolID:      "pool-1",
		BackendType: "orbstack",
		State:       "pending",
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	s.CreateRunner(runner)

	runner2 := &Runner{
		ID:          "id-2",
		Name:        "same-name",
		PoolID:      "pool-1",
		BackendType: "orbstack",
		State:       "pending",
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	err = s.CreateRunner(runner2)
	if err == nil {
		t.Error("Expected error for duplicate name")
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

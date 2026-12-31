package store

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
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
		{"with-instance", "pool-2", "failed"},
	}
	for _, r := range runners {
		if err := s.CreateRunner(&Runner{ID: r.id, Name: r.id, PoolID: r.pool, BackendType: "incus-container", State: r.state, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB().Exec("UPDATE runners SET instance_id = CASE id WHEN 'with-instance' THEN 'vm' ELSE '' END"); err != nil {
		t.Fatal(err)
	}

	total, err := s.CountActiveRunners("")
	if err != nil {
		t.Fatalf("Failed to count runners: %v", err)
	}
	if total != 3 {
		t.Errorf("Expected 3 active runners, got %d", total)
	}

	pool1, err := s.CountActiveRunners("pool-1")
	if err != nil {
		t.Fatalf("Failed to count runners: %v", err)
	}
	if pool1 != 1 {
		t.Errorf("Expected 1 active runner in pool-1, got %d", pool1)
	}
}

func TestCountRunners(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i, group := range []RunnerGroup{{"a", "idle"}, {"a", "busy"}, {"a", "busy"}, {"b", "busy"}} {
		id := string(rune('0' + i))
		if err := s.CreateRunner(&Runner{ID: id, Name: id, PoolID: group.PoolID, State: group.State}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.CountRunners()
	if err != nil {
		t.Fatal(err)
	}
	want := map[RunnerGroup]int{{"a", "idle"}: 1, {"a", "busy"}: 2, {"b", "busy"}: 1}
	if !maps.Equal(got, want) {
		t.Errorf("Expected %v, got %v", want, got)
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
		if err := s.CreateRunner(r); err != nil {
			t.Fatal(err)
		}
	}

	// An empty ID also means that there is no instance
	if _, err := s.DB().Exec("UPDATE runners SET instance_id = CASE id WHEN 'id-b' THEN 'vm' ELSE '' END WHERE id != 'id-a'"); err != nil {
		t.Fatal(err)
	}

	counts, err := s.CountRunnersByState("pool-1", "")
	if err != nil {
		t.Fatalf("Failed to count runners: %v", err)
	}

	want := map[string]StateCount{"pending": {Total: 1, ForJobs: 1}, "running": {Total: 2, WithInstances: 1, ForJobs: 2}, "idle": {Total: 1, ForJobs: 1}}
	if !maps.Equal(counts, want) {
		t.Errorf("Expected %v, got %v", want, counts)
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
	if err := s.AddRunnerLog("runner-1", "info", "Starting", 0); err != nil {
		t.Fatalf("Failed to add log: %v", err)
	}
	if err := s.AddRunnerLog("runner-1", "debug", "Processing", 0); err != nil {
		t.Fatalf("Failed to add log: %v", err)
	}

	// Get logs
	logs, err := s.ListRunnerLogs("runner-1", 0)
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
	if err := s.db.QueryRow("SELECT COUNT(*) FROM events").Scan(&count); err != nil {
		t.Fatal(err)
	}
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
	if err := s.AddRunnerLog("runner-1", "info", "recent message", 0); err != nil {
		t.Fatal(err)
	}

	// Cleanup with 7 day retention
	if err := s.CleanupOldData(context.Background(), 7, 30); err != nil {
		t.Fatalf("Failed to cleanup: %v", err)
	}

	logs, _ := s.ListRunnerLogs("runner-1", 0)
	if len(logs) != 1 {
		t.Errorf("Expected 1 log after cleanup, got %d", len(logs))
	}
}

// Text comparison of times goes wrong when their offsets differ. With zones at
// both ends, that shows in any local time zone.
var testZones = []*time.Location{
	time.FixedZone("", 14*60*60),
	time.UTC,
	time.FixedZone("", -12*60*60),
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustExec(t *testing.T, s *Store, query string, args ...interface{}) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func queryStrings(t *testing.T, s *Store, query string) []string {
	t.Helper()
	rows, err := s.db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		values = append(values, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return values
}

func TestCleanupOldData_TimeZones(t *testing.T) {
	s := newTestStore(t)

	insert := func(name string, logTime, jobTime interface{}) {
		mustExec(t, s, `INSERT INTO runner_logs (runner_id, message, timestamp) VALUES ('r', ?, ?)`, name, logTime)
		mustExec(t, s, `INSERT INTO events (event_type, timestamp) VALUES (?, ?)`, name, jobTime)
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, job_name, completed_at) VALUES (1, 'p', ?, ?)`, name, jobTime)
	}
	logCutoff := time.Now().AddDate(0, 0, -7)
	jobCutoff := time.Now().AddDate(0, 0, -30)
	for _, zone := range testZones {
		insert("old", logCutoff.Add(-30*time.Minute).In(zone), jobCutoff.Add(-30*time.Minute).In(zone))
		insert("new", logCutoff.Add(30*time.Minute).In(zone), jobCutoff.Add(30*time.Minute).In(zone))
	}
	// As CURRENT_TIMESTAMP stores it
	insert("old", logCutoff.Add(-30*time.Minute).UTC().Format(time.DateTime), jobCutoff.Add(-30*time.Minute).UTC().Format(time.DateTime))
	insert("new", logCutoff.Add(30*time.Minute).UTC().Format(time.DateTime), jobCutoff.Add(30*time.Minute).UTC().Format(time.DateTime))

	if err := s.CleanupOldData(context.Background(), 7, 30); err != nil {
		t.Fatal(err)
	}

	want := []string{"new", "new", "new", "new"}
	for _, query := range []string{"SELECT message FROM runner_logs", "SELECT event_type FROM events", "SELECT job_name FROM jobs"} {
		if got := queryStrings(t, s, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: expected %v, got %v", query, want, got)
		}
	}
}

func TestCleanupOldData_IncompleteJobs(t *testing.T) {
	s := newTestStore(t)

	now := time.Now()
	if err := s.CreateRunner(&Runner{ID: "present", Name: "present", State: "busy", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	insert := func(name, runnerID string, startedAt interface{}) {
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, job_name, queued_at, runner_id, started_at) VALUES (1, 'p', ?, ?, ?, ?)`,
			name, now.AddDate(0, 0, -100), runnerID, startedAt)
	}
	insert("runner gone", "gone", now.AddDate(0, 0, -6))
	insert("runner present", "present", now.AddDate(0, 0, -6))
	insert("may still run", "gone", now.AddDate(0, 0, -4))
	insert("start unknown", "gone", nil)

	// Longer than the retention
	if err := s.CleanupOldData(context.Background(), 1, 7); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(t, s, "SELECT job_name FROM jobs"); len(got) != 4 {
		t.Errorf("Expected all jobs within the retention to be kept, got %v", got)
	}

	if err := s.CleanupOldData(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	want := []string{"runner present", "may still run", "start unknown"}
	if got := queryStrings(t, s, "SELECT job_name FROM jobs ORDER BY id"); !reflect.DeepEqual(got, want) {
		t.Errorf("Expected %v, got %v", want, got)
	}
}

func TestCleanupOldData_UnknownJobs(t *testing.T) {
	s := newTestStore(t)
	for name, days := range map[string]int{"recent": 4, "old": 31} {
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, job_name, runner_id, status, started_at) VALUES (1, 'p', ?, 'gone', 'unknown', ?)`,
			name, time.Now().AddDate(0, 0, -days))
	}
	if err := s.CleanupOldData(context.Background(), 7, 30); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(t, s, "SELECT job_name FROM jobs"); !reflect.DeepEqual(got, []string{"recent"}) {
		t.Errorf("Expected only the recent job to be kept, got %v", got)
	}
}

// Older versions deleted runners without changing their jobs.
func TestNewLocked_JobsWithoutRunner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.CreateRunner(&Runner{ID: "present", Name: "present", State: "busy", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, j := range []struct {
		runner, status string
		completedAt    any
	}{{"gone", "in_progress", nil}, {"present", "in_progress", nil}, {"gone", "completed", now}, {"gone", "queued", nil}} {
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, runner_id, status, completed_at) VALUES (1, 'p', ?, ?, ?)`, j.runner, j.status, j.completedAt)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	check := func(open func() (*Store, error), want ...string) {
		t.Helper()
		s, err := open()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if got := queryStrings(t, s, "SELECT status FROM jobs ORDER BY id"); !reflect.DeepEqual(got, want) {
			t.Errorf("Expected %v, got %v", want, got)
		}
	}
	// Commands that run next to the server change nothing
	check(func() (*Store, error) { return New(path) }, "in_progress", "in_progress", "completed", "queued")
	check(func() (*Store, error) { return NewUnlocked(path) }, "in_progress", "in_progress", "completed", "queued")
	check(func() (*Store, error) { return NewLocked(path, logging.New("fatal")) }, "unknown", "in_progress", "completed", "queued")
}

// A command such as arvm token opens the database while something else writes to it.
func TestNew_DoesNotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('a', 'b', 0)`); err != nil {
		t.Fatal(err)
	}
	other, err := New(path)
	if err != nil {
		t.Fatalf("Expected no wait for the write lock, got %v", err)
	}
	other.Close()
}

// Both change together, or neither does.
func TestDeleteRunner_Jobs(t *testing.T) {
	s := newTestStore(t)
	now := time.Now()
	for _, id := range []string{"r1", "r2"} {
		if err := s.CreateRunner(&Runner{ID: id, Name: id, State: "busy", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, runner_id, status) VALUES (1, 'p', ?, 'in_progress')`, id)
	}
	mustExec(t, s, `CREATE TRIGGER refuse BEFORE DELETE ON runners BEGIN SELECT RAISE(FAIL, 'refused'); END`)
	if err := s.DeleteRunner("r1"); err == nil {
		t.Error("Expected an error")
	}
	statuses := func(want ...string) {
		t.Helper()
		if got := queryStrings(t, s, "SELECT status FROM jobs ORDER BY id"); !reflect.DeepEqual(got, want) {
			t.Errorf("Expected %v, got %v", want, got)
		}
	}
	statuses("in_progress", "in_progress")
	mustExec(t, s, `DROP TRIGGER refuse`)
	if err := s.DeleteRunner("r1"); err != nil {
		t.Fatal(err)
	}
	statuses("unknown", "in_progress")
	// Others still look for the end of the job
	if jobs, err := s.ListUnfinishedJobs(""); err != nil || len(jobs) != 2 {
		t.Errorf("Expected both jobs to be unfinished, got %v, %v", jobs, err)
	}
}

func TestCleanupOldData_Backlog(t *testing.T) {
	s := newTestStore(t)

	// Old rows with a recent one in between
	mustExec(t, s, `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO events (event_type, timestamp)
		SELECT iif(i = 700, 'new', 'old'), iif(i = 700, ?, ?) FROM n
	`, 2*cleanupBatchSize+1, time.Now(), time.Now().AddDate(0, 0, -31))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.CleanupOldData(canceled, 7, 30); err == nil {
		t.Error("Expected an error when canceled")
	}

	// Enough to mean "forever"
	if err := s.CleanupOldData(context.Background(), 999999999, 999999999); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(t, s, "SELECT event_type FROM events"); len(got) != 2*cleanupBatchSize+1 {
		t.Errorf("Expected a long retention to keep all events, got %d", len(got))
	}

	if err := s.CleanupOldData(context.Background(), 7, 30); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(t, s, "SELECT event_type FROM events"); !reflect.DeepEqual(got, []string{"new"}) {
		t.Errorf("Expected only the new event, got %d events", len(got))
	}
}

func TestListJobs_TimeZones(t *testing.T) {
	s := newTestStore(t)

	// Oldest to newest, 100ms apart, with the time of day going backwards
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for i, zone := range testZones {
		job := &Job{GitHubJobID: int64(i), PoolID: "p", Status: "completed", QueuedAt: base.Add(time.Duration(i) * 100 * time.Millisecond).In(zone)}
		if err := s.CreateJob(job); err != nil {
			t.Fatal(err)
		}
	}

	for _, zone := range testZones {
		for since, want := range map[time.Duration][]int64{
			0:                      {2, 1, 0},
			50 * time.Millisecond:  {2, 1},
			100 * time.Millisecond: {2, 1},
			200 * time.Millisecond: {2},
			time.Second:            nil,
		} {
			jobs, err := s.ListJobs(base.Add(since).In(zone), "p")
			if err != nil {
				t.Fatal(err)
			}
			var got []int64
			for _, job := range jobs {
				got = append(got, job.GitHubJobID)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("since +%s in %s: expected %v, got %v", since, zone, want, got)
			}
		}
	}
}

func TestListRunners_TimeZones(t *testing.T) {
	s := newTestStore(t)

	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for i, zone := range testZones {
		id := string(rune('a' + i))
		if err := s.CreateRunner(&Runner{ID: id, Name: id, CreatedAt: base.Add(time.Duration(i) * time.Minute).In(zone), UpdatedAt: base}); err != nil {
			t.Fatal(err)
		}
	}

	runners, err := s.ListRunners("", "")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, r := range runners {
		got += r.ID
	}
	if got != "cba" {
		t.Errorf("Expected the newest runners first, got %s", got)
	}
}

func TestListRunnerLogs_PagesByID(t *testing.T) {
	s := newTestStore(t)
	for _, message := range []string{"a\nb", "c", "d"} {
		if err := s.AddRunnerLog("r", "setup", message, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddRunnerLog("other", "setup", "x", 0); err != nil {
		t.Fatal(err)
	}

	logs, err := s.ListRunnerLogs("r", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || logs[0].Message != "a\nb" || time.Since(logs[0].Timestamp).Abs() > time.Minute {
		t.Fatalf("Unexpected logs: %+v", logs)
	}

	// Entries of the same second are not lost
	logs, err = s.ListRunnerLogs("r", logs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 || logs[0].Message != "c" || logs[1].Message != "d" {
		t.Errorf("Unexpected logs: %+v", logs)
	}
}

func TestSetJobStopped(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateRunner(&Runner{ID: "r", Name: "r", State: "busy"}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	for _, limit := range []string{"1h", ""} {
		before, err := s.GetRunner("r")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetJobStopped("r", limit, at); err != nil {
			t.Fatal(err)
		}
		// Another update with an older record must not change it
		if err := s.UpdateRunner(before); err != nil {
			t.Fatal(err)
		}
		r, err := s.GetRunner("r")
		if err != nil || r.JobStopLimit.String != limit || r.JobStoppedAt.Valid != (limit != "") || (limit != "" && !r.JobStoppedAt.Time.Equal(at)) {
			t.Errorf("Expected the limit %q, got %+v, %v", limit, r, err)
		}
	}
}

func TestAddRunnerLogOnce(t *testing.T) {
	s := newTestStore(t)
	for _, add := range []struct{ runner, level, message string }{
		{"r", "instance", "first"}, {"r", "instance", "second"}, {"r", "diag", "other level"}, {"r2", "instance", "other runner"},
	} {
		if err := s.AddRunnerLogOnce(add.runner, add.level, add.message); err != nil {
			t.Fatal(err)
		}
	}
	for runner, want := range map[string][]string{"r": {"first", "other level"}, "r2": {"other runner"}} {
		logs, err := s.ListRunnerLogs(runner, 0)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, l := range logs {
			got = append(got, l.Message)
		}
		if !slices.Equal(got, want) {
			t.Errorf("Expected %q for %s, got %q", want, runner, got)
		}
	}
}

func TestDeleteRunnerLogs(t *testing.T) {
	const all = "aaaa-1 diag, aaab-1 diag, aaaa-1 error, aaaa-2 diag, aaa diag"
	for prefix, want := range map[string]string{
		"aaaa":   "aaab-1 diag, aaaa-1 error, aaa diag",
		"aaaa-1": "aaab-1 diag, aaaa-1 error, aaaa-2 diag, aaa diag",
		"bbbb":   all,
		"%":      all,
	} {
		s := newTestStore(t)
		if err := s.DeleteRunnerLogs("", "diag"); err == nil {
			t.Error("Expected an error without a runner")
		}
		for _, l := range [][2]string{{"aaaa-1", "diag"}, {"aaab-1", "diag"}, {"aaaa-1", "error"}, {"aaaa-2", "diag"}, {"aaa", "diag"}} {
			if err := s.AddRunnerLog(l[0], l[1], "x", 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.DeleteRunnerLogs(prefix, "diag"); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := s.DB().QueryRow("SELECT group_concat(runner_id || ' ' || level, ', ') FROM (SELECT * FROM runner_logs ORDER BY id)").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("Expected %q after deleting those of %s, got %q", want, prefix, got)
		}
	}
}

func TestSaveRunnerOutput(t *testing.T) {
	s := newTestStore(t)
	if err := s.AddRunnerLog("r", "setup", "installed", 0); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		output      string
		skipped     int64
		want        string
		wantSkipped int64
	}{
		{"one\n", 0, "one\n", 0},
		{"one\n", 0, "one\n", 0},
		{"one\ntwo é\n", 0, "one\ntwo é\n", 0},
		// An earlier read that is saved later
		{"one\ntwo\n", 0, "one\ntwo é\n", 0},
		{"three\n", 11, "three\n", 11},
	}
	for _, tt := range tests {
		if err := s.SaveRunnerOutput("r", tt.output, tt.skipped); err != nil {
			t.Fatal(err)
		}
		logs, err := s.ListRunnerLogs("r", 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) != 2 || logs[1].Message != tt.want || logs[1].Skipped != tt.wantSkipped {
			t.Errorf("After saving %q: unexpected logs: %+v", tt.output, logs)
		}
	}
}

func TestNew_ExtendsOldRunnerLogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "ALTER TABLE runner_logs DROP COLUMN skipped")
	mustExec(t, s, "INSERT INTO runner_logs (runner_id, message) VALUES ('r', 'old')")
	s.Close()

	for range 2 {
		s, err = New(path)
		if err != nil {
			t.Fatal(err)
		}
		logs, err := s.ListRunnerLogs("r", 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) != 1 || logs[0].Message != "old" || logs[0].Skipped != 0 {
			t.Errorf("Unexpected logs: %+v", logs)
		}
		s.Close()
	}
}

// oldSchema has the tables of runners and jobs from before they had a provider.
const oldSchema = `
	CREATE TABLE runners (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		pool_id TEXT NOT NULL,
		backend_type TEXT NOT NULL,
		instance_id TEXT,
		github_runner_id INTEGER,
		jit_config TEXT,
		state TEXT NOT NULL DEFAULT 'pending',
		current_job_id INTEGER,
		error_message TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		started_at DATETIME,
		registered_at DATETIME,
		busy_at DATETIME,
		completed_at DATETIME
	);
	CREATE TABLE jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		github_job_id INTEGER NOT NULL,
		github_run_id INTEGER,
		runner_id TEXT,
		pool_id TEXT NOT NULL,
		repository TEXT,
		workflow_name TEXT,
		job_name TEXT,
		labels TEXT,
		status TEXT NOT NULL DEFAULT 'queued',
		queued_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		assigned_at DATETIME,
		started_at DATETIME,
		completed_at DATETIME,
		result TEXT,
		FOREIGN KEY (runner_id) REFERENCES runners(id)
	);
	INSERT INTO runners (id, name, pool_id, backend_type, instance_id, github_runner_id, state, current_job_id)
		VALUES ('r1', 'runner-1', 'p', 'b', 'i1', 42, 'busy', 7);
	INSERT INTO jobs (github_job_id, github_run_id, runner_id, pool_id, repository, job_name, status)
		VALUES (7, 8, 'r1', 'p', 'o/r', 'build', 'in_progress');
`

func createOldDatabase(t *testing.T, path string) {
	t.Helper()
	// With the options that older versions used, since the journal mode is saved
	db, err := sql.Open("sqlite", path+dsnOptions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func closeStore(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Error(err)
	}
}

func TestNew_AddsProviderToOldRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	createOldDatabase(t, path)

	// The second start finds the columns, and must not change rows again
	for i := range 2 {
		s, err := New(path)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := s.CreateRunner(&Runner{ID: "r2", Name: "runner-2", Provider: "gitea"}); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateJob(&Job{Provider: "gitea", GitHubJobID: 7}); err != nil {
				t.Fatal(err)
			}
		}

		r, err := s.GetRunner("r1")
		if err != nil || r == nil {
			t.Fatalf("Expected the old runner, got %v, %v", r, err)
		}
		if r.Provider != "github" || r.Name != "runner-1" || r.PoolID != "p" || r.BackendType != "b" || r.InstanceID.String != "i1" ||
			r.GitHubRunnerID.Int64 != 42 || r.State != "busy" || r.CurrentJobID.Int64 != 7 {
			t.Errorf("Unexpected old runner: %+v", r)
		}
		j, err := s.GetJobByProviderID("github", 7, JobMatch{})
		if err != nil || j == nil {
			t.Fatalf("Expected the old job, got %v, %v", j, err)
		}
		if j.Provider != "github" || j.GitHubRunID.Int64 != 8 || j.RunnerID.String != "r1" || j.PoolID != "p" ||
			j.Repository.String != "o/r" || j.JobName.String != "build" || j.Status != "in_progress" {
			t.Errorf("Unexpected old job: %+v", j)
		}

		if r, err := s.GetRunner("r2"); err != nil || r == nil || r.Provider != "gitea" {
			t.Errorf("Expected a Gitea runner, got %+v, %v", r, err)
		}
		if j, err := s.GetJobByProviderID("gitea", 7, JobMatch{}); err != nil || j == nil || j.Provider != "gitea" {
			t.Errorf("Expected a Gitea job, got %+v, %v", j, err)
		}
		closeStore(t, s)
	}
}

func TestJobsByProvider(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)

	// The IDs of two providers, and of one that was reinstalled, can be the same
	add := func(provider, name string, completed bool) {
		t.Helper()
		j := &Job{Provider: provider, GitHubJobID: 7, JobName: sql.NullString{String: name, Valid: true}, QueuedAt: time.Now()}
		if err := s.CreateJob(j); err != nil {
			t.Fatal(err)
		}
		j.CompletedAt = sql.NullTime{Time: time.Now(), Valid: completed}
		if err := s.UpdateJob(j); err != nil {
			t.Fatal(err)
		}
	}
	add("gitea", "gitea-1", false)
	add("gitea", "gitea-2", true)
	add("gitea", "gitea-3", false)
	add("", "github-1", false)

	for provider, want := range map[string]string{"gitea": "gitea-3", "github": "github-1", "": "github-1"} {
		j, err := s.GetJobByProviderID(provider, 7, JobMatch{})
		if err != nil || j == nil {
			t.Fatalf("Expected a job of %q, got %v, %v", provider, j, err)
		}
		if j.JobName.String != want {
			t.Errorf("Expected job %s of %q, got %s", want, provider, j.JobName.String)
		}
	}
	if j, err := s.GetJobByProviderID("gitea", 8, JobMatch{}); j != nil || err != nil {
		t.Errorf("Expected no job, got %+v, %v", j, err)
	}

	for provider, want := range map[string][]string{"gitea": {"gitea-3", "gitea-1"}, "github": {"github-1"}, "": {"github-1"}} {
		jobs, err := s.ListUnfinishedJobs(provider)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, j := range jobs {
			got = append(got, j.JobName.String)
		}
		if !slices.Equal(got, want) {
			t.Errorf("Expected unfinished jobs %v of %q, got %v", want, provider, got)
		}
	}
}

func TestGetRunnerByProviderID(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)

	now := time.Now()
	for _, r := range []*Runner{
		{ID: "gitea-new", Provider: "gitea", CreatedAt: now},
		{ID: "gitea-old", Provider: "gitea", CreatedAt: now.Add(-time.Hour)},
		{ID: "gitea-newest", Provider: "gitea", CreatedAt: now}, // Created at the same time, but added later
		{ID: "github", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "kept", Provider: "gitea", CreatedAt: now},
	} {
		r.Name = r.ID
		if err := s.CreateRunner(r); err != nil {
			t.Fatal(err)
		}
		r.GitHubRunnerID = sql.NullInt64{Int64: 42, Valid: true}
		if r.ID == "kept" {
			r.GitHubRunnerID.Int64 = 0
		}
		if err := s.UpdateRunner(r); err != nil {
			t.Fatal(err)
		}
	}

	for provider, want := range map[string]string{"gitea": "gitea-newest", "github": "github", "": "github"} {
		r, err := s.GetRunnerByProviderID(provider, 42)
		if err != nil || r == nil || r.ID != want {
			t.Errorf("Expected runner %s of %q, got %+v, %v", want, provider, r, err)
		}
	}
	for _, id := range []int64{43, 0} {
		if r, err := s.GetRunnerByProviderID("gitea", id); r != nil || err != nil {
			t.Errorf("Expected no runner with the ID %d, got %+v, %v", id, r, err)
		}
	}
}

// The server and a command such as arvm token list can open an old database at
// the same time.
func TestNew_ConcurrentUpgrades(t *testing.T) {
	for i := range 10 {
		path := filepath.Join(t.TempDir(), "test.db")
		createOldDatabase(t, path)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				s, err := New(path)
				if err != nil {
					t.Errorf("Upgrade %d: %v", i, err)
					return
				}
				closeStore(t, s)
			})
		}
		close(start)
		wg.Wait()
		if t.Failed() {
			return
		}
	}
}

func TestNew_InvalidPath(t *testing.T) {
	// Try to create database in a directory that doesn't exist
	_, err := New("/nonexistent/directory/test.db")
	if err == nil {
		t.Error("Expected error for invalid path")
	}
}

// Databases written by earlier versions use this format, and julianday() must
// be able to read it.
func TestTimeFormat(t *testing.T) {
	s := newTestStore(t)
	zone := time.FixedZone("", -5*60*60)
	now := time.Now()

	tests := []struct {
		name string
		time time.Time
		want string
	}{
		{"offset", time.Date(2026, 3, 4, 5, 6, 7, 123456789, zone), "2026-03-04 05:06:07.123456789-05:00"},
		{"UTC", time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), "2026-03-04 05:06:07+00:00"},
		// Has a monotonic clock reading, which must not be stored
		{"now", now, now.Format("2006-01-02 15:04:05.999999999-07:00")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stored string
			var readable bool
			if err := s.db.QueryRow("SELECT CAST(?1 AS TEXT), julianday(?1) IS NOT NULL", tt.time).Scan(&stored, &readable); err != nil {
				t.Fatal(err)
			}
			if stored != tt.want {
				t.Errorf("Expected %q, got %q", tt.want, stored)
			}
			if !readable {
				t.Errorf("Expected julianday() to read %q", stored)
			}
		})
	}
}

func TestReadStoredTimes(t *testing.T) {
	s := newTestStore(t)

	tests := []struct {
		name   string
		stored string
		want   time.Time
	}{
		{"offset", "2026-03-04 05:06:07.123456789-05:00", time.Date(2026, 3, 4, 10, 6, 7, 123456789, time.UTC)},
		{"UTC", "2026-03-04 05:06:07+00:00", time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)},
		{"CURRENT_TIMESTAMP", "2026-03-04 05:06:07", time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mustExec(t, s, `INSERT INTO runners (id, name, pool_id, backend_type, created_at, updated_at, started_at)
				VALUES (?1, ?1, 'p', 'docker', ?2, ?2, ?2)`, tt.name, tt.stored)
			r, err := s.GetRunner(tt.name)
			if err != nil {
				t.Fatal(err)
			}
			if !r.CreatedAt.Equal(tt.want) || !r.StartedAt.Valid || !r.StartedAt.Time.Equal(tt.want) {
				t.Errorf("Expected %s, got %s and %v", tt.want, r.CreatedAt, r.StartedAt)
			}
		})
	}
}

func TestConnectionSettings(t *testing.T) {
	s := newTestStore(t)

	for pragma, want := range map[string]string{
		"journal_mode": "wal",
		"busy_timeout": "5000",
		"synchronous":  "1", // NORMAL
	} {
		var got string
		if err := s.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("Expected %s to be %s, got %s", pragma, want, got)
		}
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
	if err := s.CreateRunner(runner); err != nil {
		t.Fatal(err)
	}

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

func TestSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	createOldDatabase(t, path) // Without the table
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(key, want string, wantFound bool) {
		t.Helper()
		if got, found, err := s.GetSetting(key); got != want || found != wantFound || err != nil {
			t.Errorf("Expected %q, %v for %s, got %q, %v, %v", want, wantFound, key, got, found, err)
		}
	}
	check("a", "", false)
	for _, value := range []string{"1", "2", ""} {
		if err := s.SetSetting("a", value); err != nil {
			t.Fatal(err)
		}
		check("a", value, true)
	}
	check("b", "", false)
	closeStore(t, s)
	if _, _, err := s.GetSetting("a"); err == nil {
		t.Error("Expected an error from a closed store")
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestRunnersForJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	createOldDatabase(t, path) // The busy runner r1 on GitHub
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)
	for id, provider := range map[string]string{"hub": "github", "tea": "gitea", "disabled": "gitea"} {
		if err := s.CreateRunner(&Runner{ID: id, Name: id, PoolID: "p", BackendType: "b", Provider: provider, State: "idle", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for id, disabled := range map[string]bool{"disabled": true, "r1": true, "tea": false} {
		before, err := s.GetRunner(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetRunnerDisabled(id, disabled); err != nil {
			t.Fatal(err)
		}
		r, err := s.GetRunner(id)
		if err != nil || r.Disabled != disabled || !r.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("Expected disabled=%v and nothing else to change, got %+v, %v", disabled, r, err)
		}
		// Only that method changes it
		before.Disabled = !disabled
		if err := s.UpdateRunner(before); err != nil {
			t.Fatal(err)
		}
		if r, err := s.GetRunner(id); err != nil || r.Disabled != disabled {
			t.Errorf("Expected disabled to stay %v, got %+v, %v", disabled, r, err)
		}
	}
	for provider, want := range map[string]map[string]int{
		"":       {"idle": 1, "busy": 1}, // GitHub
		"github": {"idle": 1, "busy": 1},
		"gitea":  {"idle": 1, "busy": 0},
	} {
		counts, err := s.CountRunnersByState("p", provider)
		if err != nil {
			t.Fatal(err)
		}
		if counts["idle"].Total != 3 || counts["idle"].ForJobs != want["idle"] || counts["busy"].ForJobs != want["busy"] {
			t.Errorf("Unexpected counts for %q: %+v", provider, counts)
		}
	}
}

func TestDeleteJob(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	// The same ID at the providers
	first := &Job{Provider: "gitea", GitHubJobID: 1, PoolID: "p", Status: "in_progress", QueuedAt: time.Now()}
	second := &Job{Provider: "github", GitHubJobID: 1, PoolID: "p", Status: "in_progress", QueuedAt: time.Now()}
	for _, job := range []*Job{first, second} {
		if err := s.CreateJob(job); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // It does not have to exist
		if err := s.DeleteJob(first.ID); err != nil {
			t.Error(err)
		}
	}
	jobs, err := s.ListJobs(time.Time{}, "")
	if err != nil || len(jobs) != 1 || jobs[0].ID != second.ID {
		t.Errorf("Expected only the job of GitHub, got %v and %v", jobs, err)
	}
}

func TestJobLookups(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)
	for _, runner := range []string{"a", "b", "c"} {
		j := &Job{Provider: "gitea", GitHubJobID: 7, PoolID: "p", Status: "in_progress", QueuedAt: time.Now()}
		if err := s.CreateJob(j); err != nil {
			t.Fatal(err)
		}
		j.RunnerID = sql.NullString{String: runner, Valid: true}
		j.CompletedAt = sql.NullTime{Time: time.Now(), Valid: runner == "c"}
		if err := s.UpdateJob(j); err != nil {
			t.Fatal(err)
		}
	}
	if j, err := s.GetJobOfRunner("gitea", 7, "a"); err != nil || j == nil || j.RunnerID.String != "a" {
		t.Errorf("Expected the job of a, got %+v, %v", j, err)
	}
	if j, err := s.GetUnfinishedJob("gitea", 7); err != nil || j == nil || j.RunnerID.String != "b" {
		t.Errorf("Expected the job of b, got %+v, %v", j, err)
	}
	for _, provider := range []string{"", "github"} {
		if j, err := s.GetJobOfRunner(provider, 7, "a"); err != nil || j != nil {
			t.Errorf("Expected no job on GitHub, got %+v, %v", j, err)
		}
		if j, err := s.GetUnfinishedJob(provider, 7); err != nil || j != nil {
			t.Errorf("Expected no job on GitHub, got %+v, %v", j, err)
		}
	}
}

func TestEndOldJobs(t *testing.T) {
	s := newTestStore(t)
	mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, provider, status, completed_at) VALUES
		(1, 'p', 'github', 'in_progress', NULL), (2, 'p', 'github', 'completed', CURRENT_TIMESTAMP), (3, 'p', 'gitea', 'in_progress', NULL)`)
	if err := s.EndOldJobs("github"); err != nil {
		t.Fatal(err)
	}
	want := []string{"unknown", "completed", "in_progress"}
	if got := queryStrings(t, s, "SELECT status FROM jobs ORDER BY id"); !reflect.DeepEqual(got, want) {
		t.Errorf("Expected %v, got %v", want, got)
	}
}

// Records without a repository or a run match every message.
func TestGetJobByProviderID_Unknown(t *testing.T) {
	s := newTestStore(t)
	mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id) VALUES (7, 'p')`)
	if j, err := s.GetJobByProviderID("github", 7, JobMatch{Repository: "o/r", RunID: 1}); err != nil || j == nil {
		t.Errorf("Expected the job, got %v, %v", j, err)
	}
}

func TestJobEndedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	createOldDatabase(t, path)
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)
	wantMayHaveJob := func(want int) {
		t.Helper()
		if got, err := s.CountRunnersOf("github"); err != nil || got != want {
			t.Errorf("Expected %d runners that may have a job, got %d, %v", want, got, err)
		}
	}
	r, err := s.GetRunner("r1")
	if err != nil || r.JobEndedAt.Valid {
		t.Fatalf("Expected no end of the job, got %+v, %v", r, err)
	}
	wantMayHaveJob(1)

	at := time.Now().UTC()
	r.JobEndedAt = sql.NullTime{Time: at, Valid: true}
	for _, state := range []string{"kept", "terminating"} {
		r.State = state
		if err := s.UpdateRunner(r); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetRunner("r1"); err != nil || !got.JobEndedAt.Time.Equal(at) || got.CompletedAt.Valid {
			t.Errorf("Expected the job to end at %s, got %+v, %v", at, got, err)
		}
		wantMayHaveJob(0)
		if got, err := s.CountActiveRunners(""); err != nil || got != 1 {
			t.Errorf("Expected a %s runner to take a place, got %d, %v", state, got, err)
		}
	}
}

func TestSetOutputFinal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	createOldDatabase(t, path)
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)
	before, err := s.GetRunner("r1")
	if err != nil || before.OutputFinal {
		t.Fatalf("Expected that the output is not final, got %+v, %v", before, err)
	}
	if err := s.SetOutputFinal("r1"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GetRunner("r1"); err != nil || !r.OutputFinal || !r.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("Expected that only the output is final, got %+v, %v", r, err)
	}
	if err := s.UpdateRunner(before); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GetRunner("r1"); err != nil || !r.OutputFinal {
		t.Errorf("Expected that updates keep it, got %+v, %v", r, err)
	}
}

func TestJobUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	createOldDatabase(t, path)
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(t, s)
	mustExec(t, s, `DELETE FROM jobs`)
	mustExec(t, s, `INSERT INTO jobs (id, github_job_id, pool_id, runner_id) VALUES (1, 1, 'p', 'r1'), (2, 2, 'p', 'r1'), (3, 3, 'p', 'r2')`)
	usage := func(id int64) JobUsage {
		t.Helper()
		j, err := s.getJob("id = ?", id)
		if err != nil || j == nil {
			t.Fatalf("Expected a job, got %v, %v", j, err)
		}
		return j.Usage
	}
	before, err := s.getJob("id = ?", 2)
	if err != nil || before.Usage != (JobUsage{}) {
		t.Fatalf("Expected a job without numbers, got %+v, %v", before, err)
	}

	first := JobUsage{MemoryPeakBytes: sql.NullInt64{Int64: 5, Valid: true}, DiskEndBytes: sql.NullInt64{Valid: true}}
	for _, u := range []JobUsage{first, {CPUSeconds: sql.NullFloat64{Float64: 1.5, Valid: true}, DiskUsedBytes: sql.NullInt64{Int64: 7, Valid: true}}} {
		if err := s.SetJobUsage("r1", u); err != nil {
			t.Fatal(err)
		}
		if got := usage(2); got != first {
			t.Errorf("Expected the first numbers, got %+v", got)
		}
	}
	before.Status = "completed"
	if err := s.UpdateJob(before); err != nil {
		t.Fatal(err)
	}
	if got := usage(2); got != first {
		t.Errorf("Expected that updates keep the numbers, got %+v", got)
	}
	for _, id := range []int64{1, 3} {
		if got := usage(id); got != (JobUsage{}) {
			t.Errorf("Expected no numbers of job %d, got %+v", id, got)
		}
	}
	if err := s.SetJobUsage("without a job", first); err != nil {
		t.Error(err)
	}

	r, err := s.GetRunner("r1")
	if err != nil || r.DiskStartBytes.Valid {
		t.Fatalf("Expected no size of the disk, got %+v, %v", r, err)
	}
	if err := s.SetRunnerDiskStart("r1", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunner(r); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GetRunner("r1"); err != nil || !r.DiskStartBytes.Valid || r.DiskStartBytes.Int64 != 0 {
		t.Errorf("Expected a size of 0, got %+v, %v", r, err)
	}
}

func TestWholeMB(t *testing.T) {
	for bytes, want := range map[int64]int64{0: 0, 1: 1, 1 << 20: 1, 1<<20 + 1: 2, 3092368588: 2950} {
		if got := WholeMB(sql.NullInt64{Int64: bytes, Valid: true}); got == nil || *got != want {
			t.Errorf("Expected %d MB for %d bytes, got %v", want, bytes, got)
		}
	}
	if got := WholeMB(sql.NullInt64{}); got != nil {
		t.Errorf("Expected nothing, got %d", *got)
	}
}

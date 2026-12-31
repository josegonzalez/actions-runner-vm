package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// setupTestServer returns a server in none mode, without the dashboard.
func setupTestServer(t *testing.T) (*Server, *store.Store) {
	return setupTestServerWith(t, nil)
}

// setupTestServerWith is setupTestServer, with change applied to the API
// configuration before the server is created. change may be nil.
func setupTestServerWith(t *testing.T, change func(*config.APIConfig)) (*Server, *store.Store) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.APIConfig{
		Listen: "127.0.0.1:0",
		Auth:   config.AuthConfig{Mode: "none"},
	}
	if change != nil {
		change(&cfg)
	}

	pools := []config.PoolConfig{
		{
			Name:       "test-pool",
			Backend:    "test-backend",
			Labels:     []string{"self-hosted", "linux"},
			MaxRunners: 10,
		},
	}

	log := logging.New("debug")
	poolMgr := pool.NewManager(pools, s, log)
	runnerMgr := runner.NewManager(s, nil, runner.Providers{}, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)

	srv := NewServer(cfg, s, runnerMgr, poolMgr, disp, metrics.New(), log)

	return srv, s
}

// newRequest is httptest.NewRequest with a host that needs no token.
func newRequest(method, path string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, path, body)
	r.Host = "localhost"
	return r
}

func TestHealthEndpoint(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	tests := []struct {
		path string
	}{
		{"/health"},
		{"/api/v1/health"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			req := newRequest(http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()

			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Errorf("Expected 200, got %d", w.Code)
			}

			var resp map[string]interface{}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}

			if resp["status"] != "ok" {
				t.Errorf("Expected status=ok, got %v", resp["status"])
			}
		})
	}
}

func TestListRunners(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/runners", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestListRunners_WithFilters(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/runners?pool=test-pool&state=idle", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestGetRunner_NotFound(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/runners/nonexistent", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("Expected 404, got %d", w.Code)
	}
}

func TestListPools(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/pools", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}

	var pools []map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &pools); err != nil {
		t.Fatal(err)
	}

	if len(pools) != 1 {
		t.Errorf("Expected 1 pool, got %d", len(pools))
	}
}

func TestGetPoolStatus(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/pools/test-pool/status", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestGetPoolStatus_NotFound(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/pools/nonexistent/status", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("Expected 404, got %d", w.Code)
	}
}

func TestEnablePool(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodPost, "/api/v1/pools/test-pool/enable", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d", w.Code)
	}
}

func TestDisablePool(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodPost, "/api/v1/pools/test-pool/disable", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d", w.Code)
	}
}

// Pools are read while they are enabled and disabled; run with -race.
func TestPoolsConcurrentEnable(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	var wg sync.WaitGroup
	for _, path := range []string{"/api/v1/pools/test-pool/enable", "/api/v1/pools/test-pool/disable"} {
		wg.Go(func() {
			for range 50 {
				if w := send(srv, http.MethodPost, path, "", ""); w.Code != http.StatusNoContent {
					t.Errorf("POST %s: expected 204, got %d", path, w.Code)
				}
			}
		})
	}
	for _, path := range []string{"/api/v1/pools", "/api/v1/pools/test-pool/status"} {
		wg.Go(func() {
			for range 50 {
				if w := send(srv, http.MethodGet, path, "", ""); w.Code != http.StatusOK {
					t.Errorf("GET %s: expected 200, got %d", path, w.Code)
				}
			}
		})
	}
	wg.Wait()
}

func TestListJobs(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	// Add a test job
	if err := s.CreateJob(&store.Job{
		GitHubJobID: 12345,
		PoolID:      "test-pool",
		Status:      "completed",
		QueuedAt:    time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	req := newRequest(http.MethodGet, "/api/v1/jobs?since=1h", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestListJobs_WithPoolFilter(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := newRequest(http.MethodGet, "/api/v1/jobs?since=24h&pool=test-pool", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestListJobs_Since(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	for _, age := range []time.Duration{time.Hour, 3 * 24 * time.Hour, 10 * 24 * time.Hour} {
		if err := s.CreateJob(&store.Job{PoolID: "test-pool", Status: "completed", QueuedAt: time.Now().Add(-age)}); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		since string
		want  int
	}{
		{"", 1},
		{"30m", 0},
		{"24h", 1},
		{"7d", 2},
		{"1d12h", 1},
		{"3d1h", 2},
		{"168h0m0s", 2},
		{"30d", 3},
		{"7x", 1},
		{"-7d", 1},
	}

	for _, tt := range tests {
		t.Run(tt.since, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, "/api/v1/jobs?since="+tt.since, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("Expected 200, got %d", w.Code)
			}
			var jobs []jobResponse
			if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
				t.Fatal(err)
			}
			if len(jobs) != tt.want {
				t.Errorf("Expected %d jobs, got %d", tt.want, len(jobs))
			}
		})
	}
}

// getKeys returns the sorted JSON keys of each object in a response.
func getKeys(t *testing.T, srv *Server, path string) [][]string {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	body := bytes.TrimSpace(w.Body.Bytes())
	if !bytes.HasPrefix(body, []byte("[")) {
		body = []byte("[" + string(body) + "]")
	}
	var objects []map[string]any
	if err := json.Unmarshal(body, &objects); err != nil {
		t.Fatal(err)
	}
	var keys [][]string
	for _, o := range objects {
		keys = append(keys, slices.Sorted(maps.Keys(o)))
	}
	return keys
}

func TestRunnerKeys(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	now := time.Now()
	full := store.Runner{ID: "full", Name: "full", PoolID: "test-pool", BackendType: "test-backend", State: "failed", CreatedAt: now, UpdatedAt: now}
	empty := store.Runner{ID: "empty", Name: "empty", PoolID: "test-pool", BackendType: "test-backend", State: "pending", CreatedAt: now.Add(-time.Minute), UpdatedAt: now}
	for _, r := range []*store.Runner{&full, &empty} {
		if err := s.CreateRunner(r); err != nil {
			t.Fatal(err)
		}
	}
	full.InstanceID = sql.NullString{String: "instance-1", Valid: true}
	full.GitHubRunnerID = sql.NullInt64{Int64: 42, Valid: true}
	full.CurrentJobID = sql.NullInt64{Int64: 1001, Valid: true}
	full.ErrorMessage = sql.NullString{String: "no space left", Valid: true}
	full.JITConfig = sql.NullString{String: "secret", Valid: true}
	if err := s.UpdateRunner(&full); err != nil {
		t.Fatal(err)
	}

	fullKeys := []string{"backend_type", "created_at", "current_job_id", "error_message", "github_runner_id", "id", "instance_id", "name", "pool_id", "provider", "state", "updated_at"}
	emptyKeys := []string{"backend_type", "created_at", "id", "name", "pool_id", "provider", "state", "updated_at"}
	tests := []struct {
		path string
		want [][]string
	}{
		{"/api/v1/runners", [][]string{fullKeys, emptyKeys}},
		{"/api/v1/runners/full", [][]string{fullKeys}},
		{"/api/v1/runners/empty", [][]string{emptyKeys}},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := getKeys(t, srv, tt.path); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Expected keys %v, got %v", tt.want, got)
			}
		})
	}
}

func TestResources(t *testing.T) {
	number := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	seconds := func(n float64) sql.NullFloat64 { return sql.NullFloat64{Float64: n, Valid: true} }
	for _, tc := range []struct {
		usage store.JobUsage
		want  string
	}{
		{store.JobUsage{}, `{}`},
		{store.JobUsage{CPUSeconds: seconds(312.41), MemoryPeakBytes: number(3092368588)}, `{"cpu_seconds":312.5,"memory_peak_mb":2950}`},
		{store.JobUsage{CPUSeconds: seconds(312.4), DiskUsedBytes: number(4100 << 20)}, `{"cpu_seconds":312.4,"disk_used_mb":4100}`},
		{store.JobUsage{CPUSeconds: seconds(8.3)}, `{"cpu_seconds":8.3}`}, // 8300000.000000001 as microseconds
		{store.JobUsage{CPUSeconds: seconds(0), DiskEndBytes: number(0)}, `{"cpu_seconds":0,"disk_end_mb":0}`},
	} {
		got, err := json.Marshal(newResources(tc.usage))
		if err != nil || string(got) != tc.want {
			t.Errorf("Expected %s, got %s, %v", tc.want, got, err)
		}
	}
}

func TestJobKeys(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	now := time.Now()
	str := sql.NullString{String: "value", Valid: true}
	at := sql.NullTime{Time: now, Valid: true}
	full := store.Job{
		GitHubJobID: 1, GitHubRunID: sql.NullInt64{Int64: 2, Valid: true}, PoolID: "test-pool",
		Repository: str, WorkflowName: str, JobName: str, Labels: str, Status: "in_progress", QueuedAt: now,
	}
	empty := store.Job{GitHubJobID: 2, PoolID: "test-pool", Status: "in_progress", QueuedAt: now.Add(-time.Minute)}
	for _, j := range []*store.Job{&full, &empty} {
		if err := s.CreateJob(j); err != nil {
			t.Fatal(err)
		}
	}
	full.RunnerID, full.Result = str, str
	full.AssignedAt, full.StartedAt, full.CompletedAt = at, at, at
	if err := s.UpdateJob(&full); err != nil {
		t.Fatal(err)
	}

	usage := store.JobUsage{MemoryPeakBytes: sql.NullInt64{Int64: 1, Valid: true}}
	if err := s.SetJobUsage("value", usage); err != nil {
		t.Fatal(err)
	}

	want := [][]string{
		{"assigned_at", "completed_at", "github_job_id", "github_run_id", "id", "job_name", "labels", "pool_id", "provider", "queued_at", "repository", "resources", "result", "runner_id", "started_at", "status", "workflow"},
		{"github_job_id", "id", "pool_id", "provider", "queued_at", "status"},
	}
	if got := getKeys(t, srv, "/api/v1/jobs"); !reflect.DeepEqual(got, want) {
		t.Errorf("Expected keys %v, got %v", want, got)
	}
}

func TestEmptyLists(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	for _, path := range []string{"/api/v1/runners", "/api/v1/jobs"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, path, nil))
		if got := strings.TrimSpace(w.Body.String()); got != "[]" {
			t.Errorf("Expected [] from %s, got %s", path, got)
		}
	}
}

func TestAuthMiddleware_NoAuth(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	// Health should work without auth
	req := newRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestShutdown(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// Should not error even if server wasn't started
	if err := srv.Shutdown(ctx); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// blockDeletion makes deleting instances wait until the returned function is
// called.
func blockDeletion(srv *Server, b *backendtest.Fake, wait time.Duration) (release func()) {
	released := make(chan struct{})
	b.OnDelete(func(ctx context.Context) error {
		select {
		case <-released:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	srv.deleteWait = wait
	return func() { close(released) }
}

// waitDeleted waits until r1 has no record any more.
func waitDeleted(t *testing.T, s *store.Store, b *backendtest.Fake) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		r, err := s.GetRunner("r1")
		if err != nil {
			t.Fatal(err)
		}
		if r == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("Expected the runner to be deleted, got %+v", r)
		}
	}
	if b.Deletes() != 1 {
		t.Errorf("Expected the instance to be deleted once, got %d", b.Deletes())
	}
}

func TestDeleteRunner_TakesLong(t *testing.T) {
	srv, s, b := setupLogs(t)
	if srv.deleteWait != 20*time.Second {
		t.Errorf("Expected to wait for 20 seconds, got %s", srv.deleteWait)
	}
	release := blockDeletion(srv, b, 20*time.Millisecond)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, newRequest(http.MethodDelete, "/api/v1/runners/r1", nil))
	if w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Errorf("Expected 202 without a body, got %d, %q", w.Code, w.Body)
	}
	if r, err := s.GetRunner("r1"); err != nil || r == nil || r.State != "terminating" {
		t.Errorf("Expected a terminating runner, got %+v, %v", r, err)
	}
	release()
	waitDeleted(t, s, b)
}

func TestDeleteRunner_ClientDisconnects(t *testing.T) {
	srv, s, b := setupLogs(t)
	release := blockDeletion(srv, b, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.Handler().ServeHTTP(httptest.NewRecorder(), newRequest(http.MethodDelete, "/api/v1/runners/r1", nil).WithContext(ctx))
	}()
	for {
		if r, err := s.GetRunner("r1"); err != nil || r == nil || r.State == "terminating" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-served
	release()
	waitDeleted(t, s, b)
}

func TestPools_Available(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	works := true
	srv.poolMgr.WatchBackends(func(name string) bool { return works && name == "test-backend" })
	for _, works = range []bool{true, false} {
		for path, want := range map[string]string{
			"/api/v1/pools":                  fmt.Sprintf(`"available":%v`, works),
			"/api/v1/pools/test-pool/status": fmt.Sprintf(`"available":%v`, works),
		} {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
				t.Errorf("%s: expected %s, got %d, %s", path, want, w.Code, w.Body)
			}
		}
	}
}

func TestKeptUntil(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	createRunner(t, s, "r1", "test-pool", "kept")
	createRunner(t, s, "r2", "test-pool", "idle")
	ended := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := s.DB().Exec("UPDATE runners SET job_ended_at = ?", ended); err != nil {
		t.Fatal(err)
	}
	// Without the setting, it is deleted at the next check
	checkNoBody(t, visit(srv, http.MethodGet, "/api/v1/runners/r1", "", ""), "kept_until")

	srv.poolMgr = pool.NewManager([]config.PoolConfig{{Name: "test-pool", Backend: "b", MaxRunners: 2, KeepFailed: "30m"}}, s, srv.log)
	srv.runnerMgr = runner.NewManager(s, nil, runner.Providers{}, srv.poolMgr, runner.Options{}, srv.log)
	for path, want := range map[string]string{
		"/api/v1/runners?state=kept": `"kept_until":"2026-01-02T03:34:05Z"`,
		"/api/v1/runners/r1":         `"kept_until":"2026-01-02T03:34:05Z"`,
		"/runners":                   "until 2026-01-02T03:34:05Z",
		"/runners/r1":                `data-testid="kept-until">2026-01-02T03:34:05Z<`,
	} {
		w := visit(srv, http.MethodGet, path, "", "")
		checkStatus(t, w, http.StatusOK, "")
		checkBody(t, w, want)
	}
	checkNoBody(t, visit(srv, http.MethodGet, "/api/v1/runners/r2", "", ""), "kept_until")
	checkNoBody(t, visit(srv, http.MethodGet, "/runners/r2", "", ""), "Kept until")
}

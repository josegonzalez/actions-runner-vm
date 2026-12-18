package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func setupTestServer(t *testing.T) (*Server, *store.Store) {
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
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)

	srv := NewServer(cfg, s, runnerMgr, poolMgr, disp, log)

	return srv, s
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
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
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

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runners", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestListRunners_WithFilters(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runners?pool=test-pool&state=idle", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestGetRunner_NotFound(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runners/nonexistent", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("Expected 404, got %d", w.Code)
	}
}

func TestListPools(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/pools", nil)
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

	req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/test-pool/status", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestGetPoolStatus_NotFound(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/nonexistent/status", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("Expected 404, got %d", w.Code)
	}
}

func TestEnablePool(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/pools/test-pool/enable", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d", w.Code)
	}
}

func TestDisablePool(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/pools/test-pool/disable", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d", w.Code)
	}
}

func TestListJobs(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	// Add a test job
	s.CreateJob(&store.Job{
		GitHubJobID: 12345,
		PoolID:      "test-pool",
		Status:      "completed",
		QueuedAt:    time.Now(),
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs?since=1h", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestListJobs_WithPoolFilter(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs?since=24h&pool=test-pool", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

// getKeys returns the sorted JSON keys of each object in a response.
func getKeys(t *testing.T, srv *Server, path string) [][]string {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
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

	fullKeys := []string{"backend_type", "created_at", "current_job_id", "error_message", "github_runner_id", "id", "instance_id", "name", "pool_id", "state", "updated_at"}
	emptyKeys := []string{"backend_type", "created_at", "id", "name", "pool_id", "state", "updated_at"}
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

	want := [][]string{
		{"assigned_at", "completed_at", "github_job_id", "github_run_id", "id", "job_name", "labels", "pool_id", "queued_at", "repository", "result", "runner_id", "started_at", "status", "workflow"},
		{"github_job_id", "id", "pool_id", "queued_at", "status"},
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
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if got := strings.TrimSpace(w.Body.String()); got != "[]" {
			t.Errorf("Expected [] from %s, got %s", path, got)
		}
	}
}

func TestMetrics(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}

	var metrics map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}

	if _, ok := metrics["active_jobs"]; !ok {
		t.Error("Expected active_jobs in metrics")
	}
	if _, ok := metrics["queue_size"]; !ok {
		t.Error("Expected queue_size in metrics")
	}
}

func TestAuthMiddleware_NoAuth(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	// Health should work without auth
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestAuthMiddleware_Required(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	s, _ := store.New(dbPath)
	defer s.Close()

	cfg := config.APIConfig{
		Listen: "127.0.0.1:0",
		Auth:   config.AuthConfig{Mode: "required"},
	}

	log := logging.New("debug")
	poolMgr := pool.NewManager(nil, s, log)
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)

	srv := NewServer(cfg, s, runnerMgr, poolMgr, disp, log)

	// Request without token should fail
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runners", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("Expected 401, got %d", w.Code)
	}

	// Request with token should succeed
	req = httptest.NewRequest(http.MethodGet, "/api/v1/runners", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	w = httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestAuthMiddleware_Optional(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	s, _ := store.New(dbPath)
	defer s.Close()

	cfg := config.APIConfig{
		Listen: "127.0.0.1:0",
		Auth:   config.AuthConfig{Mode: "optional"},
	}

	log := logging.New("debug")
	poolMgr := pool.NewManager(nil, s, log)
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)

	srv := NewServer(cfg, s, runnerMgr, poolMgr, disp, log)

	// Request without token should succeed
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runners", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestValidateTokenSecure(t *testing.T) {
	tests := []struct {
		provided string
		expected string
		match    bool
	}{
		{"token", "token", true},
		{"token", "other", false},
		{"", "", true},
		{"abc", "abc", true},
		{"abc", "xyz", false},
	}

	for _, tt := range tests {
		result := ValidateTokenSecure(tt.provided, tt.expected)
		if result != tt.match {
			t.Errorf("ValidateTokenSecure(%q, %q) = %v, expected %v",
				tt.provided, tt.expected, result, tt.match)
		}
	}
}

func TestExtractToken(t *testing.T) {
	tests := []struct {
		header   string
		expected string
	}{
		{"Bearer token123", "token123"},
		{"Bearer ", ""},
		{"token123", ""},
		{"", ""},
	}

	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if tt.header != "" {
			req.Header.Set("Authorization", tt.header)
		}

		result := extractToken(req)
		if result != tt.expected {
			t.Errorf("extractToken with header %q = %q, expected %q",
				tt.header, result, tt.expected)
		}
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

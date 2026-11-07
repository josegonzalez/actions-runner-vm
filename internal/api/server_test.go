package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

type mockRunnerCreator struct{}

func (m *mockRunnerCreator) CreateRunner(ctx context.Context, poolName string, jitConfig string) (string, error) {
	return "mock-runner", nil
}

func (m *mockRunnerCreator) MarkIdle(id string) {}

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
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, log)
	disp := dispatcher.New(5, 100, &mockRunnerCreator{}, poolMgr, log)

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
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, log)
	disp := dispatcher.New(5, 100, &mockRunnerCreator{}, poolMgr, log)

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
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, log)
	disp := dispatcher.New(5, 100, &mockRunnerCreator{}, poolMgr, log)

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

package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// The API asks the listener, which has no answer from GitHub yet.
func TestReadyIsWired(t *testing.T) {
	srv := newTestServer(t, "")
	w := httptest.NewRecorder()
	srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("Expected 503, got %d", w.Code)
	}
}

// GitHub never answers for the pools of Gitea, so arvm must not wait for that.
func TestReady_GiteaPools(t *testing.T) {
	srv := newTestServer(t, "")
	s, err := store.New(filepath.Join(t.TempDir(), "gitea.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	cfg := *srv.cfg
	cfg.Pools = []config.PoolConfig{{Name: "p1", Provider: config.ProviderGitea, Backend: "d1", Labels: []string{"linux"}, Ephemeral: true}}
	// New still refuses a gitea section
	onlyGitea, err := newWithStore(&cfg, s, srv.log)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	onlyGitea.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

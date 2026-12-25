package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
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

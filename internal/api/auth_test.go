package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// apiRouteScopes has the scope of every API route. Add new routes here too.
var apiRouteScopes = map[string]string{
	"GET /health":                       scopePublic,
	"GET /api/v1/health":                scopePublic,
	"GET /ready":                        scopePublic,
	"GET /api/v1/ready":                 scopePublic,
	"GET /api/v1/runners":               store.ScopeRead,
	"GET /api/v1/runners/{id}":          store.ScopeRead,
	"DELETE /api/v1/runners/{id}":       store.ScopeWrite,
	"GET /api/v1/runners/{id}/logs":     store.ScopeRead,
	"GET /api/v1/pools":                 store.ScopeRead,
	"GET /api/v1/pools/{name}/status":   store.ScopeRead,
	"POST /api/v1/pools/{name}/enable":  store.ScopeWrite,
	"POST /api/v1/pools/{name}/disable": store.ScopeWrite,
	"GET /api/v1/pause":                 store.ScopeRead,
	"POST /api/v1/pause":                store.ScopeWrite,
	"POST /api/v1/resume":               store.ScopeWrite,
	"GET /api/v1/jobs":                  store.ScopeRead,
	"GET /api/v1/usage":                 store.ScopeRead,
	"GET /api/v1/metrics":               store.ScopeRead,
	"GET /api/v1/tokens":                store.ScopeAdmin,
	"POST /api/v1/tokens":               store.ScopeAdmin,
	"DELETE /api/v1/tokens/{id}":        store.ScopeAdmin,
}

// dashboardRouteScopes has the scope of every dashboard route. Add new routes
// here too.
var dashboardRouteScopes = map[string]string{
	"GET /":                      store.ScopeRead,
	"POST /pause":                store.ScopeWrite,
	"POST /resume":               store.ScopeWrite,
	"GET /runners":               store.ScopeRead,
	"GET /runners/{id}":          store.ScopeRead,
	"GET /runners/{id}/logs":     store.ScopeRead,
	"GET /runners/{id}/delete":   store.ScopeWrite,
	"POST /runners/{id}/delete":  store.ScopeWrite,
	"GET /pools":                 store.ScopeRead,
	"POST /pools/{name}/enable":  store.ScopeWrite,
	"POST /pools/{name}/disable": store.ScopeWrite,
	"GET /jobs":                  store.ScopeRead,
	"GET /usage":                 store.ScopeRead,
	"GET /tokens":                store.ScopeAdmin,
	"POST /tokens":               store.ScopeAdmin,
	"GET /tokens/{id}/revoke":    store.ScopeAdmin,
	"POST /tokens/{id}/revoke":   store.ScopeAdmin,
	"GET /config":                store.ScopeRead,
	"POST /config":               store.ScopeRead,
	"GET /signin":                scopePublic,
	"POST /signin":               scopePublic,
	"POST /signout":              scopePublic,
	"GET /static/":               scopePublic,
}

// routeScopesOf returns the method, path and scope of every route of srv.
func routeScopesOf(t *testing.T, srv *Server) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := srv.router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		path, err := route.GetPathTemplate()
		if err != nil {
			return err
		}
		methods, err := route.GetMethods()
		if err != nil {
			t.Errorf("Route %s does not declare a method", path)
		}
		for _, method := range methods {
			got[method+" "+path] = srv.scopes[route]
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func createToken(t *testing.T, s *store.Store, scopes ...string) (*store.Token, string) {
	t.Helper()
	token, secret, err := s.CreateToken("test", scopes, 0)
	if err != nil {
		t.Fatal(err)
	}
	return token, secret
}

// send makes a request. An empty token sends no Authorization header.
func send(srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	req := newRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func checkError(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Errorf("Expected %d, got %d: %s", status, w.Code, w.Body)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] == "" {
		t.Errorf("Expected a JSON error, got %q", w.Body)
	}
}

func TestRoutesDeclareScope(t *testing.T) {
	srv, s := setupTestServerWith(t, func(c *config.APIConfig) { c.Dashboard.Enabled = true })
	defer s.Close()

	want := maps.Clone(apiRouteScopes)
	maps.Copy(want, dashboardRouteScopes)
	if got := routeScopesOf(t, srv); !reflect.DeepEqual(got, want) {
		t.Errorf("Expected route scopes %v, got %v", want, got)
	}
}

func TestAuth_UndeclaredRoute(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	srv.router.HandleFunc("/api/v1/new", func(http.ResponseWriter, *http.Request) {
		t.Error("Expected the handler not to run")
	})
	_, admin := createToken(t, s, store.ScopeAdmin)
	checkError(t, send(srv, http.MethodGet, "/api/v1/new", admin, ""), http.StatusInternalServerError)
}

func TestAuth_Matrix(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	revokedToken, revoked := createToken(t, s, store.ScopeAdmin)
	if _, err := s.RevokeToken(revokedToken.ID); err != nil {
		t.Fatal(err)
	}
	expiredToken, expired := createToken(t, s, store.ScopeAdmin)
	if _, err := s.DB().Exec("UPDATE api_tokens SET expires_at = ? WHERE id = ?", time.Now().Add(-time.Minute), expiredToken.ID); err != nil {
		t.Fatal(err)
	}
	_, read := createToken(t, s, store.ScopeRead)
	_, write := createToken(t, s, store.ScopeWrite)
	_, admin := createToken(t, s, store.ScopeAdmin)

	tokens := []struct {
		name   string
		token  string
		allows []string // nil if the token is not valid
	}{
		{"no token", "", nil},
		{"unknown", "test-token", nil},
		{"revoked", revoked, nil},
		{"expired", expired, nil},
		{"read", read, []string{store.ScopeRead}},
		{"write", write, []string{store.ScopeRead, store.ScopeWrite}},
		{"admin", admin, []string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin}},
	}

	// want returns the status of a rejected request, or 0 if it is allowed.
	want := func(mode, token string, allows []string, scope string) int {
		switch {
		case scope == scopePublic:
			return 0
		case mode == "none" && scope != store.ScopeAdmin:
			return 0
		case mode == "optional" && token == "" && scope != store.ScopeAdmin:
			return 0
		case allows == nil:
			return http.StatusUnauthorized
		case !slices.Contains(allows, scope):
			return http.StatusForbidden
		}
		return 0
	}

	for _, mode := range []string{"none", "optional", "required"} {
		srv.cfg.Auth.Mode = mode
		for _, tt := range tokens {
			for route, scope := range apiRouteScopes {
				t.Run(mode+"/"+tt.name+"/"+route, func(t *testing.T) {
					method, path, _ := strings.Cut(route, " ")
					path = strings.NewReplacer("{id}", "unknown", "{name}", "test-pool").Replace(path)
					w := send(srv, method, path, tt.token, "")

					if status := want(mode, tt.token, tt.allows, scope); status != 0 {
						checkError(t, w, status)
						if hasHeader := w.Header().Get("WWW-Authenticate") != ""; hasHeader != (status == http.StatusUnauthorized) {
							t.Errorf("Unexpected WWW-Authenticate header with status %d", status)
						}
						return
					}
					if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
						t.Errorf("Expected the request to be allowed, got %d: %s", w.Code, w.Body)
					}
				})
			}
		}
	}
}

// An unknown mode is rejected at startup. If one gets through, it must not
// open the API.
func TestAuth_UnknownMode(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	srv.cfg.Auth.Mode = "Required"
	checkError(t, send(srv, http.MethodGet, "/api/v1/runners", "", ""), http.StatusUnauthorized)
}

func TestAuth_DatabaseError(t *testing.T) {
	srv, s := setupTestServer(t)
	_, admin := createToken(t, s, store.ScopeAdmin)
	s.Close()

	for _, mode := range []string{"optional", "required"} {
		srv.cfg.Auth.Mode = mode
		checkError(t, send(srv, http.MethodGet, "/api/v1/pools", admin, ""), http.StatusInternalServerError)
	}
	for _, mode := range []string{"none", "optional", "required"} {
		srv.cfg.Auth.Mode = mode
		checkError(t, send(srv, http.MethodPost, "/api/v1/tokens", admin, `{"scopes":["read"]}`), http.StatusInternalServerError)
	}
}

func TestAuth_LastUseWriteFails(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	srv.cfg.Auth.Mode = "required"
	_, read := createToken(t, s, store.ScopeRead)

	if _, err := s.DB().Exec(`CREATE TRIGGER fail BEFORE UPDATE ON api_tokens BEGIN SELECT RAISE(ABORT, 'read only'); END`); err != nil {
		t.Fatal(err)
	}
	if w := send(srv, http.MethodGet, "/api/v1/runners", read, ""); w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d: %s", w.Code, w.Body)
	}
}

func TestExtractToken(t *testing.T) {
	tests := []struct {
		header   string
		expected string
	}{
		{"Bearer token123", "token123"},
		{"bearer token123", "token123"},
		{"Bearer ", ""},
		{"Bearer", ""},
		{"Basic dXNlcjpwYXNz", ""},
		{"token123", ""},
		{"", ""},
	}

	for _, tt := range tests {
		req := newRequest(http.MethodGet, "/", nil)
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

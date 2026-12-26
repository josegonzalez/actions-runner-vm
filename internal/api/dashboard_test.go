package api

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dashboard"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
)

// withDashboard turns the dashboard on, in mode.
func withDashboard(mode string) func(*config.APIConfig) {
	return func(c *config.APIConfig) {
		c.Dashboard.Enabled = true
		c.Auth.Mode = mode
	}
}

// setupDashboard returns a server with the dashboard, in mode.
func setupDashboard(t *testing.T, mode string) (*Server, *store.Store) {
	t.Helper()
	srv, s := setupTestServerWith(t, withDashboard(mode))
	t.Cleanup(func() { s.Close() })
	return srv, s
}

type option func(*http.Request)

func asHTMX(r *http.Request) { r.Header.Set("HX-Request", "true") }

// crossSite takes away the header that marks a POST as same-origin.
func crossSite(r *http.Request) { r.Header.Del("Sec-Fetch-Site") }

func withHeader(name, value string) option {
	return func(r *http.Request) { r.Header.Set(name, value) }
}

// visit makes a dashboard request with the session cookie secret, unless it is
// empty. POSTs are forms from the same origin.
func visit(srv *Server, method, path, secret, body string, options ...option) *httptest.ResponseRecorder {
	req := newRequest(method, path, strings.NewReader(body))
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if secret != "" {
		req.AddCookie(&http.Cookie{Name: dashboard.SessionCookie, Value: secret})
	}
	for _, o := range options {
		o(req)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// setCookie returns the cookie named name that a response sets, or nil.
func setCookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func checkStatus(t *testing.T, w *httptest.ResponseRecorder, status int, location string) {
	t.Helper()
	if w.Code != status {
		t.Errorf("Expected %d, got %d: %s", status, w.Code, w.Body)
	}
	if got := w.Header().Get("Location"); got != location {
		t.Errorf("Expected Location %q, got %q", location, got)
	}
}

func checkBody(t *testing.T, w *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	for _, text := range want {
		if !strings.Contains(w.Body.String(), text) {
			t.Errorf("Expected the body to contain %q, got %s", text, w.Body)
		}
	}
}

func checkNoBody(t *testing.T, w *httptest.ResponseRecorder, unwanted ...string) {
	t.Helper()
	for _, text := range unwanted {
		if strings.Contains(w.Body.String(), text) {
			t.Errorf("Expected the body not to contain %q, got %s", text, w.Body)
		}
	}
}

// checkCleared checks that a response clears the session cookie.
func checkCleared(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	c := setCookie(w, dashboard.SessionCookie)
	if c == nil || c.MaxAge >= 0 || !strings.Contains(w.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Errorf("Expected the session cookie to be cleared, got %v", w.Header().Values("Set-Cookie"))
	}
}

func revokedAndExpired(t *testing.T, s *store.Store) (revoked, expired string) {
	t.Helper()
	revokedToken, revoked := createToken(t, s, store.ScopeAdmin)
	if _, err := s.RevokeToken(revokedToken.ID); err != nil {
		t.Fatal(err)
	}
	expiredToken, expired := createToken(t, s, store.ScopeAdmin)
	if _, err := s.DB().Exec("UPDATE api_tokens SET expires_at = ? WHERE id = ?", time.Now().Add(-time.Minute), expiredToken.ID); err != nil {
		t.Fatal(err)
	}
	return revoked, expired
}

func createRunner(t *testing.T, s *store.Store, id, pool, state string) {
	t.Helper()
	now := time.Now()
	if err := s.CreateRunner(&store.Runner{ID: id, Name: "arvm-" + id, PoolID: pool, BackendType: "test-backend", State: state, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
}

func TestDashboard_Disabled(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	for _, path := range []string{"/", "/static/css/theme.css", "/signin"} {
		if w := send(srv, http.MethodGet, path, "", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: expected 404, got %d", path, w.Code)
		}
	}
	if got := routeScopesOf(t, srv); !reflect.DeepEqual(got, apiRouteScopes) {
		t.Errorf("Expected only the API routes %v, got %v", apiRouteScopes, got)
	}
}

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}

func TestDashboard_AuthMatrix(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	revoked, expired := revokedAndExpired(t, s)
	_, read := createToken(t, s, store.ScopeRead)
	_, write := createToken(t, s, store.ScopeWrite)
	_, admin := createToken(t, s, store.ScopeAdmin)

	cookies := []struct {
		name   string
		secret string
		allows []string // nil if there is no valid token
	}{
		{"no cookie", "", nil},
		{"read", read, []string{store.ScopeRead}},
		{"write", write, []string{store.ScopeRead, store.ScopeWrite}},
		{"admin", admin, []string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin}},
		{"revoked", revoked, nil},
		{"expired", expired, nil},
	}
	requests := []struct {
		method, path, scope string
		// allowed is the answer when the request is allowed
		status   int
		location string
	}{
		{http.MethodGet, "/", store.ScopeRead, http.StatusOK, ""},
		{http.MethodPost, "/pools/test-pool/disable", store.ScopeWrite, http.StatusSeeOther, "/pools"},
		{http.MethodGet, "/tokens", store.ScopeAdmin, http.StatusOK, ""},
	}

	for _, mode := range []string{"none", "optional", "required"} {
		srv.cfg.Auth.Mode = mode
		for _, c := range cookies {
			for _, req := range requests {
				t.Run(mode+"/"+c.name+"/"+req.method+" "+req.path, func(t *testing.T) {
					w := visit(srv, req.method, req.path, c.secret, "")
					switch {
					case c.allows == nil && (req.scope == store.ScopeAdmin || mode == "required"):
						checkStatus(t, w, http.StatusSeeOther, "/signin")
					case c.allows == nil, mode == "none" && req.scope != store.ScopeAdmin, slices.Contains(c.allows, req.scope):
						checkStatus(t, w, req.status, req.location)
					default:
						checkStatus(t, w, http.StatusForbidden, "")
					}
				})
			}
		}
	}
}

// Only dashboard routes read the session cookie.
func TestDashboard_APIIgnoresCookie(t *testing.T) {
	srv, s := setupDashboard(t, "optional")
	_, admin := createToken(t, s, store.ScopeAdmin)

	checkError(t, visit(srv, http.MethodGet, "/api/v1/tokens", admin, ""), http.StatusUnauthorized)
	srv.cfg.Auth.Mode = "required"
	checkError(t, visit(srv, http.MethodGet, "/api/v1/runners", admin, ""), http.StatusUnauthorized)
}

func TestDashboard_NoneModeIgnoresScopes(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, read := createToken(t, s, store.ScopeRead)
	createRunner(t, s, "r1", "test-pool", "idle")

	checkBody(t, visit(srv, http.MethodGet, "/pools", read, ""), `data-action="disable"`)
	checkBody(t, visit(srv, http.MethodGet, "/runners", read, ""), `data-action="delete"`)
	checkStatus(t, visit(srv, http.MethodPost, "/pools/test-pool/disable", read, ""), http.StatusSeeOther, "/pools")
}

func TestDashboard_NoneModeTokensNeedSignIn(t *testing.T) {
	srv, _ := setupDashboard(t, "none")
	checkStatus(t, visit(srv, http.MethodGet, "/tokens", "", ""), http.StatusSeeOther, "/signin")
}

func TestDashboard_InvalidCookieIsCleared(t *testing.T) {
	srv, _ := setupDashboard(t, "none")
	w := visit(srv, http.MethodGet, "/", "arvm_unknown", "")
	checkStatus(t, w, http.StatusOK, "")
	checkCleared(t, w)
	checkBody(t, w, "not signed in")
}

func TestDashboard_OptionalModeHidesButtons(t *testing.T) {
	srv, s := setupDashboard(t, "optional")
	_, read := createToken(t, s, store.ScopeRead)
	createRunner(t, s, "r1", "test-pool", "idle")

	for _, path := range []string{"/pools", "/runners", "/runners/r1"} {
		w := visit(srv, http.MethodGet, path, read, "")
		checkStatus(t, w, http.StatusOK, "")
		checkNoBody(t, w, `data-action="disable"`, `data-action="delete"`, "/delete")
	}
}

// An unknown mode is enforced as required.
func TestDashboard_UnknownMode(t *testing.T) {
	srv, _ := setupDashboard(t, "none")
	srv.cfg.Auth.Mode = "Required"
	checkStatus(t, visit(srv, http.MethodGet, "/", "", ""), http.StatusSeeOther, "/signin")
}

func TestDashboard_SignInCookie(t *testing.T) {
	for _, tls := range []bool{false, true} {
		srv, s := setupDashboard(t, "required")
		srv.cfg.TLS.Enabled = tls
		token, secret, err := s.CreateToken("dashboard-user", []string{store.ScopeRead}, 0)
		if err != nil {
			t.Fatal(err)
		}

		w := visit(srv, http.MethodPost, "/signin", "", "token="+url.QueryEscape(secret))
		checkStatus(t, w, http.StatusSeeOther, "/")
		c := setCookie(w, dashboard.SessionCookie)
		if c == nil {
			t.Fatalf("Expected a session cookie, got %v", w.Header().Values("Set-Cookie"))
		}
		if c.Value != secret || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Secure != tls {
			t.Errorf("TLS %v: unexpected cookie %+v", tls, c)
		}
		header := w.Header().Values("Set-Cookie")
		for _, h := range header {
			if strings.HasPrefix(h, dashboard.SessionCookie+"=") && (strings.Contains(h, "Max-Age") || strings.Contains(h, "Expires")) {
				t.Errorf("Expected the cookie to last until the browser closes, got %s", h)
			}
		}

		w = visit(srv, http.MethodGet, "/", secret, "")
		checkStatus(t, w, http.StatusOK, "")
		checkBody(t, w, token.Name)
	}
}

func TestDashboard_SignInRejected(t *testing.T) {
	srv, s := setupDashboard(t, "required")
	revoked, expired := revokedAndExpired(t, s)

	for name, secret := range map[string]string{"unknown": "arvm_unknown", "revoked": revoked, "expired": expired} {
		w := visit(srv, http.MethodPost, "/signin", "", "token="+url.QueryEscape(secret))
		if w.Code != http.StatusOK || setCookie(w, dashboard.SessionCookie) != nil {
			t.Errorf("%s: expected an error without a cookie, got %d, %v", name, w.Code, w.Header().Values("Set-Cookie"))
		}
		checkBody(t, w, "This token is unknown, revoked or expired.")
	}
}

func TestDashboard_RevokedSession(t *testing.T) {
	for mode, status := range map[string]int{"required": http.StatusSeeOther, "optional": http.StatusOK} {
		srv, s := setupDashboard(t, mode)
		token, secret := createToken(t, s, store.ScopeRead)
		checkStatus(t, visit(srv, http.MethodGet, "/", secret, ""), http.StatusOK, "")
		if _, err := s.RevokeToken(token.ID); err != nil {
			t.Fatal(err)
		}

		w := visit(srv, http.MethodGet, "/", secret, "")
		checkCleared(t, w)
		if status == http.StatusOK {
			checkStatus(t, w, http.StatusOK, "")
			checkBody(t, w, "not signed in")
		} else {
			checkStatus(t, w, http.StatusSeeOther, "/signin")
		}
	}
}

func TestDashboard_SignOut(t *testing.T) {
	srv, s := setupDashboard(t, "required")
	_, secret := createToken(t, s, store.ScopeRead)

	w := visit(srv, http.MethodPost, "/signout", secret, "")
	checkStatus(t, w, http.StatusSeeOther, "/signin")
	checkCleared(t, w)

	w = visit(srv, http.MethodPost, "/signout", secret, "", crossSite)
	checkStatus(t, w, http.StatusForbidden, "")
	if setCookie(w, dashboard.SessionCookie) != nil {
		t.Errorf("Expected the cookie to stay, got %v", w.Header().Values("Set-Cookie"))
	}
}

func TestDashboard_RecordsTokenUse(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	token, secret := createToken(t, s, store.ScopeRead)

	checkStatus(t, visit(srv, http.MethodGet, "/", secret, ""), http.StatusOK, "")
	tokens, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	if tokens[0].ID != token.ID || !tokens[0].LastUsedAt.Valid {
		t.Errorf("Expected the last use to be saved, got %+v", tokens[0])
	}
}

func TestDashboard_DatabaseError(t *testing.T) {
	srv, s := setupDashboard(t, "optional")
	_, secret := createToken(t, s, store.ScopeRead)
	s.Close()

	for _, path := range []string{"/", "/signin"} {
		w := visit(srv, http.MethodGet, path, secret, "")
		if w.Code != http.StatusInternalServerError || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("%s: expected an HTML 500, got %d, %s", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
	w := visit(srv, http.MethodGet, "/", secret, "", asHTMX)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Header().Get("HX-Trigger"), "arvm-flash") {
		t.Errorf("Expected 500 with a flash message, got %d, %v", w.Code, w.Header())
	}
}

func TestDashboard_FlashCookieSecure(t *testing.T) {
	srv, _ := setupDashboard(t, "none")
	srv.cfg.TLS.Enabled = true

	w := visit(srv, http.MethodPost, "/pools/test-pool/disable", "", "")
	checkStatus(t, w, http.StatusSeeOther, "/pools")
	if c := setCookie(w, dashboard.FlashCookie); c == nil || !c.Secure {
		t.Errorf("Expected a Secure flash cookie, got %v", w.Header().Values("Set-Cookie"))
	}
}

func TestDashboard_PublicRoutes(t *testing.T) {
	srv, s := setupDashboard(t, "required")
	token, secret, err := s.CreateToken("dashboard-user", []string{store.ScopeRead}, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/signin", "/static/css/theme.css"} {
		checkStatus(t, visit(srv, http.MethodGet, path, "", ""), http.StatusOK, "")
	}
	w := visit(srv, http.MethodGet, "/signin", secret, "")
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, token.Name)
}

func TestDashboard_HTMXSignIn(t *testing.T) {
	srv, _ := setupDashboard(t, "required")
	w := visit(srv, http.MethodGet, "/runners", "", "", asHTMX)
	if w.Code != http.StatusUnauthorized || w.Header().Get("HX-Redirect") != "/signin" {
		t.Errorf("Expected 401 with HX-Redirect, got %d, %v", w.Code, w.Header())
	}
}

func TestDashboard_MissingScope(t *testing.T) {
	srv, s := setupDashboard(t, "optional")
	_, read := createToken(t, s, store.ScopeRead)

	w := visit(srv, http.MethodPost, "/pools/test-pool/disable", read, "", asHTMX)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get("HX-Trigger"), `"arvm-flash":"This token needs the write scope"`) || w.Body.Len() != 0 {
		t.Errorf("Expected 403 with a flash message and no body, got %d, %v, %q", w.Code, w.Header(), w.Body)
	}

	w = visit(srv, http.MethodPost, "/pools/test-pool/disable", read, "")
	if w.Code != http.StatusForbidden || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("Expected an HTML 403, got %d, %v", w.Code, w.Header())
	}
	checkBody(t, w, "This token needs the write scope")
}

func TestDashboard_PoolActions(t *testing.T) {
	srv, _ := setupDashboard(t, "none")

	forms := 0
	for _, action := range []string{"disable", "enable"} {
		w := visit(srv, http.MethodPost, "/pools/test-pool/"+action, "", "", asHTMX)
		checkStatus(t, w, http.StatusOK, "")
		checkBody(t, w, `<tr data-pool="test-pool">`, action+"d</span>")
		checkNoBody(t, w, "<html")

		// Without it, htmx looks for the table in the row, and removes the row
		w = visit(srv, http.MethodGet, "/pools", "", "")
		for _, form := range regexp.MustCompile(`<form[^>]* hx-post="/pools/[^>]*>`).FindAllString(w.Body.String(), -1) {
			forms++
			if !strings.Contains(form, ` hx-select="unset"`) {
				t.Errorf("After %s: expected hx-select=\"unset\" in %s", action, form)
			}
		}

		w = visit(srv, http.MethodPost, "/pools/test-pool/"+action, "", "")
		checkStatus(t, w, http.StatusSeeOther, "/pools")
		if setCookie(w, dashboard.FlashCookie) == nil {
			t.Errorf("%s: expected a flash message", action)
		}
	}
	if forms != 2 {
		t.Errorf("Expected a form to enable and one to disable, got %d", forms)
	}
	if !srv.poolMgr.Get("test-pool").Enabled {
		t.Error("Expected the pool to be enabled")
	}
}

func TestDashboard_DeleteRunner(t *testing.T) {
	srv, s, _ := setupLogsWith(t, withDashboard("none"))

	w := visit(srv, http.MethodPost, "/runners/r1/delete", "", "", asHTMX)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("Expected 200 without a body, got %d, %q", w.Code, w.Body)
	}

	createRunner(t, s, "r2", "test-pool", "idle")
	w = visit(srv, http.MethodGet, "/runners/r2/delete", "", "")
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, `action="/runners/r2/delete"`)
	w = visit(srv, http.MethodPost, "/runners/r2/delete", "", "")
	checkStatus(t, w, http.StatusSeeOther, "/runners")
	if setCookie(w, dashboard.FlashCookie) == nil {
		t.Error("Expected a flash message")
	}
	if r, err := s.GetRunner("r2"); err != nil || r != nil {
		t.Errorf("Expected the runner to be deleted, got %v, %v", r, err)
	}
}

func TestDashboard_DeleteRunnerTakesLong(t *testing.T) {
	srv, s, b := setupLogsWith(t, withDashboard("none"))
	release := blockDeletion(srv, b, 20*time.Millisecond)

	w := visit(srv, http.MethodPost, "/runners/r1/delete", "", "", asHTMX)
	if w.Code != http.StatusAccepted || w.Body.Len() != 0 || w.Header().Get("HX-Reswap") != "none" {
		t.Errorf("Expected 202 that keeps the row, got %d, %v, %q", w.Code, w.Header(), w.Body)
	}
	if got, want := w.Header().Get("HX-Trigger"), `{"arvm-flash":{"k":"success","m":"Runner r1 is being deleted"}}`; got != want {
		t.Errorf("Expected HX-Trigger %s, got %s", want, got)
	}

	w = visit(srv, http.MethodPost, "/runners/r1/delete", "", "")
	checkStatus(t, w, http.StatusSeeOther, "/runners")
	flash := setCookie(w, dashboard.FlashCookie)
	if flash == nil {
		t.Fatal("Expected a flash message")
	}
	w = visit(srv, http.MethodGet, "/runners", "", "", func(r *http.Request) { r.AddCookie(flash) })
	checkBody(t, w, "Runner r1 is being deleted", "alert-success")

	release()
	waitDeleted(t, s, b)
}

func TestDashboard_RevokeToken(t *testing.T) {
	srv, s := setupDashboard(t, "required")
	_, admin := createToken(t, s, store.ScopeAdmin)
	first, _ := createToken(t, s, store.ScopeRead)
	second, _ := createToken(t, s, store.ScopeRead)

	w := visit(srv, http.MethodPost, "/tokens/"+first.ID+"/revoke", admin, "", asHTMX)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("Expected 200 without a body, got %d, %q", w.Code, w.Body)
	}

	w = visit(srv, http.MethodGet, "/tokens/"+second.ID+"/revoke", admin, "")
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, `action="/tokens/`+second.ID+`/revoke"`)
	w = visit(srv, http.MethodPost, "/tokens/"+second.ID+"/revoke", admin, "")
	checkStatus(t, w, http.StatusSeeOther, "/tokens")
	if setCookie(w, dashboard.FlashCookie) == nil {
		t.Error("Expected a flash message")
	}

	tokens, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range tokens[1:] {
		if !token.Revoked {
			t.Errorf("Expected %s to be revoked", token.ID)
		}
	}
}

func TestDashboard_FollowRevokedSession(t *testing.T) {
	srv, s, _ := setupLogsWith(t, withDashboard("required"))
	revoked, _ := revokedAndExpired(t, s)

	w := visit(srv, http.MethodGet, "/runners/r1/logs?follow=1", revoked, "", asHTMX)
	if w.Code != http.StatusUnauthorized || w.Header().Get("HX-Redirect") != "/signin" {
		t.Errorf("Expected 401 with HX-Redirect, got %d, %v", w.Code, w.Header())
	}
}

func TestDashboard_CreateToken(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, admin := createToken(t, s, store.ScopeAdmin)

	w := visit(srv, http.MethodPost, "/tokens", admin, "name=ci&scope=write")
	checkStatus(t, w, http.StatusOK, "")
	secret := regexp.MustCompile(`arvm_[0-9a-f]{64}`).FindString(w.Body.String())
	token, err := s.FindToken(secret)
	if err != nil || token == nil || token.Name != "ci" || !slices.Equal(token.Scopes, []string{store.ScopeWrite}) {
		t.Fatalf("Expected the page to show the new token, got %v, %v", token, err)
	}

	w = visit(srv, http.MethodGet, "/tokens", admin, "")
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, token.ID)
	checkNoBody(t, w, strings.TrimPrefix(secret, "arvm_"), strings.TrimPrefix(admin, "arvm_"))

	w = visit(srv, http.MethodPost, "/tokens", admin, "name=ci&scope=root")
	checkStatus(t, w, http.StatusBadRequest, "")
	checkBody(t, w, "invalid scopes")
}

func TestDashboard_CreateTokenExpiresIn(t *testing.T) {
	tests := []struct {
		value    string
		lifetime time.Duration
	}{
		{"&expires_in=7d", 7 * 24 * time.Hour},
		{"&expires_in=+1d12h+", 36 * time.Hour},
		{"&expires_in=", 0},
		{"", 0},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			srv, s := setupDashboard(t, "none")
			_, admin := createToken(t, s, store.ScopeAdmin)
			w := visit(srv, http.MethodPost, "/tokens", admin, "name=ci&scope=read"+tt.value)
			checkStatus(t, w, http.StatusOK, "")
			tokens, err := s.ListTokens()
			if err != nil || len(tokens) != 2 {
				t.Fatalf("Expected 2 tokens, got %v, %v", tokens, err)
			}
			token := tokens[1]
			if tt.lifetime == 0 {
				if token.ExpiresAt.Valid {
					t.Errorf("Expected no end, got %s", token.ExpiresAt.Time)
				}
				checkNoBody(t, w, "Expires")
				return
			}
			if got := token.ExpiresAt.Time.Sub(token.CreatedAt); got != tt.lifetime {
				t.Errorf("Expected an end after %s, got %s", tt.lifetime, got)
			}
			checkBody(t, w, ">Expires</dt>", ">"+token.ExpiresAt.Time.Format(time.RFC3339)+"</dd>")
		})
	}
}

func TestDashboard_CreateTokenInvalidExpiresIn(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, admin := createToken(t, s, store.ScopeAdmin)
	for _, value := range []string{"0", "0d", "-1h", "soon", "90", "200000d"} {
		w := visit(srv, http.MethodPost, "/tokens", admin, "name=my-ci&scope=write&expires_in="+value)
		checkStatus(t, w, http.StatusBadRequest, "")
		// What was typed stays in the form.
		checkBody(t, w, `role="alert">Expires in: invalid duration`, `value="my-ci"`, `value="write" selected`, `name="expires_in" value="`+value+`"`)
	}
	if tokens, err := s.ListTokens(); err != nil || len(tokens) != 1 {
		t.Errorf("Expected no new token, got %v, %v", tokens, err)
	}
}

func TestDashboard_TokenStatus(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, admin := createToken(t, s, store.ScopeAdmin)
	tests := []struct {
		name    string
		expired bool
		revoked bool
		status  string
	}{
		{"valid", false, false, "active"},
		{"expired", true, false, "expired"},
		{"revoked", false, true, "revoked"},
		{"expired and revoked", true, true, "revoked"},
	}
	ids := map[string]string{}
	for _, tt := range tests {
		token, _ := createToken(t, s, store.ScopeRead)
		ids[tt.name] = token.ID
		expires := time.Now().Add(time.Hour)
		if tt.expired {
			expires = time.Now().Add(-time.Second)
		}
		setExpiry(t, s, token.ID, expires)
		if tt.revoked {
			if _, err := s.RevokeToken(token.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	page := visit(srv, http.MethodGet, "/tokens", admin, "").Body.String()
	for _, tt := range tests {
		_, row, _ := strings.Cut(page, `<tr data-token="`+ids[tt.name]+`">`)
		row, _, ok := strings.Cut(row, "</tr>")
		if !ok {
			t.Fatalf("%s: expected a row, got %s", tt.name, page)
		}
		badge := regexp.MustCompile(`<span class="badge [^"]*">([^<]*)</span>`).FindAllStringSubmatch(row, -1)
		if len(badge) != 1 || badge[0][1] != tt.status {
			t.Errorf("%s: expected the status %s, got %s", tt.name, tt.status, row)
		}
		if button := strings.Contains(row, `data-action="revoke"`); button != (tt.status == "active") {
			t.Errorf("%s: unexpected button=%v", tt.name, button)
		}
	}
}

func TestDashboard_ExpiredSession(t *testing.T) {
	srv, s := setupDashboard(t, "required")
	token, secret := createToken(t, s, store.ScopeRead)
	setExpiry(t, s, token.ID, time.Now().Add(time.Minute))
	checkStatus(t, visit(srv, http.MethodGet, "/", secret, ""), http.StatusOK, "")

	setExpiry(t, s, token.ID, time.Now().Add(-time.Second))
	w := visit(srv, http.MethodGet, "/", secret, "")
	checkCleared(t, w)
	checkStatus(t, w, http.StatusSeeOther, "/signin")
}

func TestDashboard_CrossSite(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, secret := createToken(t, s, store.ScopeRead)
	const path = "/pools/test-pool/disable"

	rejected := map[string][]option{
		"cross-site":   {withHeader("Sec-Fetch-Site", "cross-site")},
		"other origin": {crossSite, withHeader("Origin", "http://evil.example")},
		"https origin": {crossSite, withHeader("Origin", "https://localhost")},
		"no headers":   {crossSite},
	}
	for name, options := range rejected {
		t.Run(name, func(t *testing.T) {
			checkStatus(t, visit(srv, http.MethodPost, path, "", "", options...), http.StatusForbidden, "")
		})
	}

	w := visit(srv, http.MethodPost, "/signin", "", "token="+url.QueryEscape(secret), withHeader("Sec-Fetch-Site", "cross-site"))
	checkStatus(t, w, http.StatusForbidden, "")
	if len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("Expected no cookie, got %v", w.Header().Values("Set-Cookie"))
	}

	checkStatus(t, visit(srv, http.MethodPost, path, "", ""), http.StatusSeeOther, "/pools")
	checkStatus(t, visit(srv, http.MethodPost, path, "", "", crossSite, withHeader("Origin", "http://localhost")), http.StatusSeeOther, "/pools")
}

// validConfig passes Validate.
const validConfig = `
github:
  app_id: 1
  installation_id: 2
  private_key: key
  scope:
    type: organization
    name: my-org
backends:
  - name: docker
    type: docker
pools:
  - name: linux
    backend: docker
    labels: [self-hosted]
    instance: {image: ubuntu}
`

func TestDashboard_ConfigCheck(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	form := func(format, text string) string {
		return url.Values{"format": {format}, "config": {text}}.Encode()
	}

	w := visit(srv, http.MethodPost, "/config", "", form("yaml", validConfig))
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, "Configuration is valid")

	w = visit(srv, http.MethodPost, "/config", "", form("yaml", strings.Replace(validConfig, "app_id: 1", "app_id: 0", 1)))
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, "github.app_id is required")
	checkNoBody(t, w, "configuration validation failed: ", "Configuration is valid")

	w = visit(srv, http.MethodPost, "/config", "", form("toml", "[github\napp_id = 1"))
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, "failed to parse TOML config")

	w = visit(srv, http.MethodPost, "/config", "", form("yaml", strings.Replace(validConfig, "app_id: 1", "app_id: <b>", 1)+"databse: {}\n"))
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, "<div>databse: unknown setting, did you mean database?</div><div>github.app_id: must be a whole number</div>")

	checkStatus(t, visit(srv, http.MethodPost, "/config", "", form("xml", "<config/>")), http.StatusBadRequest, "")

	srv.cfg.Auth.Mode = "required"
	_, read := createToken(t, s, store.ScopeRead)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		checkStatus(t, visit(srv, method, "/config", "", form("yaml", validConfig)), http.StatusSeeOther, "/signin")
		checkStatus(t, visit(srv, method, "/config", read, form("yaml", validConfig)), http.StatusOK, "")
	}
}

func TestDashboard_BodyLimits(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, admin := createToken(t, s, store.ScopeAdmin)

	tests := []struct {
		path  string
		field string
		size  int
	}{
		{"/config", "config", 1 << 20},
		{"/signin", "token", 16 << 10},
		{"/tokens", "name", 16 << 10},
	}
	for _, tt := range tests {
		body := tt.field + "=" + strings.Repeat("a", tt.size)
		checkStatus(t, visit(srv, http.MethodPost, tt.path, admin, body), http.StatusRequestEntityTooLarge, "")
	}
}

func TestDashboard_PageHeaders(t *testing.T) {
	srv, s, _ := setupLogsWith(t, withDashboard("none"))
	token, admin := createToken(t, s, store.ScopeAdmin)

	for _, path := range []string{"/", "/runners", "/runners/r1", "/runners/r1/logs", "/runners/r1/delete", "/pools", "/jobs", "/tokens", "/tokens/" + token.ID + "/revoke", "/config", "/signin", "/runners/unknown"} {
		w := visit(srv, http.MethodGet, path, admin, "")
		csp := w.Header().Get("Content-Security-Policy")
		if csp != dashboard.ContentSecurityPolicy || !strings.Contains(csp, "img-src 'self' data:") {
			t.Errorf("%s: unexpected policy %q", path, csp)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: expected no-store, got %q", path, w.Header().Get("Cache-Control"))
		}
		checkBody(t, w, `<meta name="htmx-config"`)
	}
}

func TestDashboard_Footer(t *testing.T) {
	srv, _ := setupDashboard(t, "none")
	w := visit(srv, http.MethodGet, "/", "", "")
	checkBody(t, w, version.Info(), `data-testid="health">ok<`, "not signed in")
}

func TestDashboard_Masthead(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	token, secret, err := s.CreateToken("dashboard-user", []string{store.ScopeWrite}, 0)
	if err != nil {
		t.Fatal(err)
	}
	w := visit(srv, http.MethodGet, "/", secret, "")
	checkBody(t, w, token.Name, "write")
	checkNoBody(t, w, "not signed in")
}

func TestDashboard_Filters(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	createRunner(t, s, "a-idle", "a", "idle")
	createRunner(t, s, "a-busy", "a", "busy")
	createRunner(t, s, "b-idle", "b", "idle")
	for _, pool := range []string{"a", "b"} {
		if err := s.CreateJob(&store.Job{GitHubJobID: 100, PoolID: pool, Status: "completed", QueuedAt: time.Now(), Repository: nullString("org/" + pool + "-repo")}); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		path string
		want []string
		not  []string
	}{
		{"/runners?state=idle", []string{`data-runner="a-idle"`, `data-runner="b-idle"`}, []string{`data-runner="a-busy"`}},
		{"/runners?pool=a", []string{`data-runner="a-idle"`, `data-runner="a-busy"`}, []string{`data-runner="b-idle"`}},
		{"/jobs?pool=a", []string{"org/a-repo"}, []string{"org/b-repo"}},
	}
	for _, tt := range tests {
		w := visit(srv, http.MethodGet, tt.path, "", "")
		checkStatus(t, w, http.StatusOK, "")
		checkBody(t, w, tt.want...)
		checkNoBody(t, w, tt.not...)
	}
}

func TestDashboard_JobStatus(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	for _, status := range []string{"in_progress", "completed", "unknown"} {
		if err := s.CreateJob(&store.Job{PoolID: "test-pool", Status: status, QueuedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	checkBody(t, visit(srv, http.MethodGet, "/jobs", "", ""),
		`<span class="badge text-bg-primary">in_progress</span>`,
		`<span class="badge tint-neutral">completed</span>`,
		`<span class="badge tint-warn">unknown</span>`)
}

func TestDashboard_JobResources(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	at := func(d time.Duration) sql.NullTime { return sql.NullTime{Time: time.Now().Add(d), Valid: true} }
	number := func(mb int64) sql.NullInt64 { return sql.NullInt64{Int64: mb << 20, Valid: true} }
	cpu := sql.NullFloat64{Float64: 320, Valid: true}
	for _, tc := range []struct {
		usage              store.JobUsage
		started, completed sql.NullTime
		want               string
	}{
		{store.JobUsage{CPUSeconds: cpu, MemoryPeakBytes: number(2950), DiskUsedBytes: number(4100)}, at(-200 * time.Second), at(0), "1.6 CPUs, 2950 MB memory, 4100 MB disk"},
		{store.JobUsage{CPUSeconds: cpu, DiskEndBytes: number(0)}, at(-200 * time.Second), at(0), "1.6 CPUs, 0 MB disk at the end"},
		{store.JobUsage{CPUSeconds: cpu, MemoryPeakBytes: number(1)}, at(-200 * time.Second), sql.NullTime{}, "1 MB memory"},
		{store.JobUsage{CPUSeconds: cpu, MemoryPeakBytes: number(1)}, sql.NullTime{}, at(0), "1 MB memory"},
		{store.JobUsage{CPUSeconds: cpu, MemoryPeakBytes: number(1)}, at(0), at(-time.Second), "1 MB memory"},
		{store.JobUsage{}, at(-200 * time.Second), at(0), ""},
	} {
		if _, err := s.DB().Exec("DELETE FROM jobs"); err != nil {
			t.Fatal(err)
		}
		j := &store.Job{PoolID: "test-pool", Status: "completed", QueuedAt: time.Now()}
		if err := s.CreateJob(j); err != nil {
			t.Fatal(err)
		}
		j.RunnerID, j.StartedAt, j.CompletedAt = nullString("r1"), tc.started, tc.completed
		if err := s.UpdateJob(j); err != nil {
			t.Fatal(err)
		}
		if err := s.SetJobUsage("r1", tc.usage); err != nil {
			t.Fatal(err)
		}
		body := visit(srv, http.MethodGet, "/jobs", "", "").Body.String()
		_, cell, _ := strings.Cut(body, `<td class="small">`)
		cell, _, found := strings.Cut(cell, "</td>\n</tr>")
		if got := strings.NewReplacer("<br>", "", "\u00a0", " ").Replace(cell); !found || got != tc.want {
			t.Errorf("Expected %q, got %q", tc.want, got)
		}
	}
}

func TestDashboard_JobsSince(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	for _, age := range []time.Duration{time.Hour, 3 * 24 * time.Hour} {
		repo := fmt.Sprintf("org/repo-%d", int(age.Hours()))
		if err := s.CreateJob(&store.Job{PoolID: "test-pool", Status: "completed", QueuedAt: time.Now().Add(-age), Repository: nullString(repo)}); err != nil {
			t.Fatal(err)
		}
	}
	w := visit(srv, http.MethodGet, "/jobs?since=bad", "", "")
	checkBody(t, w, "org/repo-1<")
	checkNoBody(t, w, "org/repo-72<")
	checkBody(t, visit(srv, http.MethodGet, "/jobs?since=7d", "", ""), "org/repo-1<", "org/repo-72<")
}

func TestDashboard_FontURLs(t *testing.T) {
	srv, _ := setupDashboard(t, "required")
	w := visit(srv, http.MethodGet, "/static/css/theme.css", "", "")
	checkStatus(t, w, http.StatusOK, "")

	urls := regexp.MustCompile(`url\("(\.\./vendor/[^"]+)"\)`).FindAllStringSubmatch(w.Body.String(), -1)
	if len(urls) != 4 {
		t.Fatalf("Expected 4 fonts, got %v", urls)
	}
	base, _ := url.Parse("/static/css/theme.css")
	for _, u := range urls {
		ref, _ := url.Parse(u[1])
		path := base.ResolveReference(ref).Path
		if w := visit(srv, http.MethodGet, path, "", ""); w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Errorf("%s: expected 200, got %d", path, w.Code)
		}
	}
	checkStatus(t, visit(srv, http.MethodGet, "/static/css/", "", ""), http.StatusNotFound, "")
}

func TestDashboard_RunnerDetail(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	createRunner(t, s, "r1", "test-pool", "failed")
	if _, err := s.DB().Exec("UPDATE runners SET error_message = ? WHERE id = 'r1'", "no space <left>"); err != nil {
		t.Fatal(err)
	}
	w := visit(srv, http.MethodGet, "/runners/r1", "", "")
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, "no space &lt;left&gt;")

	checkStatus(t, visit(srv, http.MethodGet, "/runners/unknown", "", ""), http.StatusNotFound, "")
}

func TestDashboard_Provider(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	for _, provider := range []string{"github", "gitea"} {
		if err := s.CreateRunner(&store.Runner{ID: provider + "-runner", Name: provider + "-runner", PoolID: "test-pool", Provider: provider, State: "idle"}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateJob(&store.Job{Provider: provider, GitHubJobID: 7, PoolID: "test-pool", Status: "completed", QueuedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}

	for path, want := range map[string][]string{
		"/runners":               {`<th scope="col">Provider</th>`, "<td>github</td>", "<td>gitea</td>"},
		"/runners/github-runner": {`<dd class="col-sm-9">github</dd>`, "Registered name", "Registered ID"},
		"/runners/gitea-runner":  {`<dd class="col-sm-9">gitea</dd>`, "Registered name", "Registered ID"},
		"/jobs":                  {`<th scope="col">Provider</th>`, "<td>github</td>", "<td>gitea</td>", "Job ID"},
	} {
		w := visit(srv, http.MethodGet, path, "", "")
		checkStatus(t, w, http.StatusOK, "")
		checkBody(t, w, want...)
		checkNoBody(t, w, "GitHub job", "Name on GitHub", "GitHub runner ID")
	}
}

func TestDashboard_FollowNotFound(t *testing.T) {
	srv, _, _ := setupLogsWith(t, withDashboard("none"))
	w := visit(srv, http.MethodGet, "/runners/unknown/logs?follow=1", "", "")
	if w.Code != http.StatusNotFound || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("Expected a plain 404, got %d, %v", w.Code, w.Header())
	}
}

func TestDashboard_Logs(t *testing.T) {
	srv, _, b := setupLogsWith(t, withDashboard("none"))
	b.Append("<script>hello</script>\n")
	w := visit(srv, http.MethodGet, "/runners/r1/logs", "", "")
	checkStatus(t, w, http.StatusOK, "")
	checkBody(t, w, "[runner] &lt;script&gt;hello&lt;/script&gt;")
}

// followDashboard opens a stream of r1's logs on the dashboard and waits for
// its first line.
func followDashboard(t *testing.T, ctx context.Context, url, want string) *bufio.Reader {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/runners/r1/logs?follow=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	r := bufio.NewReader(resp.Body)
	if line, err := r.ReadString('\n'); err != nil || line != want {
		t.Fatalf("Expected %q, got %q, %v", want, line, err)
	}
	return r
}

// The runner manager that setupLogs swaps in is the one the dashboard uses.
func TestDashboard_FollowPastWriteTimeout(t *testing.T) {
	srv, _, b := setupLogsWith(t, withDashboard("none"))
	srv.server.WriteTimeout = 100 * time.Millisecond
	b.Append("hello\n")
	url := serve(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := followDashboard(t, ctx, url, "[runner] hello\n")
	time.Sleep(300 * time.Millisecond)
	b.Append("again\n")
	if line, err := r.ReadString('\n'); err != nil || line != "[runner] again\n" {
		t.Errorf("Expected the stream to go on, got %q, %v", line, err)
	}
}

func TestMetrics_DashboardFollowHasNoDuration(t *testing.T) {
	const (
		requests  = `arvm_api_requests_total{code="200",method="GET",path="/runners/{id}/logs"}`
		durations = `arvm_api_request_duration_seconds_count{method="GET",path="/runners/{id}/logs"}`
	)
	srv, _, b := setupLogsWith(t, withDashboard("none"))
	b.Append("hello\n")
	url := serve(t, srv)

	resp, err := http.Get(url + "/runners/r1/logs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	followDashboard(t, ctx, url, "[runner] hello\n")
	cancel()

	deadline := time.Now().Add(10 * time.Second)
	for {
		got := scrape(t, srv, "")
		if got[requests] == 2 {
			if got[durations] != 1 {
				t.Errorf("Expected only the first request to have a duration, got %v", got[durations])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Expected 2 requests, got %v", got[requests])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMetrics_DashboardRequestLabels(t *testing.T) {
	srv, _ := setupDashboard(t, "none")
	visit(srv, http.MethodGet, "/runners/unknown", "", "")
	visit(srv, http.MethodGet, "/static/css/theme.css", "", "")
	visit(srv, http.MethodPost, "/pools/test-pool/disable", "", "")

	got := scrape(t, srv, "")
	for _, key := range []string{
		`arvm_api_requests_total{code="404",method="GET",path="/runners/{id}"}`,
		`arvm_api_requests_total{code="200",method="GET",path="/static/"}`,
		`arvm_api_requests_total{code="303",method="POST",path="/pools/{name}/disable"}`,
	} {
		if got[key] != 1 {
			t.Errorf("Expected 1 for %s, got %v", key, got[key])
		}
	}
}

func TestOverviewMatchesMetrics(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	createRunner(t, s, "1", "test-pool", "idle")
	createRunner(t, s, "2", "test-pool", "busy")
	createRunner(t, s, "3", "removed", "busy")
	if err := srv.poolMgr.Disable("test-pool"); err != nil {
		t.Fatal(err)
	}

	page := visit(srv, http.MethodGet, "/", "", "").Body.String()
	got := scrape(t, srv, "")
	series := 0
	for key, value := range got {
		m := regexp.MustCompile(`^arvm_runners\{pool="([^"]+)",state="([^"]+)"\}$`).FindStringSubmatch(key)
		if m == nil {
			continue
		}
		series++
		cell := fmt.Sprintf(`data-pool="%s" data-state="%s">%d<`, m[1], m[2], int(value))
		if !strings.Contains(page, cell) {
			t.Errorf("Expected the page to have %s", cell)
		}
	}
	if series != 9 {
		t.Errorf("Expected 8 states of test-pool and 1 of removed, got %d series", series)
	}
	for _, cell := range []string{
		fmt.Sprintf(`id="queue-size">%d<`, int(got["arvm_queue_size"])),
		fmt.Sprintf(`id="active-jobs">%d<`, int(got["arvm_active_jobs"])),
		"not in the configuration",
		"disabled",
	} {
		if !strings.Contains(page, cell) {
			t.Errorf("Expected the page to have %s", cell)
		}
	}
}

func TestDashboard_BackendUnavailable(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	createRunner(t, s, "1", "removed", "busy") // Its pool has no backend
	const badge = "backend unavailable</span>"
	works := true
	srv.poolMgr.WatchBackends(func(string) bool { return works })
	for _, works = range []bool{true, false} {
		for _, path := range []string{"/", "/pools"} {
			want := 0
			if !works {
				want = 1
			}
			if got := strings.Count(visit(srv, http.MethodGet, path, "", "").Body.String(), badge); got != want {
				t.Errorf("%s: expected %d badges with works=%v, got %d", path, want, works, got)
			}
		}
	}
}

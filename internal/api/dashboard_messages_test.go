package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/dashboard"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// flashOf returns the error that dashboard.js shows for an answer. A browser
// turns each byte of a header into a character.
func flashOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var letters []rune
	for _, b := range []byte(w.Header().Get("HX-Trigger")) {
		if b < ' ' || b > '~' {
			t.Errorf("Expected a header with only ASCII, got %q", w.Header().Get("HX-Trigger"))
		}
		letters = append(letters, rune(b))
	}
	var trigger map[string]string
	if err := json.Unmarshal([]byte(string(letters)), &trigger); err != nil {
		t.Fatalf("Expected a message, got %d, %v, %v", w.Code, w.Header(), err)
	}
	return trigger["arvm-flash"]
}

func TestDashboard_ErrorsHaveNames(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	_, admin := createToken(t, s, store.ScopeAdmin)

	// It must arrive as it is, and never as markup
	const name, escaped = "é許\U0001F600\x7f<b>x", "é許\U0001F600\x7f&lt;b&gt;x"
	for _, tt := range []struct{ path, back, kind string }{
		{"/runners/%s/delete", "/runners", "Runner"},
		{"/pools/%s/enable", "/pools", "Pool"},
		{"/pools/%s/disable", "/pools", "Pool"},
		{"/tokens/%s/revoke", "/tokens", "Token"},
	} {
		path := strings.Replace(tt.path, "%s", "x-1", 1)
		w := visit(srv, http.MethodPost, path, admin, "", asHTMX)
		if got, want := flashOf(t, w), tt.kind+" x-1 not found"; w.Code != http.StatusNotFound || got != want || w.Body.Len() != 0 {
			t.Errorf("%s: expected 404 with only %q, got %d, %q, %q", path, want, w.Code, got, w.Body)
		}

		path = strings.Replace(tt.path, "%s", url.PathEscape(name), 1)
		w = visit(srv, http.MethodPost, path, admin, "", asHTMX)
		if got, want := flashOf(t, w), tt.kind+" "+name+" not found"; got != want {
			t.Errorf("%s: expected %q, got %q", path, want, got)
		}

		w = visit(srv, http.MethodPost, path, admin, "")
		checkStatus(t, w, http.StatusSeeOther, tt.back)
		flash := setCookie(w, dashboard.FlashCookie)
		if flash == nil {
			t.Fatalf("%s: expected a flash message", path)
		}
		w = visit(srv, http.MethodGet, tt.back, admin, "", func(r *http.Request) { r.AddCookie(flash) })
		checkBody(t, w, tt.kind+" "+escaped+" not found</div>")
		checkNoBody(t, w, "<b>")
	}

	for path, want := range map[string]string{
		"/runners/x-1":               "Runner x-1 not found",
		"/runners/x-1/delete":        "Runner x-1 not found",
		"/runners/x-1/logs":          "Runner x-1 not found",
		"/runners/x-1/logs?follow=1": "Runner x-1 not found",
		"/tokens/x-1/revoke":         "Token x-1 not found",
	} {
		w := visit(srv, http.MethodGet, path, admin, "")
		checkStatus(t, w, http.StatusNotFound, "")
		checkBody(t, w, want)
	}
}

func TestDashboard_FailedActionsHaveNames(t *testing.T) {
	srv, _, b := setupLogsWith(t, withDashboard("none"))
	b.OnDelete(func(context.Context) error { return errors.New("no route to host") })
	const want = "Failed to delete runner r1: failed to delete instance: no route to host"

	w := visit(srv, http.MethodPost, "/runners/r1/delete", "", "", asHTMX)
	if got := flashOf(t, w); w.Code != http.StatusInternalServerError || got != want {
		t.Errorf("Expected 500 with %q, got %d, %q", want, w.Code, got)
	}

	w = visit(srv, http.MethodPost, "/runners/r1/delete", "", "")
	checkStatus(t, w, http.StatusSeeOther, "/runners")
	flash := setCookie(w, dashboard.FlashCookie)
	if flash == nil {
		t.Fatal("Expected a flash message")
	}
	w = visit(srv, http.MethodGet, "/runners", "", "", func(r *http.Request) { r.AddCookie(flash) })
	checkBody(t, w, want, "alert-danger")
}

func TestDashboard_DatabaseErrorsHaveNames(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	token, admin := createToken(t, s, store.ScopeAdmin)
	createRunner(t, s, "r1", "test-pool", "idle")

	check := func(path, back, want string) {
		t.Helper()
		w := visit(srv, http.MethodPost, path, admin, "", asHTMX)
		if got := flashOf(t, w); w.Code != http.StatusInternalServerError || !strings.HasPrefix(got, want) {
			t.Errorf("%s: expected 500 with %q, got %d, %q", path, want, w.Code, got)
		}
		if back != "" {
			checkStatus(t, visit(srv, http.MethodPost, path, admin, ""), http.StatusSeeOther, back)
		}
	}

	// The token must still be found, so only saving it fails
	if _, err := s.DB().Exec("CREATE TRIGGER full BEFORE UPDATE OF revoked ON api_tokens BEGIN SELECT RAISE(FAIL, 'disk full'); END"); err != nil {
		t.Fatal(err)
	}
	check("/tokens/"+token.ID+"/revoke", "/tokens", "Failed to revoke token "+token.ID+": ")

	s.Close()
	admin = "" // Not needed for the others, and cannot be checked anymore
	check("/runners/r1/delete", "/runners", "Failed to delete runner r1: failed to load runner r1: ")
	check("/pools/test-pool/enable", "", "failed to count the runners of pool test-pool: ")
	check("/pools/test-pool/disable", "/pools", "Failed to disable pool test-pool: failed to save the state of pool test-pool: ")
	w := visit(srv, http.MethodPost, "/pause", "", "")
	checkStatus(t, w, http.StatusSeeOther, "/")
	next := withHeader("Cookie", w.Result().Cookies()[0].String())
	checkBody(t, visit(srv, http.MethodGet, "/pools", "", "", next), "That did not work: failed to save the pause: ", "alert-danger")
}

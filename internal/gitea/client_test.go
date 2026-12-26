package gitea

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	testToken             = "0123456789abcdef0123456789abcdef01234567"
	testRegistrationToken = "RegistrationToken00000000000000000000000"
)

// fakeGitea answers requests by method and path, and records them.
type fakeGitea struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
}

func newFakeGitea(t *testing.T, handlers map[string]http.HandlerFunc) *fakeGitea {
	t.Helper()
	f := &fakeGitea{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.requests = append(f.requests, request)
		f.mu.Unlock()

		wantAuth := "token " + testToken
		if strings.HasSuffix(r.URL.Path, registerPath) {
			wantAuth = ""
		}
		if got := r.Header.Get("Authorization"); got != wantAuth {
			t.Errorf("%s: expected Authorization %q, got %q", request, wantAuth, got)
		}
		handler, ok := handlers[request]
		if !ok {
			// Like Gitea, which answers unknown routes without JSON
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitea) checkRequests(t *testing.T, want ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.requests, want) {
		t.Errorf("Expected requests %q, got %q", want, f.requests)
	}
}

func (f *fakeGitea) requested(request string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.requests, request)
}

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func testConfig(address string) config.GiteaConfig {
	return config.GiteaConfig{
		URL:   address,
		Token: testToken,
		Scope: config.ScopeConfig{Type: "organization", Name: "org1"},
	}
}

func testClient(t *testing.T, address string) *Client {
	t.Helper()
	c, err := NewClient(testConfig(address), metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewClientToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	missing := filepath.Join(dir, "missing")

	for _, tt := range []struct {
		name, token, path, want string
	}{
		{"path with a newline", "", write("newline", testToken+"\n"), testToken},
		{"path with a missing file", "", missing, ""},
		{"path with an empty file", "", write("empty", "\n"), ""},
		{"path with another file", "", write("two", "hunter2 one\nhunter2 two\n"), ""},
		{"inline", testToken, "", testToken},
		{"inline and path", testToken, write("other", "fromfile"), testToken},
		{"inline and path with a missing file", testToken, missing, testToken},
		{"neither", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig("http://gitea.example.com")
			cfg.Token, cfg.TokenPath = tt.token, tt.path
			c, err := NewClient(cfg, metrics.New())
			if tt.want == "" {
				if err == nil {
					t.Fatal("Expected an error")
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("Expected an error without the file's content, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.token != tt.want {
				t.Errorf("Expected token %q, got %q", tt.want, c.token)
			}
		})
	}
}

func TestNewClientInvalid(t *testing.T) {
	for name, change := range map[string]func(*config.GiteaConfig){
		"no url":               func(c *config.GiteaConfig) { c.URL = "" },
		"url with credentials": func(c *config.GiteaConfig) { c.URL = "http://user:hunter2@gitea.example.com" },
		"malformed url":        func(c *config.GiteaConfig) { c.URL = "http://user:hunter2@gitea:x" },
		"unknown scope":        func(c *config.GiteaConfig) { c.Scope.Type = "user" },
		"organization unnamed": func(c *config.GiteaConfig) { c.Scope.Name = "" },
		"repository without owner": func(c *config.GiteaConfig) {
			c.Scope = config.ScopeConfig{Type: "repository", Name: "repo1"}
		},
		"repository with a slash": func(c *config.GiteaConfig) {
			c.Scope = config.ScopeConfig{Type: "repository", Name: "org1/repo1/x"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig("http://gitea.example.com")
			change(&cfg)
			_, err := NewClient(cfg, metrics.New())
			if err == nil {
				t.Fatal("Expected an error")
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("Expected an error without the password, got %v", err)
			}
		})
	}
}

func TestScopes(t *testing.T) {
	for _, tt := range []struct {
		scope config.ScopeConfig
		path  string
	}{
		{config.ScopeConfig{Type: "instance"}, "/api/v1/admin/actions"},
		{config.ScopeConfig{Type: "organization", Name: "org1"}, "/api/v1/orgs/org1/actions"},
		{config.ScopeConfig{Type: "repository", Name: "org1/repo1"}, "/api/v1/repos/org1/repo1/actions"},
	} {
		t.Run(tt.scope.Type, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				"GET " + tt.path + "/jobs":                        respond(http.StatusOK, `{"jobs":[],"total_count":0}`),
				"POST " + tt.path + "/runners/registration-token": respond(http.StatusOK, `{"token":"`+testRegistrationToken+`"}`),
				"GET " + tt.path + "/runners/42":                  respond(http.StatusOK, `{"id":42,"name":"r","status":"online","busy":true}`),
				"DELETE " + tt.path + "/runners/42":               respond(http.StatusNoContent, ""),
				"PATCH " + tt.path + "/runners/42": func(w http.ResponseWriter, r *http.Request) {
					if body, _ := io.ReadAll(r.Body); string(body) != `{"disabled":true}` || r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("Unexpected request %q with %v", body, r.Header)
					}
					respond(http.StatusOK, `{"id":42,"name":"r","disabled":true}`)(w, r)
				},
			})
			cfg := testConfig(f.URL)
			cfg.Scope = tt.scope
			c, err := NewClient(cfg, metrics.New())
			if err != nil {
				t.Fatal(err)
			}

			if _, err := c.ListJobs(t.Context(), JobInProgress); err != nil {
				t.Error(err)
			}
			if token, err := c.createRegistrationToken(t.Context()); err != nil || token != testRegistrationToken {
				t.Errorf("Expected the registration token, got %q and %v", token, err)
			}
			runner, err := c.GetRunner(t.Context(), 42)
			if err != nil {
				t.Fatal(err)
			}
			if *runner != (Runner{ID: 42, Name: "r", Status: "online", Busy: true}) || !runner.Online() {
				t.Errorf("Unexpected runner %+v", runner)
			}
			if err := c.DisableRunner(t.Context(), 42); err != nil {
				t.Error(err)
			}
			if err := c.DeleteRunner(t.Context(), 42); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestDisableRunnerIgnored checks that an answer which does not confirm the change is
// an error, as from a server that is too old.
func TestDisableRunnerIgnored(t *testing.T) {
	for _, body := range []string{`{"id":42,"name":"r"}`, `{"id":41,"disabled":true}`, `{}`, `<html>`} {
		f := newFakeGitea(t, map[string]http.HandlerFunc{"PATCH /api/v1/orgs/org1/actions/runners/42": respond(http.StatusOK, body)})
		if err := testClient(t, f.URL).DisableRunner(t.Context(), 42); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Expected an error for %s, got %v", body, err)
		}
	}
}

// TestUnavailable checks which errors mean that other requests would fail too.
func TestUnavailable(t *testing.T) {
	const giteaError = `{"message":"m","url":"http://gitea.example.com/api/swagger"}`
	for _, tt := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusUnauthorized, giteaError, true},
		{http.StatusForbidden, giteaError, true},
		{http.StatusTooManyRequests, "", true},
		{http.StatusBadGateway, "", true},
		{http.StatusServiceUnavailable, "", true},
		{http.StatusGatewayTimeout, "", true},
		{http.StatusNotFound, "404 page not found", true},
		{http.StatusInternalServerError, giteaError, false},
		{http.StatusOK, "<html>", false},
	} {
		f := newFakeGitea(t, map[string]http.HandlerFunc{"GET /api/v1/orgs/org1/actions/runners/42": respond(tt.status, tt.body)})
		if _, err := testClient(t, f.URL).GetRunner(t.Context(), 42); err == nil || errors.Is(err, types.ErrProviderUnavailable) != tt.want {
			t.Errorf("%d %s: expected unavailable to be %v, got %v", tt.status, tt.body, tt.want, err)
		}
	}

	f := newFakeGitea(t, nil)
	c := testClient(t, f.URL)
	f.Close()
	if _, err := c.GetRunner(t.Context(), 42); !errors.Is(err, types.ErrProviderUnavailable) {
		t.Errorf("Expected a closed port to be unavailable, got %v", err)
	}
}

// TestNotFound checks that a runner or job is only gone if Gitea itself says so
// and the token still has access to the place where it would be.
func TestNotFound(t *testing.T) {
	const (
		runners  = "/api/v1/orgs/org1/actions/runners"
		jobs     = "/api/v1/repos/org1/repo1/actions/jobs"
		notFound = `{"message":"not found","url":"http://gitea.example.com/api/swagger"}`
	)
	// Another runner or job can be the one in the list, and be of any size
	huge := strings.Repeat("x", maxAnswerSize)
	lists := func(w http.ResponseWriter, r *http.Request) {
		field := path.Base(r.URL.Path)
		respond(http.StatusOK, `{"`+field+`":[{"id":1,"labels":["`+huge+`"]}],"total_count":1}`)(w, r)
	}
	for _, tt := range []struct {
		name, body     string
		list           http.HandlerFunc
		gone, noAccess bool
	}{
		{"gone", notFound, lists, true, false},
		{"access lost", notFound, respond(http.StatusNotFound, notFound), false, true},
		{"access denied", notFound, respond(http.StatusForbidden, notFound), false, false},
		{"list fails", notFound, respond(http.StatusInternalServerError, ""), false, false},
		{"list is a login page", notFound, respond(http.StatusOK, "<html>"), false, false},
		{"list is something else", notFound, respond(http.StatusOK, "{}"), false, false},
		{"plain text", "404 page not found\n", lists, false, false},
		{"empty", "", lists, false, false},
		{"json without url", `{"message":"not found"}`, lists, false, false},
		{"json without message", `{"url":"http://gitea.example.com/api/swagger"}`, lists, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			answer := respond(http.StatusNotFound, tt.body)
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				"GET " + runners + "/42": answer, "DELETE " + runners + "/42": answer, "PATCH " + runners + "/42": answer, "GET " + jobs + "/7": answer,
				"GET " + runners: tt.list, "GET " + jobs: tt.list,
			})
			c := testClient(t, f.URL)

			if _, err := c.GetRunner(t.Context(), 42); err == nil || errors.Is(err, ErrNotFound) != tt.gone {
				t.Errorf("GetRunner: expected not found to be %v, got %v", tt.gone, err)
			}
			_, err := c.GetJob(t.Context(), "org1/repo1", 7)
			if err == nil || errors.Is(err, ErrNotFound) != tt.gone || errors.Is(err, ErrRepositoryNotFound) != tt.noAccess {
				t.Errorf("GetJob: expected not found to be %v and no access to be %v, got %v", tt.gone, tt.noAccess, err)
			}
			if err := c.DisableRunner(t.Context(), 42); err == nil || errors.Is(err, ErrNotFound) != tt.gone {
				t.Errorf("DisableRunner: expected not found to be %v, got %v", tt.gone, err)
			}
			if err := c.DeleteRunner(t.Context(), 42); (err == nil) != tt.gone {
				t.Errorf("DeleteRunner: expected success to be %v, got %v", tt.gone, err)
			}
		})
	}
}

// TestScopeNotFound checks that a wrong scope is explained.
func TestScopeNotFound(t *testing.T) {
	answer := respond(http.StatusNotFound, `{"message":"not found","url":"http://gitea.example.com/api/swagger"}`)
	f := newFakeGitea(t, map[string]http.HandlerFunc{"GET /api/v1/orgs/org1/actions/jobs": answer, tokenRequest: answer})
	c := testClient(t, f.URL)
	_, listErr := c.ListJobs(t.Context(), JobQueued)
	_, registerErr := c.Register(t.Context(), "r", []string{"linux"})
	for _, err := range []error{listErr, registerErr} {
		if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "check gitea.scope and what the token has access to") {
			t.Errorf("Expected an error about the scope, got %v", err)
		}
	}
}

// TestPrintClient checks that no way of printing the client shows its token.
func TestPrintClient(t *testing.T) {
	checkPrint(t, testClient(t, "http://gitea.example.com"), "gitea.example.com", testToken)
}

// checkPrint prints and logs v in all common ways.
func checkPrint(t *testing.T, v any, want string, secrets ...string) {
	t.Helper()
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("test", "v", v)
	var jsonLogs bytes.Buffer
	slog.New(slog.NewJSONHandler(&jsonLogs, nil)).Info("test", "v", v)
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	printed := []string{logs.String()}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		printed = append(printed, fmt.Sprintf(format, v))
	}
	for _, text := range printed {
		if !strings.Contains(text, want) {
			t.Errorf("Expected %q in %q", want, text)
		}
	}
	for _, text := range append(printed, string(encoded), jsonLogs.String()) {
		for _, secret := range secrets {
			if strings.Contains(text, secret) || strings.Contains(text, hex.EncodeToString([]byte(secret))) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(secret))) {
				t.Errorf("Expected no secret in %q", text)
			}
		}
	}
}

// TestUnexpectedSuccess checks that a page with status 200, such as a login
// page, is no runner, no job and no deletion.
func TestUnexpectedSuccess(t *testing.T) {
	srv := httptest.NewServer(respond(http.StatusOK, "{}"))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if runner, err := c.GetRunner(t.Context(), 42); err == nil {
		t.Errorf("Expected an error, got runner %+v", runner)
	}
	if job, err := c.GetJob(t.Context(), "org1/repo1", 7); err == nil {
		t.Errorf("Expected an error, got job %+v", job)
	}
	if err := c.DeleteRunner(t.Context(), 42); err == nil {
		t.Error("Expected an error for the deletion")
	}
}

func TestGetJobOtherID(t *testing.T) {
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		"GET /api/v1/repos/org1/repo1/actions/jobs/7": respond(http.StatusOK, jobJSON(8, "http://gitea.example.com")),
	})
	if job, err := testClient(t, f.URL).GetJob(t.Context(), "org1/repo1", 7); err == nil {
		t.Errorf("Expected an error, got job %+v", job)
	}
}

// lockedBuffer can be written while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSecretsHidden checks that neither errors nor logs have the access token or
// the registration token, also if the server sends back what it received.
func TestSecretsHidden(t *testing.T) {
	// net/http can only log to the standard logger
	var logs lockedBuffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	closed := make(chan struct{}, 2)
	raw := func(response string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(conn, response)
			_ = conn.Close()
		}
	}
	// afterwards sends more than the answer, and returns once the client has
	// closed the connection, before which it would log that
	afterwards := func(secrets string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n"+secrets)
			_, _ = io.Copy(io.Discard, buf)
			_ = conn.Close()
			closed <- struct{}{}
		}
	}
	redirect := func(location string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("Expected an error")
		}
		for e := err; e != nil; e = errors.Unwrap(e) {
			// Also a part of a token is too much
			if text := e.Error(); strings.Contains(text, testToken[:8]) || strings.Contains(text, testRegistrationToken[:8]) {
				t.Errorf("Expected an error without tokens, got %q", text)
			}
		}
	}

	for name, answer := range map[string]func(secrets string) http.HandlerFunc{
		"401": func(s string) http.HandlerFunc {
			return respond(http.StatusUnauthorized, `{"message":"invalid token `+s+`","url":"http://gitea.example.com/api/swagger"}`)
		},
		"401 long message": func(s string) http.HandlerFunc {
			return respond(http.StatusUnauthorized, `{"message":"`+strings.Repeat("x", maxMessageLength-10)+s+`"}`)
		},
		"401 plain text": func(s string) http.HandlerFunc { return respond(http.StatusUnauthorized, s) },
		"500 from the service": func(s string) http.HandlerFunc {
			return respond(http.StatusInternalServerError, `{"code":"unknown","message":"`+s+`"}`)
		},
		"invalid json":        func(s string) http.HandlerFunc { return respond(http.StatusOK, `{"token": `+s) },
		"unexpected types":    func(s string) http.HandlerFunc { return respond(http.StatusOK, `{"jobs":"`+s+`","runner":"`+s+`"}`) },
		"not http":            func(s string) http.HandlerFunc { return raw(s + "\r\n\r\n") },
		"closed connection":   func(s string) http.HandlerFunc { return raw("") },
		"more than an answer": afterwards,
		"redirect":            func(s string) http.HandlerFunc { return redirect("http://127.0.0.1:1/?token=" + s) },
		"malformed redirect":  func(s string) http.HandlerFunc { return redirect("http://[" + s) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				"GET /api/v1/orgs/org1/actions/jobs": answer(testToken),
				tokenRequest:                         tokenResponse(),
				registerRequest:                      answer(testToken + "." + testRegistrationToken),
			})
			c := testClient(t, f.URL)
			_, err := c.ListJobs(t.Context(), JobQueued)
			check(t, err)
			_, err = c.Register(t.Context(), "r", []string{"linux"})
			check(t, err)
		})
	}

	t.Run("closed port", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		c := testClient(t, srv.URL)
		_, err := c.ListJobs(t.Context(), JobQueued)
		check(t, err)
		_, err = c.Register(t.Context(), "r", []string{"linux"})
		check(t, err)
	})

	// The connections of "more than an answer"
	<-closed
	<-closed
	if s := logs.String(); strings.Contains(s, testToken[:8]) || strings.Contains(s, testRegistrationToken[:8]) {
		t.Errorf("Expected a log without tokens, got %q", s)
	}
}

// TestMissingPermission checks that the error has Gitea's explanation of which
// permission the token lacks.
func TestMissingPermission(t *testing.T) {
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		"GET /api/v1/repos/org1/repo1/actions/jobs/7": respond(http.StatusForbidden,
			`{"message":"token does not have at least one of required scope(s), required=[read:repository], token scope=write:organization","url":"http://gitea.example.com/api/swagger"}`),
	})
	_, err := testClient(t, f.URL).GetJob(t.Context(), "org1/repo1", 7)
	if err == nil || !strings.Contains(err.Error(), "403 Forbidden") || !strings.Contains(err.Error(), "required=[read:repository]") {
		t.Errorf("Expected an error that names read:repository, got %v", err)
	}
}

func TestRedirects(t *testing.T) {
	var mu sync.Mutex
	var other []string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		other = append(other, r.Method+" "+r.URL.Path)
	}))
	defer elsewhere.Close()

	const runner, renamed = "/api/v1/orgs/org1/actions/runners/42", "/api/v1/orgs/renamed/actions/runners/42"
	to := func(location string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, location, status) }
	}
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		"GET /api/v1/orgs/org1/actions/jobs": to(elsewhere.URL+"/jobs", http.StatusFound),
		tokenRequest:                         tokenResponse(),
		registerRequest:                      to(elsewhere.URL+"/register", http.StatusPermanentRedirect),
		// Would become a GET request that succeeds
		"DELETE " + runner: to(renamed, http.StatusMovedPermanently),
		"GET " + runner:    to(renamed, http.StatusMovedPermanently),
		"GET " + renamed:   respond(http.StatusOK, `{"id":42,"name":"r"}`),
	})
	c := testClient(t, f.URL)

	if _, err := c.ListJobs(t.Context(), JobQueued); err == nil {
		t.Error("Expected an error for a redirect to another server")
	}
	if _, err := c.Register(t.Context(), "r", []string{"linux"}); err == nil {
		t.Error("Expected an error for a registration that is redirected")
	}
	if err := c.DeleteRunner(t.Context(), 42); err == nil {
		t.Error("Expected an error for a deletion that is redirected")
	}
	if f.requested("GET " + renamed) {
		t.Error("Expected no other request instead of the deletion")
	}
	if _, err := c.GetRunner(t.Context(), 42); err != nil {
		t.Errorf("Expected a redirect on the same server to be followed, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(other) != 0 {
		t.Errorf("Expected no requests to the other server, got %q", other)
	}
}

func TestRequestTimeout(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done }))
	defer srv.Close()
	defer close(done)
	c := testClient(t, srv.URL)
	c.timeout = 10 * time.Millisecond
	if _, err := c.GetRunner(t.Context(), 42); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Expected a timeout, got %v", err)
	}
}

func TestCheckAccess(t *testing.T) {
	const path = "/api/v1/orgs/org1/actions/runners"
	for _, tt := range []struct {
		status int
		body   string
		want   string // In the error, or empty if there is none
	}{
		{200, `{"runners":[{"id":1`, ""},
		{200, `{"message":"` + testToken + `"}`, "invalid response"},
		{401, `{"message":"no ` + testToken + `"}`, "401"},
		{404, `{"message":"x","url":"y"}`, "check gitea.scope"},
	} {
		f := newFakeGitea(t, map[string]http.HandlerFunc{"GET " + path: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = w.Write([]byte(tt.body))
		}})
		err := testClient(t, f.URL).CheckAccess(t.Context())
		if (err == nil) != (tt.want == "") || err != nil && (!strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), testToken)) {
			t.Errorf("Expected %q for %s, got %v", tt.want, tt.body, err)
		}
		if want := []string{"GET " + path}; !slices.Equal(f.requests, want) {
			t.Errorf("Expected %v, got %v", want, f.requests)
		}
	}
}

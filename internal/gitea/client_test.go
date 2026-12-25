package gitea

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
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

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func jobJSON(id int64, address string) string {
	return fmt.Sprintf(`{"id":%d,"url":"%s/api/v1/repos/org1/repo1/actions/jobs/%d","status":"queued","runner_id":0,"started_at":"1970-01-01T00:00:00Z"}`, id, address, id)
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
	c, err := NewClient(testConfig(address))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewClientToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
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
			c, err := NewClient(cfg)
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
			_, err := NewClient(cfg)
			if err == nil {
				t.Fatal("Expected an error")
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("Expected an error without the password, got %v", err)
			}
		})
	}
}

// TestListJobsPages checks that all pages are read when the server's pages are
// smaller than asked for, and that a job on two pages is returned once.
func TestListJobsPages(t *testing.T) {
	pages := map[string][]int64{"1": {7, 3}, "2": {7, 9}, "3": {12}}
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		"GET /api/v1/orgs/org1/actions/jobs": func(w http.ResponseWriter, r *http.Request) {
			if got := r.URL.Query().Get("status"); got != JobQueued {
				t.Errorf("Expected status queued, got %q", got)
			}
			var jobs []string
			for _, id := range pages[r.URL.Query().Get("page")] {
				jobs = append(jobs, jobJSON(id, "http://other.example.com"))
			}
			// Following this link would send the token to another server
			w.Header().Set("Link", `<http://other.example.com/api/v1/orgs/org1/actions/jobs?page=2>; rel="next"`)
			_, _ = fmt.Fprintf(w, `{"jobs":[%s],"total_count":5}`, strings.Join(jobs, ","))
		},
	})

	jobs, err := testClient(t, f.URL).ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, job := range jobs {
		ids = append(ids, job.ID)
		if job.Repository != "org1/repo1" {
			t.Errorf("Expected repository org1/repo1, got %q", job.Repository)
		}
		if !job.StartedAt.IsZero() {
			t.Errorf("Expected no start time, got %v", job.StartedAt)
		}
	}
	if want := []int64{3, 7, 9, 12}; !slices.Equal(ids, want) {
		t.Errorf("Expected jobs %v, got %v", want, ids)
	}
	list := "GET /api/v1/orgs/org1/actions/jobs"
	f.checkRequests(t, list, list, list)
}

// TestListJobsInvalid checks that an answer that is not Gitea's does not look
// like an empty list, which would remove all demand.
func TestListJobsInvalid(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		valid      bool
	}{
		{"no jobs", `{"jobs":[],"total_count":0}`, true},
		{"html", "<html>", false},
		{"no list", "{}", false},
		{"job without url", `{"jobs":[{"id":1}],"total_count":1}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				"GET /api/v1/orgs/org1/actions/jobs": respond(http.StatusOK, tt.body),
			})
			jobs, err := testClient(t, f.URL).ListJobs(t.Context(), JobQueued)
			if (err == nil) != tt.valid || len(jobs) != 0 {
				t.Errorf("Expected valid to be %v, got jobs %v and error %v", tt.valid, jobs, err)
			}
		})
	}
}

// TestGetJobOtherHost checks that a job is fetched from gitea.url, also if both
// addresses have different paths.
func TestGetJobOtherHost(t *testing.T) {
	const list, get = "GET /git/api/v1/orgs/org1/actions/jobs", "GET /git/api/v1/repos/org1/repo1/actions/jobs/7"
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		list: respond(http.StatusOK, `{"jobs":[`+jobJSON(7, "https://other.example.com/sub")+`],"total_count":1}`),
		get: respond(http.StatusOK,
			`{"id":7,"url":"https://other.example.com/sub/api/v1/repos/org1/repo1/actions/jobs/7","status":"completed","conclusion":"success","runner_id":42}`),
	})
	c := testClient(t, f.URL+"/git/")
	jobs, err := c.ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.GetJob(t.Context(), jobs[0].Repository, jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != JobCompleted || job.Conclusion != "success" || job.RunnerID != 42 || job.RunnerName != "" || job.Repository != "org1/repo1" {
		t.Errorf("Unexpected job %+v", job)
	}
	f.checkRequests(t, list, get)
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
			})
			cfg := testConfig(f.URL)
			cfg.Scope = tt.scope
			c, err := NewClient(cfg)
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
			if err := c.DeleteRunner(t.Context(), 42); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestNotFound checks that only Gitea's own 404 means that something is gone.
func TestNotFound(t *testing.T) {
	const runner, job = "/api/v1/orgs/org1/actions/runners/42", "/api/v1/repos/org1/repo1/actions/jobs/7"
	for _, tt := range []struct {
		name, body string
		gone       bool
	}{
		{"gitea", `{"message":"runner with id 42: resource does not exist","url":"http://gitea.example.com/api/swagger"}`, true},
		{"plain text", "404 page not found\n", false},
		{"empty", "", false},
		{"json without url", `{"message":"not found"}`, false},
		{"json without message", `{"url":"http://gitea.example.com/api/swagger"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			answer := respond(http.StatusNotFound, tt.body)
			f := newFakeGitea(t, map[string]http.HandlerFunc{"GET " + runner: answer, "DELETE " + runner: answer, "GET " + job: answer})
			c := testClient(t, f.URL)

			if _, err := c.GetRunner(t.Context(), 42); err == nil || errors.Is(err, ErrNotFound) != tt.gone {
				t.Errorf("GetRunner: expected not found to be %v, got %v", tt.gone, err)
			}
			if _, err := c.GetJob(t.Context(), "org1/repo1", 7); err == nil || errors.Is(err, ErrNotFound) != tt.gone {
				t.Errorf("GetJob: expected not found to be %v, got %v", tt.gone, err)
			}
			if err := c.DeleteRunner(t.Context(), 42); (err == nil) != tt.gone {
				t.Errorf("DeleteRunner: expected success to be %v, got %v", tt.gone, err)
			}
		})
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

// TestSecretsHidden checks that neither errors nor logs have the access token or
// the registration token, also if the server sends back what it received.
func TestSecretsHidden(t *testing.T) {
	// net/http can only log to the standard logger
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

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
		"invalid json":       func(s string) http.HandlerFunc { return respond(http.StatusOK, `{"token": `+s) },
		"unexpected types":   func(s string) http.HandlerFunc { return respond(http.StatusOK, `{"jobs":"`+s+`","runner":"`+s+`"}`) },
		"not http":           func(s string) http.HandlerFunc { return raw(s + "\r\n\r\n") },
		"closed connection":  func(s string) http.HandlerFunc { return raw("") },
		"redirect":           func(s string) http.HandlerFunc { return redirect("http://127.0.0.1:1/?token=" + s) },
		"malformed redirect": func(s string) http.HandlerFunc { return redirect("http://[" + s) },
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

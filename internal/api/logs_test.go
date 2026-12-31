package api

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// setupLogs returns a server with a started runner whose ID is r1.
func setupLogs(t *testing.T) (*Server, *store.Store, *backendtest.Fake) {
	t.Helper()
	return setupLogsWith(t, nil)
}

// setupLogsWith is setupLogs with a change to the API configuration.
func setupLogsWith(t *testing.T, change func(*config.APIConfig)) (*Server, *store.Store, *backendtest.Fake) {
	t.Helper()
	srv, s := setupTestServerWith(t, change)
	t.Cleanup(func() { s.Close() })

	b := &backendtest.Fake{}
	srv.runnerMgr = runner.NewManager(s, b.Backends(), runner.Providers{}, srv.poolMgr, runner.Options{
		FollowInterval: time.Millisecond,
		LogTimeout:     time.Minute,
	}, srv.log)

	if err := s.CreateRunner(&store.Runner{ID: "r1", Name: "r1", PoolID: "test-pool", State: "idle"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("UPDATE runners SET instance_id = id, github_runner_id = 42"); err != nil {
		t.Fatal(err)
	}
	return srv, s, b
}

// serve starts the server on a free port and returns its address.
func serve(t *testing.T, srv *Server) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.server.Serve(listener) }()
	t.Cleanup(func() { _ = srv.server.Close() })
	return "http://" + listener.Addr().String()
}

// follow opens a stream of r1's logs and waits for its first line.
func follow(t *testing.T, ctx context.Context, url, want string) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/api/v1/runners/r1/logs?follow=true", nil)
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
	return resp, r
}

func TestGetRunnerLogs(t *testing.T) {
	srv, _, b := setupLogs(t)
	b.Append("<script>hello</script>\x1b[31m\n")

	for _, when := range []string{"live", "deleted"} {
		for _, query := range []string{"", "?follow=true"} {
			if when == "live" && query != "" {
				continue
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, "/api/v1/runners/r1/logs"+query, nil))
			if want := "[runner] <script>hello</script>?[31m\n"; w.Code != http.StatusOK || w.Body.String() != want {
				t.Errorf("%s%s: expected %q, got %d, %q", when, query, want, w.Code, w.Body)
			}
			if w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s%s: unexpected headers: %v", when, query, w.Header())
			}
		}
		if err := srv.runnerMgr.Delete(context.Background(), "r1"); when == "live" && err != nil {
			t.Fatal(err)
		}
	}
}

func TestGetRunnerLogs_NotFound(t *testing.T) {
	srv, _, _ := setupLogs(t)
	for _, query := range []string{"", "?follow=true"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, "/api/v1/runners/unknown/logs"+query, nil))
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "Runner not found") {
			t.Errorf("%q: expected 404, got %d, %s", query, w.Code, w.Body)
		}
	}
}

func TestFollowRunnerLogs_ClientDisconnects(t *testing.T) {
	srv, _, b := setupLogs(t)
	b.Append("hello\n")
	url := serve(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	follow(t, ctx, url, "[runner] hello\n")
	cancel()

	// The server stops reading from the instance
	deadline := time.Now().Add(10 * time.Second)
	for {
		reads := b.Reads()
		time.Sleep(50 * time.Millisecond)
		if b.Reads() == reads {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Expected the server to stop following")
		}
	}
}

func TestFollowRunnerLogs_Shutdown(t *testing.T) {
	for _, hung := range []bool{false, true} {
		srv, _, b := setupLogs(t)
		b.Append("hello\n")
		url := serve(t, srv)
		_, r := follow(t, context.Background(), url, "[runner] hello\n")

		if hung {
			hang, reading := make(chan struct{}), make(chan struct{}, 1)
			defer close(hang)
			b.OnRead(func(ctx context.Context) (*types.ExecResult, error) {
				select {
				case reading <- struct{}{}:
				default:
				}
				<-hang
				return nil, errors.New("hung")
			})
			<-reading
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Expected streams not to hold up the shutdown, got %v", err)
		}
		// The client sees a normal end
		if rest, err := r.ReadString('\n'); rest != "" || err == nil || err.Error() != "EOF" {
			t.Errorf("Expected the end of the stream, got %q, %v", rest, err)
		}
	}
}

// The logs of a lost runner can have details of its job, so the documentation says
// who can read them.
func TestGetRunnerLogs_DiagNeedsToken(t *testing.T) {
	for mode, want := range map[string]int{"required": http.StatusUnauthorized, "optional": http.StatusOK} {
		srv, s, _ := setupLogsWith(t, func(cfg *config.APIConfig) { cfg.Auth.Mode = mode })
		if err := s.AddRunnerLogOnce("r1", "diag", "job message\n"); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, newRequest(http.MethodGet, "/api/v1/runners/r1/logs", nil))
		if w.Code != want || strings.Contains(w.Body.String(), "[diag] job message\n") != (want == http.StatusOK) {
			t.Errorf("%s: expected %d, got %d, %q", mode, want, w.Code, w.Body.String())
		}
	}
}

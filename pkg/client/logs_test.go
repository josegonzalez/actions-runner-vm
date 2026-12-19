package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// syncBuffer is a buffer that can be read while it is written to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForText(t *testing.T, b *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(b.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("Timeout waiting for %q, got %.200q", want, b.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// TestFollowRunnerLogs_PastTimeouts follows the real API for longer than the
// timeouts of both the server and the client.
func TestFollowRunnerLogs_PastTimeouts(t *testing.T) {
	const timeout = 200 * time.Millisecond

	for _, http2 := range []bool{false, true} {
		name := "HTTP/1.1"
		if http2 {
			name = "HTTP/2"
		}
		t.Run(name, func(t *testing.T) {
			s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			if err := s.CreateRunner(&store.Runner{ID: "r1", Name: "r1", PoolID: "linux", State: "idle"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB().Exec("UPDATE runners SET instance_id = id, github_runner_id = 42"); err != nil {
				t.Fatal(err)
			}

			log := logging.New("error")
			b := &backendtest.Fake{}
			poolMgr := pool.NewManager(nil, s, log)
			runnerMgr := runner.NewManager(s, b.Backends(), nil, poolMgr, runner.Options{FollowInterval: 5 * time.Millisecond}, log)
			disp := dispatcher.New(100, runnerMgr, poolMgr, log)
			cfg := config.APIConfig{Auth: config.AuthConfig{Mode: "none"}}

			server := httptest.NewUnstartedServer(api.NewServer(cfg, s, runnerMgr, poolMgr, disp, metrics.New(), log).Handler())
			server.Config.ReadTimeout, server.Config.WriteTimeout = timeout, timeout
			server.EnableHTTP2 = http2
			if http2 {
				server.StartTLS()
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)

			c := New(server.URL, "")
			c.httpClient = server.Client()
			c.httpClient.Timeout = timeout

			var got syncBuffer
			done := make(chan error, 1)
			go func() { done <- c.FollowRunnerLogs(context.Background(), "r1", &got) }()

			b.Append("first\n")
			waitForText(t, &got, "first")
			time.Sleep(3 * timeout) // Without output, so that no write extends a deadline
			long := strings.Repeat("x", 100<<10)
			b.Append(long + "\n")
			waitForText(t, &got, long+"\n")
			time.Sleep(2 * timeout)
			b.Append("last")
			if err := runnerMgr.Delete(context.Background(), "r1"); err != nil {
				t.Fatal(err)
			}

			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Expected following to end with the runner")
			}
			want := "[runner] first\n[runner] " + long + "\n[runner] last\n"
			if got.String() != want {
				t.Errorf("Expected %d bytes, got %d", len(want), len(got.String()))
			}
			logs, err := c.GetRunnerLogs(context.Background(), "r1")
			if err != nil || logs != want {
				t.Errorf("Expected the same stored logs, got %d bytes, %v", len(logs), err)
			}
		})
	}
}

func TestFollowRunnerLogs_Errors(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/missing/"):
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"Runner not found"}`)
		case strings.Contains(r.URL.Path, "/silent/"):
			<-release
		default:
			io.WriteString(w, "hello\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	defer close(release)
	c := New(server.URL, "")
	c.httpClient.Timeout = 100 * time.Millisecond

	if err := c.FollowRunnerLogs(context.Background(), "missing", io.Discard); err == nil || !strings.Contains(err.Error(), "Runner not found") {
		t.Errorf("Expected the server's reason, got %v", err)
	}
	if err := c.FollowRunnerLogs(context.Background(), "silent", io.Discard); err == nil || !strings.Contains(err.Error(), "timeout waiting") {
		t.Errorf("Expected a timeout, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got syncBuffer
	done := make(chan error, 1)
	go func() { done <- c.FollowRunnerLogs(ctx, "r1", &got) }()
	waitForText(t, &got, "hello")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Expected the context's error, got %v", err)
	}
}

package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	runnerversion "github.com/josegonzalez/actions-runner-vm/internal/runner/version"
)

// versionServer returns a server for a GitHub that sends the version that it is
// asked about to asked, and only answers once a request was canceled.
func versionServer(t *testing.T, version string, tokens bool) (srv *Server, asked chan string) {
	t.Helper()
	asked = make(chan string, 10)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // Otherwise the server does not notice a closed connection
		if tokens && strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/rate_limit") {
			_, version, _ := strings.Cut(r.URL.Path, "/deprecations/")
			asked <- version
		}
		<-r.Context().Done()
	}))
	t.Cleanup(gh.Close)

	like := newTestServer(t, "127.0.0.1:0")
	if err := like.store.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := *like.cfg
	cfg.GitHub.APIURL, cfg.Global.RunnerVersion = gh.URL, version
	srv, err := New(&cfg, like.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.store.Close() })
	srv.leftoverBackends = nil
	return srv, asked
}

// GitHub never answers, which must not keep the server from starting or stopping.
func TestRunnerVersionIsWatched(t *testing.T) {
	for _, tt := range []struct {
		name, version string
		tokens        bool
		want          string
	}{
		{"default", "", true, runnerversion.Default},
		{"configured", "2.330.0", true, "2.330.0"},
		{"no token either", "", false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, asked := versionServer(t, tt.version, tt.tokens)
			parts := &recorder{}
			parts.use(srv)
			apiServer := &servingServer{httpServer: srv.apiServer, serving: make(chan struct{})}
			srv.apiServer = apiServer

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- srv.Run(ctx) }()

			select {
			case got := <-asked:
				if got != tt.want {
					t.Errorf("Expected a request for %q, got %q", tt.want, got)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Expected a request")
			}
			select {
			case <-apiServer.serving:
			case <-time.After(30 * time.Second):
				t.Fatal("Expected the API server to start")
			}
			if got := parts.listenerStarted.Load(); got != 1 {
				t.Errorf("Expected the listener to start, got %d", got)
			}

			cancel()
			select {
			case err := <-result:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Expected Run to return")
			}
		})
	}
}

// Without a github section, there is nothing to watch.
func TestRun_NoRunnerVersion(t *testing.T) {
	srv := newTestServer(t, "127.0.0.1:0")
	srv.watchRunnerVersion, srv.watchRateLimits = nil, nil
	parts := &recorder{}
	parts.use(srv)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Run(ctx); err != nil {
		t.Error(err)
	}
}

// Run starts both loops about GitHub, and returns only after they ended.
func TestRun_Watches(t *testing.T) {
	srv := newTestServer(t, "127.0.0.1:0")
	parts := &recorder{}
	parts.use(srv)
	started, ended := make(chan struct{}, 2), atomic.Int32{}
	watch := func(ctx context.Context) {
		started <- struct{}{}
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // Such as a request that ends
		ended.Add(1)
	}
	srv.watchRunnerVersion, srv.watchRateLimits = watch, watch

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Fatal("Expected both to start")
		}
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Expected Run to return")
	}
	if got := ended.Load(); got != 2 {
		t.Errorf("Expected both to end first, got %d", got)
	}
}

// Without these, downloads would silently not be checked or not be kept.
func TestRunnerOptions(t *testing.T) {
	if runnerOptions(&config.Config{}, &github.Client{}).RunnerChecksums == nil {
		t.Error("Expected the checksums to come from GitHub")
	}
	if got := runnerOptions(&config.Config{Global: config.GlobalConfig{DataDir: "/data"}}, nil).DataDir; got != "/data" {
		t.Errorf("Expected downloads to be kept in the data directory, got %q", got)
	}
	if got := runnerOptions(&config.Config{Global: config.GlobalConfig{CachedActions: []string{"a/b@v1"}}}, nil).CachedActions; len(got) != 1 || got[0].String() != "a/b@v1" {
		t.Errorf("Expected the cached actions, got %v", got)
	}
	if runnerOptions(&config.Config{}, nil).RunnerChecksums != nil {
		t.Error("Expected no lookup without GitHub")
	}
}

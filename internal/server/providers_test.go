package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// The configuration does not go through config.Parse, so no defaults are set.
func TestNew_Providers(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		GitHub: config.GitHubConfig{
			AppID:          1,
			InstallationID: 2,
			PrivateKey:     string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
			Scope:          config.ScopeConfig{Type: "organization", Name: "o"},
		},
		Backends: []config.BackendConfig{{Name: "d1", Type: "docker"}},
		Pools:    []config.PoolConfig{{Name: "p1", Backend: "d1", Labels: []string{"linux"}, Ephemeral: true}},
		Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "test.db")},
	}

	srv, err := New(cfg, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.shutdown)
	if len(srv.listeners) != 1 || srv.watchRunnerVersion == nil {
		t.Errorf("Expected a GitHub listener, got %v", srv.listeners)
	} else if _, ok := srv.listeners[0].(*github.Listener); !ok {
		t.Errorf("Expected a GitHub listener, got %T", srv.listeners[0])
	}
}

// testGitea returns the settings of a Gitea server that does not exist.
func testGitea() config.GiteaConfig {
	return config.GiteaConfig{URL: "http://127.0.0.1:1", Token: "abcdef0123456789abcdef0123456789abcdef01", Scope: config.ScopeConfig{Type: "instance"}}
}

func giteaPool(name string) config.PoolConfig {
	return config.PoolConfig{Name: name, Provider: config.ProviderGitea, Backend: "d1", Labels: []string{"linux"}, MaxRunners: 5, Ephemeral: true}
}

func TestNew_Gitea(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	gitHubPool := valid.cfg.Pools[0]

	for _, tt := range []struct {
		name   string
		change func(cfg *config.Config)
		want   []jobListener
		// ready is the answer before any provider has answered
		ready int
	}{
		{"only GitHub", func(cfg *config.Config) { cfg.Gitea = config.GiteaConfig{} },
			[]jobListener{&github.Listener{}}, http.StatusServiceUnavailable},
		{"only Gitea", func(cfg *config.Config) {
			cfg.GitHub, cfg.Pools = config.GitHubConfig{}, []config.PoolConfig{giteaPool("g1")}
		}, []jobListener{&gitea.Listener{}}, http.StatusServiceUnavailable},
		{"both", func(cfg *config.Config) { cfg.Pools = []config.PoolConfig{gitHubPool, giteaPool("g1")} },
			[]jobListener{&github.Listener{}, &gitea.Listener{}}, http.StatusServiceUnavailable},
		// Runners can be left from before
		{"no Gitea pool", func(cfg *config.Config) { cfg.GitHub, cfg.Pools = config.GitHubConfig{}, nil },
			[]jobListener{&gitea.Listener{}}, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := *valid.cfg
			cfg.Gitea = testGitea()
			cfg.Gitea.RunnerVersion = "1.2.3"
			cfg.Database.Path = filepath.Join(t.TempDir(), "test.db")
			tt.change(&cfg)
			srv, err := New(&cfg, valid.log)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.shutdown()
			if got, want := fmt.Sprintf("%T", srv.listeners), fmt.Sprintf("%T", tt.want); len(srv.listeners) != len(tt.want) || got != want {
				t.Fatalf("Expected listeners %v, got %v", tt.want, srv.listeners)
			}
			for i := range tt.want {
				if got, want := fmt.Sprintf("%T", srv.listeners[i]), fmt.Sprintf("%T", tt.want[i]); got != want {
					t.Errorf("Expected %s, got %s", want, got)
				}
			}
			manager := reflect.ValueOf(srv.runnerMgr).Elem()
			for field, want := range map[string]bool{"ghClient": cfg.GitHub.Configured(), "gitea": cfg.Gitea.Configured()} {
				if got := !manager.FieldByName(field).IsNil(); got != want {
					t.Errorf("Expected the runner manager to have %s: %v, got %v", field, want, got)
				}
			}
			if version := manager.FieldByName("giteaRunnerVersion").String(); cfg.Gitea.Configured() && version != "1.2.3" {
				t.Errorf("Expected the configured version of gitea-runner, got %s", version)
			}
			if hasGitHub := cfg.GitHub.Configured(); (srv.watchRunnerVersion != nil) != hasGitHub {
				t.Errorf("Expected the runner version to be checked: %v", hasGitHub)
			}
			if hasGitHub := cfg.GitHub.Configured(); (srv.watchRateLimits != nil) != hasGitHub {
				t.Errorf("Expected the rate limits to be read: %v", hasGitHub)
			}
			w := httptest.NewRecorder()
			srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
			if w.Code != tt.ready {
				t.Errorf("Expected %d, got %d", tt.ready, w.Code)
			}
		})
	}
}

// A mistake in the gitea section must neither show the token nor lock the database.
func TestNew_InvalidGitea(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	for name, tt := range map[string]struct {
		change  func(cfg *config.GiteaConfig)
		wantErr string
	}{
		"token file": {func(cfg *config.GiteaConfig) {
			cfg.Token, cfg.TokenPath = "", filepath.Join(t.TempDir(), "missing")
		}, "gitea.token_path"},
		"token as the path": {func(cfg *config.GiteaConfig) {
			cfg.Token, cfg.TokenPath = "", strings.Repeat("0123456789", 4)
		}, hide.NoFile("gitea.token_path")},
		"token":    {func(cfg *config.GiteaConfig) { cfg.Token = "two words" }, "failed to initialize Gitea client"},
		"interval": {func(cfg *config.GiteaConfig) { cfg.PollInterval = "often" }, "invalid gitea.poll_interval"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := *valid.cfg
			cfg.Gitea = testGitea()
			tt.change(&cfg.Gitea)
			_, err := New(&cfg, valid.log)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Expected an error with %q, got %v", tt.wantErr, err)
			}
			token := cfg.Gitea.Token
			if name == "token as the path" {
				token = cfg.Gitea.TokenPath
			}
			if token != "" && strings.Contains(err.Error(), token) {
				t.Errorf("Expected no token in the error, got %v", err)
			}
			startAndStop(t, valid.cfg, valid)
		})
	}
}

// The listener of Gitea gets the token from its file, and stops with the server.
func TestRun_Gitea(t *testing.T) {
	var polls, unexpected atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/actions/jobs" || r.Header.Get("Authorization") != "token fromfile" {
			unexpected.Add(1)
		}
		polls.Add(1)
		_, _ = io.WriteString(w, `{"total_count":0,"jobs":[]}`)
	}))
	defer server.Close()
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("fromfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	cfg := *valid.cfg
	cfg.Gitea = config.GiteaConfig{URL: server.URL, TokenPath: tokenPath, Scope: config.ScopeConfig{Type: "instance"}, PollInterval: "10ms"}
	cfg.Pools = []config.PoolConfig{giteaPool("g1")}
	srv, err := New(&cfg, valid.log)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	srv.backends, srv.runnerMgr = recordingBackends{rec}, recordingRunners{rec}
	srv.leftoverBackends = nil
	srv.listeners = append(srv.listeners, recordingListener{rec})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	ready := func() bool {
		w := httptest.NewRecorder()
		srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
		return w.Code == http.StatusOK
	}
	for end := time.Now().Add(20 * time.Second); !ready() || polls.Load() < 6; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("Timed out, ready: %v, polls: %d", ready(), polls.Load())
		}
	}
	cancel()
	if err := <-result; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if rec.listenerStarted.Load() != 1 || rec.listenerStopped.Load() != 1 {
		t.Error("Expected every listener to be started and stopped")
	}
	stopped := polls.Load()
	time.Sleep(50 * time.Millisecond)
	if n := polls.Load(); n != stopped || unexpected.Load() != 0 {
		t.Errorf("Expected no further requests, got %d after %d, %d unexpected ones", n, stopped, unexpected.Load())
	}
}

// Without a github section, nothing asks GitHub about its runners, which are kept.
func TestRun_OnlyGiteaKeepsGitHubRunners(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	cfg := *valid.cfg
	cfg.GitHub, cfg.Gitea, cfg.Pools = config.GitHubConfig{}, testGitea(), []config.PoolConfig{giteaPool("p1")}
	srv, err := New(&cfg, valid.log)
	if err != nil {
		t.Fatal(err)
	}
	r := aRunner("r1", "idle")
	r.InstanceID = sql.NullString{}
	addRunners(t, srv.store, []store.Runner{r})
	rec := &recorder{listenerErr: errors.New("stop here")}
	srv.backends = recordingBackends{rec}
	srv.leftoverBackends = nil
	srv.listeners = []jobListener{checkingListener{recordingListener{rec}, func() { checkRunners(t, srv.store, []store.Runner{r}) }}}
	if err := run(t, srv); !errors.Is(err, rec.listenerErr) {
		t.Errorf("Expected %v, got %v", rec.listenerErr, err)
	}
}

// checkingListener checks something when it is started, which is after the runner
// manager.
type checkingListener struct {
	recordingListener
	check func()
}

func (l checkingListener) Start(ctx context.Context) error {
	l.check()
	return l.recordingListener.Start(ctx)
}

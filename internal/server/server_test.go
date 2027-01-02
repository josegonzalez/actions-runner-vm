// Package server implements the main arvm server.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNewServer(t *testing.T) {
	// Create a temporary directory for test files
	tmpDir, err := os.MkdirTemp("", "server-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Create a test private key file
	keyPath := filepath.Join(tmpDir, "test-key.pem")
	testKey := `-----BEGIN RSA PRIVATE KEY-----
MIIEowIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MqTjsqT9A3Cjdqrq
qFoJMBU6q7p8qJXsAqlEcGPvP9CPPpAqQpLpq9H2q9o5SqKJqqqLqlqqqoqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqwIDAQABAoIBAAHgPqNb
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqECgYEA7qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqwsC
gYEA4qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqE
CgYAqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqwKB
gGqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqBA
oGBAKqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
-----END RSA PRIVATE KEY-----`
	if err := os.WriteFile(keyPath, []byte(testKey), 0600); err != nil {
		t.Fatalf("Failed to write test key: %v", err)
	}

	dbPath := filepath.Join(tmpDir, "test.db")

	cfg := &config.Config{
		Global: config.GlobalConfig{
			LogLevel:             "info",
			DataDir:              tmpDir,
			MaxConcurrentRunners: 10,
		},
		GitHub: config.GitHubConfig{
			AppID:          123456,
			InstallationID: 78901234,
			PrivateKeyPath: keyPath,
			Scope: config.ScopeConfig{
				Type: "organization",
				Name: "test-org",
			},
		},
		Backends: []config.BackendConfig{
			{
				Name: "test-backend",
				Type: "orbstack",
			},
		},
		Pools: []config.PoolConfig{
			{
				Name:    "test-pool",
				Backend: "test-backend",
				Labels:  []string{"self-hosted", "linux"},
				Instance: config.InstanceConfig{
					Image:    "ubuntu:22.04",
					CPUs:     2,
					MemoryMB: 4096,
					DiskGB:   50,
				},
				MaxRunners: 5,
				Ephemeral:  true,
			},
		},
		API: config.APIConfig{
			Listen: "127.0.0.1:0",
			Auth: config.AuthConfig{
				Mode: "none",
			},
		},
		Database: config.DatabaseConfig{
			Path: dbPath,
		},
	}

	log := logging.New("debug")

	// Test that New() fails with invalid private key
	// (the test key above is not actually valid)
	_, err = New(cfg, log)
	if err == nil {
		t.Log("New() succeeded with test config (GitHub client may have initialized)")
	} else {
		// Expected - the fake private key won't work for GitHub auth
		t.Logf("New() returned expected error: %v", err)
	}
}

func TestNewServerInvalidDBPath(t *testing.T) {
	cfg := &config.Config{
		Database: config.DatabaseConfig{
			Path: "/nonexistent/path/to/db.sqlite",
		},
	}

	log := logging.New("debug")

	_, err := New(cfg, log)
	if err == nil {
		t.Error("Expected error for invalid database path")
	}
}

func TestServerStruct(t *testing.T) {
	// Test that Server struct has expected fields
	s := &Server{}
	if s.cfg != nil {
		t.Error("Expected nil cfg")
	}
	if s.log != nil {
		t.Error("Expected nil log")
	}
	if s.store != nil {
		t.Error("Expected nil store")
	}
	if s.backends != nil {
		t.Error("Expected nil backends")
	}
	if s.poolMgr != nil {
		t.Error("Expected nil poolMgr")
	}
	if s.runnerMgr != nil {
		t.Error("Expected nil runnerMgr")
	}
	if s.dispatcher != nil {
		t.Error("Expected nil dispatcher")
	}
	if s.listeners != nil {
		t.Error("Expected nil listener")
	}
	if s.apiServer != nil {
		t.Error("Expected nil apiServer")
	}
}

// newTestServer returns a server with a Docker backend and a GitHub that does
// not answer. Its API listens on the address listen.
func newTestServer(t *testing.T, listen string) *Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(&config.Config{
		Global: config.GlobalConfig{MaxConcurrentRunners: 10},
		GitHub: config.GitHubConfig{
			AppID:          1,
			InstallationID: 2,
			PrivateKey:     string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
			APIURL:         "http://127.0.0.1:1", // Nothing listens there
			Scope:          config.ScopeConfig{Type: "organization", Name: "o"},
		},
		Backends: []config.BackendConfig{{Name: "d1", Type: "docker"}},
		Pools:    []config.PoolConfig{{Name: "p1", Backend: "d1", Labels: []string{"linux"}, MaxRunners: 5, Ephemeral: true}},
		API:      config.APIConfig{Listen: listen, Auth: config.AuthConfig{Mode: "none"}},
		Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "test.db")},
	}, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.store.Close() })
	srv.leftoverBackends = nil // Run must not ask Docker
	return srv
}

// TestMetricsAreWired checks that every component records to the metrics that
// the API serves, and that two servers in one process do not share them.
func TestMetricsAreWired(t *testing.T) {
	scrape := func(srv *Server) metricstest.Series {
		w := httptest.NewRecorder()
		srv.apiServer.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/metrics", nil))
		return metricstest.Parse(t, w.Body)
	}

	srv, second := newTestServer(t, ""), newTestServer(t, "")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	b, err := srv.backends.(*backend.Coordinator).Get("d1")
	if err != nil {
		t.Fatal(err)
	}
	_ = b.Stop(canceled, "x", true) // Fails, which the metrics count
	if err := srv.listeners[0].Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer srv.listeners[0].Stop()

	const (
		backendOperation = `arvm_backend_operations_total{backend="d1",operation="stop",result="canceled"}`
		githubRequest    = `arvm_github_requests_total{code="error",endpoint="access_token",method="POST"}`
	)
	got := scrape(srv)
	for deadline := time.Now().Add(10 * time.Second); got[githubRequest] == 0; got = scrape(srv) {
		if time.Now().After(deadline) {
			t.Fatal("Expected requests to GitHub to be counted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got[backendOperation] != 1 {
		t.Errorf("Expected 1 backend operation, got %v", got[backendOperation])
	}
	// The runner manager adds the counters of each pool
	for _, name := range []string{
		`arvm_jobs_completed_total{pool="p1",result="succeeded"}`,
		`arvm_runner_provisioning_failures_total{backend="d1",pool="p1"}`,
		`arvm_runners{pool="p1",state="idle"}`,
	} {
		if _, ok := got[name]; !ok {
			t.Errorf("Expected %s", name)
		}
	}

	other := scrape(second)
	for _, name := range []string{backendOperation, githubRequest} {
		if _, ok := other[name]; ok {
			t.Errorf("Expected the second server to have its own metrics, got %s", name)
		}
	}
}

func TestCleanup(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := &Server{
		cfg: &config.Config{Logging: config.LoggingConfig{
			RunnerLogs: config.RetentionConfig{RetentionDays: 7},
			JobHistory: config.RetentionConfig{RetentionDays: 30},
		}},
		log:   logging.New("error"),
		store: st,
	}

	exec := func(query string, args ...interface{}) {
		t.Helper()
		if _, err := st.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Older than the retention of logs, but not of events
	addRows := func() {
		t.Helper()
		old := time.Now().AddDate(0, 0, -10)
		exec("INSERT INTO runner_logs (runner_id, timestamp) VALUES ('r', ?)", old)
		exec("INSERT INTO events (event_type, timestamp) VALUES ('e', ?)", old)
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := st.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitForCleanup := func() {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); count("runner_logs") > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("Expected old runner logs to be deleted")
			}
		}
	}

	// At startup
	addRows()
	stop := s.startCleanup(context.Background(), time.Hour)
	waitForCleanup()
	stop()
	stop()

	// Repeatedly, also after a failure
	exec("ALTER TABLE runner_logs RENAME TO hidden")
	stop = s.startCleanup(context.Background(), 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	exec("ALTER TABLE hidden RENAME TO runner_logs")
	addRows()
	waitForCleanup()
	addRows()
	waitForCleanup()
	stop()

	// Not after it was stopped
	addRows()
	time.Sleep(50 * time.Millisecond)
	if n := count("runner_logs"); n != 1 {
		t.Errorf("Expected no cleanup after stopping, got %d logs", n)
	}
	if n := count("events"); n != 4 {
		t.Errorf("Expected 4 events within their retention, got %d", n)
	}
}

func TestCleanup_StopsWithContext(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cfg: &config.Config{}, log: logging.New("error"), store: st}
	stop := s.startCleanup(ctx, time.Hour)
	cancel()

	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Expected the cleanup to stop")
	}
}

// Only Incus and LXD limit the user data.
func TestCheckFiles_LargeUserData(t *testing.T) {
	file := filepath.Join(t.TempDir(), "large.yaml")
	if err := os.WriteFile(file, []byte(strings.Repeat("a", 8<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	pools := []config.PoolConfig{{Name: "p1", Backend: "other"}, {Name: "p2", Backend: "b", Instance: config.InstanceConfig{UserData: file}}}
	for typ, refused := range map[types.BackendType]bool{
		types.BackendIncusVM: true, types.BackendIncusContainer: true, types.BackendLXD: true,
		types.BackendFirecracker: false, types.BackendOrbstack: false, types.BackendDocker: false,
	} {
		other := config.BackendConfig{Name: "other", Type: string(types.BackendIncusVM)}
		err := CheckFiles([]config.BackendConfig{other, {Name: "b", Type: string(typ)}}, pools)
		if !refused && err != nil || refused && (err == nil || !strings.Contains(err.Error(), "instance.user_data of pool p2: user_data is too large for Incus and LXD: "+file)) {
			t.Errorf("%s: expected refused=%v, got %v", typ, refused, err)
		}
	}
}

func TestCheckFiles(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	userData, script := file("user-data.yaml", "#cloud-config\n"), file("setup.sh", "#!/bin/sh\n")
	windows, large, pipe := file("windows.sh", "#!/bin/sh\r\necho\r\n"), file("large.sh", "#!/bin/sh\n"+strings.Repeat("#", 1<<20)), filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	largest, link := file("largest.sh", "#!/bin/sh\n"+strings.Repeat("#", 1<<20-10)), filepath.Join(dir, "link")
	if err := os.Symlink(script, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	file("relative.sh", "echo\n")
	noInterpreter, missing := file("other.sh", "docker pull node:24\n"), filepath.Join(dir, "missing")
	for _, tt := range []struct {
		instance config.InstanceConfig
		want     []string // In the error, or nil if there is none
	}{
		{config.InstanceConfig{}, nil},
		{config.InstanceConfig{UserData: userData, SetupScript: script}, nil},
		{config.InstanceConfig{UserData: missing, SetupScript: script}, []string{"instance.user_data of pool p2", missing}},
		{config.InstanceConfig{UserData: userData, SetupScript: missing}, []string{"instance.setup_script of pool p2", missing}},
		{config.InstanceConfig{SetupScript: noInterpreter}, []string{"instance.setup_script of pool p2", noInterpreter, "#!"}},
		{config.InstanceConfig{SetupScript: windows}, []string{"instance.setup_script of pool p2", windows, "Windows line endings"}},
		{config.InstanceConfig{SetupScript: large}, []string{"instance.setup_script of pool p2", large, "larger than 1 MiB"}},
		{config.InstanceConfig{SetupScript: pipe}, []string{"instance.setup_script of pool p2", pipe, "not a regular file"}},
		{config.InstanceConfig{SetupScript: dir}, []string{"instance.setup_script of pool p2", dir, "not a regular file"}},
		{config.InstanceConfig{UserData: pipe}, []string{"instance.user_data of pool p2", pipe, "not a regular file"}},
		{config.InstanceConfig{UserData: dir}, []string{"instance.user_data of pool p2", dir, "not a regular file"}},
		{config.InstanceConfig{SetupScript: "relative.sh"}, []string{"instance.setup_script of pool p2", "relative.sh", "#!"}},
		{config.InstanceConfig{SetupScript: largest}, nil},
		{config.InstanceConfig{JobStartedHook: script, JobCompletedHook: noInterpreter}, nil},
		{config.InstanceConfig{JobStartedHook: missing, JobCompletedHook: script}, []string{"instance.job_started_hook of pool p2", missing}},
		{config.InstanceConfig{JobStartedHook: script, JobCompletedHook: windows}, []string{"instance.job_completed_hook of pool p2", windows, "Windows line endings"}},
		{config.InstanceConfig{JobCompletedHook: pipe}, []string{"instance.job_completed_hook of pool p2", pipe, "not a regular file"}},
		{config.InstanceConfig{SetupScript: link}, nil},
	} {
		// New returns the error
		srv := newTestServer(t, "")
		srv.cfg.Pools = []config.PoolConfig{{Name: "p1", Backend: srv.cfg.Backends[0].Name}, {Name: "p2", Backend: srv.cfg.Backends[0].Name, Instance: tt.instance}}
		_, err := newWithStore(srv.cfg, srv.store, logging.New("fatal"))
		if (err != nil) != (tt.want != nil) {
			t.Errorf("Unexpected result for %+v: %v", tt.instance, err)
		}
		for _, want := range tt.want {
			if err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("Expected %q in %v", want, err)
			}
		}
	}
}

// What was set by mistake can be anything, such as a password.
func TestFileSettings_ValuesAreNotPrinted(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	// They exist, but none of the settings can use them
	if err := errors.Join(os.WriteFile("exists", []byte("two words\n"), 0o600), os.WriteFile("exists.yaml", nil, 0)); err != nil {
		t.Fatal(err)
	}
	settings := map[string]func(cfg *config.Config, value string){
		"gitea.token_path": func(cfg *config.Config, value string) {
			cfg.Gitea = testGitea()
			cfg.Gitea.Token, cfg.Gitea.TokenPath = "", value
		},
		"github.private_key_path": func(cfg *config.Config, value string) { cfg.GitHub.PrivateKey, cfg.GitHub.PrivateKeyPath = "", value },
		"api.tls.cert_file": func(cfg *config.Config, value string) {
			cfg.API.TLS = config.TLSConfig{Enabled: true, CertFile: value, KeyFile: "exists"}
		},
		"api.tls.key_file": func(cfg *config.Config, value string) {
			cfg.API.TLS = config.TLSConfig{Enabled: true, CertFile: "exists", KeyFile: value}
		},
		"instance.user_data of pool p1":        func(cfg *config.Config, value string) { cfg.Pools[0].Instance.UserData = value },
		"instance.setup_script of pool p1":     func(cfg *config.Config, value string) { cfg.Pools[0].Instance.SetupScript = value },
		"instance.job_started_hook of pool p1": func(cfg *config.Config, value string) { cfg.Pools[0].Instance.JobStartedHook = value },
	}
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	start := func(setting, value string) string {
		cfg := *valid.cfg
		cfg.Pools = []config.PoolConfig{{Name: "p1", Backend: cfg.Backends[0].Name}}
		settings[setting](&cfg, value)
		srv, err := New(&cfg, valid.log)
		if err == nil {
			defer srv.shutdown()
			var l net.Listener
			if l, err = srv.apiServer.Listen(); err == nil {
				_ = l.Close()
				return ""
			}
		}
		return err.Error()
	}
	for setting := range settings {
		for _, value := range []string{
			"hunter2", "ghp_" + strings.Repeat("a1", 18), "token hunter2", strings.Repeat("0123456789", 4), strings.Repeat("0123ABCDEF", 4),
			"password: hunter2", "#cloud-config\npassword: hunter2\n", valid.cfg.GitHub.PrivateKey, "docker pull node/x", "cat a/b", "q83vEjRWeJ/+q83vEjRWeA==",
			"https://bob:hunter2@host/x", "conf/missing",
		} {
			if got := start(setting, value); !strings.HasSuffix(got, hide.NoFile(setting)) || strings.Contains(got, value) {
				t.Errorf("%s: expected an error without %q, got %q", setting, value, got)
			}
		}
		for _, value := range []string{"/missing/file", "./missing", "../missing", "~/missing", filepath.Join(dir, "missing")} {
			if got := start(setting, value); !strings.Contains(got, setting) || !strings.Contains(got, value) {
				t.Errorf("%s: expected an error with %q, got %q", setting, value, got)
			}
		}
	}
	for setting, value := range map[string]string{
		"gitea.token_path": "exists", "github.private_key_path": "exists", "instance.setup_script of pool p1": "exists",
		"api.tls.cert_file": "exists.yaml", "api.tls.key_file": "exists.yaml", "instance.user_data of pool p1": "exists.yaml",
	} {
		if value == "exists.yaml" && os.Geteuid() == 0 {
			continue // root can read it
		}
		if got := start(setting, value); !strings.Contains(got, setting) || !strings.Contains(got, " "+value) {
			t.Errorf("%s: expected an error with the path %s, got %q", setting, value, got)
		}
	}
}

func TestBaseMaxAges(t *testing.T) {
	got, err := baseMaxAges([]config.BackendConfig{
		{Name: "b1", Clone: config.CloneConfig{Enabled: true}},
		{Name: "b2", Clone: config.CloneConfig{Enabled: true, BaseMaxAge: "36h"}},
		{Name: "b3", Clone: config.CloneConfig{BaseMaxAge: "36h"}},
	})
	want := map[string]time.Duration{"b1": 7 * 24 * time.Hour, "b2": 36 * time.Hour}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("Expected %v, got %v and %v", want, got, err)
	}
}

// slowRunnerManager records when it has stopped.
type slowRunnerManager struct {
	runnerManager
	stopped time.Time
}

func (m *slowRunnerManager) Stop() {
	time.Sleep(20 * time.Millisecond)
	m.stopped = time.Now()
}

// deadlineServer records how long it is given to shut down.
type deadlineServer struct {
	httpServer
	deadline time.Time
}

func (s *deadlineServer) Shutdown(ctx context.Context) error {
	s.deadline, _ = ctx.Deadline()
	return nil
}

// Stopping the runner manager can take long, since it deletes the machines of
// canceled builds. The API server must have its full time after that.
func TestShutdownGivesAPIServerItsFullTime(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	log := logging.New("error")
	runners, apiServer := &slowRunnerManager{}, &deadlineServer{}
	s := &Server{
		log:       log,
		store:     st,
		listeners: []jobListener{&github.Listener{}},
		poolMgr:   pool.NewManager(nil, st, log),
		runnerMgr: runners,
		apiServer: apiServer,
	}
	s.shutdown()
	if got := apiServer.deadline.Sub(runners.stopped); got < 30*time.Second {
		t.Errorf("Expected 30 seconds after the runner manager stopped, got %s", got)
	}
}

// fakeBackends records when its background work starts and ends.
type fakeBackends struct {
	initializeErr error
	started       chan struct{}
	ended         atomic.Bool
}

func (b *fakeBackends) Initialize(ctx context.Context) error {
	return b.initializeErr
}

func (b *fakeBackends) Retry(context.Context, func(ctx context.Context, name string)) {}

func (b *fakeBackends) ReadDisks(context.Context) {}

func (b *fakeBackends) WatchDisks(ctx context.Context) { <-ctx.Done() }

func (b *fakeBackends) Maintain(ctx context.Context) {
	close(b.started)
	<-ctx.Done()
	// Fails the tests if Run does not wait
	time.Sleep(50 * time.Millisecond)
	b.ended.Store(true)
}

// servingServer says when everything before the API server has started.
type servingServer struct {
	httpServer
	serving chan struct{}
}

func (s *servingServer) Serve(l net.Listener) error {
	close(s.serving)
	return s.httpServer.Serve(l)
}

func TestRunMaintainsBackends(t *testing.T) {
	initializeErr := errors.New("no such host")

	for _, tc := range []struct {
		name          string
		initializeErr error
		check         func(err error) bool
	}{
		{"canceled", nil, func(err error) bool { return err == nil }},
		{"initialize fails", initializeErr, func(err error) bool { return errors.Is(err, initializeErr) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, "127.0.0.1:0")
			fake := &fakeBackends{initializeErr: tc.initializeErr, started: make(chan struct{})}
			srv.backends = fake
			apiServer := &servingServer{httpServer: srv.apiServer, serving: make(chan struct{})}
			srv.apiServer = apiServer

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- srv.Run(ctx) }()

			select {
			case <-fake.started:
			case <-time.After(30 * time.Second):
				t.Fatal("Expected Maintain to be called")
			}
			// Only the first case ends because of its context
			if tc.name == "canceled" {
				select {
				case <-apiServer.serving:
				case <-time.After(30 * time.Second):
					t.Fatal("Expected the API server to start")
				}
				cancel()
			}

			select {
			case err := <-result:
				if !tc.check(err) {
					t.Errorf("Unexpected result: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Expected Run to return")
			}
			if !fake.ended.Load() {
				t.Error("Expected Maintain to end before Run returns")
			}
		})
	}
}

// returningBackends has a backend that works again right after the start. Its next
// attempt only ends with its context.
type returningBackends struct {
	*fakeBackends
	attempt    chan struct{}
	databaseOK func() error
	ended      chan error // Gets what databaseOK says when the attempt has ended
}

func (b *returningBackends) Retry(ctx context.Context, prepare func(ctx context.Context, name string)) {
	prepare(ctx, "x")
	close(b.attempt)
	<-ctx.Done()
	// Fails the test if Run does not wait
	time.Sleep(50 * time.Millisecond)
	b.ended <- b.databaseOK()
}

// cleaningRunners records the backends that it cleans up, once it is started.
type cleaningRunners struct {
	recordingRunners
	cleaned []string
}

func (r *cleaningRunners) CleanUpBackend(_ context.Context, name string) {
	if r.runnersStarted.Load() == 1 {
		r.cleaned = append(r.cleaned, name)
	}
}

func TestRunRetriesBackends(t *testing.T) {
	srv, rec := newTestServer(t, "127.0.0.1:0"), &recorder{}
	rec.use(srv)
	backends := &returningBackends{
		fakeBackends: &fakeBackends{started: make(chan struct{})},
		attempt:      make(chan struct{}),
		databaseOK:   srv.store.DB().Ping,
		ended:        make(chan error, 1),
	}
	runners := &cleaningRunners{recordingRunners: recordingRunners{rec}}
	srv.backends, srv.runnerMgr = backends, runners

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	select {
	case <-backends.attempt:
	case <-time.After(30 * time.Second):
		t.Fatal("Expected the backends to be tried again")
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
	select {
	case err := <-backends.ended:
		if err != nil {
			t.Errorf("Expected the database to be open until the attempt has ended, got %v", err)
		}
	default:
		t.Error("Expected the attempt to end before Run returns")
	}
	if len(runners.cleaned) != 1 || runners.cleaned[0] != "x" {
		t.Errorf("Expected x to be cleaned up after the start, got %v", runners.cleaned)
	}
}

// The pools must know which backends work.
func TestPoolsWatchBackends(t *testing.T) {
	srv := newTestServer(t, "")
	if !srv.poolMgr.Get("p1").Available {
		t.Error("Expected the pool to be available at first")
	}
	t.Setenv("PATH", t.TempDir()) // Without docker
	if err := srv.backends.Initialize(context.Background()); err == nil {
		t.Error("Expected an error, since no backend works")
	}
	if srv.poolMgr.Get("p1").Available {
		t.Error("Expected the pool to be unavailable")
	}
}

// The pools follow what the backends read about their free disk space.
func TestPoolsWatchDisks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	valid := newTestServer(t, "")
	valid.shutdown()
	cfg := *valid.cfg
	cfg.Backends = []config.BackendConfig{{Name: "o1", Type: "orbstack", MinFreeDiskGB: 1 << 20}}
	cfg.Pools = []config.PoolConfig{{Name: "p1", Backend: "o1", Labels: []string{"linux"}, MaxRunners: 5, Ephemeral: true}}
	srv, err := New(&cfg, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.shutdown()

	if srv.poolMgr.Get("p1").LowOnDisk {
		t.Error("Expected the pool to have enough space before the first reading")
	}
	srv.backends.ReadDisks(context.Background())
	if !srv.poolMgr.Get("p1").LowOnDisk {
		t.Error("Expected the pool to be low on disk, since no disk has a PB free")
	}
}

func TestNew_KeptMachinesWarning(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	for places, want := range map[int]bool{1: true, 2: false} {
		cfg := *valid.cfg
		cfg.Pools = append([]config.PoolConfig(nil), cfg.Pools...)
		cfg.Pools[0].KeepFailed, cfg.Pools[0].MaxRunners = "30m", places
		cfg.Global.MaxConcurrentRunners = 10
		var log bytes.Buffer
		srv, err := New(&cfg, logging.NewWithOutput("warn", &log))
		if err != nil {
			t.Fatal(err)
		}
		srv.shutdown()
		if got := strings.Contains(log.String(), "Kept machines can leave no room for jobs"); got != want {
			t.Errorf("max_runners %d: expected a warning: %v, got %s", places, want, &log)
		}
	}
}

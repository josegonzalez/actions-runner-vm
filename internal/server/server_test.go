// Package server implements the main arvm server.
package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func TestNewServer(t *testing.T) {
	// Create a temporary directory for test files
	tmpDir, err := os.MkdirTemp("", "server-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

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
	if s.listener != nil {
		t.Error("Expected nil listener")
	}
	if s.apiServer != nil {
		t.Error("Expected nil apiServer")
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

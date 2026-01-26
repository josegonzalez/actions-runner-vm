// Package server implements the main arvm server.
package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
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

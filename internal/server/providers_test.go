package server

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// Neither configuration goes through config.Parse, so no defaults are set.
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

	const token = "abcdef0123456789abcdef0123456789abcdef01"
	withGitea := *cfg
	withGitea.Gitea = config.GiteaConfig{URL: "http://gitea.internal", Token: token, Scope: config.ScopeConfig{Type: "instance"}}
	_, err = New(&withGitea, logging.New("fatal"))
	if err == nil || !strings.Contains(err.Error(), "cannot run Gitea pools yet") {
		t.Errorf("Expected an error about Gitea, got %v", err)
	} else if strings.Contains(err.Error(), token) {
		t.Errorf("Expected no token in the error, got %v", err)
	}
	if _, err := os.Stat(cfg.Database.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected no database to be created, got %v", err)
	}

	srv, err := New(cfg, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.store.Close(); err != nil {
			t.Error(err)
		}
	})
	if srv.listener == nil {
		t.Error("Expected a GitHub listener")
	}
}

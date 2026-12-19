package github

import (
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

func TestNewClientNoPrivateKey(t *testing.T) {
	cfg := config.GitHubConfig{
		AppID:          12345,
		InstallationID: 67890,
	}
	log := logging.New("debug")

	_, err := NewClient(cfg, metrics.New(), log)
	if err == nil {
		t.Error("Expected error when no private key provided")
	}
}

func TestNewClientWithInvalidPrivateKey(t *testing.T) {
	cfg := config.GitHubConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKey:     "invalid-private-key",
	}
	log := logging.New("debug")

	_, err := NewClient(cfg, metrics.New(), log)
	if err == nil {
		t.Error("Expected error with invalid private key")
	}
}

func TestNewClientWithInvalidPrivateKeyPath(t *testing.T) {
	cfg := config.GitHubConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKeyPath: "/nonexistent/path/to/key.pem",
	}
	log := logging.New("debug")

	_, err := NewClient(cfg, metrics.New(), log)
	if err == nil {
		t.Error("Expected error with invalid private key path")
	}
}

func TestGetOrgOrganizationScope(t *testing.T) {
	// Create a mock client without real GitHub connection
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "organization",
				Name: "my-org",
			},
		},
	}

	org := c.GetOrg()
	if org != "my-org" {
		t.Errorf("Expected org=my-org, got %s", org)
	}
}

func TestGetOrgRepositoryScope(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "repository",
				Name: "owner/repo",
			},
		},
	}

	org := c.GetOrg()
	if org != "" {
		t.Errorf("Expected empty org for repository scope, got %s", org)
	}
}

func TestGetRepoRepositoryScope(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "repository",
				Name: "owner/repo",
			},
		},
	}

	owner, repo := c.GetRepo()
	if owner != "owner" {
		t.Errorf("Expected owner=owner, got %s", owner)
	}
	if repo != "repo" {
		t.Errorf("Expected repo=repo, got %s", repo)
	}
}

func TestGetRepoOrganizationScope(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "organization",
				Name: "my-org",
			},
		},
	}

	owner, repo := c.GetRepo()
	if owner != "" {
		t.Errorf("Expected empty owner for org scope, got %s", owner)
	}
	if repo != "" {
		t.Errorf("Expected empty repo for org scope, got %s", repo)
	}
}

func TestGetRepoInvalidFormat(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "repository",
				Name: "invalid-no-slash",
			},
		},
	}

	owner, repo := c.GetRepo()
	if owner != "" || repo != "" {
		t.Errorf("Expected empty owner/repo for invalid format, got %s/%s", owner, repo)
	}
}

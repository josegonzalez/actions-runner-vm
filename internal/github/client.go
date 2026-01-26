// Package github provides GitHub API integration.
package github

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v60/github"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// Client wraps the GitHub API client.
type Client struct {
	client         *github.Client
	cfg            config.GitHubConfig
	log            *logging.Logger
	installationID int64
}

// NewClient creates a new GitHub client.
func NewClient(cfg config.GitHubConfig, log *logging.Logger) (*Client, error) {
	var privateKey []byte
	var err error

	if cfg.PrivateKey != "" {
		privateKey = []byte(cfg.PrivateKey)
	} else if cfg.PrivateKeyPath != "" {
		privateKey, err = os.ReadFile(cfg.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read private key: %w", err)
		}
	} else {
		return nil, fmt.Errorf("private key is required")
	}

	transport, err := ghinstallation.New(http.DefaultTransport, cfg.AppID, cfg.InstallationID, privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub transport: %w", err)
	}

	httpClient := &http.Client{Transport: transport}

	var ghClient *github.Client
	if cfg.APIURL != "" {
		ghClient, err = github.NewClient(httpClient).WithEnterpriseURLs(cfg.APIURL, cfg.APIURL)
		if err != nil {
			return nil, fmt.Errorf("failed to create enterprise GitHub client: %w", err)
		}
	} else {
		ghClient = github.NewClient(httpClient)
	}

	return &Client{
		client:         ghClient,
		cfg:            cfg,
		log:            log,
		installationID: cfg.InstallationID,
	}, nil
}

// GetOrg returns the organization name if scope is organization.
func (c *Client) GetOrg() string {
	if c.cfg.Scope.Type == "organization" {
		return c.cfg.Scope.Name
	}
	return ""
}

// GetRepo returns the owner/repo if scope is repository.
func (c *Client) GetRepo() (owner, repo string) {
	if c.cfg.Scope.Type == "repository" {
		// Parse owner/repo format
		for i, ch := range c.cfg.Scope.Name {
			if ch == '/' {
				return c.cfg.Scope.Name[:i], c.cfg.Scope.Name[i+1:]
			}
		}
	}
	return "", ""
}

// CreateRunnerRegistrationToken creates a registration token for runners.
func (c *Client) CreateRunnerRegistrationToken(ctx context.Context) (string, error) {
	if org := c.GetOrg(); org != "" {
		token, _, err := c.client.Actions.CreateOrganizationRegistrationToken(ctx, org)
		if err != nil {
			return "", fmt.Errorf("failed to create org registration token: %w", err)
		}
		return token.GetToken(), nil
	}

	owner, repo := c.GetRepo()
	if owner != "" {
		token, _, err := c.client.Actions.CreateRegistrationToken(ctx, owner, repo)
		if err != nil {
			return "", fmt.Errorf("failed to create repo registration token: %w", err)
		}
		return token.GetToken(), nil
	}

	return "", fmt.Errorf("invalid scope configuration")
}

// RemoveRunner removes a runner by ID.
func (c *Client) RemoveRunner(ctx context.Context, runnerID int64) error {
	if org := c.GetOrg(); org != "" {
		_, err := c.client.Actions.RemoveOrganizationRunner(ctx, org, runnerID)
		return err
	}

	owner, repo := c.GetRepo()
	if owner != "" {
		_, err := c.client.Actions.RemoveRunner(ctx, owner, repo, runnerID)
		return err
	}

	return fmt.Errorf("invalid scope configuration")
}

// ListRunners lists all runners.
func (c *Client) ListRunners(ctx context.Context) ([]*github.Runner, error) {
	var allRunners []*github.Runner

	opts := &github.ListOptions{PerPage: 100}

	for {
		var runners *github.Runners
		var resp *github.Response
		var err error

		if org := c.GetOrg(); org != "" {
			runners, resp, err = c.client.Actions.ListOrganizationRunners(ctx, org, opts)
		} else {
			owner, repo := c.GetRepo()
			runners, resp, err = c.client.Actions.ListRunners(ctx, owner, repo, opts)
		}

		if err != nil {
			return nil, err
		}

		allRunners = append(allRunners, runners.Runners...)

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return allRunners, nil
}

// GetRunner gets a runner by ID.
func (c *Client) GetRunner(ctx context.Context, runnerID int64) (*github.Runner, error) {
	if org := c.GetOrg(); org != "" {
		runner, _, err := c.client.Actions.GetOrganizationRunner(ctx, org, runnerID)
		return runner, err
	}

	owner, repo := c.GetRepo()
	runner, _, err := c.client.Actions.GetRunner(ctx, owner, repo, runnerID)
	return runner, err
}

// GenerateJITConfig generates a JIT configuration for a runner.
func (c *Client) GenerateJITConfig(ctx context.Context, name string, labels []string, runnerGroupID int64) (string, int64, error) {
	req := &github.GenerateJITConfigRequest{
		Name:          name,
		RunnerGroupID: runnerGroupID,
		Labels:        labels,
	}

	if org := c.GetOrg(); org != "" {
		config, _, err := c.client.Actions.GenerateOrgJITConfig(ctx, org, req)
		if err != nil {
			return "", 0, err
		}
		return config.GetEncodedJITConfig(), config.Runner.GetID(), nil
	}

	owner, repo := c.GetRepo()
	config, _, err := c.client.Actions.GenerateRepoJITConfig(ctx, owner, repo, req)
	if err != nil {
		return "", 0, err
	}
	return config.GetEncodedJITConfig(), config.Runner.GetID(), nil
}

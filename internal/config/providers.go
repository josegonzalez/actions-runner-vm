package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/josegonzalez/actions-runner-vm/internal/duration"
)

// The providers a pool can belong to.
const (
	ProviderGitHub = "github"
	ProviderGitea  = "gitea"
)

// defaultPollInterval is how often Gitea is asked for jobs unless the
// configuration says otherwise.
const defaultPollInterval = "10s"

// GiteaConfig contains the settings of a self-hosted Gitea server.
type GiteaConfig struct {
	URL   string `yaml:"url" toml:"url" json:"url"`
	Token string `yaml:"token" toml:"token" json:"token"`
	// TokenPath is only read when the client is created, since the dashboard
	// validates pasted configurations
	TokenPath    string      `yaml:"token_path" toml:"token_path" json:"token_path"`
	Scope        ScopeConfig `yaml:"scope" toml:"scope" json:"scope"`
	PollInterval string      `yaml:"poll_interval" toml:"poll_interval" json:"poll_interval"`
	// RunnerVersion overrides the default gitea-runner version
	RunnerVersion string `yaml:"runner_version" toml:"runner_version" json:"runner_version"`
}

// Configured reports whether any setting without a default is set.
func (c GitHubConfig) Configured() bool {
	c.ScaleSetPrefix = ""
	return c != GitHubConfig{}
}

// Configured reports whether any setting without a default is set.
func (c GiteaConfig) Configured() bool {
	c.PollInterval = ""
	return c != GiteaConfig{}
}

// Interval parses the time between two polls.
func (c GiteaConfig) Interval() (time.Duration, error) {
	if c.PollInterval == "" {
		c.PollInterval = defaultPollInterval
	}
	interval, err := duration.Parse(c.PollInterval)
	if err != nil {
		return 0, err
	}
	if interval <= 0 {
		return 0, fmt.Errorf("must be greater than zero, got %q", c.PollInterval)
	}
	return interval, nil
}

// setProviderDefaults sets the defaults of the providers and of the pools'
// provider.
func (c *Config) setProviderDefaults() {
	if c.GitHub.ScaleSetPrefix == "" {
		c.GitHub.ScaleSetPrefix = "arvm"
	}
	if c.Gitea.PollInterval == "" {
		c.Gitea.PollInterval = defaultPollInterval
	}

	provider := ProviderGitHub
	if c.Gitea.Configured() && !c.GitHub.Configured() {
		provider = ProviderGitea
	}
	for i := range c.Pools {
		if c.Pools[i].Provider == "" {
			c.Pools[i].Provider = provider
		}
	}
}

// validateProviders checks the configured providers and requires at least one.
func (c *Config) validateProviders() error {
	if !c.GitHub.Configured() && !c.Gitea.Configured() {
		return errors.New("a github or gitea section is required")
	}
	if c.GitHub.Configured() {
		if err := c.GitHub.validate(); err != nil {
			return err
		}
	}
	if c.Gitea.Configured() {
		return c.Gitea.validate()
	}
	return nil
}

func (c GitHubConfig) validate() error {
	if c.AppID == 0 {
		return fmt.Errorf("github.app_id is required")
	}
	if c.InstallationID == 0 {
		return fmt.Errorf("github.installation_id is required")
	}
	if c.PrivateKeyPath == "" && c.PrivateKey == "" {
		return fmt.Errorf("github.private_key_path or github.private_key is required")
	}
	if c.Scope.Type == "" {
		return fmt.Errorf("github.scope.type is required")
	}
	if c.Scope.Type != "organization" && c.Scope.Type != "repository" {
		return fmt.Errorf("github.scope.type must be 'organization' or 'repository'")
	}
	if c.Scope.Name == "" {
		return fmt.Errorf("github.scope.name is required")
	}
	return nil
}

func (c GiteaConfig) validate() error {
	if c.URL == "" {
		return errors.New("gitea.url is required")
	}
	// The errors do not contain the URL, since it could have credentials
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("gitea.url must look like https://gitea.example.com")
	}
	if u.User != nil {
		return errors.New("gitea.url must not contain credentials, use gitea.token or gitea.token_path")
	}
	// Errors of failed requests contain the query, which could have a token
	if strings.ContainsAny(c.URL, "?#") {
		return errors.New("gitea.url must not contain a query or fragment")
	}
	if c.TokenPath == "" && c.Token == "" {
		return errors.New("gitea.token_path or gitea.token is required")
	}
	switch c.Scope.Type {
	case "":
		return errors.New("gitea.scope.type is required")
	case "instance":
		if c.Scope.Name != "" {
			return errors.New("gitea.scope.name must not be set if gitea.scope.type is 'instance'")
		}
	case "organization", "repository":
		if c.Scope.Name == "" {
			return errors.New("gitea.scope.name is required")
		}
	default:
		return errors.New("gitea.scope.type must be 'instance', 'organization' or 'repository'")
	}
	if _, err := c.Interval(); err != nil {
		return fmt.Errorf("invalid gitea.poll_interval: %w", err)
	}
	if v := c.RunnerVersion; v != "" && !runnerVersionPattern.MatchString(v) {
		return fmt.Errorf("gitea.runner_version must look like 6.2.1, got %q", v)
	}
	return nil
}

// validatePoolProvider checks a pool's provider and the labels it allows.
func (c *Config) validatePoolProvider(p PoolConfig) error {
	switch p.Provider {
	case "", ProviderGitHub:
		if !c.GitHub.Configured() {
			return fmt.Errorf("pool %s uses the provider github, which is not configured", p.Name)
		}
	case ProviderGitea:
		if !c.Gitea.Configured() {
			return fmt.Errorf("pool %s uses the provider gitea, which is not configured", p.Name)
		}
		for _, label := range p.Labels {
			// gitea-runner splits labels at the first colon, and a comma would
			// give different labels the same group key
			if strings.ContainsAny(label, ":,") {
				return fmt.Errorf("pool %s has the label %q, but labels of Gitea pools must not contain a colon or comma", p.Name, label)
			}
		}
	default:
		return fmt.Errorf("pool %s has the unknown provider %q, use 'github' or 'gitea'", p.Name, p.Provider)
	}
	return nil
}

// hideGiteaValue replaces a TOML error in the gitea section, since those can
// quote the value, for example a token without quotes. The section is also the
// last one that was read if the error is right after it.
func hideGiteaValue(err error) error {
	var parseErr toml.ParseError
	if !errors.As(err, &parseErr) {
		return err
	}
	if section, _, _ := strings.Cut(parseErr.LastKey, "."); !strings.EqualFold(section, "gitea") {
		return err
	}
	return fmt.Errorf("toml: line %d: invalid syntax or value in or right after the gitea section", parseErr.Position.Line)
}

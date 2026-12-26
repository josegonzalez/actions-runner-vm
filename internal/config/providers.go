package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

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

// GiteaConfig contains the settings of a self-hosted Gitea server. The file at
// TokenPath is only read when the client is created, since the dashboard
// validates pasted configurations.
type GiteaConfig struct {
	// Address of the Gitea server, such as https://gitea.example.com
	URL string `yaml:"url" toml:"url" json:"url" jsonschema:"required"`
	// Access token for the Gitea API. It takes precedence over token_path
	Token string `yaml:"token" toml:"token" json:"token"`
	// Path of a file with the access token. Either this or token is required
	TokenPath string `yaml:"token_path" toml:"token_path" json:"token_path"`
	// Where the runners are registered
	Scope ScopeConfig `yaml:"scope" toml:"scope" json:"scope" jsonschema:"required"`
	// Time between two requests for jobs, such as 10s
	PollInterval string `yaml:"poll_interval" toml:"poll_interval" json:"poll_interval" jsonschema:"default=10s"`
	// The gitea-runner version to install, such as 6.2.1. Defaults to the version
	// that this release of arvm ships with
	RunnerVersion string `yaml:"runner_version" toml:"runner_version" json:"runner_version" jsonschema:"pattern=^\\d+\\.\\d+\\.\\d+$,example=6.2.1"`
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

// ParseAPIURL parses api_url, which must be set. The host of the result is in
// lowercase. Neither the result nor the error has credentials from the URL, since
// arvm does not use them and errors of failed requests contain the address.
func (c GitHubConfig) ParseAPIURL() (*url.URL, error) {
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return nil, errors.New("github.api_url must be a full URL, such as https://github.example.com/api/v3")
	}
	u.User = nil
	u.Host = strings.ToLower(u.Host)
	return u, nil
}

// Server returns the host that runners are registered with, such as github.com,
// and its port if that is not the default one. Different spellings of the same
// address have the same result.
func (c GitHubConfig) Server() (string, error) {
	if c.APIURL == "" {
		return "github.com", nil
	}
	u, err := c.ParseAPIURL()
	if err != nil {
		return "", err
	}

	// Only GitHub Enterprise Server uses the same host for its API
	host := u.Hostname()
	if host == "api.github.com" || strings.HasSuffix(host, ".ghe.com") {
		host = strings.TrimPrefix(host, "api.")
	}
	port := u.Port()
	if port == "" || (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		if strings.Contains(host, ":") {
			return "[" + host + "]", nil // An IPv6 address
		}
		return host, nil
	}
	return net.JoinHostPort(host, port), nil
}

// Interval parses the time between two polls.
func (c GiteaConfig) Interval() (time.Duration, error) {
	if c.PollInterval == "" {
		c.PollInterval = defaultPollInterval
	}
	interval, err := duration.Parse(c.PollInterval)
	if err != nil || interval <= 0 {
		// Without the value, since the setting can have a secret by mistake
		return 0, errors.New("must be a duration above zero, such as 10s")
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
		return errors.New("gitea.runner_version must look like 6.2.1")
	}
	return nil
}

// validatePoolProvider checks a pool's provider and the labels it allows.
func (c *Config) validatePoolProvider(p PoolConfig) error {
	switch p.Provider {
	case "", ProviderGitHub:
		if !c.GitHub.Configured() {
			return fmt.Errorf("pool %q uses the provider github, which is not configured", p.Name)
		}
	case ProviderGitea:
		if !c.Gitea.Configured() {
			return fmt.Errorf("pool %q uses the provider gitea, which is not configured", p.Name)
		}
		for _, label := range p.Labels {
			// gitea-runner splits labels at the first colon, and a comma would
			// give different labels the same group key
			if strings.ContainsAny(label, ":,") {
				return fmt.Errorf("pool %q has the label %q, but labels of Gitea pools must not contain a colon or comma", p.Name, label)
			}
		}
	default:
		return fmt.Errorf("pool %q has an unknown provider, use 'github' or 'gitea'", p.Name)
	}
	return nil
}

// validateDockerMirror checks an address as Docker does. The error does not contain it,
// since it could have credentials.
func validateDockerMirror(mirror string) error {
	if mirror == "" {
		return nil
	}
	u, err := url.Parse(mirror)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("must have an instance.docker_mirror such as http://192.168.1.20:5000")
	}
	if u.User != nil {
		return errors.New("must have an instance.docker_mirror without credentials")
	}
	if strings.ContainsAny(mirror, "?#") {
		return errors.New("must have an instance.docker_mirror without a query or fragment")
	}
	return nil
}

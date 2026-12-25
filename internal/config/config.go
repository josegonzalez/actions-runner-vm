// Package config handles configuration loading and validation.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Config represents the complete application configuration.
type Config struct {
	Global   GlobalConfig    `yaml:"global" toml:"global" json:"global"`
	GitHub   GitHubConfig    `yaml:"github" toml:"github" json:"github"`
	Gitea    GiteaConfig     `yaml:"gitea" toml:"gitea" json:"gitea"`
	Backends []BackendConfig `yaml:"backends" toml:"backends" json:"backends"`
	Pools    []PoolConfig    `yaml:"pools" toml:"pools" json:"pools"`
	API      APIConfig       `yaml:"api" toml:"api" json:"api"`
	Database DatabaseConfig  `yaml:"database" toml:"database" json:"database"`
	Logging  LoggingConfig   `yaml:"logging" toml:"logging" json:"logging"`

	// createDataDir is set if data_dir defaults to the user's data directory
	// and something is kept in it
	createDataDir bool
}

// GlobalConfig contains global settings.
type GlobalConfig struct {
	LogLevel             string `yaml:"log_level" toml:"log_level" json:"log_level"`
	DataDir              string `yaml:"data_dir" toml:"data_dir" json:"data_dir"`
	MaxConcurrentRunners int    `yaml:"max_concurrent_runners" toml:"max_concurrent_runners" json:"max_concurrent_runners"`
	DispatchConcurrency  int    `yaml:"dispatch_concurrency" toml:"dispatch_concurrency" json:"dispatch_concurrency"`
	// RunnerVersion overrides the default Actions runner version
	RunnerVersion string `yaml:"runner_version" toml:"runner_version" json:"runner_version"`
}

// GitHubConfig contains GitHub App authentication settings.
type GitHubConfig struct {
	AppID          int64       `yaml:"app_id" toml:"app_id" json:"app_id"`
	InstallationID int64       `yaml:"installation_id" toml:"installation_id" json:"installation_id"`
	PrivateKeyPath string      `yaml:"private_key_path" toml:"private_key_path" json:"private_key_path"`
	PrivateKey     string      `yaml:"private_key" toml:"private_key" json:"private_key"`
	Scope          ScopeConfig `yaml:"scope" toml:"scope" json:"scope"`
	APIURL         string      `yaml:"api_url" toml:"api_url" json:"api_url"`
	// ScaleSetPrefix starts the names of the scale sets arvm creates. It must
	// differ between arvm instances that share a scope.
	ScaleSetPrefix string `yaml:"scale_set_prefix" toml:"scale_set_prefix" json:"scale_set_prefix"`
}

// ScopeConfig defines the runner scope.
type ScopeConfig struct {
	Type string `yaml:"type" toml:"type" json:"type"` // "organization" or "repository", for Gitea also "instance"
	Name string `yaml:"name" toml:"name" json:"name"` // org name or owner/repo
}

// BackendConfig defines a backend configuration.
type BackendConfig struct {
	Name     string            `yaml:"name" toml:"name" json:"name"`
	Type     string            `yaml:"type" toml:"type" json:"type"` // incus-vm, incus-container, orbstack, lxd, docker, firecracker
	Remote   string            `yaml:"remote" toml:"remote" json:"remote"`
	Project  string            `yaml:"project" toml:"project" json:"project"`
	Settings map[string]string `yaml:"settings" toml:"settings" json:"settings"`
	Clone    CloneConfig       `yaml:"clone" toml:"clone" json:"clone"`
}

// defaultBaseMaxAge is how old a base may get unless the configuration says
// otherwise.
const defaultBaseMaxAge = "7d"

// CloneConfig defines whether runners are clones of a prepared base.
type CloneConfig struct {
	Enabled    bool   `yaml:"enabled" toml:"enabled" json:"enabled"`
	BaseMaxAge string `yaml:"base_max_age" toml:"base_max_age" json:"base_max_age"`
}

// MaxAge parses the age after which a base is rebuilt.
func (c CloneConfig) MaxAge() (time.Duration, error) {
	if c.BaseMaxAge == "" {
		c.BaseMaxAge = defaultBaseMaxAge
	}
	age, err := duration.Parse(c.BaseMaxAge)
	if err != nil {
		return 0, err
	}
	if age <= 0 {
		return 0, fmt.Errorf("must be greater than zero, got %q", c.BaseMaxAge)
	}
	return age, nil
}

// PoolConfig defines a runner pool.
type PoolConfig struct {
	Name       string         `yaml:"name" toml:"name" json:"name"`
	Provider   string         `yaml:"provider" toml:"provider" json:"provider"` // github or gitea, empty means github
	Backend    string         `yaml:"backend" toml:"backend" json:"backend"`
	Labels     []string       `yaml:"labels" toml:"labels" json:"labels"`
	Instance   InstanceConfig `yaml:"instance" toml:"instance" json:"instance"`
	MaxRunners int            `yaml:"max_runners" toml:"max_runners" json:"max_runners"`
	MinRunners int            `yaml:"min_runners" toml:"min_runners" json:"min_runners"`
	Ephemeral  bool           `yaml:"ephemeral" toml:"ephemeral" json:"ephemeral"`
	Enabled    bool           `yaml:"enabled" toml:"enabled" json:"enabled"`
}

// InstanceConfig defines instance specifications.
type InstanceConfig struct {
	Image    string `yaml:"image" toml:"image" json:"image"`
	Arch     string `yaml:"arch" toml:"arch" json:"arch"`
	CPUs     int    `yaml:"cpus" toml:"cpus" json:"cpus"`
	MemoryMB int    `yaml:"memory_mb" toml:"memory_mb" json:"memory_mb"`
	DiskGB   int    `yaml:"disk_gb" toml:"disk_gb" json:"disk_gb"`
	UserData string `yaml:"user_data" toml:"user_data" json:"user_data"` // Path of a cloud-init file
	Nested   bool   `yaml:"nested" toml:"nested" json:"nested"`
}

// APIConfig contains HTTP API settings.
type APIConfig struct {
	Listen    string          `yaml:"listen" toml:"listen" json:"listen"`
	Auth      AuthConfig      `yaml:"auth" toml:"auth" json:"auth"`
	TLS       TLSConfig       `yaml:"tls" toml:"tls" json:"tls"`
	Dashboard DashboardConfig `yaml:"dashboard" toml:"dashboard" json:"dashboard"`
}

// DashboardConfig contains web dashboard settings.
type DashboardConfig struct {
	// Enabled serves the dashboard at / on the API's listener
	Enabled bool `yaml:"enabled" toml:"enabled" json:"enabled"`
}

// AuthConfig contains API authentication settings.
type AuthConfig struct {
	Mode string `yaml:"mode" toml:"mode" json:"mode"` // none, optional, required
}

// TLSConfig contains TLS settings.
type TLSConfig struct {
	Enabled  bool   `yaml:"enabled" toml:"enabled" json:"enabled"`
	CertFile string `yaml:"cert_file" toml:"cert_file" json:"cert_file"`
	KeyFile  string `yaml:"key_file" toml:"key_file" json:"key_file"`
}

// DatabaseConfig contains database settings.
type DatabaseConfig struct {
	Path string `yaml:"path" toml:"path" json:"path"`
}

// LoggingConfig contains log retention settings.
type LoggingConfig struct {
	RunnerLogs RetentionConfig `yaml:"runner_logs" toml:"runner_logs" json:"runner_logs"`
	JobHistory RetentionConfig `yaml:"job_history" toml:"job_history" json:"job_history"`
}

// RetentionConfig defines retention settings.
type RetentionConfig struct {
	RetentionDays int `yaml:"retention_days" toml:"retention_days" json:"retention_days"`
}

// ErrUnsupportedFormat is returned for a configuration format other than
// yaml, toml or json.
var ErrUnsupportedFormat = errors.New("unsupported config format")

// Load reads and parses a configuration file. Its extension gives the format.
// If the file is in the user's config directory, data_dir defaults to the
// user's data directory.
func Load(path string) (*Config, error) {
	if path == "" {
		return nil, fmt.Errorf("config path is required")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	ext := strings.ToLower(filepath.Ext(path))
	var format string
	switch ext {
	case ".yaml", ".yml":
		format = "yaml"
	case ".toml":
		format = "toml"
	case ".json":
		format = "json"
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormat, ext)
	}

	cfg, err := decode(data, format)
	if err != nil {
		return nil, err
	}
	if inUserConfigDir(path) {
		if err := cfg.setUserDataDir(); err != nil {
			return nil, err
		}
	}
	cfg.setDefaults()
	return cfg, nil
}

// Parse parses a configuration in the format yaml, toml or json, and sets the
// defaults. It reads no files.
func Parse(data []byte, format string) (*Config, error) {
	cfg, err := decode(data, format)
	if err != nil {
		return nil, err
	}
	cfg.setDefaults()
	return cfg, nil
}

func decode(data []byte, format string) (*Config, error) {
	cfg := &Config{}
	switch format {
	case "yaml":
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("failed to parse YAML config: %w", err)
		}
	case "toml":
		if err := toml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("failed to parse TOML config: %w", hideGiteaValue(err))
		}
	case "json":
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("failed to parse JSON config: %w", err)
		}
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormat, format)
	}
	return cfg, nil
}

func (c *Config) setDefaults() {
	if c.Global.LogLevel == "" {
		c.Global.LogLevel = "info"
	}
	if c.Global.DataDir == "" {
		c.Global.DataDir = defaultDataDir
	}
	if c.Global.MaxConcurrentRunners == 0 {
		c.Global.MaxConcurrentRunners = 50
	}
	if c.Global.DispatchConcurrency == 0 {
		c.Global.DispatchConcurrency = 50
	}
	c.setProviderDefaults()
	if c.API.Listen == "" {
		c.API.Listen = "127.0.0.1:8443"
	}
	if c.API.Auth.Mode == "" {
		c.API.Auth.Mode = "optional"
	}
	if c.Database.Path == "" {
		c.Database.Path = filepath.Join(c.Global.DataDir, "state.db")
	}
	if c.Logging.RunnerLogs.RetentionDays == 0 {
		c.Logging.RunnerLogs.RetentionDays = 7
	}
	if c.Logging.JobHistory.RetentionDays == 0 {
		c.Logging.JobHistory.RetentionDays = 30
	}
	for i := range c.Pools {
		if c.Pools[i].MaxRunners == 0 {
			c.Pools[i].MaxRunners = 10
		}
		c.Pools[i].Enabled = true
	}
	for i := range c.Backends {
		b := &c.Backends[i]
		if b.Clone.BaseMaxAge == "" {
			b.Clone.BaseMaxAge = defaultBaseMaxAge
		}
		if !b.usesDataDir() {
			continue
		}
		if b.Settings == nil {
			b.Settings = make(map[string]string)
		}
		b.Settings["data_dir"] = filepath.Join(c.Global.DataDir, "firecracker")
	}
}

// runnerVersionPattern keeps the version safe to use in the install script.
var runnerVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	if err := c.validateProviders(); err != nil {
		return err
	}

	if c.Global.MaxConcurrentRunners < 0 {
		return fmt.Errorf("global.max_concurrent_runners must not be negative")
	}
	if c.Global.DispatchConcurrency < 0 {
		return fmt.Errorf("global.dispatch_concurrency must not be negative")
	}
	if v := c.Global.RunnerVersion; v != "" && !runnerVersionPattern.MatchString(v) {
		return fmt.Errorf("global.runner_version must look like 2.339.1, got %q", v)
	}

	if len(c.Backends) == 0 {
		return fmt.Errorf("at least one backend is required")
	}
	backendTypes := make(map[string]string)
	for _, b := range c.Backends {
		if b.Name == "" {
			return fmt.Errorf("backend name is required")
		}
		if _, ok := backendTypes[b.Name]; ok {
			return fmt.Errorf("duplicate backend name: %s", b.Name)
		}
		backendTypes[b.Name] = b.Type
		if b.Type == "" {
			return fmt.Errorf("backend type is required for %s", b.Name)
		}
		if _, err := b.Clone.MaxAge(); err != nil {
			return fmt.Errorf("backend %s has an invalid clone.base_max_age: %w", b.Name, err)
		}
		if b.Clone.Enabled && types.BackendType(b.Type) != types.BackendOrbstack {
			return fmt.Errorf("backend %s cannot set clone.enabled, since its type is %s and only orbstack supports it", b.Name, b.Type)
		}
	}

	if len(c.Pools) == 0 {
		return fmt.Errorf("at least one pool is required")
	}
	poolNames := make(map[string]bool)
	for _, p := range c.Pools {
		if p.Name == "" {
			return fmt.Errorf("pool name is required")
		}
		if poolNames[p.Name] {
			return fmt.Errorf("duplicate pool name: %s", p.Name)
		}
		poolNames[p.Name] = true
		if p.Backend == "" {
			return fmt.Errorf("pool backend is required for %s", p.Name)
		}
		backendType, ok := backendTypes[p.Backend]
		if !ok {
			return fmt.Errorf("pool %s references unknown backend: %s", p.Name, p.Backend)
		}
		if err := naming.CheckPoolName(types.BackendType(backendType), p.Name); err != nil {
			return fmt.Errorf("pool %q cannot use backend %s: %w", p.Name, p.Backend, err)
		}
		if len(p.Labels) == 0 {
			return fmt.Errorf("pool %s must have at least one label", p.Name)
		}
		if err := c.validatePoolProvider(p); err != nil {
			return err
		}
		if p.MinRunners < 0 || p.MinRunners > p.MaxRunners {
			return fmt.Errorf("pool %s min_runners must be between 0 and max_runners", p.Name)
		}
	}

	if c.API.Auth.Mode != "none" && c.API.Auth.Mode != "optional" && c.API.Auth.Mode != "required" {
		return fmt.Errorf("api.auth.mode must be 'none', 'optional', or 'required'")
	}

	if c.Logging.RunnerLogs.RetentionDays < 0 {
		return fmt.Errorf("logging.runner_logs.retention_days must not be negative")
	}
	if c.Logging.JobHistory.RetentionDays < 0 {
		return fmt.Errorf("logging.job_history.retention_days must not be negative")
	}

	return nil
}

// GetBackend returns the backend configuration by name.
func (c *Config) GetBackend(name string) *BackendConfig {
	for i := range c.Backends {
		if c.Backends[i].Name == name {
			return &c.Backends[i]
		}
	}
	return nil
}

// GetPool returns the pool configuration by name.
func (c *Config) GetPool(name string) *PoolConfig {
	for i := range c.Pools {
		if c.Pools[i].Name == name {
			return &c.Pools[i]
		}
	}
	return nil
}

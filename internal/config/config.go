// Package config handles configuration loading and validation.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Config represents the complete application configuration. The tag reload:"true" marks
// the settings that a running server can change, see Compare. Server.Reload must apply
// each of them.
type Config struct {
	// Limits and settings for the whole server
	Global GlobalConfig `yaml:"global" toml:"global" json:"global"`
	// The GitHub App that arvm signs in as, and where its runners are
	// registered
	GitHub GitHubConfig `yaml:"github" toml:"github" json:"github"`
	// The self-hosted Gitea server that arvm gets jobs from, and where its
	// runners are registered
	Gitea GiteaConfig `yaml:"gitea" toml:"gitea" json:"gitea"`
	// The places where instances are created, one per host or cluster
	Backends []BackendConfig `yaml:"backends" toml:"backends" json:"backends" jsonschema:"required,minItems=1"`
	// The kinds of runners: their labels, their image and how many may run
	Pools []PoolConfig `yaml:"pools" toml:"pools" json:"pools" jsonschema:"required,minItems=1"`
	// The HTTP API that arvmctl uses
	API APIConfig `yaml:"api" toml:"api" json:"api"`
	// The SQLite database that arvm keeps its state in
	Database DatabaseConfig `yaml:"database" toml:"database" json:"database"`
	// How long logs and jobs are kept
	Logging LoggingConfig `yaml:"logging" toml:"logging" json:"logging"`
	// Who gets a message when arvm has a problem that keeps jobs from running
	Notifications NotificationsConfig `yaml:"notifications" toml:"notifications" json:"notifications"`

	// createDataDir is set if data_dir defaults to the user's data directory
	// and something is kept in it
	createDataDir bool
	// dataDirUsed is set if something is kept in data_dir
	dataDirUsed bool
}

// GlobalConfig contains global settings.
type GlobalConfig struct {
	// The least severe messages to log
	LogLevel string `yaml:"log_level" toml:"log_level" json:"log_level" jsonschema:"enum=trace,enum=debug,enum=info,enum=warn,enum=warning,enum=error,enum=fatal,default=info" reload:"true"`
	// Where arvm keeps its state. Defaults to $XDG_DATA_HOME/arvm or
	// ~/.local/share/arvm if the configuration file is in the user's config
	// directory, and to /var/lib/arvm otherwise
	DataDir string `yaml:"data_dir" toml:"data_dir" json:"data_dir"`
	// Maximum runners across all pools
	MaxConcurrentRunners int `yaml:"max_concurrent_runners" toml:"max_concurrent_runners" json:"max_concurrent_runners" jsonschema:"minimum=0,default=50" reload:"true"`
	// How many runners are provisioned at once
	DispatchConcurrency int `yaml:"dispatch_concurrency" toml:"dispatch_concurrency" json:"dispatch_concurrency" jsonschema:"minimum=0,default=50"`
	// Create a missing runner as soon as another one is deleted. Without this, it can
	// start up to 10 seconds later, which helps hosts that are slow in the meantime
	FastRefill *bool `yaml:"fast_refill" toml:"fast_refill" json:"fast_refill" jsonschema:"default=true" reload:"true"`
	// The Actions runner version to install, such as 2.339.1. Defaults to the
	// version that this release of arvm ships with
	RunnerVersion string `yaml:"runner_version" toml:"runner_version" json:"runner_version" jsonschema:"pattern=^\\d+\\.\\d+\\.\\d+$,example=2.339.1"`
	// Show the pool and the image of a runner in the log of its job on GitHub.
	// Everyone can read the logs of a public repository
	JobLogDetails bool `yaml:"job_log_details" toml:"job_log_details" json:"job_log_details" jsonschema:"default=false"`
	// Public actions on github.com, such as actions/checkout@v5, that arvm downloads
	// once and copies into each instance of a backend on its own host
	CachedActions []string `yaml:"cached_actions" toml:"cached_actions" json:"cached_actions" jsonschema:"pattern=^[^/@\\s]+/[^@\\s]+@\\S+$,example=actions/checkout@v5"`
}

// GitHubConfig contains GitHub App authentication settings.
type GitHubConfig struct {
	// The GitHub App's ID
	AppID int64 `yaml:"app_id" toml:"app_id" json:"app_id" jsonschema:"required"`
	// The ID of the app's installation on the organization or repository
	InstallationID int64 `yaml:"installation_id" toml:"installation_id" json:"installation_id" jsonschema:"required"`
	// Path to the app's private key in PEM format. Either this or private_key
	// is required
	PrivateKeyPath string `yaml:"private_key_path" toml:"private_key_path" json:"private_key_path"`
	// The app's private key itself. It takes precedence over private_key_path
	PrivateKey string `yaml:"private_key" toml:"private_key" json:"private_key"`
	// Where the runners are registered
	Scope ScopeConfig `yaml:"scope" toml:"scope" json:"scope" jsonschema:"required"`
	// API address of a GitHub Enterprise Server, such as
	// https://github.mycompany.com/api/v3. Defaults to github.com
	APIURL string `yaml:"api_url" toml:"api_url" json:"api_url"`
	// Start of the names of the scale sets arvm creates. It must differ between
	// arvm servers that share a scope
	ScaleSetPrefix string `yaml:"scale_set_prefix" toml:"scale_set_prefix" json:"scale_set_prefix" jsonschema:"default=arvm"`
}

// ScopeConfig defines the runner scope.
type ScopeConfig struct {
	// What the runners are registered for
	Type string `yaml:"type" toml:"type" json:"type" jsonschema:"required"`
	// The organization's name, or owner/repo for a repository
	Name string `yaml:"name" toml:"name" json:"name" jsonschema:"required"`
}

// BackendConfig defines a backend configuration.
type BackendConfig struct {
	// Unique name that pools refer to
	Name string `yaml:"name" toml:"name" json:"name" jsonschema:"required"`
	// What creates the instances
	Type string `yaml:"type" toml:"type" json:"type" jsonschema:"required,enum=orbstack,enum=incus-vm,enum=incus-container,enum=lxd,enum=docker,enum=firecracker"`
	// Where to connect to: an Incus or LXD remote, or a Docker host such as
	// ssh://pi@pi1. Defaults to the local host
	Remote string `yaml:"remote" toml:"remote" json:"remote"`
	// Incus or LXD project
	Project string `yaml:"project" toml:"project" json:"project"`
	// Options that depend on the type. Those of incus-vm, incus-container and lxd
	// are passed on as instance configuration
	Settings map[string]string `yaml:"settings" toml:"settings" json:"settings"`
	// Cloning runners from a prepared base. Only for orbstack
	Clone CloneConfig `yaml:"clone" toml:"clone" json:"clone"`
	// Create no runners on this backend while its disk has less free space, in GB of
	// 1024 MB. 0 turns the check off. Only for orbstack
	MinFreeDiskGB int `yaml:"min_free_disk_gb" toml:"min_free_disk_gb" json:"min_free_disk_gb" jsonschema:"minimum=0,maximum=1048576,default=0"`
}

// maxMinFreeDiskGB is the highest min_free_disk_gb, a PB, so that it fits in bytes.
const maxMinFreeDiskGB = 1 << 20

// defaultBaseMaxAge is how old a base may get unless the configuration says
// otherwise.
const defaultBaseMaxAge = "7d"

// CloneConfig defines whether runners are clones of a prepared base.
type CloneConfig struct {
	// Clone runners from a prepared base, so that they start faster. Only for
	// orbstack
	Enabled bool `yaml:"enabled" toml:"enabled" json:"enabled" jsonschema:"default=false"`
	// Age after which a base is rebuilt, such as 12h or 7d
	BaseMaxAge string `yaml:"base_max_age" toml:"base_max_age" json:"base_max_age" jsonschema:"default=7d"`
}

// MaxAge parses the age after which a base is rebuilt.
func (c CloneConfig) MaxAge() (time.Duration, error) {
	if c.BaseMaxAge == "" {
		c.BaseMaxAge = defaultBaseMaxAge
	}
	age, err := duration.Parse(c.BaseMaxAge)
	if err != nil || age <= 0 {
		// Without the value, since the setting can have a secret by mistake
		return 0, errors.New("must be a duration above zero, such as 7d")
	}
	return age, nil
}

// maxPrice is the highest price of a minute, so that costs stay numbers.
const maxPrice = 1_000_000

// PoolConfig defines a runner pool.
type PoolConfig struct {
	// Unique name. It becomes part of runner and instance names, so its backend
	// limits it
	Name string `yaml:"name" toml:"name" json:"name" jsonschema:"required"`
	// Where the jobs come from. Defaults to gitea if only Gitea is configured,
	// and to github otherwise
	Provider string `yaml:"provider" toml:"provider" json:"provider" jsonschema:"enum=github,enum=gitea"`
	// Name of the backend to use
	Backend string `yaml:"backend" toml:"backend" json:"backend" jsonschema:"required"`
	// Labels that jobs can ask for
	Labels []string `yaml:"labels" toml:"labels" json:"labels" jsonschema:"required,minItems=1"`
	// What each instance looks like
	Instance InstanceConfig `yaml:"instance" toml:"instance" json:"instance" jsonschema:"required"`
	// Maximum runners in the pool
	MaxRunners int `yaml:"max_runners" toml:"max_runners" json:"max_runners" jsonschema:"minimum=0,default=10" reload:"true"`
	// Runners kept waiting for a job. They count towards max_runners
	MinRunners int `yaml:"min_runners" toml:"min_runners" json:"min_runners" jsonschema:"minimum=0,default=0" reload:"true"`
	// Has no effect other than a warning at startup unless it is true. Runners
	// are always deleted after one job
	Ephemeral bool `yaml:"ephemeral" toml:"ephemeral" json:"ephemeral" jsonschema:"default=false"`
	// How long a job may run, such as 8h or 1d12h, at least 1m. arvm then stops the
	// job and deletes its runner. There is no limit if it is not set
	MaxJobTime string `yaml:"max_job_time" toml:"max_job_time" json:"max_job_time"`
	// How long to keep the machine of a failed job, such as 30m, from 1m to 24h. It is
	// deleted at once if this is not set. Not for pools that run code from strangers
	KeepFailed string `yaml:"keep_failed" toml:"keep_failed" json:"keep_failed" reload:"true"`
	// What a minute costs on the runner that this pool replaces, such as one of
	// GitHub, to estimate the cost of jobs. There is no estimate if it is not set
	PricePerMinute *float64 `yaml:"price_per_minute" toml:"price_per_minute" json:"price_per_minute" jsonschema:"minimum=0" reload:"true"`
	// Whether arvm creates runners in the pool. arvmctl pool enable and disable
	// change that until arvm restarts
	Enabled *bool `yaml:"enabled" toml:"enabled" json:"enabled" jsonschema:"default=true"`
}

// RefillsFast reports whether arvm looks for missing runners as soon as a runner is
// deleted.
func (g GlobalConfig) RefillsFast() bool { return g.FastRefill == nil || *g.FastRefill }

// JobTimeLimit returns how long a job in the pool may run, or 0 if there is no limit.
func (p PoolConfig) JobTimeLimit() (time.Duration, error) {
	if p.MaxJobTime == "" {
		return 0, nil
	}
	limit, err := duration.Parse(p.MaxJobTime)
	if err != nil {
		return 0, err
	}
	if limit < time.Minute {
		return 0, fmt.Errorf("invalid duration %q: must be at least 1m", p.MaxJobTime)
	}
	return limit, nil
}

// maxKeepFailed is the most that keep_failed can be.
const maxKeepFailed = 24 * time.Hour

// KeepFailedTime returns how long the pool keeps the machine of a failed job, or 0 if it
// does not.
func (p PoolConfig) KeepFailedTime() (time.Duration, error) {
	if p.KeepFailed == "" {
		return 0, nil
	}
	keep, err := duration.Parse(p.KeepFailed)
	if err != nil {
		return 0, err
	}
	if keep < time.Minute || keep > maxKeepFailed {
		return 0, fmt.Errorf("invalid duration %q: must be from 1m to 24h", p.KeepFailed)
	}
	return keep, nil
}

// KeepFailedWarnings says where kept machines can take all places, so that no jobs run
// until they are deleted. The configuration must be valid.
func (c *Config) KeepFailedWarnings() []string {
	var warnings []string
	pools := 0
	for _, p := range c.Pools {
		if keep, err := p.KeepFailedTime(); err != nil || keep == 0 || !p.IsEnabled() {
			continue
		}
		pools++
		if p.MaxRunners == 1 {
			warnings = append(warnings, fmt.Sprintf("pool %q runs no jobs while it keeps the machine of a failed one, since it has keep_failed and max_runners is 1", p.Name))
		}
	}
	if pools > 0 && pools >= c.Global.MaxConcurrentRunners {
		warnings = append(warnings, fmt.Sprintf("the kept machines of failed jobs can take all places, since the number of pools with keep_failed is %d and global.max_concurrent_runners is %d", pools, c.Global.MaxConcurrentRunners))
	}
	return warnings
}

// IsEnabled reports whether the pool is enabled when arvm starts. A pool
// without the setting is.
func (p PoolConfig) IsEnabled() bool {
	return p.Enabled == nil || *p.Enabled
}

// Users that run jobs.
const (
	DefaultUser = "runner"
	RootUser    = "root"
)

// userPattern has the names that every distribution accepts for a user. Scripts and
// /etc/sudoers.d get them.
var userPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// resourceName matches the networks and profiles that the tools of Incus and LXD do not
// take for an option or for one of another remote.
var resourceName = regexp.MustCompile(`^[^:-][^:]*$`)

// dockerNetwork matches the names that Docker accepts for new networks. Its --network
// also has other forms, which could remove the isolation.
var dockerNetwork = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

const (
	// maxDiskMBPerSecond is the highest limit that QEMU accepts. In bytes, it is far from
	// an overflow.
	maxDiskMBPerSecond = 1_000_000_000
	// maxNetworkMbitPerSecond is below the 2^32 bytes per second at which the limit of
	// Incus starts again from 0.
	maxNetworkMbitPerSecond = 34_000
)

// InstanceConfig defines instance specifications.
type InstanceConfig struct {
	// Image to create instances from. Its format depends on the backend
	Image string `yaml:"image" toml:"image" json:"image" jsonschema:"required"`
	// Architecture, such as amd64 or arm64. Only orbstack uses it
	Arch string `yaml:"arch" toml:"arch" json:"arch"`
	// Number of CPUs. Defaults to the backend's own default
	CPUs int `yaml:"cpus" toml:"cpus" json:"cpus" jsonschema:"minimum=0"`
	// Memory in MB. Defaults to the backend's own default
	MemoryMB int `yaml:"memory_mb" toml:"memory_mb" json:"memory_mb" jsonschema:"minimum=0"`
	// Disk size in GB. Defaults to the backend's own default. docker ignores it
	DiskGB int `yaml:"disk_gb" toml:"disk_gb" json:"disk_gb" jsonschema:"minimum=0"`
	// Most data that a runner reads or writes on its disk, in MB per second. Not limited
	// by default. docker and orbstack ignore it
	DiskMBPerSecond int `yaml:"disk_mb_per_second" toml:"disk_mb_per_second" json:"disk_mb_per_second" jsonschema:"minimum=0,maximum=1000000000"`
	// Most data that a runner sends or receives, in Mbit per second. Not limited by
	// default. docker and orbstack ignore it
	NetworkMbitPerSecond int `yaml:"network_mbit_per_second" toml:"network_mbit_per_second" json:"network_mbit_per_second" jsonschema:"minimum=0,maximum=34000"`
	// Network that exists on the backend's host, instead of the default one. Only for
	// the Incus types, lxd and docker, where host and none are not allowed
	Network string `yaml:"network" toml:"network" json:"network" jsonschema:"pattern=^[^:-][^:]*$,example=runners"`
	// Profiles that replace the default profile, later ones win. They must have a root
	// disk. Only for the Incus types and lxd
	Profiles []string `yaml:"profiles" toml:"profiles" json:"profiles" jsonschema:"uniqueItems=true,pattern=^[^:-][^:]*$,example=default"`
	// Most processes and threads in the runner's container. Not limited by default. Only
	// docker uses it
	PidsLimit int `yaml:"pids_limit" toml:"pids_limit" json:"pids_limit" jsonschema:"minimum=0"`
	// Size of /dev/shm in MB. Defaults to Docker's own default. Only docker uses it
	ShmMB int `yaml:"shm_mb" toml:"shm_mb" json:"shm_mb" jsonschema:"minimum=0"`
	// Path of a cloud-init file that sets up each runner, or the base it is
	// cloned from. docker ignores it
	UserData string `yaml:"user_data" toml:"user_data" json:"user_data"`
	// Path of a script that runs as root in each runner, or in the base it is cloned
	// from, after Docker and the runner are installed. For container images and tools
	SetupScript string `yaml:"setup_script" toml:"setup_script" json:"setup_script"`
	// User that runs jobs, with sudo and access to Docker. arvm creates it if needed.
	// With root, jobs run as root
	User string `yaml:"user" toml:"user" json:"user" jsonschema:"default=runner,pattern=^[a-z_][a-z0-9_-]*$,maxLength=32,example=runner"`
	// Environment variables for all jobs, such as TZ. Not for secrets, since every
	// job can read them
	Env map[string]string `yaml:"env" toml:"env" json:"env"`
	// Path of a bash script that runs before each job, as the user that runs jobs.
	// Every job can read it. Only for GitHub
	JobStartedHook string `yaml:"job_started_hook" toml:"job_started_hook" json:"job_started_hook"`
	// Path of a bash script that runs after each job, like job_started_hook
	JobCompletedHook string `yaml:"job_completed_hook" toml:"job_completed_hook" json:"job_completed_hook"`
	// Install Docker in the instance
	Nested bool `yaml:"nested" toml:"nested" json:"nested" jsonschema:"default=false"`
	// Address of a registry mirror for Docker Hub, which Docker in the instance uses
	DockerMirror string `yaml:"docker_mirror" toml:"docker_mirror" json:"docker_mirror" jsonschema:"example=http://192.168.1.20:5000"`
}

// APIConfig contains HTTP API settings.
type APIConfig struct {
	// Address and port
	Listen string `yaml:"listen" toml:"listen" json:"listen" jsonschema:"default=127.0.0.1:8443"`
	// Names that requests without a token can use to reach the API over HTTP,
	// besides IP addresses and localhost
	AllowedHosts []string `yaml:"allowed_hosts" toml:"allowed_hosts" json:"allowed_hosts" jsonschema:"pattern=^[A-Za-z0-9_-]+(\\.[A-Za-z0-9_-]+)*$,example=runner-host"`
	// Authentication of API requests
	Auth AuthConfig `yaml:"auth" toml:"auth" json:"auth"`
	// HTTPS
	TLS TLSConfig `yaml:"tls" toml:"tls" json:"tls"`
	// The web dashboard
	Dashboard DashboardConfig `yaml:"dashboard" toml:"dashboard" json:"dashboard"`
}

// DashboardConfig contains web dashboard settings.
type DashboardConfig struct {
	// Serve the dashboard at / on the API's listener
	Enabled bool `yaml:"enabled" toml:"enabled" json:"enabled" jsonschema:"default=false"`
}

// AuthConfig contains API authentication settings.
type AuthConfig struct {
	// When requests need a token. Only required protects the API. Defaults to
	// required on a Mac, unless all backends are isolated Orbstack machines, and to
	// optional otherwise
	Mode string `yaml:"mode" toml:"mode" json:"mode" jsonschema:"enum=none,enum=optional,enum=required"`
}

// TLSConfig contains TLS settings.
type TLSConfig struct {
	// Serve HTTPS
	Enabled bool `yaml:"enabled" toml:"enabled" json:"enabled" jsonschema:"default=false"`
	// Path to the certificate, needed when TLS is enabled
	CertFile string `yaml:"cert_file" toml:"cert_file" json:"cert_file"`
	// Path to the certificate's key, needed when TLS is enabled
	KeyFile string `yaml:"key_file" toml:"key_file" json:"key_file"`
}

// DatabaseConfig contains database settings.
type DatabaseConfig struct {
	// Path of the database. Defaults to state.db in global.data_dir
	Path string `yaml:"path" toml:"path" json:"path"`
}

// LoggingConfig contains log retention settings.
type LoggingConfig struct {
	// Logs of runners
	RunnerLogs RetentionConfig `yaml:"runner_logs" toml:"runner_logs" json:"runner_logs"`
	// Completed jobs, and events such as runner failures
	JobHistory RetentionConfig `yaml:"job_history" toml:"job_history" json:"job_history"`
}

// RetentionConfig defines retention settings.
type RetentionConfig struct {
	// Days to keep them
	RetentionDays int `yaml:"retention_days" toml:"retention_days" json:"retention_days" jsonschema:"minimum=0" reload:"true"`
}

// ErrUnsupportedFormat is returned for a configuration format other than
// yaml, toml or json.
var ErrUnsupportedFormat = errors.New("unsupported config format")

// The generator writes the schema of this package's types.
//
//go:generate go run ./genschema

// Load reads and parses a configuration file. Its extension gives the format.
// If the file is in the user's config directory, data_dir defaults to the
// user's data directory.
func Load(path string) (*Config, error) { return load(path, os.O_RDONLY) }

// Reload is like Load, but refuses anything that is not a regular file. Reading a pipe
// again would wait for someone to write to it.
func Reload(path string) (*Config, error) { return load(path, os.O_RDONLY|syscall.O_NONBLOCK) }

// maxFileSize is far above the size of any configuration. A large file would take a
// lot of memory.
const maxFileSize = 1 << 20

// readFile reads a configuration file. With O_NONBLOCK in flags, it must be a regular one.
func readFile(path string, flags int) ([]byte, error) {
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if flags&syscall.O_NONBLOCK != 0 {
		if info, err := f.Stat(); err != nil {
			return nil, err
		} else if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file, so it can only be read when arvm starts", path)
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	return data, nil
}

func load(path string, flags int) (*Config, error) {
	if path == "" {
		return nil, fmt.Errorf("config path is required")
	}

	data, err := readFile(path, flags)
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

func (c *Config) setDefaults() {
	c.dataDirUsed = c.usesDataDir()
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
	if c.Global.FastRefill == nil {
		c.Global.FastRefill = new(true)
	}
	c.setProviderDefaults()
	if c.API.Listen == "" {
		c.API.Listen = "127.0.0.1:8443"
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
		if c.Pools[i].Instance.User == "" {
			c.Pools[i].Instance.User = DefaultUser
		}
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

// hostNamePattern matches a host name without a scheme, port or path.
var hostNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// validateOptions checks the options of a backend that a pool can set.
func (p PoolConfig) validateOptions(backendType types.BackendType) error {
	i := p.Instance
	if i.Network != "" && !resourceName.MatchString(i.Network) {
		return fmt.Errorf("pool %q must have an instance.network that does not start with - or contain a colon", p.Name)
	}
	if backendType == types.BackendDocker && i.Network != "" &&
		(!dockerNetwork.MatchString(i.Network) || i.Network == "host" || i.Network == "none") {
		return fmt.Errorf("pool %q must have the name of a Docker network other than host and none as instance.network", p.Name)
	}
	for n, name := range i.Profiles {
		if !resourceName.MatchString(name) {
			return fmt.Errorf("pool %q must have instance.profiles that are not empty and do not start with - or contain a colon", p.Name)
		}
		// Incus and LXD refuse to create an instance with it
		if slices.Contains(i.Profiles[:n], name) {
			return fmt.Errorf("pool %q must not have a profile twice in instance.profiles", p.Name)
		}
	}
	if i.DiskMBPerSecond < 0 {
		return fmt.Errorf("pool %q instance.disk_mb_per_second must not be negative", p.Name)
	}
	if i.DiskMBPerSecond > maxDiskMBPerSecond {
		return fmt.Errorf("pool %q instance.disk_mb_per_second must be at most %d", p.Name, maxDiskMBPerSecond)
	}
	if i.NetworkMbitPerSecond < 0 {
		return fmt.Errorf("pool %q instance.network_mbit_per_second must not be negative", p.Name)
	}
	if i.NetworkMbitPerSecond > maxNetworkMbitPerSecond {
		return fmt.Errorf("pool %q instance.network_mbit_per_second must be at most %d, since Incus would apply a much lower limit for higher values", p.Name, maxNetworkMbitPerSecond)
	}
	if i.PidsLimit < 0 {
		return fmt.Errorf("pool %q instance.pids_limit must not be negative", p.Name)
	}
	if i.ShmMB < 0 {
		return fmt.Errorf("pool %q instance.shm_mb must not be negative", p.Name)
	}
	return nil
}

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
		return errors.New("global.runner_version must look like 2.339.1")
	}
	if _, err := ParseCachedActions(c.Global.CachedActions); err != nil {
		return err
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
			return fmt.Errorf("duplicate backend name: %q", b.Name)
		}
		backendTypes[b.Name] = b.Type
		if b.Type == "" {
			return fmt.Errorf("backend type is required for %q", b.Name)
		}
		// The tools would take these for options
		if strings.HasPrefix(b.Remote, "-") || strings.HasPrefix(b.Project, "-") {
			return fmt.Errorf("backend %q must not have a remote or project that starts with -", b.Name)
		}
		if types.BackendType(b.Type) == types.BackendFirecracker && b.Settings["kernel"] == "" {
			return fmt.Errorf("backend %q must have settings.kernel, since its type is firecracker", b.Name)
		}
		if _, err := b.Clone.MaxAge(); err != nil {
			return fmt.Errorf("backend %q has an invalid clone.base_max_age: %w", b.Name, err)
		}
		if b.Clone.Enabled && types.BackendType(b.Type) != types.BackendOrbstack {
			return fmt.Errorf("backend %q cannot set clone.enabled, since its type is %s and only orbstack supports it", b.Name, b.Type)
		}
		if b.MinFreeDiskGB < 0 || b.MinFreeDiskGB > maxMinFreeDiskGB {
			return fmt.Errorf("backend %q must have a min_free_disk_gb from 0 to %d", b.Name, maxMinFreeDiskGB)
		}
		if b.MinFreeDiskGB > 0 && types.BackendType(b.Type) != types.BackendOrbstack {
			return fmt.Errorf("backend %q cannot set min_free_disk_gb, since its type is %s and only orbstack supports it", b.Name, b.Type)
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
			return fmt.Errorf("duplicate pool name: %q", p.Name)
		}
		poolNames[p.Name] = true
		if p.Backend == "" {
			return fmt.Errorf("pool backend is required for %q", p.Name)
		}
		backendType, ok := backendTypes[p.Backend]
		if !ok {
			return fmt.Errorf("pool %q references unknown backend: %q", p.Name, p.Backend)
		}
		if err := naming.CheckPoolName(types.BackendType(backendType), p.Name); err != nil {
			return fmt.Errorf("pool %q cannot use backend %q: %w", p.Name, p.Backend, err)
		}
		if len(p.Labels) == 0 {
			return fmt.Errorf("pool %q must have at least one label", p.Name)
		}
		if p.Instance.Image == "" {
			return fmt.Errorf("pool %q must have an instance.image", p.Name)
		}
		if u := p.Instance.User; u != "" && !userPattern.MatchString(u) {
			return fmt.Errorf("pool %q must have an instance.user of at most 32 lowercase letters, digits, _ and -, which starts with a letter or _", p.Name)
		}
		if err := validateDockerMirror(p.Instance.DockerMirror); err != nil {
			return fmt.Errorf("pool %q %w", p.Name, err)
		}
		if err := p.validateOptions(types.BackendType(backendType)); err != nil {
			return err
		}
		if err := c.validatePoolProvider(p); err != nil {
			return err
		}
		if err := p.validateEnv(); err != nil {
			return err
		}
		if p.MinRunners < 0 || p.MinRunners > p.MaxRunners {
			return fmt.Errorf("pool %q min_runners must be between 0 and max_runners", p.Name)
		}
		if _, err := p.JobTimeLimit(); err != nil {
			return fmt.Errorf("pool %q has an invalid max_job_time: %w", p.Name, err)
		}
		if _, err := p.KeepFailedTime(); err != nil {
			return fmt.Errorf("pool %q has an invalid keep_failed: %w", p.Name, err)
		}
		// This also refuses values that are no numbers
		if price := p.PricePerMinute; price != nil && !(*price >= 0 && *price <= maxPrice) {
			return fmt.Errorf("pool %q price_per_minute must be a number from 0 to %d", p.Name, maxPrice)
		}
	}

	// It is empty if it is not set, since the default depends on the machine
	if c.API.Auth.Mode != "" && c.API.Auth.Mode != "none" && c.API.Auth.Mode != "optional" && c.API.Auth.Mode != "required" {
		return fmt.Errorf("api.auth.mode must be 'none', 'optional', or 'required'")
	}
	for _, name := range c.API.AllowedHosts {
		if !hostNamePattern.MatchString(name) {
			return fmt.Errorf("api.allowed_hosts must have host names without a scheme, port, path or *, got %q", name)
		}
	}

	if c.Logging.RunnerLogs.RetentionDays < 0 {
		return fmt.Errorf("logging.runner_logs.retention_days must not be negative")
	}
	if c.Logging.JobHistory.RetentionDays < 0 {
		return fmt.Errorf("logging.job_history.retention_days must not be negative")
	}
	if _, err := c.Notifications.parse(); err != nil {
		return err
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

package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoad_YAML(t *testing.T) {
	content := `
global:
  log_level: debug
  data_dir: /tmp/arvm
  max_concurrent_runners: 25

github:
  app_id: 12345
  installation_id: 67890
  private_key: "test-key"
  scope:
    type: organization
    name: test-org

backends:
  - name: test-backend
    type: orbstack

pools:
  - name: test-pool
    backend: test-backend
    labels:
      - self-hosted
      - linux
    instance:
      image: ubuntu:22.04
      cpus: 4
      memory_mb: 8192
    max_runners: 5
    ephemeral: true

api:
  listen: "127.0.0.1:8080"
  auth:
    mode: none

database:
  path: /tmp/arvm/test.db
`

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Failed to load config: %v", err)
	}

	if cfg.Global.LogLevel != "debug" {
		t.Errorf("Expected log_level=debug, got %s", cfg.Global.LogLevel)
	}
	if cfg.Global.MaxConcurrentRunners != 25 {
		t.Errorf("Expected max_concurrent_runners=25, got %d", cfg.Global.MaxConcurrentRunners)
	}
	if cfg.GitHub.AppID != 12345 {
		t.Errorf("Expected app_id=12345, got %d", cfg.GitHub.AppID)
	}
	if len(cfg.Backends) != 1 {
		t.Errorf("Expected 1 backend, got %d", len(cfg.Backends))
	}
	if len(cfg.Pools) != 1 {
		t.Errorf("Expected 1 pool, got %d", len(cfg.Pools))
	}
	if !cfg.Pools[0].IsEnabled() {
		t.Error("Expected pool to be enabled by default")
	}
}

func TestLoad_TOML(t *testing.T) {
	content := `
[global]
log_level = "info"
data_dir = "/tmp/arvm"
max_concurrent_runners = 10

[github]
app_id = 123
installation_id = 456
private_key = "test"

[github.scope]
type = "repository"
name = "owner/repo"

[[backends]]
name = "backend1"
type = "incus-vm"

[[pools]]
name = "pool1"
backend = "backend1"
labels = ["self-hosted"]

[pools.instance]
image = "ubuntu:22.04"

[api]
listen = "0.0.0.0:8443"

[api.auth]
mode = "required"
`

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Failed to load config: %v", err)
	}

	if cfg.GitHub.Scope.Type != "repository" {
		t.Errorf("Expected scope type=repository, got %s", cfg.GitHub.Scope.Type)
	}
}

func TestLoad_JSON(t *testing.T) {
	content := `{
	"global": {
		"log_level": "warn",
		"data_dir": "/var/lib/arvm"
	},
	"github": {
		"app_id": 111,
		"installation_id": 222,
		"private_key": "key",
		"scope": {
			"type": "organization",
			"name": "myorg"
		}
	},
	"backends": [
		{"name": "b1", "type": "lxd"}
	],
	"pools": [
		{"name": "p1", "backend": "b1", "labels": ["test"]}
	]
}`

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Failed to load config: %v", err)
	}

	if cfg.Global.LogLevel != "warn" {
		t.Errorf("Expected log_level=warn, got %s", cfg.Global.LogLevel)
	}
}

func TestLoad_InvalidPath(t *testing.T) {
	_, err := Load("/nonexistent/path/config.yaml")
	if err == nil {
		t.Error("Expected error for nonexistent file")
	}
}

func TestLoad_EmptyPath(t *testing.T) {
	_, err := Load("")
	if err == nil {
		t.Error("Expected error for empty path")
	}
}

func TestLoad_UnsupportedFormat(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.xml")
	if err := os.WriteFile(cfgPath, []byte("<config/>"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := Load(cfgPath)
	if err == nil {
		t.Error("Expected error for unsupported format")
	}
}

func TestLoad_InvalidYAML(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("invalid: yaml: content:"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := Load(cfgPath)
	if err == nil {
		t.Error("Expected error for invalid YAML")
	}
}

func TestValidate_Valid(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope: ScopeConfig{
				Type: "organization",
				Name: "test-org",
			},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Name: "p1", Backend: "b1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
		API: APIConfig{
			Auth: AuthConfig{Mode: "none"},
		},
	}

	if err := cfg.Validate(); err != nil {
		t.Errorf("Expected valid config, got error: %v", err)
	}
}

func TestValidate_NegativeLimits(t *testing.T) {
	base := func() *Config {
		return &Config{
			GitHub: GitHubConfig{
				AppID:          123,
				InstallationID: 456,
				PrivateKey:     "test",
				Scope:          ScopeConfig{Type: "organization", Name: "test-org"},
			},
			Backends: []BackendConfig{{Name: "b1", Type: "orbstack"}},
			Pools:    []PoolConfig{{Name: "p1", Backend: "b1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}}},
			API:      APIConfig{Auth: AuthConfig{Mode: "none"}},
		}
	}

	cfg := base()
	cfg.Global.MaxConcurrentRunners = -1
	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for negative max_concurrent_runners")
	}

	cfg = base()
	cfg.Global.DispatchConcurrency = -1
	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for negative dispatch_concurrency")
	}

	cfg = base()
	cfg.Logging.RunnerLogs.RetentionDays = -1
	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for negative runner_logs.retention_days")
	}

	cfg = base()
	cfg.Logging.JobHistory.RetentionDays = -1
	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for negative job_history.retention_days")
	}
}

func TestValidate_MissingAppID(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			InstallationID: 456,
			PrivateKey:     "test",
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for missing app_id")
	}
}

func TestValidate_MissingPrivateKey(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for missing private key")
	}
}

func TestValidate_InvalidScopeType(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope: ScopeConfig{
				Type: "invalid",
				Name: "test",
			},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for invalid scope type")
	}
}

func TestValidate_NoBackends(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for no backends")
	}
}

func TestValidate_DuplicateBackendName(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "same", Type: "orbstack"},
			{Name: "same", Type: "lxd"},
		},
		Pools: []PoolConfig{
			{Name: "p1", Backend: "same", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for duplicate backend name")
	}
}

func TestValidate_PoolReferencesUnknownBackend(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Name: "p1", Backend: "unknown", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for unknown backend reference")
	}
}

func TestValidate_InvalidAuthMode(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Name: "p1", Backend: "b1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
		API: APIConfig{
			Auth: AuthConfig{Mode: "invalid"},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for invalid auth mode")
	}
}

func TestValidate_AllowedHosts(t *testing.T) {
	content := func(hosts string) string {
		return strings.Replace(parseSample, "api:\n", "api:\n  allowed_hosts: "+hosts+"\n", 1)
	}
	if content("[]") == parseSample {
		t.Fatal("Expected the sample to have an api section")
	}
	for _, hosts := range []string{"", "[]", "[runner-host]", "[Runner_1.example.com, a, 192.0.2.1]"} {
		if err := mustParse(t, content(hosts), "yaml").Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", hosts, err)
		}
		if !matchesSchema(t, content(hosts)) {
			t.Errorf("%s: expected a match with the schema", hosts)
		}
	}
	for _, name := range []string{"http://a", "a:80", "a/b", "*", "*.a", "", "a b", "a.", "[::1]"} {
		data, err := json.Marshal([]string{"runner-host", name})
		if err != nil {
			t.Fatal(err)
		}
		hosts := string(data)
		if _, err := Parse([]byte(content(hosts)), "yaml"); err == nil || !strings.Contains(err.Error(), "api.allowed_hosts[1]") {
			t.Errorf("%s: expected an error that names the setting, got %v", hosts, err)
		}
		cfg := mustParse(t, parseSample, "yaml")
		cfg.API.AllowedHosts = []string{"runner-host", name}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "api.allowed_hosts") {
			t.Errorf("%s: expected an error of Validate that names the setting, got %v", hosts, err)
		}
	}
}

func TestGetBackend(t *testing.T) {
	cfg := &Config{
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
			{Name: "b2", Type: "lxd"},
		},
	}

	b := cfg.GetBackend("b1")
	if b == nil || b.Name != "b1" {
		t.Error("Expected to find backend b1")
	}

	b = cfg.GetBackend("nonexistent")
	if b != nil {
		t.Error("Expected nil for nonexistent backend")
	}
}

func TestGetPool(t *testing.T) {
	cfg := &Config{
		Pools: []PoolConfig{
			{Name: "p1", Backend: "b1"},
			{Name: "p2", Backend: "b2"},
		},
	}

	p := cfg.GetPool("p2")
	if p == nil || p.Name != "p2" {
		t.Error("Expected to find pool p2")
	}

	p = cfg.GetPool("nonexistent")
	if p != nil {
		t.Error("Expected nil for nonexistent pool")
	}
}

func TestSetDefaults(t *testing.T) {
	cfg := &Config{}
	cfg.setDefaults()

	if cfg.Global.LogLevel != "info" {
		t.Errorf("Expected default log_level=info, got %s", cfg.Global.LogLevel)
	}
	if cfg.Global.MaxConcurrentRunners != 50 {
		t.Errorf("Expected default max_concurrent_runners=50, got %d", cfg.Global.MaxConcurrentRunners)
	}
	if cfg.Global.DispatchConcurrency != 50 {
		t.Errorf("Expected default dispatch_concurrency=50, got %d", cfg.Global.DispatchConcurrency)
	}
	if cfg.Global.JobLogDetails {
		t.Error("Expected job_log_details to be off by default")
	}
	if cfg.Global.FastRefill == nil || !cfg.Global.RefillsFast() {
		t.Error("Expected fast_refill to be on by default")
	}
	if cfg.API.Listen != "127.0.0.1:8443" {
		t.Errorf("Expected default listen=127.0.0.1:8443, got %s", cfg.API.Listen)
	}
	if cfg.API.Auth.Mode != "" { // Depends on the machine
		t.Errorf("Expected no default for auth.mode, got %s", cfg.API.Auth.Mode)
	}
	if cfg.Logging.RunnerLogs.RetentionDays != 7 {
		t.Errorf("Expected default runner log retention=7, got %d", cfg.Logging.RunnerLogs.RetentionDays)
	}
}

func TestSetDefaults_FirecrackerDataDir(t *testing.T) {
	cfg := &Config{
		Global: GlobalConfig{DataDir: "/d"},
		Backends: []BackendConfig{
			{Name: "fc", Type: "firecracker"},
			{Name: "fc-custom", Type: "firecracker", Settings: map[string]string{"data_dir": "/x"}},
			{Name: "docker", Type: "docker"},
		},
	}
	cfg.setDefaults()

	if got := cfg.Backends[0].Settings["data_dir"]; got != "/d/firecracker" {
		t.Errorf("Expected data_dir=/d/firecracker, got %s", got)
	}
	if got := cfg.Backends[1].Settings["data_dir"]; got != "/x" {
		t.Errorf("Expected data_dir=/x, got %s", got)
	}
	if cfg.Backends[2].Settings != nil {
		t.Errorf("Expected docker settings untouched, got %v", cfg.Backends[2].Settings)
	}
}

func TestLoad_InvalidTOML(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("invalid toml [[["), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := Load(cfgPath)
	if err == nil {
		t.Error("Expected error for invalid TOML")
	}
}

func TestLoad_InvalidJSON(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte("{invalid json}"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := Load(cfgPath)
	if err == nil {
		t.Error("Expected error for invalid JSON")
	}
}

func TestValidate_MissingInstallationID(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:      123,
			PrivateKey: "test",
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for missing installation_id")
	}
}

func TestValidate_MissingScopeType(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope: ScopeConfig{
				Name: "test",
			},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for missing scope type")
	}
}

func TestValidate_MissingScopeName(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope: ScopeConfig{
				Type: "organization",
			},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for missing scope name")
	}
}

func TestValidate_BackendWithoutName(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Type: "orbstack"},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for backend without name")
	}
}

func TestValidate_BackendWithoutType(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1"},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for backend without type")
	}
}

func TestValidate_NoPools(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for no pools")
	}
}

func TestValidate_PoolWithoutName(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Backend: "b1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for pool without name")
	}
}

func TestValidate_DuplicatePoolName(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Name: "same", Backend: "b1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
			{Name: "same", Backend: "b1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for duplicate pool name")
	}
}

func TestValidate_PoolWithoutBackend(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Name: "p1", Labels: []string{"test"}, Instance: InstanceConfig{Image: "i"}},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for pool without backend")
	}
}

func TestValidate_PoolWithoutLabels(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{
			AppID:          123,
			InstallationID: 456,
			PrivateKey:     "test",
			Scope:          ScopeConfig{Type: "organization", Name: "org"},
		},
		Backends: []BackendConfig{
			{Name: "b1", Type: "orbstack"},
		},
		Pools: []PoolConfig{
			{Name: "p1", Backend: "b1"},
		},
	}

	if err := cfg.Validate(); err == nil {
		t.Error("Expected error for pool without labels")
	}
}

func TestLoad_YML_Extension(t *testing.T) {
	content := `
github:
  app_id: 123
  installation_id: 456
  private_key: "test"
  scope:
    type: organization
    name: test
backends:
  - name: b1
    type: orbstack
pools:
  - name: p1
    backend: b1
    labels: [test]
`
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yml")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Failed to load .yml config: %v", err)
	}
	if cfg.GitHub.AppID != 123 {
		t.Error("Expected app_id=123")
	}
}

// TestMain keeps the tests away from the configuration of the developer.
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	home, err := os.MkdirTemp("", "arvm-home")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	// An empty variable counts as unset.
	for name, value := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": "", "XDG_DATA_HOME": ""} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	return m.Run()
}

func TestValidateRunnerOptions(t *testing.T) {
	base := func() *Config {
		c := &Config{
			GitHub:   GitHubConfig{AppID: 1, InstallationID: 1, PrivateKey: "k", Scope: ScopeConfig{Type: "organization", Name: "o"}},
			Backends: []BackendConfig{{Name: "b", Type: "docker"}},
			Pools:    []PoolConfig{{Name: "p", Backend: "b", Labels: []string{"linux"}, Instance: InstanceConfig{Image: "i"}, MinRunners: 2}},
		}
		c.setDefaults()
		return c
	}

	c := base()
	c.Global.RunnerVersion = "2.339.1"
	if err := c.Validate(); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if c.GitHub.ScaleSetPrefix != "arvm" {
		t.Errorf("Expected the default prefix arvm, got %q", c.GitHub.ScaleSetPrefix)
	}

	c.Global.RunnerVersion = "2.339.1; reboot"
	if err := c.Validate(); err == nil {
		t.Error("Expected an error for an invalid runner version")
	}

	c = base()
	c.Pools[0].MinRunners = 11
	if err := c.Validate(); err == nil {
		t.Error("Expected an error for min_runners above max_runners")
	}
}

func TestValidate_PoolName(t *testing.T) {
	base := func(backendType, pool string) *Config {
		c := &Config{
			GitHub:   GitHubConfig{AppID: 1, InstallationID: 1, PrivateKey: "k", Scope: ScopeConfig{Type: "organization", Name: "o"}},
			Backends: []BackendConfig{{Name: "b", Type: backendType, Settings: map[string]string{"kernel": "/vmlinux"}}},
			Pools:    []PoolConfig{{Name: pool, Backend: "b", Labels: []string{"linux"}, Instance: InstanceConfig{Image: "i"}}},
		}
		c.setDefaults()
		return c
	}

	for _, backendType := range []string{"incus-vm", "incus-container", "lxd", "docker", "orbstack", "firecracker"} {
		if err := base(backendType, "linux-arm64").Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", backendType, err)
		}
		err := base(backendType, "team/linux").Validate()
		if err == nil || !strings.Contains(err.Error(), `pool "team/linux" cannot use backend "b"`) {
			t.Errorf("%s: expected an error naming the pool and backend, got %v", backendType, err)
		}
	}

	err := base("firecracker", "Linux").Validate()
	if err == nil || !strings.Contains(err.Error(), "firecracker pool names may contain only lowercase letters, digits and hyphens") {
		t.Errorf("Expected the firecracker rule in the error, got %v", err)
	}
	if err := base("docker", "Linux_arm").Validate(); err != nil {
		t.Errorf("Unexpected error for a docker pool name with an underscore: %v", err)
	}
}

// parseSample passes Validate once parsed.
const parseSample = `
github:
  app_id: 1
  installation_id: 2
  private_key: key
  scope:
    type: organization
    name: my-org
backends:
  - name: docker
    type: docker
pools:
  - name: linux
    backend: docker
    labels: [self-hosted]
    instance: {image: ubuntu}
api:
  auth:
    mode: required
`

func TestParse(t *testing.T) {
	cfg, err := Parse([]byte(parseSample), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Expected the sample to be valid, got %v", err)
	}
}

// Validate depends on the defaults that Parse sets.
func TestParse_SetsDefaults(t *testing.T) {
	cfg, err := Parse([]byte(strings.Replace(parseSample, "    mode: required\n", "", 1)), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Expected the sample without api.auth.mode to be valid, got %v", err)
	}
}

func TestParse_MissingAppID(t *testing.T) {
	cfg, err := Parse([]byte(strings.Replace(parseSample, "  app_id: 1\n", "", 1)), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err == nil || err.Error() != "github.app_id is required" {
		t.Errorf("Expected the app_id error, got %v", err)
	}
}

func TestParse_InvalidTOML(t *testing.T) {
	if _, err := Parse([]byte("[github\napp_id = 1"), "toml"); err == nil || !strings.Contains(err.Error(), "failed to parse TOML config") {
		t.Errorf("Expected a TOML error, got %v", err)
	}
}

func TestParse_UnsupportedFormat(t *testing.T) {
	_, err := Parse([]byte("<config/>"), "xml")
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("Expected ErrUnsupportedFormat, got %v", err)
	}
}

func TestLoad_Extensions(t *testing.T) {
	json := `{"github": {"app_id": 1}}`
	for name, content := range map[string]string{
		"config.yaml": "github:\n  app_id: 1\n",
		"config.yml":  "github:\n  app_id: 1\n",
		"config.toml": "[github]\napp_id = 1\n",
		"config.json": json,
		"config.YAML": "github:\n  app_id: 1\n",
	} {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil || cfg.GitHub.AppID != 1 {
			t.Errorf("%s: expected app_id 1, got %v, %v", name, cfg, err)
		}
	}
	for _, name := range []string{"config.xml", "config"} {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(json), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("%s: expected ErrUnsupportedFormat, got %v", name, err)
		}
	}
}

func TestCloneConfig(t *testing.T) {
	parse := func(backendType, clone string) (*Config, error) {
		t.Helper()
		cfg, err := Parse([]byte(`
github: {app_id: 1, installation_id: 2, private_key: key, scope: {type: organization, name: o}}
backends: [{name: b1, type: `+backendType+`, clone: `+clone+`}]
pools: [{name: p1, backend: b1, labels: [linux], instance: {image: i}}]
`), "yaml")
		if err != nil {
			t.Fatal(err)
		}
		return cfg, cfg.Validate()
	}

	for _, tt := range []struct {
		clone string
		age   time.Duration
	}{
		{"{}", 7 * 24 * time.Hour},
		{"{enabled: true}", 7 * 24 * time.Hour},
		{"{enabled: true, base_max_age: 1d12h}", 36 * time.Hour},
		{"{enabled: false, base_max_age: 24h}", 24 * time.Hour},
	} {
		cfg, err := parse("orbstack", tt.clone)
		if err != nil {
			t.Errorf("Unexpected error for %s: %v", tt.clone, err)
			continue
		}
		if age, err := cfg.Backends[0].Clone.MaxAge(); err != nil || age != tt.age {
			t.Errorf("Expected %s for %s, got %s and %v", tt.age, tt.clone, age, err)
		}
	}

	for _, enabled := range []string{"true", "false"} {
		for _, age := range []string{"0s", "-1d", "soon"} {
			clone := "{enabled: " + enabled + ", base_max_age: " + age + "}"
			if _, err := parse("orbstack", clone); err == nil || !strings.Contains(err.Error(), "clone.base_max_age") {
				t.Errorf("Expected an error that names the setting for %s, got %v", clone, err)
			}
		}
	}
	if _, err := parse("incus-vm", "{enabled: true}"); err == nil || !strings.Contains(err.Error(), "clone.enabled") {
		t.Errorf("Expected an error that names the setting, got %v", err)
	}
	if _, err := parse("incus-vm", "{base_max_age: 24h}"); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestMinFreeDiskGB(t *testing.T) {
	validate := func(backendType, value string) error {
		t.Helper()
		settings := "{}"
		if backendType == "firecracker" {
			settings = "{kernel: k}"
		}
		cfg, err := Parse([]byte(`
github: {app_id: 1, installation_id: 2, private_key: key, scope: {type: organization, name: o}}
backends: [{name: b1, type: `+backendType+`, settings: `+settings+`, min_free_disk_gb: `+value+`}]
pools: [{name: p1, backend: b1, labels: [linux], instance: {image: i}}]
`), "yaml")
		if err != nil {
			return err
		}
		return cfg.Validate()
	}

	for _, tt := range []struct {
		backendType, value, err string
	}{
		{"orbstack", "40", ""},
		{"orbstack", "0", ""},
		{"orbstack", "1048576", ""},
		{"docker", "0", ""},
		{"firecracker", "0", ""},
		{"orbstack", "-1", "backends[0].min_free_disk_gb: must not be negative"},
		{"orbstack", "1048577", `backend "b1" must have a min_free_disk_gb from 0 to 1048576`},
		{"docker", "10", `backend "b1" cannot set min_free_disk_gb, since its type is docker and only orbstack supports it`},
		{"incus-vm", "1", `backend "b1" cannot set min_free_disk_gb, since its type is incus-vm and only orbstack supports it`},
	} {
		err := validate(tt.backendType, tt.value)
		if tt.err == "" && err != nil {
			t.Errorf("%s with %s: unexpected error: %v", tt.backendType, tt.value, err)
		}
		if tt.err != "" && (err == nil || err.Error() != tt.err) {
			t.Errorf("%s with %s: expected %q, got %v", tt.backendType, tt.value, tt.err, err)
		}
	}

	// The schema keeps such values out of files, but not out of a configuration that a
	// program makes
	for _, value := range []int{-1, 1048577} {
		cfg := &Config{
			GitHub:   GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: "key", Scope: ScopeConfig{Type: "organization", Name: "o"}},
			Backends: []BackendConfig{{Name: "b1", Type: "orbstack", MinFreeDiskGB: value}},
			Pools:    []PoolConfig{{Name: "p1", Backend: "b1", Labels: []string{"linux"}, Instance: InstanceConfig{Image: "i"}}},
		}
		want := `backend "b1" must have a min_free_disk_gb from 0 to 1048576`
		if err := cfg.Validate(); err == nil || err.Error() != want {
			t.Errorf("%d: expected %q, got %v", value, want, err)
		}
	}
}

// Such a value would be an option for the backend's tool.
func TestValidate_RemoteLikeOption(t *testing.T) {
	for _, setting := range []string{"remote: --force-local", "project: -v", "remote: pi1", "project: a-b"} {
		cfg, err := Parse([]byte("backends:\n  - {name: b1, type: incus-vm, "+setting+"}\n"), "yaml")
		if err != nil {
			t.Fatal(err)
		}
		cfg.GitHub = GitHubConfig{AppID: 1, InstallationID: 1, PrivateKey: "key", Scope: ScopeConfig{Type: "organization", Name: "o"}}
		cfg.Pools = []PoolConfig{{Name: "p", Backend: "b1", Labels: []string{"l"}, Instance: InstanceConfig{Image: "i"}, Ephemeral: true}}
		err = cfg.Validate()
		if refused := strings.Contains(setting, ": -"); (err != nil) != refused || (err != nil && !strings.Contains(err.Error(), `backend "b1"`)) {
			t.Errorf("%s: expected an error with the backend's name: %v, got %v", setting, refused, err)
		}
	}
}

func TestFastRefill(t *testing.T) {
	for text, want := range map[string]bool{"": true, "fast_refill: true": true, "fast_refill: false": false} {
		cfg, err := Parse([]byte("global: {"+text+"}"), "yaml")
		if err != nil || cfg.Global.RefillsFast() != want {
			t.Errorf("Expected %v for %q, got %+v, %v", want, text, cfg, err)
		}
	}
}

func TestValidate_InstanceOptions(t *testing.T) {
	for _, tt := range []struct {
		backend  string
		instance InstanceConfig
		want     string // Part of the error, or empty if it is valid
	}{
		{"docker", InstanceConfig{Network: "runners", PidsLimit: 4096, ShmMB: 1024}, ""},
		{"docker", InstanceConfig{Network: "a_b.c-1"}, ""},
		{"docker", InstanceConfig{Network: "host"}, "instance.network"},
		{"docker", InstanceConfig{Network: "none"}, "instance.network"},
		{"docker", InstanceConfig{Network: "container:x"}, "instance.network"},
		{"docker", InstanceConfig{Network: "name=host"}, "instance.network"},
		{"docker", InstanceConfig{Network: "name=none,alias=x"}, "instance.network"},
		{"docker", InstanceConfig{Network: "runners\n"}, "instance.network"},
		{"docker", InstanceConfig{Network: "-x"}, "instance.network"},
		{"docker", InstanceConfig{Network: "_x"}, "instance.network"},
		{"incus-vm", InstanceConfig{Network: "host"}, ""},
		{"lxd", InstanceConfig{Network: "_x", Profiles: []string{"default", "a,b", "a=b", "a b"}}, ""},
		{"incus-container", InstanceConfig{Profiles: []string{}}, ""},
		{"incus-container", InstanceConfig{Network: "-x"}, "instance.network"},
		{"incus-container", InstanceConfig{Network: "a:b"}, "instance.network"},
		{"incus-container", InstanceConfig{Profiles: []string{"default", "-x"}}, "instance.profiles"},
		{"incus-container", InstanceConfig{Profiles: []string{"a:b"}}, "instance.profiles"},
		{"incus-container", InstanceConfig{Profiles: []string{""}}, "instance.profiles"},
		{"incus-container", InstanceConfig{Profiles: []string{"default", "gpu", "default"}}, "a profile twice in instance.profiles"},
		{"docker", InstanceConfig{PidsLimit: -1}, "instance.pids_limit"},
		{"lxd", InstanceConfig{DiskMBPerSecond: 200, NetworkMbitPerSecond: 100}, ""},
		{"lxd", InstanceConfig{DiskMBPerSecond: 1_000_000_000, NetworkMbitPerSecond: 34_000}, ""},
		{"lxd", InstanceConfig{DiskMBPerSecond: -1}, "instance.disk_mb_per_second must not be negative"},
		{"lxd", InstanceConfig{DiskMBPerSecond: 1_000_000_001}, "instance.disk_mb_per_second must be at most 1000000000"},
		{"lxd", InstanceConfig{NetworkMbitPerSecond: -1}, "instance.network_mbit_per_second must not be negative"},
		{"lxd", InstanceConfig{NetworkMbitPerSecond: 34_001}, "instance.network_mbit_per_second must be at most 34000, since Incus"},
		{"docker", InstanceConfig{ShmMB: -1}, "instance.shm_mb"},
	} {
		tt.instance.Image = "i"
		cfg := &Config{
			GitHub:   GitHubConfig{AppID: 1, InstallationID: 1, PrivateKey: "k", Scope: ScopeConfig{Type: "organization", Name: "o"}},
			Backends: []BackendConfig{{Name: "b", Type: tt.backend}},
			Pools:    []PoolConfig{{Name: "p", Backend: "b", Labels: []string{"linux"}, Instance: tt.instance}},
		}
		cfg.setDefaults()
		err := cfg.Validate()
		if tt.want == "" && err != nil {
			t.Errorf("%s, %+v: unexpected error: %v", tt.backend, tt.instance, err)
		}
		if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), `pool "p"`)) {
			t.Errorf("%s, %+v: expected an error about %s, got %v", tt.backend, tt.instance, tt.want, err)
		}
	}
}

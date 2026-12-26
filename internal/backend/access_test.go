package backend

import (
	"slices"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

func TestResolveAuthMode(t *testing.T) {
	docker := config.BackendConfig{Name: "d", Type: "docker"}
	remote := config.BackendConfig{Name: "r", Type: "docker", Remote: "ssh://pi@pi1"}
	orbstack := func(settings map[string]string) config.BackendConfig {
		return config.BackendConfig{Name: "o", Type: "orbstack", Settings: settings}
	}
	isolated := orbstack(nil)
	openNetwork := orbstack(map[string]string{"isolate_network": "false"})
	notIsolated := orbstack(map[string]string{"isolated": "false"})
	incus := config.BackendConfig{Name: "i", Type: "incus-vm", Remote: "pi1"}
	for _, tt := range []struct {
		name     string
		goos     string
		mode     string // Of the configuration
		backends []config.BackendConfig
		want     string
		open     []string
	}{
		{"docker", "darwin", "", []config.BackendConfig{docker}, "required", []string{"d"}},
		{"docker on another machine", "darwin", "", []config.BackendConfig{remote}, "optional", nil},
		{"orbstack", "darwin", "", []config.BackendConfig{isolated}, "optional", nil},
		{"orbstack without network isolation", "darwin", "", []config.BackendConfig{openNetwork}, "required", []string{"o"}},
		{"orbstack without isolation", "darwin", "", []config.BackendConfig{notIsolated}, "required", []string{"o"}},
		{"several", "darwin", "", []config.BackendConfig{incus, docker, remote, openNetwork}, "required", []string{"d", "o"}},
		{"incus", "darwin", "", []config.BackendConfig{incus}, "optional", nil},
		{"none", "darwin", "none", []config.BackendConfig{docker}, "none", []string{"d"}},
		{"optional", "darwin", "optional", []config.BackendConfig{docker}, "optional", []string{"d"}},
		{"required", "darwin", "required", []config.BackendConfig{docker}, "required", []string{"d"}},
		{"linux", "linux", "", []config.BackendConfig{docker, openNetwork, notIsolated}, "optional", nil},
	} {
		cfg := &config.Config{Backends: tt.backends}
		cfg.API.Auth.Mode = tt.mode
		got := ResolveAuthMode(cfg, Machine{GOOS: tt.goos, Hostname: "mac"})
		if got.Mode != tt.want || got.Default != (tt.mode == "") || !slices.Equal(got.Open, tt.open) {
			t.Errorf("%s: expected %s and %v, got %+v", tt.name, tt.want, tt.open, got)
		}
		if cfg.API.Auth.Mode != tt.mode {
			t.Errorf("%s: expected the configuration to be unchanged, got %q", tt.name, cfg.API.Auth.Mode)
		}
	}
}

func TestThisMachine(t *testing.T) {
	if m := ThisMachine(); m.GOOS == "" || m.Hostname == "" || len(m.Addrs) == 0 {
		t.Errorf("Expected a name and addresses, got %+v", m)
	}
}

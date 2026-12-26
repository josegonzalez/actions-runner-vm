package backend

import (
	"slices"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

func TestResolveAuthMode(t *testing.T) {
	isolated := config.BackendConfig{Name: "isolated", Type: "orbstack"}
	open := []config.BackendConfig{
		{Name: "docker", Type: "docker"},
		{Name: "docker-ssh", Type: "docker", Remote: "ssh://pi@pi1"},
		{Name: "docker-tcp", Type: "docker", Remote: "tcp://192.0.2.1:2375"},
		{Name: "docker-invalid", Type: "docker", Remote: "tcp://a..:2375"},
		{Name: "incus-vm", Type: "incus-vm"},
		{Name: "incus-vm-remote", Type: "incus-vm", Remote: "pi1"},
		{Name: "incus-container", Type: "incus-container"},
		{Name: "incus-container-remote", Type: "incus-container", Remote: "pi1"},
		{Name: "lxd", Type: "lxd"},
		{Name: "lxd-remote", Type: "lxd", Remote: "pi1"},
		{Name: "open-network", Type: "orbstack", Settings: map[string]string{"isolate_network": "false"}},
		{Name: "not-isolated", Type: "orbstack", Settings: map[string]string{"isolated": "false"}},
	}
	check := func(name, goos, mode, want string, wantOpen []string, backends ...config.BackendConfig) {
		t.Helper()
		cfg := &config.Config{Backends: backends}
		cfg.API.Auth.Mode = mode
		got := ResolveAuthMode(cfg, goos)
		if got.Mode != want || got.Default != (mode == "") || !slices.Equal(got.Open, wantOpen) {
			t.Errorf("%s on %s with %q: expected %s and %v, got %+v", name, goos, mode, want, wantOpen, got)
		}
		if cfg.API.Auth.Mode != mode {
			t.Errorf("%s: expected the configuration to be unchanged, got %q", name, cfg.API.Auth.Mode)
		}
	}
	for _, b := range open {
		check(b.Name, "darwin", "", "required", []string{b.Name}, b)
		check(b.Name, "darwin", "", "required", []string{b.Name}, isolated, b)
		check(b.Name, "linux", "", "optional", nil, b)
		for _, mode := range []string{"none", "optional", "required"} {
			check(b.Name, "darwin", mode, mode, []string{b.Name}, b)
			check(b.Name, "linux", mode, mode, nil, b)
		}
	}
	check("isolated", "darwin", "", "optional", nil, isolated)
	check("isolated", "darwin", "none", "none", nil, isolated)
	check("isolated", "linux", "", "optional", nil, isolated)
	check("several", "darwin", "", "required", []string{"docker", "lxd"}, open[0], isolated, open[8])
}

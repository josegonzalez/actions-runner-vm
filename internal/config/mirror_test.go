package config

import (
	"strings"
	"testing"
)

func TestValidate_DockerMirror(t *testing.T) {
	for mirror, valid := range map[string]bool{
		"":                           true,
		"https://m.example.com":      true,
		"http://10.0.0.2:5000":       true,
		"http://[fd00::1]:5000/path": true,
		"m.example.com":              false,
		"10.0.0.2:5000":              false,
		"ftp://secret":               false,
		"http://:5000":               false,
		"http://u:secret@m":          false,
		"http://secret@m":            false,
		"http://m/?a=secret":         false,
		"http://m?":                  false,
		"http://m/#secret":           false,
		"http://secret\x7f":          false,
	} {
		cfg := &Config{
			GitHub:   GitHubConfig{AppID: 1, InstallationID: 2, PrivateKeyPath: "/key.pem", Scope: ScopeConfig{Type: "organization", Name: "org"}},
			Backends: []BackendConfig{{Name: "b", Type: "orbstack"}},
			Pools:    []PoolConfig{{Name: "p", Backend: "b", Labels: []string{"l"}, MaxRunners: 1, Instance: InstanceConfig{Image: "i", DockerMirror: mirror}}},
		}
		err := cfg.Validate()
		if valid {
			if err != nil {
				t.Errorf("Expected %q to be valid, got %v", mirror, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "instance.docker_mirror") || !strings.Contains(err.Error(), `"`+cfg.Pools[0].Name+`"`) || strings.Contains(err.Error(), "secret") {
			t.Errorf("Expected an error for %q that names the pool, got %v", mirror, err)
		}
	}
}

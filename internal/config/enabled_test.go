package config

import (
	"strings"
	"testing"
)

// enabledSamples returns parseSample in each format, with a setting added to
// its pool.
func enabledSamples(yaml, toml, json string) map[string]string {
	return map[string]string{
		"yaml": strings.Replace(parseSample, "  - name: linux\n", "  - name: linux\n"+yaml, 1),
		"toml": `
[github]
app_id = 1
installation_id = 2
private_key = "key"
scope = {type = "organization", name = "my-org"}
[[backends]]
name = "docker"
type = "docker"
[[pools]]
name = "linux"
backend = "docker"
labels = ["self-hosted"]
instance = {image = "ubuntu"}
` + toml,
		"json": `{
"github": {"app_id": 1, "installation_id": 2, "private_key": "key", "scope": {"type": "organization", "name": "my-org"}},
"backends": [{"name": "docker", "type": "docker"}],
"pools": [{` + json + `"name": "linux", "backend": "docker", "labels": ["self-hosted"], "instance": {"image": "ubuntu"}}]
}`,
	}
}

func TestPoolEnabled(t *testing.T) {
	for _, tt := range []struct {
		name             string
		yaml, toml, json string
		want             bool
	}{
		{"missing", "", "", "", true},
		{"empty", "    enabled:\n", "", "", true},
		{"null", "    enabled: null\n", "", `"enabled": null, `, true}, // TOML has no null
		{"true", "    enabled: true\n", "enabled = true\n", `"enabled": true, `, true},
		{"false", "    enabled: false\n", "enabled = false\n", `"enabled": false, `, false},
	} {
		for format, content := range enabledSamples(tt.yaml, tt.toml, tt.json) {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				cfg := mustParse(t, content, format)
				if err := cfg.Validate(); err != nil {
					t.Fatal(err)
				}
				if got := cfg.Pools[0].IsEnabled(); got != tt.want {
					t.Errorf("Expected enabled to be %t, got %t for:\n%s", tt.want, got, content)
				}
			})
		}
	}
}

func TestValidate_DisabledPool(t *testing.T) {
	errorFor := func(enabled string) string {
		content := strings.Replace(parseSample, "    backend: docker\n", "    backend: missing\n    enabled: "+enabled+"\n", 1)
		cfg := mustParse(t, content, "yaml")
		if got := cfg.Pools[0].IsEnabled(); got != (enabled == "true") {
			t.Errorf("Expected enabled to be %s, got %t", enabled, got)
		}
		err := cfg.Validate()
		if err == nil {
			t.Fatalf("enabled: %s: expected an error for the unknown backend", enabled)
		}
		return err.Error()
	}
	want := `pool "linux" references unknown backend: "missing"`
	for _, enabled := range []string{"true", "false"} {
		if got := errorFor(enabled); got != want {
			t.Errorf("enabled: %s: expected the error %q, got %q", enabled, want, got)
		}
	}
}

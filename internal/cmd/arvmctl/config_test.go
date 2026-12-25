package arvmctl

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

func TestConfigValidate_CreatesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")

	path := filepath.Join(home, ".config/arvm/config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`
github:
  app_id: 1
  installation_id: 1
  private_key: k
  scope: {type: organization, name: o}
backends:
  - {name: b, type: orbstack}
pools:
  - {name: p, backend: b, labels: [l], instance: {image: i}}
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := configValidateCmd.RunE(configValidateCmd, []string{path}); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".local")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected no data directory to be created, got %v", err)
	}
}

// runRoot runs arvmctl with the given arguments, and returns its output.
func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	rootCmd.SetArgs(args)
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	defer func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	}()
	err := rootCmd.Execute()
	return out.String(), err
}

func TestConfigValidate_Invalid(t *testing.T) {
	for content, want := range map[string]string{
		"databse: {}\napi: {atuh: {}}\n": "2 problems:\napi.atuh: unknown setting, did you mean auth?\ndatabse: unknown setting, did you mean database?",
		"api: {}\n":                      "a github or gitea section is required",
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		configValidateCmd.SilenceUsage = false
		out, err := runRoot(t, "config", "validate", path)
		configValidateCmd.SilenceUsage = false
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "Usage:") {
			t.Errorf("Expected %q without the usage text, got %q and %v", want, out, err)
		}
	}
}

func TestConfigSchema(t *testing.T) {
	out, err := runRoot(t, "config", "schema")
	if err != nil {
		t.Fatal(err)
	}
	if out != string(config.Schema()) {
		t.Error("Expected the embedded schema")
	}
	schema, err := jsonschema.UnmarshalJSON(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if got := schema.(map[string]any)["$schema"]; got != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("Expected draft 2020-12, got %v", got)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("schema.json", schema); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Compile("schema.json"); err != nil {
		t.Error(err)
	}
}

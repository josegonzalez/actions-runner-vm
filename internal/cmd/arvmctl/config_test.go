package arvmctl

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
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

package hide

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsFile(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := errors.Join(os.Mkdir("conf", 0o700), os.WriteFile("conf/setup.sh", nil, 0o600), os.WriteFile("key.pem", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]bool{
		"key.pem":                       true,
		"conf/setup.sh":                 true,
		"conf/missing.sh":               false,
		"missing.pem":                   false,
		"/missing.pem":                  true,
		"./missing.pem":                 true,
		"../missing.pem":                true,
		"~/missing.pem":                 true,
		"~hunter2":                      false,
		"":                              false,
		"hunter2":                       false,
		"docker pull node/x":            false,
		"q83vEjRWeJ/+q83vEjRWeA==":      false,
		"/a\nhunter2":                   false,
		"/a ghp_0123456789":             false,
		strings.Repeat("0123ABCDEF", 4): false,
	} {
		if got := IsFile(value); got != want {
			t.Errorf("Expected %t for %q, got %t", want, value, got)
		}
	}
}

func TestReadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if _, err := ReadFile("a.path", path); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "cannot use a.path: open "+path) {
		t.Errorf("Expected an error with the setting and the path, got %v", err)
	}
	if _, err := ReadFile("a.path", "hunter2"); err == nil || err.Error() != NoFile("a.path") {
		t.Errorf("Expected an error without the value, got %v", err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if content, err := ReadFile("a.path", path); err != nil || string(content) != "x" {
		t.Errorf("Expected the contents, got %q, %v", content, err)
	}
}

func TestFile(t *testing.T) {
	for value, want := range map[string]string{"/etc/arvm/server.crt": "a.path (/etc/arvm/server.crt)", "hunter2": "a.path", "/a ghp_0123456789": "a.path"} {
		if got := File("a.path", value); got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	}
}

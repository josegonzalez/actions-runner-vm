package arvm

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

func TestSetAuthMode(t *testing.T) {
	home := isolate(t)
	path := filepath.Join(home, ".config", "arvm", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, goos, mode, want string
		level                  string // Of the message, or empty if there is none
		parts                  []string
	}{
		{"default on a Mac", "darwin", "", "required", "info", []string{"need a token", "b1"}},
		{"optional on a Mac", "darwin", "optional", "optional", "warn", []string{"without a token", "api.auth.mode: required", "b1"}},
		{"none on a Mac", "darwin", "none", "none", "warn", []string{"without a token", "b1"}},
		{"required on a Mac", "darwin", "required", "required", "", nil},
		{"default on Linux", "linux", "", "optional", "", nil},
		{"none on Linux", "linux", "none", "none", "", nil},
	} {
		text := strings.Replace(doctorConfig, `"127.0.0.1:0"`, `"127.0.0.1:0", auth: {mode: "`+tt.mode+`"}`, 1)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		setAuthMode(cfg, path, backend.Machine{GOOS: tt.goos, Hostname: "mac"}, logging.NewWithOutput("info", &out))
		if cfg.API.Auth.Mode != tt.want {
			t.Errorf("%s: expected the mode %s, got %s", tt.name, tt.want, cfg.API.Auth.Mode)
		}
		if tt.level == "" {
			if out.Len() != 0 {
				t.Errorf("%s: expected no message, got %s", tt.name, out.String())
			}
			continue
		}
		var message map[string]any
		if err := json.Unmarshal(out.Bytes(), &message); err != nil {
			t.Fatalf("%s: expected one message, got %v in %s", tt.name, err, out.String())
		}
		if message["level"] != tt.level {
			t.Errorf("%s: expected the level %s, got %v", tt.name, tt.level, message["level"])
		}
		for _, part := range tt.parts {
			if !strings.Contains(out.String(), part) {
				t.Errorf("%s: expected %q in %s", tt.name, part, out.String())
			}
		}
		command, _ := message["command"].(string)
		if tt.level != "info" {
			if command != "" {
				t.Errorf("%s: expected no command, got %s", tt.name, command)
			}
			continue
		}
		// The command works as it is
		words := strings.Fields(command)
		if len(words) == 0 || words[0] != "arvm" {
			t.Fatalf("Expected a command of arvm, got %q", command)
		}
		if out, err := execute(t, words[1:]...); err != nil || !strings.Contains(out, "arvm_") {
			t.Errorf("Expected %s to create a token, got %v and %s", command, err, out)
		}
	}
}

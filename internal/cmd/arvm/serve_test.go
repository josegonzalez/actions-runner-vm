package arvm

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// writeServeConfig writes a configuration with an authentication mode and returns
// its path.
func writeServeConfig(t *testing.T, path, mode, more string) *config.Config {
	t.Helper()
	text := strings.Replace(doctorConfig, `"127.0.0.1:0"`, `"127.0.0.1:0", auth: {mode: "`+mode+`"}`, 1) + more
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The mode must be set before the server is created.
func TestServeConfig(t *testing.T) {
	home := isolate(t)
	saved := serveOS
	t.Cleanup(func() { serveOS, serveCmd.SilenceUsage = saved, false })
	writeServeConfig(t, filepath.Join(home, ".config", "arvm", "config.yaml"), "", "")
	for goos, want := range map[string]string{"darwin": "required", "linux": "optional"} {
		serveOS = goos
		started, err := serveConfig(serveCmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := started.cfg.API.Auth.Mode; got != want {
			t.Errorf("Expected the mode %s on %s, got %q", want, goos, got)
		}

		// The file does not have the mode, which must not count as a change
		again, err := readConfig(started.path)
		if err != nil {
			t.Fatal(err)
		}
		if changes, restart := config.Compare(started.loaded, again); len(changes) != 0 || len(restart) != 0 {
			t.Errorf("Expected no change on %s, got %v and %v", goos, changes, restart)
		}
	}
}

func TestSetAuthMode(t *testing.T) {
	path := filepath.Join(isolate(t), ".config", "arvm", "config.yaml")
	for _, tt := range []struct {
		name, goos, mode, want string
		parts                  []string // Of the message, which is a warning. None if there is no message
	}{
		{"default on a Mac", "darwin", "", "required", []string{"need a token", "b1", "may be able to reach", "as the user that runs arvm"}},
		{"optional on a Mac", "darwin", "optional", "optional", []string{"without a token", "api.auth.mode: required", "b1"}},
		{"none on a Mac", "darwin", "none", "none", []string{"without a token", "b1"}},
		{"required on a Mac", "darwin", "required", "required", nil},
		{"default on Linux", "linux", "", "optional", nil},
		{"none on Linux", "linux", "none", "none", nil},
	} {
		cfg := writeServeConfig(t, path, tt.mode, "")
		var out bytes.Buffer
		setAuthMode(cfg, path, tt.goos, logging.NewWithOutput("warn", &out))
		if cfg.API.Auth.Mode != tt.want {
			t.Errorf("%s: expected the mode %s, got %s", tt.name, tt.want, cfg.API.Auth.Mode)
		}
		if tt.parts == nil && out.Len() != 0 {
			t.Errorf("%s: expected no message, got %s", tt.name, out.String())
		}
		for _, part := range tt.parts {
			if !strings.Contains(out.String(), part) {
				t.Errorf("%s: expected %q in %s", tt.name, part, out.String())
			}
		}
		if hasCommand := strings.Contains(out.String(), `"command"`); hasCommand != (tt.mode == "" && tt.goos == "darwin") {
			t.Errorf("%s: expected a command only for the default, got %s", tt.name, out.String())
		}
	}
}

// loggedCommand returns the command and the message of the log.
func loggedCommand(t *testing.T, cfg *config.Config, path string) (command, message string) {
	t.Helper()
	var out bytes.Buffer
	setAuthMode(cfg, path, "darwin", logging.NewWithOutput("info", &out))
	var line struct{ Command, Message string }
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatalf("Expected one message, got %v in %s", err, out.String())
	}
	return line.Command, line.Message
}

// The command creates a token for the database of the server in every directory.
func TestSetAuthMode_Command(t *testing.T) {
	isolate(t)
	for _, dataDir := range []string{"data", t.TempDir()} {
		t.Chdir(t.TempDir())
		server, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("data", 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := writeServeConfig(t, "config.yaml", "", "global: {data_dir: "+dataDir+"}\n")
		command, _ := loggedCommand(t, cfg, "config.yaml")

		t.Chdir(t.TempDir())
		if rest, found := strings.CutPrefix(command, "cd "+server+" && "); found == filepath.IsAbs(dataDir) {
			t.Errorf("Expected to change to the directory only for a relative path, got %s", command)
		} else if found {
			t.Chdir(server)
			command = rest
		}
		words := strings.Fields(command)
		if len(words) == 0 || words[0] != program() || !filepath.IsAbs(words[0]) {
			t.Fatalf("Expected the path of this program first, got %q", command)
		}
		if want := "--config " + filepath.Join(server, "config.yaml"); !strings.HasSuffix(command, want) {
			t.Errorf("Expected %s at the end of %s", want, command)
		}
		if out, err := execute(t, words[1:]...); err != nil || !strings.Contains(out, "arvm_") {
			t.Errorf("Expected %s to create a token, got %v and %s", command, err, out)
		}
		if !filepath.IsAbs(dataDir) {
			dataDir = filepath.Join(server, dataDir)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "state.db")); err != nil {
			t.Errorf("Expected the token in the database of the server, got %v", err)
		}
	}
}

// The log puts some characters into quotes, so a command with them would not work.
func TestSetAuthMode_NoCommand(t *testing.T) {
	dir := isolate(t)
	for name, works := range map[string]bool{"with space": true, "it's": false, `back\slash`: false, `"`: false, "a\nb": false} {
		path := filepath.Join(dir, name, "config.yaml")
		command, message := loggedCommand(t, writeServeConfig(t, path, "", ""), path)
		if works != strings.HasSuffix(command, " --config '"+path+"'") || !works && command != "" {
			t.Errorf("Expected a command for %q: %t, got %q", name, works, command)
		}
		if works == strings.Contains(message, "arvm token create --scope admin in the directory where arvm is started, as the user") {
			t.Errorf("Expected the name of the command in the message for %q: %t, got %s", name, !works, message)
		}
	}
}

// The same applies to the directory of the server, which the command needs if the
// database has a relative path.
func TestSetAuthMode_Directory(t *testing.T) {
	path := filepath.Join(isolate(t), "config.yaml")
	parent := t.TempDir()
	for name, works := range map[string]bool{"with space": true, "it's": false, `back\slash`: false} {
		dir := filepath.Join(parent, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		command, message := loggedCommand(t, writeServeConfig(t, path, "", "global: {data_dir: data}\n"), path)
		if works != strings.HasPrefix(command, "cd '"+dir+"' && ") || !works && command != "" {
			t.Errorf("Expected a command in %q: %t, got %q", dir, works, command)
		}
		if works == strings.Contains(message, "arvm token create") {
			t.Errorf("Expected the name of the command in the message for %q: %t, got %s", dir, !works, message)
		}
	}
}

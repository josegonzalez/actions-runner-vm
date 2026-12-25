package arvm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// doctorConfig has a backend that needs no program of this machine, and a key that
// does not exist, so that nothing is sent to GitHub.
const doctorConfig = `github:
  app_id: 1
  installation_id: 1
  private_key_path: /missing.pem
  scope: {type: organization, name: my-org}
backends:
  - {name: b1, type: docker}
pools:
  - {name: p1, backend: b1, labels: [linux], instance: {image: x}}
api: {listen: "127.0.0.1:0"}
`

func TestDoctor(t *testing.T) {
	home := isolate(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nprintf '\\033[31mred' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	path := filepath.Join(home, ".config", "arvm", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(doctorConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := execute(t, "doctor")
	if err == nil {
		t.Error("Expected an error for the exit code")
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.HasPrefix(lines[0], "ok       configuration") || !strings.HasSuffix(lines[0], path) {
		t.Errorf("Expected the path of the configuration first, got:\n%s", out)
	}
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "2 problems, ") {
		t.Errorf("Expected the number of problems last, got:\n%s", out)
	}
	for _, unwanted := range []string{"\x1b", "Usage:", "Error:"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("Expected no %q in:\n%s", unwanted, out)
		}
	}
	if !strings.Contains(out, "?[31mred") {
		t.Errorf("Expected the output of the tool in:\n%s", out)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 1 {
		t.Errorf("Expected only the configuration, got %v, %v", entries, err)
	}
}

func TestDoctor_NoConfiguration(t *testing.T) {
	isolate(t)
	out, err := execute(t, "doctor", "--config", "/missing.yaml")
	if err == nil || !strings.Contains(out, "/missing.yaml") || !strings.Contains(out, "1 problem, 0 warnings") || strings.Contains(out, "Usage:") {
		t.Errorf("Expected one problem, got %v and:\n%s", err, out)
	}
	if _, err := execute(t, "doctor", "extra"); err == nil {
		t.Error("Expected an error for an argument")
	}
}

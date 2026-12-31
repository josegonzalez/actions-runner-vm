package arvm

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/shell"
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

// The temporary directory for incus is deleted if doctor is stopped.
func TestDoctor_Signals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		home := isolate(t)
		bin, tmp := t.TempDir(), t.TempDir()
		started := filepath.Join(bin, "started")
		if err := os.WriteFile(filepath.Join(bin, "incus"), []byte("#!/bin/sh\necho x >"+shell.Join(started)+"\nexec /bin/sleep 30\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		t.Setenv("TMPDIR", tmp)
		t.Setenv("INCUS_CONF", "")
		path := filepath.Join(home, "config.yaml")
		if err := os.WriteFile(path, []byte(strings.Replace(doctorConfig, "type: docker", "type: incus-vm", 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 1000 {
				if _, err := os.Stat(started); err == nil {
					// doctor handles the signals by now
					_ = syscall.Kill(os.Getpid(), sig)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		out, err := execute(t, "doctor", "--config", path)
		<-done
		if err == nil || strings.Contains(out, "0 warnings") {
			t.Errorf("Expected an error after %s, got:\n%s", sig, out)
		}
		if _, err := os.Stat(started); err != nil {
			t.Errorf("Expected incus to run, got %v", err)
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Errorf("Expected nothing to be left after %s, got %v, %v", sig, left, err)
		}
	}
}

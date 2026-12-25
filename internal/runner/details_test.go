package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// typedBackends has backends of a type.
type typedBackends struct {
	*fakeBackend
	backendType types.BackendType
}

type typedView struct {
	types.Backend
	backendType types.BackendType
}

func (v typedView) Type() types.BackendType { return v.backendType }

func (b typedBackends) Get(name string) (types.Backend, error) {
	view, err := b.fakeBackend.Get(name)
	return typedView{view, b.backendType}, err
}

func TestJobLogDetails(t *testing.T) {
	for _, tt := range []struct {
		name     string
		provider string
		details  bool
		want     []string
	}{
		{"off", config.ProviderGitHub, false, []string{"bash", "-c", startScript}},
		{"on", config.ProviderGitHub, true, []string{"bash", "-c", startScript, "start", `[{"detail":"Pool: test-pool\nImage: ubuntu:22.04","group":"arvm"}]`}},
		{"on for Gitea", config.ProviderGitea, true, []string{"bash", "-c", giteaStartScript}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.usePool(tt.provider, 10)
			p := gt.m.poolMgr.Get("test-pool").Config
			p.Instance.Image = "ubuntu:22.04"
			m := NewManager(gt.s, typedBackends{gt.b, types.BackendDocker}, Providers{GitHub: gt.gh, Gitea: gt.g}, gt.m.poolMgr, Options{JobLogDetails: tt.details}, gt.m.log)
			gt.add("r1", StatePending, false, 0)
			if err := m.provisionRunner(context.Background(), "r1", "r1", m.bases.now(), p, fakeJIT); err != nil {
				t.Fatal(err)
			}
			start := gt.b.execs[len(gt.b.execs)-1]
			if !slices.Equal(start.cmd, tt.want) || start.stdin != "secret\n" {
				t.Errorf("Expected %q, got %q with %q on stdin", tt.want, start.cmd, start.stdin)
			}
		})
	}
}

func TestShownImage(t *testing.T) {
	const docker, firecracker = types.BackendDocker, types.BackendFirecracker
	const vm, container, lxd = types.BackendIncusVM, types.BackendIncusContainer, types.BackendLXD
	all := []types.BackendType{docker, firecracker, vm, container, lxd, types.BackendOrbstack}
	for _, tt := range []struct {
		backends []types.BackendType
		image    string
		want     string
	}{
		{all, "/home/me/rootfs.ext4", ""},
		{all, "rootfs.ext4", ""},
		{all, "images/rootfs.ext4", ""},
		{all, "/home/me/image", ""},
		{all, "./image", ""},
		{all, "../image", ""},
		{all, "~/image", ""},
		{all, "", ""},
		{all, "ubuntu:24.04", "ubuntu:24.04"},
		{[]types.BackendType{docker, firecracker}, "registry.example.com:5000/team/image:1", "team/image:1"},
		{[]types.BackendType{docker, firecracker}, "registry.example.com/image@sha256:0123", "image@sha256:0123"},
		{[]types.BackendType{docker, firecracker}, "pi1:5000/image", "image"},
		{[]types.BackendType{docker, firecracker}, "[::1]:5000/image", "image"},
		{[]types.BackendType{docker, firecracker}, "localhost/image", "image"},
		{[]types.BackendType{docker, firecracker}, "MyHost/image", "image"},
		{[]types.BackendType{docker, firecracker}, "team/image", "team/image"},
		{[]types.BackendType{docker, firecracker}, "https://registry.example.com/image", ""},
		{[]types.BackendType{vm, container, lxd}, "pi1:base", "base"},
		{[]types.BackendType{vm, container, lxd}, "pi1:team/base:1", "team/base:1"},
		{[]types.BackendType{vm, container, lxd}, "pi1:", ""},
		{[]types.BackendType{vm, container, lxd}, "https://pi1.example.com/base", ""},
		{[]types.BackendType{vm, container, lxd}, "images:ubuntu/22.04", "images:ubuntu/22.04"},
		{[]types.BackendType{vm, container, lxd}, "ubuntu-daily:24.04", "ubuntu-daily:24.04"},
		{[]types.BackendType{vm, container, lxd}, "ubuntu/22.04", "ubuntu/22.04"},
		{[]types.BackendType{"unknown"}, "ubuntu:24.04", ""},
	} {
		for _, b := range tt.backends {
			if got := shownImage(b, tt.image); got != tt.want {
				t.Errorf("Expected %q for %q on %s, got %q", tt.want, tt.image, b, got)
			}
		}
	}
}

// The runner reads the file when it gets a job, so it must be there first.
func TestStartScript_SetupInfo(t *testing.T) {
	const pool = `a "b" $(touch injected) 'c'`
	info := setupInfo(pool, types.BackendOrbstack, "ubuntu:24.04")
	withoutImage := setupInfo("p1", types.BackendFirecracker, "/home/me/rootfs.ext4")
	if want := `[{"detail":"Pool: p1","group":"arvm"}]`; withoutImage != want {
		t.Errorf("Expected %s, got %s", want, withoutImage)
	}

	for _, tt := range []struct {
		name    string
		prepare func(file string) error
		args    []string
		want    string // What run.sh finds in the file
	}{
		{"off", nil, nil, "none"},
		{"off with a file of the image", func(f string) error { return os.WriteFile(f, []byte("[]"), 0o600) }, nil, "[]"},
		{"on", nil, []string{info}, info + "\n"},
		{"replaces a file", func(f string) error { return os.WriteFile(f, []byte(strings.Repeat("x", 1000)), 0o400) }, []string{info}, info + "\n"},
		{"replaces a link", func(f string) error { return os.Symlink("missing/file", f) }, []string{info}, info + "\n"},
		{"cannot be written", func(f string) error { return os.Mkdir(f, 0o700) }, []string{info}, "none"},
		{"cannot be created", func(f string) error { return os.Chmod(filepath.Dir(f), 0o500) }, []string{info}, "none"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, out := t.TempDir(), t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			run := "#!/bin/sh\n{ cat .setup_info 2>/dev/null || printf none; } >" + out + "/found\nmv " + out + "/found " + out + "/started\n"
			if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(run), 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, ".setup_info")
			if tt.prepare != nil {
				if err := tt.prepare(file); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.NewReplacer(runnerLogPath, filepath.Join(out, "log"), "/home/runner/actions-runner", dir).Replace(startScript)
			cmd := exec.Command("bash", append([]string{"-c", script, "start"}, tt.args...)...)
			cmd.Stdin = strings.NewReader("config\n")
			if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
				t.Fatalf("Unexpected result: %v, %q", err, output)
			}

			started := filepath.Join(out, "started")
			waitFor(t, func() bool { _, err := os.Stat(started); return err == nil })
			got, err := os.ReadFile(started)
			if err != nil || string(got) != tt.want {
				t.Fatalf("Expected %q, got %q and %v", tt.want, got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "injected")); err == nil {
				t.Error("Expected the name of the pool not to be run")
			}
			if len(tt.args) == 0 || tt.want == "none" {
				return
			}
			var groups []map[string]string
			if err := json.Unmarshal(got, &groups); err != nil {
				t.Fatal(err)
			}
			if want := []map[string]string{{"group": "arvm", "detail": "Pool: " + pool + "\nImage: ubuntu:24.04"}}; !reflect.DeepEqual(groups, want) {
				t.Errorf("Expected %q, got %q", want, groups)
			}
		})
	}
}

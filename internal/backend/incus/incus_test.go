package incus

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNewVM(t *testing.T) {
	cfg := config.BackendConfig{
		Name:    "test-incus-vm",
		Type:    "incus-vm",
		Remote:  "local",
		Project: "default",
	}
	log := logging.New("debug")

	backend, err := NewVM(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
	if backend.Type() != types.BackendIncusVM {
		t.Errorf("Expected type=incus-vm, got %s", backend.Type())
	}
}

func TestNewContainer(t *testing.T) {
	cfg := config.BackendConfig{
		Name:    "test-incus-container",
		Type:    "incus-container",
		Remote:  "local",
		Project: "default",
	}
	log := logging.New("debug")

	backend, err := NewContainer(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
	if backend.Type() != types.BackendIncusContainer {
		t.Errorf("Expected type=incus-container, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	cfg := config.BackendConfig{Name: "my-incus"}
	log := logging.New("debug")
	backend, _ := NewVM(cfg, log)

	if backend.Name() != "my-incus" {
		t.Errorf("Expected name=my-incus, got %s", backend.Name())
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestInstanceName(t *testing.T) {
	log := logging.New("debug")

	// Without remote
	b1, _ := NewContainer(config.BackendConfig{Name: "test"}, log)
	if b1.instanceName("runner") != "runner" {
		t.Errorf("Expected runner, got %s", b1.instanceName("runner"))
	}

	// With remote
	b2, _ := NewContainer(config.BackendConfig{Name: "test", Remote: "pi1"}, log)
	if b2.instanceName("runner") != "pi1:runner" {
		t.Errorf("Expected pi1:runner, got %s", b2.instanceName("runner"))
	}
}

func TestLaunchArgs(t *testing.T) {
	log := logging.New("debug")
	spec := types.InstanceSpec{Name: "runner", Image: "images:ubuntu/22.04", CPUs: 2, MemoryMB: 2048, DiskGB: 20, Nested: true}

	// Container with nesting and settings
	c, _ := NewContainer(config.BackendConfig{
		Name:     "test",
		Remote:   "pi1",
		Settings: map[string]string{"security.privileged": "false", "boot.autostart": "false"},
	}, log)
	got := strings.Join(c.launchArgs(spec), " ")
	want := "launch images:ubuntu/22.04 pi1:runner -c limits.cpu=2 -c limits.memory=2048MiB -d root,size=20GiB " +
		"-c security.nesting=true -c security.syscalls.intercept.mknod=true -c security.syscalls.intercept.setxattr=true " +
		"-c boot.autostart=false -c security.privileged=false"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// Container without nesting
	spec.Nested = false
	got = strings.Join(c.launchArgs(spec), " ")
	if strings.Contains(got, "security.nesting") {
		t.Errorf("Expected no nesting config, got %q", got)
	}

	// VMs never get nesting keys
	spec.Nested = true
	vm, _ := NewVM(config.BackendConfig{Name: "test"}, log)
	got = strings.Join(vm.launchArgs(spec), " ")
	want = "launch images:ubuntu/22.04 runner --vm -c limits.cpu=2 -c limits.memory=2048MiB -d root,size=20GiB"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// Without limits, the profile decides
	got = strings.Join(vm.launchArgs(types.InstanceSpec{Name: "runner", Image: "images:ubuntu/22.04"}), " ")
	if want = "launch images:ubuntu/22.04 runner --vm"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestCreateUserData(t *testing.T) {
	// Stands in for the CLI, and keeps what launch reads from stdin
	dir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
launch) cat >"$FAKE_DIR/stdin" ;;
list) echo '[{"name": "runner", "status": "Running"}]' ;;
exec) case "$*" in *cloud-init*--wait*) echo "status: $FAKE_STATUS"; exit "$FAKE_EXIT" ;; esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "incus"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("FAKE_STATUS", "done")
	t.Setenv("FAKE_EXIT", "0")

	userData := filepath.Join(dir, "user-data.yaml")
	if err := os.WriteFile(userData, []byte("#cloud-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := NewContainer(config.BackendConfig{Name: "test"}, logging.New("debug"))
	spec := types.InstanceSpec{Name: "runner", Image: "images:ubuntu/24.04/cloud", UserData: userData}

	if _, err := b.Create(t.Context(), spec); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"config":{"cloud-init.user-data":"#cloud-config\n"}}`; string(got) != want {
		t.Errorf("Expected %s, got %s", want, got)
	}

	// A runner whose user data failed must not take jobs
	t.Setenv("FAKE_STATUS", "error")
	t.Setenv("FAKE_EXIT", "1")
	if _, err := b.Create(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "status: error") {
		t.Errorf("Expected cloud-init's error, got %v", err)
	}
}

// TestGetMissing checks that only an answer of the host says that an instance
// does not exist.
func TestGetMissing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	b, _ := NewVM(config.BackendConfig{Name: "test", Remote: "pi1"}, logging.New("error"))
	for _, tt := range []struct {
		name, script string
		missing      bool
	}{
		{"missing", `echo '[{"name": "runner-2", "status": "Running"}]'`, true},
		{"no answer", `echo "Error: Get \"https://pi1:8443\": dial tcp: i/o timeout" >&2; exit 1`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "incus"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Get(t.Context(), "runner"); err == nil || errors.Is(err, types.ErrInstanceNotFound) != tt.missing {
			t.Errorf("%s: unexpected error: %v", tt.name, err)
		}
	}
}

func TestStoppedCommandsReturn(t *testing.T) {
	b, err := NewContainer(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckStops(t, []string{"incus"}, map[string]func(ctx context.Context) error{
		"Initialize": b.Initialize,
		"Create": func(ctx context.Context) error {
			_, err := b.Create(ctx, types.InstanceSpec{Name: "vm", Image: "image"})
			return err
		},
		"Get":    func(ctx context.Context) error { _, err := b.Get(ctx, "vm"); return err },
		"Delete": func(ctx context.Context) error { return b.Delete(ctx, "vm", true) },
		"Start":  func(ctx context.Context) error { return b.Start(ctx, "vm") },
		"Stop":   func(ctx context.Context) error { return b.Stop(ctx, "vm", true) },
		"CopyFile": func(ctx context.Context) error {
			return b.CopyFile(ctx, "vm", strings.NewReader("text"), "/file", 0o600)
		},
	})
}

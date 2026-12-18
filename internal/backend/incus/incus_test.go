package incus

import (
	"os"
	"strings"
	"testing"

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

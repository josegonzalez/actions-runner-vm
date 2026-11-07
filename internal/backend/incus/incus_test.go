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

func TestIncusInstanceStruct(t *testing.T) {
	inst := incusInstance{
		Name:   "test-instance",
		Status: "Running",
		Type:   "virtual-machine",
		Addresses: []struct {
			Family  string `json:"family"`
			Address string `json:"address"`
		}{
			{Family: "inet", Address: "192.168.1.10"},
		},
	}

	if inst.Name != "test-instance" {
		t.Errorf("Expected Name=test-instance, got %s", inst.Name)
	}
	if inst.Status != "Running" {
		t.Errorf("Expected Status=Running, got %s", inst.Status)
	}
	if len(inst.Addresses) != 1 {
		t.Errorf("Expected 1 address, got %d", len(inst.Addresses))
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
	spec := types.InstanceSpec{Name: "runner", Image: "images:ubuntu/22.04", CPUs: 2, Nested: true}

	// Container with nesting and settings
	c, _ := NewContainer(config.BackendConfig{
		Name:     "test",
		Remote:   "pi1",
		Settings: map[string]string{"security.privileged": "false", "boot.autostart": "false"},
	}, log)
	got := strings.Join(c.launchArgs(spec), " ")
	want := "launch images:ubuntu/22.04 pi1:runner -c limits.cpu=2 " +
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
	if !strings.Contains(got, "--vm") || strings.Contains(got, "security.nesting") {
		t.Errorf("Expected VM args without nesting config, got %q", got)
	}
}

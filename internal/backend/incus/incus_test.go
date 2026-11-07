package incus

import (
	"os"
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

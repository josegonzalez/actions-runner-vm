package lxd

import (
	"os"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNew(t *testing.T) {
	cfg := config.BackendConfig{
		Name:    "test-lxd",
		Type:    "lxd",
		Remote:  "local",
		Project: "default",
	}
	log := logging.New("debug")

	backend, err := New(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
}

func TestType(t *testing.T) {
	cfg := config.BackendConfig{Name: "test"}
	log := logging.New("debug")
	backend, _ := New(cfg, log)

	if backend.Type() != types.BackendLXD {
		t.Errorf("Expected type=lxd, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	cfg := config.BackendConfig{Name: "my-lxd"}
	log := logging.New("debug")
	backend, _ := New(cfg, log)

	if backend.Name() != "my-lxd" {
		t.Errorf("Expected name=my-lxd, got %s", backend.Name())
	}
}

func TestInstanceName(t *testing.T) {
	log := logging.New("debug")

	// Without remote
	b1, _ := New(config.BackendConfig{Name: "test"}, log)
	if b1.instanceName("myvm") != "myvm" {
		t.Errorf("Expected myvm, got %s", b1.instanceName("myvm"))
	}

	// With remote
	b2, _ := New(config.BackendConfig{Name: "test", Remote: "cluster"}, log)
	if b2.instanceName("myvm") != "cluster:myvm" {
		t.Errorf("Expected cluster:myvm, got %s", b2.instanceName("myvm"))
	}
}

func TestImageName(t *testing.T) {
	log := logging.New("debug")
	backend, _ := New(config.BackendConfig{Name: "test"}, log)

	// Without remote prefix
	if backend.imageName("ubuntu/22.04") != "images:ubuntu/22.04" {
		t.Errorf("Expected images:ubuntu/22.04, got %s", backend.imageName("ubuntu/22.04"))
	}

	// With remote prefix
	if backend.imageName("myimages:ubuntu") != "myimages:ubuntu" {
		t.Errorf("Expected myimages:ubuntu, got %s", backend.imageName("myimages:ubuntu"))
	}
}

func TestLxdInstanceStruct(t *testing.T) {
	inst := lxdInstance{
		Name:   "test-instance",
		Status: "Running",
		Type:   "virtual-machine",
	}

	if inst.Name != "test-instance" {
		t.Errorf("Expected Name=test-instance, got %s", inst.Name)
	}
	if inst.Status != "Running" {
		t.Errorf("Expected Status=Running, got %s", inst.Status)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

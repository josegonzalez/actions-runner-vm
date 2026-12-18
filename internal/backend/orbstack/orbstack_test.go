package orbstack

import (
	"os"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNew(t *testing.T) {
	cfg := config.BackendConfig{
		Name: "test-orbstack",
		Type: "orbstack",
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

	if backend.Type() != types.BackendOrbstack {
		t.Errorf("Expected type=orbstack, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	cfg := config.BackendConfig{Name: "my-orbstack"}
	log := logging.New("debug")
	backend, _ := New(cfg, log)

	if backend.Name() != "my-orbstack" {
		t.Errorf("Expected name=my-orbstack, got %s", backend.Name())
	}
}

func TestOrbMachineStruct(t *testing.T) {
	machine := orbMachine{
		Name:    "test-machine",
		State:   "running",
		Distro:  "ubuntu",
		Arch:    "amd64",
		Default: false,
	}

	if machine.Name != "test-machine" {
		t.Errorf("Expected Name=test-machine, got %s", machine.Name)
	}
	if machine.State != "running" {
		t.Errorf("Expected State=running, got %s", machine.State)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestCreateArgs(t *testing.T) {
	args := createArgs(types.InstanceSpec{Name: "m", Image: "ubuntu:22.04"})
	if args[2] != "amd64" {
		t.Errorf("Expected default arch=amd64, got %s", args[2])
	}

	args = createArgs(types.InstanceSpec{Name: "m", Image: "ubuntu:22.04", Arch: "arm64"})
	if args[2] != "arm64" {
		t.Errorf("Expected arch=arm64, got %s", args[2])
	}
}

func TestRunArgs(t *testing.T) {
	got := strings.Join(runArgs("machine", "echo", "ready"), " ")
	if want := "run -m machine -u root echo ready"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

package backend

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNewCoordinatorEmpty(t *testing.T) {
	log := logging.New("debug")
	c, err := NewCoordinator(nil, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if c == nil {
		t.Fatal("Expected coordinator, got nil")
	}

	names := c.List()
	if len(names) != 0 {
		t.Errorf("Expected 0 backends, got %d", len(names))
	}
}

func TestNewCoordinatorUnknownBackend(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{
			Name: "unknown-backend",
			Type: "unknown",
		},
	}

	_, err := NewCoordinator(configs, log)
	if err == nil {
		t.Error("Expected error for unknown backend type")
	}
}

func TestNewCoordinatorOrbstack(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{
			Name: "test-orbstack",
			Type: "orbstack",
		},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	names := c.List()
	if len(names) != 1 {
		t.Errorf("Expected 1 backend, got %d", len(names))
	}

	backend, err := c.Get("test-orbstack")
	if err != nil {
		t.Fatalf("Failed to get backend: %v", err)
	}
	if backend == nil {
		t.Error("Expected backend, got nil")
	}
	if backend.Name() != "test-orbstack" {
		t.Errorf("Expected name=test-orbstack, got %s", backend.Name())
	}
}

func TestNewCoordinatorIncusVM(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{
			Name: "test-incus-vm",
			Type: "incus-vm",
		},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	names := c.List()
	if len(names) != 1 {
		t.Errorf("Expected 1 backend, got %d", len(names))
	}
}

func TestNewCoordinatorIncusContainer(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{
			Name: "test-incus-container",
			Type: "incus-container",
		},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	names := c.List()
	if len(names) != 1 {
		t.Errorf("Expected 1 backend, got %d", len(names))
	}
}

func TestNewCoordinatorLXD(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{
			Name: "test-lxd",
			Type: "lxd",
		},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	names := c.List()
	if len(names) != 1 {
		t.Errorf("Expected 1 backend, got %d", len(names))
	}
}

func TestNewCoordinatorDocker(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{
			Name:   "test-docker",
			Type:   "docker",
			Remote: "ssh://pi@pi1",
		},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	b, err := c.Get("test-docker")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if b.Type() != types.BackendDocker {
		t.Errorf("Expected type=docker, got %s", b.Type())
	}
}

func TestNewCoordinatorMultiple(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{Name: "orbstack-1", Type: "orbstack"},
		{Name: "incus-1", Type: "incus-vm"},
		{Name: "lxd-1", Type: "lxd"},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	names := c.List()
	if len(names) != 3 {
		t.Errorf("Expected 3 backends, got %d", len(names))
	}
}

func TestCoordinatorGetNotFound(t *testing.T) {
	log := logging.New("debug")
	c, _ := NewCoordinator(nil, log)

	_, err := c.Get("nonexistent")
	if err == nil {
		t.Error("Expected error for nonexistent backend")
	}
}

func TestNewCoordinatorFirecracker(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{Name: "test-fc", Type: "firecracker", Settings: map[string]string{"kernel": "/k"}},
	}

	c, err := NewCoordinator(configs, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	b, err := c.Get("test-fc")
	if err != nil {
		t.Fatalf("Failed to get backend: %v", err)
	}
	if b.Type() != types.BackendFirecracker {
		t.Errorf("Expected type=firecracker, got %s", b.Type())
	}
}

func TestNewCoordinatorFirecrackerWithoutKernel(t *testing.T) {
	configs := []config.BackendConfig{{Name: "test-fc", Type: "firecracker"}}
	if _, err := NewCoordinator(configs, logging.New("debug")); err == nil {
		t.Error("Expected error for firecracker backend without a kernel")
	}
}

func TestNewCoordinatorSecondFirecracker(t *testing.T) {
	configs := []config.BackendConfig{
		{Name: "fc1", Type: "firecracker", Settings: map[string]string{"kernel": "/k"}},
		{Name: "fc2", Type: "firecracker", Settings: map[string]string{"kernel": "/k"}},
	}
	_, err := NewCoordinator(configs, logging.New("debug"))
	if err == nil || !strings.Contains(err.Error(), "only one firecracker backend") {
		t.Errorf("Expected only one firecracker backend error, got %v", err)
	}
}

func TestCoordinatorInitialize(t *testing.T) {
	log := logging.New("debug")
	c, _ := NewCoordinator(nil, log)

	ctx := context.Background()
	err := c.Initialize(ctx)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

//go:build integration && linux

package incus

// Integration tests create real Incus instances. They need an initialized
// Incus with a working default profile, and one of:
//
//	ARVM_IT_INCUS_IMAGE     image for the container test, e.g. images:ubuntu/24.04
//	ARVM_IT_INCUS_VM_IMAGE  image for the VM test, e.g. images:ubuntu/24.04 (needs KVM)

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func initialize(t *testing.T, b *Backend) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := b.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
}

func TestIntegrationContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_IMAGE")
	b, err := NewContainer(config.BackendConfig{Name: "incus-it", Type: "incus-container"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)

	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         types.InstanceSpec{Name: "arvm-it-incus-ct", Image: image, CPUs: 2, MemoryMB: 1024, Nested: true},
		CheckNetwork: true,
		CheckLogs:    true,
		AfterReady: func(t *testing.T) {
			// Nested creates the container with nesting enabled
			output, err := exec.Command("incus", "config", "get", "arvm-it-incus-ct", "security.nesting").Output()
			if err != nil {
				t.Fatalf("incus config get: %v", err)
			}
			if got := strings.TrimSpace(string(output)); got != "true" {
				t.Errorf("Expected security.nesting=true, got %q", got)
			}
		},
	})
}

func TestIntegrationVM(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_VM_IMAGE")
	b, err := NewVM(config.BackendConfig{Name: "incus-vm-it", Type: "incus-vm"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)

	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         types.InstanceSpec{Name: "arvm-it-incus-vm", Image: image, CPUs: 2, MemoryMB: 2048},
		ReadyTimeout: 5 * time.Minute,
		CheckNetwork: true,
	})
}

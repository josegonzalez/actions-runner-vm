//go:build integration && linux

package lxd

// Integration tests create real LXD virtual machines. They need an
// initialized LXD with KVM and:
//
//	ARVM_IT_LXD_IMAGE  image for the VM test, e.g. ubuntu:24.04

import (
	"context"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestIntegrationVM(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_LXD_IMAGE")
	b, err := New(config.BackendConfig{Name: "lxd-it", Type: "lxd"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := b.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// Larger than the default of 10 GiB
	spec := types.InstanceSpec{Name: "arvm-it-lxd-vm", Image: image, CPUs: 2, MemoryMB: 2048, DiskGB: 15}
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		ReadyTimeout: 5 * time.Minute,
		CheckNetwork: true,
		AfterReady: func(t *testing.T) {
			backendtest.CheckCPUsAndMemory(t, b, spec)
			backendtest.CheckRootFilesystem(t, b, spec)
		},
	})
	backendtest.CheckDiskTooSmall(t, b, spec)
}

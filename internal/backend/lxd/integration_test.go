//go:build integration && linux

package lxd

// Integration tests create real LXD virtual machines. They need an
// initialized LXD with KVM and:
//
//	ARVM_IT_LXD_IMAGE  image for the VM tests, with cloud-init, e.g. ubuntu:24.04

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

func integrationBackend(t *testing.T) *Backend {
	t.Helper()
	b, err := New(config.BackendConfig{
		Name:     "lxd-it",
		Type:     "lxd",
		Settings: map[string]string{"user.arvm-it": "lxd"},
	}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := b.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	return b
}

func TestIntegrationVM(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_LXD_IMAGE")
	b := integrationBackend(t)

	// Larger than the default of 10 GiB
	spec := types.InstanceSpec{Name: "arvm-it-lxd-vm", Image: image, CPUs: 2, MemoryMB: 2048, DiskGB: 15,
		DiskMBPerSecond: backendtest.TestDiskMBPerSecond, NetworkMbitPerSecond: backendtest.TestNetworkMbitPerSecond}
	spec = backendtest.WithResources(t, "lxc", b, spec)
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		ReadyTimeout: 5 * time.Minute,
		CheckNetwork: true,
		AfterReady: func(t *testing.T) {
			// Settings become instance config
			output, err := exec.Command("lxc", "config", "get", spec.Name, "user.arvm-it").Output()
			if err != nil {
				t.Fatalf("lxc config get: %v", err)
			}
			if got := strings.TrimSpace(string(output)); got != "lxd" {
				t.Errorf("Expected user.arvm-it=lxd, got %q", got)
			}

			backendtest.CheckResources(t, "lxc", b, spec)
			backendtest.CheckCPUsAndMemory(t, b, spec)
			backendtest.CheckRootFilesystem(t, b, spec)
			backendtest.CheckNetworkLimit(t, "lxc", spec.Name)
			backendtest.CheckDiskSpeed(t, b, spec.Name)
			backendtest.CheckUsage(t, b, spec.Name, false)
		},
	})
	backendtest.CheckDiskTooSmall(t, b, spec)
	backendtest.CheckNetworkRefused(t, b, spec)
}

func TestIntegrationUserData(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_LXD_IMAGE")
	b := integrationBackend(t)
	backendtest.CheckUserData(t, b, types.InstanceSpec{Name: "arvm-it-lxd-ud", Image: image, CPUs: 2, MemoryMB: 2048})
}

// The mark must win over a setting with its key.
func TestIntegrationMark(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_LXD_IMAGE")
	b, err := New(config.BackendConfig{Name: "mark-it", Type: "lxd", Settings: map[string]string{"user.arvm.server": "x"}}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	const name = "arvm-it-mark"
	t.Cleanup(func() {
		if err := b.Delete(context.Background(), name, true); err != nil {
			t.Errorf("Delete: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	if _, err := b.Create(ctx, types.InstanceSpec{Name: name, Image: image, Server: backendtest.ServerID}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	backendtest.CheckMark(t, b, name, backendtest.ServerID+"/"+name)
}

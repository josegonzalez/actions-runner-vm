//go:build integration && linux

package incus

// Integration tests create real Incus instances. They need an initialized
// Incus with a working default profile, whose storage pool must support quotas
// for the container test, and one of:
//
//	ARVM_IT_INCUS_IMAGE           image for the container test, e.g. images:ubuntu/24.04
//	ARVM_IT_INCUS_VM_IMAGE        image for the VM test, e.g. images:ubuntu/24.04 (needs KVM)
//	ARVM_IT_INCUS_CLOUD_IMAGE     image for the container user data test, e.g. images:ubuntu/24.04/cloud
//	ARVM_IT_INCUS_VM_CLOUD_IMAGE  image for the VM user data test, e.g. images:ubuntu/24.04/cloud (needs KVM)
//
// The first two must not contain cloud-init, the others must.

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
	b, err := NewContainer(config.BackendConfig{Name: "incus-it", Type: "incus-container",
		Settings: map[string]string{"security.privileged": "false"}}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)

	spec := types.InstanceSpec{Name: "arvm-it-incus-ct", Image: image, CPUs: 2, MemoryMB: 1024, DiskGB: 3, Nested: true,
		DiskMBPerSecond: backendtest.TestDiskMBPerSecond, NetworkMbitPerSecond: backendtest.TestNetworkMbitPerSecond}
	spec = backendtest.WithResources(t, "incus", b, spec)
	// The pool's limits, nested and the backend's settings win over all of these
	if output, err := exec.Command("incus", "profile", "set", spec.Profiles[1],
		"limits.cpu=1", "limits.memory=512MiB", "security.nesting=false", "security.privileged=true").CombinedOutput(); err != nil {
		t.Fatalf("incus profile set: %v, output: %s", err, output)
	}
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		CheckNetwork: true,
		CheckLogs:    true,
		AfterReady: func(t *testing.T) {
			for key, want := range map[string]string{"security.nesting": "true", "security.privileged": "false"} {
				output, err := exec.Command("incus", "config", "get", spec.Name, key, "--expanded").Output()
				if err != nil {
					t.Fatalf("incus config get: %v", err)
				}
				if got := strings.TrimSpace(string(output)); got != want {
					t.Errorf("Expected %s=%s, got %q", key, want, got)
				}
			}
			// In a privileged container, root is root of the host
			users, err := b.Exec(context.Background(), spec.Name, []string{"cat", "/proc/self/uid_map"}, nil)
			if err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if fields := strings.Fields(users.Stdout); len(fields) < 2 || fields[1] == "0" {
				t.Errorf("Expected an unprivileged container, got the users %q", users.Stdout)
			}

			backendtest.CheckResources(t, "incus", b, spec)
			backendtest.CheckCPUsAndMemory(t, b, spec)
			backendtest.CheckNetworkLimit(t, "incus", spec.Name)
			// How the limit works depends on the storage pool
			if got := backendtest.MustExec(t, b, spec.Name, "cat", "/sys/fs/cgroup/io.max"); !strings.Contains(got, "rbps=20000000 wbps=20000000") {
				t.Errorf("Expected a limit of 20 MB/s, got %q", got)
			}
			backendtest.CheckUsage(t, b, spec.Name, false)

			// Storage drivers limit containers with quotas, which df may not show
			backendtest.MustExec(t, b, spec.Name, "fallocate", "-l", "1G", "/root/fits")
			result, err := b.Exec(context.Background(), spec.Name, []string{"fallocate", "-l", "3G", "/root/too-large"}, nil)
			if err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if result.ExitCode == 0 {
				t.Error("Expected writing more than disk_gb to fail")
			}
			backendtest.MustExec(t, b, spec.Name, "rm", "-f", "/root/fits", "/root/too-large")
		},
	})
	backendtest.CheckNetworkRefused(t, b, spec)
}

func TestIntegrationVM(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_VM_IMAGE")
	b, err := NewVM(config.BackendConfig{Name: "incus-vm-it", Type: "incus-vm"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)

	// Larger than the default of 10 GiB
	spec := types.InstanceSpec{Name: "arvm-it-incus-vm", Image: image, CPUs: 2, MemoryMB: 2048, DiskGB: 15,
		DiskMBPerSecond: backendtest.TestDiskMBPerSecond, NetworkMbitPerSecond: backendtest.TestNetworkMbitPerSecond}
	spec = backendtest.WithResources(t, "incus", b, spec)
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		ReadyTimeout: 5 * time.Minute,
		CheckNetwork: true,
		AfterReady: func(t *testing.T) {
			backendtest.CheckResources(t, "incus", b, spec)
			backendtest.CheckCPUsAndMemory(t, b, spec)
			backendtest.CheckRootFilesystem(t, b, spec)
			backendtest.CheckNetworkLimit(t, "incus", spec.Name)
			backendtest.CheckDiskSpeed(t, b, spec.Name)
			backendtest.CheckUsage(t, b, spec.Name, false)
		},
	})
	backendtest.CheckDiskTooSmall(t, b, spec)
}

func TestIntegrationUserDataContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_CLOUD_IMAGE")
	b, err := NewContainer(config.BackendConfig{Name: "incus-it", Type: "incus-container"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)
	backendtest.CheckUserData(t, b, types.InstanceSpec{Name: "arvm-it-ct-ud", Image: image})
}

func TestIntegrationNoCloudInitContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_IMAGE")
	b, err := NewContainer(config.BackendConfig{Name: "incus-it", Type: "incus-container"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)
	backendtest.CheckNoCloudInit(t, b, types.InstanceSpec{Name: "arvm-it-ct-noci", Image: image})
}

func TestIntegrationUserDataVM(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_VM_CLOUD_IMAGE")
	b, err := NewVM(config.BackendConfig{Name: "incus-vm-it", Type: "incus-vm"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)
	backendtest.CheckUserData(t, b, types.InstanceSpec{Name: "arvm-it-vm-ud", Image: image, CPUs: 2, MemoryMB: 2048})
}

// Restricted projects refuse many config keys, but must accept the server's mark.
func TestIntegrationRestrictedProjectContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_IMAGE")
	incus := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("incus", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("incus %q: %v, output: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}

	const project = "arvm-it-restricted"
	pool := incus("profile", "device", "get", "default", "root", "pool")
	// Its profiles must be its own, but the images can be those of the default project
	incus("project", "create", project, "-c", "restricted=true", "-c", "features.images=false")
	t.Cleanup(func() { incus("project", "delete", project) })
	incus("--project", project, "profile", "device", "add", "default", "root", "disk", "path=/", "pool="+pool)
	incus("--project", project, "profile", "device", "add", "default", "eth0", "nic", "name=eth0", "network=incusbr0")

	b, err := NewContainer(config.BackendConfig{Name: "incus-it", Type: "incus-container", Project: project}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)
	const name = "arvm-it-restricted"
	t.Cleanup(func() {
		if err := b.Delete(context.Background(), name, true); err != nil {
			t.Errorf("Delete: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	if _, err := b.Create(ctx, types.InstanceSpec{Name: name, Image: image, Server: "0123456789abcdef"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := incus("--project", project, "config", "get", name, "user.arvm.server"); got != "0123456789abcdef/"+name {
		t.Errorf("Expected the server's mark, got %q", got)
	}
}

// The mark must win over a setting with its key.
func TestIntegrationMarkContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_INCUS_IMAGE")
	b, err := NewContainer(config.BackendConfig{Name: "mark-it", Type: "incus-container", Settings: map[string]string{"user.arvm.server": "x"}}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	initialize(t, b)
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

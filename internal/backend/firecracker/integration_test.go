//go:build integration && linux

package firecracker

// Integration tests boot real Firecracker VMs. They need root, /dev/kvm and
// the following environment variables:
//
//	ARVM_FC_KERNEL     path to the guest kernel (required)
//	ARVM_FC_ROOTFS     path to an ext4 rootfs with sshd enabled (required)
//	ARVM_FC_OCI_IMAGE  local OCI image to test conversion with (optional)
//	ARVM_FC_CLOUD_INIT_IMAGE  local OCI image with cloud-init, for user data (optional)
//	ARVM_FC_BINARY     path to the firecracker binary (optional)
//	ARVM_FC_DATA_DIR   parent dir for the backend's data_dir (optional)
//	ARVM_FC_LOG_DIR    dir that console logs of failed tests are copied to (optional)
//
// Build and run them with:
//
//	go test -c -tags integration -o fc.test ./internal/backend/firecracker/
//	sudo -E ./fc.test -test.v -test.run Integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func integrationBackend(t *testing.T) *Backend {
	t.Helper()

	kernel := backendtest.RequireEnv(t, "ARVM_FC_KERNEL")
	backendtest.RequireEnv(t, "ARVM_FC_ROOTFS")
	if os.Geteuid() != 0 {
		t.Skip("integration tests must run as root")
	}

	dataDir, err := os.MkdirTemp(os.Getenv("ARVM_FC_DATA_DIR"), "arvm-fc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// An instance that could not be deleted can still run, and needs its files
		left, err := os.ReadDir(filepath.Join(dataDir, "instances"))
		if err != nil && !os.IsNotExist(err) || len(left) > 0 {
			t.Errorf("Kept %s, since it can still have instances: %v, %v", dataDir, left, err)
			return
		}
		if err := os.RemoveAll(dataDir); err != nil {
			t.Errorf("Failed to delete %s: %v", dataDir, err)
		}
	})

	settings := map[string]string{"kernel": kernel, "data_dir": dataDir}
	if binary := os.Getenv("ARVM_FC_BINARY"); binary != "" {
		settings["firecracker"] = binary
	}

	b, err := New(config.BackendConfig{Name: "fc-it", Type: "firecracker", Settings: settings}, logging.New("debug"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := b.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return b
}

// keepConsoleLog copies an instance's console log out before it is deleted
// when the test failed.
func keepConsoleLog(t *testing.T, b *Backend, name string) {
	t.Helper()
	if !t.Failed() {
		return
	}
	data, err := os.ReadFile(filepath.Join(b.instanceDir(name), "console.log"))
	if err != nil {
		t.Logf("no console log for %s: %v", name, err)
		return
	}
	if dir := os.Getenv("ARVM_FC_LOG_DIR"); dir != "" {
		err := os.MkdirAll(dir, 0o755)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, name+".console.log"), data, 0o644)
		}
		if err != nil {
			t.Logf("Failed to keep the console log of %s: %v", name, err)
		}
	}
	tail := data
	if len(tail) > 8192 {
		tail = tail[len(tail)-8192:]
	}
	t.Logf("console log tail for %s:\n%s", name, tail)
}

// lifecycle runs the shared lifecycle checks plus firecracker specific ones.
func lifecycle(t *testing.T, b *Backend, name, image string) {
	var tap string
	spec := types.InstanceSpec{Name: name, Image: image, CPUs: 2, MemoryMB: 1024, DiskGB: 4}
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		CheckNetwork: true,
		LogContains:  "Linux version",
		AfterReady: func(t *testing.T) {
			m, err := readMeta(b.instanceDir(name))
			if err != nil {
				t.Fatalf("readMeta: %v", err)
			}
			tap = m.Tap

			if got := backendtest.MustExec(t, b, name, "cat", "/etc/resolv.conf"); got != "nameserver "+DefaultNameserver {
				t.Errorf("Unexpected resolv.conf: %q", got)
			}

			backendtest.CheckCPUsAndMemory(t, b, spec)
			backendtest.CheckRootFilesystem(t, b, spec)
			backendtest.CheckUsage(t, b, spec.Name, false)
		},
		BeforeDelete: func(t *testing.T) { keepConsoleLog(t, b, name) },
		AfterDelete: func(t *testing.T) {
			if _, err := os.Stat(b.instanceDir(name)); !os.IsNotExist(err) {
				t.Error("Expected the instance dir to be removed")
			}
			if tap != "" && exec.Command("ip", "link", "show", tap).Run() == nil {
				t.Errorf("Expected tap %s to be removed", tap)
			}
		},
	})
}

func TestIntegrationExt4Rootfs(t *testing.T) {
	b := integrationBackend(t)
	lifecycle(t, b, "arvm-it-ext4", os.Getenv("ARVM_FC_ROOTFS"))
}

func TestIntegrationOCIImage(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_FC_OCI_IMAGE")
	b := integrationBackend(t)
	lifecycle(t, b, "arvm-it-oci", image)

	// The converted image is cached for later VMs
	matches, _ := filepath.Glob(filepath.Join(b.imagesDir(), "*.ext4"))
	if len(matches) != 1 {
		t.Errorf("Expected one cached image, got %v", matches)
	}
}

func TestIntegrationUserData(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_FC_CLOUD_INIT_IMAGE")
	b := integrationBackend(t)
	backendtest.CheckUserData(t, b, types.InstanceSpec{Name: "arvm-it-ud", Image: image, CPUs: 2, MemoryMB: 1024, DiskGB: 4})
}

func TestIntegrationSpeed(t *testing.T) {
	b := integrationBackend(t)
	const name = "arvm-it-speed"
	t.Cleanup(func() {
		keepConsoleLog(t, b, name)
		backendtest.Delete(t, b, name)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, err := b.Create(ctx, types.InstanceSpec{Name: name, Image: os.Getenv("ARVM_FC_ROOTFS"), MemoryMB: 1024,
		DiskMBPerSecond: backendtest.TestDiskMBPerSecond, NetworkMbitPerSecond: backendtest.TestNetworkMbitPerSecond}); err != nil {
		t.Fatal(err)
	}
	backendtest.WaitReady(t, b, name, 3*time.Minute)
	backendtest.CheckDiskSpeed(t, b, name)

	m, err := readMeta(b.instanceDir(name))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(m.HostIP, "0"))
	if err != nil {
		t.Fatal(err)
	}
	const size = 50_000_000
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write(make([]byte, size))
			return
		}
		if n, err := io.Copy(io.Discard, r.Body); n != size || err != nil {
			http.Error(w, "incomplete", http.StatusBadRequest)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	backendtest.MustExec(t, b, name, "truncate", "-s", strconv.Itoa(size), "/root/upload")
	for direction, args := range map[string][]string{
		"download": {"-o", "/dev/null"},
		"upload":   {"-T", "/root/upload"},
	} {
		start := time.Now()
		backendtest.MustExec(t, b, name, append(append([]string{"curl", "-fsS", "--max-time", "60"}, args...), "http://"+listener.Addr().String()+"/x")...)
		// 50 MB with 10 MB/s, and the amount of two seconds goes through at once
		if took := time.Since(start); took < 2800*time.Millisecond {
			t.Errorf("Expected the %s to take about 3s, took %s", direction, took)
		}
	}
}

func TestIntegrationNoCloudInit(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_FC_OCI_IMAGE")
	b := integrationBackend(t)
	backendtest.CheckNoCloudInit(t, b, types.InstanceSpec{Name: "arvm-it-noci", Image: image, MemoryMB: 1024})
}

func TestIntegrationConcurrentCreate(t *testing.T) {
	b := integrationBackend(t)
	image := os.Getenv("ARVM_FC_ROOTFS")
	names := []string{"arvm-it-par-a", "arvm-it-par-b", "arvm-it-par-c"}

	errs := make(chan error, len(names))
	for _, name := range names {
		name := name
		t.Cleanup(func() {
			keepConsoleLog(t, b, name)
			backendtest.Delete(t, b, name)
		})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			_, err := b.Create(ctx, types.InstanceSpec{Name: name, Image: image, MemoryMB: 512})
			errs <- err
		}()
	}
	// Deleting the instances must not start while another one is still being created
	for range names {
		if err := <-errs; err != nil {
			t.Errorf("Create: %v", err)
		}
	}
	if t.Failed() {
		return
	}

	seen := map[string]string{}
	for _, name := range names {
		m, err := readMeta(b.instanceDir(name))
		if err != nil {
			t.Fatalf("readMeta: %v", err)
		}
		if other, ok := seen[m.Tap]; ok {
			t.Errorf("%s and %s share tap %s", name, other, m.Tap)
		}
		seen[m.Tap] = name
	}

	for _, name := range names {
		backendtest.WaitReady(t, b, name, 3*time.Minute)
		if got := backendtest.MustExec(t, b, name, "hostname"); got != name {
			t.Errorf("Expected hostname %s, got %s", name, got)
		}
	}
}

// TestIntegrationDeleteUnmounts deletes an instance whose disk is still mounted, also
// while a process uses it. It only needs root, mkfs.ext4 and loop devices.
func TestIntegrationDeleteUnmounts(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("integration tests must run as root")
	}
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%v", busy), func(t *testing.T) {
			b := newTestBackend(t)
			dir := b.instanceDir("vm")
			mnt, rootfs := mountPoint(dir), filepath.Join(dir, "rootfs.ext4")
			if err := os.MkdirAll(mnt, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, cmd := range [][]string{
				{"truncate", "-s", "32M", rootfs},
				{"mkfs.ext4", "-F", "-q", rootfs},
				{"mount", "-o", "loop", rootfs, mnt},
			} {
				if output, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
					t.Fatalf("%s: %v, output: %s", cmd[0], err, output)
				}
			}
			t.Cleanup(func() { _ = exec.Command("umount", "-l", mnt).Run() })
			file, err := os.Create(filepath.Join(mnt, "guest-file"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			if !busy {
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}

			if err := b.Delete(context.Background(), "vm", true); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Get(context.Background(), "vm"); !errors.Is(err, types.ErrInstanceNotFound) {
				t.Errorf("Expected the instance to be gone, got %v", err)
			}
			if busy {
				// It is still there, so it was not deleted through the mount
				var stat syscall.Stat_t
				if err := syscall.Fstat(int(file.Fd()), &stat); err != nil || stat.Nlink != 1 {
					t.Errorf("Expected the guest's file to be kept, got %d links, %v", stat.Nlink, err)
				}
			}
			mounts, err := os.ReadFile("/proc/self/mounts")
			if err != nil || strings.Contains(string(mounts), mnt) {
				t.Errorf("Expected nothing to be mounted at %s, got %s, %v", mnt, mounts, err)
			}
		})
	}
}

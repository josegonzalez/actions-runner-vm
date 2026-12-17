//go:build integration && linux

package firecracker

// Integration tests boot real Firecracker VMs. They need root, /dev/kvm and
// the following environment variables:
//
//	ARVM_FC_KERNEL     path to the guest kernel (required)
//	ARVM_FC_ROOTFS     path to an ext4 rootfs with sshd enabled (required)
//	ARVM_FC_OCI_IMAGE  local OCI image to test conversion with (optional)
//	ARVM_FC_BINARY     path to the firecracker binary (optional)
//	ARVM_FC_DATA_DIR   parent dir for the backend's data_dir (optional)
//	ARVM_FC_LOG_DIR    dir that console logs of failed tests are copied to (optional)
//
// Build and run them with:
//
//	go test -c -tags integration -o fc.test ./internal/backend/firecracker/
//	sudo -E ./fc.test -test.v -test.run Integration

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func integrationBackend(t *testing.T) *Backend {
	t.Helper()

	kernel := os.Getenv("ARVM_FC_KERNEL")
	if kernel == "" || os.Getenv("ARVM_FC_ROOTFS") == "" {
		t.Skip("ARVM_FC_KERNEL and ARVM_FC_ROOTFS are required")
	}
	if os.Geteuid() != 0 {
		t.Skip("integration tests must run as root")
	}

	dataDir, err := os.MkdirTemp(os.Getenv("ARVM_FC_DATA_DIR"), "arvm-fc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dataDir) })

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
		if err := os.MkdirAll(dir, 0o755); err == nil {
			os.WriteFile(filepath.Join(dir, name+".console.log"), data, 0o644)
		}
	}
	tail := data
	if len(tail) > 8192 {
		tail = tail[len(tail)-8192:]
	}
	t.Logf("console log tail for %s:\n%s", name, tail)
}

func mustExec(t *testing.T, b *Backend, id string, cmd ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	result, err := b.Exec(ctx, id, cmd, nil)
	if err != nil {
		t.Fatalf("Exec %q: %v", cmd, err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("Exec %q: exit code %d, stderr: %s", cmd, result.ExitCode, result.Stderr)
	}
	return strings.TrimSpace(result.Stdout)
}

func waitReady(t *testing.T, b *Backend, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := b.WaitForReady(ctx, id, 3*time.Minute); err != nil {
		t.Fatalf("WaitForReady: %v", err)
	}
}

func status(t *testing.T, b *Backend, id string) types.InstanceStatus {
	t.Helper()
	instance, err := b.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return instance.Status
}

// runLifecycle creates a VM from image and exercises every backend method.
func runLifecycle(t *testing.T, b *Backend, name, image string) {
	ctx := context.Background()

	t.Cleanup(func() {
		keepConsoleLog(t, b, name)
		b.Delete(context.Background(), name, true)
	})

	createCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	instance, err := b.Create(createCtx, types.InstanceSpec{Name: name, Image: image, CPUs: 2, MemoryMB: 1024, DiskGB: 4})
	cancel()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if instance.IPAddress == "" {
		t.Error("Expected an IP address")
	}
	m, err := readMeta(b.instanceDir(name))
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}

	waitReady(t, b, name)
	if got := status(t, b, name); got != types.StatusRunning {
		t.Fatalf("Expected running, got %s", got)
	}

	t.Run("identity", func(t *testing.T) {
		if got := mustExec(t, b, name, "hostname"); got != name {
			t.Errorf("Expected hostname %s, got %s", name, got)
		}
		if got := mustExec(t, b, name, "cat", "/etc/resolv.conf"); got != "nameserver "+DefaultNameserver {
			t.Errorf("Unexpected resolv.conf: %q", got)
		}
	})

	t.Run("disk", func(t *testing.T) {
		got := mustExec(t, b, name, "sh", "-c", "df -k / | tail -1 | awk '{print $2}'")
		var kb int64
		for _, c := range got {
			if c < '0' || c > '9' {
				t.Fatalf("Unexpected df output: %q", got)
			}
			kb = kb*10 + int64(c-'0')
		}
		if kb < 3*1024*1024 {
			t.Errorf("Expected a root filesystem of about 4 GiB, got %d KiB", kb)
		}
	})

	t.Run("quoting", func(t *testing.T) {
		if got := mustExec(t, b, name, "sh", "-c", `echo "it's" $((1+1))`); got != "it's 2" {
			t.Errorf("Expected %q, got %q", "it's 2", got)
		}
	})

	t.Run("exit code and stdin", func(t *testing.T) {
		result, err := b.Exec(ctx, name, []string{"sh", "-c", "cat; exit 3"}, strings.NewReader("hello"))
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if result.ExitCode != 3 || result.Stdout != "hello" {
			t.Errorf("Expected exit 3 and stdout hello, got %d and %q", result.ExitCode, result.Stdout)
		}
	})

	t.Run("copy file", func(t *testing.T) {
		if err := b.CopyFile(ctx, name, bytes.NewReader([]byte("copied\n")), "/root/copied.txt", 0o640); err != nil {
			t.Fatalf("CopyFile: %v", err)
		}
		if got := mustExec(t, b, name, "stat", "-c", "%a %s", "/root/copied.txt"); got != "640 7" {
			t.Errorf("Expected mode 640 and size 7, got %q", got)
		}
	})

	t.Run("outbound network", func(t *testing.T) {
		// Opens a TCP connection through NAT without needing curl in the guest
		mustExec(t, b, name, "timeout", "10", "bash", "-c", "exec 3<>/dev/tcp/1.1.1.1/53")
	})

	t.Run("logs", func(t *testing.T) {
		logs, err := b.GetLogs(ctx, name, time.Time{})
		if err != nil {
			t.Fatalf("GetLogs: %v", err)
		}
		defer logs.Close()
		data, _ := io.ReadAll(logs)
		if !strings.Contains(string(data), "Linux version") {
			t.Error("Expected the console log to contain the kernel banner")
		}
	})

	t.Run("delete refuses running instance", func(t *testing.T) {
		if err := b.Delete(ctx, name, false); err == nil {
			t.Error("Expected Delete without force to fail while running")
		}
	})

	t.Run("stop and start", func(t *testing.T) {
		stopCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := b.Stop(stopCtx, name, false); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := status(t, b, name); got != types.StatusStopped {
			t.Fatalf("Expected stopped, got %s", got)
		}

		if err := b.Start(ctx, name); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitReady(t, b, name)
		// Files written before the stop survive it
		mustExec(t, b, name, "test", "-f", "/root/copied.txt")

		if err := b.Stop(stopCtx, name, true); err != nil {
			t.Fatalf("Stop force: %v", err)
		}
		if got := status(t, b, name); got != types.StatusStopped {
			t.Fatalf("Expected stopped after force, got %s", got)
		}
	})

	// Keep the console log of any failed subtest before the VM is deleted
	keepConsoleLog(t, b, name)

	t.Run("delete", func(st *testing.T) {
		if err := b.Delete(ctx, name, true); err != nil {
			st.Fatalf("Delete: %v", err)
		}
		if _, err := b.Get(ctx, name); err == nil {
			st.Error("Expected Get to fail after Delete")
		}
		if _, err := os.Stat(b.instanceDir(name)); !os.IsNotExist(err) {
			st.Error("Expected the instance dir to be removed")
		}
		if exec.Command("ip", "link", "show", m.Tap).Run() == nil {
			st.Errorf("Expected tap %s to be removed", m.Tap)
		}
	})
}

func TestIntegrationExt4Rootfs(t *testing.T) {
	b := integrationBackend(t)
	runLifecycle(t, b, "arvm-it-ext4", os.Getenv("ARVM_FC_ROOTFS"))
}

func TestIntegrationOCIImage(t *testing.T) {
	image := os.Getenv("ARVM_FC_OCI_IMAGE")
	if image == "" {
		t.Skip("ARVM_FC_OCI_IMAGE is not set")
	}
	b := integrationBackend(t)
	runLifecycle(t, b, "arvm-it-oci", image)

	// The converted image is cached for later VMs
	matches, _ := filepath.Glob(filepath.Join(b.imagesDir(), "*.ext4"))
	if len(matches) != 1 {
		t.Errorf("Expected one cached image, got %v", matches)
	}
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
			b.Delete(context.Background(), name, true)
		})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			_, err := b.Create(ctx, types.InstanceSpec{Name: name, Image: image, MemoryMB: 512})
			errs <- err
		}()
	}
	for range names {
		if err := <-errs; err != nil {
			t.Fatalf("Create: %v", err)
		}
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
		waitReady(t, b, name)
		if got := mustExec(t, b, name, "hostname"); got != name {
			t.Errorf("Expected hostname %s, got %s", name, got)
		}
	}
}

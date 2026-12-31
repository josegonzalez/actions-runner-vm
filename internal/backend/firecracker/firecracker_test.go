package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func newTestBackend(t *testing.T) *Backend {
	t.Helper()
	b, err := New(config.BackendConfig{
		Name:     "fc",
		Settings: map[string]string{"kernel": "/k", "data_dir": t.TempDir()},
	}, logging.New("debug"))
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	return b
}

func mustSubnet(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	_, subnet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return subnet
}

// arvm looks for instances that appear after a creation was stopped, unless the
// backend says that none can.
func TestCreatesLocally(t *testing.T) {
	if b, ok := types.Backend(newTestBackend(t)).(types.LocalCreator); !ok || !b.CreatesLocally() {
		t.Error("Expected instances to be created locally")
	}
	if b, ok := types.Backend(newTestBackend(t)).(types.LocalInstances); !ok || !b.OnThisHost(t.Context()) {
		t.Error("Expected instances on this host")
	}
}

func TestNewDefaults(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "fc", Settings: map[string]string{"kernel": "/k"}}, logging.New("debug"))
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if b.binary != "firecracker" {
		t.Errorf("Expected binary=firecracker, got %s", b.binary)
	}
	if b.subnet.String() != DefaultSubnet {
		t.Errorf("Expected subnet=%s, got %s", DefaultSubnet, b.subnet)
	}
	if b.nameserver != DefaultNameserver {
		t.Errorf("Expected nameserver=%s, got %s", DefaultNameserver, b.nameserver)
	}
	if !b.nat {
		t.Error("Expected nat=true")
	}
	if b.dataDir != DefaultDataDir {
		t.Errorf("Expected data_dir=%s, got %s", DefaultDataDir, b.dataDir)
	}
	if b.bootArgs != DefaultBootArgs {
		t.Errorf("Expected boot_args=%s, got %s", DefaultBootArgs, b.bootArgs)
	}
}

func TestNewNATOff(t *testing.T) {
	b, err := New(config.BackendConfig{Settings: map[string]string{"kernel": "/k", "nat": "false"}}, logging.New("debug"))
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if b.nat {
		t.Error("Expected nat=false")
	}
}

func TestNewErrors(t *testing.T) {
	cases := map[string]config.BackendConfig{
		"remote":     {Remote: "pi1", Settings: map[string]string{"kernel": "/k"}},
		"no kernel":  {},
		"bad subnet": {Settings: map[string]string{"kernel": "/k", "subnet": "nope"}},
		"ipv6":       {Settings: map[string]string{"kernel": "/k", "subnet": "fd00::/64"}},
		"bad nat":    {Settings: map[string]string{"kernel": "/k", "nat": "maybe"}},
	}
	for name, cfg := range cases {
		if _, err := New(cfg, logging.New("debug")); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTypeAndName(t *testing.T) {
	b := newTestBackend(t)
	if b.Type() != types.BackendFirecracker {
		t.Errorf("Expected type=firecracker, got %s", b.Type())
	}
	if b.Name() != "fc" {
		t.Errorf("Expected name=fc, got %s", b.Name())
	}
}

func TestTargetSize(t *testing.T) {
	if got := targetSize(0); got != 10*gib {
		t.Errorf("Expected 10 GiB, got %d", got)
	}
	if got := targetSize(20); got != 20*gib {
		t.Errorf("Expected 20 GiB, got %d", got)
	}
}

func TestImageSize(t *testing.T) {
	cases := map[int64]int64{
		104857600:  1073741824,
		4294967296: 5368709120,
	}
	for in, want := range cases {
		if got := imageSize(in); got != want {
			t.Errorf("imageSize(%d): expected %d, got %d", in, want, got)
		}
	}
}

func TestInodeCount(t *testing.T) {
	cases := []struct {
		entries, size, want int64
	}{
		{0, 1073741824, 65536},
		{100000, 1073741824, 126024},
		{0, 5368709120, 327680},
	}
	for _, c := range cases {
		if got := inodeCount(c.entries, c.size); got != c.want {
			t.Errorf("inodeCount(%d, %d): expected %d, got %d", c.entries, c.size, c.want, got)
		}
	}
}

func TestEstimateContent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("small", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	total, entries, err := estimateContent(dir)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if total != 20480 {
		t.Errorf("Expected 20480 bytes, got %d", total)
	}
	if entries != 4 {
		t.Errorf("Expected 4 entries, got %d", entries)
	}
}

// The container for converting an image also creates the image's volumes.
func TestConvertImageRemovesVolumes(t *testing.T) {
	for _, tc := range []struct {
		name, export string
		wantErr      string
	}{
		{"converted", "tar -cf - -C \"$dir/content\" .", ""},
		{"export fails", "tar -cf - -C \"$dir/content\" .; echo broken >&2; exit 1", "failed to export container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := backendtest.StandIn(t, map[string]string{
				"docker": `
case "$1" in
create) echo c1d2 ;;
export) ` + tc.export + ` ;;
rm) echo "$*" >> "$dir/removed" ;;
esac`,
				"mkfs.ext4": "exit 0",
			})
			if err := os.Mkdir(filepath.Join(dir, "content"), 0o755); err != nil {
				t.Fatal(err)
			}

			b := newTestBackend(t)
			err := b.convertImage(context.Background(), "image", filepath.Join(b.imagesDir(), "image.ext4"))
			if tc.wantErr == "" && err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Expected error %q, got %v", tc.wantErr, err)
			}

			got, err := os.ReadFile(filepath.Join(dir, "removed"))
			if err != nil {
				t.Fatal(err)
			}
			if want := "rm -f -v c1d2\n"; string(got) != want {
				t.Errorf("Expected %q, got %q", want, got)
			}
		})
	}
}

// What a conversion cannot delete can be several GB, so the log names it.
func TestConvertImageReportsLeftovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	for name, tc := range map[string]struct {
		mkfs string // Gets the path of the image as its last argument
		want []string
	}{
		"nothing": {`exit 1`, nil},
		"missing": {`rm "$image"; exit 1`, nil},
		"both":    {`chmod 500 "$(dirname "$image")"; exit 1`, []string{"extract-", "image.ext4.tmp"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := backendtest.StandIn(t, map[string]string{
				"docker":    `case "$1" in create) echo c1d2 ;; export) tar -cf - -C "$dir/content" . ;; esac`,
				"mkfs.ext4": `for image; do :; done; ` + tc.mkfs,
			})
			if err := os.Mkdir(filepath.Join(dir, "content"), 0o755); err != nil {
				t.Fatal(err)
			}
			b := newTestBackend(t)
			var log bytes.Buffer
			b.log = logging.NewWithOutput("warn", &log)
			t.Cleanup(func() { _ = os.Chmod(b.imagesDir(), 0o700) })

			if err := b.convertImage(context.Background(), "image", filepath.Join(b.imagesDir(), "image.ext4")); err == nil {
				t.Error("Expected an error")
			}
			if got := strings.Count(log.String(), "Failed to delete"); got != len(tc.want) {
				t.Errorf("Expected %d warnings, got %q", len(tc.want), log.String())
			}
			for _, path := range tc.want {
				if !strings.Contains(log.String(), filepath.Join(b.imagesDir(), path)) {
					t.Errorf("Expected a warning about %s, got %q", path, log.String())
				}
			}
		})
	}
}

func TestIsImagePath(t *testing.T) {
	for _, image := range []string{"/x/r.ext4", "r.ext4", "/x/rootfs"} {
		if !isImagePath(image) {
			t.Errorf("Expected %s to be an image path", image)
		}
	}
	for _, image := range []string{"ubuntu:22.04", "ghcr.io/o/i:t"} {
		if isImagePath(image) {
			t.Errorf("Expected %s to be an OCI image", image)
		}
	}
}

func TestAllocateIndex(t *testing.T) {
	cases := []struct {
		used []int
		want int
	}{
		{nil, 0},
		{[]int{0, 2}, 1},
		{[]int{0, 1}, 2},
	}
	for _, c := range cases {
		if got := allocateIndex(c.used); got != c.want {
			t.Errorf("allocateIndex(%v): expected %d, got %d", c.used, c.want, got)
		}
	}
}

func TestAddressesFor(t *testing.T) {
	subnet := mustSubnet(t, "172.16.0.0/16")
	cases := []struct {
		index       int
		host, guest string
	}{
		{0, "172.16.0.1", "172.16.0.2"},
		{1, "172.16.0.5", "172.16.0.6"},
	}
	for _, c := range cases {
		host, guest, err := addressesFor(subnet, c.index)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		if host.String() != c.host || guest.String() != c.guest {
			t.Errorf("index %d: expected %s/%s, got %s/%s", c.index, c.host, c.guest, host, guest)
		}
	}

	if _, _, err := addressesFor(subnet, 16384); err == nil {
		t.Error("Expected error for index outside the subnet")
	}
}

func TestMacFor(t *testing.T) {
	if got := macFor(net.ParseIP("172.16.0.2")); got != "06:00:ac:10:00:02" {
		t.Errorf("Expected 06:00:ac:10:00:02, got %s", got)
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"it's": `'it'\''s'`,
		"a b":  "'a b'",
		"":     "''",
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q): expected %s, got %s", in, want, got)
		}
	}
}

func TestVMConfigDefaults(t *testing.T) {
	b := newTestBackend(t)
	m, err := b.newMeta(0)
	if err != nil {
		t.Fatal(err)
	}

	data, err := b.vmConfig(types.InstanceSpec{Name: "r1"}, m)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	var vm vmFile
	if err := json.Unmarshal(data, &vm); err != nil {
		t.Fatal(err)
	}
	if vm.MachineConfig.VCPUCount != 1 || vm.MachineConfig.MemSizeMiB != 1024 {
		t.Errorf("Expected 1 vcpu and 1024 MiB, got %+v", vm.MachineConfig)
	}
}

func TestVMConfig(t *testing.T) {
	b := newTestBackend(t)
	m, err := b.newMeta(0)
	if err != nil {
		t.Fatal(err)
	}

	data, err := b.vmConfig(types.InstanceSpec{Name: "r1", CPUs: 2, MemoryMB: 2048}, m)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	var vm vmFile
	if err := json.Unmarshal(data, &vm); err != nil {
		t.Fatal(err)
	}

	if vm.MachineConfig.VCPUCount != 2 || vm.MachineConfig.MemSizeMiB != 2048 {
		t.Errorf("Expected 2 vcpus and 2048 MiB, got %+v", vm.MachineConfig)
	}
	wantArgs := "console=ttyS0 reboot=k panic=1 pci=off ip=172.16.0.2::172.16.0.1:255.255.255.252:r1:eth0:off"
	if vm.BootSource.BootArgs != wantArgs {
		t.Errorf("Expected boot_args=%q, got %q", wantArgs, vm.BootSource.BootArgs)
	}
	if vm.BootSource.KernelImagePath != "/k" {
		t.Errorf("Expected kernel=/k, got %s", vm.BootSource.KernelImagePath)
	}
	if len(vm.NetworkInterfaces) != 1 || vm.NetworkInterfaces[0].HostDevName != "arvmfc0" || vm.NetworkInterfaces[0].GuestMAC != "06:00:ac:10:00:02" {
		t.Errorf("Unexpected network interfaces: %+v", vm.NetworkInterfaces)
	}
	if len(vm.Drives) != 1 || !vm.Drives[0].IsRootDevice || vm.Drives[0].IsReadOnly || vm.Drives[0].PathOnHost != filepath.Join(b.instanceDir("r1"), "rootfs.ext4") {
		t.Errorf("Unexpected drives: %+v", vm.Drives)
	}
}

func TestVMConfigSpeed(t *testing.T) {
	b := newTestBackend(t)
	m, err := b.newMeta(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		disk, network int
		want          map[string]int64 // Bytes per second of each limiter
	}{
		{0, 0, map[string]int64{}},
		{200, 0, map[string]int64{"rate_limiter": 200_000_000}},
		{0, 100, map[string]int64{"rx_rate_limiter": 12_500_000, "tx_rate_limiter": 12_500_000}},
		{1, 1, map[string]int64{"rate_limiter": 1_000_000, "rx_rate_limiter": 125_000, "tx_rate_limiter": 125_000}},
		{1_000_000_000, 34_000, map[string]int64{"rate_limiter": 1e15, "rx_rate_limiter": 4_250_000_000, "tx_rate_limiter": 4_250_000_000}},
	} {
		data, err := b.vmConfig(types.InstanceSpec{Name: "r1", DiskMBPerSecond: tc.disk, NetworkMbitPerSecond: tc.network}, m)
		if err != nil {
			t.Fatal(err)
		}
		// Read by name, since Firecracker refuses unknown ones
		var vm struct {
			Drives  []map[string]any `json:"drives"`
			Network []map[string]any `json:"network-interfaces"`
		}
		if err := json.Unmarshal(data, &vm); err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		for _, device := range []map[string]any{vm.Drives[0], vm.Network[0]} {
			for name, value := range device {
				if strings.HasSuffix(name, "rate_limiter") {
					got[name] = value
				}
			}
		}
		want := map[string]any{}
		for name, size := range tc.want {
			want[name] = map[string]any{"bandwidth": map[string]any{"size": float64(size), "refill_time": 1000.0}}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Expected %v for %d MB and %d Mbit per second, got %v", want, tc.disk, tc.network, got)
		}
	}
}

// A person's own configuration and keys are not used, and their known hosts not changed.
func TestCommand(t *testing.T) {
	b := &Backend{dataDir: t.TempDir()}
	if _, err := b.Command("r1", []string{"ls"}, true); err == nil {
		t.Error("Expected an error for an unknown instance")
	}
	if err := os.MkdirAll(b.instanceDir("r1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(b.instanceDir("r1"), &meta{GuestIP: "172.16.0.2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Command("r1", []string{"ls"}, true); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "key for the VM") {
		t.Errorf("Expected an error for the missing key, got %v", err)
	}
	if err := os.WriteFile(b.keyPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, terminal := range []bool{true, false} {
		got, err := b.Command("r1", []string{"echo", "it's a"}, terminal)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(got, " ")
		if got[0] != "ssh" || !strings.Contains(text, " -F /dev/null -o IdentitiesOnly=yes ") || slices.Contains(got, "-t") != terminal ||
			!strings.Contains(text, " -i "+b.keyPath()+" ") || !strings.Contains(text, " -o UserKnownHostsFile=/dev/null -o GlobalKnownHostsFile=/dev/null ") ||
			!strings.HasSuffix(text, ` root@172.16.0.2 -- 'echo' 'it'\''s a'`) {
			t.Errorf("Unexpected command with terminal %t: %q", terminal, got)
		}
	}
}

func TestSSHArgs(t *testing.T) {
	got := strings.Join(sshArgs("/k", "172.16.0.2", []string{"bash", "-c", "echo hi"}), " ")
	want := "root@172.16.0.2 -- 'bash' '-c' 'echo hi'"
	if !strings.HasSuffix(got, want) {
		t.Errorf("Expected args to end with %q, got %q", want, got)
	}
	// Without the configuration of the host, nothing is forwarded
	if !strings.HasPrefix(got, "-F /dev/null -o IdentitiesOnly=yes -i /k ") {
		t.Errorf("Expected args to start with an empty configuration and the only key, got %q", got)
	}
}

func TestWriteGuestFileReplacesSymlink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "host-resolv.conf")
	if err := os.WriteFile(outside, []byte("host"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "etc", "resolv.conf")); err != nil {
		t.Fatal(err)
	}

	if err := writeGuestFile(root, "etc/resolv.conf", []byte("guest"), 0o644, 0o755); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	fi, err := os.Lstat(filepath.Join(root, "etc", "resolv.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Error("Expected a regular file in place of the symlink")
	}
	if data, _ := os.ReadFile(outside); string(data) != "host" {
		t.Errorf("Expected outside file unchanged, got %q", data)
	}
}

func TestWriteGuestFileRefusesSymlinkedParent(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "root"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "root", ".ssh")); err != nil {
		t.Fatal(err)
	}

	if err := writeGuestFile(root, "root/.ssh/authorized_keys", []byte("key"), 0o600, 0o700); err == nil {
		t.Error("Expected error for symlinked parent")
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Errorf("Expected outside dir to stay empty, got %d entries", len(entries))
	}
}

func TestWriteGuestFileCreatesParents(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "root"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := writeGuestFile(root, "root/.ssh/authorized_keys", []byte("key"), 0o600, 0o700); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	dirInfo, err := os.Stat(filepath.Join(root, "root", ".ssh"))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("Expected .ssh mode 0700, got %o", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(filepath.Join(root, "root", ".ssh", "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("Expected authorized_keys mode 0600, got %o", fileInfo.Mode().Perm())
	}
}

func TestValidName(t *testing.T) {
	if !validName("arvm-linux-1a2b3c4d") {
		t.Error("Expected arvm-linux-1a2b3c4d to be valid")
	}
	for _, name := range []string{"arvm-Bad_Name-1a2b3c4d", "../x", "a:b", strings.Repeat("a", 64), ""} {
		if validName(name) {
			t.Errorf("Expected %q to be invalid", name)
		}
	}
}

func TestCreateInvalidName(t *testing.T) {
	b := newTestBackend(t)
	_, err := b.Create(context.Background(), types.InstanceSpec{Name: "../x", Image: "/r.ext4"})
	if err == nil || !strings.Contains(err.Error(), "invalid instance name") {
		t.Fatalf("Expected invalid instance name error, got %v", err)
	}
	entries, _ := os.ReadDir(b.dataDir)
	if len(entries) != 0 {
		t.Errorf("Expected nothing created under data_dir, got %d entries", len(entries))
	}
}

func TestE2fsckOK(t *testing.T) {
	for _, code := range []int{0, 1, 2, 3} {
		if !e2fsckOK(code) {
			t.Errorf("Expected exit code %d to be ok", code)
		}
	}
	for _, code := range []int{4, 8} {
		if e2fsckOK(code) {
			t.Errorf("Expected exit code %d to fail", code)
		}
	}
}

func TestParseMeta(t *testing.T) {
	m, err := parseMeta([]byte(`{"index":3,"tap":"arvmfc3","guest_ip":"172.16.0.14","host_ip":"172.16.0.13","pid":42}`))
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if m.Index != 3 || m.Tap != "arvmfc3" || m.GuestIP != "172.16.0.14" || m.PID != 42 {
		t.Errorf("Unexpected meta: %+v", m)
	}
	if _, err := parseMeta([]byte(`{`)); err == nil {
		t.Error("Expected error for invalid JSON")
	}
}

func writeTestMeta(t *testing.T, b *Backend, name string, index int) {
	t.Helper()
	dir := b.instanceDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := b.newMeta(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(dir, m); err != nil {
		t.Fatal(err)
	}
}

func TestAllocate(t *testing.T) {
	b := newTestBackend(t)
	writeTestMeta(t, b, "a", 0)
	writeTestMeta(t, b, "b", 1)

	m, err := b.allocate("c", "aaaaaaaaaaaaaaaa/c")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if m.Index != 2 || m.Tap != "arvmfc2" || m.GuestIP != "172.16.0.10" {
		t.Errorf("Unexpected meta: %+v", m)
	}
	stored, err := readMeta(b.instanceDir("c"))
	if err != nil {
		t.Fatalf("Expected meta.json to be written: %v", err)
	}
	if stored.Index != 2 || stored.Server != "aaaaaaaaaaaaaaaa/c" {
		t.Errorf("Expected stored index 2 and the mark, got %+v", stored)
	}
}

func TestAllocateBadMeta(t *testing.T) {
	b := newTestBackend(t)
	dir := b.instanceDir("a")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := b.allocate("b", ""); err == nil {
		t.Error("Expected error for unparseable meta.json")
	}
	if _, err := os.Stat(b.instanceDir("b")); !os.IsNotExist(err) {
		t.Error("Expected no new instance dir")
	}
}

func TestAllocateSkipsDirWithoutMeta(t *testing.T) {
	b := newTestBackend(t)
	if err := os.MkdirAll(b.instanceDir("removing"), 0o700); err != nil {
		t.Fatal(err)
	}

	m, err := b.allocate("b", "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if m.Index != 0 {
		t.Errorf("Expected index 0, got %d", m.Index)
	}
}

func TestWriteMeta(t *testing.T) {
	dir := t.TempDir()
	if err := writeMeta(dir, &meta{Index: 5, Tap: "arvmfc5", PID: 7}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	m, err := readMeta(dir)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if m.Index != 5 || m.Tap != "arvmfc5" || m.PID != 7 {
		t.Errorf("Unexpected meta: %+v", m)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "meta.json" {
		t.Errorf("Expected only meta.json in dir, got %v", entries)
	}
}

func TestGetMissing(t *testing.T) {
	b := newTestBackend(t)
	_, err := b.Get(context.Background(), "nope")
	if !errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected ErrInstanceNotFound, got %v", err)
	}
	if err := b.Delete(context.Background(), "nope", true); !errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected ErrInstanceNotFound, got %v", err)
	}
}

// Files that an interrupted removal left behind are not forgotten.
func TestDeletePartlyRemoved(t *testing.T) {
	b := newTestBackend(t)
	dir := b.instanceDir("partly")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rootfs.ext4"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(context.Background(), "partly"); err == nil || errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected another error, got %v", err)
	}
	if err := b.Delete(context.Background(), "partly", true); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(context.Background(), "partly"); !errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected ErrInstanceNotFound, got %v", err)
	}
}

// fakeVM is the process of a VM that is not real.
type fakeVM struct {
	pid     int
	looks   int   // How often it is still there when someone looks. Below 0 is always
	killErr error // What sending a signal returns
	killed  []int // The processes that got a signal
}

func (f *fakeVM) use(t *testing.T, vmJSON string) {
	t.Helper()
	kill, read := sendKill, readCmdline
	t.Cleanup(func() { sendKill, readCmdline = kill, read })
	sendKill = func(pid int) error { f.killed = append(f.killed, pid); return f.killErr }
	readCmdline = func(pid int) ([]byte, error) {
		if pid != f.pid || f.looks == 0 {
			return nil, fs.ErrNotExist
		}
		f.looks--
		return []byte("firecracker\x00--config-file\x00" + vmJSON + "\x00"), nil
	}
}

// Without its files, nothing could find a VM that still runs.
func TestDeleteKeepsFilesOfRunningVM(t *testing.T) {
	calls := backendtest.StandIn(t, map[string]string{"ip": `touch "$dir/called"`})
	for name, tc := range map[string]struct {
		killErr error
		want    string
	}{
		"survives":       {nil, "failed to kill the VM's process 4242: it still runs"},
		"cannot be sent": {syscall.EPERM, "failed to kill the VM's process 4242: operation not permitted"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestBackend(t)
			dir := b.instanceDir("vm")
			writeTestMeta(t, b, "vm", 0)
			m, err := readMeta(dir)
			if err != nil {
				t.Fatal(err)
			}
			m.PID = 4242
			vm := &fakeVM{pid: m.PID, looks: -1, killErr: tc.killErr}
			vm.use(t, filepath.Join(dir, "vm.json"))

			// The saved instance does not have the process yet, as after a failed start
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := b.remove(ctx, "vm", m); err == nil || err.Error() != tc.want {
				t.Errorf("Expected error %q, got %v", tc.want, err)
			}
			if err := b.Delete(ctx, "vm", true); err == nil || err.Error() != tc.want {
				t.Errorf("Expected error %q, got %v", tc.want, err)
			}
			if err := b.Stop(ctx, "vm", true); err == nil || err.Error() != tc.want {
				t.Errorf("Expected error %q, got %v", tc.want, err)
			}
			if !slices.Equal(vm.killed, []int{4242, 4242, 4242}) {
				t.Errorf("Expected SIGKILL each time, got %v", vm.killed)
			}
			if _, err := os.Stat(filepath.Join(calls, "called")); err == nil {
				t.Error("Expected the network device to be kept")
			}

			vm.looks = 0
			if err := b.Delete(context.Background(), "vm", true); err != nil {
				t.Errorf("Expected the next deletion to work, got %v", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Expected the files to be gone, got %v", err)
			}
			if err := os.Remove(filepath.Join(calls, "called")); err != nil {
				t.Errorf("Expected the network device to be deleted, got %v", err)
			}
		})
	}
}

// A process that ends just when the time is over is gone.
func TestKill_EndsWithContext(t *testing.T) {
	b := newTestBackend(t)
	vm := &fakeVM{pid: 4242, looks: 2}
	vm.use(t, "/vm.json")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.kill(ctx, 4242, "/vm.json"); err != nil || !slices.Equal(vm.killed, []int{4242}) {
		t.Errorf("Expected the process to be gone after one signal, got %v, %v", err, vm.killed)
	}
}

// A creation that fails late leaves nothing, also if meta.json is damaged. That file would
// keep all others from being created.
func TestCreateFailsWithDamagedMeta(t *testing.T) {
	b := newTestBackend(t)
	b.binary = filepath.Join(t.TempDir(), "missing")
	dir := backendtest.StandIn(t, map[string]string{
		"cp":        `for target; do :; done; : >"$target"`,
		"e2fsck":    "exit 0",
		"resize2fs": "exit 0",
		"mount":     "exit 0",
		// What was written into the disk is not in the directory any more
		"umount": `for mnt; do :; done; mv "$mnt" "$dir/disk" && mkdir "$mnt"`,
		"ip": `echo "$*" >>"$dir/calls"
case "$*" in "link set "*) echo "{" >'` + filepath.Join(b.instanceDir("vm"), "meta.json") + `' ;; esac`,
	})
	if err := os.WriteFile(b.keyPath()+".pub", []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(t.TempDir(), "image.ext4")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Create(context.Background(), types.InstanceSpec{Name: "vm", Image: image, DiskGB: 1}); err == nil || !strings.Contains(err.Error(), "failed to start firecracker") {
		t.Fatalf("Expected the error of the start, got %v", err)
	}
	if _, err := os.Stat(b.instanceDir("vm")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected the files to be gone, got %v", err)
	}
	m, err := b.allocate("next", "")
	if err != nil || m.Index != 0 {
		t.Fatalf("Expected the next instance to get the first subnet, got %+v, %v", m, err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || !strings.HasSuffix(string(calls), "link set "+m.Tap+" up\nlink del "+m.Tap+"\n") {
		t.Errorf("Expected the network device to be deleted, got %q, %v", calls, err)
	}
}

func TestDeleteChecksName(t *testing.T) {
	b := newTestBackend(t)
	kept := filepath.Join(b.instanceDir("other"), "meta.json")
	if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", ".", "..", "../instances", "a/../other"} {
		if err := b.Delete(context.Background(), name, true); err == nil || errors.Is(err, types.ErrInstanceNotFound) {
			t.Errorf("Expected an error for %q, got %v", name, err)
		}
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("Expected other instances to be kept for %q, got %v", name, err)
		}
	}
}

func TestAlive(t *testing.T) {
	if alive(0, "/any/vm.json") {
		t.Error("Expected pid 0 not to be alive")
	}
}

func TestCmdlineMatches(t *testing.T) {
	cmdline := []byte("firecracker\x00--config-file\x00/d/i/a/vm.json\x00--no-api\x00")
	if !cmdlineMatches(cmdline, "/d/i/a/vm.json") {
		t.Error("Expected cmdline to match its own vm.json")
	}
	for _, path := range []string{"/d/i/b/vm.json", "/d/i/a/vm"} {
		if cmdlineMatches(cmdline, path) {
			t.Errorf("Expected cmdline not to match %s", path)
		}
	}
	if cmdlineMatches(nil, "/d/i/a/vm.json") {
		t.Error("Expected empty cmdline not to match")
	}
	if cmdlineMatches([]byte("firecracker\x00/d/i/a/vm.json\x00"), "/d/i/a/vm.json") {
		t.Error("Expected cmdline without --config-file not to match")
	}
}

const testConsoleLimit = 1024

// writeConsoleLog creates an instance directory with a console log.
func writeConsoleLog(t *testing.T, b *Backend, name string, size int) string {
	t.Helper()
	if err := os.MkdirAll(b.instanceDir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(b.instanceDir(name), "console.log")
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitForSize(t *testing.T, path string, want int64) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Expected %s to have %d bytes, got %d", path, want, fi.Size())
		}
	}
}

func TestLimitConsoleLogs_RunningVM(t *testing.T) {
	b := newTestBackend(t)
	path := writeConsoleLog(t, b, "vm", 0)

	// Stands in for Firecracker, and writes the rest once told to
	proceed := filepath.Join(t.TempDir(), "proceed")
	b.binary = filepath.Join(t.TempDir(), "firecracker")
	script := "#!/bin/sh\nhead -c 2048 /dev/zero\nwhile [ ! -e '" + proceed + "' ]; do sleep 0.05; done\nprintf after\n"
	if err := os.WriteFile(b.binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &meta{}
	if err := b.launch(b.instanceDir("vm"), m); err != nil {
		t.Fatal(err)
	}
	// It is the leader of its own process group
	t.Cleanup(func() { _ = syscall.Kill(-m.PID, syscall.SIGKILL) })
	waitForSize(t, path, 2048)

	b.limitConsoleLogs(testConsoleLimit)
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForSize(t, path, 5)
	if got, err := os.ReadFile(path); err != nil || string(got) != "after" {
		t.Errorf("Expected %q, got %q and %v", "after", got, err)
	}
}

func TestLimitConsoleLogs_KeepsSmallLog(t *testing.T) {
	b := newTestBackend(t)
	path := writeConsoleLog(t, b, "vm", testConsoleLimit)
	b.limitConsoleLogs(testConsoleLimit)
	waitForSize(t, path, testConsoleLimit)
}

func TestLimitConsoleLogs_AllInstances(t *testing.T) {
	b := newTestBackend(t)
	first, second := writeConsoleLog(t, b, "vm1", 2048), writeConsoleLog(t, b, "vm2", 2048)
	b.limitConsoleLogs(testConsoleLimit)
	waitForSize(t, first, 0)
	waitForSize(t, second, 0)
}

func TestLimitConsoleLogs_Errors(t *testing.T) {
	var out bytes.Buffer
	b := newTestBackend(t)
	b.log = logging.NewWithOutput("debug", &out)

	// No instances directory
	b.limitConsoleLogs(testConsoleLimit)

	// An instance without a log
	if err := os.MkdirAll(b.instanceDir("vm0"), 0o700); err != nil {
		t.Fatal(err)
	}
	b.limitConsoleLogs(testConsoleLimit)
	if out.Len() != 0 {
		t.Errorf("Expected no log entries, got %s", out.String())
	}

	if os.Geteuid() == 0 {
		t.Skip("root can change every file")
	}
	first, second := writeConsoleLog(t, b, "vm1", 2048), writeConsoleLog(t, b, "vm2", 2048)
	if err := os.Chmod(first, 0o400); err != nil {
		t.Fatal(err)
	}
	b.limitConsoleLogs(testConsoleLimit)
	waitForSize(t, second, 0)
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"name":"vm1"`) {
		t.Errorf("Expected one log entry for vm1, got %s", got)
	}
}

func TestMaintain(t *testing.T) {
	// start checks in the background until the test ends
	start := func(t *testing.T, b *Backend, interval time.Duration) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.maintain(ctx, testConsoleLimit, interval)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
	}

	t.Run("checks at the start", func(t *testing.T) {
		b := newTestBackend(t)
		path := writeConsoleLog(t, b, "vm", 2048)
		start(t, b, time.Hour)
		waitForSize(t, path, 0)
	})

	t.Run("repeats", func(t *testing.T) {
		b := newTestBackend(t)
		path := writeConsoleLog(t, b, "vm", 2048)
		start(t, b, 5*time.Millisecond)
		waitForSize(t, path, 0)
		if err := os.WriteFile(path, make([]byte, 2048), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForSize(t, path, 0)
	})
}

// running reports whether a process exists.
func running(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// launchStandIn launches a VM whose process runs until it gets SIGKILL. If
// writable is false, its process ID cannot be saved. runs is whether the process
// exists as soon as launch returns.
func launchStandIn(t *testing.T, b *Backend, writable bool) (m *meta, runs bool, err error) {
	t.Helper()
	b.binary = filepath.Join(t.TempDir(), "firecracker")
	if err := os.WriteFile(b.binary, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestMeta(t, b, "vm", 0)
	writeConsoleLog(t, b, "vm", 0)
	dir := b.instanceDir("vm")
	if !writable {
		if os.Geteuid() == 0 {
			t.Skip("root can write to every directory")
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(dir, 0o700) }()
	}

	// The process inherits this
	signal.Ignore(syscall.SIGTERM)
	defer signal.Reset(syscall.SIGTERM)

	if m, err = readMeta(dir); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = b.launch(dir, m)
		runs = m.PID > 0 && running(m.PID)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Expected launch to return")
	}
	if runs {
		t.Cleanup(func() { _ = syscall.Kill(m.PID, syscall.SIGKILL) })
	}
	return m, runs, err
}

func TestLaunch_CannotSave(t *testing.T) {
	b := newTestBackend(t)
	m, runs, err := launchStandIn(t, b, false)
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "failed to write meta") {
		t.Errorf("Expected the error of saving, got %v", err)
	}
	if m.PID <= 0 || runs {
		t.Errorf("Expected process %d to have been started and stopped", m.PID)
	}

	// Deleting the instance also deletes its network device
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ip"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := b.Delete(context.Background(), "vm", true); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if _, err := os.Stat(b.instanceDir("vm")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected the directory to be gone, got %v", err)
	}
}

func TestLaunch_Saves(t *testing.T) {
	b := newTestBackend(t)
	m, runs, err := launchStandIn(t, b, true)
	if err != nil {
		t.Fatal(err)
	}
	if !runs {
		t.Errorf("Expected process %d to run", m.PID)
	}
	stored, err := readMeta(b.instanceDir("vm"))
	if err != nil || stored.PID != m.PID || stored.StartedAt.IsZero() {
		t.Errorf("Expected process %d to be saved, got %+v and %v", m.PID, stored, err)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestCloudInitFiles(t *testing.T) {
	spec := types.InstanceSpec{Name: "runner"}
	if files, err := cloudInitFiles(spec); len(files) != 0 || err != nil {
		t.Errorf("Expected no files without user data, got %v and %v", files, err)
	}

	spec.UserData = filepath.Join(t.TempDir(), "user-data.yaml")
	if _, err := cloudInitFiles(spec); err == nil || !strings.Contains(err.Error(), "failed to read user_data") {
		t.Errorf("Expected an error for a missing file, got %v", err)
	}

	if err := os.WriteFile(spec.UserData, []byte("#cloud-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := cloudInitFiles(spec)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.path] = f.data
	}
	want := map[string]string{
		"etc/cloud/cloud.cfg.d/99-arvm.cfg":    cloudInitConfig,
		"var/lib/cloud/seed/nocloud/meta-data": "instance-id: runner\nlocal-hostname: runner\n",
		"var/lib/cloud/seed/nocloud/user-data": "#cloud-config\n",
	}
	if !maps.Equal(got, want) {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

// soon fails the test if f does not return long before a hanging command ends.
func soon(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Expected the call to return")
	}
}

func TestStoppedCommandsReturn(t *testing.T) {
	// A failed creation deletes the network device of this name, which can be a real one
	backendtest.StandIn(t, map[string]string{"ip": "exit 0"})
	spec := types.InstanceSpec{Name: "vm", Image: filepath.Join(t.TempDir(), "image.ext4")}
	if err := os.WriteFile(spec.Image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("Initialize", func(t *testing.T) {
		b := newTestBackend(t)
		backendtest.CheckStops(t, []string{"firecracker"}, map[string]func(ctx context.Context) error{"Initialize": b.Initialize})
	})
	t.Run("Create", func(t *testing.T) {
		b := newTestBackend(t)
		backendtest.CheckStops(t, []string{"cp"}, map[string]func(ctx context.Context) error{
			"Create": func(ctx context.Context) error { _, err := b.Create(ctx, spec); return err },
		})
	})
	t.Run("Create from an image", func(t *testing.T) {
		b := newTestBackend(t)
		backendtest.CheckStops(t, []string{"docker"}, map[string]func(ctx context.Context) error{
			"Create": func(ctx context.Context) error {
				_, err := b.Create(ctx, types.InstanceSpec{Name: "vm", Image: "image"})
				return err
			},
			"exportTo": func(ctx context.Context) error { return exportTo(ctx, "c1d2", t.TempDir()) },
		})
	})
	t.Run("Delete", func(t *testing.T) {
		b := newTestBackend(t)
		writeTestMeta(t, b, "vm", 0)
		backendtest.CheckStops(t, []string{"ip"}, map[string]func(ctx context.Context) error{
			"Delete": func(ctx context.Context) error { return b.Delete(ctx, "vm", true) },
		})
		if _, err := b.Get(context.Background(), "vm"); err != nil {
			t.Errorf("Expected the instance to be kept until it is deleted, got %v", err)
		}
	})
}

func TestOutputLimits(t *testing.T) {
	b := newTestBackend(t)
	backendtest.CheckLimit(t, "firecracker", "--version", 1, func(ctx context.Context) error { _, err := b.checkHost(ctx); return err })
	backendtest.CheckLimit(t, "docker", "create", 1, func(ctx context.Context) error { return b.convertImage(ctx, "image", filepath.Join(t.TempDir(), "x")) })
	backendtest.CheckLimit(t, "docker", "image", 1, func(ctx context.Context) error { _, err := imageID(ctx, "image"); return err })
}

// Waiting for another runner's conversion of an image ends with the runner's own
// limit.
func TestWaitingForConversionEnds(t *testing.T) {
	dir := backendtest.StandIn(t, map[string]string{"docker": `
case "$1" in
image) echo sha256:abc ;;
create) touch "$dir/converting"; exec sleep 60 ;;
esac`})
	b := newTestBackend(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := b.resolveImage(ctx, "image"); first <- err }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "converting")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Expected the first conversion to start")
		}
	}

	// Its own docker image inspect takes part of the time, so only the lock's error
	// shows that it waited
	soon(t, func() {
		limited, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := b.resolveImage(limited, "image")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "wait for the conversion") {
			t.Errorf("Expected the wait to end, got %v", err)
		}
	})
	if len(first) > 0 {
		t.Error("Expected the first conversion to go on")
	}
	cancel()
	soon(t, func() {
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Errorf("Expected the context's error, got %v", err)
		}
	})
	if len(b.imageLock("sha256:abc")) > 0 {
		t.Error("Expected the lock to be released")
	}
}

func TestCleanupIsLimited(t *testing.T) {
	backendtest.StandIn(t, map[string]string{
		"docker": `
case "$1" in
image) echo sha256:abc ;;
create) echo c1d2 ;;
export) echo broken >&2; exit 1 ;;
rm) exec sleep 60 ;;
esac`,
		"ip": "exec sleep 60",
	})
	b := newTestBackend(t)
	if b.cleanupLimit != time.Minute {
		t.Errorf("Expected a limit of a minute, got %s", b.cleanupLimit)
	}
	b.cleanupLimit = 100 * time.Millisecond
	soon(t, func() {
		_, err := b.Create(context.Background(), types.InstanceSpec{Name: "vm", Image: "image"})
		if err == nil || !strings.Contains(err.Error(), "container") {
			t.Errorf("Expected the error of the export, got %v", err)
		}
	})
	// What could not be cleaned up is still known, so that it can be deleted
	if _, err := b.Get(context.Background(), "vm"); err != nil {
		t.Errorf("Expected the instance to be kept, got %v", err)
	}
}

// A creation that reached its limit still cleans up.
func TestCleanupAfterContextEnded(t *testing.T) {
	dir := backendtest.StandIn(t, map[string]string{
		"docker": `
case "$1" in
image) echo sha256:abc ;;
create) echo c1d2 ;;
export) touch "$dir/exporting"; exec sleep 60 ;;
rm) echo "$*" >>"$dir/removed" ;;
esac`,
		"ip": `echo "$*" >>"$dir/removed"`,
	})
	b := newTestBackend(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(dir, "exporting")); err == nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	soon(t, func() {
		if _, err := b.Create(ctx, types.InstanceSpec{Name: "vm", Image: "image"}); !errors.Is(err, context.Canceled) {
			t.Errorf("Expected the context's error, got %v", err)
		}
	})
	removed, err := os.ReadFile(filepath.Join(dir, "removed"))
	if want := "rm -f -v c1d2\nlink del arvmfc0\n"; err != nil || string(removed) != want {
		t.Errorf("Expected %q, got %q, %v", want, removed, err)
	}
	if _, err := b.Get(context.Background(), "vm"); !errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected the instance to be gone, got %v", err)
	}
}

// A VM must not start while its disk is still mounted on the host.
func TestInjectFilesUnmounts(t *testing.T) {
	for name, tc := range map[string]struct {
		mount, umount string
		want          string
	}{
		"works":        {"exit 0", "exit 0", ""},
		"umount fails": {"exit 0", "exit 32", "failed to unmount rootfs"},
		"umount hangs": {"exit 0", "exec sleep 60", "failed to unmount rootfs"},
		"stopped":      {`touch "$dir/mounting"; exec sleep 60`, "exit 0", "failed to mount rootfs"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := backendtest.StandIn(t, map[string]string{"mount": tc.mount, "umount": `touch "$dir/unmounted"; ` + tc.umount})
			b := newTestBackend(t)
			b.cleanupLimit = 5 * time.Second
			if err := os.WriteFile(b.keyPath()+".pub", []byte("key"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if _, err := os.Stat(filepath.Join(dir, "mounting")); err == nil {
						cancel()
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			soon(t, func() {
				err := b.injectFiles(ctx, t.TempDir(), "rootfs.ext4", types.InstanceSpec{Name: "vm"})
				if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("Expected error %q, got %v", tc.want, err)
				}
			})
			if _, err := os.Stat(filepath.Join(dir, "unmounted")); err != nil {
				t.Errorf("Expected umount to run, got %v", err)
			}
		})
	}
}

// An instance whose disk is still mounted is only deleted once it no longer is.
func TestDeleteUnmounts(t *testing.T) {
	// The file stands in for the mount, since it also keeps the directory from being
	// removed
	const unmount = `for mnt; do :; done; rm "$mnt/guest-file"`
	for name, tc := range map[string]struct {
		umount  string
		want    string // Commands
		deleted bool
	}{
		"works": {unmount, "umount mnt\n", true},
		"busy":  {`[ "$1" = -l ] || exit 32; ` + unmount, "umount mnt\numount -l mnt\n", true},
		"hangs": {`[ "$1" = -l ] || exec sleep 60; ` + unmount, "umount mnt\numount -l mnt\n", true},
		"fails": {"exit 32", "umount mnt\numount -l mnt\n", false},
		"lies":  {"exit 0", "umount mnt\n", false},
	} {
		for _, meta := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s meta=%v", name, meta), func(t *testing.T) {
				dir := backendtest.StandIn(t, map[string]string{
					"umount": `for arg; do [ "$arg" = -l ] && lazy="-l "; done; echo "umount ${lazy}mnt" >>"$dir/calls"; ` + tc.umount,
					"ip":     "exit 0",
				})
				b := newTestBackend(t)
				// Long enough for a busy machine. Only the case that hangs waits for half of it
				b.cleanupLimit = 30 * time.Second
				if name == "hangs" {
					b.cleanupLimit = 3 * time.Second
				}
				mnt := mountPoint(b.instanceDir("vm"))
				if meta {
					writeTestMeta(t, b, "vm", 0)
				}
				if err := os.MkdirAll(mnt, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(mnt, "guest-file"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				soon(t, func() {
					if err := b.Delete(context.Background(), "vm", true); (err == nil) != tc.deleted {
						t.Errorf("Expected deleted=%v, got %v", tc.deleted, err)
					}
				})
				if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || string(calls) != tc.want {
					t.Errorf("Expected %q, got %q, %v", tc.want, calls, err)
				}
				_, err := b.Get(context.Background(), "vm")
				if errors.Is(err, types.ErrInstanceNotFound) != tc.deleted {
					t.Errorf("Expected deleted=%v, got %v", tc.deleted, err)
				}
				if _, err := os.Stat(filepath.Join(mnt, "guest-file")); (err == nil) == tc.deleted {
					t.Errorf("Expected files behind a mount to be kept, got %v", err)
				}
			})
		}
	}
}

// An empty mount point needs no umount, since nothing is mounted there.
func TestDeleteWithoutMount(t *testing.T) {
	dir := backendtest.StandIn(t, map[string]string{"umount": `touch "$dir/called"`, "ip": "exit 0"})
	b := newTestBackend(t)
	writeTestMeta(t, b, "vm", 0)
	if err := os.Mkdir(mountPoint(b.instanceDir("vm")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(context.Background(), "vm", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "called")); err == nil {
		t.Error("Expected umount not to run")
	}
}

// The tools can cause errors of any length.
func TestLongErrors(t *testing.T) {
	// More than arvm keeps while a command runs
	const long = "{ head -c 3000000 /dev/zero | tr '\\0' x; echo ' the reason'; } >&2; exit 8"
	image := filepath.Join(t.TempDir(), "image")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"docker": func() error { return exportTo(t.Context(), "cid", t.TempDir()) },
		"tar":    func() error { return exportTo(t.Context(), "cid", t.TempDir()) },
		"e2fsck": func() error { return growRootfs(t.Context(), image, 1) },
		"ip":     func() error { return deleteTap(t.Context(), "tap") },
		"mount":  func() error { return run(t.Context(), "mount") },
	} {
		t.Run(name, func(t *testing.T) {
			scripts := map[string]string{"docker": "exit 0", "tar": "cat >/dev/null"}
			scripts[name] = long
			backendtest.StandIn(t, scripts)
			backendtest.CheckLongError(t, name, 8, call())
		})
	}
}

func TestList(t *testing.T) {
	b := newTestBackend(t)
	if got, err := b.List(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("Expected nothing without a directory, got %v and %v", got, err)
	}

	const mark = "aaaaaaaaaaaaaaaa/marked"
	m, err := b.allocate("marked", mark)
	if err != nil {
		t.Fatal(err)
	}
	writeTestMeta(t, b, "other", 1)
	other, err := readMeta(b.instanceDir("other"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"partly", "unreadable", "Invalid_name"} {
		if err := os.Mkdir(b.instanceDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b.instanceDir("unreadable"), "meta.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := b.List(t.Context())
	if err == nil || !strings.Contains(err.Error(), "unreadable") || strings.Contains(err.Error(), "partly") {
		t.Errorf("Expected an error that only names the unreadable VM, got %v", err)
	}
	backendtest.CheckListed(t, got, []types.ListedInstance{
		{ID: "marked", Name: "marked", Mark: mark, CreatedAt: m.CreatedAt},
		{ID: "other", Name: "other", CreatedAt: other.CreatedAt},
		{ID: "partly", Name: "partly"},
	})

	// It disappeared after its directory was listed
	if got, err := b.listed("gone"); got != nil || err != nil {
		t.Errorf("Expected nothing, got %v and %v", got, err)
	}
}

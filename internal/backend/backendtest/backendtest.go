// Package backendtest provides a shared lifecycle check for backend
// integration tests. It is only imported by test files.
package backendtest

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Options configures a lifecycle run.
type Options struct {
	// Spec is the instance to create. Spec.Name is also checked as the hostname.
	Spec types.InstanceSpec
	// CreateTimeout bounds Create, which may download images. Default 10m.
	CreateTimeout time.Duration
	// ReadyTimeout bounds each WaitForReady. Default 3m.
	ReadyTimeout time.Duration
	// CheckLogs asserts that GetLogs succeeds.
	CheckLogs bool
	// LogContains, when set, must appear in the logs. Implies CheckLogs.
	LogContains string
	// CheckNetwork opens an outbound TCP connection from the instance.
	CheckNetwork bool
	// AfterReady runs backend specific checks while the instance runs.
	AfterReady func(t *testing.T)
	// BeforeDelete runs before the instance is deleted, also on failure, for
	// example to keep console logs.
	BeforeDelete func(t *testing.T)
	// AfterDelete runs backend specific checks once the instance is deleted.
	AfterDelete func(t *testing.T)
}

// RequireEnv returns an environment variable or skips the test.
func RequireEnv(t *testing.T, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Skipf("%s is not set", key)
	}
	return v
}

// MustExec runs a command in an instance and returns its trimmed stdout,
// failing the test on an error or non-zero exit code.
func MustExec(t *testing.T, b types.Backend, id string, cmd ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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

// MustExecInt runs a command in an instance and returns the number it prints.
func MustExecInt(t *testing.T, b types.Backend, id string, cmd ...string) int64 {
	t.Helper()
	output := MustExec(t, b, id, cmd...)
	n, err := strconv.ParseInt(output, 10, 64)
	if err != nil {
		t.Fatalf("Expected a number from %q, got %q", cmd, output)
	}
	return n
}

// CheckCPUsAndMemory checks that an instance sees the CPUs and memory of its spec.
func CheckCPUsAndMemory(t *testing.T, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	if got := MustExecInt(t, b, spec.Name, "nproc"); got != int64(spec.CPUs) {
		t.Errorf("Expected %d CPUs, got %d", spec.CPUs, got)
	}
	// A VM's kernel keeps some memory for itself
	limit := int64(spec.MemoryMB) * 1024
	if got := MustExecInt(t, b, spec.Name, "awk", "/^MemTotal:/ {print $2}", "/proc/meminfo"); got > limit || got < limit*3/4 {
		t.Errorf("Expected about %d KiB of memory, got %d KiB", limit, got)
	}
}

// usageRunner stands in for a runner. Its job holds 200 MB of memory, writes a file of
// 300 MB, which stays in the cache, and keeps a CPU busy. Writing takes longer with a limit
// for the disk's speed, so the CPU's time counts from after it.
const usageRunner = `sleep 6
/root/` + jobusage.Worker + ` -c 'x=$(head -c 200000000 /dev/zero | tr "\0" a)
dd if=/dev/zero of=/root/big bs=1M count=300
sync
end=$((SECONDS + 8))
while [ $SECONDS -lt $end ]; do :; done'
`

// CheckUsage checks what jobusage.Script measures in an instance. CPU time and memory may be
// unknown if optional is set.
func CheckUsage(t *testing.T, b types.Backend, name string, optional bool) {
	t.Helper()
	kind := jobusage.Kind(b.Type())
	MustExec(t, b, name, "bash", "-c", `cp /bin/bash /root/`+jobusage.Worker+`
nohup bash -c "$5" </dev/null >/dev/null 2>&1 &
`+jobusage.Start+jobusage.Worker+` &`, "start", "", "", "", kind, usageRunner)

	const measuring = `for c in /proc/[0-9]*/cmdline; do
  if tr "\0" " " <"$c" 2>/dev/null | grep -q "[ ]arvm-usage "; then exit 0; fi
done; echo ended`
	for end := time.Now().Add(2 * time.Minute); MustExec(t, b, name, "bash", "-c", measuring) == ""; time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatal("Expected the script to end after the runner")
		}
	}
	if got := MustExec(t, b, name, "stat", "-c", "%a %U", filepath.Dir(jobusage.Path), jobusage.Path); got != "700 root\n600 root" {
		t.Errorf("Expected that only root can use the file, got %q", got)
	}
	line := MustExec(t, b, name, "cat", jobusage.Path)
	t.Logf("The job used %s", line)
	MustExec(t, b, name, "rm", "-f", "/root/big")

	got := jobusage.Parse(line)
	const mb = 1 << 20
	check := func(what string, n sql.NullInt64, optional bool, low, high int64) {
		t.Helper()
		if !n.Valid && optional {
			t.Logf("The %s is not known", what)
		} else if !n.Valid || n.Int64 < low || n.Int64 > high {
			t.Errorf("Expected between %d and %d for the %s, got %s", low, high, what, line)
		}
	}
	check("CPU time", got.CPU, optional, 4e6, 60e6)
	if kind == "vm" {
		check("memory", got.Memory, optional, 190*mb, 1200*mb)
		check("disk", got.Disk, false, 290*mb, 400*mb)
		return
	}
	check("memory", got.Memory, optional, 190*mb, 480*mb)
	if got.Disk.Valid {
		t.Errorf("Expected no disk of a container, got %s", line)
	}
}

// CheckRootFilesystem checks that an instance's root filesystem fills the disk
// of its spec, apart from the space that boot partitions and metadata take.
func CheckRootFilesystem(t *testing.T, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	disk := int64(spec.DiskGB) * 1024 * 1024
	if got := MustExecInt(t, b, spec.Name, "sh", "-c", "df -k / | tail -1 | awk '{print $2}'"); got > disk || got < disk*3/4 {
		t.Errorf("Expected a root filesystem of about %d KiB, got %d KiB", disk, got)
	}
}

// Finder looks for a network or a profile on the host of a backend.
type Finder interface {
	types.Backend
	Find(ctx context.Context, setting types.InstanceSetting, name string) error
}

// Names of the network and the profile of WithResources.
const (
	testNetwork = "arvmit0"
	testProfile = "arvm-it"
)

// WithResources creates a network and a profile with incus or lxc for a spec, and checks
// that the backend finds them. They are deleted after the test.
func WithResources(t *testing.T, tool string, b Finder, spec types.InstanceSpec) types.InstanceSpec {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		if output, err := exec.Command(tool, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %q: %v, output: %s", tool, args, err, output)
		}
	}
	find := func(want bool) {
		t.Helper()
		for setting, name := range map[types.InstanceSetting]string{types.SettingNetwork: testNetwork, types.SettingProfiles: testProfile} {
			if err := b.Find(t.Context(), setting, name); (err == nil) != want || err != nil && !strings.Contains(err.Error(), "not found") {
				t.Errorf("Expected found=%t for %s %s, got %v", want, setting, name, err)
			}
		}
	}

	find(false)
	run("network", "create", testNetwork)
	t.Cleanup(func() { run("network", "delete", testNetwork) })
	run("profile", "create", testProfile)
	t.Cleanup(func() { run("profile", "delete", testProfile) })
	run("profile", "set", testProfile, "user.arvm-test", "1")
	find(true)
	spec.Network, spec.Profiles = testNetwork, []string{"default", testProfile}
	return spec
}

// CheckResources checks that an instance uses what WithResources created.
func CheckResources(t *testing.T, tool string, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	expanded, err := exec.Command(tool, "config", "show", spec.Name, "--expanded").Output()
	if err != nil {
		t.Fatalf("%s config show: %v", tool, err)
	}
	for _, want := range []string{`user.arvm-test: "1"`, "network: " + testNetwork} {
		if !strings.Contains(string(expanded), want) {
			t.Errorf("Expected %q in the configuration, got:\n%s", want, expanded)
		}
	}
	address, err := exec.Command(tool, "network", "get", testNetwork, "ipv4.address").Output()
	if err != nil {
		t.Fatalf("%s network get: %v", tool, err)
	}
	subnet, err := netip.ParsePrefix(strings.TrimSpace(string(address)))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := b.Get(t.Context(), spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	if ip, err := netip.ParseAddr(instance.IPAddress); err != nil || !subnet.Contains(ip) {
		t.Errorf("Expected an address in %s, got %q", subnet, instance.IPAddress)
	}
}

// Limits of the speed for specs whose instances CheckDiskSpeed and CheckNetworkLimit
// check. They are far below the speed of any host.
const (
	TestDiskMBPerSecond      = 20
	TestNetworkMbitPerSecond = 80
)

// CheckDiskSpeed checks that writing to the disk of an instance takes at least the time
// that its limit allows. A slow host only makes it longer.
func CheckDiskSpeed(t *testing.T, b types.Backend, name string) {
	t.Helper()
	start := time.Now()
	MustExec(t, b, name, "dd", "if=/dev/zero", "of=/root/speed", "bs=1M", "count=120", "oflag=direct")
	took := time.Since(start)
	MustExec(t, b, name, "rm", "/root/speed")
	// These are 125 MB. Firecracker lets the amount of two seconds through at once
	if took < 4*time.Second {
		t.Errorf("Expected writing 125 MB with %d MB/s to take at least 4s, took %s", TestDiskMBPerSecond, took)
	}
}

// CheckNetworkLimit checks that the host limits both directions of an instance's device
// eth0. tool is incus or lxc.
func CheckNetworkLimit(t *testing.T, tool, name string) {
	t.Helper()
	output, err := exec.Command(tool, "config", "get", name, "volatile.eth0.host_name").Output()
	if err != nil {
		t.Fatalf("%s config get: %v", tool, err)
	}
	device := strings.TrimSpace(string(output))
	want := fmt.Sprintf("rate %dMbit", TestNetworkMbitPerSecond)
	for _, args := range [][]string{
		{"class", "show", "dev", device},                     // To the instance
		{"filter", "show", "dev", device, "parent", "ffff:"}, // From the instance
	} {
		if output, err := exec.Command("tc", args...).CombinedOutput(); err != nil || !strings.Contains(string(output), want) {
			t.Errorf("Expected %q from tc %q, got %v, output: %s", want, args, err, output)
		}
	}
}

// Delete deletes an instance at the end of a test. The test fails if that does not work,
// unless the instance does not exist.
func Delete(t *testing.T, b types.Backend, name string) {
	t.Helper()
	err := b.Delete(context.Background(), name, true)
	if err == nil {
		return
	}
	if _, getErr := b.Get(context.Background(), name); !errors.Is(getErr, types.ErrInstanceNotFound) {
		t.Errorf("Failed to delete %s: %v", name, err)
	}
}

// CheckNetworkRefused checks that an instance is not created with a limit for a network
// that knows none, and that the error names the setting.
func CheckNetworkRefused(t *testing.T, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	// Networks that the tools do not manage become macvlan devices
	const link = "arvmit1"
	if output, err := exec.Command("ip", "link", "add", link, "type", "dummy").CombinedOutput(); err != nil {
		t.Fatalf("ip link add: %v, output: %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", link).Run() })
	t.Cleanup(func() { Delete(t, b, spec.Name) })
	spec.Network = link

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	_, err := b.Create(ctx, spec)
	if err == nil || !strings.Contains(err.Error(), "network_mbit_per_second needs a network device of the type") {
		t.Errorf("Expected an error about network_mbit_per_second, got %v", err)
	}
}

// CheckDiskTooSmall checks that creating an instance with a disk smaller than
// its image fails with an error that names disk_gb.
func CheckDiskTooSmall(t *testing.T, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	spec.DiskGB = 1
	t.Cleanup(func() { Delete(t, b, spec.Name) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	_, err := b.Create(ctx, spec)
	if err == nil || !strings.Contains(err.Error(), "disk_gb: 1 is too small") {
		t.Errorf("Expected an error about disk_gb, got %v", err)
	}
}

// CheckUserData checks that an instance has the package and file from its user
// data once it is ready, and that one whose cloud-init fails is not created.
func CheckUserData(t *testing.T, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	name := spec.Name
	t.Run("user data", func(t *testing.T) {
		spec.Name = name + "-ok"
		create(t, b, spec, `#cloud-config
package_update: true
packages:
  - hello
write_files:
  - path: /root/user-data.txt
    content: from user data
`, "")
		WaitReady(t, b, spec.Name, 5*time.Minute)
		if got := MustExec(t, b, spec.Name, "cat", "/root/user-data.txt"); got != "from user data" {
			t.Errorf("Expected the file from the user data, got %q", got)
		}
		MustExec(t, b, spec.Name, "hello")
		// cloud-init must leave the network working
		MustExec(t, b, spec.Name, "timeout", "10", "bash", "-c", "exec 3<>/dev/tcp/1.1.1.1/53")
	})
	t.Run("failing user data", func(t *testing.T) {
		spec.Name = name + "-fail"
		create(t, b, spec, "#cloud-config\nruncmd:\n  - exit 3\n", "cloud-init failed with exit code 1")
	})
}

// CheckNoCloudInit checks that user data is refused for an image without
// cloud-init.
func CheckNoCloudInit(t *testing.T, b types.Backend, spec types.InstanceSpec) {
	t.Helper()
	create(t, b, spec, "#cloud-config\npackage_update: true\n", "the image does not contain cloud-init")
}

// create creates an instance with user data, and deletes it after the test.
// With wantErr, creating it must fail with an error that contains it.
func create(t *testing.T, b types.Backend, spec types.InstanceSpec, userData, wantErr string) {
	t.Helper()
	spec.UserData = filepath.Join(t.TempDir(), "user-data.yaml")
	if err := os.WriteFile(spec.UserData, []byte(userData), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Delete(t, b, spec.Name) })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, err := b.Create(ctx, spec)
	if wantErr == "" && err != nil {
		t.Fatalf("Create: %v", err)
	}
	if wantErr != "" && err == nil {
		// Without this, nobody can tell later what cloud-init did. Other files there have
		// the complete user data
		result, execErr := b.Exec(ctx, spec.Name, []string{"sh", "-c", "cloud-init status --long; tail -n +1 /run/cloud-init/status.json /run/cloud-init/result.json"}, nil)
		t.Fatalf("Expected an error with %q, got none. cloud-init says: %+v, %v", wantErr, result, execErr)
	}
	if wantErr != "" && !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("Expected an error with %q, got %v", wantErr, err)
	}
}

// WaitReady waits for an instance to be ready.
func WaitReady(t *testing.T, b types.Backend, id string, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Minute)
	defer cancel()
	if err := b.WaitForReady(ctx, id, timeout); err != nil {
		t.Fatalf("WaitForReady: %v", err)
	}
}

// Status returns an instance's status.
func Status(t *testing.T, b types.Backend, id string) types.InstanceStatus {
	t.Helper()
	instance, err := b.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return instance.Status
}

// checkCommand runs the command that a person uses, with and without a terminal.
func checkCommand(t *testing.T, b types.Backend, name string) {
	t.Helper()
	// Without an open input, script would send the end of a file, which a terminal shows
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close(); _ = writer.Close() }()

	inInstance := []string{"sh", "-c", `[ -t 0 ] && echo terminal; printf '<%s>' "$@"; id -u; exit 3`, "sh", "it's a", "$HOME", "-x"}
	for terminal, want := range map[bool]string{false: "<it's a><$HOME><-x>0", true: "terminal\n<it's a><$HOME><-x>0"} {
		words, err := b.Command(name, inInstance, terminal)
		if err != nil {
			t.Fatalf("Command: %v", err)
		}
		if terminal {
			// script gives the command a terminal
			words = []string{"script", "-qec", shell.Join(words...), "/dev/null"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		cmd := exec.CommandContext(ctx, words[0], words[1:]...)
		cmd.Stdin = input
		output, err := cmd.Output()
		cancel()
		var exit *exec.ExitError
		got := strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n"))
		if !errors.As(err, &exit) || exit.ExitCode() != 3 || got != want {
			t.Errorf("With terminal %t: expected exit code 3 and %q, got %q, %v", terminal, want, got, err)
		}
	}
}

// checkLargeInput sends a file that is as large as a runner.
func checkLargeInput(t *testing.T, b types.Backend, name string) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(file, hash), rand.Reader, 150<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	start := time.Now()
	result, err := b.Exec(ctx, name, []string{"sha256sum"}, bufio.NewReader(file))
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	t.Logf("150 MiB took %s", time.Since(start))
	if want := hex.EncodeToString(hash.Sum(nil)); result.ExitCode != 0 || !strings.HasPrefix(result.Stdout, want) {
		t.Errorf("Expected %s, got %+v", want, result)
	}
}

// Lifecycle creates an instance and exercises every Backend method on it,
// deleting it at the end.
func Lifecycle(t *testing.T, b types.Backend, opts Options) {
	t.Helper()
	ctx := context.Background()
	name := opts.Spec.Name
	if opts.CreateTimeout == 0 {
		opts.CreateTimeout = 10 * time.Minute
	}
	if opts.ReadyTimeout == 0 {
		opts.ReadyTimeout = 3 * time.Minute
	}

	deleted := false
	beforeDelete := func() {
		if opts.BeforeDelete != nil {
			opts.BeforeDelete(t)
		}
	}
	t.Cleanup(func() {
		if !deleted {
			beforeDelete()
			Delete(t, b, name)
		}
	})

	opts.Spec.Server = ServerID
	createCtx, cancel := context.WithTimeout(ctx, opts.CreateTimeout)
	_, err := b.Create(createCtx, opts.Spec)
	cancel()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	WaitReady(t, b, name, opts.ReadyTimeout)
	if got := Status(t, b, name); got != types.StatusRunning {
		t.Fatalf("Expected running, got %s", got)
	}

	t.Run("list", func(t *testing.T) { CheckMark(t, b, name, naming.Mark(ServerID, name)) })

	t.Run("ip address", func(t *testing.T) {
		// DHCP may finish shortly after the instance is ready
		deadline := time.Now().Add(time.Minute)
		for {
			instance, err := b.Get(ctx, name)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if instance.IPAddress != "" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("Expected an IP address")
			}
			time.Sleep(2 * time.Second)
		}
	})

	t.Run("hostname", func(t *testing.T) {
		if got := MustExec(t, b, name, "hostname"); got != name {
			t.Errorf("Expected hostname %s, got %s", name, got)
		}
	})

	t.Run("quoting", func(t *testing.T) {
		if got := MustExec(t, b, name, "sh", "-c", `echo "it's" $((1+1))`); got != "it's 2" {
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

	t.Run("no input", func(t *testing.T) {
		for input, stdin := range map[string]io.Reader{"nil": nil, "empty": strings.NewReader("")} {
			limited, cancel := context.WithTimeout(ctx, time.Minute)
			result, err := b.Exec(limited, name, []string{"sh", "-c", `cat; echo "$1"; exit 3`, "sh", "it's a"}, stdin)
			cancel()
			if err != nil {
				t.Fatalf("Exec with %s: %v", input, err)
			}
			if result.ExitCode != 3 || result.Stdout != "it's a\n" {
				t.Errorf("Expected exit 3 and stdout %q with %s, got %d and %q", "it's a\n", input, result.ExitCode, result.Stdout)
			}
		}
	})

	t.Run("output after input", func(t *testing.T) {
		// Setup scripts are sent as an input and print for a long time after its end
		var numbers strings.Builder
		for i := 1; i <= 100000; i++ {
			fmt.Fprintln(&numbers, i)
		}
		for _, tt := range []struct{ name, script, want string }{
			{"slow", "for i in a b c; do echo $i; echo $i >&2; sleep 1; done", "a\nb\nc\n"},
			{"a lot", "seq 100000; seq 100000 >&2", numbers.String()},
		} {
			limited, cancel := context.WithTimeout(ctx, time.Minute)
			result, err := b.Exec(limited, name, []string{"sh", "-c", "cat; " + tt.script + "; exit 3"}, strings.NewReader("input\n"))
			cancel()
			if err != nil {
				t.Errorf("Exec with %s output: %v", tt.name, err)
				continue
			}
			if result.ExitCode != 3 || result.Stdout != "input\n"+tt.want || result.Stderr != tt.want {
				t.Errorf("Expected exit 3 and all of the %s output, got %d with %d bytes on stdout and %d on stderr",
					tt.name, result.ExitCode, len(result.Stdout), len(result.Stderr))
			}
		}
	})

	t.Run("large input", func(t *testing.T) {
		// Runners that arvm keeps on its host are sent like this
		checkLargeInput(t, b, name)
	})

	t.Run("command for a person", func(t *testing.T) {
		checkCommand(t, b, name)
	})

	t.Run("background process", func(t *testing.T) {
		// The Actions runner is started like this, and its output read later
		start := time.Now()
		MustExec(t, b, name, "bash", "-c", "nohup sh -c 'echo started; sleep 20; echo done' >/var/log/background.log 2>&1 </dev/null &")
		if elapsed := time.Since(start); elapsed > 15*time.Second {
			t.Errorf("Expected Exec to return right away, took %s", elapsed)
		}
		deadline := time.Now().Add(time.Minute)
		for _, want := range []string{"started", "started\ndone"} {
			for {
				got := MustExec(t, b, name, "cat", "/var/log/background.log")
				if strings.HasPrefix(got, want) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("Expected the file to start with %q, got %q", want, got)
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	})

	if opts.CheckNetwork {
		t.Run("outbound network", func(t *testing.T) {
			// Opens a TCP connection without needing curl in the instance
			MustExec(t, b, name, "timeout", "10", "bash", "-c", "exec 3<>/dev/tcp/1.1.1.1/53")
		})
	}

	if opts.CheckLogs || opts.LogContains != "" {
		t.Run("logs", func(t *testing.T) {
			logs, err := b.GetLogs(ctx, name, time.Time{})
			if err != nil {
				t.Fatalf("GetLogs: %v", err)
			}
			defer logs.Close()
			data, err := io.ReadAll(logs)
			if err != nil {
				t.Fatalf("reading logs: %v", err)
			}
			if opts.LogContains != "" && !strings.Contains(string(data), opts.LogContains) {
				t.Errorf("Expected logs to contain %q", opts.LogContains)
			}
		})
	}

	if opts.AfterReady != nil {
		t.Run("backend checks", opts.AfterReady)
	}

	t.Run("delete refuses running instance", func(t *testing.T) {
		if err := b.Delete(ctx, name, false); err == nil {
			t.Error("Expected Delete without force to fail while running")
		}
	})

	t.Run("stop and start", func(t *testing.T) {
		MustExec(t, b, name, "sh", "-c", "echo kept >/root/kept.txt")
		stopCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		if err := b.Stop(stopCtx, name, false); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := Status(t, b, name); got != types.StatusStopped {
			t.Fatalf("Expected stopped, got %s", got)
		}

		if err := b.Start(ctx, name); err != nil {
			t.Fatalf("Start: %v", err)
		}
		WaitReady(t, b, name, opts.ReadyTimeout)
		// Files written before the stop survive it
		if got := MustExec(t, b, name, "cat", "/root/kept.txt"); got != "kept" {
			t.Errorf("Expected the file to survive the stop, got %q", got)
		}

		if err := b.Stop(stopCtx, name, true); err != nil {
			t.Fatalf("Stop force: %v", err)
		}
		if got := Status(t, b, name); got != types.StatusStopped {
			t.Fatalf("Expected stopped after force, got %s", got)
		}
	})

	beforeDelete()
	t.Run("delete", func(t *testing.T) {
		if err := b.Delete(ctx, name, true); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		deleted = true
		if _, err := b.Get(ctx, name); !errors.Is(err, types.ErrInstanceNotFound) {
			t.Errorf("Expected ErrInstanceNotFound from Get after Delete, got %v", err)
		}
		if opts.AfterDelete != nil {
			opts.AfterDelete(t)
		}
	})
}

// CheckListed compares what a backend lists, in any order.
func CheckListed(t *testing.T, got, want []types.ListedInstance) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("Expected %d instances, got %+v", len(want), got)
		return
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g types.ListedInstance) bool {
			// Equal times can have different zones
			return g.ID == w.ID && g.Name == w.Name && g.Mark == w.Mark && g.CreatedAt.Equal(w.CreatedAt)
		}) {
			t.Errorf("Expected %+v, got %+v", w, got)
		}
	}
}

// ServerID is the ID of the server in integration tests.
const ServerID = "0123456789abcdef"

// CheckMark checks that a backend lists an instance with a mark, and returns its entry.
func CheckMark(t *testing.T, b types.Backend, name, mark string) types.ListedInstance {
	t.Helper()
	instances, err := b.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	i := slices.IndexFunc(instances, func(i types.ListedInstance) bool { return i.Name == name })
	if i < 0 {
		t.Fatalf("Expected %s to be listed, got %+v", name, instances)
	}
	if instances[i].Mark != mark {
		t.Errorf("Expected the mark %q for %s, got %q", mark, name, instances[i].Mark)
	}
	if age := time.Since(instances[i].CreatedAt); age < -time.Minute || age > time.Hour {
		t.Errorf("Expected %s to be created a short time ago, got %s", name, instances[i].CreatedAt)
	}
	return instances[i]
}

package incus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNewVM(t *testing.T) {
	cfg := config.BackendConfig{
		Name:    "test-incus-vm",
		Type:    "incus-vm",
		Remote:  "local",
		Project: "default",
	}
	log := logging.New("debug")

	backend, err := NewVM(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
	if backend.Type() != types.BackendIncusVM {
		t.Errorf("Expected type=incus-vm, got %s", backend.Type())
	}
}

func TestNewContainer(t *testing.T) {
	cfg := config.BackendConfig{
		Name:    "test-incus-container",
		Type:    "incus-container",
		Remote:  "local",
		Project: "default",
	}
	log := logging.New("debug")

	backend, err := NewContainer(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
	if backend.Type() != types.BackendIncusContainer {
		t.Errorf("Expected type=incus-container, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	cfg := config.BackendConfig{Name: "my-incus"}
	log := logging.New("debug")
	backend, _ := NewVM(cfg, log)

	if backend.Name() != "my-incus" {
		t.Errorf("Expected name=my-incus, got %s", backend.Name())
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestInstanceName(t *testing.T) {
	log := logging.New("debug")

	// Without remote
	b1, _ := NewContainer(config.BackendConfig{Name: "test"}, log)
	if b1.instanceName("runner") != "runner" {
		t.Errorf("Expected runner, got %s", b1.instanceName("runner"))
	}

	// With remote
	b2, _ := NewContainer(config.BackendConfig{Name: "test", Remote: "pi1"}, log)
	if b2.instanceName("runner") != "pi1:runner" {
		t.Errorf("Expected pi1:runner, got %s", b2.instanceName("runner"))
	}
}

func TestLaunchArgs(t *testing.T) {
	log := logging.New("debug")
	spec := types.InstanceSpec{Name: "runner", Image: "images:ubuntu/22.04", CPUs: 2, MemoryMB: 2048, DiskGB: 20, Nested: true}

	// Container with nesting and settings
	c, _ := NewContainer(config.BackendConfig{
		Name:     "test",
		Remote:   "pi1",
		Settings: map[string]string{"security.privileged": "false", "boot.autostart": "false"},
	}, log)
	got := strings.Join(c.launchArgs(spec), " ")
	want := "launch images:ubuntu/22.04 pi1:runner -c limits.cpu=2 -c limits.memory=2048MiB -d root,size=20GiB " +
		"-c security.nesting=true -c security.syscalls.intercept.mknod=true -c security.syscalls.intercept.setxattr=true " +
		"-c boot.autostart=false -c security.privileged=false"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// Container without nesting
	spec.Nested = false
	got = strings.Join(c.launchArgs(spec), " ")
	if strings.Contains(got, "security.nesting") {
		t.Errorf("Expected no nesting config, got %q", got)
	}

	// VMs never get nesting keys
	spec.Nested = true
	vm, _ := NewVM(config.BackendConfig{Name: "test"}, log)
	got = strings.Join(vm.launchArgs(spec), " ")
	want = "launch images:ubuntu/22.04 runner --vm -c limits.cpu=2 -c limits.memory=2048MiB -d root,size=20GiB"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// Settings come after the profiles and win
	spec = types.InstanceSpec{Name: "runner", Image: "i", CPUs: 2, Profiles: []string{"default", "gpu"}, Network: "runners"}
	got = strings.Join(c.launchArgs(spec), " ")
	want = "launch i pi1:runner --profile default --profile gpu --network runners -c limits.cpu=2 " +
		"-c boot.autostart=false -c security.privileged=false"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
	got = strings.Join(vm.launchArgs(spec), " ")
	if want = "launch i runner --vm --profile default --profile gpu --network runners -c limits.cpu=2"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
	spec.Profiles, spec.Network = []string{}, ""
	got = strings.Join(vm.launchArgs(spec), " ")
	if want = "launch i runner --vm -c limits.cpu=2"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// Without limits, the profile decides
	got = strings.Join(vm.launchArgs(types.InstanceSpec{Name: "runner", Image: "images:ubuntu/22.04"}), " ")
	if want = "launch images:ubuntu/22.04 runner --vm"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// The speed of the disk is set besides its size, and that of the network also for the
	// device of --network
	vm, _ = NewVM(config.BackendConfig{Name: "test"}, logging.New("debug"))
	spec = types.InstanceSpec{Name: "runner", Image: "i", DiskGB: 20, DiskMBPerSecond: 200, NetworkMbitPerSecond: 100, Network: "runners"}
	got = strings.Join(vm.launchArgs(spec), " ")
	if want = "launch i runner --vm --network runners -d root,size=20GiB -d root,limits.max=200MB -d eth0,limits.max=100Mbit"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestCreateUserData(t *testing.T) {
	// Stands in for the CLI, and keeps what launch reads from stdin
	dir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
launch) cat >"$FAKE_DIR/stdin" ;;
list) echo '[{"name": "runner", "status": "Running"}]' ;;
exec) case "$*" in *cloud-init*--wait*) echo "status: $FAKE_STATUS"; exit "$FAKE_EXIT" ;; esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "incus"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("FAKE_STATUS", "done")
	t.Setenv("FAKE_EXIT", "0")

	userData := filepath.Join(dir, "user-data.yaml")
	if err := os.WriteFile(userData, []byte("#cloud-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := NewContainer(config.BackendConfig{Name: "test"}, logging.New("debug"))
	spec := types.InstanceSpec{Name: "runner", Image: "images:ubuntu/24.04/cloud", UserData: userData}

	if _, err := b.Create(t.Context(), spec); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"config":{"cloud-init.user-data":"#cloud-config\n"}}`; string(got) != want {
		t.Errorf("Expected %s, got %s", want, got)
	}

	// A runner whose user data failed must not take jobs
	t.Setenv("FAKE_STATUS", "error")
	t.Setenv("FAKE_EXIT", "1")
	if _, err := b.Create(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "status: error") {
		t.Errorf("Expected cloud-init's error, got %v", err)
	}
}

// TestGetMissing checks that only an answer of the host says that an instance
// does not exist.
func TestGetMissing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	b, _ := NewVM(config.BackendConfig{Name: "test", Remote: "pi1"}, logging.New("error"))
	for _, tt := range []struct {
		name, script string
		missing      bool
	}{
		{"missing", `echo '[{"name": "runner-2", "status": "Running"}]'`, true},
		{"no answer", `echo "Error: Get \"https://pi1:8443\": dial tcp: i/o timeout" >&2; exit 1`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "incus"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Get(t.Context(), "runner"); err == nil || errors.Is(err, types.ErrInstanceNotFound) != tt.missing {
			t.Errorf("%s: unexpected error: %v", tt.name, err)
		}
	}
}

func TestStoppedCommandsReturn(t *testing.T) {
	b, err := NewContainer(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckStops(t, []string{"incus"}, map[string]func(ctx context.Context) error{
		"Initialize": b.Initialize,
		"Create": func(ctx context.Context) error {
			_, err := b.Create(ctx, types.InstanceSpec{Name: "vm", Image: "image"})
			return err
		},
		"Get":    func(ctx context.Context) error { _, err := b.Get(ctx, "vm"); return err },
		"List":   func(ctx context.Context) error { _, err := b.List(ctx); return err },
		"Delete": func(ctx context.Context) error { return b.Delete(ctx, "vm", true) },
		"Start":  func(ctx context.Context) error { return b.Start(ctx, "vm") },
		"Stop":   func(ctx context.Context) error { return b.Stop(ctx, "vm", true) },
	})
}

func TestLongErrors(t *testing.T) {
	b, err := NewVM(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckLongErrors(t, b, "incus")
}

func TestOutputLimits(t *testing.T) {
	b, err := NewContainer(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckLimit(t, "incus", "list", 16, func(ctx context.Context) error { _, err := b.Get(ctx, "vm"); return err })
	backendtest.CheckLimit(t, "incus", "list", 64, func(ctx context.Context) error { _, err := b.List(ctx); return err })
}

func TestInitialize(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	calls := filepath.Join(dir, "calls")
	// Like the real tools, it prints a version without an error if the server does not
	// answer, and an empty list for a project that does not exist
	const script = `#!/bin/sh
echo "$*" >>"$(dirname "$0")/calls"
case "$*" in
  *version*) head -c 100000 /dev/zero | tr '\0' x; echo "Server version: unreachable"; exit "$VERSION" ;;
  *project\ show*) [ "$PROJECT" = 0 ] || echo "Error: Project not found" >&2; exit "$PROJECT" ;;
  *) echo secret-name; [ "$LIST" = 0 ] || echo "Error: connection refused" >&2; exit "$LIST" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "incus"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	both := config.BackendConfig{Name: "b1", Remote: "pi1", Project: "ci"}
	for _, tt := range []struct {
		name                   string
		cfg                    config.BackendConfig
		list, project, version string // Exit codes
		calls                  string
		want                   string // In the error
	}{
		{"works", both, "0", "0", "0", "--project ci list pi1: --format csv -c n\n--project ci project show pi1:ci\n--project ci version pi1:\n", ""},
		{"works without both", config.BackendConfig{Name: "b1"}, "0", "1", "0", "list --format csv -c n\nversion\n", ""},
		{"local project", config.BackendConfig{Name: "b1", Project: "ci"}, "0", "0", "0", "--project ci list --format csv -c n\n--project ci project show ci\n--project ci version\n", ""},
		{"no version", config.BackendConfig{Name: "b1", Remote: "pi1"}, "0", "0", "1", "list pi1: --format csv -c n\nversion pi1:\n", ""},
		{"unreachable", both, "1", "0", "0", "--project ci list pi1: --format csv -c n\n", "Error: connection refused"},
		{"no such project", both, "0", "1", "0", "--project ci list pi1: --format csv -c n\n--project ci project show pi1:ci\n", "Error: Project not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range map[string]string{"LIST": tt.list, "PROJECT": tt.project, "VERSION": tt.version} {
				t.Setenv(key, value)
			}
			if err := os.WriteFile(calls, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			b, err := NewContainer(tt.cfg, logging.NewWithOutput("debug", &log))
			if err != nil {
				t.Fatal(err)
			}
			err = b.Initialize(t.Context())
			if (err != nil) != (tt.want != "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("Expected an error with %q, got %v", tt.want, err)
			}
			if got, err := os.ReadFile(calls); err != nil || string(got) != tt.calls {
				t.Errorf("Expected %q, got %q, %v", tt.calls, got, err)
			}
			if log.Len() > 5000 {
				t.Errorf("Expected a short log, got %d bytes", log.Len())
			}
			if strings.Contains(log.String(), "secret-name") || strings.Contains(fmt.Sprint(err), "secret-name") {
				t.Errorf("Expected the names of instances to stay out of the log and the error, got %s, %v", log.String(), err)
			}
		})
	}
}

func TestOnThisHost(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, tt := range []struct {
		remote, script string
		want           bool
	}{
		{"", `[ "$*" = "remote get-default" ] && echo local`, true},
		{"", "echo pi1", false},
		{"", "echo local; exit 1", false},
		{"local", "exit 1", true},
		{"pi1", "echo local", false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "incus"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		b, _ := NewContainer(config.BackendConfig{Name: "test", Remote: tt.remote}, logging.New("error"))
		if got := b.OnThisHost(t.Context()); got != tt.want {
			t.Errorf("Expected %v for %q and %s", tt.want, tt.remote, tt.script)
		}
	}
}

// The client creates a configuration for a user that has none, which a check must not do.
func TestFind_KeepsConfiguration(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	used := filepath.Join(bin, "used")
	script := "#!/bin/sh\necho \"$INCUS_CONF\" >'" + used + "'\n/bin/mkdir -p \"$HOME/.config/incus\"\n"
	if err := os.WriteFile(filepath.Join(bin, "incus"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("HOME", home)
	t.Setenv("INCUS_CONF", "")

	b, err := NewContainer(config.BackendConfig{Name: "test"}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []types.InstanceSetting{types.SettingNetwork, types.SettingProfiles} {
		if err := b.Find(t.Context(), setting, "x"); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(home); err != nil || len(entries) > 0 {
			t.Errorf("Expected nothing in the user's home directory, got %v, %v", entries, err)
		}
		dir, err := os.ReadFile(used)
		if err != nil {
			t.Fatal(err)
		}
		tmp := strings.TrimSpace(string(dir))
		if tmp == "" {
			t.Fatal("Expected a temporary configuration")
		}
		if _, err := os.Stat(tmp); !os.IsNotExist(err) {
			t.Errorf("Expected %s to be deleted, got %v", tmp, err)
		}
	}
}

// No setting can replace the mark, since the tool keeps the last value of a key.
func TestLaunchArgs_Mark(t *testing.T) {
	b, _ := NewVM(config.BackendConfig{Name: "test", Remote: "pi1", Settings: map[string]string{"user.arvm.server": "x", "user.z": "1"}}, logging.New("debug"))
	got := strings.Join(b.launchArgs(types.InstanceSpec{Name: "runner", Image: "images:i", Server: "aaaaaaaaaaaaaaaa"}), " ")
	if want := "launch images:i pi1:runner --vm -c user.arvm.server=x -c user.z=1 -c user.arvm.server=aaaaaaaaaaaaaaaa/runner"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	write := func(script string) {
		if err := os.WriteFile(filepath.Join(dir, "incus"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(`echo "$*" >'` + dir + `/args'
echo '[{"name": "arvm-l-11111111", "status": "Running", "created_at": "2026-12-23T14:05:06Z", "config": {"user.arvm.server": "aaaaaaaaaaaaaaaa/arvm-l-11111111"}},
{"name": "web", "status": "Stopped", "created_at": "2026-12-23T14:05:06Z", "config": {}}]'`)
	created := time.Date(2026, 12, 23, 14, 5, 6, 0, time.UTC)
	want := []types.ListedInstance{
		{ID: "arvm-l-11111111", Name: "arvm-l-11111111", Mark: "aaaaaaaaaaaaaaaa/arvm-l-11111111", CreatedAt: created},
		{ID: "web", Name: "web", CreatedAt: created},
	}
	for _, tt := range []struct {
		cfg  config.BackendConfig
		args string
	}{
		{config.BackendConfig{Name: "test"}, "list -c n --format json"},
		{config.BackendConfig{Name: "test", Remote: "pi1", Project: "ci"}, "--project ci list pi1: -c n --format json"},
	} {
		b, _ := NewVM(tt.cfg, logging.New("error"))
		got, err := b.List(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		backendtest.CheckListed(t, got, want)
		if args, err := os.ReadFile(filepath.Join(dir, "args")); err != nil || string(args) != tt.args+"\n" {
			t.Errorf("Expected the arguments %q, got %q and %v", tt.args, args, err)
		}
	}

	write("echo 'not authorized' >&2; exit 1")
	b, _ := NewVM(config.BackendConfig{Name: "test"}, logging.New("error"))
	if _, err := b.List(t.Context()); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Errorf("Expected the reason in the error, got %v", err)
	}
}

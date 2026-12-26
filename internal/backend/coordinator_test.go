package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNewCoordinatorEmpty(t *testing.T) {
	log := logging.New("debug")
	c, err := NewCoordinator(nil, metrics.New(), log)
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

	_, err := NewCoordinator(configs, metrics.New(), log)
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

	c, err := NewCoordinator(configs, metrics.New(), log)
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

	c, err := NewCoordinator(configs, metrics.New(), log)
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

	c, err := NewCoordinator(configs, metrics.New(), log)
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

	c, err := NewCoordinator(configs, metrics.New(), log)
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

	c, err := NewCoordinator(configs, metrics.New(), log)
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

	c, err := NewCoordinator(configs, metrics.New(), log)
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
	c, _ := NewCoordinator(nil, metrics.New(), log)

	if _, err := c.Get("nonexistent"); !errors.Is(err, types.ErrBackendNotFound) {
		t.Errorf("Expected ErrBackendNotFound, got %v", err)
	}
}

func TestNewCoordinatorFirecracker(t *testing.T) {
	log := logging.New("debug")
	configs := []config.BackendConfig{
		{Name: "test-fc", Type: "firecracker", Settings: map[string]string{"kernel": "/k"}},
	}

	c, err := NewCoordinator(configs, metrics.New(), log)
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
	if _, err := NewCoordinator(configs, metrics.New(), logging.New("debug")); err == nil {
		t.Error("Expected error for firecracker backend without a kernel")
	}
}

func TestNewCoordinatorSecondFirecracker(t *testing.T) {
	configs := []config.BackendConfig{
		{Name: "fc1", Type: "firecracker", Settings: map[string]string{"kernel": "/k"}},
		{Name: "fc2", Type: "firecracker", Settings: map[string]string{"kernel": "/k"}},
	}
	_, err := NewCoordinator(configs, metrics.New(), logging.New("debug"))
	if err == nil || !strings.Contains(err.Error(), "only one firecracker backend") {
		t.Errorf("Expected only one firecracker backend error, got %v", err)
	}
}

func TestCoordinatorInitialize(t *testing.T) {
	log := logging.New("debug")
	c, _ := NewCoordinator(nil, metrics.New(), log)

	ctx := context.Background()
	err := c.Initialize(ctx)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestCoordinatorMaintain(t *testing.T) {
	dataDir := t.TempDir()
	consoleLog := filepath.Join(dataDir, "instances", "vm", "console.log")
	if err := os.MkdirAll(filepath.Dir(consoleLog), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(consoleLog, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(consoleLog, 16<<20+1); err != nil {
		t.Fatal(err)
	}

	c, err := NewCoordinator([]config.BackendConfig{
		{Name: "docker", Type: "docker"},
		{Name: "fc", Type: "firecracker", Settings: map[string]string{"kernel": "/k", "data_dir": dataDir}},
	}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Maintain(ctx)
	}()

	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		fi, err := os.Stat(consoleLog)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Expected the console log to be emptied, got %d bytes", fi.Size())
		}
	}
	select {
	case <-done:
		t.Fatal("Expected Maintain to run until its context ends")
	default:
	}

	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Expected Maintain to return")
	}
}

func TestWarnIgnoredSettings(t *testing.T) {
	all := config.InstanceConfig{Image: "i", Arch: "arm64", CPUs: 2, MemoryMB: 2048, DiskGB: 20, UserData: "/u.yaml", Nested: true,
		Network: "n", Profiles: []string{"p"}, PidsLimit: 1, ShmMB: 1,
		DiskMBPerSecond: 1, NetworkMbitPerSecond: 1}
	cases := []struct {
		backend  string
		instance config.InstanceConfig
		want     []string
	}{
		{"orbstack", all, []string{"instance.disk_mb_per_second", "instance.network_mbit_per_second", "instance.network", "instance.profiles", "instance.pids_limit", "instance.shm_mb"}},
		{"incus-vm", all, []string{"instance.arch", "instance.pids_limit", "instance.shm_mb"}},
		{"incus-container", all, []string{"instance.arch", "instance.pids_limit", "instance.shm_mb"}},
		{"lxd", all, []string{"instance.arch", "instance.pids_limit", "instance.shm_mb"}},
		{"docker", all, []string{"instance.arch", "instance.disk_gb", "instance.user_data", "instance.disk_mb_per_second", "instance.network_mbit_per_second", "instance.profiles"}},
		{"firecracker", all, []string{"instance.arch", "instance.network", "instance.profiles", "instance.pids_limit", "instance.shm_mb"}},
		{"docker", config.InstanceConfig{Image: "i", CPUs: 2, MemoryMB: 2048, Nested: true}, nil},
		{"orbstack", config.InstanceConfig{Image: "i", Profiles: []string{}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.backend, func(t *testing.T) {
			var out bytes.Buffer
			c, err := NewCoordinator([]config.BackendConfig{
				{Name: "b1", Type: tc.backend, Settings: map[string]string{"kernel": "/k"}},
			}, metrics.New(), logging.NewWithOutput("warn", &out))
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			c.WarnIgnoredSettings([]config.PoolConfig{{Name: "p1", Backend: "b1", Instance: tc.instance}})

			var got []string
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				if line == "" {
					continue
				}
				var entry struct{ Level, Pool, Backend, Type, Setting string }
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("Unexpected log line %q: %v", line, err)
				}
				if entry.Level != "warn" || entry.Pool != "p1" || entry.Backend != "b1" || entry.Type != tc.backend {
					t.Errorf("Unexpected log entry: %s", line)
				}
				got = append(got, entry.Setting)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Expected warnings for %v, got %v", tc.want, got)
			}
		})
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// checkedBackend has a check of its own, since its Initialize changes the host.
type checkedBackend struct {
	types.Backend
	initialized, checked int
	err                  error
}

func (b *checkedBackend) Initialize(context.Context) error { b.initialized++; return nil }
func (b *checkedBackend) Check(context.Context) error      { b.checked++; return b.err }

func TestCheck(t *testing.T) {
	failed := errors.New("no")
	own := &checkedBackend{err: failed}
	plain := &checkedBackend{}
	c := &Coordinator{
		backends: map[string]types.Backend{"own": own, "plain": plain},
		checkers: map[string]checker{"own": own},
		log:      logging.New("error"),
	}
	if err := c.Check(t.Context(), "own"); !errors.Is(err, failed) || own.checked != 1 || own.initialized != 0 {
		t.Errorf("Expected only the check of the backend, got %v and %+v", err, own)
	}
	if err := c.Check(t.Context(), "plain"); err != nil || plain.initialized != 1 {
		t.Errorf("Expected the backend to be initialized, got %v and %+v", err, plain)
	}
	if err := c.Check(t.Context(), "other"); !errors.Is(err, types.ErrBackendNotFound) {
		t.Errorf("Expected an unknown backend, got %v", err)
	}

	// These have a check of their own
	c, err := NewCoordinator([]config.BackendConfig{
		{Name: "a", Type: "firecracker", Settings: map[string]string{"kernel": "/k", "data_dir": t.TempDir()}},
		{Name: "b", Type: "incus-vm"}, {Name: "c", Type: "incus-container"},
	}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.checkers) != 3 {
		t.Errorf("Expected 3 backends with a check, got %v", c.checkers)
	}
}

// A person's command goes to the tool of the backend.
func TestCommand(t *testing.T) {
	for _, tt := range []struct {
		cfg            config.BackendConfig
		terminal, pipe string
	}{
		{config.BackendConfig{Type: "docker"}, "docker exec -it r1", "docker exec -i r1"},
		{config.BackendConfig{Type: "docker", Remote: "ssh://pi@pi1"}, "docker -H ssh://pi@pi1 exec -it r1", "docker -H ssh://pi@pi1 exec -i r1"},
		{config.BackendConfig{Type: "incus-vm"}, "incus exec r1 -t --", "incus exec r1 --"},
		{config.BackendConfig{Type: "incus-container", Remote: "far", Project: "ci"}, "incus --project ci exec far:r1 -t --", "incus --project ci exec far:r1 --"},
		{config.BackendConfig{Type: "lxd"}, "lxc exec r1 -t --", "lxc exec r1 --"},
		{config.BackendConfig{Type: "lxd", Remote: "far", Project: "ci"}, "lxc --project ci exec far:r1 -t --", "lxc --project ci exec far:r1 --"},
		{config.BackendConfig{Type: "orbstack"}, "orb run -m r1 -u root -w /root --", "orb run -m r1 -u root -w /root --"},
	} {
		tt.cfg.Name = "b1"
		c, err := NewCoordinator([]config.BackendConfig{tt.cfg}, metrics.New(), logging.New("fatal"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := c.Configured("b1")
		if err != nil {
			t.Fatal(err)
		}
		for terminal, want := range map[bool]string{true: tt.terminal, false: tt.pipe} {
			command := []string{"echo", "it's a", "-x"}
			got, err := b.Command("r1", command, terminal)
			if err != nil || !slices.Equal(got, append(strings.Fields(want), command...)) {
				t.Errorf("%s with terminal %t: expected %s and the command, got %q, %v", tt.cfg.Type, terminal, want, got, err)
			}
		}
	}
}

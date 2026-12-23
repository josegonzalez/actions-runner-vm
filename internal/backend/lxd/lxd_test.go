package lxd

import (
	"os"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNew(t *testing.T) {
	cfg := config.BackendConfig{
		Name:    "test-lxd",
		Type:    "lxd",
		Remote:  "local",
		Project: "default",
	}
	log := logging.New("debug")

	backend, err := New(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
}

func TestType(t *testing.T) {
	cfg := config.BackendConfig{Name: "test"}
	log := logging.New("debug")
	backend, _ := New(cfg, log)

	if backend.Type() != types.BackendLXD {
		t.Errorf("Expected type=lxd, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	cfg := config.BackendConfig{Name: "my-lxd"}
	log := logging.New("debug")
	backend, _ := New(cfg, log)

	if backend.Name() != "my-lxd" {
		t.Errorf("Expected name=my-lxd, got %s", backend.Name())
	}
}

func TestInstanceName(t *testing.T) {
	log := logging.New("debug")

	// Without remote
	b1, _ := New(config.BackendConfig{Name: "test"}, log)
	if b1.instanceName("myvm") != "myvm" {
		t.Errorf("Expected myvm, got %s", b1.instanceName("myvm"))
	}

	// With remote
	b2, _ := New(config.BackendConfig{Name: "test", Remote: "cluster"}, log)
	if b2.instanceName("myvm") != "cluster:myvm" {
		t.Errorf("Expected cluster:myvm, got %s", b2.instanceName("myvm"))
	}
}

func TestImageName(t *testing.T) {
	log := logging.New("debug")
	backend, _ := New(config.BackendConfig{Name: "test"}, log)

	// Without remote prefix
	if backend.imageName("ubuntu/22.04") != "images:ubuntu/22.04" {
		t.Errorf("Expected images:ubuntu/22.04, got %s", backend.imageName("ubuntu/22.04"))
	}

	// With remote prefix
	if backend.imageName("myimages:ubuntu") != "myimages:ubuntu" {
		t.Errorf("Expected myimages:ubuntu, got %s", backend.imageName("myimages:ubuntu"))
	}
}

func TestLaunchArgs(t *testing.T) {
	backend, _ := New(config.BackendConfig{Name: "test", Remote: "cluster"}, logging.New("debug"))
	spec := types.InstanceSpec{Name: "runner", Image: "ubuntu:24.04"}

	// Without limits, the profile decides
	got := strings.Join(backend.launchArgs(spec), " ")
	if want := "launch ubuntu:24.04 cluster:runner --vm"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	spec.CPUs, spec.MemoryMB, spec.DiskGB = 2, 4096, 20
	got = strings.Join(backend.launchArgs(spec), " ")
	if want := "launch ubuntu:24.04 cluster:runner --vm -c limits.cpu=2 -c limits.memory=4096MiB -d root,size=20GiB"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	// Settings follow in key order, so they override the limits arvm sets
	backend, _ = New(config.BackendConfig{
		Name:     "test",
		Remote:   "cluster",
		Settings: map[string]string{"user.pool": "a=b", "limits.cpu": "4", "boot.autostart": "false"},
	}, logging.New("debug"))
	got = strings.Join(backend.launchArgs(spec), " ")
	want := "launch ubuntu:24.04 cluster:runner --vm -c limits.cpu=2 -c limits.memory=4096MiB -d root,size=20GiB " +
		"-c boot.autostart=false -c limits.cpu=4 -c user.pool=a=b"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

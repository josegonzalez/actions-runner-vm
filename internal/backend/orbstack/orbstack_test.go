package orbstack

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
		Name: "test-orbstack",
		Type: "orbstack",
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

	if backend.Type() != types.BackendOrbstack {
		t.Errorf("Expected type=orbstack, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	cfg := config.BackendConfig{Name: "my-orbstack"}
	log := logging.New("debug")
	backend, _ := New(cfg, log)

	if backend.Name() != "my-orbstack" {
		t.Errorf("Expected name=my-orbstack, got %s", backend.Name())
	}
}

func TestOrbMachineStruct(t *testing.T) {
	machine := orbMachine{
		Name:    "test-machine",
		State:   "running",
		Distro:  "ubuntu",
		Arch:    "amd64",
		Default: false,
	}

	if machine.Name != "test-machine" {
		t.Errorf("Expected Name=test-machine, got %s", machine.Name)
	}
	if machine.State != "running" {
		t.Errorf("Expected State=running, got %s", machine.State)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestCreateArgs(t *testing.T) {
	cases := []struct {
		name     string
		settings map[string]string
		spec     types.InstanceSpec
		want     string
	}{
		{"defaults", nil, types.InstanceSpec{}, "create -a amd64 --isolated --isolate-network ubuntu:22.04 m"},
		{"arch", nil, types.InstanceSpec{Arch: "arm64"}, "create -a arm64 --isolated --isolate-network ubuntu:22.04 m"},
		{"all limits", nil, types.InstanceSpec{CPUs: 2, MemoryMB: 4096, DiskGB: 50}, "create -a amd64 --cpus 2 --memory 4096 --disk 50 --isolated --isolate-network ubuntu:22.04 m"},
		{"one limit", nil, types.InstanceSpec{MemoryMB: 4096}, "create -a amd64 --memory 4096 --isolated --isolate-network ubuntu:22.04 m"},
		{"network not isolated", map[string]string{"isolate_network": "false"}, types.InstanceSpec{}, "create -a amd64 --isolated ubuntu:22.04 m"},
		{"explicitly isolated", map[string]string{"isolated": "true", "isolate_network": "true"}, types.InstanceSpec{}, "create -a amd64 --isolated --isolate-network ubuntu:22.04 m"},
		{"user data", map[string]string{"user_data": "/etc/arvm/user-data.yaml"}, types.InstanceSpec{}, "create -a amd64 --isolated --isolate-network --user-data /etc/arvm/user-data.yaml ubuntu:22.04 m"},
		{"not isolated", map[string]string{"isolated": "false"}, types.InstanceSpec{}, "create -a amd64 ubuntu:22.04 m"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.spec.Name, c.spec.Image = "m", "ubuntu:22.04"
			b, err := New(config.BackendConfig{Name: "test", Settings: c.settings}, logging.New("debug"))
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if got := strings.Join(b.createArgs(c.spec), " "); got != c.want {
				t.Errorf("Expected %q, got %q", c.want, got)
			}
		})
	}
}

func TestNewInvalidSettings(t *testing.T) {
	cases := []struct {
		name     string
		settings map[string]string
		want     string
	}{
		{"isolated", map[string]string{"isolated": "yes"}, "setting isolated must be true or false"},
		{"isolate_network", map[string]string{"isolated": "true", "isolate_network": "on"}, "setting isolate_network must be true or false"},
		{"network without isolated", map[string]string{"isolated": "false", "isolate_network": "true"}, "needs isolated to be true"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := New(config.BackendConfig{Name: "test", Settings: c.settings}, logging.New("debug"))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Expected error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestInitializeMissingUserData(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "test", Settings: map[string]string{"user_data": t.TempDir() + "/missing.yaml"}}, logging.New("debug"))
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if err := b.Initialize(t.Context()); err == nil || !strings.Contains(err.Error(), "failed to read user_data") {
		t.Errorf("Expected user_data error, got %v", err)
	}
}

func TestCloudInitError(t *testing.T) {
	for code, wantErr := range map[int]bool{0: false, 1: true, 2: false} {
		err := cloudInitError(&types.ExecResult{ExitCode: code, Stdout: "status: error"})
		if (err != nil) != wantErr {
			t.Errorf("Exit code %d: expected error=%v, got %v", code, wantErr, err)
		}
	}
}

func TestRunArgs(t *testing.T) {
	got := strings.Join(runArgs("machine", "echo", "ready"), " ")
	if want := "run -m machine -u root echo ready"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

package types

import (
	"os"
	"testing"
	"time"
)

func TestBackendTypes(t *testing.T) {
	tests := []struct {
		backendType BackendType
		expected    string
	}{
		{BackendIncusVM, "incus-vm"},
		{BackendIncusContainer, "incus-container"},
		{BackendOrbstack, "orbstack"},
		{BackendLXD, "lxd"},
		{BackendDocker, "docker"},
	}

	for _, tt := range tests {
		if string(tt.backendType) != tt.expected {
			t.Errorf("Expected %s, got %s", tt.expected, tt.backendType)
		}
	}
}

func TestInstanceStatus(t *testing.T) {
	tests := []struct {
		status   InstanceStatus
		expected string
	}{
		{StatusPending, "pending"},
		{StatusStarting, "starting"},
		{StatusRunning, "running"},
		{StatusStopping, "stopping"},
		{StatusStopped, "stopped"},
		{StatusError, "error"},
	}

	for _, tt := range tests {
		if string(tt.status) != tt.expected {
			t.Errorf("Expected %s, got %s", tt.expected, tt.status)
		}
	}
}

func TestInstanceSpec(t *testing.T) {
	spec := InstanceSpec{
		Name:     "test-instance",
		Image:    "ubuntu:22.04",
		CPUs:     4,
		MemoryMB: 8192,
		DiskGB:   100,
		Labels:   map[string]string{"env": "test"},
		Env:      map[string]string{"DEBUG": "true"},
	}

	if spec.Name != "test-instance" {
		t.Errorf("Expected Name=test-instance, got %s", spec.Name)
	}
	if spec.CPUs != 4 {
		t.Errorf("Expected CPUs=4, got %d", spec.CPUs)
	}
	if spec.MemoryMB != 8192 {
		t.Errorf("Expected MemoryMB=8192, got %d", spec.MemoryMB)
	}
	if spec.DiskGB != 100 {
		t.Errorf("Expected DiskGB=100, got %d", spec.DiskGB)
	}
	if spec.Labels["env"] != "test" {
		t.Errorf("Expected Labels[env]=test, got %s", spec.Labels["env"])
	}
	if spec.Env["DEBUG"] != "true" {
		t.Errorf("Expected Env[DEBUG]=true, got %s", spec.Env["DEBUG"])
	}
}

func TestInstance(t *testing.T) {
	now := time.Now()
	inst := Instance{
		ID:         "inst-123",
		Name:       "my-instance",
		Status:     StatusRunning,
		IPAddress:  "192.168.1.100",
		CreatedAt:  now,
		StartedAt:  now.Add(time.Second),
		BackendRef: "backend-ref-123",
	}

	if inst.ID != "inst-123" {
		t.Errorf("Expected ID=inst-123, got %s", inst.ID)
	}
	if inst.Status != StatusRunning {
		t.Errorf("Expected Status=running, got %s", inst.Status)
	}
	if inst.IPAddress != "192.168.1.100" {
		t.Errorf("Expected IP=192.168.1.100, got %s", inst.IPAddress)
	}
}

func TestExecResult(t *testing.T) {
	result := ExecResult{
		Stdout:   "output text",
		Stderr:   "error text",
		ExitCode: 1,
	}

	if result.Stdout != "output text" {
		t.Errorf("Expected Stdout=output text, got %s", result.Stdout)
	}
	if result.Stderr != "error text" {
		t.Errorf("Expected Stderr=error text, got %s", result.Stderr)
	}
	if result.ExitCode != 1 {
		t.Errorf("Expected ExitCode=1, got %d", result.ExitCode)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

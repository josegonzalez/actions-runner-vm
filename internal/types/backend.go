// Package types contains shared types used across packages.
package types

import (
	"context"
	"io"
	"time"
)

// BackendType represents a backend type.
type BackendType string

const (
	BackendIncusVM        BackendType = "incus-vm"
	BackendIncusContainer BackendType = "incus-container"
	BackendOrbstack       BackendType = "orbstack"
	BackendLXD            BackendType = "lxd"
	BackendDocker         BackendType = "docker"
	BackendFirecracker    BackendType = "firecracker"
)

// InstanceSpec defines the specification for creating an instance.
type InstanceSpec struct {
	Name     string
	Image    string
	Arch     string // Optional, only used by backends that support it
	CPUs     int
	MemoryMB int
	DiskGB   int
	UserData string // Path of a cloud-init file, only used by backends that support it
	Nested   bool   // Allow nested containers, only used by backends that need it
	Labels   map[string]string
	Env      map[string]string
}

// InstanceSetting is an optional instance setting of a pool, named as in the
// configuration file. image and nested are not listed, since they have an
// effect with every backend.
type InstanceSetting string

const (
	SettingArch     InstanceSetting = "instance.arch"
	SettingCPUs     InstanceSetting = "instance.cpus"
	SettingMemoryMB InstanceSetting = "instance.memory_mb"
	SettingDiskGB   InstanceSetting = "instance.disk_gb"
	SettingUserData InstanceSetting = "instance.user_data"
)

// InstanceStatus represents the status of an instance.
type InstanceStatus string

const (
	StatusPending  InstanceStatus = "pending"
	StatusStarting InstanceStatus = "starting"
	StatusRunning  InstanceStatus = "running"
	StatusStopping InstanceStatus = "stopping"
	StatusStopped  InstanceStatus = "stopped"
	StatusError    InstanceStatus = "error"
)

// Instance represents a running instance.
type Instance struct {
	ID         string
	Name       string
	Status     InstanceStatus
	IPAddress  string
	CreatedAt  time.Time
	StartedAt  time.Time
	BackendRef string // Backend-specific reference (e.g., VM name)
}

// ExecResult contains the result of executing a command.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Backend defines the interface that all backends must implement.
type Backend interface {
	// Type returns the backend type.
	Type() BackendType

	// Name returns the backend name.
	Name() string

	// InstanceSettings returns the optional instance settings that the backend
	// applies. Pools that set any other get a warning at startup.
	InstanceSettings() []InstanceSetting

	// Initialize sets up the backend connection.
	Initialize(ctx context.Context) error

	// Create creates a new instance.
	Create(ctx context.Context, spec InstanceSpec) (*Instance, error)

	// Get retrieves instance information.
	Get(ctx context.Context, id string) (*Instance, error)

	// Delete removes an instance.
	Delete(ctx context.Context, id string, force bool) error

	// Start starts a stopped instance.
	Start(ctx context.Context, id string) error

	// Stop stops a running instance.
	Stop(ctx context.Context, id string, force bool) error

	// Exec executes a command inside the instance.
	Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*ExecResult, error)

	// WaitForReady waits for the instance to be ready.
	WaitForReady(ctx context.Context, id string, timeout time.Duration) error

	// GetLogs retrieves instance logs.
	GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error)

	// CopyFile copies a file to the instance.
	CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error
}

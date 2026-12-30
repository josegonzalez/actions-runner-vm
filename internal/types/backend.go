// Package types contains shared types used across packages.
package types

import (
	"context"
	"errors"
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
	// The next six are only used by backends that support them
	DiskMBPerSecond      int // In 1,000,000 bytes, for reading and for writing
	NetworkMbitPerSecond int // In 1,000,000 bits, for each direction
	Network              string
	Profiles             []string // Instead of the default one, later ones win
	PidsLimit            int
	ShmMB                int
	UserData             string // Path of a cloud-init file, only used by backends that support it
	// SetupScript is the path of a script that prepares the instance. It does not
	// concern backends, since the runner manager runs it.
	SetupScript string
	// User runs the jobs. It does not concern backends either
	User   string
	Nested bool // Allow nested containers, only used by backends that need it
	// DockerMirror is the registry mirror for Docker in the instance. It does not concern
	// backends either
	DockerMirror string
	// Server is the ID of the arvm server that creates the instance. Backends that can
	// store it mark the instance with it. Empty means no mark.
	Server string
}

// InstanceSetting is an optional instance setting of a pool, named as in the
// configuration file. image and nested are not listed, since they have an
// effect with every backend.
type InstanceSetting string

const (
	SettingArch                 InstanceSetting = "instance.arch"
	SettingCPUs                 InstanceSetting = "instance.cpus"
	SettingMemoryMB             InstanceSetting = "instance.memory_mb"
	SettingDiskGB               InstanceSetting = "instance.disk_gb"
	SettingUserData             InstanceSetting = "instance.user_data"
	SettingDiskMBPerSecond      InstanceSetting = "instance.disk_mb_per_second"
	SettingNetworkMbitPerSecond InstanceSetting = "instance.network_mbit_per_second"
	SettingNetwork              InstanceSetting = "instance.network"
	SettingProfiles             InstanceSetting = "instance.profiles"
	SettingPidsLimit            InstanceSetting = "instance.pids_limit"
	SettingShmMB                InstanceSetting = "instance.shm_mb"
)

// ErrTimeLimit is in errors of steps that arvm stopped because they took too long.
var ErrTimeLimit = errors.New("time limit reached")

type timeLimitError struct{ error }

// TimeLimit lets errors.Is find ErrTimeLimit in an error, whose text stays as it is.
func TimeLimit(err error) error { return timeLimitError{err} }

func (e timeLimitError) Unwrap() []error { return []error{e.error, ErrTimeLimit} }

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
	// ExitCode is set if the instance has stopped and the backend knows its exit
	// code. OutOfMemory says then whether the backend reports a lack of memory.
	ExitCode    *int
	OutOfMemory bool
}

// ListedInstance is an instance on a backend, which arvm may not have created.
type ListedInstance struct {
	ID        string // What Get and Delete take
	Name      string
	Mark      string    // As naming.Mark returns it, empty without one
	CreatedAt time.Time // Zero if the backend does not say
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

	// Get retrieves instance information. The error wraps ErrInstanceNotFound
	// only if the backend answered that the instance does not exist.
	Get(ctx context.Context, id string) (*Instance, error)

	// List returns all instances that the backend can see, also those of others. With an
	// error it can still return the instances that it could read.
	List(ctx context.Context) ([]ListedInstance, error)

	// Delete removes an instance.
	Delete(ctx context.Context, id string, force bool) error

	// Start starts a stopped instance.
	Start(ctx context.Context, id string) error

	// Stop stops a running instance.
	Stop(ctx context.Context, id string, force bool) error

	// Exec executes a command inside the instance. Without stdin, or with a reader whose Len
	// is 0, the command reads an empty input. With Docker, that needs /dev/null in the
	// instance, and an empty reader without Len can make the command wait forever.
	Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*ExecResult, error)

	// Command returns the program and the arguments that run a command as root inside the
	// instance, connected to the caller. With terminal, the instance gives the command a
	// terminal of its own. It does not check whether the instance exists.
	Command(id string, cmd []string, terminal bool) ([]string, error)

	// WaitForReady waits for the instance to be ready.
	WaitForReady(ctx context.Context, id string, timeout time.Duration) error

	// GetLogs retrieves instance logs.
	GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error)

	// CopyFile copies a file to the instance.
	CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error
}

// LocalCreator is implemented by backends that create instances without a server,
// which could go on with a creation after its command was stopped.
type LocalCreator interface {
	// CreatesLocally reports whether no instance can appear after Create returns.
	CreatesLocally() bool
}

// LocalInstances is implemented by backends whose instances can run on arvm's own host,
// where sending them a file does not use the network of the host.
type LocalInstances interface {
	// OnThisHost reports whether they do. It is false if that cannot be found out.
	OnThisHost(ctx context.Context) bool
}

// DiskMeter is implemented by backends that may know how much disk an instance uses,
// since the instance itself does not.
type DiskMeter interface {
	// MeasuresDisk reports whether DiskUse works.
	MeasuresDisk() bool
	// DiskUse returns how many bytes an instance uses now.
	DiskUse(ctx context.Context, id string) (int64, error)
}

// Machines that arvm clones runners from have names with these prefixes.
const (
	// BasePrefix starts the names of complete bases.
	BasePrefix = "arvm.base."
	// BuildPrefix starts the names of bases that are still being built.
	BuildPrefix = "arvm.build."
)

// Cloner is implemented by backends that can create instances as clones of a
// prepared base.
type Cloner interface {
	// BaseKey returns what the backend's instances for a spec have in common
	// apart from their limits. Specs with different keys need different bases.
	BaseKey(spec InstanceSpec) (string, error)

	// ListBases returns the names of all machines that start with BasePrefix or
	// BuildPrefix.
	ListBases(ctx context.Context) ([]string, error)

	// SealBase prepares a running instance for being cloned, stops it and
	// renames it to newName.
	SealBase(ctx context.Context, name, newName string) error

	// Clone creates an instance from a base, applies the limits of the spec and
	// starts it. It never starts an instance without its limits.
	Clone(ctx context.Context, base string, spec InstanceSpec) (*Instance, error)
}

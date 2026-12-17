// Package backend provides the backend abstraction layer.
package backend

import (
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Re-export types for convenience
type (
	BackendType    = types.BackendType
	InstanceSpec   = types.InstanceSpec
	InstanceStatus = types.InstanceStatus
	Instance       = types.Instance
	ExecResult     = types.ExecResult
	Backend        = types.Backend
)

const (
	BackendIncusVM        = types.BackendIncusVM
	BackendIncusContainer = types.BackendIncusContainer
	BackendOrbstack       = types.BackendOrbstack
	BackendLXD            = types.BackendLXD
	BackendDocker         = types.BackendDocker
	BackendFirecracker    = types.BackendFirecracker

	StatusPending  = types.StatusPending
	StatusStarting = types.StatusStarting
	StatusRunning  = types.StatusRunning
	StatusStopping = types.StatusStopping
	StatusStopped  = types.StatusStopped
	StatusError    = types.StatusError
)

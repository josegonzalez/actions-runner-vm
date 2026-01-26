// Package types contains shared types.
package types

import "context"

// RunnerState represents the runner state.
type RunnerState string

const (
	RunnerStatePending      RunnerState = "pending"
	RunnerStateProvisioning RunnerState = "provisioning"
	RunnerStateRegistering  RunnerState = "registering"
	RunnerStateIdle         RunnerState = "idle"
	RunnerStateBusy         RunnerState = "busy"
	RunnerStateDraining     RunnerState = "draining"
	RunnerStateTerminating  RunnerState = "terminating"
	RunnerStateCompleted    RunnerState = "completed"
	RunnerStateFailed       RunnerState = "failed"
)

// RunnerManager is an interface for managing runners.
type RunnerManager interface {
	CreateRunner(ctx context.Context, poolName string, jitConfig string) (string, error)
	Get(id string) interface{}
	List(poolID, state string) (interface{}, error)
	Delete(ctx context.Context, id string) error
	GetLogs(ctx context.Context, id string) (string, error)
	MarkBusy(id string, jobID int64)
	MarkIdle(id string)
}

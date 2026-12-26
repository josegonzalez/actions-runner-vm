// Package types contains shared types.
package types

import (
	"context"
	"fmt"
	"time"
)

// JobEvent describes a workflow job that started or completed on a runner.
type JobEvent struct {
	Provider    string // Whose job it is. Empty means GitHub
	RequestID   int64  // Identifies the job at its provider. On GitHub, its assignment to a scale set
	RunID       int64
	RunnerID    int64  // ID that the provider gave the runner, or 0 if unknown
	RunnerName  string // Empty when the job never reached a runner
	Labels      []string
	Repository  string
	WorkflowRef string
	JobName     string
	Result      string // Only set on completion
	QueuedAt    time.Time
	AssignedAt  time.Time
	StartedAt   time.Time // When a runner got the job
	FinishedAt  time.Time
	// Waited is how long the job waited for a runner. GitHub's jobs do not have it, since
	// their times say so. It is nil if it is not known
	Waited *time.Duration
}

// JITConfig is what a single runner needs to connect to its provider. Encoded is
// a secret until the runner has used it. Do not store it in other types: fmt does
// not use Format for unexported fields, and %s and %q follow pointers there.
type JITConfig struct {
	RunnerID int64  // ID that the provider gave the runner
	Encoded  string `json:"-"` // The start script reads it from its input
	// Secrets are parts of Encoded that are secret by themselves, such as the
	// runner's own token. GitHub's configuration has none.
	Secrets []string `json:"-"`
}

// Format prints the configuration without its secrets.
func (c JITConfig) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{%d}", c.RunnerID)
}

// JITConfigurer registers a named runner. If ctx ends once the runner may exist at
// its provider, it must still return the runner or remove it.
type JITConfigurer func(ctx context.Context, runnerName string) (*JITConfig, error)

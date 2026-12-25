// Package types contains shared types.
package types

import (
	"context"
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
}

// JITConfig is a just-in-time configuration that registers a single runner.
// Encoded is a secret until the runner has used it.
type JITConfig struct {
	RunnerID int64 // ID that the provider gave the runner
	Encoded  string
	// Secrets are parts of Encoded that are secret by themselves, such as the
	// runner's own token. GitHub's configuration has none.
	Secrets []string
}

// JITConfigurer creates the just-in-time configuration for a named runner.
type JITConfigurer func(ctx context.Context, runnerName string) (*JITConfig, error)

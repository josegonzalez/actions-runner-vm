package backend

import (
	"context"
	"io"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// instrumented counts the operations on a backend. Every method of the
// interface that takes a context is an operation.
type instrumented struct {
	types.Backend
	metrics *metrics.Metrics
}

// Instrument returns a backend that counts its operations.
func Instrument(b types.Backend, m *metrics.Metrics) types.Backend {
	return &instrumented{Backend: b, metrics: m}
}

func (b *instrumented) record(operation string, err error) {
	b.metrics.BackendOperation(b.Name(), operation, err)
}

func (b *instrumented) Initialize(ctx context.Context) error {
	err := b.Backend.Initialize(ctx)
	b.record("initialize", err)
	return err
}

func (b *instrumented) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	instance, err := b.Backend.Create(ctx, spec)
	b.record("create", err)
	return instance, err
}

func (b *instrumented) Get(ctx context.Context, id string) (*types.Instance, error) {
	instance, err := b.Backend.Get(ctx, id)
	b.record("get", err)
	return instance, err
}

func (b *instrumented) Delete(ctx context.Context, id string, force bool) error {
	err := b.Backend.Delete(ctx, id, force)
	b.record("delete", err)
	return err
}

func (b *instrumented) Start(ctx context.Context, id string) error {
	err := b.Backend.Start(ctx, id)
	b.record("start", err)
	return err
}

func (b *instrumented) Stop(ctx context.Context, id string, force bool) error {
	err := b.Backend.Stop(ctx, id, force)
	b.record("stop", err)
	return err
}

func (b *instrumented) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	result, err := b.Backend.Exec(ctx, id, cmd, stdin)
	b.record("exec", err)
	return result, err
}

func (b *instrumented) WaitForReady(ctx context.Context, id string, timeout time.Duration) error {
	err := b.Backend.WaitForReady(ctx, id, timeout)
	b.record("wait_for_ready", err)
	return err
}

func (b *instrumented) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	logs, err := b.Backend.GetLogs(ctx, id, since)
	b.record("get_logs", err)
	return logs, err
}

func (b *instrumented) CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error {
	err := b.Backend.CopyFile(ctx, id, src, dst, mode)
	b.record("copy_file", err)
	return err
}

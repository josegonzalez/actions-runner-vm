package backend

import (
	"context"
	"errors"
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

// instrumentedCloner also counts the operations of a backend that supports
// cloning.
type instrumentedCloner struct {
	*instrumented
	cloner types.Cloner
}

// Instrument returns a backend that counts its operations. It is a
// types.Cloner if b is.
func Instrument(b types.Backend, m *metrics.Metrics) types.Backend {
	wrapped := &instrumented{Backend: b, metrics: m}
	if cloner, ok := b.(types.Cloner); ok {
		return &instrumentedCloner{instrumented: wrapped, cloner: cloner}
	}
	return wrapped
}

// CreatesLocally passes on the answer of the backend, if it has one.
func (b *instrumented) CreatesLocally() bool {
	local, ok := b.Backend.(types.LocalCreator)
	return ok && local.CreatesLocally()
}

// OnThisHost passes on the answer of the backend, if it has one.
func (b *instrumented) OnThisHost(ctx context.Context) bool {
	local, ok := b.Backend.(types.LocalInstances)
	return ok && local.OnThisHost(ctx)
}

// MeasuresDisk passes on the answer of the backend, if it has one.
func (b *instrumented) MeasuresDisk() bool {
	meter, ok := b.Backend.(types.DiskMeter)
	return ok && meter.MeasuresDisk()
}

func (b *instrumented) DiskUse(ctx context.Context, id string) (int64, error) {
	meter, ok := b.Backend.(types.DiskMeter)
	if !ok {
		return 0, errors.New("the backend does not measure disks")
	}
	size, err := meter.DiskUse(ctx, id)
	b.record("disk_use", err)
	return size, err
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

func (b *instrumented) List(ctx context.Context) ([]types.ListedInstance, error) {
	instances, err := b.Backend.List(ctx)
	b.record("list", err)
	return instances, err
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

// BaseKey is not counted, since it does not use the backend.
func (b *instrumentedCloner) BaseKey(spec types.InstanceSpec) (string, error) {
	return b.cloner.BaseKey(spec)
}

func (b *instrumentedCloner) ListBases(ctx context.Context) ([]string, error) {
	names, err := b.cloner.ListBases(ctx)
	b.record("list_bases", err)
	return names, err
}

func (b *instrumentedCloner) SealBase(ctx context.Context, name, newName string) error {
	err := b.cloner.SealBase(ctx, name, newName)
	b.record("seal_base", err)
	return err
}

func (b *instrumentedCloner) Clone(ctx context.Context, base string, spec types.InstanceSpec) (*types.Instance, error) {
	instance, err := b.cloner.Clone(ctx, base, spec)
	b.record("clone", err)
	return instance, err
}

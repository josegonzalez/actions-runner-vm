package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// deletionsPerBackend is how many instances of a backend are deleted at once.
	deletionsPerBackend = 5
	// readsPerBackend is how many deletions of a backend read the output of their
	// instance at once. A job can make that take as long as it is allowed to.
	readsPerBackend = 10
	// retryDelay is how long arvm waits before it tries a deletion again, and how
	// long it keeps the record of a failed runner.
	retryDelay = 5 * time.Minute
)

var (
	// ErrDeleting means that a runner is still being deleted.
	ErrDeleting = errors.New("the runner is still being deleted")

	errStopped = errors.New("arvm is stopping")

	// errMayAppear means that there is no instance yet, but that there may be one
	// later. It wraps ErrDeleting, since nothing has failed.
	errMayAppear = fmt.Errorf("%w: its instance may still appear, since creating it was stopped at a time limit", ErrDeleting)
)

// deleteSlots limits the deletions of a backend.
type deleteSlots struct {
	reads, deletions chan struct{}
}

// withSlot runs f once there is room in slots, unless ctx ends before that.
func withSlot(ctx context.Context, slots chan struct{}, f func() error) error {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
		return f()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// deletion is an attempt to delete a runner's instance, and its record unless
// the runner failed. There is at most one for each runner.
type deletion struct {
	done chan struct{} // Closed when the attempt has ended
	err  error         // Set before done is closed
	gone bool          // The provider no longer has the runner. Protected by the mutex
}

// Delete deletes a runner and its instance, even if it has a job. The deletion
// goes on if ctx ends before it is done, and Delete returns ErrDeleting then. If
// the instance cannot be deleted, the runner stays terminating and arvm tries
// again later.
func (m *Manager) Delete(ctx context.Context, id string) error {
	d, err := m.startDelete(id)
	if err != nil {
		return err
	}
	select {
	case <-d.done:
		return d.err
	case <-ctx.Done():
		return ErrDeleting
	}
}

func (m *Manager) startDelete(id string) (*deletion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, errStopped
	}
	r, err := m.store.GetRunner(id)
	if err != nil {
		return nil, fmt.Errorf("failed to load runner %s: %w", id, err)
	}
	if r == nil {
		return nil, fmt.Errorf("runner not found: %s", id)
	}
	delete(m.warned, id) // Someone wants it gone, so say again if that does not work
	return m.terminate(r, false)
}

// terminate marks a runner as terminating and starts its deletion. gone says that
// its provider no longer has it. The caller holds the mutex.
func (m *Manager) terminate(r *store.Runner, gone bool) (*deletion, error) {
	if r.State != string(StateTerminating) {
		if r.State != string(StateFailed) {
			m.setUntouched(r.ID, true)
		}
		free := m.noteFree(r)
		r.State = string(StateTerminating)
		if err := m.store.UpdateRunner(r); err != nil {
			return nil, fmt.Errorf("failed to save runner %s: %w", r.ID, err)
		}
		if free {
			m.onFreed()
		}
	}
	return m.startDeletion(r, gone), nil
}

// startDeletion starts to delete a terminating or failed runner in the
// background, unless that is already being done. All deletions start here. The
// caller holds the mutex, and must be tracked by the wait group or have checked
// that arvm is not stopping.
func (m *Manager) startDeletion(r *store.Runner, gone bool) *deletion {
	if d := m.deletions[r.ID]; d != nil {
		d.gone = d.gone || gone
		return d
	}
	d := &deletion{done: make(chan struct{}), gone: gone}
	m.deletions[r.ID] = d
	slots := m.deleteSlots[r.BackendType]
	if slots == nil {
		slots = &deleteSlots{reads: make(chan struct{}, readsPerBackend), deletions: make(chan struct{}, deletionsPerBackend)}
		m.deleteSlots[r.BackendType] = slots
	}

	ctx, runner, creating := m.ctx, *r, m.creating[r.ID]
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runDeletion(ctx, &runner, d, slots, creating)
	}()
	return d
}

// runDeletion makes an attempt to delete a runner. creating is nil unless the
// runner's instance is still being created. Backends may not know the instance
// before that ends, so only a deletion after that shows that it is gone.
func (m *Manager) runDeletion(ctx context.Context, r *store.Runner, d *deletion, slots *deleteSlots, creating *creation) {
	var err error
	if creating != nil {
		err = m.endCreation(ctx, r, slots, creating)
	}
	if err == nil {
		err = m.deleteInstance(ctx, r, slots)
	}
	current, gone := m.instanceDeleted(ctx, r.ID, d, err)
	if current == nil {
		return
	}
	if !gone {
		err = m.deregister(ctx, current)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err == nil:
		if err = m.forget(r.ID); err == nil {
			m.log.Info().Str("runner", r.ID).Msg("Runner deleted")
		}
	case ctx.Err() == nil:
		m.log.Warn().Err(err).Str("runner", r.ID).Msg("Keeping the record of a runner to remove its registration later")
		m.save(current) // The next attempt is due some time after this one
	}
	m.endDeletion(r.ID, d, err)
}

// endCreation waits until the creation of an instance has ended. That can include
// waiting for cloud-init, so it deletes the instance once it runs, which leaves
// nothing to wait for, and cancels the creation then. It never cancels one whose
// instance does not run yet, since the backend's server could go on with it after
// its command was stopped, and then the instance would appear later.
func (m *Manager) endCreation(ctx context.Context, r *store.Runner, slots *deleteSlots, c *creation) error {
	ticker := time.NewTicker(m.earlyDeleteInterval)
	defer ticker.Stop()
	for {
		if m.deleteRunning(ctx, r, slots) {
			c.cancel()
		}
		select {
		case <-c.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// deleteRunning deletes the instance of a runner if it runs. It reports whether it
// did. Its errors do not matter, since the instance is deleted again.
func (m *Manager) deleteRunning(ctx context.Context, r *store.Runner, slots *deleteSlots) bool {
	b, err := m.backends.Get(r.BackendType)
	if err != nil {
		return false
	}
	err = m.limitedDeletion(ctx, r.ID, slots, func(ctx context.Context) error {
		instance, err := b.Get(ctx, r.InstanceID.String)
		if err != nil {
			return err
		}
		if instance.Status != types.StatusRunning {
			return fmt.Errorf("the instance is %s", instance.Status)
		}
		return b.Delete(ctx, r.InstanceID.String, true)
	})
	if err != nil {
		m.log.Debug().Err(err).Str("runner", r.ID).Msg("Waiting until the runner's instance is created before deleting it")
	}
	return err == nil
}

// limitedDeletion runs f, which deletes the instance of a runner, with a time limit.
// Waiting for a slot does not count.
func (m *Manager) limitedDeletion(ctx context.Context, id string, slots *deleteSlots, f func(ctx context.Context) error) error {
	return withSlot(ctx, slots.deletions, func() error {
		limited, cancel := context.WithTimeout(ctx, m.limits.remove)
		defer cancel()
		return m.limitError(ctx, limited, m.limits.remove, id, f(limited))
	})
}

// instanceDeleted saves the result of deleting a runner's instance. It ends the
// deletion unless the record has to be deleted too, and returns the runner then.
func (m *Manager) instanceDeleted(ctx context.Context, id string, d *deletion, err error) (r *store.Runner, gone bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, loadErr := m.store.GetRunner(id)
	if loadErr != nil {
		m.endDeletion(id, d, errors.Join(err, fmt.Errorf("failed to load runner %s: %w", id, loadErr)))
		return nil, false
	}
	if err != nil {
		if errors.Is(err, errMayAppear) || errors.Is(err, types.ErrBackendUnavailable) {
			m.log.Info().Str("runner", id).Str("reason", err.Error()).Msg("Keeping the runner for now, since its instance cannot be deleted yet")
			if r != nil && !m.returnedSince(r, err) {
				m.save(r)
			}
		} else if ctx.Err() == nil {
			m.log.Error().Err(err).Str("runner", id).Msg("Failed to delete instance, trying again later")
			if r != nil {
				m.save(r) // The next attempt is due some time after this one
			}
		}
		m.endDeletion(id, d, fmt.Errorf("failed to delete instance: %w", err))
		return nil, false
	}
	if r == nil {
		m.endDeletion(id, d, nil)
		return nil, false
	}
	delete(m.mayAppear, id)
	// Without an instance, a terminating runner took no place
	freed := (r.InstanceID.String != "" || r.State == string(StateFailed)) && m.jobIsOver(r)
	since := r.State == string(StateTerminating) && !r.CompletedAt.Valid
	if r.InstanceID.Valid || since {
		r.InstanceID = sql.NullString{}
		if since {
			r.CompletedAt = sql.NullTime{Time: m.now(), Valid: true}
		}
		if err := m.store.UpdateRunner(r); err != nil {
			m.endDeletion(id, d, fmt.Errorf("failed to save runner %s: %w", id, err))
			return nil, false
		}
	}
	if freed {
		m.onFreed()
	}
	if r.State != string(StateTerminating) {
		// A failed runner is kept for a while so that it can be inspected
		m.endDeletion(id, d, nil)
		return nil, false
	}
	return r, d.gone
}

// returnedSince reports whether the backend of a runner works again since an attempt
// to delete the runner failed with err. The next attempt is due at once then. The caller
// holds the mutex.
func (m *Manager) returnedSince(r *store.Runner, err error) bool {
	if !errors.Is(err, types.ErrBackendUnavailable) || !r.UpdatedAt.Before(m.returned[r.BackendType]) {
		return false
	}
	select {
	case m.checkNow <- struct{}{}:
	default:
	}
	return true
}

// endDeletion ends an attempt. The caller holds the mutex.
func (m *Manager) endDeletion(id string, d *deletion, err error) {
	d.err = err
	delete(m.deletions, id)
	close(d.done)
}

// forget deletes a runner's record and what is known about it in memory. The
// caller holds the mutex, so that no job can be saved for a runner that is gone.
func (m *Manager) forget(id string) error {
	if err := m.store.DeleteRunner(id); err != nil {
		return fmt.Errorf("failed to delete runner record: %w", err)
	}
	m.jitConfigs.Delete(id)
	delete(m.interrupted, id)
	delete(m.warned, id)
	delete(m.mayAppear, id)
	delete(m.offline, id)
	delete(m.notConnected, id)
	delete(m.endings, id)
	delete(m.unknownSince, id)
	return nil
}

// save saves a runner and only logs errors. The caller holds the mutex.
func (m *Manager) save(r *store.Runner) {
	if err := m.store.UpdateRunner(r); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to save runner")
	}
}

// deleteInstance deletes a runner's instance after saving its output. It succeeds
// if the instance does not exist and will not appear later, or if the backend is
// not in the configuration, so that nothing could delete it.
func (m *Manager) deleteInstance(ctx context.Context, r *store.Runner, slots *deleteSlots) error {
	name := r.InstanceID.String
	if name == "" {
		return nil
	}
	b, err := m.backends.Get(r.BackendType)
	if errors.Is(err, types.ErrBackendNotFound) {
		m.log.Error().Err(err).Str("runner", r.ID).Str("instance", name).Msg("Forgetting an instance that cannot be deleted")
		return nil
	}
	if err != nil {
		return err
	}

	if failed := r.State == string(StateFailed); failed || hasOutput(r) {
		if err := withSlot(ctx, slots.reads, func() error {
			if failed {
				m.saveConsole(ctx, r)
			}
			_ = m.saveRemains(ctx, r)
			return nil
		}); err != nil {
			return err
		}
	}
	return m.limitedDeletion(ctx, r.ID, slots, func(ctx context.Context) error {
		if m.instanceMayAppear(b, r.ID) {
			// Some backends also succeed in deleting an instance that does not exist
			if _, err := b.Get(ctx, name); errors.Is(err, types.ErrInstanceNotFound) {
				return errMayAppear
			} else if err != nil {
				return err
			}
		}
		m.mu.Lock()
		m.setUntouched(r.ID, false)
		m.mu.Unlock()
		return deleteExisting(ctx, b, name)
	})
}

// instanceMayAppear reports whether the creation of a runner's instance was stopped
// at a limit a short time ago, so that the instance can still appear.
func (m *Manager) instanceMayAppear(b types.Backend, id string) bool {
	if local, ok := b.(types.LocalCreator); ok && local.CreatesLocally() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stopped, ok := m.mayAppear[id]
	return ok && m.now().Sub(stopped) < m.limits.late
}

// deleteExisting deletes an instance. It succeeds if the backend says that the
// instance does not exist.
func deleteExisting(ctx context.Context, b types.Backend, name string) error {
	err := b.Delete(ctx, name, true)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, getErr := b.Get(ctx, name); errors.Is(getErr, types.ErrInstanceNotFound) {
		return nil
	}
	return err
}

// deleteMachine deletes a machine that no runner in the store refers to, also
// while arvm stops.
func (m *Manager) deleteMachine(ctx context.Context, b types.Backend, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.deleteTimeout)
	defer cancel()
	return deleteExisting(ctx, b, name)
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// errNoProvider means that arvm cannot ask whether a runner has a job, since the
// provider that it is registered with is not in the configuration.
var errNoProvider = errors.New("the runner's provider is not in the configuration")

// errHasJob means that an instance is kept because its runner has a job.
var errHasJob = errors.New("the runner has a job")

// warnInterval is how often arvm warns about a runner that it keeps because it
// cannot find out whether the runner has a job.
const warnInterval = 24 * time.Hour

// removal marks a runner whose provider is being asked to remove it. The mark
// stays until the answer has been applied to the runner's state, so that nothing
// else asks for the same runner or acts on the state before that.
type removal struct {
	done   chan struct{} // Closed when the mark is removed
	answer types.Removal // Set before done is closed. Empty after an error
}

// askProvider asks a runner's provider to remove it unless it has a job. Without an
// instance, or once its job is over, it cannot have one.
func (m *Manager) askProvider(ctx context.Context, r *store.Runner) (types.Removal, error) {
	if p := m.provider(r.Provider); p != nil {
		if r.InstanceID.String == "" || r.JobEndedAt.Valid {
			return p.Deregister(ctx, r.Name, r.GitHubRunnerID.Int64)
		}
		return p.RemoveUnlessBusy(ctx, r.Name, r.GitHubRunnerID.Int64)
	}
	// A terminating runner is deleted in any case, so there is no need to ask.
	// Only GitHub's runners are kept without an answer.
	if r.State == string(StateTerminating) || r.Provider != config.ProviderGitHub {
		return types.RemovalDone, nil
	}
	return "", errNoProvider
}

// removeUnlessBusy asks a runner's provider to remove it unless it has a job,
// and passes the answer to apply. wanted decides whether to ask, and again
// whether the answer still matters. Both are called with the mutex held.
//
// If the runner is already marked, it waits for that removal to end or, without
// wait, returns. asked reports whether it sent a request. If ctx ends before
// there is an answer, the runner is not changed.
func (m *Manager) removeUnlessBusy(ctx context.Context, id string, wait bool, wanted func(r *store.Runner) bool, apply func(r *store.Runner, answer types.Removal, err error)) (asked bool, err error) {
	for {
		r, own, other, err := m.markRemoval(id, wanted)
		if other != nil && wait {
			select {
			case <-other.done:
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		if own == nil {
			return false, err
		}

		answer, err := m.askProvider(ctx, r)
		m.endRemoval(id, own, answer, func(r *store.Runner) {
			if (err == nil || ctx.Err() == nil) && wanted(r) {
				apply(r, answer, err)
			}
		})
		return true, err
	}
}

// markRemoval marks a runner if it is wanted. It returns either its own mark or,
// if there is one already, the other.
func (m *Manager) markRemoval(id string, wanted func(r *store.Runner) bool) (r *store.Runner, own, other *removal, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if other := m.removals[id]; other != nil {
		return nil, nil, other, nil
	}
	r, err = m.store.GetRunner(id)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to load runner %s: %w", id, err)
	}
	if r == nil || !wanted(r) {
		return nil, nil, nil, nil
	}
	if m.disablesFirst(r) && !r.Disabled {
		// Before it is asked, in case arvm stops before there is an answer
		if err := m.store.SetRunnerDisabled(id, true); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to save runner %s: %w", id, err)
		}
		r.Disabled = true
	}
	own = &removal{done: make(chan struct{})}
	m.removals[id] = own
	return r, own, nil, nil
}

// disablesFirst reports whether asking about a runner disables it, which can take
// minutes.
func (m *Manager) disablesFirst(r *store.Runner) bool {
	p := m.provider(r.Provider)
	return p != nil && p.disables() && r.InstanceID.String != "" && !r.JobEndedAt.Valid
}

// endRemoval applies an answer to a runner, if it still has a record, and then
// removes its mark.
func (m *Manager) endRemoval(id string, own *removal, answer types.Removal, apply func(r *store.Runner)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, err := m.store.GetRunner(id); err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
	} else if r != nil {
		if answer == types.RemovalHasJob && r.Disabled {
			// It counts as a runner for that job
			if err := m.store.SetRunnerDisabled(id, false); err != nil {
				m.log.Error().Err(err).Str("runner", id).Msg("Failed to save runner")
			}
			r.Disabled = false
		}
		if answer == types.RemovalHasJob || answer == types.RemovalUnknown {
			m.noteJob(id)
		}
		apply(r)
	}
	own.answer = answer
	delete(m.removals, id)
	close(own.done)
}

// deregisterLimit is how long arvm keeps the record of a runner whose instance is
// gone, but whose provider cannot be asked to remove the registration.
const deregisterLimit = 24 * time.Hour

// deregister removes a runner whose instance is gone from its provider. If that
// is already being done, it waits, so that no registration is left behind. It
// returns an error if ctx ended, or if arvm has to try again later.
func (m *Manager) deregister(ctx context.Context, r *store.Runner) error {
	if r.GitHubRunnerID.Int64 == 0 {
		return nil
	}
	m.mu.Lock()
	other := m.removals[r.ID]
	m.mu.Unlock()
	if other != nil {
		select {
		case <-other.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if other.answer.Gone() {
			return nil
		}
	}

	any := func(*store.Runner) bool { return true }
	_, err := m.removeUnlessBusy(ctx, r.ID, true, any, func(_ *store.Runner, answer types.Removal, _ error) {
		if answer == types.RemovalHasJob {
			m.log.Warn().Str("runner", r.ID).Msg("Runner stays registered until its provider ends its job")
		}
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return m.deregistered(r, err)
}

// deregistered decides what an error of removing the registration of a runner
// without an instance means. It returns an error if arvm has to try again later. That
// wraps ErrDeleting, since the runner is still being deleted.
func (m *Manager) deregistered(r *store.Runner, err error) error {
	if err == nil {
		return nil
	}
	if isOutage(err) && m.now().Sub(r.CompletedAt.Time) < deregisterLimit {
		return fmt.Errorf("%w: its instance is gone, but its registration could not be removed yet: %w", ErrDeleting, err)
	}
	m.log.Error().Err(err).Str("runner", r.ID).Str("name", r.Name).Msg("Failed to deregister runner, so it may stay registered")
	return nil
}

// warnKept warns that a runner's instance is kept because of err, at most once a
// day for each runner. The caller holds the mutex.
func (m *Manager) warnKept(r *store.Runner, err error) {
	if last, ok := m.warned[r.ID]; ok && m.now().Sub(last) < warnInterval {
		return
	}
	m.warned[r.ID] = m.now()
	m.log.Warn().Err(err).Str("runner", r.ID).Str("command", "arvmctl runner delete "+r.ID).
		Msg("Keeping the instance of this runner, since it has or may have a job. The command deletes it anyway")
}

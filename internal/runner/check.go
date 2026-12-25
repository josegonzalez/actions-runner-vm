package runner

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// reconcileGrace is how long a runner is left alone after a state change. Its
// completion message usually arrives within that time.
const reconcileGrace = 2 * time.Minute

// outage has the errors of providers that cannot be reached in a round of checks.
// Other runners wait for the next round then, since each request could take long.
type outage map[string]error

// noteFailure records the error of a request about a runner, which may be nil.
func (m *Manager) noteFailure(down outage, r *store.Runner, err error) {
	if errors.Is(err, types.ErrProviderUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		down[r.Provider] = err
		m.mu.Lock()
		defer m.mu.Unlock()
		m.lastFailed[r.Provider] = r.ID
	}
}

// check does one round of checks on all runners. It only waits for providers,
// since instances are deleted in the background.
func (m *Manager) check(ctx context.Context) {
	down := outage{}
	for _, r := range m.listToCheck() {
		switch State(r.State) {
		case StateRegistering:
			m.checkInterrupted(ctx, r, down)
		case StateTerminating, StateFailed:
			m.checkStale(ctx, r, down)
		default:
			m.reconcile(ctx, r, down)
		}
	}
}

// listToCheck returns the runners that need checks. It starts after the one
// whose request ended the last round, so that a request that always fails does
// not keep the others from being checked. It only logs errors.
func (m *Manager) listToCheck() []*store.Runner {
	var runners []*store.Runner
	for _, state := range []State{StateRegistering, StateTerminating, StateFailed, StateIdle, StateBusy} {
		rs, err := m.store.ListRunners("", string(state))
		if err != nil {
			m.log.Error().Err(err).Str("state", string(state)).Msg("Failed to list runners")
			continue
		}
		runners = append(runners, rs...)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	runners = slices.DeleteFunc(runners, func(r *store.Runner) bool {
		return r.State == string(StateRegistering) && !m.interrupted[r.ID]
	})
	seen := func(r *store.Runner) int { // 1 for those up to the last one that failed
		if last, ok := m.lastFailed[r.Provider]; ok && r.ID <= last {
			return 1
		}
		return 0
	}
	slices.SortFunc(runners, func(a, b *store.Runner) int {
		return cmp.Or(cmp.Compare(seen(a), seen(b)), cmp.Compare(a.ID, b.ID))
	})
	return runners
}

// skipped reports whether a runner has to wait for the next round. If its instance
// is kept because of that, it warns when that is due. wanted is as in
// removeUnlessBusy.
func (m *Manager) skipped(ctx context.Context, r *store.Runner, down outage, wanted func(r *store.Runner) bool) bool {
	err := down[r.Provider]
	if err == nil || ctx.Err() != nil {
		return ctx.Err() != nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, loadErr := m.store.GetRunner(r.ID)
	if loadErr != nil {
		m.log.Error().Err(loadErr).Str("runner", r.ID).Msg("Failed to load runner")
	} else if current != nil && wanted(current) {
		m.warnKept(current, err)
	}
	return true
}

// checkInterrupted asks about a runner that was registered but not ready when
// arvm stopped, since it may have a job. Its setup did not fail, so it never
// becomes failed.
func (m *Manager) checkInterrupted(ctx context.Context, r *store.Runner, down outage) {
	registering := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
	if m.skipped(ctx, r, down, registering) {
		return
	}
	_, err := m.removeUnlessBusy(ctx, r.ID, false, registering, func(r *store.Runner, answer types.Removal, err error) {
		switch {
		case err != nil:
			m.warnKept(r, err)
		case answer == types.RemovalDone:
			m.log.Info().Str("runner", r.ID).Msg("Deleting runner whose setup was interrupted")
			if _, err := m.terminate(r, true); err != nil {
				m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
			}
		default:
			m.keepIdle(r, answer)
		}
	})
	m.noteFailure(down, r, err)
}

// keepIdle marks a registered runner whose setup did not finish as idle, since it
// has a job or had one. The caller holds the mutex.
func (m *Manager) keepIdle(r *store.Runner, answer types.Removal) {
	m.log.Info().Str("runner", r.ID).Str("answer", string(answer)).Msg("Keeping runner whose setup did not finish")
	r.State = string(StateIdle)
	m.save(r)
}

// checkStale tries again to delete the instance of a terminating or failed runner,
// or forgets it if it failed some time ago.
func (m *Manager) checkStale(ctx context.Context, r *store.Runner, down outage) {
	state := r.State
	// The caller holds the mutex. Each attempt that fails updates the runner
	due := func(r *store.Runner) bool {
		return r.State == state && m.deletions[r.ID] == nil && m.now().Sub(r.UpdatedAt) > retryDelay
	}
	if r.InstanceID.String == "" || r.GitHubRunnerID.Int64 == 0 {
		m.cleanupUnregistered(r.ID, due)
		return
	}
	if m.skipped(ctx, r, down, due) {
		return
	}

	// The first attempt may have failed long ago, so ask again
	_, err := m.removeUnlessBusy(ctx, r.ID, false, due, func(r *store.Runner, answer types.Removal, err error) {
		if answer.Gone() {
			m.startDeletion(r, true)
			return
		}
		if err == nil {
			err = errHasJob
		}
		m.warnKept(r, err)
		m.save(r)
	})
	m.noteFailure(down, r, err)
}

// cleanupUnregistered deletes a runner that has no instance or was never
// registered, so that it cannot have a job.
func (m *Manager) cleanupUnregistered(id string, due func(r *store.Runner) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err == nil && r != nil && due(r) {
		if r.State == string(StateFailed) && r.InstanceID.String == "" {
			err = m.forget(id)
		} else {
			m.startDeletion(r, false)
		}
	}
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to clean up runner")
	}
}

// reconcile deletes an idle or busy runner that its provider no longer knows. A
// runner unregisters after its job, so it is done but its completion message was
// missed.
func (m *Manager) reconcile(ctx context.Context, r *store.Runner, down outage) {
	p := m.provider(r)
	if p == nil || down[r.Provider] != nil || ctx.Err() != nil || !m.settled(r) {
		return
	}
	exists, err := bounded(ctx, m.requestTimeout, func(ctx context.Context) (bool, error) {
		return p.RunnerExists(ctx, r.Name)
	})
	m.noteFailure(down, r, err)
	if err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to look up runner on GitHub")
		return
	}
	if exists {
		return
	}
	if err := m.deleteUnknown(r.ID); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
	}
}

// settled reports whether a runner is idle or busy, and has been for a while.
func (m *Manager) settled(r *store.Runner) bool {
	return (r.State == string(StateIdle) || r.State == string(StateBusy)) && m.now().Sub(r.UpdatedAt) >= reconcileGrace
}

// deleteUnknown deletes a runner that its provider does not know, unless its state
// changed a moment ago.
func (m *Manager) deleteUnknown(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err != nil || r == nil || !m.settled(r) {
		return err
	}
	m.log.Info().Str("runner", id).Msg("Deleting runner that GitHub no longer knows")
	_, err = m.terminate(r, true)
	return err
}

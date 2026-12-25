package runner

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// reconcileGrace is how long a runner is left alone after a state change. Its
// completion message usually arrives within that time.
const reconcileGrace = 2 * time.Minute

// outage has the providers that cannot be reached in a round of checks. Other
// runners wait for the next round then, since each request could take long.
type outage map[string]bool

// note records the error of a request about a runner, which may be nil.
func (o outage) note(r *store.Runner, err error) {
	if errors.Is(err, types.ErrProviderUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		o[r.Provider] = true
	}
}

// check does one round of checks on all runners. It only waits for providers,
// since instances are deleted in the background.
func (m *Manager) check(ctx context.Context) {
	down := outage{}
	m.checkInterrupted(ctx, down)
	m.cleanupStaleRunners(ctx, down)
	m.reconcile(ctx, down)
}

// listIn returns the runners in the given states. It only logs errors.
func (m *Manager) listIn(states ...State) []*store.Runner {
	var runners []*store.Runner
	for _, state := range states {
		rs, err := m.store.ListRunners("", string(state))
		if err != nil {
			m.log.Error().Err(err).Str("state", string(state)).Msg("Failed to list runners")
			continue
		}
		runners = append(runners, rs...)
	}
	return runners
}

// checkInterrupted asks about the runners that were registered but not ready
// when arvm stopped, since each may have a job. Their setup did not fail, so they
// never become failed.
func (m *Manager) checkInterrupted(ctx context.Context, down outage) {
	m.mu.Lock()
	ids := slices.Sorted(maps.Keys(m.interrupted))
	m.mu.Unlock()

	registering := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
	for _, id := range ids {
		r, err := m.store.GetRunner(id)
		if err != nil {
			m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
			continue
		}
		if r == nil || !registering(r) {
			m.mu.Lock()
			delete(m.interrupted, id)
			m.mu.Unlock()
			continue
		}
		if down[r.Provider] || ctx.Err() != nil {
			continue
		}

		_, err = m.removeUnlessBusy(ctx, id, false, registering, func(r *store.Runner, answer types.Removal, err error) {
			switch {
			case err != nil:
				m.warnKept(r, err)
			case answer == types.RemovalDone:
				m.log.Info().Str("runner", id).Msg("Deleting runner whose setup was interrupted")
				if _, err := m.terminate(r, true); err != nil {
					m.log.Error().Err(err).Str("runner", id).Msg("Failed to delete runner")
				}
			default:
				m.keepIdle(r, answer)
			}
		})
		down.note(r, err)
	}
}

// keepIdle marks a registered runner whose setup did not finish as idle, since it
// has a job or had one. The caller holds the mutex.
func (m *Manager) keepIdle(r *store.Runner, answer types.Removal) {
	m.log.Info().Str("runner", r.ID).Str("answer", string(answer)).Msg("Keeping runner whose setup did not finish")
	r.State = string(StateIdle)
	m.save(r)
}

// cleanupStaleRunners tries again to delete instances that could not be deleted,
// and forgets runners that failed some time ago.
func (m *Manager) cleanupStaleRunners(ctx context.Context, down outage) {
	for _, r := range m.listIn(StateTerminating, StateFailed) {
		state := r.State
		// The caller holds the mutex. Each attempt that fails updates the runner
		due := func(r *store.Runner) bool {
			return r.State == state && m.deletions[r.ID] == nil && m.now().Sub(r.UpdatedAt) > retryDelay
		}
		if r.InstanceID.String == "" || r.GitHubRunnerID.Int64 == 0 {
			m.cleanupUnregistered(r.ID, due)
			continue
		}
		if down[r.Provider] || ctx.Err() != nil {
			continue
		}

		// The first attempt may have failed long ago, so ask again
		_, err := m.removeUnlessBusy(ctx, r.ID, false, due, func(r *store.Runner, answer types.Removal, err error) {
			if answer.Gone() {
				m.startDeletion(r, true)
				return
			}
			if err != nil {
				m.warnKept(r, err)
			} else {
				m.log.Info().Str("runner", r.ID).Msg("Keeping the instance of a runner that has a job")
			}
			m.save(r)
		})
		down.note(r, err)
	}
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

// reconcile deletes runners that their provider no longer knows. A runner
// unregisters after its job, so these are done but their completion message was
// missed.
func (m *Manager) reconcile(ctx context.Context, down outage) {
	for _, r := range m.listIn(StateIdle, StateBusy) {
		p := m.provider(r)
		if p == nil || down[r.Provider] || ctx.Err() != nil || m.now().Sub(r.UpdatedAt) < reconcileGrace {
			continue
		}
		exists, err := bounded(ctx, m.requestTimeout, func(ctx context.Context) (bool, error) {
			return p.RunnerExists(ctx, r.Name)
		})
		down.note(r, err)
		if err != nil {
			m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to look up runner on GitHub")
			continue
		}
		if exists {
			continue
		}
		m.log.Info().Str("runner", r.ID).Msg("Deleting runner that GitHub no longer knows")
		if err := m.deleteUnknown(r.ID); err != nil {
			m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
		}
	}
}

// deleteUnknown deletes an idle or busy runner that its provider does not know.
func (m *Manager) deleteUnknown(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err != nil || r == nil || (r.State != string(StateIdle) && r.State != string(StateBusy)) {
		return err
	}
	_, err = m.terminate(r, true)
	return err
}

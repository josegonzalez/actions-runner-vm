package runner

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// reconcileGrace is how long a runner is left alone after a state change. Its
// completion message usually arrives within that time.
const reconcileGrace = 2 * time.Minute

// outage has the errors of providers that cannot be reached in a round of checks.
// Other runners wait for the next round then, since each request could take long. A
// provider that has answered has an entry without an error.
type outage map[string]error

// isOutage reports whether other requests to the provider would fail like this one.
func isOutage(err error) bool {
	return errors.Is(err, types.ErrProviderUnavailable) || errors.Is(err, context.DeadlineExceeded)
}

// noteFailure records the error of a request about a runner, which may be nil.
func (m *Manager) noteFailure(down outage, r *store.Runner, err error) {
	if !isOutage(err) {
		err = nil
	}
	if down[r.Provider] == nil {
		down[r.Provider] = err
	}
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.lastFailed[r.Provider] = r.ID
	}
}

// check does one round of checks on all runners. It only waits for providers,
// since instances are deleted in the background.
func (m *Manager) check(ctx context.Context) {
	m.checkKept() // First, since a provider that does not answer must not delay it
	// A request to remove a runner can always fail for that runner alone, which must not
	// keep others from being replaced
	down, lookups := outage{}, outage{}
	for _, r := range m.listToCheck() {
		switch State(r.State) {
		case StateRegistering:
			m.checkInterrupted(ctx, r, down)
		case StateTerminating, StateFailed:
			m.checkStale(ctx, r, down)
		case StateKept:
			m.checkRegistration(ctx, r, down)
		default:
			before := down[r.Provider]
			m.checkRunning(ctx, r, down)
			if before == nil {
				lookups[r.Provider] = down[r.Provider]
			}
		}
	}
	m.checkConnections(ctx, lookups)
}

// ask asks a provider about a runner like removeUnlessBusy, unless something else
// does already. An answer that can take minutes does not hold up the round of checks.
// All that need one in the same round are asked together, once the provider has answered
// a short request.
func (m *Manager) ask(ctx context.Context, r *store.Runner, down outage, wanted func(r *store.Runner) bool, apply func(r *store.Runner, answer types.Removal, err error)) {
	if m.disablesFirst(r) {
		if _, known := down[r.Provider]; !known && m.canAsk(r.ID, wanted) {
			_, err := m.lookUp(ctx, r)
			m.noteFailure(down, r, err)
			if m.skipped(ctx, r, down, wanted) {
				return
			}
		}
		m.askLater(ctx, r, wanted, apply)
		return
	}
	asked, err := m.removeUnlessBusy(ctx, r.ID, false, wanted, apply)
	if asked {
		m.noteFailure(down, r, err)
	}
}

// askLater is like ask, but always in the background.
func (m *Manager) askLater(ctx context.Context, r *store.Runner, wanted func(r *store.Runner) bool, apply func(r *store.Runner, answer types.Removal, err error)) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		_, _ = m.removeUnlessBusy(ctx, r.ID, false, wanted, apply)
	}()
}

// canAsk reports whether removeUnlessBusy would ask about a runner now.
func (m *Manager) canAsk(id string, wanted func(r *store.Runner) bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	return err == nil && r != nil && m.removals[id] == nil && wanted(r)
}

// found is what a provider says about a runner.
type found struct{ exists, online bool }

// lookUp asks a provider whether it knows a runner.
func (m *Manager) lookUp(ctx context.Context, r *store.Runner) (found, error) {
	p := m.provider(r.Provider)
	return bounded(ctx, m.requestTimeout, func(ctx context.Context) (found, error) {
		exists, online, err := p.RunnerExists(ctx, r.Name, r.GitHubRunnerID.Int64)
		return found{exists, online}, err
	})
}

// listToCheck returns the runners that need checks. It starts after the one
// whose request ended the last round, so that a request that always fails does
// not keep the others from being checked. It only logs errors.
func (m *Manager) listToCheck() []*store.Runner {
	var runners []*store.Runner
	for _, state := range []State{StateRegistering, StateTerminating, StateFailed, StateKept, StateIdle, StateBusy} {
		rs, err := m.store.ListRunners("", string(state))
		if err != nil {
			m.log.Error().Err(err).Str("state", string(state)).Msg("Failed to list runners")
			continue
		}
		runners = append(runners, rs...)
	}

	m.mu.Lock()
	runners = slices.DeleteFunc(runners, func(r *store.Runner) bool {
		return r.State == string(StateRegistering) && !m.interrupted[r.ID]
	})
	m.mu.Unlock()
	m.sortToAsk(runners)
	return runners
}

// sortToAsk sorts runners as listToCheck needs it.
func (m *Manager) sortToAsk(runners []*store.Runner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := func(r *store.Runner) int { // 1 for those up to the last one that failed
		if last, ok := m.lastFailed[r.Provider]; ok && r.ID <= last {
			return 1
		}
		return 0
	}
	slices.SortFunc(runners, func(a, b *store.Runner) int {
		return cmp.Or(cmp.Compare(seen(a), seen(b)), cmp.Compare(a.ID, b.ID))
	})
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
	m.ask(ctx, r, down, registering, func(r *store.Runner, answer types.Removal, err error) {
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
	// The caller holds the mutex. An attempt that fails updates the runner, unless its
	// provider could not be reached
	due := func(r *store.Runner) bool {
		if r.State != state || m.deletions[r.ID] != nil {
			return false
		}
		// The last attempt may have failed only since the backend did not work
		returned := r.InstanceID.String != "" && r.UpdatedAt.Before(m.returned[r.BackendType])
		return returned || m.now().Sub(r.UpdatedAt) > retryDelay
	}
	if r.GitHubRunnerID.Int64 == 0 || (r.InstanceID.String == "" && state == string(StateFailed)) {
		m.cleanupUnregistered(r.ID, due)
		return
	}
	if r.InstanceID.String == "" {
		m.retryDeregister(ctx, r, down, due)
		return
	}
	if state == string(StateTerminating) && (r.JobStoppedAt.Valid || r.JobEndedAt.Valid) {
		// Its job is over, or its provider can still refuse to remove it because of the job
		m.cleanupUnregistered(r.ID, due)
		return
	}
	if m.skipped(ctx, r, down, due) {
		return
	}

	// The first attempt may have failed long ago, so ask again
	m.ask(ctx, r, down, due, func(r *store.Runner, answer types.Removal, err error) {
		if answer.Gone() {
			m.startDeletion(r, true)
			return
		}
		if err == nil {
			err = errHasJob
		}
		m.warnKept(r, err)
		// After an outage, the next round tries again. A provider that disables the
		// runner has just answered, so this attempt counts
		if !isOutage(err) || m.disablesFirst(r) {
			m.save(r)
		}
	})
}

// retryDeregister tries again to remove the registration of a runner whose instance
// is gone, and forgets the runner then.
func (m *Manager) retryDeregister(ctx context.Context, r *store.Runner, down outage, due func(r *store.Runner) bool) {
	if down[r.Provider] != nil || ctx.Err() != nil {
		return
	}
	m.ask(ctx, r, down, due, func(r *store.Runner, _ types.Removal, err error) {
		if err := m.deregistered(r, err); err != nil {
			m.log.Debug().Err(err).Str("runner", r.ID).Msg("Trying again later")
			m.save(r)
			return
		}
		m.startDeletion(r, true)
	})
}

// cleanupUnregistered deletes a runner without asking its provider: one that was never
// registered, one that failed and has no instance, so that it cannot have a job, or one
// whose job is over or was stopped by arvm.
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

// checkRunning checks an idle or busy runner.
func (m *Manager) checkRunning(ctx context.Context, r *store.Runner, down outage) {
	switch idle := r.State == string(StateIdle); {
	case idle && (m.moved(r) || r.Disabled):
		// A disabled one gets no jobs, but had no answer yet
		m.removeIdle(ctx, r, down)
	case m.provider(r.Provider) == nil:
		m.keepBusy(r)
	default:
		m.reconcile(ctx, r, down)
	}
}

// moved reports whether a runner's provider is not the one of its pool any more, or
// not in the configuration, so that the pool has no use for the runner.
func (m *Manager) moved(r *store.Runner) bool {
	if m.provider(r.Provider) == nil {
		return true
	}
	p := m.poolMgr.Get(r.PoolID)
	return p != nil && p.Config.Provider != r.Provider
}

// RemoveMoved deletes idle runners whose pool now has another provider, as every
// round of checks does. Call it between Start and listening for jobs, so that new
// runners find room. It takes about as long as one request may at most. The runners
// that are left, and those whose provider needs longer, are checked in the background.
func (m *Manager) RemoveMoved(ctx context.Context) {
	runners, err := m.store.ListRunners("", string(StateIdle))
	if err != nil {
		m.log.Error().Err(err).Msg("Failed to list idle runners")
		return
	}
	limited, cancel := context.WithTimeout(ctx, m.requestTimeout)
	defer cancel()
	down := outage{}
	for _, r := range runners {
		if !m.moved(r) || m.skipped(limited, r, down, isIdle) {
			continue
		}
		if m.disablesFirst(r) {
			m.askLater(ctx, r, isIdle, m.idleAnswer)
			continue
		}
		// The first round of checks may ask about it already
		_, err := m.removeUnlessBusy(limited, r.ID, true, isIdle, m.idleAnswer)
		m.noteFailure(down, r, err)
	}
}

func isIdle(r *store.Runner) bool { return r.State == string(StateIdle) }

// removeIdle deletes an idle runner unless it has a job.
func (m *Manager) removeIdle(ctx context.Context, r *store.Runner, down outage) {
	if !m.skipped(ctx, r, down, isIdle) {
		m.ask(ctx, r, down, isIdle, m.idleAnswer)
	}
}

// idleAnswer applies an answer to an idle runner that is not needed. The caller holds
// the mutex.
func (m *Manager) idleAnswer(r *store.Runner, answer types.Removal, err error) {
	switch {
	case err != nil:
		m.warnKept(r, err)
		return
	case answer == types.RemovalHasJob, answer == types.RemovalUnknown && !m.settled(r):
		// The messages about the job arrive soon
		return
	}
	m.log.Info().Str("runner", r.ID).Str("answer", string(answer)).Msg("Deleting idle runner that is not needed")
	if _, err := m.terminate(r, true); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
	}
}

// keepBusy warns about a busy runner whose provider is not in the configuration, so
// that arvm does not notice when its job ends.
func (m *Manager) keepBusy(r *store.Runner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, err := m.store.GetRunner(r.ID)
	if err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to load runner")
	} else if current != nil && current.State == string(StateBusy) {
		m.warnKept(current, errNoProvider)
	}
}

// reconcile deletes an idle or busy runner that its provider no longer knows. A
// runner unregisters after its job, so it is done but its completion message was
// missed. It also deletes an idle runner that is not connected in two checks in a
// row, for example since its host was restarted, unless it has a job.
func (m *Manager) reconcile(ctx context.Context, r *store.Runner, down outage) {
	wasOffline := m.setOffline(r.ID, false)
	if ctx.Err() != nil || !m.settled(r) {
		return
	}
	if down[r.Provider] != nil {
		m.deleteUnknown(r.ID, false)
		return
	}
	found, err := m.lookUp(ctx, r)
	m.noteFailure(down, r, err)
	if found.exists {
		m.mu.Lock()
		delete(m.unknownSince, r.ID)
		m.mu.Unlock()
	}
	switch {
	case err != nil:
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to look up runner at " + providerTitle(r.Provider))
		m.deleteUnknown(r.ID, false)
	case !found.exists:
		m.deleteUnknown(r.ID, true)
	case found.online || r.State != string(StateIdle):
	case !wasOffline:
		m.setOffline(r.ID, true)
	default:
		m.log.Info().Str("runner", r.ID).Msg("Checking whether an idle runner that is offline can be deleted")
		m.removeIdle(ctx, r, down)
	}
}

// setOffline notes whether a runner is offline, and returns what was noted before.
func (m *Manager) setOffline(id string, offline bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	before := m.offline[id]
	if offline {
		m.offline[id] = true
	} else {
		delete(m.offline, id)
	}
	return before
}

func providerTitle(provider string) string {
	if provider == config.ProviderGitea {
		return "Gitea"
	}
	return "GitHub"
}

// settled reports whether a runner is idle or busy, and has been for a while.
func (m *Manager) settled(r *store.Runner) bool {
	return (r.State == string(StateIdle) || r.State == string(StateBusy)) && m.now().Sub(r.UpdatedAt) >= reconcileGrace
}

// deleteUnknown deletes a runner that its provider does not know, unless its state changed
// a moment ago or the result of its job can still arrive. If the provider does not answer,
// that only applies to a runner that it did not know before. It only logs errors.
func (m *Manager) deleteUnknown(id string, answers bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, noted := m.unknownSince[id]; !answers && !noted {
		return
	}
	r, err := m.store.GetRunner(id)
	if err == nil && r != nil && m.settled(r) && !m.awaitsResult(r, answers) {
		m.log.Info().Str("runner", id).Msg("Deleting runner that " + providerTitle(r.Provider) + " no longer knows")
		m.lose(id)
		m.noteJob(id)
		_, err = m.terminate(r, true)
	}
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to delete runner")
	}
}

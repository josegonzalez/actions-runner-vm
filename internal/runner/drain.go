package runner

import (
	"context"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Times between rounds that remove the runners of closed pools.
const (
	drainInterval = time.Minute
	// drainDelay is the least time between rounds that changes start, so that many
	// changes do not cause many requests to providers.
	drainDelay = 5 * time.Second
)

// drainLoop removes the runners of closed pools: now, after each change that closes
// pools, and regularly, since a provider may not have answered before.
func (m *Manager) drainLoop(ctx context.Context) {
	ticker := time.NewTicker(m.drainInterval)
	defer ticker.Stop()
	var changed time.Time // Start of the last round after a change
	for {
		m.drain(ctx)
		m.poolMgr.RemindOfPause()
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
		case <-m.poolMgr.Closed():
			select {
			case <-ctx.Done():
				return
			case <-m.stopCh:
				return
			case <-time.After(time.Until(changed.Add(m.drainDelay))):
			}
			select {
			case <-m.poolMgr.Closed(): // The next round includes it
			default:
			}
			changed = time.Now()
		}
	}
}

// drain removes the runners of closed pools that have no job. It goes through all
// runners, since those of a pool that is not in the configuration count too while arvm
// is paused. It only waits for providers.
func (m *Manager) drain(ctx context.Context) {
	var runners []*store.Runner
	for _, state := range []State{StatePending, StateProvisioning, StateRegistering, StateIdle} {
		rs, err := m.store.ListRunners("", string(state))
		if err != nil {
			m.log.Error().Err(err).Str("state", string(state)).Msg("Failed to list runners")
			continue
		}
		for _, r := range rs {
			if !m.poolMgr.IsClosed(r.PoolID) {
				continue // Usually all of them, so do not load each one again
			}
			if isUnregistered(r) {
				m.removeUnregistered(r.ID)
			} else {
				runners = append(runners, r)
			}
		}
	}

	m.sortToAsk(runners)
	down := outage{}
	for _, r := range runners {
		closed := func(r *store.Runner) bool { return isRegistered(r) && m.poolMgr.IsClosed(r.PoolID) }
		if m.skipped(ctx, r, down, closed) {
			continue
		}
		asked := false
		m.ask(ctx, r, down, func(r *store.Runner) bool {
			// The answer matters even if the pool was opened meanwhile, since the
			// registration can be gone
			asked = asked || closed(r)
			return asked && isRegistered(r)
		}, m.drained)
	}
}

func isUnregistered(r *store.Runner) bool {
	return r.State == string(StatePending) || r.State == string(StateProvisioning)
}

func isRegistered(r *store.Runner) bool {
	return r.State == string(StateRegistering) || r.State == string(StateIdle)
}

// removeUnregistered deletes a runner of a closed pool that is not registered yet, so
// that it cannot have a job. If it is just being registered, provisionRunner removes
// the registration.
func (m *Manager) removeUnregistered(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err == nil && r != nil && isUnregistered(r) && m.poolMgr.IsClosed(r.PoolID) {
		m.log.Info().Str("runner", id).Msg("Deleting a new runner, since its pool is closed")
		_, err = m.terminate(r, false)
	}
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to delete runner")
	}
}

// drained applies the answer about a runner of a closed pool. The caller holds the
// mutex.
func (m *Manager) drained(r *store.Runner, answer types.Removal, err error) {
	switch {
	case err != nil:
		m.warnKept(r, err)
		return
	case answer != types.RemovalDone:
		// The messages about its job arrive soon. If the provider does not know the
		// runner, check decides
		return
	}
	m.log.Info().Str("runner", r.ID).Msg("Deleting a runner without a job, since its pool is closed")
	if _, err := m.terminate(r, true); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
	}
}

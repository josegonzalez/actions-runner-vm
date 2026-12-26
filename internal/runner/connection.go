package runner

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// connectionsPerRound is how many idle runners a round of checks asks about. Each
// takes a request, and providers limit those for each hour.
const connectionsPerRound = 20

// A new runner that is not connected after connectSoon is asked about less often,
// since it probably never will be.
const (
	connectSoon         = 30 * time.Second
	connectLateInterval = 15 * time.Second
)

// askConnection asks whether a runner is connected.
func (m *Manager) askConnection(ctx context.Context, p connectionProvider, r *store.Runner) (types.Connection, error) {
	return bounded(ctx, m.requestTimeout, func(ctx context.Context) (types.Connection, error) {
		return p.RunnerConnection(ctx, r.Name, r.GitHubRunnerID.Int64)
	})
}

// waitUntilConnected waits until a runner that was started is connected, and marks
// it as idle then. It reports whether the setup worked, which is also so if the
// runner got a job. A runner that does not connect in time fails like one whose
// setup ended with an error, but only if the provider says that it is offline.
// Without a clear answer it is idle too, and checkConnections asks again.
//
// It returns false if someone deleted the runner, or if arvm stops. The next start
// handles the runner then.
func (m *Manager) waitUntilConnected(ctx context.Context, id string) bool {
	start := time.Now()
	var answer types.Connection
	var err error
	// Asking right away would be too early for any runner. The last question is at
	// the limit, so that no runner is removed because of an older answer.
	for waited := time.Duration(-1); ; {
		r, loadErr := m.store.GetRunner(id)
		if loadErr != nil {
			return m.setupFailed(ctx, id, fmt.Errorf("failed to load runner %s: %w", id, loadErr))
		}
		if r == nil || r.State != string(StateRegistering) {
			return m.hasGotJob(id)
		}
		p, ok := m.provider(r.Provider).(connectionProvider)
		if !ok {
			return m.markReady(ctx, id)
		}
		if waited >= 0 {
			// The time limit does not apply to a request, so that it has an answer
			if answer, err = m.askConnection(ctx, p, r); answer == types.ConnectionOnline {
				return m.markReady(ctx, id)
			}
		}

		if ctx.Err() != nil {
			return false
		}
		if waited >= m.limits.connect {
			break
		}

		interval := m.connectInterval
		if time.Since(start) >= connectSoon {
			interval = connectLateInterval
		}
		select {
		case <-time.After(min(interval, m.limits.connect-time.Since(start))):
		case <-ctx.Done():
			return false
		case <-m.stopCh:
			return false
		}
		waited = time.Since(start)
	}

	if err == nil && answer == types.ConnectionOffline {
		return m.setupFailed(ctx, id, fmt.Errorf("the runner did not connect to GitHub within %s", m.limits.connect))
	}
	m.log.Warn().Err(err).Str("runner", id).Msg("Keeping a new runner, although GitHub does not say whether it is connected")
	return m.markReady(ctx, id)
}

// markReady marks a registered runner as idle, unless it already got a job. That may
// even be over, and the runner deleted. It reports whether the setup worked.
func (m *Manager) markReady(ctx context.Context, id string) bool {
	idle := false
	err := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		r, err := m.store.GetRunner(id)
		if err != nil {
			return fmt.Errorf("failed to load runner %s: %w", id, err)
		}
		if r == nil || r.State != string(StateRegistering) {
			return nil
		}
		r.State = string(StateIdle)
		if err := m.store.UpdateRunner(r); err != nil {
			return fmt.Errorf("failed to save runner %s: %w", id, err)
		}
		idle = true
		return nil
	}()
	if err != nil {
		return m.setupFailed(ctx, id, err)
	}
	if idle {
		m.log.Info().Str("runner", id).Msg("Runner ready")
	}
	return idle || m.hasGotJob(id)
}

// hasGotJob reports whether a runner got a job during its setup.
func (m *Manager) hasGotJob(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settingUp[id]
}

// checkConnections replaces idle runners that are not connected in two checks in a
// row, for example since their host was restarted, unless they have a job. It only
// asks about some of them in each round, and stops when a provider cannot be reached.
func (m *Manager) checkConnections(ctx context.Context, down outage) {
	ctx, cancel := context.WithTimeout(ctx, m.connectionRound)
	defer cancel()
	for _, r := range m.idleToAsk() {
		p, ok := m.provider(r.Provider).(connectionProvider)
		if !ok || down[r.Provider] != nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		m.lastAsked = r.ID
		m.mu.Unlock()
		answer, err := m.askConnection(ctx, p, r)
		if err != nil {
			if isOutage(err) {
				down[r.Provider] = err
			}
			if ctx.Err() == nil {
				m.log.Warn().Err(err).Str("runner", r.ID).Msg("Failed to check whether an idle runner is connected")
			}
		}
		if m.offlineTwice(r.ID, err == nil && answer == types.ConnectionOffline) {
			m.ask(ctx, r, down, isIdle, m.replace)
		}
	}
}

// idleToAsk returns the idle runners to ask about in this round, after the one that
// the last round ended with.
func (m *Manager) idleToAsk() []*store.Runner {
	runners, err := m.store.ListRunners("", string(StateIdle))
	if err != nil {
		m.log.Error().Err(err).Msg("Failed to list idle runners")
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	runners = slices.DeleteFunc(runners, func(r *store.Runner) bool {
		_, ok := m.provider(r.Provider).(connectionProvider)
		return !ok || r.GitHubRunnerID.Int64 == 0 || !m.settled(r)
	})
	asked := func(r *store.Runner) int {
		if r.ID <= m.lastAsked {
			return 1
		}
		return 0
	}
	slices.SortFunc(runners, func(a, b *store.Runner) int {
		return cmp.Or(cmp.Compare(asked(a), asked(b)), cmp.Compare(a.ID, b.ID))
	})
	return runners[:min(len(runners), connectionsPerRound)]
}

// offlineTwice notes whether a runner is offline. It reports whether it was so in
// the last check too, and starts again then.
func (m *Manager) offlineTwice(id string, offline bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	before := m.notConnected[id]
	delete(m.notConnected, id)
	if r, err := m.store.GetRunner(id); err != nil || r == nil {
		return false // It was deleted during the request
	}
	if offline && !before {
		m.notConnected[id] = true
	}
	return offline && before
}

// replace applies the answer about an idle runner that is not connected. The caller
// holds the mutex.
func (m *Manager) replace(r *store.Runner, answer types.Removal, err error) {
	switch {
	case err != nil:
		m.warnKept(r, err)
		return
	case answer != types.RemovalDone:
		// It has a job or had one, and the messages about that arrive soon
		return
	}
	m.log.Warn().Str("runner", r.ID).Str("pool", r.PoolID).Msg("Replacing an idle runner that is not connected to GitHub")
	m.lose(r.ID)
	if _, err := m.terminate(r, true); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to delete runner")
	}
}

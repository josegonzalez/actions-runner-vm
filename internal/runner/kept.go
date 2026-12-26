package runner

import (
	"context"
	"database/sql"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// resultGrace is how long a busy runner that its provider does not know any more is left
// alone at least if its pool keeps failed jobs. The result usually arrives within that time.
const resultGrace = 2 * time.Minute

// jobEnd returns when a job ended, given what its provider says and when the message
// arrived. The provider's clock can be ahead of the one here.
func jobEnd(finished, received time.Time) time.Time {
	if finished.IsZero() || finished.After(received) {
		return received
	}
	return finished
}

// keptUntil returns when the instance of a failed job is deleted. It returns false if its
// pool does not keep it: a pool that is disabled, not in the configuration or without
// keep_failed keeps none.
func (m *Manager) keptUntil(r *store.Runner) (time.Time, bool) {
	keep := m.keepTime(r.PoolID)
	if keep == 0 || !r.JobEndedAt.Valid {
		return time.Time{}, false
	}
	return r.JobEndedAt.Time.Add(keep), true
}

// keepTime returns for how long a pool keeps the instances of failed jobs, or 0.
func (m *Manager) keepTime(poolID string) time.Duration {
	p := m.poolMgr.Get(poolID)
	if p == nil || !p.Enabled {
		return 0
	}
	keep, err := p.Config.KeepFailedTime()
	if err != nil {
		return 0
	}
	return keep
}

// JobsChecked notes that arvm has asked Gitea about the jobs that it knows, and when it
// began to do so. Gitea did not answer about the jobs of the runners in unanswered.
func (m *Manager) JobsChecked(began time.Time, unanswered []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobsChecked = began
	m.unanswered = make(map[string]bool, len(unanswered))
	for _, id := range unanswered {
		m.unanswered[id] = true
	}
}

// awaitsResult reports whether the job of a runner that its provider does not know may
// have failed, so that its pool would keep the instance. The provider forgets the runner
// when the job ends, and the result can arrive later. answers is false while the provider
// does not answer. The caller holds the mutex.
func (m *Manager) awaitsResult(r *store.Runner, answers bool) bool {
	keep := m.keepTime(r.PoolID)
	if keep == 0 || r.State != string(StateBusy) || r.JobStoppedAt.Valid {
		return false
	}
	since, ok := m.unknownSince[r.ID]
	if !ok {
		since = m.now()
		m.unknownSince[r.ID] = since
	}
	waited := m.now().Sub(since)
	if waited >= keep {
		return false // Its time would be over
	}
	return !answers || waited < resultGrace || r.Provider == config.ProviderGitea && (!m.jobsChecked.After(since) || m.unanswered[r.ID])
}

// isKept reports whether the time of a kept runner is not over.
func (m *Manager) isKept(r *store.Runner) bool {
	until, ok := m.keptUntil(r)
	return ok && m.now().Before(until)
}

// keepFailed marks the runner of a job that has just failed as kept, and reports whether
// it did. A pool keeps one at a time, and the first one stays. The caller holds the mutex.
func (m *Manager) keepFailed(r *store.Runner, jobID int64) (bool, error) {
	switch State(r.State) {
	case StateRegistering, StateIdle, StateBusy:
	default:
		return false, nil // Its setup failed, so it is being deleted
	}
	if r.InstanceID.String == "" || r.JobStoppedAt.Valid || !m.isKept(r) {
		return false, nil
	}
	others, err := m.store.ListRunners(r.PoolID, string(StateKept))
	if err != nil || len(others) > 0 {
		return false, err
	}

	r.State = string(StateKept)
	r.CurrentJobID = sql.NullInt64{Int64: jobID, Valid: true}
	if err := m.store.UpdateRunner(r); err != nil {
		return false, err
	}
	until, _ := m.keptUntil(r)
	m.log.Info().Str("runner", r.ID).Str("pool", r.PoolID).Int64("job_id", jobID).
		Str("instance", r.InstanceID.String).Str("backend", r.BackendType).Time("until", until).
		Str("command", "arvm shell "+r.ID).Msg("Keeping the machine of a failed job, this command opens a shell in it")
	if !m.stopped { // Otherwise the next start does the rest
		m.saveKept(r)
		m.forgetRegistration(r)
	}
	return true, nil
}

// checkKept deletes the kept runners whose time is over, and saves the output of the
// others if arvm stopped before that was done. It asks no provider.
func (m *Manager) checkKept() {
	runners, err := m.store.ListRunners("", string(StateKept))
	if err != nil {
		m.log.Error().Err(err).Msg("Failed to list kept runners")
		return
	}
	for _, r := range runners {
		if err := m.checkKeptRunner(r.ID); err != nil {
			m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to check a kept runner")
		}
	}
}

func (m *Manager) checkKeptRunner(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.store.GetRunner(id)
	if err != nil || r == nil || r.State != string(StateKept) {
		return err
	}
	if m.isKept(r) {
		m.saveKept(r)
		return nil
	}
	m.log.Info().Str("runner", id).Str("pool", r.PoolID).Msg("Deleting the kept machine of a failed job")
	_, err = m.terminate(r, false)
	return err
}

// saveKept saves the output of a kept runner in the background, once. Someone can change
// the instance after that. The caller holds the mutex, and is tracked by the wait group or
// has checked that arvm is not stopping.
func (m *Manager) saveKept(r *store.Runner) {
	if r.OutputFinal || m.keptOutput[r.ID] {
		return
	}
	m.keptOutput[r.ID] = true
	ctx, runner := m.ctx, *r
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		err := m.saveRemains(ctx, &runner)
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.keptOutput, runner.ID)
		if err != nil && ctx.Err() != nil {
			return // arvm stops, so the next start tries again
		}
		if err != nil {
			m.addLog(runner.ID, logLevelError, "failed to read the runner's output from its instance: "+err.Error())
		}
		if err := m.store.SetOutputFinal(runner.ID); err != nil {
			m.log.Error().Err(err).Str("runner", runner.ID).Msg("Failed to save that the output of a kept runner is final")
		}
	}()
}

// hasFinalLogs reports whether nothing is added to the logs of a runner any more, which
// is nil if it is gone.
func hasFinalLogs(r *store.Runner) bool {
	return r == nil || r.State == string(StateKept) && r.OutputFinal
}

// staysRegistered reports whether a kept runner may still be registered.
func staysRegistered(r *store.Runner) bool {
	return r.State == string(StateKept) && r.GitHubRunnerID.Int64 != 0
}

// forgetRegistration makes sure that a kept runner is not registered any more. Providers
// remove runners after their job by themselves, so this is usually a single question. The
// rules for the caller are those of saveKept.
func (m *Manager) forgetRegistration(r *store.Runner) {
	if r.GitHubRunnerID.Int64 != 0 {
		m.askLater(m.ctx, r, staysRegistered, m.registrationAnswer)
	}
}

// checkRegistration asks again if there was no answer before.
func (m *Manager) checkRegistration(ctx context.Context, r *store.Runner, down outage) {
	if down[r.Provider] == nil && ctx.Err() == nil {
		m.ask(ctx, r, down, staysRegistered, m.registrationAnswer)
	}
}

// registrationAnswer applies an answer about a kept runner. The caller holds the mutex.
func (m *Manager) registrationAnswer(r *store.Runner, answer types.Removal, err error) {
	if !answer.Gone() {
		m.log.Debug().Err(err).Str("runner", r.ID).Str("answer", string(answer)).Msg("A kept runner may still be registered, asking again")
		return
	}
	// Valid still says that the runner was started, and has output
	r.GitHubRunnerID.Int64 = 0
	m.save(r)
}

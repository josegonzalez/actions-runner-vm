package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

const (
	// jobTimeInterval is how often arvm looks for jobs that run longer than the
	// max_job_time of their pool.
	jobTimeInterval = time.Minute
	// jobStopTime is how long a runner has to end its job after it was asked to stop.
	jobStopTime = 2 * time.Minute
)

// stopScript asks a runner to stop. Its argument is the name of the runner's process,
// which needs no other tool to be found. A job can start others with that name, and they
// get the signal too. One that has ended, but was not waited for, does not count.
//
// The runners end their job at SIGTERM. Check that again with a new major version of .NET
// in the Actions runner, since .NET 10 may not handle the signal by itself.
const stopScript = `found=
for dir in /proc/[0-9]*; do
  read -r name 2>/dev/null <"$dir/comm" || continue
  if [ "$name" = "$1" ] && read -r _ _ state _ 2>/dev/null <"$dir/stat" && [ "$state" != Z ] && kill -TERM "${dir#/proc/}"; then found=1; fi
done
if [ -z "$found" ]; then
  echo "no process $1 got the signal" >&2
  exit 1
fi
`

// runnerProcess returns the name of the process that stops its job at a SIGTERM. Linux
// shows 15 characters of a name.
func runnerProcess(provider string) string {
	if provider == config.ProviderGitea {
		return "gitea-runner"
	}
	return "Runner.Listener"
}

// jobTimeLoop stops jobs that run too long. It has its own loop, since it must neither
// wait for a provider nor depend on one: the limit protects the host. The first
// round is some time after the start, since a job can have ended while arvm was stopped.
func (m *Manager) jobTimeLoop(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // Also ends the waiting for jobs that are being stopped
	ticker := time.NewTicker(jobTimeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.stopLongJobs(ctx)
		}
	}
}

// stopLongJobs starts to stop the jobs that run longer than they may. Each has its own
// goroutine, so that a slow host does not delay the others.
func (m *Manager) stopLongJobs(ctx context.Context) {
	runners, err := m.store.ListRunners("", string(StateBusy))
	if err != nil {
		m.log.Error().Err(err).Msg("Failed to list busy runners")
		return
	}
	for _, r := range runners {
		if _, ok := m.tooLong(r); !ok {
			m.letJobGoOn(r)
			continue
		}
		if !m.markLongJob(r) {
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.stopJob(ctx, r)
		}()
	}
}

// tooLong reports whether a runner has a job that runs longer than its pool allows, and
// returns the setting. A pool that is not in the configuration has none.
func (m *Manager) tooLong(r *store.Runner) (setting string, tooLong bool) {
	p := m.poolMgr.Get(r.PoolID)
	if p == nil || r.State != string(StateBusy) || !r.BusyAt.Valid {
		return "", false
	}
	limit, err := p.Config.JobTimeLimit()
	return p.Config.MaxJobTime, err == nil && limit > 0 && m.now().Sub(r.BusyAt.Time) > limit
}

// markLongJob notes that the job of a runner is being stopped, and records why. It
// returns false if the job may go on or is being stopped already.
func (m *Manager) markLongJob(r *store.Runner) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tooLong(r); !ok || m.stopping[r.ID] {
		return false
	}
	current, err := m.store.GetRunner(r.ID)
	if err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to load runner")
		return false
	}
	if !sameJob(current, r) {
		return false
	}
	m.stopping[r.ID] = true
	m.recordLongJob(current)
	return true
}

// letJobGoOn forgets that the job of a runner was stopped, if arvm was restarted with a
// higher limit or without one, and the runner did not end the job although it was asked to.
func (m *Manager) letJobGoOn(r *store.Runner) {
	if !r.JobStoppedAt.Valid || m.now().Sub(r.JobStoppedAt.Time) <= jobStopTime {
		return
	}
	if err := m.store.SetJobStopped(r.ID, "", time.Time{}); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to store that a job may go on")
	}
}

// recordLongJob records that a job is stopped, unless that was done for the same limit
// before arvm was restarted. The caller holds the mutex.
func (m *Manager) recordLongJob(r *store.Runner) {
	limit, _ := m.tooLong(r)
	if r.JobStoppedAt.Valid && r.JobStopLimit.String == limit {
		return
	}
	if err := m.store.SetJobStopped(r.ID, limit, m.now()); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to store that a job is stopped")
	}
	if err := m.store.AddRunnerLog(r.ID, logLevelLimit, fmt.Sprintf("The job ran longer than max_job_time (%s), stopping it\n", limit), 0); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to store runner log")
	}

	name := ""
	if job, err := m.store.GetJobOfRunner(r.Provider, r.CurrentJobID.Int64, r.ID); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to load the job of a runner")
	} else if job != nil {
		name = job.JobName.String
	}
	m.log.Warn().Str("runner", r.ID).Str("pool", r.PoolID).Int64("job_id", r.CurrentJobID.Int64).Str("job", name).Str("limit", limit).
		Msg("The job ran longer than max_job_time, stopping it")

	data, _ := json.Marshal(map[string]any{"pool": r.PoolID, "job_id": r.CurrentJobID.Int64, "job": name, "limit": limit})
	if err := m.store.AddEvent("job_time_limit", "runner", r.ID, string(data), "system"); err != nil {
		m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to record that a job is stopped")
	}
}

// stopJob asks a runner to stop its job, and deletes the runner if the job has not ended
// some time later. If arvm stops before that, it starts again after the next start.
func (m *Manager) stopJob(ctx context.Context, r *store.Runner) {
	end := time.NewTimer(jobStopTime)
	defer end.Stop()
	if err := m.signalRunner(ctx, r); err != nil && ctx.Err() == nil {
		m.log.Warn().Str("error", shorten(cleanOutput(err.Error(), m.secrets(r.ID)...))).Str("runner", r.ID).
			Msg("Could not ask a runner to stop its job, so its instance is deleted soon")
	}
	select {
	case <-end.C:
	case <-ctx.Done():
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.stopping, r.ID)
	if ctx.Err() == nil {
		m.deleteWithJob(r)
	}
}

// signalRunner sends the signal to a runner in its instance.
func (m *Manager) signalRunner(ctx context.Context, r *store.Runner) error {
	b, err := m.backends.Get(r.BackendType)
	if err != nil {
		return err
	}
	_, err = bounded(ctx, jobStopTime, func(ctx context.Context) (struct{}, error) {
		result, err := b.Exec(ctx, r.InstanceID.String, []string{"sh", "-c", stopScript, "stop", runnerProcess(r.Provider)}, nil)
		if err == nil && result.ExitCode != 0 {
			err = fmt.Errorf("exit code %d: %s", result.ExitCode, result.Stderr)
		}
		return struct{}{}, err
	})
	return err
}

// deleteWithJob deletes a runner that still has the job that it was asked to stop. This
// is the only place where arvm by itself deletes a runner that has a job, without asking
// its provider: nothing else would end the job. The caller holds the mutex.
func (m *Manager) deleteWithJob(stopped *store.Runner) {
	r, err := m.store.GetRunner(stopped.ID)
	if err == nil {
		if !sameJob(r, stopped) {
			return
		}
		if _, ok := m.tooLong(r); !ok {
			return
		}
		m.log.Warn().Str("runner", r.ID).Int64("job_id", r.CurrentJobID.Int64).Msg("Deleting a runner whose job did not stop in time")
		_, err = m.terminate(r, false)
	}
	if err != nil {
		m.log.Error().Err(err).Str("runner", stopped.ID).Msg("Failed to delete runner")
	}
}

// sameJob reports whether a runner is busy with the same job as before. r can be nil.
func sameJob(r, before *store.Runner) bool {
	return r != nil && r.State == string(StateBusy) && r.CurrentJobID == before.CurrentJobID
}

package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// jobMetrics returns the series of completed jobs.
func jobMetrics(succeeded, failed, durations, seconds float64) metricstest.Series {
	want := metricstest.Series{
		`arvm_jobs_completed_total{pool="test-pool",result="succeeded"}`: succeeded,
		`arvm_jobs_completed_total{pool="test-pool",result="failed"}`:    failed,
		`arvm_jobs_completed_total{pool="test-pool",result="canceled"}`:  0,
		`arvm_job_wait_seconds_count{pool="test-pool"}`:                  0,
		`arvm_job_wait_seconds_sum{pool="test-pool"}`:                    0,
	}
	if durations > 0 {
		want[`arvm_job_duration_seconds_count{pool="test-pool"}`] = durations
		want[`arvm_job_duration_seconds_sum{pool="test-pool"}`] = seconds
	}
	return want
}

func TestMetrics_JobCountedOnce(t *testing.T) {
	m, s, b, gh := setupLifecycle(t)
	addStored(t, s, "r1", StateIdle, 0)
	ctx := context.Background()

	started := time.Now().Add(-time.Hour)
	event := types.JobEvent{RequestID: 5, RunnerName: "r1", StartedAt: started}
	if err := m.JobStarted(event); err != nil {
		t.Fatal(err)
	}
	event.Result, event.FinishedAt = "succeeded", started.Add(90*time.Second)
	for range 2 {
		if err := m.JobCompleted(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	m.wg.Wait()
	if err := m.JobCompleted(ctx, event); err != nil {
		t.Fatal(err)
	}
	got := metricstest.Gather(t, m.metrics)
	got.Check(t, "arvm_job", jobMetrics(1, 0, 1, 90))

	// GitHub delivers the message again after a restart
	restarted := NewManager(s, b, Providers{GitHub: gh}, m.poolMgr, Options{}, m.log)
	if err := restarted.JobCompleted(ctx, event); err != nil {
		t.Fatal(err)
	}
	metricstest.Gather(t, restarted.metrics).Check(t, "arvm_job", jobMetrics(0, 0, 0, 0))
}

func TestMetrics_JobDurationWithoutGitHubTimes(t *testing.T) {
	m, s, _, _ := setupLifecycle(t)
	ctx := context.Background()

	// The start was missed, so the duration is unknown
	addStored(t, s, "r1", StateIdle, 0)
	if err := m.JobCompleted(ctx, types.JobEvent{RequestID: 1, RunnerName: "r1", Result: "failed"}); err != nil {
		t.Fatal(err)
	}
	metricstest.Gather(t, m.metrics).Check(t, "arvm_job", jobMetrics(0, 1, 0, 0))

	// The start that arvm saved is used
	addStored(t, s, "r2", StateIdle, 0)
	event := types.JobEvent{RequestID: 2, RunnerName: "r2"}
	if err := m.JobStarted(event); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("UPDATE jobs SET started_at = ? WHERE github_job_id = 2", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	event.Result = "failed"
	if err := m.JobCompleted(ctx, event); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	got := metricstest.Gather(t, m.metrics)
	if sum := got[`arvm_job_duration_seconds_sum{pool="test-pool"}`]; sum < 3600 || sum > 3700 {
		t.Errorf("Expected about an hour, got %v", sum)
	}
	got.Check(t, "arvm_jobs", jobMetrics(0, 2, 0, 0))
}

func TestMetrics_JobCountedWhenSaved(t *testing.T) {
	m, s, _, _ := setupLifecycle(t)
	addStored(t, s, "r1", StateIdle, 0)
	event := types.JobEvent{RequestID: 1, RunnerName: "r1", Result: "failed"}

	if _, err := s.DB().Exec(`CREATE TRIGGER fail BEFORE UPDATE ON jobs WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := m.JobCompleted(context.Background(), event); err == nil {
		t.Fatal("Expected an error")
	}
	metricstest.Gather(t, m.metrics).Check(t, "arvm_jobs", jobMetrics(0, 0, 0, 0))

	// The message is delivered again after the error
	if _, err := s.DB().Exec(`DROP TRIGGER fail`); err != nil {
		t.Fatal(err)
	}
	if err := m.JobCompleted(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	metricstest.Gather(t, m.metrics).Check(t, "arvm_jobs", jobMetrics(0, 1, 0, 0))
}

func TestMetrics_JobsWithoutRunner(t *testing.T) {
	m, _, _, _ := setupLifecycle(t)
	for _, name := range []string{"", "unknown"} {
		if err := m.JobCompleted(context.Background(), types.JobEvent{RequestID: 1, RunnerName: name, Result: "canceled"}); err != nil {
			t.Fatal(err)
		}
	}
	metricstest.Gather(t, m.metrics).Check(t, "arvm_job", jobMetrics(0, 0, 0, 0))
}

func TestMetrics_Provisioning(t *testing.T) {
	const (
		failures  = `arvm_runner_provisioning_failures_total{backend="test-backend",pool="test-pool"}`
		succeeded = `arvm_runner_provisioning_duration_seconds_count{backend="test-backend",pool="test-pool"}`
	)
	m, _, b, _ := setupLifecycle(t)
	create(t, m)
	create(t, m)
	b.createErr = errors.New("no such image")
	create(t, m)

	got := metricstest.Gather(t, m.metrics)
	if got[succeeded] != 2 || got[failures] != 1 {
		t.Errorf("Expected 2 runners and 1 failure, got %v and %v", got[succeeded], got[failures])
	}

	// Stopping arvm is not a failure of the pool
	m.metrics = metrics.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.CreateRunner(ctx, "test-pool", fakeJIT); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	metricstest.Gather(t, m.metrics).Check(t, "arvm_", metricstest.Series{})
}

func TestMetrics_JobWait(t *testing.T) {
	at := func(seconds int) time.Time { return time.Date(2026, 1, 2, 10, 0, seconds, 0, time.UTC) }
	ended := func(event types.JobEvent) types.JobEvent {
		event.Result = "succeeded"
		return event
	}
	usual := types.JobEvent{RequestID: 5, RunnerName: "r1", QueuedAt: at(0), StartedAt: at(42)}
	for name, tt := range map[string]struct {
		started, completed []types.JobEvent
		count, sum         float64
	}{
		"started":                    {started: []types.JobEvent{usual}, count: 1, sum: 42},
		"message again":              {started: []types.JobEvent{usual, usual}, count: 1, sum: 42},
		"whole job":                  {started: []types.JobEvent{usual}, completed: []types.JobEvent{ended(usual)}, count: 1, sum: 42},
		"start was missed":           {completed: []types.JobEvent{ended(usual)}, count: 1, sum: 42},
		"another runner":             {started: []types.JobEvent{usual, {RequestID: 5, RunnerName: "r2", QueuedAt: at(0), StartedAt: at(50)}}, count: 1, sum: 42},
		"no queue time":              {started: []types.JobEvent{{RequestID: 5, RunnerName: "r1", StartedAt: at(42)}}},
		"start was missed, no times": {completed: []types.JobEvent{{RequestID: 5, RunnerName: "r1", QueuedAt: at(0), Result: "failed"}}},
		"runner before queue":        {started: []types.JobEvent{{RequestID: 5, RunnerName: "r1", QueuedAt: at(3), StartedAt: at(0)}}, count: 1},
		"canceled before a runner":   {completed: []types.JobEvent{{RequestID: 5, QueuedAt: at(0), Result: "canceled"}}},
		"Gitea":                      {started: []types.JobEvent{{Provider: "gitea", RequestID: 5, RunnerID: 42, RunnerName: "g1", QueuedAt: at(0), StartedAt: at(42), Waited: new(7 * time.Second)}, {Provider: "gitea", RequestID: 5, RunnerID: 42, RunnerName: "g1", QueuedAt: at(0), StartedAt: at(42), Waited: new(9 * time.Second)}}, count: 1, sum: 7},
		"Gitea, no wait":             {started: []types.JobEvent{{Provider: "gitea", RequestID: 5, RunnerID: 42, RunnerName: "g1", QueuedAt: at(0), StartedAt: at(42), Waited: new(time.Duration(0))}}, count: 1},
		"Gitea, only the end":        {completed: []types.JobEvent{{Provider: "gitea", RequestID: 5, RunnerID: 42, RunnerName: "g1", QueuedAt: at(0), StartedAt: at(42), Waited: new(7 * time.Second), Result: "failed"}}, count: 1, sum: 7},
		"Gitea, not known":           {started: []types.JobEvent{{Provider: "gitea", RequestID: 5, RunnerID: 42, RunnerName: "g1", QueuedAt: at(0), StartedAt: at(42)}}},
	} {
		t.Run(name, func(t *testing.T) {
			m, s, b, gh := setupLifecycle(t)
			addStored(t, s, "r1", StateIdle, 0)
			addStored(t, s, "r2", StateIdle, 0)
			addGitea(t, s, "g1", StateIdle)
			if _, err := s.DB().Exec("UPDATE runners SET github_runner_id = 42 WHERE id = 'g1'"); err != nil {
				t.Fatal(err)
			}
			send := func(m *Manager) metricstest.Series {
				t.Helper()
				for _, event := range tt.started {
					if err := m.JobStarted(event); err != nil {
						t.Fatal(err)
					}
				}
				for _, event := range tt.completed {
					if err := m.JobCompleted(context.Background(), event); err != nil {
						t.Fatal(err)
					}
				}
				m.wg.Wait()
				return metricstest.Gather(t, m.metrics)
			}
			series := func(count, sum float64) metricstest.Series {
				return metricstest.Series{`arvm_job_wait_seconds_count{pool="test-pool"}`: count, `arvm_job_wait_seconds_sum{pool="test-pool"}`: sum}
			}
			send(m).Check(t, "arvm_job_wait", series(tt.count, tt.sum))
			if jobs, err := s.ListJobs(time.Time{}, ""); err != nil || (len(jobs) == 0) != (name == "canceled before a runner") {
				t.Errorf("Unexpected jobs: %v, %v", jobs, err)
			}

			// GitHub delivers the messages again after a restart
			restarted := NewManager(s, b, Providers{GitHub: gh}, m.poolMgr, Options{}, m.log)
			send(restarted).Check(t, "arvm_job_wait", series(0, 0))
		})
	}
}

// Without the time of GitHub, the job started when the message arrived.
func TestMetrics_JobWaitWithoutStart(t *testing.T) {
	m, s, _, _ := setupLifecycle(t)
	addStored(t, s, "r1", StateIdle, 0)
	if err := m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: "r1", QueuedAt: time.Now().Add(-30 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if sum := metricstest.Gather(t, m.metrics)[`arvm_job_wait_seconds_sum{pool="test-pool"}`]; sum < 30 || sum > 40 {
		t.Errorf("Expected about 30 seconds, got %v", sum)
	}
}

func TestMetrics_JobWaitStartsAtZero(t *testing.T) {
	_, s, b, gh := setupLifecycle(t)
	log := logging.New("error")
	pools := pool.NewManager([]config.PoolConfig{
		{Name: "on-gitea", Provider: config.ProviderGitea, Backend: "b"}, {Name: "on-github", Backend: "b"},
	}, s, log)
	m := NewManager(s, b, Providers{GitHub: gh}, pools, Options{}, log)
	metricstest.Gather(t, m.metrics).Check(t, "arvm_job_wait", metricstest.Series{
		`arvm_job_wait_seconds_count{pool="on-gitea"}`:  0,
		`arvm_job_wait_seconds_sum{pool="on-gitea"}`:    0,
		`arvm_job_wait_seconds_count{pool="on-github"}`: 0,
		`arvm_job_wait_seconds_sum{pool="on-github"}`:   0,
	})
}

package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// jobMetrics returns the series of completed jobs.
func jobMetrics(succeeded, failed, durations, seconds float64) metricstest.Series {
	want := metricstest.Series{
		`arvm_jobs_completed_total{pool="test-pool",result="succeeded"}`: succeeded,
		`arvm_jobs_completed_total{pool="test-pool",result="failed"}`:    failed,
		`arvm_jobs_completed_total{pool="test-pool",result="canceled"}`:  0,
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

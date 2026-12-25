package runner

import (
	"context"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// wantJob checks the only job.
func (tt *tracked) wantJob(status, result string, ended bool) {
	tt.Helper()
	jobs, err := tt.s.ListJobs(time.Now().Add(-24*time.Hour), "")
	if err != nil {
		tt.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Status != status || jobs[0].Result.String != result || jobs[0].CompletedAt.Valid != ended {
		tt.Errorf("Expected one job that is %s with the result %q and ended=%v, got %+v", status, result, ended, jobs)
	}
}

func TestJobWithoutEnd(t *testing.T) {
	for _, provider := range []string{"github", "gitea"} {
		t.Run(provider, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.store("r1", provider, 42, StateIdle, 0)
			event := types.JobEvent{Provider: provider, RequestID: 5, RunnerID: 42, RunnerName: "r1", Repository: "o/r"}
			if err := gt.m.JobStarted(event); err != nil {
				t.Fatal(err)
			}
			gt.wantJob("in_progress", "", false)
			later(gt.m, time.Hour)
			gt.check()
			gt.wantGone("r1")
			gt.wantJob("unknown", "", false)

			// A late start does not change it, but the end does
			if err := gt.m.JobStarted(event); err != nil {
				t.Fatal(err)
			}
			gt.wantJob("unknown", "", false)
			event.Result = "succeeded"
			if err := gt.m.JobCompleted(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			gt.wantJob("completed", "succeeded", true)
		})
	}
}

func TestCompletedJobStaysCompleted(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, 0)
	if err := tt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: "r1", Result: "failed"}); err != nil {
		t.Fatal(err)
	}
	tt.m.wg.Wait()
	tt.wantGone("r1")
	tt.wantJob("completed", "failed", true)
}

// A job that starts while its runner is being deleted is saved before the record is
// gone, or not at all.
func TestJobStartsBeforeRecordIsDeleted(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, 0)
	// Waiting for this request is the last step before the record is deleted
	other := &removal{done: make(chan struct{}), answer: types.RemovalDone}
	tt.m.removals["r1"] = other
	deleted := make(chan error, 1)
	go func() { deleted <- tt.m.Delete(context.Background(), "r1") }()
	waitFor(t, func() bool {
		r, err := tt.s.GetRunner("r1")
		return err == nil && r != nil && r.CompletedAt.Valid // Its instance is gone
	})
	time.Sleep(20 * time.Millisecond)

	tt.m.mu.Lock()
	delete(tt.m.removals, "r1")
	close(other.done)
	time.Sleep(50 * time.Millisecond)
	r, err := tt.s.GetRunner("r1")
	if err != nil || r == nil {
		t.Errorf("Expected the record to stay while something else holds the mutex, got %v", err)
		r = &store.Runner{ID: "r1", PoolID: "test-pool"}
	}
	if _, err := tt.m.saveJob(r, types.JobEvent{RequestID: 5, RunnerName: "r1"}); err != nil {
		t.Error(err)
	}
	tt.m.mu.Unlock()

	if err := <-deleted; err != nil {
		t.Error(err)
	}
	tt.wantGone("r1")
	tt.wantJob("unknown", "", false)
}

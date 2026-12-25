package runner

import (
	"context"
	"fmt"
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

// The first runner of a job is lost, and the job starts again on another one.
func TestJobStartsOnAnotherRunner(t *testing.T) {
	for _, firstIsGone := range []bool{true, false} {
		t.Run(fmt.Sprintf("first is gone=%v", firstIsGone), func(t *testing.T) {
			tt := newTracked(t)
			for _, id := range []string{"r1", "r2", "r3"} {
				tt.add(id, StateIdle, true, 0)
			}
			start := func(id string) {
				t.Helper()
				if err := tt.m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: id}); err != nil {
					t.Fatal(err)
				}
			}
			remove := func() {
				t.Helper()
				if err := tt.s.DeleteRunner("r1"); err != nil {
					t.Fatal(err)
				}
			}
			start("r1")
			before, err := tt.s.ListJobs(time.Now().Add(-time.Hour), "")
			if err != nil {
				t.Fatal(err)
			}
			if firstIsGone {
				remove()
				tt.wantJob("unknown", "", false)
			}
			start("r2")
			if !firstIsGone {
				remove()
			}
			tt.want("r2", StateBusy, true)
			tt.wantJob("in_progress", "", false)
			jobs, err := tt.s.ListJobs(time.Now().Add(-time.Hour), "")
			if err != nil || len(jobs) != 1 || jobs[0].RunnerID.String != "r2" || !jobs[0].StartedAt.Time.After(before[0].StartedAt.Time) {
				t.Errorf("Expected the job to start again on r2, got %+v, %v", jobs, err)
			}

			if err := tt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: "r2", Result: "succeeded"}); err != nil {
				t.Fatal(err)
			}
			tt.m.wg.Wait()
			tt.wantJob("completed", "succeeded", true)

			// A completed job stays as it is
			start("r3")
			tt.wantJob("completed", "succeeded", true)
		})
	}
}

// IDs of Gitea's jobs repeat after it was installed again, so the same ID on another
// runner is a job of its own.
func TestGitea_JobStartsOnAnotherRunner(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 41, StateIdle, "online", time.Hour)
	gt.both("r2", 42, StateIdle, "online", time.Hour)
	gt.jobStarted(7, 41, "r1")
	if err := gt.s.DeleteRunner("r1"); err != nil {
		t.Fatal(err)
	}
	gt.jobStarted(7, 42, "r2")
	gt.want("r2", StateBusy, true)
	jobs := gt.jobs()
	if len(jobs) != 2 || jobs[0].Status != "unknown" || jobs[1].Status != "in_progress" || jobs[1].RunnerID.String != "r2" {
		t.Errorf("Expected a new job that is in progress, got %+v", jobs)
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

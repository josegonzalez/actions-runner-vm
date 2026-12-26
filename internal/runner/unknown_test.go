package runner

import (
	"context"
	"fmt"
	"maps"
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
				if err := tt.m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: id, Repository: "o/a", RunID: 1}); err != nil {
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

// Jobs of an earlier GitHub server are never touched, whatever happens to a job of the
// present one with the same ID.
func TestJobIDOfEarlierServer(t *testing.T) {
	for _, status := range []string{"completed", "unknown"} {
		t.Run(status, func(t *testing.T) {
			tt := newTracked(t)
			old := &store.Job{GitHubJobID: 5, PoolID: "test-pool", Status: status, QueuedAt: time.Now().Add(-time.Hour)}
			if err := tt.s.CreateJob(old); err != nil {
				t.Fatal(err)
			}
			tt.m.lastOldJob = old.ID
			event := types.JobEvent{RequestID: 5, RunnerName: "gone", Result: "succeeded"}
			if err := tt.m.JobCompleted(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			tt.wantJob(status, "", false)

			tt.add("r1", StateIdle, true, 0)
			event.RunnerName = "r1"
			for range 2 {
				if err := tt.m.JobStarted(event); err != nil {
					t.Fatal(err)
				}
			}
			tt.want("r1", StateBusy, true)
			if err := tt.m.JobCompleted(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			tt.m.wg.Wait()
			jobs, err := tt.s.ListJobs(time.Now().Add(-24*time.Hour), "")
			if err != nil || len(jobs) != 2 {
				t.Fatalf("Expected two jobs, got %+v, %v", jobs, err)
			}
			for _, j := range jobs {
				isOld := j.ID == old.ID
				if j.CompletedAt.Valid == isOld || (j.Result.String == "succeeded") == isOld || (isOld && j.Status != status) {
					t.Errorf("Expected only the new job to get a result, got %+v", j)
				}
			}
		})
	}
}

// A server that was installed again under its old address can use an ID again.
func TestJobIDOfOtherJob(t *testing.T) {
	for _, tc := range []struct {
		name       string
		repository string // Of the second start
		runID      int64
		same       bool
	}{
		{"same", "o/a", 1, true},
		{"another repository", "o/b", 1, false},
		{"another run", "o/a", 2, false},
		{"no repository", "", 1, true},
		{"no run", "o/a", 0, true},
		{"neither", "", 0, true},
		{"another repository without a run", "o/b", 0, false},
	} {
		for _, status := range []string{"in_progress", "unknown", "completed"} {
			t.Run(tc.name+" "+status, func(t *testing.T) {
				tt := newTracked(t)
				tt.add("r1", StateIdle, true, 0)
				tt.add("r2", StateIdle, true, 0)
				if err := tt.m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: "r1", Repository: "o/a", RunID: 1}); err != nil {
					t.Fatal(err)
				}
				query := map[string]string{
					"unknown":   "UPDATE jobs SET status = 'unknown'",
					"completed": "UPDATE jobs SET status = 'completed', completed_at = CURRENT_TIMESTAMP",
				}[status]
				if query != "" {
					if _, err := tt.s.DB().Exec(query); err != nil {
						t.Fatal(err)
					}
				}

				// Without both, a job that ended on another runner is another one
				same := tc.same && (tc.name != "neither" || status != "completed")
				event := types.JobEvent{RequestID: 5, RunnerName: "r2", Repository: tc.repository, RunID: tc.runID, Result: "succeeded"}
				for range 2 {
					if err := tt.m.JobStarted(event); err != nil {
						t.Fatal(err)
					}
				}
				jobs, err := tt.s.ListJobs(time.Now().Add(-time.Hour), "")
				if err != nil || (len(jobs) == 1) != same || len(jobs) > 2 {
					t.Fatalf("Expected one job: %v, got %+v, %v", same, jobs, err)
				}
				if same {
					if onSecond := jobs[0].RunnerID.String == "r2"; onSecond != (status != "completed") {
						t.Errorf("Expected a job without an end to start again, got %+v", jobs[0])
					}
					return
				}
				tt.want("r2", StateBusy, true)
				if err := tt.m.JobCompleted(context.Background(), event); err != nil {
					t.Fatal(err)
				}
				tt.m.wg.Wait()
				if jobs, err = tt.s.ListJobs(time.Now().Add(-time.Hour), ""); err != nil {
					t.Fatal(err)
				}
				for _, j := range jobs {
					if isNew := j.RunnerID.String == "r2"; (j.Result.String == "succeeded") != isNew || (!isNew && (j.Status != status || j.Repository.String != "o/a")) {
						t.Errorf("Expected only the new job to change, got %+v", j)
					}
				}
			})
		}
	}
}

// A repository can get another name during a job. The end of the job then looks like
// that of another job, but still belongs to its runner.
func TestJobOfRenamedRepository(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, 0)
	event := types.JobEvent{RequestID: 5, RunnerName: "r1", Repository: "o/a", RunID: 1}
	if err := tt.m.JobStarted(event); err != nil {
		t.Fatal(err)
	}
	tt.want("r1", StateBusy, true)

	event.Repository, event.Result = "o/b", "succeeded"
	if err := tt.m.JobCompleted(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	tt.m.wg.Wait()
	tt.wantCalls("delete", 1)
	tt.wantGone("r1")

	jobs, err := tt.s.ListJobs(time.Now().Add(-time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	status := make(map[string]string)
	for _, j := range jobs {
		status[j.Repository.String] = j.Status
	}
	if want := map[string]string{"o/a": "unknown", "o/b": "completed"}; len(jobs) != 2 || !maps.Equal(status, want) {
		t.Errorf("Expected %v, got %v", want, status)
	}
}

// A message can lack the repository and the run. The runner tells which job is meant.
func TestJobWithoutRepositoryAndRun(t *testing.T) {
	start := func(tt *tracked, event types.JobEvent) {
		tt.Helper()
		if err := tt.m.JobStarted(event); err != nil {
			tt.Fatal(err)
		}
		tt.want(event.RunnerName, StateBusy, true)
	}
	end := func(tt *tracked, name string) {
		tt.Helper()
		if err := tt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: name, Result: "succeeded"}); err != nil {
			tt.Fatal(err)
		}
		tt.m.wg.Wait()
	}
	wantJobs := func(tt *tracked, want map[string]string) {
		tt.Helper()
		jobs, err := tt.s.ListJobs(time.Now().Add(-time.Hour), "")
		if err != nil {
			tt.Fatal(err)
		}
		got := make(map[string]string)
		for _, j := range jobs {
			got[j.RunnerID.String+" "+j.Repository.String] = j.Status
		}
		if len(jobs) != len(want) || !maps.Equal(got, want) {
			tt.Errorf("Expected %v, got %v", want, got)
		}
	}
	first := types.JobEvent{RequestID: 5, RunnerName: "r1", Repository: "o/a", RunID: 1}
	second := types.JobEvent{RequestID: 5, RunnerName: "r2", Repository: "o/b", RunID: 2}

	t.Run("end", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateIdle, true, 0)
		tt.add("r2", StateIdle, true, 0)
		start(tt, first)
		start(tt, second)
		end(tt, "r1")
		tt.want("r2", StateBusy, true)
		wantJobs(tt, map[string]string{"r1 o/a": "completed", "r2 o/b": "in_progress"})
	})
	t.Run("start", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateIdle, true, 0)
		tt.add("r2", StateIdle, true, 0)
		start(tt, first)
		end(tt, "r1")
		start(tt, types.JobEvent{RequestID: 5, RunnerName: "r2"})
		wantJobs(tt, map[string]string{"r1 o/a": "completed", "r2 ": "in_progress"})
	})
	t.Run("earlier server", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateIdle, true, 0)
		start(tt, first)
		job, err := tt.s.GetJobOfRunner("", 5, "r1")
		if err != nil || job == nil {
			t.Fatal(job, err)
		}
		tt.m.lastOldJob = job.ID
		start(tt, types.JobEvent{RequestID: 5, RunnerName: "r1"})
		wantJobs(tt, map[string]string{"r1 o/a": "in_progress", "r1 ": "in_progress"})
	})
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
	if _, err := tt.m.saveJob(r, types.JobEvent{RequestID: 5, RunnerName: "r1"}, true); err != nil {
		t.Error(err)
	}
	tt.m.mu.Unlock()

	if err := <-deleted; err != nil {
		t.Error(err)
	}
	tt.wantGone("r1")
	tt.wantJob("unknown", "", false)
}

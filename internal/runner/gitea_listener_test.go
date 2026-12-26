package runner

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func (g *fakeGitea) JITConfigurer([]string) types.JITConfigurer { return g.jit }

// listen starts a listener that asks the fake Gitea all the time, with the real
// dispatcher and runner manager.
func (gt *giteaTest) listen() *gitea.Listener {
	gt.Helper()
	d := dispatcher.New(10, gt.m, gt.m.poolMgr, gt.m.log)
	l := gitea.NewListener(gt.g, 5*time.Millisecond, gt.m.poolMgr, gt.s, d, gt.m, gt.m.log)
	if err := l.Start(context.Background()); err != nil {
		gt.Fatal(err)
	}
	gt.Cleanup(func() {
		l.Stop()
		gt.m.wg.Wait()
	})
	return l
}

func (gt *giteaTest) setJob(job gitea.Job) {
	job.Repository = "o/r"
	gt.g.mu.Lock()
	defer gt.g.mu.Unlock()
	gt.g.jobs[job.ID] = job
}

func (gt *giteaTest) eventually(what string, ok func() bool) {
	gt.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			gt.Fatalf("Timed out waiting for %s, log:\n%s", what, gt.log.String())
		}
	}
}

// state returns the state of the only runner, or an empty one.
func (gt *giteaTest) state() State {
	runners, err := gt.m.List("", "")
	if err != nil || len(runners) > 1 {
		gt.Errorf("Expected at most one runner, got %d, %v", len(runners), err)
	}
	if len(runners) != 1 {
		return ""
	}
	return runners[0].State
}

func (gt *giteaTest) result(id int64) string {
	for _, job := range gt.jobs() {
		if job.GitHubJobID == id && job.CompletedAt.Valid {
			return job.Result.String
		}
	}
	return "unfinished"
}

func TestGiteaListener_WholeJob(t *testing.T) {
	gt := newGiteaTest(t)
	gt.setJob(gitea.Job{ID: 7, Status: gitea.JobQueued, Labels: []string{"linux"}})
	gt.listen()
	gt.eventually("an idle runner", func() bool { return gt.state() == StateIdle })
	runners, _ := gt.m.List("", "")
	name := runners[0].Name

	gt.setJob(gitea.Job{ID: 7, Status: gitea.JobInProgress, Labels: []string{"linux"}, RunnerID: 42, RunnerName: name})
	gt.eventually("a busy runner", func() bool { return gt.state() == StateBusy })

	gt.setJob(gitea.Job{ID: 7, Status: gitea.JobCompleted, Conclusion: "success", RunnerID: 42})
	gt.eventually("the end of the runner", func() bool { return gt.state() == "" })
	if result := gt.result(7); result != "succeeded" {
		t.Errorf("Expected the job to be recorded, got %q", result)
	}
	gt.wantCalls("register", 1)
	gt.wantCalls("delete", 1)
}

func TestGiteaListener_DisabledPool(t *testing.T) {
	gt := newGiteaTest(t)
	_ = gt.m.poolMgr.Disable("test-pool")
	gt.setJob(gitea.Job{ID: 7, Status: gitea.JobQueued, Labels: []string{"linux"}})
	l := gt.listen()
	gt.eventually("a poll", func() bool { return !l.LastResponse().IsZero() })
	time.Sleep(50 * time.Millisecond)
	if state := gt.state(); state != "" {
		t.Errorf("Expected no runner, got one that is %s", state)
	}
}

// The runner has no use for its pool any more, but its job goes on.
func TestGiteaListener_MovedPool(t *testing.T) {
	gt := newGiteaTest(t)
	gt.usePool(config.ProviderGitHub, 10)
	gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
	gt.both("r1", 42, StateBusy, "online", time.Hour)
	gt.setJob(gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 42, RunnerName: "r1"})
	gt.listen()
	gt.eventually("the job", func() bool { return len(gt.jobs()) == 1 })
	gt.want("r1", StateBusy, true)
	gt.setJob(gitea.Job{ID: 7, Status: gitea.JobCompleted, Conclusion: "failure", RunnerID: 42})
	gt.eventually("the end of the runner", func() bool { return gt.state() == "" })
	if result := gt.result(7); result != "failed" {
		t.Errorf("Expected the job to be recorded, got %q", result)
	}
}

// arvm must know the jobs of incomplete lists, since it removes a runner after a day
// without any sign of a job.
func TestGiteaListener_IncompleteLists(t *testing.T) {
	for _, listed := range []bool{true, false} {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateTerminating, "online", time.Hour)
		gt.g.onList = func(_ context.Context, _ int, list *gitea.JobList) error {
			list.Incomplete = errTest
			return nil
		}
		if listed {
			gt.setJob(gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 42, RunnerName: "r1"})
		}
		l := gt.listen()
		gt.eventually("a poll", func() bool { return !l.LastResponse().IsZero() })
		l.Stop()
		if n := len(gt.jobs()); (n == 1) != listed {
			t.Errorf("Expected the job to be stored: %v, got %d jobs", listed, n)
		}

		// From now on, the job is in no list and cannot be asked for
		gt.g.jobs = map[int64]gitea.Job{}
		gt.g.onGetJob = func(int64) (*gitea.Job, error) { return nil, errTest }
		for passed := time.Duration(0); passed < 30*time.Hour; passed += 20 * time.Minute {
			now := func() time.Time { return time.Now().Add(passed) }
			gt.m.now, gt.m.gitea.now = now, now
			gt.check()
		}
		if kept := gt.m.Get("r1") != nil; kept != listed {
			t.Errorf("Expected kept=%v, got %v", listed, kept)
		}
	}
}

// An idle runner that is offline is replaced, also if the lists are never complete.
func TestGiteaListener_OfflineRunner(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 42, StateIdle, "offline", time.Hour)
	gt.g.onList = func(_ context.Context, _ int, list *gitea.JobList) error {
		list.Incomplete = errTest
		return nil
	}
	for passed := time.Duration(0); passed < 25*time.Hour; passed += 20 * time.Minute {
		now := func() time.Time { return time.Now().Add(passed) }
		gt.m.now, gt.m.gitea.now = now, now
		gt.check()
		if passed == time.Hour {
			gt.wantDisabled("r1", true)
			gt.wantUsage(0, 1) // So the dispatcher creates another one at once
		}
	}
	gt.wantGone("r1")
}

// A job that moves to another runner has one record and counts once, also if arvm lost
// its first runner or was restarted in between.
func TestGiteaListener_MovedJob(t *testing.T) {
	onRunner := func(id int64, name string) gitea.Job {
		return gitea.Job{ID: 7, RunID: 3, Status: gitea.JobInProgress, Labels: []string{"linux"}, RunnerID: id, RunnerName: name}
	}
	ended := func(id int64) gitea.Job {
		return gitea.Job{ID: 7, RunID: 3, Status: gitea.JobCompleted, Conclusion: "success", RunnerID: id}
	}
	for _, tc := range []struct {
		name            string
		ended           bool // On r1
		deleted         bool // r1
		restart         bool // Before arvm notices the move
		endedDuringStop bool // On r2
		want            []string
	}{
		{name: "runner exists", want: []string{"r2"}},
		{name: "runner was deleted", deleted: true, want: []string{"r2"}},
		{name: "runner exists, restart", restart: true, want: []string{"r2"}},
		{name: "runner was deleted, restart", deleted: true, restart: true, want: []string{"r2"}},
		{name: "runner was deleted, ended during a restart", deleted: true, restart: true, endedDuringStop: true, want: []string{"r2"}},
		{name: "ended before", ended: true, want: []string{"r1", "r2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "online", time.Hour)
			gt.both("r2", 43, StateIdle, "online", time.Hour)
			counted := 0.0
			count := func() {
				counted += metricstest.Gather(t, gt.m.metrics)[`arvm_jobs_completed_total{pool="test-pool",result="succeeded"}`]
			}
			restart := func(l *gitea.Listener) *gitea.Listener {
				l.Stop()
				gt.m.wg.Wait()
				count()
				gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
				return gt.listen()
			}
			polled := func(l *gitea.Listener) {
				for range 2 { // The first one may have started before a change
					last := l.LastResponse()
					gt.eventually("a poll", func() bool { return l.LastResponse().After(last) })
				}
			}

			gt.setJob(onRunner(42, "r1"))
			l := gt.listen()
			gt.eventually("the job on r1", func() bool { return gt.m.Get("r1").State == StateBusy })
			if tc.ended {
				gt.setJob(ended(42))
				gt.eventually("the end of r1", func() bool { return gt.m.Get("r1") == nil })
			}
			l.Stop()
			if tc.deleted {
				if err := gt.s.DeleteRunner("r1"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.endedDuringStop {
				gt.setJob(ended(43))
			} else {
				gt.setJob(onRunner(43, "r2"))
			}
			if tc.restart {
				l = restart(l)
			} else if err := l.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !tc.endedDuringStop {
				gt.eventually("the job on r2", func() bool { return gt.m.Get("r2").State == StateBusy })
				gt.setJob(ended(43))
			}
			gt.eventually("the end of r2", func() bool { return gt.m.Get("r2") == nil })
			polled(restart(l))

			var on []string
			for _, job := range gt.jobs() {
				on = append(on, job.RunnerID.String)
				if job.Status != "completed" || job.Result.String != "succeeded" {
					t.Errorf("Expected each job to have succeeded, got %+v", job)
				}
			}
			if count(); !slices.Equal(on, tc.want) || int(counted) != len(tc.want) {
				t.Errorf("Expected jobs on %q that count once each, got %q and %v in the metrics", tc.want, on, counted)
			}
		})
	}
}

// After Gitea was installed again, another job can have the ID of an earlier one. The
// record of that one is kept, and its runner does not stay busy.
func TestGiteaListener_OtherJobWithSameID(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("deleted=%v, restart=%v", deleted, restart), func(t *testing.T) {
				gt := newGiteaTest(t)
				gt.both("r1", 42, StateIdle, "online", time.Hour)
				gt.both("r2", 43, StateIdle, "online", time.Hour)
				gt.setJob(gitea.Job{ID: 7, RunID: 3, Status: gitea.JobInProgress, Labels: []string{"linux"}, RunnerID: 42, RunnerName: "r1"})
				l := gt.listen()
				gt.eventually("the job on r1", func() bool { return gt.m.Get("r1").State == StateBusy })
				l.Stop()
				if deleted {
					gt.must(gt.s.DeleteRunner("r1"))
				}
				other := gitea.Job{ID: 7, RunID: 99, Repository: "x/other", Status: gitea.JobInProgress, Labels: []string{"linux"}, RunnerID: 43, RunnerName: "r2"}
				gt.g.mu.Lock()
				gt.g.jobs[7] = other
				gt.g.mu.Unlock()
				if restart {
					gt.m.wg.Wait()
					gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
					gt.listen()
				} else {
					gt.must(l.Start(context.Background()))
				}
				gt.eventually("the job on r2", func() bool { return gt.m.Get("r2").State == StateBusy })
				var got []string
				for _, job := range gt.jobs() {
					got = append(got, fmt.Sprintf("%s %s %s %v %v", job.RunnerID.String, job.Repository.String, job.Status, job.CompletedAt.Valid, job.Result.Valid))
				}
				if want := []string{"r1 o/r completed true false", "r2 x/other in_progress false false"}; !slices.Equal(got, want) {
					t.Errorf("Expected %q, got %q", want, got)
				}
				if !deleted {
					gt.want("r1", StateIdle, true)
				}
			})
		}
	}
}

// A place that is free again gets its next runner at once, without another request for
// jobs. The end of a job is only known after the next request.
func TestGiteaListener_FastRefill(t *testing.T) {
	for _, fast := range []bool{true, false} {
		t.Run(fmt.Sprintf("fast %v", fast), func(t *testing.T) {
			testGitea(t, func(t *testing.T, gt *giteaTest) {
				gt.usePool(config.ProviderGitea, 1)
				gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
				d := dispatcher.New(10, gt.m, gt.m.poolMgr, gt.m.log)
				l := gitea.NewListener(gt.g, time.Minute, gt.m.poolMgr, gt.s, d, gt.m, gt.m.log)
				if fast {
					gt.m.onFreed = l.Wake
				}
				gt.b.onDelete = func(context.Context, string) error { time.Sleep(3 * time.Second); return nil }
				for id := range int64(2) {
					gt.setJob(gitea.Job{ID: id + 1, Status: gitea.JobQueued, Labels: []string{"linux"}})
				}
				if err := l.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer func() {
					l.Stop()
					gt.m.wg.Wait()
				}()
				pass(30 * time.Second)
				runners, _ := gt.m.List("", "")
				if len(runners) != 1 {
					t.Fatalf("Expected one runner, got %d", len(runners))
				}
				job := gitea.Job{ID: 1, Status: gitea.JobInProgress, Labels: []string{"linux"}, RunnerID: 42, RunnerName: runners[0].Name}
				gt.setJob(job)
				pass(time.Minute)
				gt.want(runners[0].ID, StateBusy, true)
				job.Status, job.Conclusion = gitea.JobCompleted, "success"
				gt.setJob(job)
				pass(30*time.Second + 500*time.Millisecond) // The request has just told of the end
				lists := gt.b.calls.count("list " + gitea.JobQueued)
				gt.wantCalls("register", 1)
				pass(3 * time.Second)
				want := 1
				if fast {
					want = 2
				}
				gt.wantCalls("register", want)
				pass(8 * time.Second)
				gt.wantCalls("register", 2)
				gt.wantCalls("list "+gitea.JobQueued, lists)
			})
		})
	}
}

package runner

import (
	"context"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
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

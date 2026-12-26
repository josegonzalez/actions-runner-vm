package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// freedTest counts the calls of OnFreed.
type freedTest struct {
	*connectionTest
	calls int
}

func testFreed(t *testing.T, f func(ft *freedTest)) {
	t.Helper()
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ft := &freedTest{connectionTest: ct}
		ft.count()
		f(ft)
	})
}

// count makes the manager count. It has the lock during each call.
func (ft *freedTest) count() { ft.m.onFreed = func() { ft.calls++ } }

func (ft *freedTest) wantFreed(want int) {
	ft.Helper()
	pass(0)
	ft.m.mu.Lock()
	defer ft.m.mu.Unlock()
	if ft.calls != want {
		ft.Errorf("Expected %d calls of OnFreed, got %d", want, ft.calls)
	}
}

// remove starts to delete a runner.
func (ft *freedTest) remove(id string) {
	ft.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ft.m.Delete(ctx, id); err != nil && !errors.Is(err, ErrDeleting) {
		ft.Error(err)
	}
	pass(0)
}

// blockDelete makes deletions of instances wait until the returned function is called.
func (ft *freedTest) blockDelete() (goOn func()) {
	block := make(chan struct{})
	ft.b.onDelete = func(context.Context, string) error { <-block; return nil }
	return func() { close(block) }
}

func (ft *freedTest) job(id, result string) {
	ft.Helper()
	event := types.JobEvent{RequestID: 7, RunnerName: id, Repository: "o/r", RunID: 1, Result: result}
	var err error
	if result == "" {
		err = ft.m.JobStarted(event)
	} else {
		err = ft.m.JobCompleted(context.Background(), event)
	}
	if err != nil {
		ft.Error(err)
	}
}

func TestOnFreed_WithoutJob(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		ft.add("r1", StateIdle, true, time.Hour)
		goOn := ft.blockDelete()
		ft.remove("r1")
		ft.wantFreed(1)
		ft.remove("r1")
		ft.wantFreed(1)
		goOn()
		ft.wantFreed(2)
		ft.wantGone("r1")
	})
}

// The place is free before the record is gone.
func TestOnFreed_RegistrationStays(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		ft.gh.onRemove = func(context.Context, string) (types.Removal, error) { return "", types.ErrProviderUnavailable }
		ft.add("r1", StateIdle, true, time.Hour)
		ft.remove("r1")
		ft.want("r1", StateTerminating, false)
		ft.wantFreed(2)
		later(ft.m, time.Hour)
		ft.check()
		ft.wantFreed(2)
	})
}

func TestOnFreed_WithoutInstance(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		addStored(ft.T, ft.s, "r1", StatePending, 0)
		ft.remove("r1")
		ft.wantFreed(1)
	})
}

func TestOnFreed_Job(t *testing.T) {
	for name, tt := range map[string]struct {
		do   func(ft *freedTest)
		want int
	}{
		"the end is reported first": {func(ft *freedTest) {
			goOn := ft.blockDelete()
			ft.job("r1", "")
			ft.job("r1", "succeeded")
			ft.wantFreed(0)
			goOn()
		}, 1},
		"only the end is reported": {func(ft *freedTest) {
			goOn := ft.blockDelete()
			ft.job("r1", "succeeded")
			ft.wantFreed(0)
			goOn()
		}, 1},
		"the instance is gone first": {func(ft *freedTest) {
			ft.job("r1", "")
			ft.remove("r1")
			ft.wantGone("r1")
			ft.wantFreed(0)
			ft.job("r1", "succeeded")
		}, 0},
		"the end is reported during the deletion": {func(ft *freedTest) {
			goOn := ft.blockDelete()
			ft.job("r1", "")
			ft.remove("r1")
			ft.job("r1", "canceled")
			ft.wantFreed(0)
			goOn()
		}, 1},
		"it starts during the deletion": {func(ft *freedTest) {
			goOn := ft.blockDelete()
			ft.remove("r1")
			ft.wantFreed(1)
			ft.job("r1", "")
			goOn()
		}, 1},
		"GitHub does not know the runner": {func(ft *freedTest) {
			ft.gh.known["r1"] = false
			ft.check()
		}, 0},
		"GitHub does not know the busy runner": {func(ft *freedTest) {
			ft.job("r1", "")
			ft.gh.known["r1"] = false
			later(ft.m, time.Hour)
			ft.check()
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			testFreed(t, func(ft *freedTest) {
				ft.gh.known["r1"] = true
				ft.add("r1", StateIdle, true, time.Hour)
				tt.do(ft)
				ft.wantFreed(tt.want)
				ft.wantGone("r1")
			})
		})
	}
}

// The message about the start of the job has not arrived yet.
func TestOnFreed_JobInSpiteOfFailedSetup(t *testing.T) {
	for _, answer := range []types.Removal{types.RemovalHasJob, types.RemovalUnknown} {
		testFreed(t, func(ft *freedTest) {
			ft.b.results = map[string]*types.ExecResult{startScript: {ExitCode: 1, Stderr: "connection lost"}}
			ft.gh.onRemove = func(context.Context, string) (types.Removal, error) { return answer, nil }
			id := ft.start()
			pass(time.Second)
			ft.want(id, StateIdle, true)
			ft.remove(id)
			ft.wantGone(id)
			ft.wantFreed(0)
		})
	}
}

// Only what is in the database is known about a runner that was being deleted.
func TestOnFreed_Restart(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ended bool
		want  int
	}{{"end reported", true, 1}, {"not reported", false, 0}} {
		t.Run(tt.name, func(t *testing.T) {
			testFreed(t, func(ft *freedTest) {
				ft.gh.known["r1"] = true
				ft.add("r1", StateTerminating, true, time.Hour)
				if tt.ended {
					if _, err := ft.s.DB().Exec("UPDATE runners SET job_ended_at = ? WHERE id = 'r1'", time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				ft.restart(ft.gh)
				ft.count()
				ft.check()
				ft.wantGone("r1")
				ft.wantFreed(tt.want)
			})
		})
	}
}

// Only its state says that the runner has a job.
func TestOnFreed_BusyAfterRestart(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		ft.gh.known["r1"] = true
		ft.add("r1", StateBusy, true, time.Hour)
		ft.restart(ft.gh)
		ft.count()
		ft.remove("r1")
		ft.wantGone("r1")
		ft.wantFreed(0)
	})
}

func TestOnFreed_FailedWithoutInstance(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		ft.b.unavailable.Store(true)
		id := ft.start()
		pass(0)
		ft.want(id, StateFailed, false)
		ft.wantFreed(1)
	})
}

func TestOnFreed_FailedSetup(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		goOn := ft.blockDelete()
		ft.b.createErr = errTest
		id := ft.start()
		pass(0)
		ft.want(id, StateFailed, true)
		ft.wantFreed(0)
		goOn()
		ft.wantFreed(1)
		later(ft.m, time.Hour)
		ft.check()
		ft.wantGone(id)
		ft.wantFreed(1)
	})
}

func TestOnFreed_KeptMachine(t *testing.T) {
	testFreed(t, func(ft *freedTest) {
		p := ft.m.poolMgr.Get("test-pool").Config
		p.KeepFailed = "1h"
		ft.m.poolMgr.Reload([]config.PoolConfig{p})
		ft.add("r1", StateIdle, true, time.Hour)
		ft.job("r1", "")
		ft.job("r1", "failed")
		pass(0)
		ft.want("r1", StateKept, true)
		ft.wantFreed(0)
		later(ft.m, 2*time.Hour)
		ft.check()
		ft.wantGone("r1")
		ft.wantFreed(1)
	})
}

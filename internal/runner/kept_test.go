package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// keptTest has a pool that keeps the machines of failed jobs for 30 minutes, and one that
// does not keep any.
type keptTest struct{ *jobTimeTest }

func testKept(t *testing.T, f func(t *testing.T, kt *keptTest)) {
	t.Helper()
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		kt := &keptTest{jt}
		kt.keep("30m")
		f(t, kt)
	})
}

// keep changes the setting of the pool.
func (kt *keptTest) keep(value string) {
	kt.usePool(config.PoolConfig{Name: "test-pool", Backend: "test-backend", MaxRunners: 10, KeepFailed: value})
}

func (kt *keptTest) usePool(p config.PoolConfig) {
	kt.m.poolMgr = pool.NewManager([]config.PoolConfig{p, {Name: "free", Backend: "test-backend", MaxRunners: 10}}, kt.s, kt.m.log)
}

// end sends the message about the end of a runner's job, and waits for what it starts.
func (kt *keptTest) end(name, result string, finished time.Time) {
	kt.Helper()
	if err := kt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: kt.jobs[name], RunnerName: name, Result: result, FinishedAt: finished}); err != nil {
		kt.Fatal(err)
	}
	kt.m.wg.Wait()
}

func (kt *keptTest) wantUntil(name string, want time.Time) {
	kt.Helper()
	kt.want(name, StateKept, true)
	if r := kt.m.Get(name); r != nil && !r.KeptUntil.Equal(want) {
		kt.Errorf("Expected %s to be kept until %s, got %s", name, want, r.KeptUntil)
	}
}

func TestKept_Results(t *testing.T) {
	for _, tc := range []struct {
		name, pool, result string
		change             func(kt *keptTest)
		want               bool
	}{
		{"failed", "test-pool", "failed", nil, true},
		{"succeeded", "test-pool", "succeeded", nil, false},
		{"canceled", "test-pool", "canceled", nil, false},
		{"skipped", "test-pool", "skipped", nil, false},
		{"abandoned", "test-pool", "abandoned", nil, false},
		{"no result", "test-pool", "", nil, false},
		{"pool without the setting", "free", "failed", nil, false},
		{"pool not in the configuration", "gone", "failed", nil, false},
		{"disabled pool", "test-pool", "failed", func(kt *keptTest) { kt.must(kt.m.poolMgr.Disable("test-pool")) }, false},
		{"during a pause", "test-pool", "failed", func(kt *keptTest) { kt.must(kt.m.poolMgr.Pause()) }, true},
		{"stopped by arvm", "test-pool", "failed", func(kt *keptTest) { kt.must(kt.s.SetJobStopped("r1", "1h", time.Now())) }, false},
		{"stopped by arvm before a restart", "test-pool", "failed", func(kt *keptTest) {
			kt.must(kt.s.SetJobStopped("r1", "1h", time.Now()))
			kt.restart(kt.gh)
		}, false},
		{"start of the job was missed", "test-pool", "failed", func(kt *keptTest) {
			kt.exec("UPDATE runners SET state = 'idle', current_job_id = NULL")
		}, true},
		{"no instance", "test-pool", "failed", func(kt *keptTest) { kt.exec("UPDATE runners SET instance_id = NULL") }, false},
		{"setup failed", "test-pool", "failed", func(kt *keptTest) { kt.exec("UPDATE runners SET state = 'failed'") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				kt.busy("r1", tc.pool, time.Minute)
				if tc.change != nil {
					tc.change(kt)
				}
				kt.end("r1", tc.result, time.Now())
				if !tc.want {
					kt.wantGone("r1")
					if strings.Contains(kt.log.String(), "Keeping the machine") {
						t.Errorf("Expected no message about a kept machine, got %s", kt.log)
					}
					return
				}
				kt.wantUntil("r1", time.Now().Add(30*time.Minute))
				kt.wantCalls("delete", 0)
				if r := kt.m.Get("r1"); r.CurrentJobID != 7 {
					t.Errorf("Expected the job that failed, got %d", r.CurrentJobID)
				}
				kt.wantJob("completed", "failed", true)
				for _, want := range []string{`"instance":"r1"`, `"backend":"b"`, `"until":`, `"command":"arvm shell r1"`} {
					if !strings.Contains(kt.log.String(), want) {
						t.Errorf("Expected %s in the log, got %s", want, kt.log)
					}
				}
			})
		})
	}
}

func TestKept_Deleting(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		kt.b.onDelete = func(context.Context, string) error { return errTest }
		_ = kt.m.Delete(context.Background(), "r1")
		kt.end("r1", "failed", time.Now())
		kt.want("r1", StateTerminating, true)

		// Its job is over, so nobody has to say that it has none
		kt.b.onDelete = nil
		kt.answer("", errUnreachable)
		kt.after(retryDelay + time.Second)
		kt.check()
		if r, err := kt.s.GetRunner("r1"); err != nil || r.InstanceID.Valid {
			t.Errorf("Expected the instance to be deleted, got %+v, %v", r, err)
		}
	})
}

func TestKept_Times(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		start := time.Now()
		kt.busy("r1", "test-pool", time.Minute)
		kt.end("r1", "failed", time.Time{})
		kt.after(5 * time.Minute)
		kt.end("r1", "failed", time.Now()) // The same message again
		kt.wantUntil("r1", start.Add(30*time.Minute))
		kt.after(24 * time.Minute)
		kt.check()
		kt.want("r1", StateKept, true)
		kt.after(2 * time.Minute)
		kt.check()
		kt.wantGone("r1")
	})

	for _, tc := range []struct {
		name  string
		ended time.Duration // Before the message
		want  time.Duration // Until the deletion, or 0 if it is deleted at once
	}{
		{"ended before", 10 * time.Minute, 20 * time.Minute},
		{"already over", 40 * time.Minute, 0},
		{"in the future", -time.Hour, 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				kt.busy("r1", "test-pool", time.Hour)
				kt.end("r1", "failed", time.Now().Add(-tc.ended))
				if tc.want == 0 {
					kt.wantGone("r1")
					return
				}
				kt.wantUntil("r1", time.Now().Add(tc.want))
			})
		})
	}
}

func TestKept_OnePerPool(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		kt.busy("r2", "test-pool", time.Minute)
		kt.busy("r3", "test-pool", time.Minute)
		kt.end("r1", "failed", time.Now())
		kt.end("r2", "failed", time.Now())
		kt.want("r1", StateKept, true)
		kt.wantGone("r2")

		kt.must(kt.m.Delete(context.Background(), "r1"))
		kt.wantGone("r1")
		kt.end("r3", "failed", time.Now())
		kt.want("r3", StateKept, true)
	})
	t.Run("at the same time", func(t *testing.T) {
		testKept(t, func(t *testing.T, kt *keptTest) {
			for _, name := range []string{"r1", "r2"} {
				kt.busy(name, "test-pool", time.Minute)
			}
			for _, name := range []string{"r1", "r2"} {
				go func() {
					if err := kt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: kt.jobs[name], RunnerName: name, Result: "failed"}); err != nil {
						t.Error(err)
					}
				}()
			}
			synctest.Wait()
			if runners, err := kt.m.List("", ""); err != nil || len(runners) != 1 || runners[0].State != StateKept {
				t.Errorf("Expected one kept runner, got %+v, %v", runners, err)
			}
			kt.wantCalls("delete", 1)
		})
	})
}

func TestKept_Changes(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(kt *keptTest)
		want   bool
	}{
		"longer":  {func(kt *keptTest) { kt.keep("1h") }, true},
		"shorter": {func(kt *keptTest) { kt.keep("5m") }, false},
		"not set": {func(kt *keptTest) { kt.keep("") }, false},
		"pool gone": {func(kt *keptTest) {
			kt.usePool(config.PoolConfig{Name: "new", Backend: "test-backend", MaxRunners: 1, KeepFailed: "1h"})
		}, false},
		"pool disabled": {func(kt *keptTest) { kt.keep("1h"); kt.must(kt.m.poolMgr.Disable("test-pool")) }, false},
		"paused":        {func(kt *keptTest) { kt.keep("1h"); kt.must(kt.m.poolMgr.Pause()) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				kt.busy("r1", "test-pool", time.Minute)
				kt.end("r1", "failed", time.Now())
				kt.after(20 * time.Minute)
				tc.change(kt)
				if r := kt.m.Get("r1"); r == nil || r.KeptUntil.IsZero() == (tc.want || name == "shorter") {
					t.Errorf("Expected a time only if the pool keeps machines, got %+v", r)
				}
				kt.after(20 * time.Minute)
				kt.restart(kt.gh)
				kt.m.drain(context.Background())
				kt.check()
				if tc.want {
					kt.want("r1", StateKept, true)
				} else {
					kt.wantGone("r1")
				}
			})
		})
	}
}

// A provider that takes long to answer about another runner does not delay the deletion.
func TestKept_SlowProvider(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		kt.end("r1", "failed", time.Now())
		kt.busy("r2", "free", time.Minute)
		kt.after(31 * time.Minute)
		asked := false
		kt.gh.onExists = func(context.Context, string) (bool, error) {
			asked = true
			if r := kt.m.Get("r1"); r != nil && r.State == StateKept {
				t.Error("Expected the deletion to have started")
			}
			return true, nil
		}
		kt.check()
		if !asked {
			t.Error("Expected a question about the other runner")
		}
		kt.wantGone("r1")
	})
}

// Its provider can only be asked once, since it can be another server later.
func TestKept_Registration(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		answer, answerErr := types.RemovalHasJob, error(nil)
		kt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return answer, answerErr }
		kt.end("r1", "failed", time.Now())
		kt.wantCalls("remove", 1)
		answer, answerErr = "", errUnreachable
		kt.check()
		kt.wantCalls("remove", 2)
		answer, answerErr = types.RemovalDone, nil
		kt.check()
		kt.wantCalls("remove", 3)
		if r := kt.m.Get("r1"); r == nil || r.GitHubRunnerID != 0 {
			t.Errorf("Expected no registration, got %+v", r)
		}
		if r, err := kt.s.GetRunner("r1"); err != nil || !r.GitHubRunnerID.Valid {
			t.Errorf("Expected that it was registered once, got %+v, %v", r, err)
		}

		// The first deletion fails, and the second works
		kt.check()
		kt.after(31 * time.Minute)
		kt.b.onDelete = func(context.Context, string) error { return errTest }
		kt.check()
		kt.want("r1", StateTerminating, true)
		kt.restart(kt.gh)
		kt.b.onDelete = nil
		kt.after(retryDelay + time.Second)
		kt.check()
		kt.wantGone("r1")
		kt.wantCalls("remove", 3)
		kt.wantCalls("exists r1", 0)
	})
	t.Run("no answer", func(t *testing.T) {
		testKept(t, func(t *testing.T, kt *keptTest) {
			kt.busy("r1", "test-pool", time.Minute)
			kt.answer("", errUnreachable)
			kt.end("r1", "failed", time.Now())
			kt.after(31 * time.Minute)
			kt.check()
			kt.wantCalls("delete", 1)
			kt.want("r1", StateTerminating, false)
			kt.answer(types.RemovalUnknown, nil)
			kt.after(retryDelay + time.Second)
			kt.check()
			kt.wantGone("r1")
		})
	})
}

func TestKept_Output(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.b.instance.Append("the job failed\n")
		kt.busy("r1", "test-pool", time.Minute)
		var followed strings.Builder
		done := make(chan error, 1)
		go func() {
			done <- kt.m.FollowLogs(kt.Context(), "r1", func(text string) error { followed.WriteString(text); return nil })
		}()
		synctest.Wait()
		kt.end("r1", "failed", time.Now())
		kt.after(kt.m.followEvery)
		select {
		case err := <-done:
			if err != nil || followed.String() != "[runner] the job failed\n" {
				t.Errorf("Followed %q, %v", followed.String(), err)
			}
		default:
			t.Fatal("Expected following the logs to end")
		}

		// What someone does in the machine later does not count
		kt.b.instance.Append("something else\n")
		kt.restart(kt.gh)
		for range 2 {
			kt.check()
			if logs, err := kt.m.GetLogs(kt.Context(), "r1"); err != nil || logs != "[runner] the job failed\n" {
				t.Errorf("Expected the output of the job, got %q, %v", logs, err)
			}
			kt.after(31 * time.Minute)
		}
		kt.wantGone("r1")
	})
}

// arvm shell records its use, which changes neither the time nor the output.
func TestKept_Shell(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.b.instance.Append("the job failed\n")
		kt.busy("r1", "test-pool", time.Minute)
		until := time.Now().Add(30 * time.Minute)
		kt.end("r1", "failed", time.Now())
		kt.after(20 * time.Minute)
		kt.must(kt.s.AddEvent("shell_opened", "runner", "r1", "{}", "bob"))
		kt.must(kt.s.AddRunnerLog("r1", store.LogLevelShell, "A shell was started\n", 0))
		kt.restart(kt.gh)
		kt.check()
		kt.wantUntil("r1", until)
		if logs, err := kt.m.GetLogs(kt.Context(), "r1"); err != nil || strings.Count(logs, "the job failed") != 1 || strings.Count(logs, "A shell was started") != 1 {
			t.Errorf("Expected the output and the entry once, got %q, %v", logs, err)
		}
		kt.after(11 * time.Minute)
		kt.check()
		kt.wantGone("r1")
	})
}

// A message that arrives while arvm stops is handled after the next start.
func TestKept_WhileStopping(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.b.instance.Append("the job failed\n")
		kt.busy("r1", "test-pool", time.Minute)
		kt.m.stopped = true
		kt.end("r1", "failed", time.Now())
		kt.want("r1", StateKept, true)
		kt.wantCalls("output", 0)
		kt.wantCalls("remove", 0)

		kt.restart(kt.gh)
		kt.check()
		kt.wantUntil("r1", time.Now().Add(30*time.Minute))
		kt.wantCalls("output", 1)
		kt.wantCalls("remove", 1)
	})
}

// Gitea's runners are disabled before they are removed, unless their job is over.
func TestKept_Gitea(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		kt.exec("UPDATE runners SET provider = 'gitea'")
		kt.exec("UPDATE jobs SET provider = 'gitea'")
		api := newFakeGitea(&callLog{})
		api.add(42, "r1", "idle")
		kt.m.gitea = newGiteaProvider(api, kt.s, kt.m.log)
		if err := kt.m.JobCompleted(context.Background(), types.JobEvent{Provider: "gitea", RequestID: 7, RunnerID: 42, Result: "failed"}); err != nil {
			t.Fatal(err)
		}
		kt.m.wg.Wait()
		kt.want("r1", StateKept, true)
		if r, err := kt.s.GetRunner("r1"); err != nil || r.Disabled || r.GitHubRunnerID.Int64 != 0 {
			t.Errorf("Expected no registration and no request to disable it, got %+v, %v", r, err)
		}
		if got := api.calls.get(); api.has(42) || !slices.Equal(got, []string{"get 42", "unregister 42"}) {
			t.Errorf("Expected that it is only removed, got %v", got)
		}
	})
}

// Nothing is read from a kept machine later, also if there was no output or it could not
// be read.
func TestKept_OutputOnce(t *testing.T) {
	const failed = "] [error] failed to read the runner's output from its instance: no answer\n"
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"empty":      {nil, ""},
		"not usable": {errors.New("no answer"), failed},
	} {
		t.Run(name, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				kt.busy("r1", "test-pool", time.Minute)
				if tc.err != nil {
					kt.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) { return nil, tc.err })
				}
				kt.end("r1", "failed", time.Now())
				kt.b.instance.OnRead(nil)
				kt.b.instance.Append("written by someone later\n")
				kt.wantCalls("output", 1)
				for range 2 {
					kt.check()
					logs, err := kt.m.GetLogs(kt.Context(), "r1")
					if err != nil || !strings.HasSuffix(logs, tc.want) || (logs == "") != (tc.want == "") {
						t.Errorf("Expected the logs to end with %q, got %q, %v", tc.want, logs, err)
					}
					var followed strings.Builder
					if err := kt.m.FollowLogs(kt.Context(), "r1", func(text string) error { followed.WriteString(text); return nil }); err != nil || followed.String() != logs {
						t.Errorf("Followed %q, %v", followed.String(), err)
					}
					kt.restart(kt.gh)
				}
				kt.after(31 * time.Minute)
				kt.check()
				kt.wantCalls("delete", 1)
				kt.wantCalls("output", 1)
			})
		})
	}
}

// Following the logs does not end before the output is saved.
func TestKept_FollowedWhileSaving(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		saving, reading := make(chan struct{}), false
		kt.b.instance.OnRead(func(ctx context.Context) (*types.ExecResult, error) {
			if !reading { // The follower itself gets no answer
				return nil, errTest
			}
			reading = false
			<-saving
			return &types.ExecResult{Stdout: "0 4 0 0 0 0 0\n\nend\n"}, nil
		})
		var followed strings.Builder
		done := make(chan error, 1)
		go func() {
			done <- kt.m.FollowLogs(kt.Context(), "r1", func(text string) error { followed.WriteString(text); return nil })
		}()
		synctest.Wait()
		reading = true
		if err := kt.m.JobCompleted(kt.Context(), types.JobEvent{RequestID: 7, RunnerName: "r1", Result: "failed"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		calls := kt.b.calls.count("output")
		kt.m.checkKept()
		synctest.Wait()
		if got := kt.b.calls.count("output"); got != calls {
			t.Errorf("Expected that the output is only saved once at a time, got %d more calls", got-calls)
		}
		kt.after(3 * kt.m.followEvery)
		if len(done) > 0 {
			t.Error("Expected that following goes on until the output is saved")
		}
		close(saving)
		kt.after(kt.m.followEvery)
		if err := <-done; err != nil || followed.String() != "[runner] end\n" {
			t.Errorf("Followed %q, %v", followed.String(), err)
		}
	})
}

// If arvm stops while it saves the output, the next start does it.
func TestKept_SavingInterrupted(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		ctx, cancel := context.WithCancel(kt.Context())
		kt.m.ctx = ctx
		kt.b.instance.OnRead(func(ctx context.Context) (*types.ExecResult, error) { cancel(); <-ctx.Done(); return nil, ctx.Err() })
		kt.end("r1", "failed", time.Now())
		kt.b.instance.OnRead(nil)
		kt.b.instance.Append("the job failed\n")
		kt.restart(kt.gh)
		kt.check()
		if logs, err := kt.m.GetLogs(kt.Context(), "r1"); err != nil || logs != "[runner] the job failed\n" {
			t.Errorf("Expected only the output, got %q, %v", logs, err)
		}
	})
}

// If the first attempt to delete a runner fails, its job goes on, and what it writes until
// the next attempt counts too.
func TestDeletionFails_LaterOutput(t *testing.T) {
	for name, start := range map[string]func(kt *keptTest){
		"by hand": func(kt *keptTest) { _ = kt.m.Delete(context.Background(), "r1") },
		"max_job_time": func(kt *keptTest) {
			kt.start()
			kt.after(4 * time.Minute)
			kt.stop()
		},
	} {
		t.Run(name, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				kt.usePool(config.PoolConfig{Name: "test-pool", Backend: "test-backend", MaxRunners: 10, MaxJobTime: "1h"})
				kt.busy("r1", "test-pool", time.Hour)
				kt.b.instance.Append("first\n")
				kt.b.onDelete = func(context.Context, string) error { return errTest }
				start(kt)
				kt.want("r1", StateTerminating, true)
				kt.b.instance.Append("last\n")
				kt.end("r1", "failed", time.Now())
				kt.b.onDelete = nil
				kt.after(retryDelay + time.Second)
				kt.check()
				logs, err := kt.m.GetLogs(kt.Context(), "r1")
				if err != nil || !strings.Contains(logs, "[runner] first\n[runner] last\n") {
					t.Errorf("Expected the whole output, got %q, %v", logs, err)
				}
				kt.wantCalls("delete", 2)
			})
		})
	}
}

// Providers forget a runner when its job ends, and the result can arrive after a check.
func TestKept_LateResult(t *testing.T) {
	useGitea := func(kt *keptTest) {
		kt.exec("UPDATE runners SET provider = 'gitea'")
		kt.exec("UPDATE jobs SET provider = 'gitea'")
		kt.m.gitea = newGiteaProvider(newFakeGitea(&callLog{}), kt.s, kt.m.log)
	}
	for _, provider := range []string{"github", "gitea"} {
		t.Run(provider, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				kt.busy("r1", "test-pool", time.Minute)
				if provider == "gitea" {
					useGitea(kt)
				}
				kt.after(10 * time.Minute)
				ended := time.Now()
				kt.after(time.Second)
				kt.check()
				kt.want("r1", StateBusy, true)
				kt.after(time.Minute)
				kt.check()
				kt.want("r1", StateBusy, true)
				if err := kt.m.JobCompleted(kt.Context(), types.JobEvent{Provider: provider, RequestID: 7, RunnerID: 42, RunnerName: "r1", Result: "failed", FinishedAt: ended}); err != nil {
					t.Fatal(err)
				}
				kt.m.wg.Wait()
				kt.wantUntil("r1", ended.Add(30*time.Minute))
				kt.wantCalls("delete", 0)
			})
		})
	}

	// Each step is a check after some time. Without a result, the runner is lost at the end
	type step struct {
		after time.Duration
		do    func(kt *keptTest)
		want  bool // The runner is still busy
	}
	unreachable := func(kt *keptTest) { kt.gh.err = errUnreachable }
	poll := func(kt *keptTest) { kt.m.JobsChecked(time.Now(), []string{"another"}) }
	noAnswer := func(kt *keptTest) { kt.m.JobsChecked(time.Now(), []string{"r1"}) }
	const minute = time.Minute
	for name, steps := range map[string][]step{
		"never":            {{0, nil, true}, {minute, nil, true}, {59 * time.Second, nil, true}, {time.Second, nil, false}},
		"not kept":         {{0, func(kt *keptTest) { kt.keep("") }, false}},
		"disabled pool":    {{0, func(kt *keptTest) { kt.must(kt.m.poolMgr.Disable("test-pool")) }, false}},
		"stopped by arvm":  {{0, func(kt *keptTest) { kt.must(kt.s.SetJobStopped("r1", "1h", time.Now())) }, false}},
		"after a restart":  {{0, nil, true}, {minute, func(kt *keptTest) { kt.restart(kt.gh) }, true}, {minute, nil, true}, {minute, nil, false}},
		"setting removed":  {{0, nil, true}, {minute, func(kt *keptTest) { kt.keep("") }, false}},
		"no answer":        {{0, nil, true}, {5 * minute, unreachable, true}, {24 * minute, nil, true}, {minute, nil, false}},
		"other error":      {{0, nil, true}, {5 * minute, func(kt *keptTest) { kt.gh.err = errGitHub }, true}, {25 * minute, nil, false}},
		"answers again":    {{0, nil, true}, {5 * minute, unreachable, true}, {minute, func(kt *keptTest) { kt.gh.err = nil }, false}},
		"never unknown":    {{0, unreachable, true}, {time.Hour, nil, true}},
		"known in between": {{0, nil, true}, {minute, func(kt *keptTest) { kt.gh.known["r1"] = true }, true}, {time.Hour, func(kt *keptTest) { kt.gh.known["r1"] = false }, true}, {2 * minute, nil, false}},
		"Gitea, polls":     {{0, useGitea, true}, {minute, poll, true}, {minute, nil, false}},
		"Gitea, long poll": {{0, func(kt *keptTest) { useGitea(kt); poll(kt) }, true}, {10 * minute, nil, true}, {minute, poll, false}},
		"Gitea, failures":  {{0, useGitea, true}, {5 * minute, noAnswer, true}, {minute, noAnswer, true}, {minute, poll, false}},
		"Gitea, no answer": {{0, useGitea, true}, {5 * minute, noAnswer, true}, {25 * minute, noAnswer, false}},
		"Gitea, no polls":  {{0, useGitea, true}, {29 * minute, nil, true}, {minute, nil, false}},
	} {
		t.Run(name, func(t *testing.T) {
			testKept(t, func(t *testing.T, kt *keptTest) {
				lost := kt.lostRunners()
				kt.busy("r1", "test-pool", minute)
				kt.after(10 * minute)
				for i, s := range steps {
					kt.after(s.after)
					if s.do != nil {
						s.do(kt)
					}
					kt.check()
					if r := kt.m.Get("r1"); (r != nil && r.State == StateBusy) != s.want {
						t.Fatalf("Expected busy=%v after step %d, got %+v", s.want, i+1, r)
					}
				}
				last := steps[len(steps)-1]
				if want := name != "stopped by arvm"; !last.want && slices.Equal(*lost, []string{"r1"}) != want {
					t.Errorf("Expected lost=%v, got %v", want, *lost)
				}
			})
		})
	}
	// The rounds end at the first runner without an answer
	t.Run("outage", func(t *testing.T) {
		testKept(t, func(t *testing.T, kt *keptTest) {
			for _, id := range []string{"r1", "r2", "r3"} {
				kt.busy(id, "test-pool", minute)
			}
			kt.after(10 * minute)
			kt.check()
			unreachable(kt)
			kt.after(30 * minute)
			kt.check()
			for _, id := range []string{"r1", "r2", "r3"} {
				if r := kt.m.Get(id); r != nil && r.State == StateBusy {
					t.Errorf("Expected that waiting for the result of %s ends", id)
				}
			}
		})
	})
	t.Run("idle runner", func(t *testing.T) {
		testKept(t, func(t *testing.T, kt *keptTest) {
			kt.add("r1", StateIdle, true, time.Hour)
			kt.check()
			kt.wantGone("r1")
		})
	})
}

// The time in which a machine is kept is not a part of its job.
func TestKept_JobTime(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", 0)
		time.Sleep(90 * time.Second)
		kt.end("r1", "failed", time.Now())
		check := func(when string) {
			t.Helper()
			jobs := 0
			kt.must(kt.s.EachJobTime(context.Background(), time.Now().Add(-24*time.Hour), "", func(j store.JobTime) {
				if jobs++; !j.Known || j.Duration != 90*time.Second {
					t.Errorf("%s: expected a job of 90 seconds, got %+v", when, j)
				}
			}))
			if jobs != 1 {
				t.Errorf("%s: expected 1 job, got %d", when, jobs)
			}
		}
		kt.want("r1", StateKept, true)
		check("kept")
		time.Sleep(20 * time.Minute)
		kt.end("r1", "failed", time.Time{}) // Without an end, the message is all there is
		check("the message again")
		time.Sleep(20 * time.Minute)
		kt.m.checkKept()
		kt.m.wg.Wait()
		kt.wantGone("r1")
		check("deleted")
	})
}

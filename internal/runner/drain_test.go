package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func (tt *tracked) must(err error) {
	tt.Helper()
	if err != nil {
		tt.Fatal(err)
	}
}

// drain removes the runners of closed pools and waits for the deletions.
func (tt *tracked) drain() {
	tt.m.drain(context.Background())
	tt.m.wg.Wait()
}

func (tt *tracked) setPool(name, poolName string) {
	tt.Helper()
	_, err := tt.s.DB().Exec("UPDATE runners SET pool_id = ? WHERE id = ?", poolName, name)
	tt.must(err)
}

// usePools replaces the pools before the manager is started.
func (tt *tracked) usePools(names ...string) {
	tt.Helper()
	var pools []config.PoolConfig
	for _, name := range names {
		pools = append(pools, config.PoolConfig{Name: name, Backend: "test-backend", MaxRunners: 10, Labels: []string{"linux"}})
	}
	tt.m.poolMgr = pool.NewManager(pools, tt.s, tt.m.log)
	tt.must(tt.m.poolMgr.Start(context.Background()))
}

func (tt *tracked) wantOrder(calls ...string) {
	tt.Helper()
	if got := tt.b.calls.get(); !slices.Equal(got, calls) {
		tt.Errorf("Expected the calls %v, got %v", calls, got)
	}
}

func TestDrain_Unregistered(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StatePending, false, 0)
	tt.add("r2", StateProvisioning, false, 0)
	tt.drain()
	tt.wantOrder()
	tt.must(tt.m.poolMgr.Pause())
	tt.drain()
	tt.wantGone("r1")
	tt.wantGone("r2")
	tt.wantOrder("delete", "delete")
}

func TestDrain_Registered(t *testing.T) {
	for _, state := range []State{StateIdle, StateRegistering} {
		t.Run(string(state), func(t *testing.T) {
			tt := newTracked(t)
			tt.add("r1", state, true, 0)
			tt.gh.known["r1"] = true
			tt.must(tt.m.poolMgr.Pause())
			tt.drain()
			tt.wantGone("r1")
			tt.wantOrder("remove", "output", "delete")
		})
	}
}

func TestDrain_Answers(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, time.Hour)
	tt.must(tt.m.poolMgr.Pause())
	answer, err := types.Removal(""), errors.New("status 500")
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return answer, err }
	tt.drain()
	tt.want("r1", StateIdle, true)
	answer, err = types.RemovalUnknown, nil
	tt.drain()
	tt.want("r1", StateIdle, true)
	answer = types.RemovalHasJob
	tt.drain()
	tt.want("r1", StateIdle, true)
	answer = types.RemovalDone
	tt.drain()
	tt.wantGone("r1")
	tt.wantCalls("delete", 1)
}

func TestDrain_JobStartedMeanwhile(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, 0)
	tt.must(tt.m.poolMgr.Pause())
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return types.RemovalHasJob, nil }
	tt.drain()
	tt.jobStarted("r1")
	tt.drain()
	tt.want("r1", StateBusy, true)
	tt.wantOrder("remove") // Not again for a busy runner

	tt.gh.onRemove = nil
	tt.must(tt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: "r1"}))
	tt.m.wg.Wait()
	tt.drain()
	tt.wantGone("r1")
	tt.wantCalls("delete", 1)
}

func TestDrain_OnlyClosedPools(t *testing.T) {
	tt := newTracked(t)
	tt.usePools("a", "b")
	for _, name := range []string{"a", "b", "gone"} {
		tt.add(name, StateIdle, true, 0)
		tt.setPool(name, name)
		tt.gh.known[name] = true
	}
	tt.must(tt.m.poolMgr.Disable("a"))
	tt.drain()
	tt.wantGone("a")
	tt.want("b", StateIdle, true)
	tt.want("gone", StateIdle, true)

	tt.must(tt.m.poolMgr.Pause())
	tt.drain()
	tt.wantGone("b")
	tt.wantGone("gone")
}

// The registration is gone, so the runner is too, although the pool is open again.
func TestDrain_ResumedMeanwhile(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, 0)
	tt.must(tt.m.poolMgr.Pause())
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
		return types.RemovalDone, tt.m.poolMgr.Resume()
	}
	tt.drain()
	tt.wantGone("r1")
}

// After an outage, the others are not asked about in the same round, and come first in
// the next one.
func TestDrain_Outage(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, 0)
	tt.add("r2", StateIdle, true, 0)
	tt.must(tt.m.poolMgr.Pause())
	tt.gh.onRemove = func(_ context.Context, name string) (types.Removal, error) {
		if name == "r1" {
			return "", types.ErrProviderUnavailable
		}
		return types.RemovalDone, nil
	}
	tt.drain()
	tt.wantOrder("remove")
	tt.drain()
	tt.wantGone("r2")
	tt.want("r1", StateIdle, true)
}

// A runner is not started if its pool is closed, or if it is deleted, while it is
// registered. Its registration is removed, whether or not the deletion was faster.
func TestDeletedWhileRegistering(t *testing.T) {
	for _, how := range []string{"pause", "delete"} {
		for _, slow := range []bool{false, true} {
			t.Run(how, func(t *testing.T) {
				tt := newTracked(t)
				registering, answer, deleted := make(chan struct{}), make(chan struct{}), make(chan struct{})
				if slow {
					tt.b.onDelete = func(context.Context, string) error { <-deleted; return nil }
				}
				id, err := tt.m.CreateRunner(context.Background(), "test-pool", func(_ context.Context, name string) (*types.JITConfig, error) {
					close(registering)
					<-answer
					tt.gh.known[name] = true
					return &types.JITConfig{RunnerID: 7, Encoded: "secret"}, nil
				})
				tt.must(err)
				<-registering
				if how == "pause" {
					tt.must(tt.m.poolMgr.Pause())
					tt.m.drain(context.Background())
				} else {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					_ = tt.m.Delete(ctx, id)
				}
				if !slow {
					waitFor(t, func() bool { return tt.m.Get(id) == nil })
				}
				tt.wantCalls("remove", 0)
				close(answer)
				waitFor(t, func() bool {
					r := tt.m.Get(id)
					return tt.b.calls.count("remove") == 1 && (r == nil || r.GitHubRunnerID == 0)
				})
				close(deleted)
				tt.m.wg.Wait()

				tt.wantGone(id)
				tt.wantCalls("delete", 1)
				tt.wantCalls("remove", 1)
				if !slices.Equal(tt.gh.removed, []int64{7}) {
					t.Errorf("Expected registration 7 to be removed, got %v", tt.gh.removed)
				}
				for _, call := range tt.b.execs {
					if call.cmd[2] == startScript {
						t.Error("Expected the runner not to be started")
					}
				}
				tt.wantFailures(0)
			})
		}
	}
}

// The dispatcher looked at the pool before it was closed.
func TestCreateRunner_PoolClosed(t *testing.T) {
	tt := newTracked(t)
	tt.must(tt.m.poolMgr.Pause())
	id := tt.start()
	tt.m.wg.Wait()
	tt.wantGone(id)
	tt.wantOrder()
	tt.wantFailures(0)
}

// A running manager removes runners after each change, without the check that runs
// every minute.
func TestDrain_AfterChanges(t *testing.T) {
	tt := newTracked(t)
	tt.usePools("a", "b")
	for _, name := range []string{"a", "b"} {
		tt.add(name, StateIdle, true, 0)
		tt.setPool(name, name)
		tt.gh.known[name] = true
	}
	tt.must(tt.m.Start(context.Background()))
	defer tt.m.Stop()
	tt.must(tt.m.poolMgr.Disable("a"))
	waitFor(t, func() bool { return tt.m.Get("a") == nil })
	tt.want("b", StateIdle, true)
	tt.must(tt.m.poolMgr.Pause())
	waitFor(t, func() bool { return tt.m.Get("b") == nil })
}

func TestDrain_AfterRestart(t *testing.T) {
	tt := newTracked(t)
	tt.usePools("a", "b")
	tt.must(tt.m.poolMgr.Disable("a"))
	tt.must(tt.m.poolMgr.Pause())
	tt.add("r1", StateIdle, true, 0)
	tt.setPool("r1", "b")
	tt.gh.known["r1"] = true

	tt.usePools("a", "b")
	tt.restart(tt.gh)
	tt.must(tt.m.Start(context.Background()))
	defer tt.m.Stop()
	waitFor(t, func() bool { return tt.m.Get("r1") == nil })
	if _, paused := tt.m.poolMgr.Paused(); !paused || tt.m.poolMgr.Get("a").Enabled {
		t.Error("Expected arvm to be paused and pool a disabled")
	}
	for _, warning := range []string{"arvm is paused, so", "The pool is disabled"} {
		if n := strings.Count(tt.log.String(), warning); n != 1 {
			t.Errorf("Expected %q once, got %d", warning, n)
		}
	}
}

// Gitea is asked in the same way, which disables the runner first.
func TestDrain_Gitea(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 42, StateIdle, "online", 0)
	gt.must(gt.m.poolMgr.Pause())
	gt.drain()
	gt.wantGone("r1")
	calls := gt.b.calls.get()
	disable, unregister, remove := slices.Index(calls, "disable 42"), slices.Index(calls, "unregister 42"), slices.Index(calls, "delete")
	if disable < 0 || unregister < disable || remove < unregister {
		t.Errorf("Expected the runner to be disabled, unregistered and deleted, got %v", calls)
	}
}

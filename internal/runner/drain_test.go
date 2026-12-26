package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	// The pause is also logged when it begins
	for warning, want := range map[string]int{"arvm is paused, so": 2, "The pool is disabled": 1} {
		if n := strings.Count(tt.log.String(), warning); n != want {
			t.Errorf("Expected %q %d times, got %d", warning, want, n)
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

// The loop tries again if the provider did not answer, without another change.
func TestDrain_TriesAgain(t *testing.T) {
	tt := newTracked(t)
	tt.usePools("a")
	tt.m.drainInterval = 20 * time.Millisecond
	tt.add("r1", StateIdle, true, 0)
	tt.setPool("r1", "a")
	var asked atomic.Int32
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
		if asked.Add(1) < 3 {
			return "", types.ErrProviderUnavailable
		}
		return types.RemovalDone, nil
	}
	tt.must(tt.m.poolMgr.Pause())
	tt.must(tt.m.Start(context.Background()))
	defer tt.m.Stop()
	waitFor(t, func() bool { return tt.m.Get("r1") == nil })
	if n := asked.Load(); n != 3 {
		t.Errorf("Expected 3 requests, got %d", n)
	}
}

// Many changes cause a round at once and one after a delay.
func TestDrain_ManyChanges(t *testing.T) {
	tt := newTracked(t)
	tt.m.drainInterval, tt.m.drainDelay = time.Hour, 500*time.Millisecond
	tt.add("r1", StateIdle, true, 0)
	var asked atomic.Int32
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
		asked.Add(1)
		return types.RemovalHasJob, nil
	}
	tt.must(tt.m.poolMgr.Pause())
	<-tt.m.poolMgr.Closed() // The first round is not about a change
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tt.m.drainLoop(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, func() bool { return asked.Load() == 1 })
	for start := time.Now(); time.Since(start) < 200*time.Millisecond; {
		tt.must(tt.m.poolMgr.Resume())
		tt.must(tt.m.poolMgr.Pause())
	}
	// The round at once may have come while arvm was not paused
	if n := asked.Load(); n > 2 {
		t.Errorf("Expected at most one round at once, got %d", n-1)
	}
	before := asked.Load()
	waitFor(t, func() bool { return asked.Load() == before+1 })
	time.Sleep(700 * time.Millisecond)
	if n := asked.Load(); n != before+1 {
		t.Errorf("Expected one round after the delay, got %d", n-before)
	}
}

// Stopping does not wait for the delay between rounds.
func TestDrain_StopDuringDelay(t *testing.T) {
	tt := newTracked(t)
	tt.usePools("a")
	tt.m.drainDelay = time.Hour
	tt.must(tt.m.Start(context.Background()))
	for range 2 {
		tt.must(tt.m.poolMgr.Pause())
		waitFor(t, func() bool { return len(tt.m.poolMgr.Closed()) == 0 })
		tt.must(tt.m.poolMgr.Resume())
	}
	stopped := make(chan struct{})
	go func() { tt.m.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Expected the manager to stop")
	}
}

// After arvm resumed, the rest of a round is left out.
func TestDrain_ResumedDuringRound(t *testing.T) {
	tt := newTracked(t)
	for _, name := range []string{"r1", "r2"} {
		tt.add(name, StateIdle, true, 0)
	}
	tt.add("new", StateProvisioning, false, 0)
	tt.must(tt.m.poolMgr.Pause())
	tt.must(tt.m.poolMgr.Resume())
	tt.m.removeUnregistered("new") // It was listed before
	tt.m.wg.Wait()
	tt.want("new", StateProvisioning, true)

	tt.must(tt.s.DeleteRunner("new"))
	tt.must(tt.m.poolMgr.Pause())
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
		return types.RemovalDone, tt.m.poolMgr.Resume()
	}
	tt.drain()
	tt.wantCalls("remove", 1)
	tt.wantCalls("delete", 1)
}

// The next start deletes the runner.
func TestCreateRunner_PoolClosedAndStopped(t *testing.T) {
	tt := newTracked(t)
	tt.must(tt.m.poolMgr.Pause())
	tt.m.Stop()
	tt.m.mu.Lock()
	tt.m.stopped = true
	tt.m.mu.Unlock()
	for range cap(tt.m.provisionSem) {
		tt.m.provisionSem <- struct{}{} // The setup must see that arvm stops
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id, err := tt.m.CreateRunner(ctx, "test-pool", nil)
	tt.must(err)
	tt.m.wg.Wait()
	if r := tt.m.Get(id); r == nil || r.State != StatePending {
		t.Errorf("Expected the runner to be left for the next start, got %+v", r)
	}
	tt.wantCalls("delete", 0)
}

func TestDiscardRegistration_HasJob(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateRegistering, true, 0)
	answer := types.RemovalHasJob
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return answer, nil }
	id := func() int64 {
		r, err := tt.s.GetRunner("r1")
		tt.must(err)
		return r.GitHubRunnerID.Int64
	}
	tt.m.discardRegistration(context.Background(), "r1", "r1", config.ProviderGitHub, 42)
	if id() != 42 || !strings.Contains(tt.log.String(), "Failed to deregister a runner") {
		t.Errorf("Expected the registration to be kept and logged, got %d, %s", id(), tt.log)
	}
	answer = types.RemovalDone
	tt.m.discardRegistration(context.Background(), "r1", "r1", config.ProviderGitHub, 42)
	if id() != 0 {
		t.Error("Expected no registration")
	}
}

// The loop also repeats the warning about a pause.
func TestDrain_RemindsOfPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tt := newTracked(t)
		tt.m.drainInterval = time.Hour
		tt.usePools("a") // Uses the log of the test
		tt.must(tt.m.poolMgr.Pause())
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { tt.m.drainLoop(ctx); close(done) }()
		for day := 1; day <= 2; day++ {
			if n := strings.Count(tt.log.String(), "arvm is paused"); n != day {
				t.Errorf("Expected %d warnings on day %d, got %d", day, day, n)
			}
			time.Sleep(24*time.Hour + time.Minute)
		}
		cancel()
		<-done
	})
}

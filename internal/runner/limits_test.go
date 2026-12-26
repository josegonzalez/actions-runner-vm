package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// long is the limit of the steps that a test does not check.
const long = time.Minute

// hang blocks until its context ends, as a command does that hangs.
func hang(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("signal: killed: %w", ctx.Err())
	case <-time.After(long):
		return errors.New("expected a time limit")
	}
}

// hangIn makes the command that runs a script hang.
func (tt *tracked) hangIn(script string) {
	tt.b.onExec = func(ctx context.Context, s string) error {
		if s == script {
			return hang(ctx)
		}
		return nil
	}
}

// slow limits the network of the pool's runners, which can have a setup script.
func (tt *tracked) slow(setupScript string) {
	p := tt.m.poolMgr.Get("test-pool").Config
	p.Instance.NetworkMbitPerSecond, p.Instance.SetupScript = 1, setupScript
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
}

func (tt *tracked) wantMessage(id, want string) {
	tt.Helper()
	if r := tt.m.Get(id); r == nil || r.ErrorMessage != want {
		tt.Errorf("Expected the error %q, got %+v", want, r)
	}
}

func TestDefaultLimits(t *testing.T) {
	want := limits{create: 30 * time.Minute, ready: 5 * time.Minute, install: 30 * time.Minute, setup: 30 * time.Minute, connect: 2 * time.Minute, remove: 5 * time.Minute, late: 30 * time.Minute}
	if got := newTracked(t).m.limits; got != want {
		t.Errorf("Expected %+v, got %+v", want, got)
	}
}

func TestSetupLimits(t *testing.T) {
	const limit = 50 * time.Millisecond
	const slowNetwork = " (the pool limits its runners with instance.network_mbit_per_second: 1, which also slows down their setup)"
	short := limits{create: long, ready: long, install: long, connect: long, remove: long, late: long}
	for _, tc := range []struct {
		name  string
		setup func(tt *tracked)
		want  string
	}{
		{"create", func(tt *tracked) {
			tt.m.limits.create = limit
			tt.b.onCreate = func(ctx context.Context, _ string) error { return hang(ctx) }
		}, "failed to create instance: took longer than 50ms"},
		{"ready", func(tt *tracked) {
			tt.m.limits.ready = limit
			tt.b.onReady = hang
		}, "instance not ready: took longer than 50ms"},
		{"create until ready", func(tt *tracked) {
			tt.m.limits.create = limit
			tt.b.onReady = hang
		}, "instance not ready: took longer than 50ms"},
		{"install", func(tt *tracked) {
			tt.m.limits.install = limit
			tt.hangIn(installScript)
		}, "failed to install runner: took longer than 50ms"},
		{"install Docker", func(tt *tracked) {
			tt.m.limits.install = limit
			nested := tt.m.poolMgr.Get("test-pool").Config
			nested.Instance.Nested = true
			tt.m.poolMgr = pool.NewManager([]config.PoolConfig{nested}, tt.s, tt.m.log)
			tt.hangIn(dockerInstallScript)
		}, "failed to install runner: took longer than 50ms"},
		{"install with a slow network", func(tt *tracked) {
			tt.m.limits.install = limit
			tt.slow("")
			tt.hangIn(installScript)
		}, "failed to install runner: took longer than 50ms" + slowNetwork},
		{"setup script with a slow network", func(tt *tracked) {
			tt.m.limits.setup = limit
			script := filepath.Join(tt.TempDir(), "setup")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o600); err != nil {
				tt.Fatal(err)
			}
			tt.slow(script)
			tt.hangIn(setupScript)
		}, "setup script took longer than 50ms" + slowNetwork},
		{"start with a slow network", func(tt *tracked) {
			tt.m.limits.install = limit
			tt.slow("")
			tt.answer(types.RemovalDone, nil)
			tt.hangIn(startScript)
		}, "failed to start runner: took longer than 50ms" + slowNetwork},
		{"start", func(tt *tracked) {
			tt.m.limits.install = limit
			tt.answer(types.RemovalDone, nil)
			tt.hangIn(startScript)
		}, "failed to start runner: took longer than 50ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, tt *connectionTest) {
				tt.m.limits = short
				tc.setup(tt.tracked)
				start := time.Now()
				id := tt.start()
				tt.m.wg.Wait()
				wantTook(t, start, limit)
				tt.want(id, StateFailed, false)
				tt.wantMessage(id, tc.want)
				tt.wantFailures(1) // Also checks that the pool backs off
				tt.wantCalls("delete", 1)
			})
		})
	}

	t.Run("register", func(t *testing.T) {
		testConnection(t, func(t *testing.T, tt *connectionTest) {
			tt.m.limits.install = limit
			// Without it, the limits of the installation and the request end at the same time
			tt.b.onExec = func(context.Context, string) error { time.Sleep(time.Millisecond); return nil }
			start := time.Now()
			id, err := tt.m.CreateRunner(context.Background(), "test-pool", func(ctx context.Context, _ string) (*types.JITConfig, error) {
				return nil, hang(ctx)
			})
			if err != nil {
				t.Fatal(err)
			}
			tt.m.wg.Wait()
			wantTook(t, start, limit)
			tt.want(id, StateFailed, false)
			tt.wantMessage(id, "failed to register runner: took longer than 50ms")
			tt.wantFailures(1)
		})
	})
}

// settingsBackend applies some settings.
type settingsBackend struct {
	types.Backend
	settings []types.InstanceSetting
}

func (b *settingsBackend) InstanceSettings() []types.InstanceSetting { return b.settings }

// Only an error about a time limit names the limits of the speed, and only those that
// the backend applies.
func TestExplainTimeLimit(t *testing.T) {
	limits, ignores := &settingsBackend{settings: []types.InstanceSetting{types.SettingDiskMBPerSecond, types.SettingNetworkMbitPerSecond}}, &settingsBackend{}
	both := config.InstanceConfig{DiskMBPerSecond: 5, NetworkMbitPerSecond: 1}
	late := types.TimeLimit(errTest)
	const start, end = " (the pool limits its runners with ", ", which also slows down their setup)"
	const disk, network = "instance.disk_mb_per_second: 5", "instance.network_mbit_per_second: 1"
	for _, tc := range []struct {
		err      error
		b        types.Backend
		instance config.InstanceConfig
		want     string
	}{
		{late, limits, both, start + disk + " and " + network + end},
		{fmt.Errorf("step: %w", late), limits, config.InstanceConfig{NetworkMbitPerSecond: 1}, start + network + end},
		{late, limits, config.InstanceConfig{DiskMBPerSecond: 5}, start + disk + end},
		{late, limits, config.InstanceConfig{CPUs: 1}, ""},
		{late, ignores, both, ""},
		{errTest, limits, both, ""},
	} {
		got := explainTimeLimit(tc.err, tc.b, tc.instance)
		if got.Error() != tc.err.Error()+tc.want || !errors.Is(got, errTest) {
			t.Errorf("Expected %q, got %q", tc.err.Error()+tc.want, got)
		}
	}
	if err := explainTimeLimit(nil, limits, both); err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
}

// An error with another cause keeps its text.
func TestLimitError(t *testing.T) {
	m := newTracked(t).m
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended, cancelEnded := context.WithTimeout(ctx, 0)
	defer cancelEnded()
	<-ended.Done()
	if err := m.limitError(ctx, ctx, time.Second, "r1", errTest); err != errTest {
		t.Errorf("Expected the error before the limit, got %v", err)
	}
	if err := m.limitError(ctx, ended, time.Second, "r1", nil); err != nil {
		t.Errorf("Expected success at the limit to count, got %v", err)
	}
	if err := m.limitError(ctx, ended, time.Second, "r1", errTest); !errors.Is(err, errTest) || !errors.Is(err, types.ErrTimeLimit) || !strings.HasPrefix(err.Error(), "took longer than 1s: ") {
		t.Errorf("Expected the limit and the error, got %v", err)
	}
	cancel()
	if err := m.limitError(ctx, ended, time.Second, "r1", errTest); err != errTest {
		t.Errorf("Expected the error if arvm stops, got %v", err)
	}
}

// wantFullLimit checks that a step has its whole limit left after start.
func wantFullLimit(t *testing.T, ctx context.Context, start time.Time, limit time.Duration) {
	t.Helper()
	deadline, ok := ctx.Deadline()
	if left := deadline.Sub(start); !ok || left < limit || left > limit+long/2 {
		t.Errorf("Expected a limit of %s, got %v, %s", limit, ok, left)
	}
}

// Waiting for a base does not count.
func TestInstallLimitWithoutWaitForBase(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.m.limits.create, bt.m.limits.install = 20*time.Millisecond, long
	var built time.Time
	bt.b.onBuild = func(context.Context) (*types.ExecResult, error) {
		time.Sleep(200 * time.Millisecond)
		built = time.Now()
		return &types.ExecResult{}, nil
	}
	id, err := bt.m.CreateRunner(context.Background(), "p1", func(ctx context.Context, name string) (*types.JITConfig, error) {
		wantFullLimit(t, ctx, built, long)
		return bt.jit(ctx, name)
	})
	if err != nil {
		t.Fatal(err)
	}
	bt.m.wg.Wait()
	bt.wantState(id, StateIdle, "")
}

// The limits only start once a runner has its place, and each has its own time.
func TestWaitingForPlaceDoesNotCount(t *testing.T) {
	bt := newBaseTest(t, baseOptions{concurrency: 1, maxAges: map[string]time.Duration{}})
	bt.m.limits.create, bt.m.limits.install = long, 2*long
	before := time.Now()
	bt.b.onCreate = func(ctx context.Context, _ string) error {
		wantFullLimit(t, ctx, before, long)
		time.Sleep(50 * time.Millisecond)
		return nil
	}
	jit := func(ctx context.Context, name string) (*types.JITConfig, error) {
		wantFullLimit(t, ctx, before.Add(50*time.Millisecond), 2*long)
		time.Sleep(50 * time.Millisecond)
		before = time.Now() // The next runner waits for this one
		return bt.jit(ctx, name)
	}
	var ids []string
	for range 3 {
		id, err := bt.m.CreateRunner(context.Background(), "p1", jit)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	bt.m.wg.Wait()
	for _, id := range ids {
		bt.wantState(id, StateIdle, "")
	}
}

// A runner that was started when the limit was reached may have a job.
func TestLimitAfterRegistration(t *testing.T) {
	t.Run("job started", func(t *testing.T) {
		testConnection(t, func(t *testing.T, tt *connectionTest) {
			tt.m.limits.install = 50 * time.Millisecond
			tt.b.onStart = func() {
				runners, _ := tt.s.ListRunners("", "")
				tt.jobStarted(runners[0].ID)
			}
			tt.hangIn(startScript)
			id := tt.start()
			tt.m.wg.Wait()
			tt.want(id, StateBusy, true)
			tt.wantCalls("delete", 0)
			tt.wantFailures(0)
		})
	})
	for _, a := range answers {
		t.Run(a.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, tt *connectionTest) {
				tt.m.limits.install = 50 * time.Millisecond
				tt.hangIn(startScript)
				tt.gh.onRemove = func(ctx context.Context, _ string) (types.Removal, error) {
					if ctx.Err() != nil {
						t.Error("Expected GitHub to be asked without the limit that was reached")
					}
					tt.wantCalls("delete", 0)
					return a.answer, a.err
				}
				id := tt.start()
				tt.m.wg.Wait()
				tt.want(id, a.state, a.instance)
				tt.wantFailures(a.failures)
			})
		})
	}
}

func TestDeletionLimit(t *testing.T) {
	tt := newTracked(t)
	tt.m.limits.remove = 50 * time.Millisecond
	tt.b.onDelete = func(ctx context.Context, _ string) error { return hang(ctx) }
	tt.add("r1", StateIdle, false, 0)
	err := tt.m.Delete(context.Background(), "r1")
	if err == nil || err.Error() != "failed to delete instance: took longer than 50ms" {
		t.Errorf("Expected the limit, got %v", err)
	}
	tt.want("r1", StateTerminating, true)

	tt.b.onDelete = nil
	later(tt.m, 6*time.Minute)
	tt.check()
	tt.wantGone("r1")
}

// Waiting for other deletions does not count.
func TestDeletionLimitWithoutWait(t *testing.T) {
	tt := newTracked(t)
	tt.m.limits.remove = long
	var mu sync.Mutex
	var ended []time.Time
	tt.b.onDelete = func(ctx context.Context, _ string) error {
		mu.Lock()
		if n := len(ended); n > 0 && len(tt.b.calls.get()) > deletionsPerBackend {
			wantFullLimit(t, ctx, ended[0], long)
		}
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		ended = append(ended, time.Now())
		return nil
	}
	for i := range 2 * deletionsPerBackend {
		id := fmt.Sprintf("r%02d", i)
		tt.add(id, StateIdle, false, 0)
		if _, err := tt.m.startDelete(id); err != nil {
			t.Fatal(err)
		}
	}
	tt.m.wg.Wait()
	for i := range 2 * deletionsPerBackend {
		tt.wantGone(fmt.Sprintf("r%02d", i))
	}
}

func TestCleanupHasItsOwnLimit(t *testing.T) {
	tt := newTracked(t)
	tt.m.limits.install = 50 * time.Millisecond
	tt.hangIn(installScript)
	checked := 0
	check := func(ctx context.Context) {
		checked++
		if ctx.Err() != nil {
			t.Error("Expected a context that has not ended")
		}
	}
	tt.b.onLogs = check
	tt.b.onDelete = func(ctx context.Context, _ string) error { check(ctx); return nil }
	id := tt.start()
	tt.m.wg.Wait()
	tt.want(id, StateFailed, false)
	if checked != 2 {
		t.Errorf("Expected the console log and the deletion, got %v", tt.b.calls.get())
	}
}

// A server can go on with a creation after its command was stopped, so an instance
// that does not exist yet is not forgotten.
func TestInstanceAppearsAfterLimit(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		t.Run(fmt.Sprintf("by hand=%v", byHand), func(t *testing.T) {
			tt := newTracked(t)
			tt.m.limits.create = 50 * time.Millisecond
			tt.b.onCreate = func(ctx context.Context, _ string) error { return hang(ctx) }
			tt.b.getErr = types.ErrInstanceNotFound
			id := tt.start()
			tt.m.wg.Wait()
			tt.want(id, StateFailed, true)
			tt.wantCalls("delete", 0)
			state := StateFailed
			if byHand {
				state = StateTerminating
				if err := tt.m.Delete(context.Background(), id); !errors.Is(err, ErrDeleting) {
					t.Errorf("Expected ErrDeleting, got %v", err)
				}
			}
			later(tt.m, 6*time.Minute)
			tt.check()
			tt.want(id, state, true)

			tt.b.getErr = nil // It appears
			later(tt.m, 12*time.Minute)
			tt.check()
			tt.wantCalls("delete", 1)
			if byHand {
				tt.wantGone(id)
			} else {
				tt.want(id, StateFailed, false)
			}
			if len(tt.m.mayAppear) > 0 {
				t.Errorf("Expected nothing to be left in memory, got %v", tt.m.mayAppear)
			}
		})
	}
	t.Run("never", func(t *testing.T) {
		tt := newTracked(t)
		tt.m.limits.create = 50 * time.Millisecond
		tt.b.onCreate = func(ctx context.Context, _ string) error { return hang(ctx) }
		tt.b.getErr = types.ErrInstanceNotFound
		id := tt.start()
		tt.m.wg.Wait()
		later(tt.m, 31*time.Minute)
		tt.check()
		tt.want(id, StateFailed, false)
	})
}

// An instance that waits for cloud-init is deleted at once, and its creation ends.
func TestDeleteWhileCloudInitRuns(t *testing.T) {
	tt := newTracked(t)
	tt.m.limits.create = long
	deleted, returned := make(chan struct{}), make(chan struct{})
	tt.b.onDelete = func(context.Context, string) error {
		if tt.b.calls.count("delete") == 1 {
			close(deleted)
		} else {
			select {
			case <-returned:
			default:
				t.Error("Expected the second deletion to wait until the creation has ended")
			}
		}
		return nil
	}
	tt.b.onCreate = func(ctx context.Context, name string) error {
		r, _ := tt.s.GetRunnerByName(name)
		if _, err := tt.m.startDelete(r.ID); err != nil {
			t.Error(err)
		}
		<-ctx.Done()
		<-deleted
		time.Sleep(20 * time.Millisecond)
		tt.want(r.ID, StateTerminating, true) // The first deletion does not drop the record
		close(returned)
		return ctx.Err()
	}
	start := time.Now()
	id := tt.start()
	tt.m.wg.Wait()
	tt.wantGone(id)
	tt.wantFailures(0)
	tt.wantCalls("delete", 2)
	if took := time.Since(start); took > long/2 {
		t.Errorf("Expected the creation to be canceled, took %s", took)
	}
}

// A creation whose instance does not run yet goes on, since it could not be stopped
// for sure.
func TestDeleteBeforeInstanceRuns(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(fmt.Sprintf("exists=%v", exists), func(t *testing.T) {
			tt := newTracked(t)
			tt.m.earlyDeleteInterval = time.Millisecond
			if exists {
				tt.b.onGet = func() (types.InstanceStatus, error) { return types.StatusStarting, nil }
			} else {
				tt.b.getErr = types.ErrInstanceNotFound
			}
			tt.b.onCreate = func(ctx context.Context, name string) error {
				r, _ := tt.s.GetRunnerByName(name)
				if _, err := tt.m.startDelete(r.ID); err != nil {
					t.Error(err)
				}
				time.Sleep(50 * time.Millisecond)
				if ctx.Err() != nil {
					t.Error("Expected the creation to go on")
				}
				tt.want(r.ID, StateTerminating, true)
				tt.wantCalls("delete", 0)
				return nil
			}
			id := tt.start()
			tt.m.wg.Wait()
			tt.wantGone(id)
			tt.wantCalls("delete", 1)
		})
	}
}

// The wait for a creation ends when arvm stops, even if the creation does not.
func TestStopEndsWaitForCreation(t *testing.T) {
	tt := newTracked(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tt.m.ctx = ctx
	tt.b.getErr = types.ErrInstanceNotFound
	creating, release := make(chan string, 1), make(chan struct{})
	tt.b.onCreate = func(_ context.Context, name string) error {
		creating <- name
		<-release
		return nil
	}
	id := tt.start()
	<-creating
	d, err := tt.m.startDelete(id)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-d.done:
		if !errors.Is(d.err, context.Canceled) {
			t.Errorf("Expected the deletion to be canceled, got %v", d.err)
		}
	case <-time.After(20 * time.Second):
		t.Error("Expected the deletion to end")
	}
	tt.want(id, StateTerminating, true)
	close(release)
	tt.m.wg.Wait()
	tt.want(id, StateTerminating, true)
}

// A runner can change while its provider looks for it.
func TestUnknownRunnerThatJustChangedIsKept(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateIdle, true, time.Hour)
	tt.gh.onExists = func(context.Context, string) (bool, error) {
		tt.jobStarted("r1")
		return false, nil
	}
	tt.check()
	tt.want("r1", StateBusy, true)
	tt.wantCalls("delete", 0)

	later(tt.m, 3*time.Minute)
	tt.gh.onExists = nil
	tt.check()
	tt.wantGone("r1")
}

// During an outage, only runners whose check is due lead to a warning.
func TestSkippedRunnersAreOnlyWarnedAboutWhenDue(t *testing.T) {
	tt := newTracked(t)
	tt.answer("", errUnreachable)
	tt.add("a", StateFailed, true, 6*time.Minute)
	tt.add("due", StateFailed, true, 6*time.Minute)
	tt.add("recent", StateFailed, true, time.Minute)
	tt.add("recent-too", StateTerminating, true, time.Minute)
	tt.check()
	tt.wantCalls("remove", 1)
	tt.wantWarnings("due", 1)
	tt.wantWarnings("recent", 0)
	tt.wantWarnings("recent-too", 0)
	later(tt.m, 6*time.Minute)
	tt.check()
	tt.wantWarnings("recent", 1)
	tt.wantWarnings("recent-too", 1)
}

// A clone that was stopped at its limit is not forgotten either.
func TestCloneAppearsAfterLimit(t *testing.T) {
	testBase(t, baseOptions{pools: []config.PoolConfig{clonePool("p1", "b1")}}, func(t *testing.T, bt *baseTest) {
		bt.b.add(bt.base(0))
		bt.m.bases.limits.clone = 200 * time.Millisecond
		var clone string
		bt.b.onClone = func(ctx context.Context, _, name string) error { clone = name; return hang(ctx) }
		start := time.Now()
		r := bt.run("p1")
		wantTook(t, start, 200*time.Millisecond)
		bt.wantState(r.ID, StateFailed, "failed to clone")
		if got := bt.m.Get(r.ID); got.InstanceID != clone {
			t.Errorf("Expected the instance to be tracked, got %+v", got)
		}
		bt.b.add(clone)
		later(bt.m, 6*time.Minute)
		bt.m.check(context.Background())
		bt.m.wg.Wait()
		if bt.b.has(clone) {
			t.Error("Expected the late clone to be deleted")
		}
	})
}

// The usual case: the instance runs some time after its runner was deleted.
func TestDeleteOnceInstanceRuns(t *testing.T) {
	tt := newTracked(t)
	tt.m.earlyDeleteInterval = time.Millisecond
	looks := 0
	tt.b.onGet = func() (types.InstanceStatus, error) {
		if looks++; looks < 4 {
			return types.StatusStarting, nil
		}
		return types.StatusRunning, nil
	}
	tt.b.onCreate = func(ctx context.Context, name string) error {
		r, _ := tt.s.GetRunnerByName(name)
		if _, err := tt.m.startDelete(r.ID); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
			t.Error("Expected the creation to be canceled once the instance runs")
		}
		return ctx.Err()
	}
	id := tt.start()
	tt.m.wg.Wait()
	tt.wantGone(id)
	if n := tt.b.calls.count("delete"); n < 2 {
		t.Errorf("Expected another deletion after the creation, got %d", n)
	}
}

// Deletions during a creation do not get more places than others.
func TestEarlyDeletionWaitsForSlot(t *testing.T) {
	tt := newTracked(t)
	tt.b.onGet = func() (types.InstanceStatus, error) { return types.StatusRunning, nil }
	release := make(chan struct{})
	tt.b.onDelete = func(context.Context, string) error { <-release; return nil }
	for i := range deletionsPerBackend {
		id := fmt.Sprintf("r%d", i)
		tt.add(id, StateIdle, false, 0)
		if _, err := tt.s.DB().Exec("UPDATE runners SET backend_type = 'test-backend' WHERE id = ?", id); err != nil {
			t.Fatal(err)
		}
		if _, err := tt.m.startDelete(id); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return tt.b.calls.count("delete") == deletionsPerBackend })
	tt.b.onCreate = func(ctx context.Context, name string) error {
		r, _ := tt.s.GetRunnerByName(name)
		if _, err := tt.m.startDelete(r.ID); err != nil {
			t.Error(err)
		}
		time.Sleep(50 * time.Millisecond)
		tt.wantCalls("delete", deletionsPerBackend)
		close(release)
		return hang(ctx) // Until the early deletion
	}
	id := tt.start()
	tt.m.wg.Wait()
	tt.wantGone(id)
}

// Looking for an instance that may still appear is repeated as often as deletions.
func TestLookingForLateInstanceIsDelayed(t *testing.T) {
	tt := newTracked(t)
	looks := 0
	tt.b.onGet = func() (types.InstanceStatus, error) { looks++; return "", types.ErrInstanceNotFound }
	tt.add("r1", StateFailed, false, 6*time.Minute)
	tt.m.mayAppear["r1"] = time.Now()
	tt.check()
	tt.check()
	if looks != 1 {
		t.Errorf("Expected the second check to wait, got %d attempts", looks)
	}
	tt.want("r1", StateFailed, true)
}

// Nothing can appear late if instances are created without a server.
func TestLocalCreationReachesLimit(t *testing.T) {
	tt := newTracked(t)
	tt.m.limits.create = 50 * time.Millisecond
	tt.b.local = true
	tt.b.onCreate = func(ctx context.Context, _ string) error { return hang(ctx) }
	tt.b.getErr = types.ErrInstanceNotFound
	id := tt.start()
	tt.m.wg.Wait()
	tt.want(id, StateFailed, false)
}

// The client can block without looking at its context. What it returns later is
// dropped.
func TestRegistrationIgnoresContext(t *testing.T) {
	tt := newTracked(t)
	tt.m.limits.install = 50 * time.Millisecond
	release, returned := make(chan struct{}), make(chan struct{})
	id, err := tt.m.CreateRunner(context.Background(), "test-pool", func(context.Context, string) (*types.JITConfig, error) {
		defer close(returned)
		<-release
		return &types.JITConfig{RunnerID: 42, Encoded: "secret"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { defer close(ended); tt.m.wg.Wait() }()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Error("Expected the runner to fail at its limit")
	}
	close(release)
	<-returned
	<-ended
	tt.want(id, StateFailed, false)
	tt.wantMessage(id, "failed to register runner: took longer than 50ms")
	if r := tt.m.Get(id); r.GitHubRunnerID != 0 || strings.Join(tt.m.secrets(id), "") != "" {
		t.Errorf("Expected the late configuration to be dropped, got %+v", r)
	}
}

// The log says what hung, without secrets.
func TestLimitKeepsErrorInLog(t *testing.T) {
	testConnection(t, func(t *testing.T, tt *connectionTest) {
		tt.m.limits.install = 50 * time.Millisecond
		tt.answer(types.RemovalDone, nil)
		tt.b.onExec = func(ctx context.Context, script string) error {
			if script == startScript {
				return fmt.Errorf("output: secret: %w", hang(ctx))
			}
			return nil
		}
		id := tt.start()
		tt.m.wg.Wait()
		tt.wantMessage(id, "failed to start runner: took longer than 50ms")
		if log := tt.log.String(); !strings.Contains(log, "start script failed: output: ******: signal: killed") || strings.Contains(log, "secret") {
			t.Errorf("Expected the masked error in the log, got %s", log)
		}
	})
}

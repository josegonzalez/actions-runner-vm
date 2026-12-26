package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Runners on a backend that does not work are kept, and deleted once it does.
func TestUnavailableBackend(t *testing.T) {
	for _, state := range []State{StateTerminating, StateFailed, StateProvisioning} {
		t.Run(string(state), func(t *testing.T) {
			tt := newTracked(t)
			tt.b.unavailable.Store(true)
			tt.add("r1", state, false, time.Hour)
			tt.startOnce()
			kept := StateTerminating
			if state == StateFailed {
				kept = StateFailed
			}
			tt.want("r1", kept, true)
			if calls := tt.b.calls.get(); len(calls) != 0 {
				t.Errorf("Expected no calls, got %v", calls)
			}
			if strings.Contains(tt.log.String(), `"level":"error"`) {
				t.Errorf("Expected no error in the log, got %s", tt.log)
			}

			tt.restart(tt.gh)
			tt.b.unavailable.Store(false)
			later(tt.m, retryDelay+time.Minute)
			tt.check()
			tt.wantCalls("delete", 1)
			if state != StateFailed { // Its record is kept for a while
				tt.wantGone("r1")
			}
		})
	}
}

// Runners that are left from before an outage take the places of a pool. They must be
// gone soon after the backend works again, although an attempt failed just before.
func TestUnavailableBackend_ReturnsPlaces(t *testing.T) {
	tt := newTracked(t)
	tt.b.unavailable.Store(true)
	tt.add("r1", StateProvisioning, false, 0)
	tt.add("r2", StateFailed, false, 0)
	tt.add("r3", StateTerminating, true, 0)
	tt.add("r4", StateTerminating, false, 0)
	tt.add("gone", StateFailed, false, 0)
	if _, err := tt.s.DB().Exec("UPDATE runners SET instance_id = '' WHERE id = 'gone'"); err != nil {
		t.Fatal(err)
	}
	if err := tt.m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer tt.m.Stop()
	active := func() int {
		usage, err := tt.m.poolMgr.GetUsage("test-pool")
		if err != nil {
			t.Fatal(err)
		}
		return usage.Active
	}
	waitFor(t, func() bool { return strings.Contains(tt.log.String(), "backend b is unavailable") })
	if got := active(); got != 4 {
		t.Errorf("Expected 4 places to be taken, got %d", got)
	}

	tt.b.unavailable.Store(false)
	tt.m.CleanUpBackend(context.Background(), "b")
	waitFor(t, func() bool { return active() == 0 })
	if r := tt.m.Get("gone"); r == nil {
		t.Error("Expected the record of a failed runner without an instance to be kept for a while")
	}
}

// If the provider does not answer just when the backend works again, the next round of
// checks tries again. Another error counts as an attempt.
func TestUnavailableBackend_ProviderOutage(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"outage", errUnreachable, 1},
		{"timeout", context.DeadlineExceeded, 1},
		{"other error", errGitHub, 0},
	} {
		for _, state := range []State{StateTerminating, StateFailed} {
			t.Run(fmt.Sprintf("%s, %s", tc.name, state), func(t *testing.T) {
				tt := newTracked(t)
				tt.add("r1", state, true, 0)
				tt.m.CleanUpBackend(context.Background(), "b")
				tt.answer("", tc.err)
				tt.check()
				tt.wantCalls("remove", 1)
				tt.wantWarnings("r1", 1)
				tt.wantCalls("delete", 0)

				tt.answer(types.RemovalDone, nil)
				tt.check()
				tt.wantCalls("remove", 1+tc.want)
				tt.wantCalls("delete", tc.want)
			})
		}
	}
}

// An attempt to delete a runner can still fail for the outage when the backend works
// again. The next one is due at once then, but not for another reason.
func TestUnavailableBackend_AttemptDuringReturn(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		due  bool
	}{
		{"outage", types.ErrBackendUnavailable, true},
		{"instance may appear", errMayAppear, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := newTracked(t)
			tt.add("r1", StateTerminating, false, 0)
			d := &deletion{done: make(chan struct{})}
			tt.m.deletions["r1"] = d
			tt.m.CleanUpBackend(context.Background(), "b")
			tt.check()
			tt.wantCalls("delete", 0)
			<-tt.m.checkNow
			tt.m.instanceDeleted(context.Background(), "r1", d, tc.err)
			if got := len(tt.m.checkNow) == 1; got != tc.due {
				t.Errorf("Expected another round of checks: %v, got %v", tc.due, got)
			}
			tt.check()
			want := 0
			if tc.due {
				want = 1
			}
			tt.wantCalls("delete", want)
		})
	}
}

func TestUnavailableBackend_DeleteByHand(t *testing.T) {
	tt := newTracked(t)
	tt.b.unavailable.Store(true)
	tt.add("r1", StateIdle, true, time.Hour)
	err := tt.m.Delete(context.Background(), "r1")
	if !errors.Is(err, types.ErrBackendUnavailable) || !strings.Contains(err.Error(), "backend b is unavailable") {
		t.Errorf("Expected an error about the backend, got %v", err)
	}
	tt.want("r1", StateTerminating, true)
	tt.wantCalls("delete", 0)

	tt.b.unavailable.Store(false)
	later(tt.m, retryDelay+time.Minute)
	tt.check()
	tt.wantCalls("delete", 1)
	tt.wantGone("r1")
}

// newSharedTest returns pools on two backends that see the same machines. x does not
// work, and its pool uses another image.
func newSharedTest(t *testing.T) *baseTest {
	t.Helper()
	onX := clonePool("p2", "x")
	onX.Instance.Image = "ubuntu:26.04"
	bt := newBaseTest(t, baseOptions{
		pools:   []config.PoolConfig{clonePool("p1", "y"), onX},
		maxAges: map[string]time.Duration{"x": 7 * day, "y": 7 * day},
	})
	bt.b.unavailable = map[string]bool{"x": true}
	return bt
}

func (bt *baseTest) xWorks() {
	bt.b.mu.Lock()
	defer bt.b.mu.Unlock()
	bt.b.unavailable = nil
}

const (
	unusedBase      = "arvm.base.000000000000.202612251133"
	unfinishedBuild = "arvm.build.000000000000.202612251133"
)

// A backend that does not work must not keep the bases of others from being deleted.
func TestBase_CleanupWithoutBackend(t *testing.T) {
	bt := newSharedTest(t)
	usedByX := types.BasePrefix + bt.hash("p2") + ".202612251133"
	bt.b.add(unusedBase, unfinishedBuild, usedByX, bt.base(0))
	bt.m.bases.cleanup(context.Background())
	for name, want := range map[string]bool{unusedBase: false, unfinishedBuild: false, usedByX: true, bt.base(0): true} {
		if got := bt.b.has(name); got != want {
			t.Errorf("Expected %s to be kept: %v, got %v", name, want, got)
		}
	}
	bt.wantCount("list", 1)
	if strings.Contains(bt.log.String(), `"level":"error"`) {
		t.Errorf("Expected no error in the log, got %s", bt.log)
	}
}

func TestBase_CleanUpBackend(t *testing.T) {
	bt := newSharedTest(t)
	usedByX := types.BasePrefix + bt.hash("p2") + ".202612251133"
	bt.b.add(unusedBase, unfinishedBuild, usedByX)
	bt.xWorks()
	bt.m.CleanUpBackend(context.Background(), "other") // Does not clone
	bt.wantCount("list", 0)
	bt.m.CleanUpBackend(context.Background(), "x")
	if bt.b.has(unusedBase) || bt.b.has(unfinishedBuild) || !bt.b.has(usedByX) {
		t.Errorf("Expected only the base that is used to be kept, got %v", bt.b.recorded("delete"))
	}
}

// Another backend may be building a base when x works again. It sees the same machines.
func TestBase_CleanUpBackendDuringBuild(t *testing.T) {
	bt := newSharedTest(t)
	building, release := make(chan struct{}), make(chan struct{})
	bt.b.onBuild = func(context.Context) (*types.ExecResult, error) {
		close(building)
		<-release
		return &types.ExecResult{}, nil
	}
	id := bt.start(context.Background(), "p1")
	<-building
	bt.b.add(unfinishedBuild)
	bt.xWorks()
	bt.m.CleanUpBackend(context.Background(), "x")
	if deleted := bt.b.recorded("delete"); !slices.Equal(deleted, []string{"delete " + unfinishedBuild}) {
		t.Errorf("Expected only the old build to be deleted, got %v", deleted)
	}
	close(release)
	bt.m.wg.Wait()
	bt.wantState(bt.m.Get(id).ID, StateIdle, "")
	bt.wantCount("seal", 1)
}

// The user data can change once a base is built, but its runner still has to be cloned.
func TestBase_CleanUpBackendKeepsNewBase(t *testing.T) {
	bt := newSharedTest(t)
	bt.run("p1")
	built := bt.base(0)
	bt.m.bases.maxAges = map[string]time.Duration{"x": 7 * day} // No pool that is known uses it
	bt.xWorks()
	bt.m.CleanUpBackend(context.Background(), "x")
	if !bt.b.has(built) {
		t.Error("Expected the base that this arvm has built to be kept")
	}
}

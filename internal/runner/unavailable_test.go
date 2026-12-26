package runner

import (
	"context"
	"errors"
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

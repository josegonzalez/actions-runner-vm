package dispatcher

import (
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

func TestPause(t *testing.T) {
	d, f, poolMgr, g := setup(t, 100,
		config.PoolConfig{Name: "a", MaxRunners: 2, MinRunners: 1},
		config.PoolConfig{Name: "b", MaxRunners: 2},
	)
	wantCapacity := func(want int) {
		t.Helper()
		if got, err := d.Capacity(g); err != nil || got != want {
			t.Errorf("Expected capacity %d, got %d, %v", want, got, err)
		}
	}
	addRunner(t, f, "r1", "b", "busy")
	if err := poolMgr.Disable("a"); err != nil {
		t.Fatal(err)
	}
	wantCapacity(2)

	if err := poolMgr.Pause(); err != nil {
		t.Fatal(err)
	}
	converge(t, d, g, Demand{Assigned: 3, Running: 1})
	expectCreated(t, f)
	wantCapacity(0)
	if got := d.GetQueueSize(); got != 2 {
		t.Errorf("Expected 2 waiting jobs, got %d", got)
	}

	// The disabled pool stays so
	if err := poolMgr.Resume(); err != nil {
		t.Fatal(err)
	}
	converge(t, d, g, Demand{Assigned: 3, Running: 1})
	expectCreated(t, f, "b")
	wantCapacity(2)
}

// Jobs on a backend that does not work count for the capacity, but not during a pause.
func TestPause_BackendUnavailable(t *testing.T) {
	d, f, poolMgr, g := setup(t, 100, config.PoolConfig{Name: "a", MaxRunners: 2})
	poolMgr.WatchBackends(func(string) bool { return false })
	addRunner(t, f, "r1", "a", "busy")
	if got, err := d.Capacity(g); err != nil || got != 1 {
		t.Errorf("Expected capacity 1, got %d, %v", got, err)
	}
	if err := poolMgr.Pause(); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Capacity(g); err != nil || got != 0 {
		t.Errorf("Expected capacity 0, got %d, %v", got, err)
	}
}

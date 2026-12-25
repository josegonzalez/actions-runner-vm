package dispatcher

import (
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

func TestPoolDisabledInConfiguration(t *testing.T) {
	d, f, poolMgr, g := setup(t, 100,
		config.PoolConfig{Name: "a", MaxRunners: 2, MinRunners: 1, Enabled: new(false)},
		config.PoolConfig{Name: "b", MaxRunners: 2},
	)
	expectCapacity := func(want int) {
		t.Helper()
		got, err := d.Capacity(g)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("Expected capacity %d, got %d", want, got)
		}
	}

	converge(t, d, g, Demand{Assigned: 3})
	expectCreated(t, f, "b", "b")
	expectCapacity(2)

	if err := poolMgr.Enable("a"); err != nil {
		t.Fatal(err)
	}
	converge(t, d, g, Demand{Assigned: 3})
	expectCreated(t, f, "b", "b", "a", "a")
	expectCapacity(4)
}

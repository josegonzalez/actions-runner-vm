package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// fakeCreator saves runners to the store as the runner manager does.
type fakeCreator struct {
	store   *store.Store
	created []string
	err     error
}

func (f *fakeCreator) CreateRunner(ctx context.Context, poolName string, jit types.JITConfigurer) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	id := fmt.Sprintf("new-%d", len(f.created))
	f.created = append(f.created, poolName)
	return id, f.store.CreateRunner(&store.Runner{ID: id, Name: id, PoolID: poolName, State: "pending"})
}

var labels = []string{"self-hosted", "linux"}

func setup(t *testing.T, maxRunners int, pools ...config.PoolConfig) (*Dispatcher, *fakeCreator, *pool.Manager, pool.Group) {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	for i := range pools {
		pools[i].Labels = labels
	}
	log := logging.New("error")
	poolMgr := pool.NewManager(pools, s, log)
	creator := &fakeCreator{store: s}
	return New(maxRunners, creator, poolMgr, log), creator, poolMgr, poolMgr.Groups()[0]
}

func addRunner(t *testing.T, f *fakeCreator, id, poolName, state string) {
	t.Helper()
	if err := f.store.CreateRunner(&store.Runner{ID: id, Name: id, PoolID: poolName, State: state}); err != nil {
		t.Fatal(err)
	}
}

func converge(t *testing.T, d *Dispatcher, g pool.Group, demand Demand) {
	t.Helper()
	if err := d.Converge(context.Background(), g, demand, nil); err != nil {
		t.Fatal(err)
	}
}

func expectCreated(t *testing.T, f *fakeCreator, want ...string) {
	t.Helper()
	if !slices.Equal(f.created, want) {
		t.Errorf("Expected runners in %v, got %v", want, f.created)
	}
}

func TestConvergeCreatesOnlyMissingRunners(t *testing.T) {
	d, f, _, g := setup(t, 100, config.PoolConfig{Name: "a", MaxRunners: 10})

	converge(t, d, g, Demand{Assigned: 2})
	converge(t, d, g, Demand{Assigned: 2})
	expectCreated(t, f, "a", "a")

	converge(t, d, g, Demand{Assigned: 3})
	expectCreated(t, f, "a", "a", "a")
}

func TestConvergeKeepsProvidersApart(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	log := logging.New("error")
	poolMgr := pool.NewManager([]config.PoolConfig{
		{Name: "on-github", Provider: "github", Labels: []string{"gitea:linux"}, MaxRunners: 10},
		{Name: "on-gitea", Provider: "gitea", Labels: []string{"linux"}, MaxRunners: 10},
	}, s, log)
	f := &fakeCreator{store: s}
	d := New(100, f, poolMgr, log)

	demand := map[string]Demand{
		"github": {Assigned: 1, Running: 1},
		"gitea":  {Assigned: 5, Running: 2},
	}
	groups := poolMgr.Groups()
	if len(groups) != 2 {
		t.Fatalf("Expected 2 groups, got %+v", groups)
	}
	for _, g := range groups {
		converge(t, d, g, demand[g.Provider])
	}
	slices.Sort(f.created)
	expectCreated(t, f, "on-gitea", "on-gitea", "on-gitea", "on-gitea", "on-gitea", "on-github")
	if running, queued := d.GetActiveJobs(), d.GetQueueSize(); running != 3 || queued != 3 {
		t.Errorf("Expected 3 running and 3 queued jobs, got %d and %d", running, queued)
	}
}

func TestConvergeReplacesFailedAndTerminatingRunners(t *testing.T) {
	d, f, _, g := setup(t, 100, config.PoolConfig{Name: "a", MaxRunners: 10})
	addRunner(t, f, "r1", "a", "failed")
	addRunner(t, f, "r2", "a", "terminating")

	converge(t, d, g, Demand{Assigned: 1})
	expectCreated(t, f, "a")
}

func TestConvergeSpreadsByFreeCapacity(t *testing.T) {
	d, f, _, g := setup(t, 100,
		config.PoolConfig{Name: "a", MaxRunners: 2},
		config.PoolConfig{Name: "b", MaxRunners: 2},
	)
	addRunner(t, f, "r1", "a", "busy")

	converge(t, d, g, Demand{Assigned: 9})
	// b has more room at first, then they alternate until both are full
	expectCreated(t, f, "b", "a", "b")
}

func TestConvergeCountsTerminatingAgainstPoolLimit(t *testing.T) {
	d, f, _, g := setup(t, 100, config.PoolConfig{Name: "a", MaxRunners: 1})
	addRunner(t, f, "r1", "a", "terminating")
	if _, err := f.store.DB().Exec("UPDATE runners SET instance_id = 'vm'"); err != nil {
		t.Fatal(err)
	}

	converge(t, d, g, Demand{Assigned: 1})
	expectCreated(t, f)
}

func TestConvergeGlobalLimit(t *testing.T) {
	d, f, _, g := setup(t, 2,
		config.PoolConfig{Name: "a", MaxRunners: 10},
		config.PoolConfig{Name: "b", MaxRunners: 10},
	)
	addRunner(t, f, "r1", "a", "busy")

	converge(t, d, g, Demand{Assigned: 5})
	expectCreated(t, f, "b")
}

func TestConvergeMinRunners(t *testing.T) {
	d, f, _, g := setup(t, 100,
		config.PoolConfig{Name: "a", MaxRunners: 10},
		config.PoolConfig{Name: "b", MaxRunners: 3, MinRunners: 2},
	)

	converge(t, d, g, Demand{})
	expectCreated(t, f, "b", "b")

	// Jobs take the waiting runners, which are replaced
	converge(t, d, g, Demand{Assigned: 1, Running: 1})
	expectCreated(t, f, "b", "b", "a")
}

func TestConvergeSkipsDisabledAndFailingPools(t *testing.T) {
	d, f, poolMgr, g := setup(t, 100,
		config.PoolConfig{Name: "a", MaxRunners: 10, MinRunners: 1},
		config.PoolConfig{Name: "b", MaxRunners: 1},
		config.PoolConfig{Name: "c", MaxRunners: 10},
	)
	if err := poolMgr.Disable("a"); err != nil {
		t.Fatal(err)
	}
	poolMgr.ProvisionFailed("c", "r1")

	converge(t, d, g, Demand{Assigned: 3})
	expectCreated(t, f, "b")
}

func TestConvergeReturnsCreateError(t *testing.T) {
	d, f, _, g := setup(t, 100, config.PoolConfig{Name: "a", MaxRunners: 10})
	f.err = errors.New("boom")
	if err := d.Converge(context.Background(), g, Demand{Assigned: 1}, nil); !errors.Is(err, f.err) {
		t.Errorf("Expected %v, got %v", f.err, err)
	}
}

func TestCapacity(t *testing.T) {
	d, f, poolMgr, g := setup(t, 5,
		config.PoolConfig{Name: "a", MaxRunners: 2},
		config.PoolConfig{Name: "b", MaxRunners: 10},
	)
	expect := func(want int) {
		t.Helper()
		got, err := d.Capacity(g)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("Expected capacity %d, got %d", want, got)
		}
	}

	expect(5) // Global limit
	addRunner(t, f, "r1", "b", "busy")
	expect(5) // Own runners do not reduce it
	addRunner(t, f, "r2", "another-group", "busy")
	expect(4)
	if err := poolMgr.Disable("b"); err != nil {
		t.Fatal(err)
	}
	expect(2)
	if err := poolMgr.Disable("a"); err != nil {
		t.Fatal(err)
	}
	expect(0)
}

func TestJobCounts(t *testing.T) {
	d, _, _, g := setup(t, 100, config.PoolConfig{Name: "a", MaxRunners: 1})
	converge(t, d, g, Demand{Assigned: 5, Running: 2})

	if got := d.GetActiveJobs(); got != 2 {
		t.Errorf("Expected 2 active jobs, got %d", got)
	}
	if got := d.GetQueueSize(); got != 3 {
		t.Errorf("Expected 3 queued jobs, got %d", got)
	}
}

// A backend that does not work gets no runners. Its busy runners still count, since
// GitHub counts their jobs, and its idle ones, since they may well run.
func TestUnavailableBackend(t *testing.T) {
	works := false
	start := func(t *testing.T) (*Dispatcher, *fakeCreator, pool.Group) {
		t.Helper()
		works = false
		d, f, poolMgr, g := setup(t, 100, config.PoolConfig{Name: "on-x", Backend: "x", MaxRunners: 5}, config.PoolConfig{Name: "on-y", Backend: "y", MaxRunners: 5}, config.PoolConfig{Name: "off", Backend: "x", MaxRunners: 5})
		if err := poolMgr.Disable("off"); err != nil {
			t.Fatal(err)
		}
		poolMgr.WatchBackends(func(name string) bool { return works || name == "y" })
		return d, f, g
	}
	wantCapacity := func(t *testing.T, d *Dispatcher, g pool.Group, want int) {
		t.Helper()
		if got, err := d.Capacity(g); err != nil || got != want {
			t.Errorf("Expected a capacity of %d, got %d, %v", want, got, err)
		}
	}

	t.Run("jobs", func(t *testing.T) {
		d, f, g := start(t)
		converge(t, d, g, Demand{Assigned: 7})
		expectCreated(t, f, "on-y", "on-y", "on-y", "on-y", "on-y")
		wantCapacity(t, d, g, 5)

		works = true
		wantCapacity(t, d, g, 10)
		converge(t, d, g, Demand{Assigned: 7})
		expectCreated(t, f, "on-y", "on-y", "on-y", "on-y", "on-y", "on-x", "on-x")
	})
	t.Run("busy runners", func(t *testing.T) {
		d, f, g := start(t)
		for _, id := range []string{"1", "2", "3"} {
			addRunner(t, f, id, "on-x", "busy")
		}
		addRunner(t, f, "4", "on-x", "terminating")
		addRunner(t, f, "5", "off", "busy")
		addRunner(t, f, "6", "off", "idle")
		wantCapacity(t, d, g, 9)
		works = true
		wantCapacity(t, d, g, 10)
	})
	t.Run("idle runner", func(t *testing.T) {
		d, f, g := start(t)
		addRunner(t, f, "1", "on-x", "idle")
		wantCapacity(t, d, g, 5)
		converge(t, d, g, Demand{Assigned: 1})
		expectCreated(t, f)

		// It was offline, so it is being deleted
		if err := f.store.UpdateRunner(&store.Runner{ID: "1", Name: "1", PoolID: "on-x", State: "terminating"}); err != nil {
			t.Fatal(err)
		}
		converge(t, d, g, Demand{Assigned: 1})
		expectCreated(t, f, "on-y")
	})
}

// A backend with too little free disk space gets no runners, also none for min_runners,
// and offers GitHub no places. Its busy runners still count, since GitHub counts their
// jobs, and none of its runners is touched.
func TestLowOnDisk(t *testing.T) {
	low := true
	start := func(t *testing.T, a config.PoolConfig) (*Dispatcher, *fakeCreator, pool.Group) {
		t.Helper()
		low = true
		a.Name, a.Backend = "a", "x"
		d, f, poolMgr, g := setup(t, 100, a, config.PoolConfig{Name: "b", Backend: "y", MaxRunners: 1})
		poolMgr.WatchDisks(func(name string) bool { return low && name == "x" })
		return d, f, g
	}
	wantCapacity := func(t *testing.T, d *Dispatcher, g pool.Group, want int) {
		t.Helper()
		if got, err := d.Capacity(g); err != nil || got != want {
			t.Errorf("Expected a capacity of %d, got %d, %v", want, got, err)
		}
	}

	t.Run("jobs", func(t *testing.T) {
		d, f, g := start(t, config.PoolConfig{MaxRunners: 5})
		wantCapacity(t, d, g, 1)
		converge(t, d, g, Demand{Assigned: 3})
		expectCreated(t, f, "b")

		low = false
		wantCapacity(t, d, g, 6)
		converge(t, d, g, Demand{Assigned: 3})
		expectCreated(t, f, "b", "a", "a")
	})
	t.Run("min_runners", func(t *testing.T) {
		d, f, g := start(t, config.PoolConfig{MaxRunners: 5, MinRunners: 1})
		converge(t, d, g, Demand{})
		expectCreated(t, f)

		low = false
		converge(t, d, g, Demand{})
		expectCreated(t, f, "a")
	})
	t.Run("busy runners", func(t *testing.T) {
		d, f, g := start(t, config.PoolConfig{MaxRunners: 5})
		addRunner(t, f, "1", "a", "busy")
		addRunner(t, f, "2", "a", "busy")
		addRunner(t, f, "3", "a", "idle")
		wantCapacity(t, d, g, 3)
		converge(t, d, g, Demand{Assigned: 3, Running: 2})
		expectCreated(t, f)
		if n, err := f.store.CountActiveRunners("a"); err != nil || n != 3 {
			t.Errorf("Expected the runners of a to stay, got %d, %v", n, err)
		}
	})
}

// Lower limits stop no runner, and higher ones make room for more.
func TestConverge_ChangedLimits(t *testing.T) {
	d, f, pools, g := setup(t, 10, config.PoolConfig{Name: "p", MaxRunners: 1})
	converge(t, d, g, Demand{Assigned: 2})
	if len(f.created) != 1 {
		t.Fatalf("Expected 1 runner, got %d", len(f.created))
	}
	pools.Reload([]config.PoolConfig{{Name: "p", MaxRunners: 2}, {Name: "unknown", MaxRunners: 5}})
	d.SetMaxRunners(1)
	converge(t, d, g, Demand{Assigned: 2})
	if len(f.created) != 1 {
		t.Errorf("Expected the limit of the server to hold, got %d runners", len(f.created))
	}
	d.SetMaxRunners(10)
	converge(t, d, g, Demand{Assigned: 2})
	if len(f.created) != 2 {
		t.Errorf("Expected a second runner, got %d", len(f.created))
	}

	pools.Reload([]config.PoolConfig{{Name: "p", MaxRunners: 1}})
	converge(t, d, g, Demand{Assigned: 2})
	if active, err := pools.ActiveRunners("p"); err != nil || active != 2 || len(f.created) != 2 {
		t.Errorf("Expected both runners to stay and no other, got %d active, %d created, %v", active, len(f.created), err)
	}
	if capacity, err := d.Capacity(g); err != nil || capacity != 1 {
		t.Errorf("Expected a capacity of 1, got %d, %v", capacity, err)
	}
}

func TestKeptRunners(t *testing.T) {
	kept, busy := "kept", "busy"
	for name, tt := range map[string]struct {
		limit    int
		pools    []config.PoolConfig
		runners  [][2]string // Pool and state
		disabled string
		capacity int
		created  int // For one waiting job
	}{
		"only place":       {10, []config.PoolConfig{{Name: "a", MaxRunners: 1}}, [][2]string{{"a", kept}}, "", 0, 0},
		"two places":       {10, []config.PoolConfig{{Name: "a", MaxRunners: 2}}, [][2]string{{"a", kept}}, "", 1, 1},
		"with a busy one":  {10, []config.PoolConfig{{Name: "a", MaxRunners: 2}}, [][2]string{{"a", kept}, {"a", busy}}, "", 1, 0},
		"global limit":     {2, []config.PoolConfig{{Name: "a", MaxRunners: 5}}, [][2]string{{"a", kept}}, "", 1, 1},
		"in another group": {1, []config.PoolConfig{{Name: "a", MaxRunners: 5}}, [][2]string{{"other", kept}}, "", 0, 0},
		"disabled pool":    {10, []config.PoolConfig{{Name: "a", MaxRunners: 2}, {Name: "b", MaxRunners: 2}}, [][2]string{{"a", kept}}, "a", 2, 1},
		"more than allowed": {
			10, []config.PoolConfig{{Name: "a", MaxRunners: 1}, {Name: "b", MaxRunners: 2}}, [][2]string{{"a", kept}, {"a", kept}}, "", 2, 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, f, poolMgr, g := setup(t, tt.limit, tt.pools...)
			running := 0
			for i, r := range tt.runners {
				addRunner(t, f, fmt.Sprintf("r%d", i), r[0], r[1])
				if r[1] == busy {
					running++
				}
			}
			if tt.disabled != "" {
				if err := poolMgr.Disable(tt.disabled); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := d.Capacity(g); err != nil || got != tt.capacity {
				t.Errorf("Expected capacity %d, got %d, %v", tt.capacity, got, err)
			}
			converge(t, d, g, Demand{Assigned: running + 1, Running: running})
			if len(f.created) != tt.created {
				t.Errorf("Expected %d new runners, got %v", tt.created, f.created)
			}
		})
	}
}

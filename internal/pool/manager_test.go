package pool

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func setupTest(t *testing.T) (*Manager, *store.Store) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	pools := []config.PoolConfig{
		{
			Name:       "pool-1",
			Backend:    "backend-1",
			Labels:     []string{"self-hosted", "linux", "x64"},
			MaxRunners: 10,
		},
		{
			Name:       "pool-2",
			Backend:    "backend-2",
			Labels:     []string{"self-hosted", "macos", "arm64"},
			MaxRunners: 5,
			Enabled:    new(false),
		},
	}

	log := logging.New("debug")
	m := NewManager(pools, s, log)
	return m, s
}

func TestNewManager(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	pools := m.List()
	if len(pools) != 2 {
		t.Errorf("Expected 2 pools, got %d", len(pools))
	}
}

func TestStartStop(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	ctx := context.Background()

	if err := m.Start(ctx); err != nil {
		t.Fatalf("Failed to start: %v", err)
	}

	// Start again should be no-op
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Second start failed: %v", err)
	}

	m.Stop()

	// Stop again should be no-op
	m.Stop()
}

func TestGet(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	p := m.Get("pool-1")
	if p == nil {
		t.Fatal("Expected pool-1, got nil")
	}
	if p.Config.Name != "pool-1" {
		t.Errorf("Expected name=pool-1, got %s", p.Config.Name)
	}

	p = m.Get("nonexistent")
	if p != nil {
		t.Error("Expected nil for nonexistent pool")
	}
}

// Pools are read while they are enabled and disabled; run with -race.
func TestConcurrentEnableAndRead(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			_ = m.Enable("pool-1")
			_ = m.Disable("pool-1")
		}
	})
	wg.Go(func() {
		for range 100 {
			if p := m.Get("pool-1"); p != nil && p.Enabled {
				_ = p.Config.Name
			}
			if _, err := m.GetStatus("pool-1"); err != nil {
				t.Errorf("GetStatus: %v", err)
			}
		}
	})
	wg.Wait()
}

func TestEnableDisable(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	// Initially pool-2 is disabled
	p := m.Get("pool-2")
	if p.Enabled {
		t.Error("Expected pool-2 to be disabled initially")
	}

	// Enable
	if err := m.Enable("pool-2"); err != nil {
		t.Fatalf("Failed to enable: %v", err)
	}

	p = m.Get("pool-2")
	if !p.Enabled {
		t.Error("Expected pool-2 to be enabled")
	}

	// Disable
	if err := m.Disable("pool-2"); err != nil {
		t.Fatalf("Failed to disable: %v", err)
	}

	p = m.Get("pool-2")
	if p.Enabled {
		t.Error("Expected pool-2 to be disabled")
	}
}

func TestGroups(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m := NewManager([]config.PoolConfig{
		{Name: "pi-b", Labels: []string{"self-hosted", "linux", "arm64"}},
		{Name: "pi-a", Labels: []string{"ARM64", "Linux", "self-hosted", "linux"}},
		{Name: "x64", Labels: []string{"self-hosted", "linux"}},
	}, s, logging.New("error"))

	groups := m.Groups()
	if len(groups) != 2 {
		t.Fatalf("Expected 2 groups, got %+v", groups)
	}
	if groups[0].Key() != "arm64,linux,self-hosted" || !slices.Equal(groups[0].Pools, []string{"pi-a", "pi-b"}) {
		t.Errorf("Unexpected first group: %+v", groups[0])
	}
	if groups[1].Key() != "linux,self-hosted" || !slices.Equal(groups[1].Pools, []string{"x64"}) {
		t.Errorf("Unexpected second group: %+v", groups[1])
	}

	if err := m.Disable("pi-a"); err != nil {
		t.Fatal(err)
	}
	if configs := m.EnabledConfigs(groups[0]); len(configs) != 1 || configs[0].Name != "pi-b" {
		t.Errorf("Expected only pi-b to be enabled, got %+v", configs)
	}
}

func TestGroups_Providers(t *testing.T) {
	groups := func(pools ...config.PoolConfig) map[string][]string {
		got := make(map[string][]string)
		for _, g := range NewManager(pools, nil, logging.New("error")).Groups() {
			got[g.Provider+"|"+g.Key()] = g.Pools
		}
		return got
	}

	for _, tt := range []struct {
		name  string
		pools []config.PoolConfig
		want  map[string][]string // Pools by provider and key
	}{
		{
			"GitHub",
			[]config.PoolConfig{
				{Name: "a", Labels: []string{"Linux", "x64"}},
				{Name: "b", Provider: "github", Labels: []string{"x64", "linux"}},
			},
			map[string][]string{"github|linux,x64": {"a", "b"}},
		},
		{
			"same labels on both providers",
			[]config.PoolConfig{
				{Name: "a", Provider: "gitea", Labels: []string{"Linux"}},
				{Name: "b", Provider: "gitea", Labels: []string{"linux"}},
				{Name: "c", Provider: "github", Labels: []string{"linux"}},
			},
			map[string][]string{"gitea| gitea:linux": {"a", "b"}, "github|linux": {"c"}},
		},
		{
			"GitHub label that looks like a Gitea key",
			[]config.PoolConfig{
				{Name: "a", Provider: "github", Labels: []string{" gitea:linux"}},
				{Name: "b", Provider: "gitea", Labels: []string{"linux"}},
			},
			map[string][]string{"github|gitea:linux": {"a"}, "gitea| gitea:linux": {"b"}},
		},
	} {
		if got := groups(tt.pools...); !maps.EqualFunc(got, tt.want, slices.Equal) {
			t.Errorf("%s: expected %q, got %q", tt.name, tt.want, got)
		}
	}
}

func TestProvisionBackoff(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	m.ProvisionFailed("pool-1", "r1")
	m.ProvisionFailed("pool-1", "r1")
	if !m.BackingOff("pool-1") || m.BackingOff("pool-2") {
		t.Error("Expected only pool-1 to back off")
	}
	if got := m.retries["pool-1"].delay; got != minBackoff {
		t.Errorf("Expected simultaneous failures to count once, got %s", got)
	}

	for range 10 {
		r := m.retries["pool-1"]
		r.until = time.Now().Add(-time.Second)
		m.retries["pool-1"] = r
		m.ProvisionFailed("pool-1", "r1")
	}
	if got := m.retries["pool-1"].delay; got != maxBackoff {
		t.Errorf("Expected the delay to be capped at %s, got %s", maxBackoff, got)
	}

	m.ProvisionSucceeded("pool-1")
	if m.BackingOff("pool-1") {
		t.Error("Expected success to clear the delay")
	}
}

func TestAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s := setupTest(t)
		defer func() { _ = s.Close() }()
		start := time.Now()
		want := func(want Attempts) {
			t.Helper()
			if got := m.Attempts("pool-1"); got != want {
				t.Errorf("Expected %+v, got %+v", want, got)
			}
		}
		want(Attempts{})
		m.ProvisionFailed("pool-1", "r1")
		m.ProvisionFailed("pool-1", "r2")
		want(Attempts{Failures: 1, First: start, Last: start, Runner: "r2"})
		time.Sleep(minBackoff)
		m.ProvisionFailed("pool-1", "r3")
		want(Attempts{Failures: 2, First: start, Last: start.Add(minBackoff), Runner: "r3"})
		m.ProvisionSucceeded("pool-1")
		want(Attempts{Works: true})
		m.ForgetFailures("pool-1")
		want(Attempts{Works: true})

		m.ProvisionFailed("pool-1", "r4")
		m.ForgetFailures("pool-1")
		want(Attempts{})
		m.ProvisionFailed("pool-1", "r5") // During the delay, which goes on
		start = time.Now()
		want(Attempts{Failures: 1, First: start, Last: start, Runner: "r5"})
		time.Sleep(StaleFailures)
		m.ProvisionFailed("pool-1", "r6")
		start = time.Now()
		want(Attempts{Failures: 1, First: start, Last: start, Runner: "r6"})
		if got := m.Attempts("pool-2"); got != (Attempts{}) {
			t.Errorf("Expected nothing about another pool, got %+v", got)
		}
	})
}

func TestGetStatus(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	// Create some runners
	runners := []struct {
		id    string
		pool  string
		state string
	}{
		{"r1", "pool-1", "idle"},
		{"r2", "pool-1", "busy"},
		{"r3", "pool-1", "pending"},
	}

	for _, r := range runners {
		if err := s.CreateRunner(&store.Runner{
			ID:          r.id,
			Name:        r.id,
			PoolID:      r.pool,
			BackendType: "orbstack",
			State:       r.state,
		}); err != nil {
			t.Fatal(err)
		}
	}

	status, err := m.GetStatus("pool-1")
	if err != nil {
		t.Fatalf("Failed to get status: %v", err)
	}

	if status.Name != "pool-1" {
		t.Errorf("Expected name=pool-1, got %s", status.Name)
	}
	if status.TotalRunners != 3 {
		t.Errorf("Expected 3 total runners, got %d", status.TotalRunners)
	}
	if status.IdleRunners != 1 {
		t.Errorf("Expected 1 idle runner, got %d", status.IdleRunners)
	}
	if status.BusyRunners != 1 {
		t.Errorf("Expected 1 busy runner, got %d", status.BusyRunners)
	}

	// Nonexistent pool
	status, err = m.GetStatus("nonexistent")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if status != nil {
		t.Error("Expected nil status for nonexistent pool")
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestSnapshot(t *testing.T) {
	m := NewManager([]config.PoolConfig{{Name: "b"}, {Name: "a"}}, newStore(t), logging.New("error"))
	pools := m.Snapshot()
	if len(pools) != 2 || pools[0].Config.Name != "a" || pools[1].Config.Name != "b" {
		t.Fatalf("Expected both pools, sorted by name, got %+v", pools)
	}
	if err := m.Disable("b"); err != nil {
		t.Fatal(err)
	}
	if !pools[1].Enabled || m.Snapshot()[1].Enabled {
		t.Error("Expected the first snapshot to stay unchanged")
	}
}

func TestGroupsOf(t *testing.T) {
	m := NewManager([]config.PoolConfig{
		{Name: "none", Labels: []string{"a"}},
		{Name: "hub", Provider: config.ProviderGitHub, Labels: []string{"b"}},
		{Name: "tea", Provider: config.ProviderGitea, Labels: []string{"b"}},
	}, nil, logging.New("error"))
	for provider, want := range map[string][]string{config.ProviderGitHub: {"none", "hub"}, config.ProviderGitea: {"tea"}} {
		var got []string
		for _, g := range m.GroupsOf(provider) {
			got = append(got, g.Pools...)
		}
		if !slices.Equal(got, want) {
			t.Errorf("Expected the pools %v of %s, got %v", want, provider, got)
		}
	}
}

package pool

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
			Enabled:    true,
		},
		{
			Name:       "pool-2",
			Backend:    "backend-2",
			Labels:     []string{"self-hosted", "macos", "arm64"},
			MaxRunners: 5,
			Enabled:    false,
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

	// Enable/disable nonexistent (should not error)
	if err := m.Enable("nonexistent"); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if err := m.Disable("nonexistent"); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestMatchPools(t *testing.T) {
	m, s := setupTest(t)
	defer s.Close()

	tests := []struct {
		name     string
		labels   []string
		expected string
	}{
		{
			name:     "Match pool-1",
			labels:   []string{"self-hosted", "linux"},
			expected: "pool-1",
		},
		{
			name:     "Match pool-1 exact",
			labels:   []string{"self-hosted", "linux", "x64"},
			expected: "pool-1",
		},
		{
			name:     "No match - disabled pool",
			labels:   []string{"self-hosted", "macos"},
			expected: "",
		},
		{
			name:     "No match - missing label",
			labels:   []string{"self-hosted", "windows"},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pools := m.MatchPools(tt.labels)
			if tt.expected == "" {
				if len(pools) != 0 {
					t.Errorf("Expected no match, got %s", pools[0].Config.Name)
				}
			} else {
				if len(pools) != 1 {
					t.Errorf("Expected 1 match, got %d", len(pools))
				} else if pools[0].Config.Name != tt.expected {
					t.Errorf("Expected %s, got %s", tt.expected, pools[0].Config.Name)
				}
			}
		})
	}

	// Enable pool-2 and try again
	m.Enable("pool-2")
	pools := m.MatchPools([]string{"self-hosted", "macos"})
	if len(pools) != 1 || pools[0].Config.Name != "pool-2" {
		t.Error("Expected to match pool-2 after enabling")
	}
}

func TestMatchPoolsMultiple(t *testing.T) {
	tmpDir := t.TempDir()
	s, err := store.New(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	labels := []string{"self-hosted", "linux", "arm64"}
	pools := []config.PoolConfig{
		{Name: "pi-b", Backend: "pi2", Labels: labels, MaxRunners: 2, Enabled: true},
		{Name: "pi-a", Backend: "pi1", Labels: labels, MaxRunners: 2, Enabled: true},
		{Name: "pi-c", Backend: "pi3", Labels: labels, MaxRunners: 2, Enabled: false},
	}
	m := NewManager(pools, s, logging.New("debug"))

	matches := m.MatchPools([]string{"self-hosted", "arm64"})
	if len(matches) != 2 {
		t.Fatalf("Expected 2 matches, got %d", len(matches))
	}
	if matches[0].Config.Name != "pi-a" || matches[1].Config.Name != "pi-b" {
		t.Errorf("Expected [pi-a pi-b], got [%s %s]", matches[0].Config.Name, matches[1].Config.Name)
	}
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
		s.CreateRunner(&store.Runner{
			ID:          r.id,
			Name:        r.id,
			PoolID:      r.pool,
			BackendType: "orbstack",
			State:       r.state,
		})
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

func TestLabelsMatch(t *testing.T) {
	tests := []struct {
		pool      []string
		requested []string
		expected  bool
	}{
		{[]string{"a", "b", "c"}, []string{"a", "b"}, true},
		{[]string{"a", "b", "c"}, []string{"a", "b", "c"}, true},
		{[]string{"a", "b"}, []string{"a"}, true},
		{[]string{"a"}, []string{"a", "b"}, false},
		{[]string{}, []string{}, true},
		{[]string{"a"}, []string{}, true},
	}

	for _, tt := range tests {
		result := labelsMatch(tt.pool, tt.requested)
		if result != tt.expected {
			t.Errorf("labelsMatch(%v, %v) = %v, expected %v",
				tt.pool, tt.requested, result, tt.expected)
		}
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

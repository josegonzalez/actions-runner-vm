// Package pool manages runner pools.
package pool

import (
	"context"
	"sort"
	"sync"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// Manager manages runner pools.
type Manager struct {
	pools   map[string]*Pool
	store   *store.Store
	log     *logging.Logger
	mu      sync.RWMutex
	stopCh  chan struct{}
	running bool
}

// Pool represents a runner pool.
type Pool struct {
	Config  config.PoolConfig
	Enabled bool
}

// NewManager creates a new pool manager.
func NewManager(pools []config.PoolConfig, s *store.Store, log *logging.Logger) *Manager {
	m := &Manager{
		pools:  make(map[string]*Pool),
		store:  s,
		log:    log,
		stopCh: make(chan struct{}),
	}

	for _, cfg := range pools {
		m.pools[cfg.Name] = &Pool{
			Config:  cfg,
			Enabled: cfg.Enabled,
		}
	}

	return m
}

// Start starts the pool manager.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	m.running = true
	m.log.Info().Msg("Pool manager started")
	return nil
}

// Stop stops the pool manager.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.running {
		return
	}

	close(m.stopCh)
	m.running = false
	m.log.Info().Msg("Pool manager stopped")
}

// Get returns a pool by name.
func (m *Manager) Get(name string) *Pool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.pools[name]
}

// List returns all pool names.
func (m *Manager) List() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.pools))
	for name := range m.pools {
		names = append(names, name)
	}
	return names
}

// Enable enables a pool.
func (m *Manager) Enable(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pool, ok := m.pools[name]
	if !ok {
		return nil
	}
	pool.Enabled = true
	m.log.Info().Str("pool", name).Msg("Pool enabled")
	return nil
}

// Disable disables a pool.
func (m *Manager) Disable(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pool, ok := m.pools[name]
	if !ok {
		return nil
	}
	pool.Enabled = false
	m.log.Info().Str("pool", name).Msg("Pool disabled")
	return nil
}

// MatchPools returns all enabled pools that match the given labels, sorted by name.
func (m *Manager) MatchPools(labels []string) []*Pool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var matches []*Pool
	for _, pool := range m.pools {
		if !pool.Enabled {
			continue
		}
		if labelsMatch(pool.Config.Labels, labels) {
			matches = append(matches, pool)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].Config.Name < matches[j].Config.Name
	})
	return matches
}

// labelsMatch checks if pool labels satisfy the requested labels.
func labelsMatch(poolLabels, requestedLabels []string) bool {
	poolSet := make(map[string]bool)
	for _, l := range poolLabels {
		poolSet[l] = true
	}
	for _, l := range requestedLabels {
		if !poolSet[l] {
			return false
		}
	}
	return true
}

// ActiveRunners counts runners that are not completed or failed.
// An empty name counts runners across all pools.
func (m *Manager) ActiveRunners(name string) (int, error) {
	return m.store.CountActiveRunners(name)
}

// GetStatus returns the status of a pool.
func (m *Manager) GetStatus(name string) (*Status, error) {
	m.mu.RLock()
	pool, ok := m.pools[name]
	m.mu.RUnlock()

	if !ok {
		return nil, nil
	}

	counts, err := m.store.CountRunnersByState(name)
	if err != nil {
		return nil, err
	}

	return &Status{
		Name:           name,
		Enabled:        pool.Enabled,
		TotalRunners:   sumCounts(counts),
		IdleRunners:    counts["idle"],
		BusyRunners:    counts["busy"],
		PendingRunners: counts["pending"] + counts["provisioning"] + counts["registering"],
	}, nil
}

// Status contains pool status information.
type Status struct {
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	TotalRunners   int    `json:"total_runners"`
	IdleRunners    int    `json:"idle_runners"`
	BusyRunners    int    `json:"busy_runners"`
	PendingRunners int    `json:"pending_runners"`
}

func sumCounts(counts map[string]int) int {
	total := 0
	for _, c := range counts {
		total += c
	}
	return total
}

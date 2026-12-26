// Package pool manages runner pools.
package pool

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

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
	retries map[string]retry
	// available is set by WatchBackends
	available func(backend string) bool
}

// Delays before a pool is used again after its runners fail to provision.
const (
	minBackoff = 10 * time.Second
	maxBackoff = 5 * time.Minute
)

// retry tracks provisioning failures of a pool.
type retry struct {
	delay time.Duration
	until time.Time
}

// Group is a set of pools that share a provider and the same labels, and so
// their jobs. On GitHub they also share a scale set.
type Group struct {
	Provider string   // Empty means GitHub
	Labels   []string // Normalized: lowercase, unique and sorted
	Pools    []string
}

// Key identifies the group by its provider and labels. It is not meant to be
// shown to users. The names of scale sets depend on the keys of GitHub groups,
// so those must not change. The keys of Gitea groups start with a space, which
// the labels of GitHub groups never do.
func (g Group) Key() string {
	key := strings.Join(g.Labels, ",")
	if g.Provider == config.ProviderGitea {
		return " gitea:" + key
	}
	return key
}

// Pool represents a runner pool.
type Pool struct {
	Config    config.PoolConfig
	Enabled   bool
	Available bool // Whether its backend works. Only set in copies
}

// NewManager creates a new pool manager.
func NewManager(pools []config.PoolConfig, s *store.Store, log *logging.Logger) *Manager {
	m := &Manager{
		pools:   make(map[string]*Pool),
		store:   s,
		log:     log,
		stopCh:  make(chan struct{}),
		retries: make(map[string]retry),

		available: func(string) bool { return true },
	}

	for _, cfg := range pools {
		cfg.Provider = cmp.Or(cfg.Provider, config.ProviderGitHub)
		m.pools[cfg.Name] = &Pool{
			Config:  cfg,
			Enabled: cfg.IsEnabled(),
		}
	}

	return m
}

// WatchBackends sets what says whether a backend works. Without it, all do. It must be
// called before the manager is used, and available must not call the manager.
func (m *Manager) WatchBackends(available func(backend string) bool) {
	m.available = available
}

// copyOf returns a copy of a pool. The caller holds the mutex.
func (m *Manager) copyOf(p *Pool) Pool {
	pool := *p
	pool.Available = m.available(p.Config.Backend)
	return pool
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

// Get returns a copy of a pool by name, or nil if there is none.
func (m *Manager) Get(name string) *Pool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.pools[name]
	if !ok {
		return nil
	}
	pool := m.copyOf(p)
	return &pool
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

// Snapshot returns a copy of all pools, sorted by name.
func (m *Manager) Snapshot() []Pool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	pools := make([]Pool, 0, len(m.pools))
	for _, p := range m.pools {
		pools = append(pools, m.copyOf(p))
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].Config.Name < pools[j].Config.Name })
	return pools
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

// Groups returns the pools grouped by their provider and labels, sorted by key.
func (m *Manager) Groups() []Group {
	m.mu.RLock()
	defer m.mu.RUnlock()

	byKey := make(map[string]*Group)
	for name, pool := range m.pools {
		g := Group{Provider: pool.Config.Provider, Labels: normalizeLabels(pool.Config.Labels)}
		if _, ok := byKey[g.Key()]; !ok {
			byKey[g.Key()] = &g
		}
		byKey[g.Key()].Pools = append(byKey[g.Key()].Pools, name)
	}

	groups := make([]Group, 0, len(byKey))
	for _, g := range byKey {
		sort.Strings(g.Pools)
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key() < groups[j].Key() })
	return groups
}

// GroupsOf returns the groups whose pools use a provider, sorted by key.
func (m *Manager) GroupsOf(provider string) []Group {
	return slices.DeleteFunc(m.Groups(), func(g Group) bool {
		return cmp.Or(g.Provider, config.ProviderGitHub) != provider
	})
}

// EnabledConfigs returns the configuration of the group's pools that can get runners:
// those that are enabled and whose backend works.
func (m *Manager) EnabledConfigs(g Group) []config.PoolConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var configs []config.PoolConfig
	for _, name := range g.Pools {
		if p := m.pools[name]; p != nil && p.Enabled && m.available(p.Config.Backend) {
			configs = append(configs, p.Config)
		}
	}
	return configs
}

// BusyOnUnavailable counts the busy runners of the group's pools whose backend does not
// work. GitHub still counts their jobs.
func (m *Manager) BusyOnUnavailable(g Group) (int, error) {
	busy := 0
	for _, name := range g.Pools {
		status, err := m.GetStatus(name)
		if err != nil {
			return 0, fmt.Errorf("failed to count runners of pool %s: %w", name, err)
		}
		if status != nil && !status.Available {
			busy += status.BusyRunners
		}
	}
	return busy, nil
}

// normalizeLabels makes label lists that match the same jobs equal. GitHub
// and Gitea ignore the case and order of labels.
func normalizeLabels(labels []string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(labels))
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if l != "" && !seen[l] {
			seen[l] = true
			result = append(result, l)
		}
	}
	sort.Strings(result)
	return result
}

// ProvisionFailed delays further use of a pool, doubling the delay each time.
func (m *Manager) ProvisionFailed(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	r := m.retries[name]
	if time.Now().Before(r.until) {
		// Runners that were provisioned together count as one failure
		return
	}
	r.delay = min(max(r.delay*2, minBackoff), maxBackoff)
	r.until = time.Now().Add(r.delay)
	m.retries[name] = r
	m.log.Warn().Str("pool", name).Dur("delay", r.delay).Msg("Backing off after a provisioning failure")
}

// ProvisionSucceeded clears a pool's delay.
func (m *Manager) ProvisionSucceeded(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.retries, name)
}

// BackingOff reports whether a pool is delayed after a failure.
func (m *Manager) BackingOff(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return time.Now().Before(m.retries[name].until)
}

// Usage counts the runners of a pool.
type Usage struct {
	Serving int // Can run a job of the pool now or soon, or are running one
	Active  int // Serving runners plus others that take up room on the host
}

// GetUsage returns the runner counts of a pool.
func (m *Manager) GetUsage(name string) (Usage, error) {
	counts, err := m.store.CountRunnersByState(name, m.provider(name))
	if err != nil {
		return Usage{}, err
	}
	var usage Usage
	for state, count := range counts {
		switch state {
		case "completed":
		case "failed", "terminating":
			// The host has room again only once the instance is gone
			usage.Active += count.WithInstances
		case "draining":
			usage.Active += count.Total
		default:
			usage.Active += count.Total
			usage.Serving += count.ForJobs
		}
	}
	return usage, nil
}

// provider returns the provider of a pool.
func (m *Manager) provider(name string) string {
	if p := m.Get(name); p != nil {
		return p.Config.Provider
	}
	return ""
}

// ActiveRunners counts runners that are not completed. Failed and terminating ones
// only count while they have an instance. An empty name counts runners across all
// pools.
func (m *Manager) ActiveRunners(name string) (int, error) {
	return m.store.CountActiveRunners(name)
}

// GetStatus returns the status of a pool.
func (m *Manager) GetStatus(name string) (*Status, error) {
	pool := m.Get(name)
	if pool == nil {
		return nil, nil
	}

	counts, err := m.store.CountRunnersByState(name, pool.Config.Provider)
	if err != nil {
		return nil, err
	}

	return &Status{
		Name:           name,
		Enabled:        pool.Enabled,
		Available:      pool.Available,
		TotalRunners:   sumCounts(counts),
		IdleRunners:    counts["idle"].Total,
		BusyRunners:    counts["busy"].Total,
		PendingRunners: counts["pending"].Total + counts["provisioning"].Total + counts["registering"].Total,
	}, nil
}

// Status contains pool status information.
type Status struct {
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	Available      bool   `json:"available"`
	TotalRunners   int    `json:"total_runners"`
	IdleRunners    int    `json:"idle_runners"`
	BusyRunners    int    `json:"busy_runners"`
	PendingRunners int    `json:"pending_runners"`
}

func sumCounts(counts map[string]store.StateCount) int {
	total := 0
	for _, c := range counts {
		total += c.Total
	}
	return total
}

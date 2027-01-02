// Package pool manages runner pools.
package pool

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// ErrNotFound means that a pool is not in the configuration.
var ErrNotFound = errors.New("pool not found")

// Manager manages runner pools.
type Manager struct {
	pools   map[string]*Pool
	store   *store.Store
	log     *logging.Logger
	mu      sync.RWMutex
	stopCh  chan struct{}
	running bool
	retries map[string]retry
	// attempts has the pools that have set up a runner since the start
	attempts map[string]Attempts
	// available is set by WatchBackends
	available func(backend string) bool
	// lowOnDisk is set by WatchDisks
	lowOnDisk func(backend string) bool
	// pausedSince is zero unless arvm is paused
	pausedSince time.Time
	// pauseLogged is when the log last said that arvm is paused
	pauseLogged time.Time
	// closed has room for one value, see Closed
	closed chan struct{}
}

// Delays before a pool is used again after its runners fail to provision.
const (
	minBackoff = 10 * time.Second
	maxBackoff = 5 * time.Minute
)

// pauseReminder is how often the log says that arvm is paused.
const pauseReminder = 24 * time.Hour

// retry tracks provisioning failures of a pool.
type retry struct {
	delay time.Duration
	until time.Time
}

// Attempts says how the last attempts to set up runners of a pool went.
type Attempts struct {
	Works    bool      // The last one worked
	Failures int       // Failures in a row, where those at the same time count once
	First    time.Time // When the first of them was
	Last     time.Time // When the last one was
	Runner   string    // The ID of the last runner that failed
}

// StaleFailures is after which time without a new one the failures of a pool do not count
// any more. It is longer than it can take to set up a runner.
const StaleFailures = 3 * time.Hour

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
	LowOnDisk bool // Whether its backend has too little free disk space. Only set in copies
}

// NewManager creates a new pool manager.
func NewManager(pools []config.PoolConfig, s *store.Store, log *logging.Logger) *Manager {
	m := &Manager{
		pools:    make(map[string]*Pool),
		store:    s,
		log:      log,
		stopCh:   make(chan struct{}),
		retries:  make(map[string]retry),
		attempts: make(map[string]Attempts),
		closed:   make(chan struct{}, 1),

		available: func(string) bool { return true },
		lowOnDisk: func(string) bool { return false },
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

// WatchDisks sets what says whether a backend has too little free disk space for new
// runners. Without it, none has. It must be called before the manager is used, and
// lowOnDisk must not call the manager.
func (m *Manager) WatchDisks(lowOnDisk func(backend string) bool) {
	m.lowOnDisk = lowOnDisk
}

// copyOf returns a copy of a pool. The caller holds the mutex.
func (m *Manager) copyOf(p *Pool) Pool {
	pool := *p
	pool.Available = m.available(p.Config.Backend)
	pool.LowOnDisk = m.lowOnDisk(p.Config.Backend)
	return pool
}

// Start starts the pool manager. It loads whether arvm is paused, and the states of
// pools that differ from the configuration.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	if err := m.loadPause(); err != nil {
		return err
	}
	if err := m.loadStates(); err != nil {
		return err
	}

	m.running = true
	m.log.Info().Msg("Pool manager started")
	return nil
}

// loadPause loads whether arvm is paused. The caller holds the mutex.
func (m *Manager) loadPause() error {
	value, found, err := m.store.GetSetting(store.SettingPausedSince)
	if err != nil {
		return fmt.Errorf("failed to read whether arvm is paused: %w", err)
	}
	if !found {
		return nil
	}
	since, err := time.Parse(time.RFC3339, value)
	if err != nil || since.IsZero() {
		// Creating runners could be wrong, and staying paused is not
		m.log.Error().Err(err).Msg("The time of the pause in the database is not valid, so the start counts")
		since = pauseTime()
	}
	m.pausedSince = since
	m.logPaused()
	return nil
}

// logPaused logs that arvm is paused, which is easy to forget. The caller holds the
// mutex.
func (m *Manager) logPaused() {
	m.pauseLogged = time.Now()
	m.log.Warn().Time("since", m.pausedSince).Str("command", "arvmctl resume").
		Msg("arvm is paused, so it creates no runners. The command ends the pause")
}

// RemindOfPause logs that arvm is paused, unless that was logged in the last day.
func (m *Manager) RemindOfPause() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.pausedSince.IsZero() && time.Since(m.pauseLogged) >= pauseReminder {
		m.logPaused()
	}
}

// loadStates loads the saved states of the pools. One that is the same as the
// configuration is deleted, so that a later change there counts. The caller holds the
// mutex.
func (m *Manager) loadStates() error {
	for _, name := range slices.Sorted(maps.Keys(m.pools)) {
		p := m.pools[name]
		saved, err := m.store.GetPoolState(name)
		if err != nil {
			return fmt.Errorf("failed to read the state of pool %s: %w", name, err)
		}
		if saved != nil {
			if saved.Enabled == p.Config.IsEnabled() {
				if err := m.store.DeletePoolState(name); err != nil {
					return fmt.Errorf("failed to delete the state of pool %s: %w", name, err)
				}
			}
			p.Enabled = saved.Enabled
		}
		if !p.Enabled {
			m.log.Warn().Str("pool", name).Str("command", "arvmctl pool enable "+name).
				Msg("The pool is disabled, so it gets no runners. The command enables it")
		} else if !p.Config.IsEnabled() {
			m.log.Warn().Str("pool", name).Str("command", "arvmctl pool disable "+name).
				Msg("The pool gets runners although the configuration disables it, since a command enabled it. The command disables it")
		}
	}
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

// Reload changes how many runners the pools have, how long they keep the machine of a
// failed job, and their price, to what is in pools. It leaves other settings and unknown
// pools as they are, and removes no runner.
func (m *Manager) Reload(pools []config.PoolConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cfg := range pools {
		if p := m.pools[cfg.Name]; p != nil {
			p.Config.MaxRunners, p.Config.MinRunners = cfg.MaxRunners, cfg.MinRunners
			p.Config.KeepFailed = cfg.KeepFailed
			p.Config.PricePerMinute = cfg.PricePerMinute
		}
	}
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

// Enable enables a pool, also after a restart. It returns ErrNotFound if the pool is
// not in the configuration.
func (m *Manager) Enable(name string) error {
	return m.setEnabled(name, true)
}

// Disable disables a pool, also after a restart, so that it gets no runners and those
// without a job are removed. It returns ErrNotFound if the pool is not in the
// configuration.
func (m *Manager) Disable(name string) error {
	return m.setEnabled(name, false)
}

func (m *Manager) setEnabled(name string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pool, ok := m.pools[name]
	if !ok {
		return ErrNotFound
	}
	if pool.Enabled == enabled {
		return nil
	}
	var err error
	if enabled == pool.Config.IsEnabled() {
		err = m.store.DeletePoolState(name)
	} else {
		err = m.store.UpsertPoolState(&store.PoolState{Name: name, Enabled: enabled})
	}
	if err != nil {
		return fmt.Errorf("failed to save the state of pool %s: %w", name, err)
	}
	pool.Enabled = enabled
	if enabled {
		m.log.Info().Str("pool", name).Msg("Pool enabled")
		return nil
	}
	m.log.Info().Str("pool", name).Msg("Pool disabled")
	m.noteClosed()
	return nil
}

// pauseTime returns the current time as it is saved for a pause.
func pauseTime() time.Time { return time.Now().UTC().Truncate(time.Second) }

// Pause closes all pools until Resume, also after a restart. It does nothing if arvm
// is paused already.
func (m *Manager) Pause() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.pausedSince.IsZero() {
		return nil
	}
	since := pauseTime()
	if err := m.store.SetSetting(store.SettingPausedSince, since.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("failed to save the pause: %w", err)
	}
	m.pausedSince = since
	m.logPaused()
	m.noteClosed()
	return nil
}

// Resume ends a pause. Disabled pools stay disabled.
func (m *Manager) Resume() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pausedSince.IsZero() {
		return nil
	}
	if err := m.store.DeleteSetting(store.SettingPausedSince); err != nil {
		return fmt.Errorf("failed to save the end of the pause: %w", err)
	}
	m.pausedSince = time.Time{}
	m.log.Info().Msg("arvm resumed")
	return nil
}

// Paused reports whether arvm is paused, and since when.
func (m *Manager) Paused() (since time.Time, paused bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.pausedSince, !m.pausedSince.IsZero()
}

// IsClosed reports whether a pool must have no runners but those with a job. That is so
// while it is disabled or arvm is paused, which includes pools that are not in the
// configuration.
func (m *Manager) IsClosed(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p := m.pools[name]
	return !m.pausedSince.IsZero() || (p != nil && !p.Enabled)
}

// Closed returns a channel that gets a value after pools were closed. Only one can
// receive from it.
func (m *Manager) Closed() <-chan struct{} { return m.closed }

func (m *Manager) noteClosed() {
	select {
	case m.closed <- struct{}{}:
	default: // The last change was not handled yet
	}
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
// those that are enabled and whose backend works and has enough free disk space. There
// are none while arvm is paused.
func (m *Manager) EnabledConfigs(g Group) []config.PoolConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.pausedSince.IsZero() {
		return nil
	}

	var configs []config.PoolConfig
	for _, name := range g.Pools {
		if p := m.pools[name]; p != nil && p.Enabled && m.available(p.Config.Backend) && !m.lowOnDisk(p.Config.Backend) {
			configs = append(configs, p.Config)
		}
	}
	return configs
}

// BusyOnBlocked counts the busy runners of the group's pools whose backend does not
// work or has too little free disk space. GitHub still counts their jobs.
func (m *Manager) BusyOnBlocked(g Group) (int, error) {
	busy := 0
	for _, name := range g.Pools {
		status, err := m.GetStatus(name)
		if err != nil {
			return 0, fmt.Errorf("failed to count runners of pool %s: %w", name, err)
		}
		if status != nil && (!status.Available || status.LowOnDisk) {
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

// ProvisionFailed delays further use of a pool after a runner failed, doubling the delay
// each time.
func (m *Manager) ProvisionFailed(name, runnerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	r, a, now := m.retries[name], m.attempts[name], time.Now()
	together := now.Before(r.until)
	if a.Failures == 0 || now.Sub(a.Last) >= StaleFailures {
		a = Attempts{First: now}
	}
	if !together || a.Failures == 0 {
		a.Failures++
	}
	a.Last, a.Runner = now, runnerID
	m.attempts[name] = a
	if together {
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
	m.attempts[name] = Attempts{Works: true}
}

// Attempts returns how the last attempts to set up runners of a pool went.
func (m *Manager) Attempts(name string) Attempts {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.attempts[name]
}

// ForgetFailures starts to count the failures of a pool again. The delay stays.
func (m *Manager) ForgetFailures(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.attempts[name].Works {
		delete(m.attempts, name)
	}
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
	Kept    int // Active runners whose machine is kept since its job failed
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
		case "kept":
			usage.Active += count.Total
			usage.Kept += count.Total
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
		LowOnDisk:      pool.LowOnDisk,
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
	LowOnDisk      bool   `json:"-"`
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

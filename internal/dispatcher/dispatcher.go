// Package dispatcher decides when and in which pool runners are created.
package dispatcher

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// RunnerCreator is an interface for creating runners.
type RunnerCreator interface {
	// CreateRunner records a runner and provisions it in the background.
	CreateRunner(ctx context.Context, poolName string, jit types.JITConfigurer) (runnerID string, err error)
}

// Demand is the number of jobs GitHub has assigned to a group of pools.
type Demand struct {
	Assigned int // Includes running jobs
	Running  int
}

// Dispatcher creates the runners that groups of pools need.
type Dispatcher struct {
	maxRunners    atomic.Int64
	runnerCreator RunnerCreator
	poolMgr       *pool.Manager
	log           *logging.Logger
	mu            sync.Mutex // serializes capacity checks with runner creation
	demandMu      sync.Mutex
	demand        map[string]Demand // by group key
}

// New creates a new dispatcher. maxRunners caps active runners across all pools.
func New(maxRunners int, runnerCreator RunnerCreator, poolMgr *pool.Manager, log *logging.Logger) *Dispatcher {
	d := &Dispatcher{
		runnerCreator: runnerCreator,
		poolMgr:       poolMgr,
		log:           log,
		demand:        make(map[string]Demand),
	}
	d.SetMaxRunners(maxRunners)
	return d
}

// SetMaxRunners changes the limit of active runners across all pools. Runners above it
// stay.
func (d *Dispatcher) SetMaxRunners(maxRunners int) { d.maxRunners.Store(int64(maxRunners)) }

// Capacity returns how many jobs a group can run at once, which is 0 while arvm is
// paused. It excludes disabled pools, free places on backends that do not work or have
// too little free disk space, places that kept machines take, and global capacity that
// other groups are using.
func (d *Dispatcher) Capacity(g pool.Group) (int, error) {
	if _, paused := d.poolMgr.Paused(); paused {
		return 0, nil
	}
	total, err := d.poolMgr.ActiveRunners("")
	if err != nil {
		return 0, fmt.Errorf("failed to count active runners: %w", err)
	}

	limit, err := d.poolMgr.BusyOnBlocked(g)
	if err != nil {
		return 0, err
	}
	active := 0
	kept := make(map[string]int, len(g.Pools))
	for _, name := range g.Pools {
		usage, err := d.poolMgr.GetUsage(name)
		if err != nil {
			return 0, fmt.Errorf("failed to count runners of pool %s: %w", name, err)
		}
		kept[name] = usage.Kept
		active += usage.Active - usage.Kept
	}
	for _, p := range d.poolMgr.EnabledConfigs(g) {
		limit += max(0, p.MaxRunners-kept[p.Name])
	}

	return max(0, min(limit, active+int(d.maxRunners.Load())-total)), nil
}

// Converge records a group's demand and creates the runners missing to meet it
// and to keep each pool's min_runners waiting. It stops at the pool and global
// limits, so it has to be called again when capacity frees up.
func (d *Dispatcher) Converge(ctx context.Context, g pool.Group, demand Demand, jit types.JITConfigurer) error {
	d.demandMu.Lock()
	d.demand[g.Key()] = demand
	d.demandMu.Unlock()

	// Hold the lock until runners are created so concurrent groups cannot
	// overshoot the global limit
	d.mu.Lock()
	defer d.mu.Unlock()

	serving := 0
	for _, name := range g.Pools {
		usage, err := d.poolMgr.GetUsage(name)
		if err != nil {
			return fmt.Errorf("failed to count runners of pool %s: %w", name, err)
		}
		serving += usage.Serving
	}

	pools := d.poolMgr.EnabledConfigs(g)
	desired := demand.Assigned
	for _, p := range pools {
		desired += p.MinRunners
	}

	for ; serving < desired; serving++ {
		name, err := d.selectPool(pools)
		if err != nil {
			return err
		}
		if name == "" {
			d.log.Debug().Strs("labels", g.Labels).Int("missing", desired-serving).Msg("No capacity for more runners")
			return nil
		}

		id, err := d.runnerCreator.CreateRunner(ctx, name, jit)
		if err != nil {
			return fmt.Errorf("failed to create runner in pool %s: %w", name, err)
		}
		d.log.Info().Str("runner", id).Str("pool", name).Msg("Runner created")
	}
	return nil
}

// selectPool returns the pool to create a runner in: one below its min_runners
// if there is any, otherwise the one with the most free capacity. It returns an
// empty name when the global limit is reached or no pool can take a runner.
func (d *Dispatcher) selectPool(pools []config.PoolConfig) (string, error) {
	total, err := d.poolMgr.ActiveRunners("")
	if err != nil {
		return "", fmt.Errorf("failed to count active runners: %w", err)
	}
	if total >= int(d.maxRunners.Load()) {
		return "", nil
	}

	best, bestFree, bestBelowMin := "", 0, false
	for _, p := range pools {
		if d.poolMgr.BackingOff(p.Name) {
			continue
		}
		usage, err := d.poolMgr.GetUsage(p.Name)
		if err != nil {
			return "", fmt.Errorf("failed to count runners of pool %s: %w", p.Name, err)
		}

		free := p.MaxRunners - usage.Active
		belowMin := usage.Serving < p.MinRunners
		if free <= 0 || (bestBelowMin && !belowMin) {
			continue
		}
		if free > bestFree || (belowMin && !bestBelowMin) {
			best, bestFree, bestBelowMin = p.Name, free, belowMin
		}
	}
	return best, nil
}

// GetActiveJobs returns the number of running jobs.
func (d *Dispatcher) GetActiveJobs() int {
	d.demandMu.Lock()
	defer d.demandMu.Unlock()
	total := 0
	for _, demand := range d.demand {
		total += demand.Running
	}
	return total
}

// GetQueueSize returns the number of assigned jobs that wait for a runner.
func (d *Dispatcher) GetQueueSize() int {
	d.demandMu.Lock()
	defer d.demandMu.Unlock()
	total := 0
	for _, demand := range d.demand {
		total += max(0, demand.Assigned-demand.Running)
	}
	return total
}

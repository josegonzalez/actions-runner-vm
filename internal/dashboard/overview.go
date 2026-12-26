package dashboard

import (
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// PoolSummary is the state of a pool in the configuration.
type PoolSummary struct {
	Name       string
	Enabled    bool
	Available  bool // Whether its backend works
	MaxRunners int
}

// Summary is the current state of arvm, as the metrics report it.
type Summary struct {
	QueueSize  int
	ActiveJobs int
	Paused     bool
	// Pools are the pools in the configuration, sorted by name
	Pools []PoolSummary
	// Runners counts runners by pool and state. Every pool in the
	// configuration has every state, and pools that were removed from the
	// configuration are kept. It is nil if the runners could not be counted.
	Runners map[store.RunnerGroup]int
}

// Overview reads the current state. The error is only about counting runners:
// the queue and the pools are always read.
func Overview(d *dispatcher.Dispatcher, poolMgr *pool.Manager, s *store.Store) (Summary, error) {
	sum := Summary{
		QueueSize:  d.GetQueueSize(),
		ActiveJobs: d.GetActiveJobs(),
	}
	_, sum.Paused = poolMgr.Paused()
	for _, p := range poolMgr.Snapshot() {
		sum.Pools = append(sum.Pools, PoolSummary{Name: p.Config.Name, Enabled: p.Enabled, Available: p.Available, MaxRunners: p.Config.MaxRunners})
	}

	counts, err := s.CountRunners()
	if err != nil {
		return sum, err
	}
	for _, p := range sum.Pools {
		for _, state := range runner.States {
			key := store.RunnerGroup{PoolID: p.Name, State: string(state)}
			if _, ok := counts[key]; !ok {
				counts[key] = 0
			}
		}
	}
	sum.Runners = counts
	return sum, nil
}

// Package dispatcher handles job dispatching.
package dispatcher

import (
	"context"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// RunnerCreator is an interface for creating runners.
type RunnerCreator interface {
	CreateRunner(ctx context.Context, poolName string, jitConfig string) (runnerID string, err error)
	MarkIdle(id string)
}

// Dispatcher handles job dispatching to runners.
type Dispatcher struct {
	maxConcurrent int
	maxRunners    int
	runnerCreator RunnerCreator
	poolMgr       *pool.Manager
	log           *logging.Logger
	jobQueue      chan *types.Job
	stopCh        chan struct{}
	running       bool
	mu            sync.Mutex
	capacityMu    sync.Mutex // serializes capacity checks with runner creation
	wg            sync.WaitGroup
	activeJobs    map[int64]string // job ID -> runner ID
}

// New creates a new dispatcher. maxConcurrent is the number of jobs
// dispatched at once and maxRunners caps active runners across all pools.
func New(maxConcurrent int, maxRunners int, runnerCreator RunnerCreator, poolMgr *pool.Manager, log *logging.Logger) *Dispatcher {
	return &Dispatcher{
		maxConcurrent: maxConcurrent,
		maxRunners:    maxRunners,
		runnerCreator: runnerCreator,
		poolMgr:       poolMgr,
		log:           log,
		jobQueue:      make(chan *types.Job, 1000),
		stopCh:        make(chan struct{}),
		activeJobs:    make(map[int64]string),
	}
}

// Start starts the dispatcher.
func (d *Dispatcher) Start(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.running {
		return nil
	}

	d.running = true

	// Start worker pool
	for i := 0; i < d.maxConcurrent; i++ {
		d.wg.Add(1)
		go d.worker(ctx, i)
	}

	d.log.Info().Int("workers", d.maxConcurrent).Msg("Dispatcher started")
	return nil
}

// Stop stops the dispatcher.
func (d *Dispatcher) Stop() {
	d.mu.Lock()
	if !d.running {
		d.mu.Unlock()
		return
	}
	close(d.stopCh)
	d.running = false
	d.mu.Unlock()

	d.wg.Wait()
	d.log.Info().Msg("Dispatcher stopped")
}

// Dispatch queues a job for processing.
func (d *Dispatcher) Dispatch(job *types.Job) {
	select {
	case d.jobQueue <- job:
		d.log.Info().Int64("job_id", job.GitHubJobID).Msg("Job queued")
	default:
		d.log.Warn().Int64("job_id", job.GitHubJobID).Msg("Job queue full, dropping job")
	}
}

func (d *Dispatcher) worker(ctx context.Context, id int) {
	defer d.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.stopCh:
			return
		case job := <-d.jobQueue:
			d.processJob(ctx, job)
		}
	}
}

// selectPool returns the matching pool with the most free capacity, or nil
// when the global runner cap is reached or every matching pool is full.
func (d *Dispatcher) selectPool(job *types.Job, pools []*pool.Pool) *pool.Pool {
	active, err := d.poolMgr.ActiveRunners("")
	if err != nil {
		d.log.Error().Err(err).Msg("Failed to count active runners")
		return nil
	}
	if active >= d.maxRunners {
		d.log.Warn().Int64("job_id", job.GitHubJobID).Int("current", active).Int("max", d.maxRunners).Msg("Global runner limit reached")
		return nil
	}

	var p *pool.Pool
	bestFree := 0
	for _, candidate := range pools {
		count, err := d.poolMgr.ActiveRunners(candidate.Config.Name)
		if err != nil {
			d.log.Error().Err(err).Str("pool", candidate.Config.Name).Msg("Failed to count pool runners")
			continue
		}

		free := candidate.Config.MaxRunners - count
		if free > bestFree {
			p = candidate
			bestFree = free
		}
	}

	if p == nil {
		d.log.Warn().Int64("job_id", job.GitHubJobID).Int("pools", len(pools)).Msg("All matching pools at capacity")
	}
	return p
}

func (d *Dispatcher) processJob(ctx context.Context, job *types.Job) {
	d.log.Info().Int64("job_id", job.GitHubJobID).Strs("labels", job.Labels).Msg("Processing job")

	// Find matching pools
	pools := d.poolMgr.MatchPools(job.Labels)
	if len(pools) == 0 {
		d.log.Error().Int64("job_id", job.GitHubJobID).Strs("labels", job.Labels).Msg("No matching pool found")
		return
	}

	// Hold the capacity lock until the runner is created so concurrent
	// workers cannot overshoot the global or per-pool limits
	d.capacityMu.Lock()
	p := d.selectPool(job, pools)
	if p == nil {
		d.capacityMu.Unlock()
		// Re-queue job with delay
		time.AfterFunc(10*time.Second, func() {
			d.Dispatch(job)
		})
		return
	}

	// Create runner
	runnerID, err := d.runnerCreator.CreateRunner(ctx, p.Config.Name, job.JITConfig)
	d.capacityMu.Unlock()
	if err != nil {
		d.log.Error().Err(err).Str("pool", p.Config.Name).Msg("Failed to create runner")
		return
	}

	// Track active job
	d.mu.Lock()
	d.activeJobs[job.GitHubJobID] = runnerID
	d.mu.Unlock()

	d.log.Info().Str("runner", runnerID).Int64("job_id", job.GitHubJobID).Msg("Runner created for job")
}

// CompleteJob marks a job as completed.
func (d *Dispatcher) CompleteJob(jobID int64) {
	d.mu.Lock()
	runnerID, ok := d.activeJobs[jobID]
	if ok {
		delete(d.activeJobs, jobID)
	}
	d.mu.Unlock()

	if ok {
		d.runnerCreator.MarkIdle(runnerID)
		d.log.Info().Int64("job_id", jobID).Str("runner", runnerID).Msg("Job completed")
	}
}

// GetActiveJobs returns the count of active jobs.
func (d *Dispatcher) GetActiveJobs() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.activeJobs)
}

// GetQueueSize returns the size of the job queue.
func (d *Dispatcher) GetQueueSize() int {
	return len(d.jobQueue)
}

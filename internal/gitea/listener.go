package gitea

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// maxLookups and lookupTimeout limit the requests for single jobs after each
	// poll, so that many jobs that end at once do not hold up the next one. The
	// jobs that are left have their turn after the next poll.
	maxLookups    = 100
	lookupTimeout = 30 * time.Second

	// trackingLimit is how long arvm asks for a job that Gitea does not list any
	// more, without learning that it is completed
	trackingLimit = 24 * time.Hour
	// lostGap is the longest time between two answers about a job in a repository
	// that is gone. Nothing is known about a longer one.
	lostGap = 30 * time.Minute
)

// API is the part of Client that the listener uses.
type API interface {
	ListJobs(ctx context.Context, status string) (*JobList, error)
	GetJob(ctx context.Context, repository string, id int64) (*Job, error)
	GetRunner(ctx context.Context, id int64) (*Runner, error)
	JITConfigurer(labels []string) types.JITConfigurer
}

// Dispatcher creates runners to meet demand.
type Dispatcher interface {
	Converge(ctx context.Context, g pool.Group, demand dispatcher.Demand, jit types.JITConfigurer) error
}

// JobTracker is told about jobs that start and complete.
type JobTracker interface {
	JobStarted(event types.JobEvent) error
	JobCompleted(ctx context.Context, event types.JobEvent) error
}

// Listener asks Gitea for jobs, since Gitea does not send them. It passes on the
// demand for runners, and what happens to the jobs of arvm's runners.
type Listener struct {
	api        API
	pools      *pool.Manager
	store      *store.Store
	dispatcher Dispatcher
	jobs       JobTracker
	log        *logging.Logger
	wake       chan struct{}
	now        func() time.Time

	interval         time.Duration // Between two polls
	convergeInterval time.Duration
	minBackoff       time.Duration
	maxBackoff       time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// stateMu protects the fields below. Converge runs while it is held, since it
	// would create a runner too many if it saw that a job's runner is done, but not
	// that the job is.
	stateMu    sync.Mutex
	tracked    map[int64]*trackedJob // By the ID of the job
	loaded     bool                  // The unfinished jobs of the store are tracked
	last       time.Time             // The last poll that worked
	incomplete bool                  // The jobs of the last poll were not all
}

// trackedJob is a job until Gitea says that it is completed.
type trackedJob struct {
	job    Job    // As last seen
	runner string // ID of arvm's runner that has the job, or empty
	stored bool   // The job is in the store, or may be
	// started is set once the runner manager knows of the job
	started bool
	// waiting is set if the job is known or likely to wait for a runner
	waiting bool
	logged  bool // That no pool has its labels
	warned  bool // That Gitea does not say what became of it

	missing time.Time // Since when Gitea says nothing about the job. Zero if it does
	asked   time.Time // When arvm last asked for it
	// lost is since when the job's repository is gone and its runner not busy, and
	// lostSeen when that was last so
	lost, lostSeen time.Time
}

// NewListener creates a listener for the pools of Gitea. Jobs are also tracked
// without any such pool, since runners can be left from before.
func NewListener(api API, interval time.Duration, pools *pool.Manager, s *store.Store, d Dispatcher, jobs JobTracker, log *logging.Logger) *Listener {
	return &Listener{
		api:              api,
		pools:            pools,
		store:            s,
		dispatcher:       d,
		jobs:             jobs,
		log:              log,
		wake:             make(chan struct{}, 1),
		now:              time.Now,
		interval:         interval,
		convergeInterval: 10 * time.Second,
		minBackoff:       5 * time.Second,
		maxBackoff:       5 * time.Minute,
		tracked:          make(map[int64]*trackedJob),
	}
}

// Start starts listening in the background.
func (l *Listener) Start(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.cancel != nil {
		return nil
	}

	listenCtx, cancel := context.WithCancel(ctx)
	l.cancel = cancel
	l.wg.Add(2)
	go func() {
		defer l.wg.Done()
		l.pollLoop(listenCtx, ctx)
	}()
	go func() {
		defer l.wg.Done()
		// Runners keep provisioning with ctx when only the listener stops
		l.convergeLoop(listenCtx, ctx)
	}()

	l.log.Info().Dur("interval", l.interval).Msg("Gitea listener started")
	return nil
}

// Stop stops listening. Gitea keeps the jobs, so they wait in the meantime.
func (l *Listener) Stop() {
	l.mu.Lock()
	cancel := l.cancel
	l.cancel = nil
	l.mu.Unlock()
	if cancel == nil {
		return
	}

	cancel()
	l.wg.Wait()
	l.log.Info().Msg("Gitea listener stopped")
}

// Wake looks for missing runners at once instead of at the next check. It does not
// wait for that. Several calls during a check lead to one more.
func (l *Listener) Wake() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// LastResponse returns when Gitea last sent its lists of jobs. It is zero until
// then.
func (l *Listener) LastResponse() time.Time {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	return l.last
}

// pollLoop polls until ctx is done. The wait starts after a poll, since one can take
// longer than the interval.
func (l *Listener) pollLoop(ctx, runnerCtx context.Context) {
	backoff := l.minBackoff
	for {
		wait := l.interval
		if err := l.poll(ctx, runnerCtx); ctx.Err() != nil {
			return
		} else if err != nil {
			wait = max(wait, backoff)
			backoff = min(backoff*2, l.maxBackoff)
			l.log.Error().Err(err).Dur("retry_in", wait).Msg("Failed to get the jobs of Gitea")
		} else {
			backoff = l.minBackoff
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// poll updates the tracked jobs. If a list fails, it changes nothing.
func (l *Listener) poll(ctx, runnerCtx context.Context) error {
	if err := l.load(); err != nil {
		return err
	}
	// A job that starts in the meantime is in both lists instead of in none
	queued, err := l.api.ListJobs(ctx, JobQueued)
	if err != nil {
		return err
	}
	running, err := l.api.ListJobs(ctx, JobInProgress)
	if err != nil {
		return err
	}

	missing := l.update(queued, running)
	l.Wake()

	lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	for _, m := range missing[:min(len(missing), maxLookups)] {
		if lookupCtx.Err() != nil {
			break
		}
		l.lookUp(lookupCtx, runnerCtx, m)
	}
	if len(missing) > 0 {
		l.Wake()
	}
	return nil
}

// load tracks the unfinished jobs of the store, which may have ended while arvm was
// stopped.
func (l *Listener) load() error {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	if l.loaded {
		return nil
	}
	jobs, err := l.store.ListUnfinishedJobs(config.ProviderGitea)
	if err != nil {
		return fmt.Errorf("failed to list unfinished jobs: %w", err)
	}
	for _, j := range jobs {
		if l.tracked[j.GitHubJobID] != nil {
			continue // An older job with the same ID, from before Gitea was reinstalled
		}
		t := &trackedJob{stored: true, runner: j.RunnerID.String, job: Job{
			ID: j.GitHubJobID, RunID: j.GitHubRunID.Int64, Name: j.JobName.String,
			Status: JobInProgress, Repository: j.Repository.String,
		}}
		r, err := l.store.GetRunner(t.runner)
		if err != nil {
			return fmt.Errorf("failed to load runner %s: %w", t.runner, err)
		}
		if r != nil {
			t.job.RunnerID, t.job.RunnerName = r.GitHubRunnerID.Int64, r.Name
		}
		l.tracked[t.job.ID] = t
	}
	l.loaded = true
	return nil
}

// missingJob is a copy of what is needed to ask for a job.
type missingJob struct {
	id         int64
	repository string
}

// update applies two lists, and returns the jobs that are in neither, in the order in
// which to ask for them.
func (l *Listener) update(queued, running *JobList) []missingJob {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	now := l.now()
	l.last = now
	complete := l.noteIncomplete(queued, running)

	listed := make(map[int64]bool, len(queued.Jobs)+len(running.Jobs))
	for _, job := range running.Jobs {
		listed[job.ID] = true
		l.see(job)
	}
	for _, job := range queued.Jobs {
		if !listed[job.ID] {
			listed[job.ID] = true
			l.see(job)
		}
	}

	var missing []*trackedJob
	for id, t := range l.tracked {
		if listed[id] {
			continue
		}
		if t.missing.IsZero() {
			t.missing = now
		}
		if complete {
			t.waiting = false
		}
		if l.expired(t, now) {
			if t.stored {
				l.log.Warn().Int64("job_id", id).Dur("after", trackingLimit).
					Msg("Gitea does not say what became of a job, so arvm stops asking")
			}
			delete(l.tracked, id)
			continue
		}
		missing = append(missing, t)
	}
	// Those of arvm's runners first, so that others cannot hold them up
	slices.SortFunc(missing, func(a, b *trackedJob) int {
		if ours := a.runner != "" || a.stored; ours != (b.runner != "" || b.stored) {
			if ours {
				return -1
			}
			return 1
		}
		if c := a.asked.Compare(b.asked); c != 0 {
			return c
		}
		return int(min(1, max(-1, a.job.ID-b.job.ID)))
	})
	result := make([]missingJob, 0, len(missing))
	for _, t := range missing {
		result = append(result, missingJob{t.job.ID, t.job.Repository})
	}
	return result
}

// noteIncomplete reports whether the lists have all jobs, and warns when that
// changes. The caller holds stateMu.
func (l *Listener) noteIncomplete(lists ...*JobList) (complete bool) {
	var reason error
	skipped := 0
	for _, list := range lists {
		skipped += len(list.Skipped)
		if reason == nil {
			reason = list.Incomplete
		}
		if reason == nil && len(list.Skipped) > 0 {
			reason = list.Skipped[0]
		}
	}
	if reason != nil && !l.incomplete {
		l.log.Warn().Err(reason).Int("skipped", skipped).Msg("Some jobs of Gitea may be missing")
	}
	l.incomplete = reason != nil
	return reason == nil
}

// see updates a job that Gitea knows and that is not completed. The caller holds
// stateMu.
func (l *Listener) see(job Job) {
	t := l.tracked[job.ID]
	if t == nil || (t.stored && job.Status == JobQueued && job.RunnerID == 0) {
		// A job never waits again after it had a runner, so this is another one with
		// the same ID, from after Gitea was installed again
		t = &trackedJob{}
	}
	t.missing, t.lost = time.Time{}, time.Time{}
	if job.RunnerID != 0 || t.stored {
		r, err := l.runnerOf(job)
		switch {
		case err != nil:
			// The next poll tries again
			l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to load the runner of a job")
			return
		case r != nil:
			t.runner = r.ID
		case !t.stored:
			// Another runner has it, so that arvm has nothing to do with it
			delete(l.tracked, job.ID)
			return
		default:
			return // Only the end of the job still matters
		}
	}
	t.job = job
	t.waiting = job.Status == JobQueued && t.runner == ""
	l.tracked[job.ID] = t

	if t.runner == "" || t.started {
		return
	}
	t.stored = true
	if err := l.jobs.JobStarted(jobEvent(job)); err != nil {
		l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to record that a job started")
		return
	}
	t.started = true
}

// runnerOf returns arvm's runner that has a job, or nil if it is not one of them. IDs
// repeat after Gitea was installed again, so the name has to match too.
func (l *Listener) runnerOf(job Job) (*store.Runner, error) {
	r, err := l.store.GetRunnerByProviderID(config.ProviderGitea, job.RunnerID)
	if err != nil || r == nil || (job.RunnerName != "" && job.RunnerName != r.Name) {
		return nil, err
	}
	return r, nil
}

// expired reports whether to stop asking for a job that no list has. As long as arvm
// has its runner, the job matters. The caller holds stateMu.
func (l *Listener) expired(t *trackedJob, now time.Time) bool {
	if now.Sub(t.missing) < trackingLimit {
		return false
	}
	if t.runner == "" {
		return true
	}
	r, err := l.store.GetRunner(t.runner)
	return err == nil && r == nil
}

// lookUp asks for a job that no list has. It may be completed, being canceled, or
// have changed its place in the list while that was read.
func (l *Listener) lookUp(ctx, runnerCtx context.Context, m missingJob) {
	l.stateMu.Lock()
	t := l.tracked[m.id]
	t.asked = l.now() // Also without an answer, so that the others come first next time
	l.stateMu.Unlock()

	job, err := l.api.GetJob(ctx, m.repository, m.id)
	if ctx.Err() != nil {
		return
	}

	l.stateMu.Lock()
	switch {
	case err == nil && job.Status == JobCompleted:
		if job.RunnerID == 0 {
			job.RunnerID = t.job.RunnerID
		}
		l.complete(runnerCtx, t, *job)
	case err == nil:
		l.see(*job)
	case errors.Is(err, ErrNotFound):
		gone := t.job
		gone.Conclusion = ""
		l.complete(runnerCtx, t, gone)
	default:
		if errors.Is(err, ErrRepositoryNotFound) {
			t.waiting = false
		}
		if t.stored && !t.warned {
			t.warned = true
			l.log.Warn().Err(err).Int64("job_id", m.id).Msg("Cannot tell whether a job is completed, trying again")
		}
	}
	askRunner := errors.Is(err, ErrRepositoryNotFound) && t.runner != "" && t.job.RunnerID != 0
	runnerID := t.job.RunnerID
	l.stateMu.Unlock()

	if askRunner {
		l.checkLost(ctx, runnerCtx, t, runnerID)
	}
}

// checkLost completes a job without a result if its repository is gone and its runner
// was not busy for trackingLimit. Nothing else would ever end the job then, and its
// runner would be kept forever.
func (l *Listener) checkLost(ctx, runnerCtx context.Context, t *trackedJob, runnerID int64) {
	runner, err := l.api.GetRunner(ctx, runnerID)

	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	now := l.now()
	switch {
	case err != nil:
		return // The runner manager deletes a runner that Gitea does not know
	case runner.Busy:
		t.lost = time.Time{}
		return
	case t.lost.IsZero() || now.Sub(t.lostSeen) > lostGap:
		t.lost = now
	}
	t.lostSeen = now
	if now.Sub(t.lost) < trackingLimit {
		return
	}
	l.log.Warn().Int64("job_id", t.job.ID).Str("runner", t.runner).Dur("after", trackingLimit).
		Msg("Giving up on a job, since its repository is gone and its runner is not busy")
	l.complete(runnerCtx, t, t.job)
}

// complete passes on that a job is over. If that fails, the next poll tries again. The
// caller holds stateMu.
func (l *Listener) complete(ctx context.Context, t *trackedJob, job Job) {
	if job.RunnerID != 0 || t.stored {
		if err := l.jobs.JobCompleted(ctx, jobEvent(job)); err != nil {
			l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to record that a job completed")
			return
		}
	}
	delete(l.tracked, job.ID)
}

// convergeLoop creates missing runners after each poll, after Wake, and regularly in
// between.
func (l *Listener) convergeLoop(ctx, runnerCtx context.Context) {
	ticker := time.NewTicker(l.convergeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-ticker.C:
		}
		l.converge(ctx, runnerCtx)
	}
}

// converge creates missing runners. Errors are only logged, since the next call tries
// again.
func (l *Listener) converge(ctx, runnerCtx context.Context) {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	if l.last.IsZero() {
		return // Nothing is known about the jobs yet
	}
	groups := l.pools.GroupsOf(config.ProviderGitea)
	demand, err := l.demand(groups)
	if err != nil {
		l.log.Error().Err(err).Msg("Failed to determine the demand for Gitea runners")
		return
	}
	for _, g := range groups {
		if ctx.Err() != nil {
			return
		}
		if err := l.dispatcher.Converge(runnerCtx, g, demand[g.Key()], l.api.JITConfigurer(g.Labels)); err != nil {
			l.log.Error().Err(err).Strs("labels", g.Labels).Msg("Failed to create runners")
		}
	}
}

// demand counts the jobs of each group by its key. A job that a runner has counts for
// the runner's pool, whatever its labels are, since that runner is not free for
// others. The caller holds stateMu.
func (l *Listener) demand(groups []pool.Group) (map[string]dispatcher.Demand, error) {
	enabled := make(map[string]bool, len(groups))
	groupOf := make(map[string]string) // By pool
	for _, g := range groups {
		enabled[g.Key()] = len(l.pools.EnabledConfigs(g)) > 0
		for _, name := range g.Pools {
			groupOf[name] = g.Key()
		}
	}

	demand := make(map[string]dispatcher.Demand, len(groups))
	for _, t := range l.tracked {
		if t.runner != "" {
			r, err := l.store.GetRunner(t.runner)
			if err != nil {
				return nil, fmt.Errorf("failed to load runner %s: %w", t.runner, err)
			}
			if r == nil || slices.Contains([]string{"draining", "terminating", "completed", "failed"}, r.State) {
				continue // It does not count as one that runs a job, so the job must not either
			}
			if key, ok := groupOf[r.PoolID]; ok {
				d := demand[key]
				d.Assigned++
				d.Running++
				demand[key] = d
			}
			continue
		}
		if !t.waiting || len(t.job.Labels) == 0 { // Also if they are too long
			continue
		}
		key, ok := matchGroup(groups, enabled, t.job.Labels)
		if !ok {
			if !t.logged {
				t.logged = true
				l.log.Info().Int64("job_id", t.job.ID).Str("repository", t.job.Repository).Strs("labels", t.job.Labels).
					Msg("No Gitea pool has the labels of a job")
			}
			continue
		}
		d := demand[key]
		d.Assigned++
		demand[key] = d
	}
	return demand, nil
}

// matchGroup returns the key of the group that a waiting job counts for. Any group
// that has all of its labels could run it. The one with the fewest others is chosen,
// and one without an enabled pool only if there is no other.
func matchGroup(groups []pool.Group, enabled map[string]bool, labels []string) (string, bool) {
	var best *pool.Group
	for i := range groups { // Sorted by key
		g := &groups[i]
		if slices.ContainsFunc(labels, func(label string) bool {
			return !slices.Contains(g.Labels, strings.ToLower(label))
		}) {
			continue
		}
		if best == nil || (enabled[g.Key()] && !enabled[best.Key()]) ||
			(enabled[g.Key()] == enabled[best.Key()] && len(g.Labels) < len(best.Labels)) {
			best = g
		}
	}
	if best == nil {
		return "", false
	}
	return best.Key(), true
}

// results are arvm's names for Gitea's conclusions.
var results = map[string]string{
	"success":   "succeeded",
	"failure":   "failed",
	"cancelled": "canceled",
	"skipped":   "skipped",
}

func jobEvent(job Job) types.JobEvent {
	return types.JobEvent{
		Provider:   config.ProviderGitea,
		RequestID:  job.ID,
		RunID:      job.RunID,
		RunnerID:   job.RunnerID,
		RunnerName: job.RunnerName,
		Labels:     job.Labels,
		Repository: job.Repository,
		JobName:    job.Name,
		Result:     results[job.Conclusion],
		QueuedAt:   job.CreatedAt,
		StartedAt:  job.StartedAt,
		FinishedAt: job.CompletedAt,
	}
}

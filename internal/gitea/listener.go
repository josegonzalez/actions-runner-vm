package gitea

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// These limit the requests for single jobs after each poll, so that many jobs
	// that end at once do not hold up the next one. The jobs that are left have
	// their turn after the next poll. Those of arvm's runners and the others have
	// limits of their own. lookupTimeout is for one job.
	maxLookups     = 100
	lookupsTimeout = 15 * time.Second
	lookupTimeout  = 5 * time.Second

	// maxMissing is how many jobs without a runner of arvm are remembered after
	// they left the lists. Without it, users could fill arvm's memory by creating
	// and canceling jobs.
	maxMissing = 10000
	// maxWaits is for how many listed jobs arvm remembers since when they wait. The
	// waiting times of others are not known.
	maxWaits = maxListJobs
	// maxLabelSets is for how many sets of labels arvm logs that no pool has them
	maxLabelSets = 100

	// maxRetryWait is the longest wait after a poll that failed, unless the backoff is
	// longer already
	maxRetryWait = 10 * time.Second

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

// Dispatcher creates runners to meet demand. A runner counts for the usage of its pool
// once Converge returns.
type Dispatcher interface {
	Converge(ctx context.Context, g pool.Group, demand dispatcher.Demand, jit types.JITConfigurer) error
}

// JobTracker is told about jobs that start and complete.
type JobTracker interface {
	JobStarted(event types.JobEvent) error
	JobCompleted(ctx context.Context, event types.JobEvent) error
	// JobGivenBack is called if a job that started waits for a runner again, or has
	// another one now. runner is the ID of arvm's runner that it left, which may be gone. With
	// forget, the record of the job is not needed any more, since the job itself moved.
	// Otherwise nothing will say how the job of the record ended
	JobGivenBack(runner string, event types.JobEvent, forget bool) error
	// JobsChecked is called after each poll that worked, once the jobs that ended before it
	// began were passed on. unanswered has the IDs of arvm's runners whose job is in no
	// list and about which Gitea did not answer
	JobsChecked(began time.Time, unanswered []string)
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

	// last is when the last poll worked, or nil. It is not protected, since stateMu can
	// be held for long
	last atomic.Pointer[time.Time]

	// stateMu protects the fields below. Converge runs while it is held, since it
	// would create a runner too many if it saw that a job's runner is done, but not
	// that the job is.
	stateMu    sync.Mutex
	tracked    map[int64]*trackedJob // By the ID of the job
	loaded     bool                  // The unfinished jobs of the store are tracked
	incomplete bool                  // The jobs of the last poll were not all
	waits      map[int64]*wait       // By the ID of the job, for those that are listed or tracked
	polled     bool                  // Since arvm started, and waits had room for all jobs
	whole      bool                  // The last poll worked, and waits has all of its jobs
	forgot     bool                  // Jobs were forgotten because of maxMissing
	labelSets  map[string]bool       // The labels that were logged since no pool has them
}

// wait says since when a job waits for a runner.
type wait struct {
	runID int64
	// since is when arvm first saw the job wait. It is zero if that is not known, or if
	// the wait is over
	since time.Time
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
	warned  bool // That Gitea does not say what became of it

	missing time.Time // Since when Gitea says nothing about the job. Zero if it does
	asked   time.Time // When arvm last asked for it
	// unanswered is set while the job is missing and Gitea has not answered since the last
	// lists
	unanswered bool
	// lost is since when the job's repository is gone and its runner not busy, and
	// lostSeen when that was last so
	lost, lostSeen time.Time
}

// ours reports whether the job matters even if it does not wait any more.
func (t *trackedJob) ours() bool { return t.runner != "" || t.stored }

// givenBack reports whether the job has left the runner that it had. Gitea takes a job
// back from a runner that did not get the answer with the job.
func (t *trackedJob) givenBack(job Job) bool {
	return t.stored && t.job.RunnerID != 0 && job.RunnerID != t.job.RunnerID &&
		(job.RunnerID != 0 || job.Status != JobInProgress)
}

// same reports whether a job with the same ID is this one for sure. After Gitea was
// installed again, it can be another one.
func (j Job) same(other Job) bool {
	return j.Repository != "" && j.Repository == other.Repository && j.RunID != 0 && j.RunID == other.RunID
}

// replacedBy reports whether a job with the same ID is another one for sure. A run keeps
// its ID if its repository is renamed.
func (j Job) replacedBy(other Job) bool {
	return j.RunID != 0 && other.RunID != 0 && j.RunID != other.RunID
}

// hasLeft is like givenBack, but also works if the runner was gone when arvm started.
// Its ID in Gitea is not known then, so only a job that waits, or that another runner of
// arvm has, has left it for sure. A job whose ID now stands for another one is over. The
// caller holds stateMu.
func (l *Listener) hasLeft(t *trackedJob, job Job) bool {
	if t.stored && t.runner != "" && t.job.replacedBy(job) {
		return true
	}
	if !t.stored || t.runner == "" || t.job.RunnerID != 0 {
		return t.givenBack(job)
	}
	if !t.job.same(job) {
		return false
	}
	if job.RunnerID == 0 {
		return job.Status != JobInProgress && job.Status != JobCompleted
	}
	r, err := l.runnerOf(job)
	if err != nil {
		l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to load the runner of a job")
	}
	return r != nil && r.ID != t.runner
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
		waits:            make(map[int64]*wait),
		labelSets:        make(map[string]bool),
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
// then. It does not wait for anything.
func (l *Listener) LastResponse() time.Time {
	if last := l.last.Load(); last != nil {
		return *last
	}
	return time.Time{}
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
			// A long interval would make a short failure last much longer
			wait = max(min(wait, maxRetryWait), backoff)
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
	began := l.now()
	// A job that starts in the meantime is in both lists instead of in none
	queued, err := l.api.ListJobs(ctx, JobQueued)
	if err != nil {
		l.missedPoll()
		return err
	}
	running, err := l.api.ListJobs(ctx, JobInProgress)
	if err != nil {
		l.missedPoll()
		return err
	}

	ours, others := l.update(queued, running)
	l.Wake()
	l.lookUpAll(ctx, runnerCtx, ours)
	l.lookUpAll(ctx, runnerCtx, others)
	if len(ours)+len(others) > 0 {
		l.Wake()
	}
	if ctx.Err() == nil {
		l.jobs.JobsChecked(began, l.unanswered())
	}
	return nil
}

// missedPoll notes that jobs may have begun to wait without arvm seeing it.
func (l *Listener) missedPoll() {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	l.whole = false
}

// unanswered returns the IDs of arvm's runners whose job may have ended without arvm
// knowing it.
func (l *Listener) unanswered() []string {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	var runners []string
	for _, t := range l.tracked {
		if t.runner != "" && t.unanswered {
			runners = append(runners, t.runner)
		}
	}
	return runners
}

// lookUpAll asks for as many jobs as the limits allow.
func (l *Listener) lookUpAll(ctx, runnerCtx context.Context, missing []missingJob) {
	limited, cancel := context.WithTimeout(ctx, lookupsTimeout)
	defer cancel()
	requests := 0
	for _, m := range missing {
		if requests == maxLookups || limited.Err() != nil {
			return
		}
		if l.lookUp(limited, runnerCtx, m) {
			requests++
		}
	}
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

// update applies two lists. It returns the jobs that are in neither, in the order in
// which to ask for them: those of arvm's runners, and the others.
func (l *Listener) update(queued, running *JobList) (ours, others []missingJob) {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	now := l.now()
	l.last.Store(&now)
	complete := l.noteIncomplete(queued, running)

	listed := make(map[int64]bool, len(queued.Jobs)+len(running.Jobs))
	jobs := make([]Job, 0, len(queued.Jobs)+len(running.Jobs))
	for _, list := range [][]Job{running.Jobs, queued.Jobs} {
		for _, job := range list {
			if !listed[job.ID] {
				listed[job.ID] = true
				jobs = append(jobs, job)
			}
		}
	}
	// A job that was skipped does not come back with fewer data, so it does not matter for
	// the waits of others
	l.noteWaits(jobs, listed, queued.Incomplete == nil && running.Incomplete == nil)
	// First, since the runner of such a job can have another one already
	for _, job := range jobs {
		l.giveBack(job)
	}
	groups := l.pools.GroupsOf(config.ProviderGitea)
	withoutPool := 0
	for _, job := range jobs {
		if !l.see(groups, job) {
			withoutPool++
			l.logLabels(job)
		}
	}
	if withoutPool > 0 {
		l.log.Debug().Int("jobs", withoutPool).Msg("No Gitea pool has the labels of some jobs")
	}

	var missing []*trackedJob
	for id, t := range l.tracked {
		if listed[id] {
			continue
		}
		if t.missing.IsZero() {
			t.missing = now
		}
		t.unanswered = true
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
	// The longest wait for an answer first, so that each has its turn
	slices.SortFunc(missing, func(a, b *trackedJob) int {
		return cmp.Or(a.since().Compare(b.since()), cmp.Compare(a.job.ID, b.job.ID))
	})
	for _, t := range l.limitMissing(missing) {
		m := missingJob{t.job.ID, t.job.Repository}
		if t.ours() {
			ours = append(ours, m)
		} else {
			others = append(others, m)
		}
	}
	return ours, others
}

// noteWaits remembers since when the listed jobs wait, and forgets the jobs that are gone.
// complete says whether the lists have all jobs that arvm can read. The caller holds
// stateMu.
func (l *Listener) noteWaits(jobs []Job, listed map[int64]bool, complete bool) {
	room := true
	for id := range l.waits {
		if !listed[id] && l.tracked[id] == nil {
			delete(l.waits, id)
		}
	}
	for _, job := range jobs {
		w := l.waits[job.ID]
		if w != nil && !(Job{RunID: w.runID}).replacedBy(job) {
			continue
		}
		if w == nil && len(l.waits) >= maxWaits {
			room = false
			continue
		}
		w = &wait{runID: job.RunID}
		// A job that was waiting before arvm started, or for which there was no room, has no
		// known start. One that arvm never saw waiting did not wait for longer than the time
		// since the poll before
		if job.Status == JobQueued && l.polled || job.Status != JobQueued && l.whole {
			w.since = l.now()
		}
		l.waits[job.ID] = w
	}
	l.polled, l.whole = room, room && complete
}

// waited returns how long a job waited until it started, or nil if that is not known. The
// caller holds stateMu.
func (l *Listener) waited(job Job) *time.Duration {
	w := l.waits[job.ID]
	if w == nil || w.since.IsZero() {
		return nil
	}
	// Both ends are when arvm noticed them, since the clock of Gitea can be wrong
	end := l.now()
	var ran time.Duration
	if job.Status == JobCompleted {
		if job.StartedAt.IsZero() || job.CompletedAt.Before(job.StartedAt) {
			return nil
		}
		ran = job.CompletedAt.Sub(job.StartedAt)
		// The answer about the job can come many polls after it left the lists
		if t := l.tracked[job.ID]; t != nil && !t.missing.IsZero() {
			end = t.missing
		}
	}
	d := max(end.Sub(w.since), 0) - ran
	return new(max(d, 0))
}

// waitOver notes that the wait of a job counted, so that it does not count again if Gitea
// takes the job back from its runner. The caller holds stateMu.
func (l *Listener) waitOver(id int64) {
	if w := l.waits[id]; w != nil {
		w.since = time.Time{}
	}
}

// since returns when arvm last asked for a job, or when it left the lists.
func (t *trackedJob) since() time.Time {
	if t.asked.After(t.missing) {
		return t.asked
	}
	return t.missing
}

// limitMissing forgets the jobs that left the lists first if there are too many. The
// caller holds stateMu.
func (l *Listener) limitMissing(missing []*trackedJob) []*trackedJob {
	var others []*trackedJob
	for _, t := range missing {
		if !t.ours() {
			others = append(others, t)
		}
	}
	excess := len(others) - maxMissing
	if excess <= 0 {
		return missing
	}
	if !l.forgot {
		l.forgot = true
		l.log.Warn().Int("limit", maxMissing).
			Msg("Too many jobs left the lists of Gitea at about the same time, so arvm forgets the oldest ones")
	}
	slices.SortFunc(others, func(a, b *trackedJob) int {
		return cmp.Or(a.missing.Compare(b.missing), cmp.Compare(a.job.ID, b.job.ID))
	})
	for _, t := range others[:excess] {
		delete(l.tracked, t.job.ID)
	}
	return slices.DeleteFunc(missing, func(t *trackedJob) bool { return l.tracked[t.job.ID] != t })
}

// logLabels logs once for each set of labels that no pool has it. The caller holds
// stateMu.
func (l *Listener) logLabels(job Job) {
	if len(job.Labels) == 0 || len(l.labelSets) >= maxLabelSets {
		return
	}
	labels := slices.Clone(job.Labels)
	for i := range labels {
		labels[i] = strings.ToLower(labels[i])
	}
	slices.Sort(labels)
	key := fmt.Sprintf("%q", slices.Compact(labels))
	if l.labelSets[key] {
		return
	}
	l.labelSets[key] = true
	l.log.Info().Int64("job_id", job.ID).Str("repository", job.Repository).Strs("labels", job.Labels).
		Msg("No Gitea pool has the labels of a job")
	if len(l.labelSets) == maxLabelSets {
		l.log.Info().Int("limit", maxLabelSets).Msg("Not logging further labels that no Gitea pool has")
	}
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

// giveBack frees the runner of a job that Gitea took back from it. The runner would
// otherwise seem to be busy forever. The caller holds stateMu.
func (l *Listener) giveBack(job Job) {
	t := l.tracked[job.ID]
	if t == nil || !l.hasLeft(t, job) {
		return
	}
	if err := l.jobs.JobGivenBack(t.runner, jobEvent(t.job), t.job.same(job)); err != nil {
		// The next poll tries again
		l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to record that a job left its runner")
		return
	}
	delete(l.tracked, job.ID)
	for _, other := range l.tracked {
		if other.runner == t.runner {
			// The runner manager did not take it while the runner had this one
			other.started = false
		}
	}
}

// see updates a job that Gitea knows and that is not completed. It returns false if no
// pool can run it. The caller holds stateMu and has called giveBack.
func (l *Listener) see(groups []pool.Group, job Job) (hasPool bool) {
	t := l.tracked[job.ID]
	if t != nil && l.hasLeft(t, job) {
		return true // That could not be recorded
	}
	if t == nil || (t.stored && job.RunnerID == 0 && job.Status != JobInProgress) {
		// The runner that a stored job had is gone
		t = &trackedJob{}
	}
	t.missing, t.lost, t.unanswered = time.Time{}, time.Time{}, false
	if job.RunnerID != 0 || t.stored {
		r, err := l.runnerOf(job)
		switch {
		case err != nil:
			// The next poll tries again
			l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to load the runner of a job")
			return true
		case r != nil:
			if t.runner != "" && t.runner != r.ID {
				// Another job with the same ID, from after Gitea was installed again
				t = &trackedJob{}
			}
			t.runner = r.ID
		case !t.stored:
			// Another runner has it, so that arvm has nothing to do with it
			delete(l.tracked, job.ID)
			return true
		default:
			return true // Only the end of the job still matters
		}
	} else if _, ok := matchGroup(groups, nil, job.Labels); !ok {
		delete(l.tracked, job.ID)
		return len(job.Labels) == 0 && !job.LabelsTooLong
	}
	t.job = job
	t.waiting = job.Status == JobQueued && t.runner == ""
	l.tracked[job.ID] = t

	if t.runner == "" || t.started {
		return true
	}
	t.stored = true
	event := jobEvent(job)
	event.Waited = l.waited(job)
	if err := l.jobs.JobStarted(event); err != nil {
		l.log.Error().Err(err).Int64("job_id", job.ID).Msg("Failed to record that a job started")
		return true
	}
	t.started = true
	l.waitOver(job.ID)
	return true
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
// have changed its place in the list while that was read. It returns false if the job was
// forgotten in the meantime, together with others of its repository.
func (l *Listener) lookUp(parent, runnerCtx context.Context, m missingJob) (asked bool) {
	l.stateMu.Lock()
	t := l.tracked[m.id]
	if t == nil {
		l.stateMu.Unlock()
		return false
	}
	t.asked = l.now() // Also without an answer, so that the others come first next time
	l.stateMu.Unlock()

	ctx, cancel := context.WithTimeout(parent, lookupTimeout)
	defer cancel()
	job, err := l.api.GetJob(ctx, m.repository, m.id)
	if err != nil && errors.Is(parent.Err(), context.Canceled) {
		return true // arvm stops
	}

	l.stateMu.Lock()
	if err == nil {
		l.giveBack(*job)
	}
	switch {
	case err == nil && job.Status == JobCompleted:
		if l.hasLeft(t, *job) {
			if l.tracked[m.id] != nil {
				break // That could not be recorded, so the next poll tries again
			}
			// The ID of the old runner can stand for another one too, and a completed job
			// has no name of its runner
			if r, err := l.runnerOf(*job); err == nil && (r == nil || r.ID == t.runner) {
				break // arvm has nothing to do with it any more
			}
			t = &trackedJob{}
		} else if job.RunnerID == 0 {
			job.RunnerID = t.job.RunnerID
		}
		l.complete(runnerCtx, t, *job)
	case err == nil:
		l.see(l.pools.GroupsOf(config.ProviderGitea), *job)
	case errors.Is(err, ErrNotFound):
		gone := t.job
		gone.Conclusion = ""
		l.complete(runnerCtx, t, gone)
	default:
		if errors.Is(err, ErrRepositoryNotFound) {
			t.unanswered = false // There will not be another answer
			l.forgetRepository(runnerCtx, m.repository)
		}
		if l.tracked[m.id] == t && t.stored && !t.warned {
			t.warned = true
			l.log.Warn().Err(err).Int64("job_id", m.id).Msg("Cannot tell whether a job is completed, trying again")
		}
	}
	askRunner := errors.Is(err, ErrRepositoryNotFound) && l.tracked[m.id] == t && t.runner != "" && t.job.RunnerID != 0
	runnerID := t.job.RunnerID
	l.stateMu.Unlock()

	if askRunner {
		l.checkLost(ctx, runnerCtx, t, runnerID)
	}
	return true
}

// forgetRepository forgets the jobs of a repository that is gone. Those that a runner of
// arvm had still matter for it. Once arvm has no such runner any more, nothing can say
// how its job ended, so the job is completed without a result. The caller holds stateMu.
func (l *Listener) forgetRepository(ctx context.Context, repository string) {
	ended := 0
	for id, t := range l.tracked {
		if t.job.Repository != repository || t.missing.IsZero() {
			continue
		}
		if !t.ours() {
			delete(l.tracked, id)
			continue
		}
		r, err := l.store.GetRunner(t.runner)
		if err != nil {
			l.log.Error().Err(err).Int64("job_id", id).Msg("Failed to load the runner of a job")
		} else if r == nil {
			if l.complete(ctx, t, t.job); l.tracked[id] == nil {
				ended++
			}
		}
	}
	if ended > 0 {
		l.log.Warn().Str("repository", repository).Int("jobs", ended).
			Msg("Completed jobs without a result, since their repository and their runners are gone")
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
		event := jobEvent(job)
		if job.Status == JobCompleted {
			event.Waited = l.waited(job)
		}
		if err := l.jobs.JobCompleted(ctx, event); err != nil {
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
	if l.last.Load() == nil {
		return // Nothing is known about the jobs yet
	}
	groups := l.pools.GroupsOf(config.ProviderGitea)
	demand, waiting, err := l.demand(groups)
	if err != nil {
		l.log.Error().Err(err).Msg("Failed to determine the demand for Gitea runners")
		return
	}
	l.shareOut(ctx, runnerCtx, groups, demand, waiting)
	for _, g := range groups {
		if ctx.Err() != nil {
			return
		}
		l.convergeGroup(runnerCtx, g, demand[g.Key()])
	}
}

func (l *Listener) convergeGroup(ctx context.Context, g pool.Group, demand dispatcher.Demand) {
	if err := l.dispatcher.Converge(ctx, g, demand, l.api.JITConfigurer(g.Labels)); err != nil {
		l.log.Error().Err(err).Strs("labels", g.Labels).Msg("Failed to create runners")
	}
}

// shareOut creates runners one at a time, each for the group with the oldest job that
// has none, until no group gets one. Otherwise the group that comes first could take
// all places of max_concurrent_runners forever. min_runners come later, when Converge
// gets the whole demand. The caller holds stateMu.
func (l *Listener) shareOut(ctx, runnerCtx context.Context, groups []pool.Group, demand map[string]dispatcher.Demand, waiting map[string][]int64) {
	type share struct {
		group   pool.Group
		demand  dispatcher.Demand
		waiting []int64 // The IDs of the jobs without a runner, oldest first
		serving int
	}
	serving := func(g pool.Group) (int, error) {
		total := 0
		for _, name := range g.Pools {
			usage, err := l.pools.GetUsage(name)
			if err != nil {
				return 0, fmt.Errorf("failed to count runners of pool %s: %w", name, err)
			}
			total += usage.Serving
		}
		return total, nil
	}

	var shares []*share
	for _, g := range groups {
		n, err := serving(g)
		if err != nil {
			l.log.Error().Err(err).Msg("Failed to share out runners")
			return
		}
		s := &share{group: g, demand: demand[g.Key()], waiting: waiting[g.Key()], serving: n}
		// The runners that are not busy take the oldest jobs
		if free := n - s.demand.Running; free > 0 {
			s.waiting = s.waiting[min(free, len(s.waiting)):]
		}
		if len(s.waiting) > 0 {
			shares = append(shares, s)
		}
	}

	// With one group left, the whole demand has the same result
	for len(shares) > 1 && ctx.Err() == nil {
		s := slices.MinFunc(shares, func(a, b *share) int { return cmp.Compare(a.waiting[0], b.waiting[0]) })
		one := s.demand
		one.Assigned = s.serving + 1
		for _, p := range l.pools.EnabledConfigs(s.group) {
			one.Assigned -= p.MinRunners // Converge adds them
		}
		l.convergeGroup(runnerCtx, s.group, one)
		n, err := serving(s.group)
		if err != nil {
			l.log.Error().Err(err).Msg("Failed to share out runners")
			return
		}
		if n > s.serving {
			s.serving = n
			s.waiting = s.waiting[1:]
		} else {
			s.waiting = nil // There is no room, or its pools wait after a failure
		}
		shares = slices.DeleteFunc(shares, func(s *share) bool { return len(s.waiting) == 0 })
	}
	if len(shares) == 1 {
		l.convergeGroup(runnerCtx, shares[0].group, shares[0].demand)
	}
}

// demand counts the jobs of each group by its key. A job that a runner has counts for
// the runner's pool, whatever its labels are, since that runner is not free for
// others. waiting has the IDs of the waiting jobs, oldest first. The caller holds
// stateMu.
func (l *Listener) demand(groups []pool.Group) (demand map[string]dispatcher.Demand, waiting map[string][]int64, err error) {
	enabled := make(map[string]bool, len(groups))
	groupOf := make(map[string]string) // By pool
	for _, g := range groups {
		enabled[g.Key()] = len(l.pools.EnabledConfigs(g)) > 0
		for _, name := range g.Pools {
			groupOf[name] = g.Key()
		}
	}

	demand = make(map[string]dispatcher.Demand, len(groups))
	waiting = make(map[string][]int64, len(groups))
	for _, t := range l.tracked {
		if t.runner != "" {
			r, err := l.store.GetRunner(t.runner)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to load runner %s: %w", t.runner, err)
			}
			if r == nil || slices.Contains([]string{"draining", "kept", "terminating", "completed", "failed"}, r.State) {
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
		if !t.waiting {
			continue
		}
		key, ok := matchGroup(groups, enabled, t.job.Labels)
		if !ok {
			continue
		}
		waiting[key] = append(waiting[key], t.job.ID)
		d := demand[key]
		d.Assigned++
		demand[key] = d
	}
	for _, ids := range waiting {
		slices.Sort(ids)
	}
	return demand, waiting, nil
}

// matchGroup returns the key of the group that a waiting job counts for. Any group
// that has all of its labels could run it. The one with the fewest others is chosen,
// and one without an enabled pool only if there is no other. A job without labels has
// none, also if they were too long to keep.
func matchGroup(groups []pool.Group, enabled map[string]bool, labels []string) (string, bool) {
	if len(labels) == 0 {
		return "", false
	}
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

package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// defaultRunnerGroupID is the ID of the default runner group in every scope.
const defaultRunnerGroupID = 1

// scaleSetUpdateTimeout limits the change of an existing scale set, including
// retries. Its session is opened afterwards, also if the change failed.
const scaleSetUpdateTimeout = 10 * time.Second

// Dispatcher creates runners to meet demand.
type Dispatcher interface {
	Capacity(g pool.Group) (int, error)
	Converge(ctx context.Context, g pool.Group, demand dispatcher.Demand, jit types.JITConfigurer) error
}

// JobTracker is told about jobs that start and complete.
type JobTracker interface {
	JobStarted(event types.JobEvent) error
	JobCompleted(ctx context.Context, event types.JobEvent) error
}

// session is an open message session of a scale set.
type session interface {
	listener.Client
	Close(ctx context.Context) error
}

// currentSession is a session whose requests for messages have the capacity of that
// moment. The listener only learns of a new one with a message or in convergeLoop.
type currentSession struct {
	session
	capacity func() (int, error)
	log      *logging.Logger
}

func (s currentSession) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	if capacity, err := s.capacity(); err != nil {
		s.log.Error().Err(err).Msg("Failed to determine capacity, using the last one")
	} else {
		maxCapacity = capacity
	}
	return s.session.GetMessage(ctx, lastMessageID, maxCapacity)
}

// scaleSetAPI is the part of the scale set API the listener uses.
type scaleSetAPI interface {
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	ListRunnerScaleSets(ctx context.Context, runnerGroupID int) ([]scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	UpdateRunnerScaleSet(ctx context.Context, scaleSetID int, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	OpenSession(ctx context.Context, scaleSetID int, owner string) (session, error)
}

// scaleSetClient adapts scaleSetCalls to scaleSetAPI.
type scaleSetClient struct {
	scaleSetCalls
}

func (c scaleSetClient) OpenSession(ctx context.Context, scaleSetID int, owner string) (session, error) {
	return c.openSession(ctx, scaleSetID, owner)
}

// Listener receives jobs through one runner scale set per group of pools.
type Listener struct {
	api        scaleSetAPI
	prefix     string
	owner      string
	groups     []pool.Group
	dispatcher Dispatcher
	jobs       JobTracker
	log        *logging.Logger
	newRunners *rateLimit        // For the JIT configs of all scale sets
	changed    sync.Map          // Names of the scale sets that disableUpdates tried to change
	responses  []*responses      // One for each group
	wakes      []chan struct{}   // Like responses
	order      func(n int) []int // The order in which Wake goes through wakes

	convergeInterval time.Duration
	minBackoff       time.Duration
	maxBackoff       time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewListener creates a new listener. prefix starts the names of its scale sets.
func NewListener(client *Client, prefix string, groups []pool.Group, d Dispatcher, jobs JobTracker, log *logging.Logger) *Listener {
	return newListener(scaleSetClient{client.scaleSets}, prefix, groups, d, jobs, log)
}

func newListener(api scaleSetAPI, prefix string, groups []pool.Group, d Dispatcher, jobs JobTracker, log *logging.Logger) *Listener {
	owner, err := os.Hostname()
	if err != nil {
		owner = "arvm"
	}
	answers, wakes := make([]*responses, len(groups)), make([]chan struct{}, len(groups))
	for i := range answers {
		answers[i], wakes[i] = &responses{}, make(chan struct{}, 1)
	}
	return &Listener{
		api:              api,
		prefix:           prefix,
		owner:            owner,
		groups:           groups,
		dispatcher:       d,
		jobs:             jobs,
		log:              log,
		newRunners:       newRateLimit("new runners", log),
		responses:        answers,
		wakes:            wakes,
		order:            rand.Perm,
		convergeInterval: 10 * time.Second,
		minBackoff:       5 * time.Second,
		maxBackoff:       5 * time.Minute,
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
	for i, g := range l.groups {
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			// Runners keep provisioning with ctx when only the listener stops
			l.run(listenCtx, ctx, g, l.responses[i], l.wakes[i])
		}()
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		l.warnUnused(listenCtx)
	}()

	l.log.Info().Int("scale_sets", len(l.groups)).Msg("GitHub listener started")
	return nil
}

// Stop stops listening and closes the message sessions. The scale sets are
// kept, so that GitHub queues jobs for them in the meantime.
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
	l.log.Info().Msg("GitHub listener stopped")
}

// Wake looks for missing runners in all groups at once instead of at the next check. It
// does not wait for that. Several calls during a check lead to one more. The order is
// random, since the first group often gets the only free place.
func (l *Listener) Wake() {
	for _, i := range l.order(len(l.wakes)) {
		select {
		case l.wakes[i] <- struct{}{}:
		default:
		}
	}
}

// scaleSetName returns a name that stays the same as long as the labels do.
func scaleSetName(prefix string, g pool.Group) string {
	sum := sha256.Sum256([]byte(g.Key()))
	return prefix + "-" + hex.EncodeToString(sum[:])[:12]
}

// warnUnused logs scale sets that no pool uses anymore. GitHub may still assign
// jobs to them, which then never run.
func (l *Listener) warnUnused(ctx context.Context) {
	sets, err := unusedScaleSets(ctx, l.api, l.prefix, l.groups)
	if err != nil {
		if ctx.Err() == nil {
			l.log.Warn().Err(err).Msg("Failed to look for unused scale sets")
		}
		return
	}
	for _, set := range sets {
		l.log.Warn().Str("scale_set", set.Name).Strs("labels", labelNames(set)).
			Msg(UnusedMessage + " " + UnusedAdvice + "arvm scale-set prune")
	}
}

// LastResponse returns when GitHub last answered for the scale set for which that
// is the longest ago. It is zero until GitHub has answered for all of them, and ok
// is false if there are none.
func (l *Listener) LastResponse() (last time.Time, ok bool) {
	for i, r := range l.responses {
		if t := r.time(); i == 0 || t.Before(last) {
			last = t
		}
	}
	return last, len(l.responses) > 0
}

// responses has when GitHub last answered for a scale set. Errors, such as a rate
// limit, do not count.
type responses struct {
	mu   sync.Mutex
	last time.Time
	// unanswered is whether no request for messages worked since the last session
	unanswered bool
}

// opened records a new session. It only counts if it is the first one, or if the
// one before it could get messages. Otherwise arvm would seem to work if it can
// open sessions, but gets no jobs in any of them.
func (r *responses) opened() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.unanswered {
		r.last = time.Now()
	}
	r.unanswered = true
}

// answered records that a request for messages worked.
func (r *responses) answered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last, r.unanswered = time.Now(), false
}

func (r *responses) time() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// run listens for a group's jobs, reconnecting until ctx is done. It
// records in answers when GitHub answers, and looks for missing runners after wake.
func (l *Listener) run(ctx, runnerCtx context.Context, g pool.Group, answers *responses, wake <-chan struct{}) {
	backoff := l.minBackoff
	for {
		started := time.Now()
		err := l.listen(ctx, runnerCtx, g, answers, wake)
		if ctx.Err() != nil {
			return
		}

		if time.Since(started) > l.maxBackoff {
			// The connection worked for a while, so this is a new problem
			backoff = l.minBackoff
		}
		wait := retryWait(err, backoff)
		l.log.Error().Err(err).Strs("labels", g.Labels).Dur("retry_in", wait).Msg("Lost connection to the scale set")

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, l.maxBackoff)
	}
}

// retryWait returns how long to wait before connecting again after err: backoff,
// or longer if GitHub limits the rate of requests.
func retryWait(err error, backoff time.Duration) time.Duration {
	var limit *scaleset.RateLimitError
	if !errors.As(err, &limit) {
		return backoff
	}
	wait := limit.RetryAfter
	if wait <= 0 && limit.Kind == scaleset.RateLimitSecondary {
		wait = secondaryRateLimitWait
	}
	return max(backoff, min(wait, maxRateLimitWait))
}

// listen opens a session for the group's scale set and handles its messages
// until an error occurs.
func (l *Listener) listen(ctx, runnerCtx context.Context, g pool.Group, answers *responses, wake <-chan struct{}) error {
	set, err := l.ensureScaleSet(ctx, g)
	if err != nil {
		return err
	}

	sess, err := l.api.OpenSession(ctx, set.ID, l.owner)
	if err != nil {
		return fmt.Errorf("failed to open message session: %w", err)
	}
	answers.opened()
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := sess.Close(closeCtx); err != nil {
			l.log.Warn().Err(err).Str("scale_set", set.Name).Msg("Failed to close message session")
		}
	}()

	capacity, err := l.dispatcher.Capacity(g)
	if err != nil {
		return err
	}
	current := currentSession{sess, func() (int, error) { return l.dispatcher.Capacity(g) }, l.log}
	messages, err := listener.New(current, listener.Config{ScaleSetID: set.ID, MaxRunners: capacity})
	if err != nil {
		return fmt.Errorf("failed to create message listener: %w", err)
	}

	s := &scaler{
		group:      g,
		session:    sess,
		dispatcher: l.dispatcher,
		jobs:       l.jobs,
		runnerCtx:  runnerCtx,
		answered:   answers.answered,
		setMax:     messages.SetMaxRunners,
		newRunners: l.newRunners,
		log:        l.log,
		jit: func(ctx context.Context, name string) (*types.JITConfig, error) {
			var jit *scaleset.RunnerScaleSetJitRunnerConfig
			if err := l.newRunners.do(func() (err error) {
				jit, err = l.api.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, set.ID)
				return err
			}); err != nil {
				return nil, err
			}
			if jit == nil || jit.Runner == nil {
				return nil, errors.New("GitHub returned no runner")
			}
			return &types.JITConfig{RunnerID: int64(jit.Runner.ID), Encoded: jit.EncodedJITConfig}, nil
		},
	}

	l.log.Info().Str("scale_set", set.Name).Strs("labels", g.Labels).Strs("pools", g.Pools).Msg("Listening for jobs")

	convergeCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.convergeLoop(convergeCtx, l.convergeInterval, wake)
	}()
	defer func() {
		cancel()
		<-done
	}()

	return messages.Run(ctx, s)
}

// ensureScaleSet returns the group's scale set, creating it if needed.
func (l *Listener) ensureScaleSet(ctx context.Context, g pool.Group) (*scaleset.RunnerScaleSet, error) {
	name := scaleSetName(l.prefix, g)
	set, err := l.api.GetRunnerScaleSet(ctx, defaultRunnerGroupID, name)
	if err != nil {
		return nil, fmt.Errorf("failed to look up scale set %s: %w", name, err)
	}
	if set != nil {
		l.disableUpdates(ctx, set)
		return set, nil
	}

	labels := make([]scaleset.Label, 0, len(g.Labels))
	for _, label := range g.Labels {
		labels = append(labels, scaleset.Label{Name: label})
	}
	set, err = l.api.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name:          name,
		RunnerGroupID: defaultRunnerGroupID,
		Labels:        labels,
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create scale set %s: %w", name, err)
	}
	l.log.Info().Str("scale_set", name).Strs("labels", g.Labels).Msg("Created scale set")
	return set, nil
}

// disableUpdates turns off the runner's own updates for a scale set that was
// created without this setting. Runners work without it, so an error is only
// logged, and each scale set is only tried once.
func (l *Listener) disableUpdates(ctx context.Context, set *scaleset.RunnerScaleSet) {
	if set.RunnerSetting.DisableUpdate || l.newRunners.active() != nil {
		return // During a rate limit, the next connection can still do it
	}
	if _, tried := l.changed.LoadOrStore(set.Name, true); tried {
		return
	}

	// Everything that GitHub returned is sent back, except for its statistics
	change := *set
	change.Labels = slices.Clone(set.Labels) // The client can change these
	change.Statistics = nil
	change.RunnerSetting.DisableUpdate = true

	updateCtx, cancel := context.WithTimeout(ctx, scaleSetUpdateTimeout)
	defer cancel()
	updated, err := l.api.UpdateRunnerScaleSet(updateCtx, set.ID, &change)
	if ctx.Err() != nil {
		return
	}
	if err == nil && (updated == nil || !updated.RunnerSetting.DisableUpdate) {
		err = errors.New("GitHub ignored the change")
	}
	if err != nil {
		l.log.Warn().Err(err).Str("scale_set", set.Name).
			Msg("Failed to turn off the updates of the Actions runner, so runners may still update themselves before a job. arvm tries again after a restart")
		return
	}
	l.log.Info().Str("scale_set", set.Name).Msg("Turned off the updates of the Actions runner")
}

// scaler handles the messages of one scale set.
type scaler struct {
	group      pool.Group
	session    session
	dispatcher Dispatcher
	jobs       JobTracker
	jit        types.JITConfigurer
	runnerCtx  context.Context
	answered   func() // Called for each answer to a request for messages
	setMax     func(int)
	newRunners *rateLimit
	log        *logging.Logger

	mu     sync.Mutex
	demand *dispatcher.Demand // nil until the first statistics arrive, and after an error
}

var _ listener.Scaler = (*scaler)(nil)

// Scale handles a message. Messages are delivered again after an error, so each
// step can be repeated.
func (s *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		s.answered()
		return nil
	}

	if len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			ids = append(ids, job.RunnerRequestID)
		}
		if _, err := s.session.AcquireJobs(ctx, ids); err != nil {
			s.mu.Lock()
			s.demand = nil
			s.mu.Unlock()
			return fmt.Errorf("failed to acquire jobs: %w", err)
		}
	}
	if msg.MessageID != listener.InitialMessageID {
		// Not before, since arvm gets no jobs if it cannot acquire them
		s.answered()
	}

	if err := s.update(msg); err != nil {
		return err
	}
	s.converge()
	return nil
}

// update applies the job events and the demand of a message. It holds the lock
// throughout, since converge would create a runner too many if it saw that a
// job's runner is done, but not that the job is. After an error, only some of
// the events are applied, so converge does nothing until the next connection.
func (s *scaler) update(msg *scaleset.RunnerScaleSetMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, job := range msg.JobStartedMessages {
		if err := s.jobs.JobStarted(jobEvent(job.JobMessageBase, job.RunnerID, job.RunnerName, "")); err != nil {
			s.demand = nil
			return err
		}
	}
	for _, job := range msg.JobCompletedMessages {
		if err := s.jobs.JobCompleted(s.runnerCtx, jobEvent(job.JobMessageBase, job.RunnerID, job.RunnerName, job.Result)); err != nil {
			s.demand = nil
			return err
		}
	}

	if msg.Statistics != nil {
		s.demand = &dispatcher.Demand{
			Assigned: msg.Statistics.TotalAssignedJobs,
			Running:  msg.Statistics.TotalRunningJobs,
		}
	}
	return nil
}

// convergeLoop replaces failed runners and uses capacity that was freed while
// no messages arrive: after wake, and regularly.
func (s *scaler) convergeLoop(ctx context.Context, interval time.Duration, wake <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
		s.converge()
	}
}

// converge creates missing runners and reports the current capacity. Errors are
// only logged, since the next call tries again.
func (s *scaler) converge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.demand == nil {
		return
	}

	g := s.group
	if s.newRunners.active() != nil {
		// GitHub would refuse to register a new runner. Without pools, this only
		// records the demand.
		g.Pools = nil
	}
	if err := s.dispatcher.Converge(s.runnerCtx, g, *s.demand, s.jit); err != nil {
		s.log.Error().Err(err).Strs("labels", s.group.Labels).Msg("Failed to create runners")
	}
	capacity, err := s.dispatcher.Capacity(s.group)
	if err != nil {
		s.log.Error().Err(err).Strs("labels", s.group.Labels).Msg("Failed to determine capacity")
		return
	}
	s.setMax(capacity)
}

func jobEvent(job scaleset.JobMessageBase, runnerID int, runnerName, result string) types.JobEvent {
	repository := ""
	if job.OwnerName != "" && job.RepositoryName != "" {
		repository = job.OwnerName + "/" + job.RepositoryName
	}
	return types.JobEvent{
		Provider:    config.ProviderGitHub,
		RequestID:   job.RunnerRequestID,
		RunID:       job.WorkflowRunID,
		RunnerID:    int64(runnerID),
		RunnerName:  runnerName,
		Labels:      job.RequestLabels,
		Repository:  repository,
		WorkflowRef: job.JobWorkflowRef,
		JobName:     job.JobDisplayName,
		Result:      result,
		QueuedAt:    job.QueueTime,
		AssignedAt:  job.ScaleSetAssignTime,
		StartedAt:   job.RunnerAssignTime,
		FinishedAt:  job.FinishTime,
	}
}

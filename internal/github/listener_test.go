package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type fakeSession struct {
	messages chan *scaleset.RunnerScaleSetMessage
	errs     chan error
	mu       sync.Mutex
	acquired []int64
	acquire  error
	deleted  []int
	capacity int
	closed   bool
}

func (f *fakeSession) GetMessage(ctx context.Context, last, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	f.mu.Lock()
	f.capacity = maxCapacity
	f.mu.Unlock()
	select {
	case m := <-f.messages:
		return m, nil
	case err := <-f.errs:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeSession) DeleteMessage(ctx context.Context, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeSession) AcquireJobs(ctx context.Context, ids []int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquired = append(f.acquired, ids...)
	return ids, f.acquire
}

func (f *fakeSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
}

func (f *fakeSession) Close(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return ctx.Err()
}

type fakeAPI struct {
	mu       sync.Mutex
	sets     []scaleset.RunnerScaleSet
	creates  int
	updates  []scaleset.RunnerScaleSet
	update   func(set scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	sessions int
	openErrs []error
	opened   []time.Time
	openedBy map[int]int // Sessions of each scale set
	session  *fakeSession
}

func (f *fakeAPI) GetRunnerScaleSet(ctx context.Context, group int, name string) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sets {
		if s.Name == name {
			return &s, nil
		}
	}
	return nil, nil
}

func (f *fakeAPI) ListRunnerScaleSets(ctx context.Context, group int) ([]scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sets), nil
}

func (f *fakeAPI) CreateRunnerScaleSet(ctx context.Context, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	set.ID = f.creates
	f.sets = append(f.sets, *set)
	return set, nil
}

func (f *fakeAPI) UpdateRunnerScaleSet(ctx context.Context, id int, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, *set)
	return f.update(*set)
}

func (f *fakeAPI) GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, id int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 42}, EncodedJITConfig: "jit-" + s.Name}, nil
}

func (f *fakeAPI) OpenSession(ctx context.Context, id int, owner string) (session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions++
	f.opened = append(f.opened, time.Now())
	if f.openedBy == nil {
		f.openedBy = make(map[int]int)
	}
	f.openedBy[id]++
	if len(f.openErrs) > 0 {
		err := f.openErrs[0]
		f.openErrs = f.openErrs[1:]
		return nil, err
	}
	return f.session, nil
}

type fakeDispatcher struct {
	mu      sync.Mutex
	demands []dispatcher.Demand
	jit     types.JITConfigurer
}

func (f *fakeDispatcher) Capacity(g pool.Group) (int, error) { return 7, nil }

func (f *fakeDispatcher) Converge(ctx context.Context, g pool.Group, d dispatcher.Demand, jit types.JITConfigurer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.demands = append(f.demands, d)
	f.jit = jit
	return nil
}

func (f *fakeDispatcher) count(want dispatcher.Demand) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.demands {
		if d == want {
			n++
		}
	}
	return n
}

type fakeJobs struct {
	mu        sync.Mutex
	started   []types.JobEvent
	completed []types.JobEvent
	err       error
	onEvent   func()
}

// event runs onEvent and returns the error of the event.
func (f *fakeJobs) event() error {
	if f.onEvent != nil {
		f.onEvent()
	}
	return f.err
}

func (f *fakeJobs) JobStarted(e types.JobEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, e)
	return f.event()
}

func (f *fakeJobs) JobCompleted(ctx context.Context, e types.JobEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completed = append(f.completed, e)
	return f.event()
}

var testGroup = pool.Group{Labels: []string{"linux", "self-hosted"}, Pools: []string{"a"}}

func startListener(t *testing.T, api *fakeAPI) (*Listener, *fakeDispatcher, *fakeJobs) {
	t.Helper()
	api.session = &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)}
	d, jobs := &fakeDispatcher{}, &fakeJobs{}
	l := newListener(api, "arvm", []pool.Group{testGroup}, d, jobs, logging.New("error"))
	l.minBackoff, l.convergeInterval = time.Millisecond, 5*time.Millisecond
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	return l, d, jobs
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestListenerHandlesJobs(t *testing.T) {
	api := &fakeAPI{}
	l, d, jobs := startListener(t, api)

	// The session's initial statistics create runners, repeatedly while idle
	eventually(t, "initial demand", func() bool { return d.count(dispatcher.Demand{Assigned: 1}) > 2 })

	base := scaleset.JobMessageBase{RunnerRequestID: 5, OwnerName: "o", RepositoryName: "r"}
	api.session.messages <- &scaleset.RunnerScaleSetMessage{
		MessageID:            3,
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 4, TotalRunningJobs: 2},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerID: 41, RunnerName: "n1", JobMessageBase: base}},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerID: 42, RunnerName: "n2", Result: "succeeded", JobMessageBase: base}},
	}
	eventually(t, "demand", func() bool { return d.count(dispatcher.Demand{Assigned: 4, Running: 2}) > 0 })

	// A nil message is a poll that timed out
	api.session.messages <- nil
	l.Stop()

	if !slices.Equal(api.session.acquired, []int64{5}) {
		t.Errorf("Expected job 5 to be acquired, got %v", api.session.acquired)
	}
	if !slices.Equal(api.session.deleted, []int{3}) {
		t.Errorf("Expected message 3 to be deleted, got %v", api.session.deleted)
	}
	if api.session.capacity != 7 {
		t.Errorf("Expected capacity 7, got %d", api.session.capacity)
	}
	if !api.session.closed {
		t.Error("Expected the session to be closed")
	}
	if len(jobs.started) != 1 || jobs.started[0].RunnerName != "n1" || jobs.started[0].Repository != "o/r" {
		t.Errorf("Unexpected started jobs: %+v", jobs.started)
	}
	if len(jobs.completed) != 1 || jobs.completed[0].RunnerName != "n2" || jobs.completed[0].Result != "succeeded" {
		t.Errorf("Unexpected completed jobs: %+v", jobs.completed)
	}

	if e := jobs.started[0]; e.Provider != "github" || e.RunnerID != 41 {
		t.Errorf("Expected runner 41 on GitHub, got %+v", e)
	}
	if e := jobs.completed[0]; e.Provider != "github" || e.RunnerID != 42 {
		t.Errorf("Expected runner 42 on GitHub, got %+v", e)
	}

	jit, err := d.jit(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if jit.RunnerID != 42 || jit.Encoded != "jit-x" {
		t.Errorf("Unexpected JIT config: %+v", jit)
	}
	// Stopping twice is fine
	l.Stop()
}

func TestListenerReconnects(t *testing.T) {
	api := &fakeAPI{openErrs: []error{fmt.Errorf("failed to open: %w", scaleset.ConflictError)}}
	_, d, _ := startListener(t, api)
	eventually(t, "demand", func() bool { return d.count(dispatcher.Demand{Assigned: 1}) > 0 })

	api.session.errs <- errors.New("connection lost")
	eventually(t, "a new session", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.sessions == 3
	})

	api.mu.Lock()
	defer api.mu.Unlock()
	if api.creates != 1 {
		t.Errorf("Expected the scale set to be created once, got %d", api.creates)
	}
}

func TestScaleReturnsTrackerErrors(t *testing.T) {
	jobs := &fakeJobs{err: errors.New("database is locked")}
	s := &scaler{group: testGroup, dispatcher: &fakeDispatcher{}, jobs: jobs, setMax: func(int) {}, answered: func() {}, newRunners: newRateLimit("new runners", logging.New("error")), log: logging.New("error")}
	// The message has to be delivered again
	err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{}}})
	if !errors.Is(err, jobs.err) {
		t.Errorf("Expected %v, got %v", jobs.err, err)
	}
}

// The runner of a job and the number of jobs change together. A converge in
// between would see one without the other.
func TestScaleUpdatesRunnersAndDemandTogether(t *testing.T) {
	for _, tt := range []struct {
		name string
		msg  *scaleset.RunnerScaleSetMessage
		want dispatcher.Demand
	}{
		{"completed", &scaleset.RunnerScaleSetMessage{
			Statistics:           &scaleset.RunnerScaleSetStatistic{},
			JobCompletedMessages: []*scaleset.JobCompleted{{}},
		}, dispatcher.Demand{}},
		{"started", &scaleset.RunnerScaleSetMessage{
			Statistics:         &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
			JobStartedMessages: []*scaleset.JobStarted{{}},
		}, dispatcher.Demand{Assigned: 2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, jobs := &fakeDispatcher{}, &fakeJobs{}
			s := &scaler{
				group: testGroup, dispatcher: d, jobs: jobs, setMax: func(int) {}, answered: func() {}, newRunners: newRateLimit("new runners", logging.New("error")), log: logging.New("error"),
				demand: &dispatcher.Demand{Assigned: 1},
			}
			done := make(chan struct{})
			jobs.onEvent = func() {
				running := make(chan struct{})
				go func() {
					defer close(done)
					close(running)
					s.converge()
				}()
				<-running
				time.Sleep(50 * time.Millisecond)
				d.mu.Lock()
				defer d.mu.Unlock()
				if len(d.demands) != 0 {
					t.Errorf("Expected no runners to be created during the message, got %+v", d.demands)
				}
			}

			if err := s.Scale(context.Background(), tt.msg); err != nil {
				t.Fatal(err)
			}
			<-done
			if len(d.demands) == 0 || d.demands[0] != tt.want {
				t.Errorf("Expected %+v as the first demand, got %+v", tt.want, d.demands)
			}
		})
	}
}

func TestScaleStopsCreatingRunnersAfterAnError(t *testing.T) {
	failed := errors.New("failed")
	for _, tt := range []struct {
		name string
		msg  *scaleset.RunnerScaleSetMessage
	}{
		{"acquire", &scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{{}}}},
		{"started", &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{}}}},
		{"completed", &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := &fakeDispatcher{}
			s := &scaler{
				group: testGroup, session: &fakeSession{acquire: failed}, dispatcher: d, jobs: &fakeJobs{err: failed},
				setMax: func(int) {}, answered: func() {}, newRunners: newRateLimit("new runners", logging.New("error")), log: logging.New("error"), demand: &dispatcher.Demand{Assigned: 1},
			}
			tt.msg.Statistics = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}
			if err := s.Scale(context.Background(), tt.msg); !errors.Is(err, failed) {
				t.Fatalf("Expected %v, got %v", failed, err)
			}
			s.converge()
			if len(d.demands) != 0 {
				t.Errorf("Expected no runners to be created, got %+v", d.demands)
			}
		})
	}
}

// syncBuffer is a log output that can be read while it is written.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startFailing starts a listener whose first session fails to open with err,
// and whose usual wait is 10 ms.
func startFailing(t *testing.T, err error) (*Listener, *fakeAPI, *syncBuffer) {
	t.Helper()
	api := &fakeAPI{
		openErrs: []error{err},
		session:  &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)},
	}
	logs := &syncBuffer{}
	l := newListener(api, "arvm", []pool.Group{testGroup}, &fakeDispatcher{}, &fakeJobs{}, logging.NewWithOutput("error", logs))
	l.minBackoff = 10 * time.Millisecond
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	return l, api, logs
}

func TestListenerWaitsForRateLimit(t *testing.T) {
	forbidden := func(wait time.Duration) error {
		return fmt.Errorf("failed to open: %w", &scaleset.RateLimitError{
			Kind: scaleset.RateLimitSecondary, StatusCode: http.StatusForbidden, RetryAfter: wait,
		})
	}
	for _, tt := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"longer than usual", forbidden(100 * time.Millisecond), 100 * time.Millisecond},
		{"shorter than usual", forbidden(time.Millisecond), 10 * time.Millisecond},
		{"another error", errors.New("connection lost"), 10 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, api, logs := startFailing(t, tt.err)
			eventually(t, "a second attempt", func() bool {
				api.mu.Lock()
				defer api.mu.Unlock()
				return len(api.opened) == 2
			})
			api.mu.Lock()
			defer api.mu.Unlock()
			if got := api.opened[1].Sub(api.opened[0]); got < tt.want {
				t.Errorf("Expected a wait of at least %s, got %s", tt.want, got)
			}
			// A busy machine can make the real wait longer
			if want := fmt.Sprintf(`"retry_in":%d,`, tt.want.Milliseconds()); !strings.Contains(logs.String(), want) {
				t.Errorf("Expected %s in the log, got %s", want, logs)
			}
		})
	}
}

func TestListenerLogsRateLimitWait(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  *scaleset.RateLimitError
		want time.Duration
	}{
		{"too long", &scaleset.RateLimitError{Kind: scaleset.RateLimitPrimary, RetryAfter: 3 * time.Hour}, time.Hour},
		{"secondary without a time", &scaleset.RateLimitError{Kind: scaleset.RateLimitSecondary}, time.Minute},
		{"primary without a time", &scaleset.RateLimitError{Kind: scaleset.RateLimitPrimary}, 10 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, logs := startFailing(t, tt.err)
			eventually(t, "the log", func() bool { return strings.Contains(logs.String(), "retry_in") })
			if want := fmt.Sprintf(`"retry_in":%d,`, tt.want.Milliseconds()); !strings.Contains(logs.String(), want) {
				t.Errorf("Expected %s in the log, got %s", want, logs)
			}
		})
	}
}

func TestStopEndsRateLimitWait(t *testing.T) {
	l, api, logs := startFailing(t, &scaleset.RateLimitError{Kind: scaleset.RateLimitPrimary, RetryAfter: time.Hour})
	eventually(t, "the wait", func() bool { return strings.Contains(logs.String(), `"retry_in":3600000,`) })

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.Stop()
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Timed out waiting for the listener to stop")
	}
	if api.sessions != 1 {
		t.Errorf("Expected no second attempt, got %d", api.sessions)
	}
}

func TestScaleSetName(t *testing.T) {
	name := scaleSetName("arvm", testGroup)
	if !strings.HasPrefix(name, "arvm-") || name != scaleSetName("arvm", testGroup) {
		t.Errorf("Expected a stable prefixed name, got %s", name)
	}
	if name == scaleSetName("arvm", pool.Group{Labels: []string{"linux"}}) {
		t.Error("Expected other labels to give another name")
	}
}

// These names were created before groups had a provider. Other names would make
// arvm leave its scale sets, and the jobs queued for them, behind.
func TestScaleSetName_Unchanged(t *testing.T) {
	for _, tt := range []struct {
		labels []string
		want   string
	}{
		{[]string{"Linux", "x64"}, "arvm-185153574e31"},
		{[]string{"self-hosted", "linux", "ARM64", " linux "}, "arvm-1706e8eb95bb"},
		{[]string{"gitea:linux"}, "arvm-3346628e0651"},
		{[]string{" gitea:linux"}, "arvm-3346628e0651"},
		{[]string{"ubuntu:24.04"}, "arvm-19a0a084b9b9"},
	} {
		for _, provider := range []string{"", "github"} {
			pools := []config.PoolConfig{{Name: "p1", Provider: provider, Labels: tt.labels}}
			g := pool.NewManager(pools, nil, logging.New("error")).Groups()[0]
			if got := scaleSetName("arvm", g); got != tt.want {
				t.Errorf("Expected %s for %q, got %s", tt.want, tt.labels, got)
			}
		}
	}
}

func TestConfigURL(t *testing.T) {
	tests := []struct{ api, want string }{
		{"", "https://github.com/my-org"},
		{"https://api.github.com/", "https://github.com/my-org"},
		{"https://github.mycompany.com/api/v3", "https://github.mycompany.com/my-org"},
		{"https://api.tenant.ghe.com", "https://tenant.ghe.com/my-org"},
		{"https://API.github.com:443/", "https://github.com/my-org"},
		{"https://GitHub.example.com/api/v3", "https://github.example.com/my-org"},
		{"http://github.example.com:80", "http://github.example.com/my-org"},
		{"https://github.example.com:8443/api/v3", "https://github.example.com:8443/my-org"},
		{"not a url", ""},
	}
	for _, tt := range tests {
		got, err := configURL(config.GitHubConfig{APIURL: tt.api, Scope: config.ScopeConfig{Name: "my-org"}})
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("configURL(%q) = %q, %v, expected %q", tt.api, got, err, tt.want)
		}
	}
}

func TestJobEvent_Repository(t *testing.T) {
	for _, tt := range []struct{ owner, name, want string }{{"o", "r", "o/r"}, {"", "r", ""}, {"o", "", ""}, {"", "", ""}} {
		event := jobEvent(scaleset.JobMessageBase{OwnerName: tt.owner, RepositoryName: tt.name}, 1, "n1", "")
		if event.Repository != tt.want {
			t.Errorf("Expected the repository %q, got %q", tt.want, event.Repository)
		}
	}
}

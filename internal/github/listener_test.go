package github

import (
	"context"
	"errors"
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
	return ids, nil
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
	sessions int
	openErrs []error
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
	return nil, nil
}

func (f *fakeAPI) CreateRunnerScaleSet(ctx context.Context, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	set.ID = f.creates
	f.sets = append(f.sets, *set)
	return set, nil
}

func (f *fakeAPI) GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, id int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 42}, EncodedJITConfig: "jit-" + s.Name}, nil
}

func (f *fakeAPI) OpenSession(ctx context.Context, id int, owner string) (session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions++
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
}

func (f *fakeJobs) JobStarted(e types.JobEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, e)
	return f.err
}

func (f *fakeJobs) JobCompleted(ctx context.Context, e types.JobEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completed = append(f.completed, e)
	return f.err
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
	deadline := time.Now().Add(5 * time.Second)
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
	api := &fakeAPI{openErrs: []error{errors.New("session conflict")}}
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
	s := &scaler{group: testGroup, dispatcher: &fakeDispatcher{}, jobs: jobs, setMax: func(int) {}, log: logging.New("error")}
	// The message has to be delivered again
	err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{}}})
	if !errors.Is(err, jobs.err) {
		t.Errorf("Expected %v, got %v", jobs.err, err)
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
		{"not a url", ""},
	}
	for _, tt := range tests {
		got, err := configURL(config.GitHubConfig{APIURL: tt.api, Scope: config.ScopeConfig{Name: "my-org"}})
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("configURL(%q) = %q, %v, expected %q", tt.api, got, err, tt.want)
		}
	}
}

package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// refillTest has a listener, a dispatcher and a runner manager as in the server, with a
// fake GitHub and a fake backend, in fake time.
type refillTest struct {
	*testing.T
	s     *store.Store
	pools *pool.Manager
	d     *dispatcher.Dispatcher
	m     *runner.Manager
	l     *Listener
	began time.Time

	// How long the backend needs, and whether creating an instance or starting a runner
	// fails
	creating, deleting   time.Duration
	createErr, deleteErr error
	startErr             error

	mu       sync.Mutex
	created  []time.Duration // When instances were created, since began
	inPool   []string        // The pools of created
	requests int
	unknown  bool // GitHub knows no runners
	nextID   int
	sessions map[int]*refillSession
	assigned map[int]int // In the first numbers of a scale set, by its ID
}

type refillOptions struct {
	pools []config.PoolConfig
	limit int
	fast  bool
	// assigned has the number of jobs of each group at the start, in the order of their
	// keys
	assigned []int
	interval time.Duration // Of the regular checks, if it is not the usual one
	prepare  func(rt *refillTest)
}

func refillPool(name string, minRunners, maxRunners int) config.PoolConfig {
	return config.PoolConfig{
		Name: name, Backend: "b", MinRunners: minRunners, MaxRunners: maxRunners,
		Labels: []string{name}, Instance: config.InstanceConfig{User: config.DefaultUser},
	}
}

func testRefill(t *testing.T, opts refillOptions, f func(rt *refillTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		log := logging.New("fatal")
		s, err := store.New(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		// Otherwise SQLite waits in fake time while others wait for a mutex
		s.DB().SetMaxOpenConns(1)

		rt := &refillTest{
			T: t, s: s, pools: pool.NewManager(opts.pools, s, log), creating: 3 * time.Second, deleting: 2 * time.Second,
			sessions: map[int]*refillSession{}, assigned: map[int]int{},
		}
		for i, n := range opts.assigned {
			rt.assigned[i+1] = n
		}
		if opts.prepare != nil {
			opts.prepare(rt)
		}
		rt.m = runner.NewManager(s, refillBackends{rt}, runner.Providers{GitHub: refillClient{rt}}, rt.pools, runner.Options{
			RunnerVersion: "9.9.9", ProvisionConcurrency: 10,
			OnFreed: func() {
				if opts.fast {
					rt.l.Wake()
				}
			},
		}, log)
		rt.d = dispatcher.New(opts.limit, rt.m, rt.pools, log)
		api := &refillAPI{fakeAPI: &fakeAPI{}, rt: rt}
		groups := rt.pools.Groups()
		for i, g := range groups { // So that the first group has the first ID
			api.sets = append(api.sets, scaleset.RunnerScaleSet{ID: i + 1, Name: scaleSetName("arvm", g), RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}})
		}
		rt.l = newListener(api, "arvm", groups, rt.d, rt.m, log)
		rt.l.convergeInterval = cmp.Or(opts.interval, rt.l.convergeInterval)
		rt.began = time.Now()
		if err := rt.m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer rt.m.Stop()
		if err := rt.l.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer rt.l.Stop()
		f(rt)
	})
}

func (rt *refillTest) pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// at lets time pass until this long after the start.
func (rt *refillTest) at(d time.Duration) { rt.pass(time.Until(rt.began.Add(d))) }

func (rt *refillTest) starts() []time.Duration {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return slices.Clone(rt.created)
}

func (rt *refillTest) wantStarts(want ...time.Duration) {
	rt.Helper()
	if got := rt.starts(); !slices.Equal(got, want) {
		rt.Errorf("Expected instances to be created after %v, got %v", want, got)
	}
}

// only returns the only runner.
func (rt *refillTest) only() *runner.Runner {
	rt.Helper()
	runners, err := rt.m.List("", "")
	if err != nil || len(runners) != 1 {
		rt.Fatalf("Expected one runner, got %d, %v", len(runners), err)
	}
	return runners[0]
}

// remove deletes a runner in the background, as the API does.
func (rt *refillTest) remove(id string) {
	ctx, cancel := context.WithCancel(rt.Context())
	cancel()
	if err := rt.m.Delete(ctx, id); err != nil && !errors.Is(err, runner.ErrDeleting) {
		rt.Error(err)
	}
}

// send delivers a message with the number of assigned jobs to the first group.
func (rt *refillTest) send(assigned int, msg scaleset.RunnerScaleSetMessage) {
	rt.mu.Lock()
	rt.nextID++
	msg.MessageID = rt.nextID
	sess := rt.sessions[1]
	rt.mu.Unlock()
	msg.Statistics = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}
	sess.messages <- &msg
	synctest.Wait()
}

func refillJob(r *runner.Runner) scaleset.JobMessageBase {
	return scaleset.JobMessageBase{RunnerRequestID: 7, OwnerName: "o", RepositoryName: "r", WorkflowRunID: 1}
}

func (rt *refillTest) jobStarts(assigned int, r *runner.Runner) {
	rt.send(assigned, scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{
		{JobMessageBase: refillJob(r), RunnerID: int(r.GitHubRunnerID), RunnerName: r.Name},
	}})
}

func (rt *refillTest) jobEnds(assigned int, r *runner.Runner) {
	rt.send(assigned, scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{
		{JobMessageBase: refillJob(r), RunnerID: int(r.GitHubRunnerID), RunnerName: r.Name, Result: "succeeded"},
	}})
}

type refillSession struct {
	*fakeSession
	assigned int
}

func (s *refillSession) Session() scaleset.RunnerScaleSetSession {
	session := s.fakeSession.Session()
	session.Statistics = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: s.assigned}
	return session
}

type refillAPI struct {
	*fakeAPI
	rt *refillTest
}

func (a *refillAPI) OpenSession(_ context.Context, id int, _ string) (session, error) {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	s := &refillSession{&fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)}, a.rt.assigned[id]}
	a.rt.sessions[id] = s
	return s, nil
}

func (a *refillAPI) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	a.rt.mu.Lock()
	defer a.rt.mu.Unlock()
	a.rt.requests++
	a.rt.nextID++
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: a.rt.nextID}, EncodedJITConfig: "jit-" + s.Name}, nil
}

// refillClient answers the questions of the runner manager.
type refillClient struct{ rt *refillTest }

func (c refillClient) ask() (unknown bool) {
	c.rt.mu.Lock()
	defer c.rt.mu.Unlock()
	c.rt.requests++
	return c.rt.unknown
}

func (c refillClient) RemoveUnlessBusy(context.Context, string, int64) (types.Removal, error) {
	if c.ask() {
		return types.RemovalUnknown, nil
	}
	return types.RemovalDone, nil
}

func (c refillClient) RunnerExists(context.Context, string) (bool, error) { return !c.ask(), nil }

func (c refillClient) RunnerConnection(context.Context, string, int64) (types.Connection, error) {
	c.ask()
	return types.ConnectionOnline, nil
}

type refillBackends struct{ rt *refillTest }

func (b refillBackends) Get(string) (types.Backend, error) { return refillBackend{rt: b.rt}, nil }
func (b refillBackends) Configured(string) (types.Backend, error) {
	return refillBackend{rt: b.rt}, nil
}

type refillBackend struct {
	types.Backend
	rt *refillTest
}

func (b refillBackend) Type() types.BackendType { return types.BackendOrbstack }

func (b refillBackend) Create(_ context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	poolName := ""
	if runners, err := b.rt.m.List("", ""); err == nil {
		for _, r := range runners {
			if r.Name == spec.Name {
				poolName = r.PoolID
			}
		}
	}
	b.rt.mu.Lock()
	b.rt.created = append(b.rt.created, time.Since(b.rt.began))
	b.rt.inPool = append(b.rt.inPool, poolName)
	b.rt.mu.Unlock()
	time.Sleep(b.rt.creating)
	if b.rt.createErr != nil && poolName != "works" {
		return nil, b.rt.createErr
	}
	return &types.Instance{ID: spec.Name, Status: types.StatusRunning}, nil
}

func (b refillBackend) WaitForReady(context.Context, string, time.Duration) error { return nil }

func (b refillBackend) Get(_ context.Context, id string) (*types.Instance, error) {
	return &types.Instance{ID: id, Status: types.StatusRunning}, nil
}

func (b refillBackend) Exec(_ context.Context, _ string, _ []string, stdin io.Reader) (*types.ExecResult, error) {
	if stdin != nil && b.rt.startErr != nil { // Only the start script gets one
		return nil, b.rt.startErr
	}
	return &types.ExecResult{}, nil
}

func (b refillBackend) GetLogs(context.Context, string, time.Time) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (b refillBackend) Delete(context.Context, string, bool) error {
	time.Sleep(b.rt.deleting)
	return b.rt.deleteErr
}

func TestRefill_DeletedRunner(t *testing.T) {
	for _, tt := range []struct {
		name       string
		maxRunners int
		fast       bool
		want       time.Duration
	}{
		{"room", 2, true, 21 * time.Second},
		{"no room", 1, true, 23 * time.Second},
		{"room, off", 2, false, 30 * time.Second},
		{"no room, off", 1, false, 30 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testRefill(t, refillOptions{pools: []config.PoolConfig{refillPool("a", 1, tt.maxRunners)}, limit: 10, fast: tt.fast}, func(rt *refillTest) {
				rt.at(21 * time.Second)
				rt.remove(rt.only().ID)
				rt.at(70 * time.Second)
				rt.wantStarts(0, tt.want)
			})
		})
	}
}

func TestRefill_AfterJob(t *testing.T) {
	for _, fast := range []bool{true, false} {
		t.Run(fmt.Sprintf("fast %v", fast), func(t *testing.T) {
			var sum time.Duration
			var requests int
			// A job can end at any time between two checks
			for phase := range 10 {
				testRefill(t, refillOptions{pools: []config.PoolConfig{refillPool("a", 0, 1)}, limit: 10, fast: fast, assigned: []int{2}}, func(rt *refillTest) {
					rt.at(15 * time.Second)
					r := rt.only()
					rt.jobStarts(2, r)
					end := 21*time.Second + time.Duration(phase)*time.Second
					rt.at(end)
					rt.jobEnds(1, r)
					rt.at(55 * time.Second)
					starts := rt.starts()
					if len(starts) != 2 {
						rt.Fatalf("Expected 2 instances, got %v", starts)
					}
					if took := starts[1] - end; fast && took != rt.deleting {
						rt.Errorf("Expected the next one once the first is gone, got it %s after the end of the job", took)
					}
					sum += starts[1] - end
					requests += rt.requests
				})
			}
			t.Logf("fast=%v: %s from the end of a job to the next runner on average, %d requests in 10 runs", fast, sum/10, requests)
			if !fast && sum/10 <= 2*time.Second {
				t.Errorf("Expected to wait for the next check, got %s on average", sum/10)
			}
			if requests != 50 {
				t.Errorf("Expected 50 requests, got %d", requests)
			}
		})
	}
}

// GitHub forgets a runner when its job ends. The message about the end can come after
// arvm has deleted the instance, and the number of jobs is an old one until then.
func TestRefill_JobEndsLater(t *testing.T) {
	for _, deleted := range []bool{false, true} { // On request, or since GitHub does not know it
		testRefill(t, refillOptions{pools: []config.PoolConfig{refillPool("a", 0, 5)}, limit: 10, fast: true, assigned: []int{1}, interval: time.Hour}, func(rt *refillTest) {
			rt.pass(15 * time.Second)
			r := rt.only()
			rt.jobStarts(1, r)
			if deleted {
				rt.remove(r.ID)
			} else {
				rt.mu.Lock()
				rt.unknown = true
				rt.mu.Unlock()
			}
			rt.pass(5 * time.Minute)
			if left := rt.m.Get(r.ID); left != nil {
				rt.Fatalf("Expected the runner to be gone, got %+v", left)
			}
			rt.wantStarts(0)
			rt.jobEnds(0, r)
			rt.pass(time.Minute)
			rt.wantStarts(0)
		})
	}
}

// The message about the end comes first, as usual.
func TestRefill_NothingNeeded(t *testing.T) {
	testRefill(t, refillOptions{pools: []config.PoolConfig{refillPool("a", 0, 5)}, limit: 10, fast: true, assigned: []int{1}}, func(rt *refillTest) {
		rt.at(15 * time.Second)
		r := rt.only()
		rt.jobStarts(1, r)
		rt.jobEnds(0, r)
		rt.pass(time.Minute)
		rt.wantStarts(0)
	})
}

func TestRefill_OtherGroup(t *testing.T) {
	testRefill(t, refillOptions{
		pools: []config.PoolConfig{refillPool("a", 1, 5), refillPool("b", 0, 5)}, limit: 1, fast: true,
		prepare: func(rt *refillTest) { rt.assigned[2] = 0 },
	}, func(rt *refillTest) {
		rt.at(15 * time.Second)
		rt.mu.Lock()
		sess := rt.sessions[2]
		rt.mu.Unlock()
		sess.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
		r := rt.only()
		if err := rt.pools.Disable("a"); err != nil {
			rt.Fatal(err)
		}
		rt.at(21 * time.Second)
		if rt.m.Get(r.ID) != nil {
			rt.Error("Expected the runner of the disabled pool to be gone")
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if !slices.Equal(rt.inPool, []string{"a", "b"}) || rt.created[1] >= 20*time.Second {
			rt.Errorf("Expected a runner in the other pool before the next check, got %v after %v", rt.inPool, rt.created)
		}
	})
}

// With more jobs than places, each group gets a part of the places that become free.
func TestRefill_SharesPlaces(t *testing.T) {
	const places = 240
	pools := []config.PoolConfig{refillPool("a", 0, 50), refillPool("b", 0, 50), refillPool("c", 0, 50)}
	testRefill(t, refillOptions{pools: pools, limit: 1, fast: true, assigned: []int{50, 50, 50}, interval: time.Hour, prepare: func(rt *refillTest) {
		rt.deleting = time.Second
	}}, func(rt *refillTest) {
		rt.l.order = mathrand.New(mathrand.NewPCG(1, 2)).Perm // The same order in each run
		for range places {
			rt.pass(10 * time.Second)
			rt.remove(rt.only().ID)
		}
		rt.pass(10 * time.Second)
		got := map[string]int{}
		for _, name := range rt.inPool {
			got[name]++
		}
		t.Logf("runners %v", got)
		for _, p := range pools {
			if got[p.Name] < places/6 {
				rt.Errorf("Expected at least %d of %d runners in each pool, got %v", places/6, places, got)
			}
		}
	})
}

// Nothing that keeps arvm from creating runners is different with the faster check.
func TestRefill_Limits(t *testing.T) {
	for name, change := range map[string]func(rt *refillTest){
		"pause": func(rt *refillTest) {
			if err := rt.pools.Pause(); err != nil {
				rt.Error(err)
			}
		},
		"disabled": func(rt *refillTest) {
			if err := rt.pools.Disable("a"); err != nil {
				rt.Error(err)
			}
		},
		"reload of the pool":  func(rt *refillTest) { rt.pools.Reload([]config.PoolConfig{refillPool("a", 1, 1)}) },
		"reload of the limit": func(rt *refillTest) { rt.d.SetMaxRunners(1) },
	} {
		t.Run(name, func(t *testing.T) {
			testRefill(t, refillOptions{pools: []config.PoolConfig{refillPool("a", 2, 2)}, limit: 2, fast: true}, func(rt *refillTest) {
				rt.at(21 * time.Second)
				runners, err := rt.m.List("", "")
				if err != nil || len(runners) != 2 {
					rt.Fatalf("Expected 2 runners, got %d, %v", len(runners), err)
				}
				change(rt)
				rt.remove(runners[0].ID)
				rt.pass(2 * time.Minute)
				rt.wantStarts(0, 0)
			})
		})
	}
}

// A runner that fails again and again waits as long as without the faster check.
func TestRefill_Failures(t *testing.T) {
	failed := errors.New("failed")
	for name, prepare := range map[string]func(rt *refillTest){
		"creating":                 func(rt *refillTest) { rt.createErr = failed },
		"starting":                 func(rt *refillTest) { rt.startErr = failed },
		"at once":                  func(rt *refillTest) { rt.createErr, rt.creating, rt.deleting = failed, 0, 0 },
		"starting, slow deletion":  func(rt *refillTest) { rt.startErr, rt.deleting = failed, 14*time.Second },
		"starting, failed cleanup": func(rt *refillTest) { rt.startErr, rt.deleteErr = failed, failed },
	} {
		t.Run(name, func(t *testing.T) {
			attempts := func(fast bool) (starts []time.Duration, requests int) {
				testRefill(t, refillOptions{pools: []config.PoolConfig{refillPool("a", 1, 50)}, limit: 50, fast: fast, prepare: prepare}, func(rt *refillTest) {
					rt.at(12 * time.Minute)
					starts, requests = rt.starts(), rt.requests
				})
				return starts, requests
			}
			off, offRequests := attempts(false)
			on, onRequests := attempts(true)
			t.Logf("attempts %v and %v, requests %d and %d", off, on, offRequests, onRequests)
			if len(on) != len(off) || onRequests != offRequests || len(on) < 5 {
				t.Errorf("Expected as many attempts and requests as without it, got %v instead of %v, and %d requests instead of %d", on, off, onRequests, offRequests)
			}
			wait := 10 * time.Second
			for i := 1; i < len(on); i++ {
				if gap := on[i] - on[i-1]; gap < wait {
					t.Errorf("Expected at least %s before attempt %d, got %s", wait, i+1, gap)
				}
				wait = min(2*wait, 5*time.Minute)
			}
		})
	}
}

// Another pool gets the place of a failed runner.
func TestRefill_PlaceOfFailedRunner(t *testing.T) {
	broken, works := refillPool("broken", 1, 5), refillPool("works", 0, 5)
	testRefill(t, refillOptions{
		pools: []config.PoolConfig{broken, works}, limit: 1, fast: true,
		prepare: func(rt *refillTest) { rt.createErr = errors.New("failed") },
	}, func(rt *refillTest) {
		rt.pass(time.Second)
		rt.mu.Lock()
		sess := rt.sessions[2]
		rt.mu.Unlock()
		sess.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
		rt.at(9 * time.Second)
		rt.wantStarts(0, 5*time.Second)
		if !slices.Equal(rt.inPool, []string{"broken", "works"}) {
			rt.Errorf("Expected the other pool to get the place, got %v", rt.inPool)
		}
	})
}

// blockingDispatcher waits for block during each check, unless it is nil.
type blockingDispatcher struct {
	fakeDispatcher
	block atomic.Pointer[chan struct{}]
}

func (d *blockingDispatcher) Converge(ctx context.Context, g pool.Group, demand dispatcher.Demand, jit types.JITConfigurer) error {
	_ = d.fakeDispatcher.Converge(ctx, g, demand, jit)
	if block := d.block.Load(); block != nil {
		<-*block
	}
	return nil
}

func TestWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &fakeAPI{session: &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)}}
		api.openErrs = []error{errors.New("failed")}
		d := &blockingDispatcher{}
		l := newListener(api, "arvm", []pool.Group{testGroup}, d, &fakeJobs{}, logging.New("fatal"))
		l.convergeInterval = time.Hour
		checks := func() int {
			synctest.Wait()
			return d.count(dispatcher.Demand{Assigned: 1})
		}
		l.Wake() // Before it listens
		if err := l.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer l.Stop()
		if n := checks(); n != 0 {
			t.Errorf("Expected no check without a connection, got %d", n)
		}
		time.Sleep(time.Minute)
		before := checks()
		if before == 0 {
			t.Error("Expected a check with the first numbers")
		}

		block := make(chan struct{})
		d.block.Store(&block)
		l.Wake()
		if n := checks() - before; n != 1 {
			t.Errorf("Expected a check at once, got %d", n)
		}
		for range 20 {
			l.Wake()
		}
		close(block)
		if n := checks() - before; n != 2 {
			t.Errorf("Expected one more check, got %d", n-1)
		}
	})
}

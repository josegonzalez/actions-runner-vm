package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// world is a host with instances and a GitHub that gives them jobs. Its calls fail,
// hang and take effect late at random, until it is calm.
type world struct {
	types.Backend
	t *testing.T
	m *Manager
	s *store.Store

	mu         sync.Mutex
	calm       bool
	machines   map[string]bool  // Whether each runs
	registered map[string]int64 // IDs of the runners on GitHub
	online     map[string]bool  // Runners that were started, so that they can get jobs
	jobs       map[string]int64 // Running jobs by runner
	gitea      bool             // Whether the runners are on Gitea
	disabled   map[string]bool  // Runners that Gitea gives no jobs
	byHand     map[string]bool  // Runners that someone deleted
	creating   map[string]bool  // Calls of Create that have not returned
	lastID     int64
	late       sync.WaitGroup // Creations that go on, and jobs
	hung       int
	appeared   int
	lateJobs   int
}

type worldView struct {
	types.Backend
	w *world
}

func (w *world) Get(string) (types.Backend, error) { return worldView{w: w}, nil }

func (w *world) Configured(name string) (types.Backend, error) { return w.Get(name) }

func (w *world) pause() { time.Sleep(time.Duration(rand.IntN(4)) * time.Millisecond) }

// chance is true in one of n cases, but never in a calm world.
func (w *world) chance(n int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.calm && rand.IntN(n) == 0
}

func (w *world) hang(ctx context.Context) error {
	w.mu.Lock()
	w.hung++
	w.mu.Unlock()
	return hang(ctx)
}

func (w *world) add(name string, runs bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.machines[name] = runs
	// Nothing may exist that arvm does not know
	if r, err := w.s.GetRunnerByName(name); err != nil || r == nil || r.InstanceID.String != name {
		w.t.Errorf("Instance %s has no record: %+v, %v", name, r, err)
	}
}

func (v worldView) Type() types.BackendType { return types.BackendDocker }

func (v worldView) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	w := v.w
	w.mu.Lock()
	if _, ok := w.creating[spec.Name]; ok || len(w.creating) >= cap(w.m.provisionSem) {
		w.t.Errorf("Creating %s next to %v", spec.Name, w.creating)
	}
	w.creating[spec.Name] = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.creating, spec.Name)
	}()

	w.pause()
	switch {
	case w.chance(6):
		return nil, errTest
	case w.chance(5): // Stops during a download, which the server may finish
		err := w.hang(ctx)
		if w.chance(2) {
			w.late.Add(1)
			go func() {
				defer w.late.Done()
				w.pause()
				w.mu.Lock()
				w.appeared++
				w.mu.Unlock()
				w.add(spec.Name, true)
			}()
		}
		return nil, err
	}
	w.add(spec.Name, false)
	w.pause()
	w.mu.Lock()
	if _, ok := w.machines[spec.Name]; ok {
		w.machines[spec.Name] = true
	}
	w.mu.Unlock()
	if w.chance(4) { // Waits for cloud-init
		return nil, w.hang(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &types.Instance{ID: spec.Name}, nil
}

func (v worldView) WaitForReady(ctx context.Context, _ string, _ time.Duration) error {
	if v.w.chance(10) {
		return v.w.hang(ctx)
	}
	return ctx.Err()
}

func (v worldView) Exec(ctx context.Context, id string, cmd []string, _ io.Reader) (*types.ExecResult, error) {
	w := v.w
	w.pause()
	if cmd[2] == startScript || cmd[2] == giteaStartScript {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !w.chance(5) {
			w.startRunner(id)
		}
	}
	if w.chance(5) {
		return nil, w.hang(ctx)
	}
	if w.chance(8) {
		return nil, errTest
	}
	return &types.ExecResult{Stdout: "0\n"}, ctx.Err()
}

// startRunner connects a runner to GitHub, which may give it a job at some time.
func (w *world) startRunner(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.machines[name]; !ok {
		return
	}
	w.online[name] = true
	w.late.Add(1)
	go func() {
		defer w.late.Done()
		time.Sleep(time.Duration(rand.IntN(30)) * time.Millisecond)
		w.runJob(name)
	}()
}

func (w *world) runJob(name string) {
	w.mu.Lock()
	id, ok := w.registered[name]
	if !ok || !w.online[name] || w.disabled[name] || w.calm {
		w.mu.Unlock()
		return
	}
	w.lastID++
	event := types.JobEvent{RequestID: w.lastID, RunnerName: name, Result: "succeeded"}
	if w.gitea {
		event.Provider, event.RunnerID, event.Repository = config.ProviderGitea, id, "o/r"
	}
	w.jobs[name] = w.lastID
	w.mu.Unlock()

	w.pause() // arvm gets the message later
	if r, err := w.s.GetRunnerByName(name); err == nil && r != nil && r.State != string(StateIdle) {
		w.mu.Lock()
		w.lateJobs++
		w.mu.Unlock()
	}
	if err := w.m.JobStarted(event); err != nil {
		w.t.Error(err)
	}
	time.Sleep(time.Duration(rand.IntN(60)) * time.Millisecond)

	w.mu.Lock()
	if _, ok := w.machines[name]; !ok && !w.byHand[name] {
		w.t.Errorf("Instance %s was gone before its job ended", name)
	}
	delete(w.jobs, name)
	delete(w.registered, name)
	delete(w.online, name)
	w.mu.Unlock()
	if w.gitea {
		event.RunnerName = ""
	}
	if err := w.m.JobCompleted(context.Background(), event); err != nil {
		w.t.Error(err)
	}
}

func (v worldView) GetLogs(context.Context, string, time.Time) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (v worldView) Get(ctx context.Context, id string) (*types.Instance, error) {
	if v.w.chance(8) {
		return nil, errTest
	}
	v.w.mu.Lock()
	defer v.w.mu.Unlock()
	runs, ok := v.w.machines[id]
	switch {
	case !ok:
		return nil, types.ErrInstanceNotFound
	case runs:
		return &types.Instance{ID: id, Status: types.StatusRunning}, nil
	}
	return &types.Instance{ID: id, Status: types.StatusStarting}, nil
}

// Delete succeeds if there is no such instance, as docker rm -f does.
func (v worldView) Delete(ctx context.Context, id string, _ bool) error {
	w := v.w
	w.pause()
	if w.chance(6) {
		return w.hang(ctx)
	}
	if w.chance(6) {
		return errTest
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if job, ok := w.jobs[id]; ok && !w.byHand[id] {
		w.t.Errorf("Deleting %s, which runs job %d", id, job)
	}
	delete(w.machines, id)
	delete(w.online, id)
	return nil
}

func (w *world) RunnerExists(_ context.Context, name string) (bool, error) {
	if w.chance(8) {
		return false, errGitHub
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.registered[name]
	return ok, nil
}

func (w *world) RunnerConnection(_ context.Context, name string, _ int64) (types.Connection, error) {
	if w.chance(8) {
		return "", errGitHub
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, busy := w.jobs[name]
	_, ok := w.registered[name]
	switch {
	case !ok || busy && !w.online[name]:
		return types.ConnectionUnknown, nil
	case w.online[name]:
		return types.ConnectionOnline, nil
	}
	return types.ConnectionOffline, nil
}

func (w *world) RemoveUnlessBusy(_ context.Context, name string, _ int64) (types.Removal, error) {
	w.pause()
	if w.chance(5) {
		return "", errGitHub
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.jobs[name]; ok {
		return types.RemovalHasJob, nil
	}
	if _, ok := w.registered[name]; !ok {
		return types.RemovalUnknown, nil
	}
	delete(w.registered, name)
	return types.RemovalDone, nil
}

// giteaWorld is the Gitea of a world. It removes any runner when asked to, and only
// its lists say which ones have a job.
type giteaWorld struct{ w *world }

func (g giteaWorld) runner(id int64) string {
	for name, other := range g.w.registered {
		if other == id {
			return name
		}
	}
	return ""
}

func (g giteaWorld) GetRunner(_ context.Context, id int64) (*gitea.Runner, error) {
	if g.w.chance(8) {
		return nil, errGitHub
	}
	g.w.mu.Lock()
	defer g.w.mu.Unlock()
	name := g.runner(id)
	if name == "" {
		return nil, gitea.ErrNotFound
	}
	status := "offline"
	if g.w.online[name] {
		status = "online"
	}
	return &gitea.Runner{ID: id, Name: name, Status: status}, nil
}

func (g giteaWorld) DisableRunner(_ context.Context, id int64) error {
	g.w.pause()
	if g.w.chance(8) {
		return errGitHub
	}
	g.w.mu.Lock()
	defer g.w.mu.Unlock()
	name := g.runner(id)
	if name == "" {
		return gitea.ErrNotFound
	}
	g.w.disabled[name] = true
	return nil
}

func (g giteaWorld) DeleteRunner(_ context.Context, id int64) error {
	if g.w.chance(8) {
		return errGitHub
	}
	g.w.mu.Lock()
	defer g.w.mu.Unlock()
	name := g.runner(id)
	if job, ok := g.w.jobs[name]; ok && !g.w.byHand[name] {
		g.w.t.Errorf("Deregistering %s, which runs job %d", name, job)
	}
	delete(g.w.registered, name)
	return nil
}

func (g giteaWorld) GetJob(_ context.Context, _ string, id int64) (*gitea.Job, error) {
	if g.w.chance(8) {
		return nil, errGitHub
	}
	g.w.mu.Lock()
	defer g.w.mu.Unlock()
	for _, job := range g.w.jobs {
		if job == id {
			return &gitea.Job{ID: id, Status: gitea.JobInProgress}, nil
		}
	}
	return &gitea.Job{ID: id, Status: gitea.JobCompleted}, nil
}

func (g giteaWorld) ListJobs(context.Context, string) (*gitea.JobList, error) {
	if g.w.chance(8) {
		return nil, errGitHub
	}
	incomplete := g.w.chance(8)
	g.w.mu.Lock()
	defer g.w.mu.Unlock()
	list := &gitea.JobList{}
	if incomplete {
		list.Incomplete = errTest
		return list, nil
	}
	for name, job := range g.w.jobs {
		list.Jobs = append(list.Jobs, gitea.Job{ID: job, Status: gitea.JobInProgress, RunnerID: g.w.registered[name]})
	}
	return list, nil
}

func (w *world) jit(ctx context.Context, name string) (*types.JITConfig, error) {
	if w.chance(12) {
		return nil, w.hang(ctx)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastID++
	w.registered[name] = w.lastID
	return &types.JITConfig{RunnerID: w.lastID, Encoded: "secret"}, nil
}

// Whatever hangs or fails, a limit never ends a job, and arvm never forgets an
// instance.
func TestRandomEvents(t *testing.T) {
	for round := range 6 {
		onGitea := round%2 == 1
		t.Run(fmt.Sprintf("%d gitea=%t", round/2, onGitea), func(t *testing.T) {
			m, s := setupManagerTest(t)
			defer func() { _ = s.Close() }()
			w := &world{
				t: t, m: m, s: s, machines: map[string]bool{}, registered: map[string]int64{}, online: map[string]bool{},
				jobs: map[string]int64{}, byHand: map[string]bool{}, creating: map[string]bool{},
				gitea: onGitea, disabled: map[string]bool{},
			}
			log := &syncBuffer{}
			m.backends, m.ghClient, m.log = w, w, logging.NewWithOutput("info", log)
			if onGitea {
				m.poolMgr = pool.NewManager([]config.PoolConfig{{Name: "test-pool", Provider: config.ProviderGitea, Backend: "b"}}, s, m.log)
				m.gitea = newGiteaProvider(giteaWorld{w}, s, m.log)
				m.gitea.settle = 2 * time.Millisecond
			}
			m.provisionSem = make(chan struct{}, 8)
			m.logTimeout = 20 * time.Millisecond
			m.earlyDeleteInterval = 3 * time.Millisecond
			m.connectInterval = 5 * time.Millisecond
			const limit = 40 * time.Millisecond
			m.limits = limits{create: limit, ready: limit / 2, install: limit, connect: limit, remove: limit / 2, late: time.Hour}
			// Everything that failed is due at once
			var ahead atomic.Int64
			ahead.Store(int64(6 * time.Minute))
			m.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }

			ctx := context.Background()
			for range 80 {
				if _, err := m.CreateRunner(ctx, "test-pool", w.jit); err != nil {
					t.Fatal(err)
				}
			}
			busy := func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return len(m.settingUp) > 0
			}
			var deleting sync.WaitGroup
			for range 4 { // Each waits for the mutex most of the time
				deleting.Go(func() {
					for ; busy(); time.Sleep(20 * time.Millisecond) {
						// Most are deleted while their instance is created or set up
						state := []State{StateProvisioning, StateProvisioning, StateProvisioning, StateFailed, StateIdle, StateBusy}[rand.IntN(6)]
						runners, err := m.List("", string(state))
						if err != nil || len(runners) == 0 {
							continue
						}
						r := runners[rand.IntN(len(runners))]
						w.mu.Lock()
						w.byHand[r.Name] = true
						w.mu.Unlock()
						short, cancel := context.WithTimeout(ctx, time.Millisecond)
						_ = m.Delete(short, r.ID)
						cancel()
					}
				})
			}
			for ; busy(); time.Sleep(5 * time.Millisecond) {
				m.check(ctx)
			}
			deleting.Wait()

			w.mu.Lock()
			w.calm = true
			w.mu.Unlock()
			w.late.Wait()
			m.wg.Wait()
			m.limits.remove = long
			ahead.Store(int64(3 * time.Hour))
			for range 3 {
				m.check(ctx)
				m.wg.Wait()
			}
			runners, err := m.List("", "")
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range runners {
				if r.State != StateIdle {
					t.Errorf("Expected only idle runners to be left, got %+v", r)
				}
				if err := m.Delete(ctx, r.ID); err != nil && !errors.Is(err, ErrDeleting) {
					t.Error(err)
				}
			}
			m.wg.Wait()
			if left, err := m.List("", ""); err != nil || len(left) > 0 || len(w.machines) > 0 {
				t.Errorf("Expected nothing to be left, got %+v, %v, %v", left, w.machines, err)
			}
			if n := len(m.creating) + len(m.mayAppear) + len(m.deletions) + len(m.removals) + len(m.settingUp) + len(m.notConnected); n > 0 {
				t.Errorf("Expected nothing to be left in memory, got %d entries", n)
			}
			t.Logf("%d calls hung, %d instances appeared late, %d jobs started on runners that were not idle, %d runners deleted by hand",
				w.hung, w.appeared, w.lateJobs, len(w.byHand))
			if t.Failed() {
				t.Log(log.String())
			}
		})
	}
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type execCall struct {
	cmd   []string
	stdin string
}

// fakeBackend records calls. Methods the manager does not use panic.
type fakeBackend struct {
	types.Backend
	mu        sync.Mutex
	execs     []execCall
	deleted   []string
	createErr error
	getErr    error                                // Answers Get. Without it, the instance exists until it is deleted
	onGet     func() (types.InstanceStatus, error) // Replaces the status and getErr
	local     bool                                 // Whether instances are created locally
	onHost    bool                                 // Whether they run on arvm's host
	onStart   func()
	onConsole func()
	onDelete  func(ctx context.Context, id string) error
	onCreate  func(ctx context.Context, name string) error
	onReady   func(ctx context.Context) error
	onExec    func(ctx context.Context, script string) error // Runs before a setup command
	onDocker  func() (*types.ExecResult, error)              // Answers docker info
	onLogs    func(ctx context.Context)                      // Like onConsole, with the context
	typ       types.BackendType
	// unavailable makes the lookup fail
	unavailable atomic.Bool
	calls       *callLog
	// results has the answers of setup commands, by script
	results map[string]*types.ExecResult
	// root has the files of the instance. If it is set, endScript runs with them
	root string
	// disk answers how much disk an instance uses, if it is set
	disk func(ctx context.Context) (int64, error)
	// instance answers reads of logs and deletions
	instance backendtest.Fake
}

func (b *fakeBackend) Get(name string) (types.Backend, error) {
	if b.unavailable.Load() {
		return nil, fmt.Errorf("backend %s is %w", name, types.ErrBackendUnavailable)
	}
	return b.asBackend(), nil
}

func (b *fakeBackend) Configured(string) (types.Backend, error) { return b.asBackend(), nil }

// backendView exposes a fakeBackend as a types.Backend, whose Get differs.
type backendView struct {
	types.Backend
	f *fakeBackend
}

func (b *fakeBackend) asBackend() types.Backend { return backendView{f: b} }

// callLog records calls in the order in which they start. It may be nil.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(call string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *callLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

func (l *callLog) count(call string) int {
	n := 0
	for _, c := range l.get() {
		if c == call {
			n++
		}
	}
	return n
}

func (v backendView) Get(ctx context.Context, id string) (*types.Instance, error) {
	if v.f.onGet != nil {
		status, err := v.f.onGet()
		return &types.Instance{ID: id, Status: status}, err
	}
	if v.f.getErr != nil {
		return nil, v.f.getErr
	}
	return v.f.instance.Get(ctx, id)
}

func (v backendView) Type() types.BackendType { return v.f.typ }

func (v backendView) InstanceSettings() []types.InstanceSetting {
	return []types.InstanceSetting{types.SettingNetworkMbitPerSecond}
}

func (v backendView) CreatesLocally() bool { return v.f.local }

func (v backendView) OnThisHost(context.Context) bool { return v.f.onHost }

func (v backendView) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	if v.f.createErr != nil {
		return nil, v.f.createErr
	}
	if v.f.onCreate != nil {
		if err := v.f.onCreate(ctx, spec.Name); err != nil {
			return nil, err
		}
	}
	return &types.Instance{ID: spec.Name}, nil
}

func (v backendView) MeasuresDisk() bool { return v.f.disk != nil }

func (v backendView) DiskUse(ctx context.Context, _ string) (int64, error) { return v.f.disk(ctx) }

func (v backendView) WaitForReady(ctx context.Context, id string, timeout time.Duration) error {
	if v.f.onReady != nil {
		return v.f.onReady(ctx)
	}
	return nil
}

func (v backendView) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	if len(cmd) > 2 && (cmd[2] == readLogScript || cmd[2] == endScript) {
		v.f.calls.add("output")
		if cmd[2] == endScript && v.f.root != "" {
			return v.f.runEndScript(ctx, cmd)
		}
		return v.f.instance.Exec(ctx, id, cmd, stdin)
	}
	if slices.Equal(cmd, []string{"docker", "info"}) {
		v.f.calls.add("docker info")
		if v.f.onDocker != nil {
			return v.f.onDocker()
		}
		return &types.ExecResult{}, nil
	}
	call := execCall{cmd: cmd}
	if stdin != nil {
		data, _ := io.ReadAll(stdin)
		call.stdin = string(data)
	}
	v.f.mu.Lock()
	v.f.execs = append(v.f.execs, call)
	v.f.mu.Unlock()
	if cmd[2] == startScript && v.f.onStart != nil {
		v.f.onStart()
	}
	if v.f.onExec != nil {
		if err := v.f.onExec(ctx, cmd[2]); err != nil {
			return v.f.results[cmd[2]], err
		}
	}
	if result := v.f.results[cmd[2]]; result != nil {
		return result, nil
	}
	return &types.ExecResult{}, nil
}

func (v backendView) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	v.f.calls.add("console")
	if v.f.onConsole != nil {
		v.f.onConsole()
	}
	if v.f.onLogs != nil {
		v.f.onLogs(ctx)
	}
	return v.f.instance.GetLogs(ctx, id, since)
}

func (v backendView) Delete(ctx context.Context, id string, force bool) error {
	v.f.calls.add("delete")
	if v.f.onDelete != nil {
		if err := v.f.onDelete(ctx, id); err != nil {
			return err
		}
	}
	if err := v.f.instance.Delete(ctx, id, force); err != nil {
		return err
	}
	v.f.mu.Lock()
	defer v.f.mu.Unlock()
	v.f.deleted = append(v.f.deleted, id)
	return nil
}

// fakeGitHub knows the runners in known, and none of them has a job.
type fakeGitHub struct {
	known    map[string]bool
	err      error
	onExists func(ctx context.Context, name string) (bool, error)
	onRemove func(ctx context.Context, name string) (types.Removal, error)
	// onConnection answers whether a runner is connected. Without it, all are
	onConnection func(ctx context.Context, name string) (types.Connection, error)
	calls        *callLog

	mu      sync.Mutex
	removed []int64
}

func (g *fakeGitHub) RunnerExists(ctx context.Context, name string) (bool, error) {
	g.calls.add("exists " + name)
	if g.onExists != nil {
		return g.onExists(ctx, name)
	}
	return g.known[name], g.err
}

func (g *fakeGitHub) RemoveUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error) {
	g.calls.add("remove")
	if g.onRemove != nil {
		return g.onRemove(ctx, name)
	}
	if !g.known[name] {
		return types.RemovalUnknown, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.removed = append(g.removed, id)
	return types.RemovalDone, nil
}

func (g *fakeGitHub) RunnerConnection(ctx context.Context, name string, _ int64) (types.Connection, error) {
	g.calls.add("connection " + name)
	if g.onConnection != nil {
		return g.onConnection(ctx, name)
	}
	return types.ConnectionOnline, nil
}

func setupLifecycle(t *testing.T) (*Manager, *store.Store, *fakeBackend, *fakeGitHub) {
	t.Helper()
	m, s := setupManagerTest(t)
	t.Cleanup(func() { s.Close() })
	calls := &callLog{}
	b, gh := &fakeBackend{calls: calls}, &fakeGitHub{known: map[string]bool{}, calls: calls}
	m.backends, m.ghClient, m.runnerVersion = b, gh, "9.9.9"
	m.connectInterval = time.Millisecond
	return m, s, b, gh
}

func fakeJIT(ctx context.Context, name string) (*types.JITConfig, error) {
	return &types.JITConfig{RunnerID: 42, Encoded: "secret"}, nil
}

func create(t *testing.T, m *Manager) *Runner {
	t.Helper()
	id, err := m.CreateRunner(context.Background(), "test-pool", fakeJIT)
	if err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	return m.Get(id)
}

func addStored(t *testing.T, s *store.Store, name string, state State, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := s.CreateRunner(&store.Runner{ID: name, Name: name, PoolID: "test-pool", BackendType: "b", State: string(state), CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRunnerPassesJITConfigOverStdin(t *testing.T) {
	m, _, b, _ := setupLifecycle(t)
	r := create(t, m)

	if r.State != StateIdle || r.GitHubRunnerID != 42 || r.InstanceID != r.Name {
		t.Errorf("Unexpected runner: %+v", r)
	}
	if len(b.execs) != 4 {
		t.Fatalf("Expected commands for the user, the runner, its owner and the start, got %d", len(b.execs))
	}
	if !slices.Contains(b.execs[1].cmd, "9.9.9") {
		t.Errorf("Expected the runner version in %q", b.execs[1].cmd)
	}
	if b.execs[3].stdin != "secret\n" {
		t.Errorf("Expected the JIT config on stdin, got %q", b.execs[3].stdin)
	}
	for _, call := range b.execs {
		if strings.Contains(strings.Join(call.cmd, " "), "secret") {
			t.Error("Expected the JIT config to stay out of the arguments")
		}
	}
}

func TestCreateRunnerStoresProvider(t *testing.T) {
	for provider, want := range map[string]string{"": "github", "github": "github", "gitea": "gitea"} {
		m, s, _, _ := setupLifecycle(t)
		m.poolMgr = pool.NewManager([]config.PoolConfig{{Name: "test-pool", Provider: provider, Backend: "b"}}, s, m.log)
		if r := create(t, m); r.Provider != want {
			t.Errorf("Expected provider %s for a pool with %q, got %s", want, provider, r.Provider)
		}
	}
}

func TestJobsOfProvidersAreSeparate(t *testing.T) {
	m, s, _, _ := setupLifecycle(t)
	ctx := context.Background()
	addStored(t, s, "on-github", StateIdle, 0)
	addGitea(t, s, "on-gitea", StateIdle)
	if _, err := s.DB().Exec("UPDATE runners SET github_runner_id = 42 WHERE id = 'on-gitea'"); err != nil {
		t.Fatal(err)
	}

	// Both providers can give a job the same ID
	events := []types.JobEvent{
		{RequestID: 7, RunnerName: "on-github", Result: "succeeded"},
		{Provider: "gitea", RequestID: 7, RunnerID: 42, RunnerName: "on-gitea", Result: "failed"},
	}
	for _, event := range events {
		if err := m.JobStarted(event); err != nil {
			t.Fatal(err)
		}
	}
	// The first runner's row may be deleted before its job completes
	if err := s.DeleteRunner("on-github"); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if err := m.JobCompleted(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	m.wg.Wait()

	jobs, err := s.ListJobs(time.Now().Add(-time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, j := range jobs {
		got[j.Provider] = j.RunnerID.String + " " + j.Result.String
	}
	if want := map[string]string{"github": "on-github succeeded", "gitea": "on-gitea failed"}; len(jobs) != 2 || !maps.Equal(got, want) {
		t.Errorf("Expected jobs %v, got %v", want, got)
	}
}

func addGitea(t *testing.T, s *store.Store, name string, state State) {
	t.Helper()
	now := time.Now()
	if err := s.CreateRunner(&store.Runner{ID: name, Name: name, PoolID: "test-pool", BackendType: "b", Provider: "gitea", State: string(state), CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
}

func TestJobEventsOfAnotherProviderAreIgnored(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	addStored(t, s, "on-github", StateIdle, 0)
	addGitea(t, s, "on-gitea", StateIdle)

	for _, event := range []types.JobEvent{
		{Provider: "gitea", RequestID: 7, RunnerName: "on-github", Result: "succeeded"},
		{Provider: "github", RequestID: 8, RunnerName: "on-gitea", Result: "succeeded"},
		{RequestID: 9, RunnerName: "on-gitea", Result: "succeeded"}, // Means GitHub
	} {
		if err := m.JobStarted(event); err != nil {
			t.Fatal(err)
		}
		if r := m.Get(event.RunnerName); r == nil || r.State != StateIdle || r.CurrentJobID != 0 {
			t.Errorf("Expected %+v not to start on the runner, got %+v", event, r)
		}
		if err := m.JobCompleted(context.Background(), event); err != nil {
			t.Fatal(err)
		}
		m.wg.Wait()
		if r := m.Get(event.RunnerName); r == nil || r.State != StateIdle {
			t.Errorf("Expected %+v to keep the runner, got %+v", event, r)
		}
	}
	if len(b.deleted) > 0 {
		t.Errorf("Expected no instance to be deleted, got %v", b.deleted)
	}
	if jobs, err := s.ListJobs(time.Now().Add(-time.Hour), ""); err != nil || len(jobs) > 0 {
		t.Errorf("Expected no jobs, got %+v, %v", jobs, err)
	}
}

func TestCreateRunnerFailureBacksOff(t *testing.T) {
	m, _, b, _ := setupLifecycle(t)
	b.createErr = errors.New("no such image")
	r := create(t, m)

	if r.State != StateFailed || !strings.Contains(r.ErrorMessage, "no such image") {
		t.Errorf("Unexpected runner: %+v", r)
	}
	if !m.poolMgr.BackingOff("test-pool") {
		t.Error("Expected the pool to back off")
	}
	if got := m.poolMgr.Attempts("test-pool"); got.Failures != 1 || got.Runner != r.ID {
		t.Errorf("Expected one failure of %s, got %+v", r.ID, got)
	}
}

func TestJobLifecycle(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	r := create(t, m)
	event := types.JobEvent{RequestID: 5, RunnerName: r.Name, JobName: "build", Repository: "o/r"}

	// Messages can be delivered more than once
	for range 2 {
		if err := m.JobStarted(event); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.Get(r.ID); got.State != StateBusy || got.CurrentJobID != 5 {
		t.Errorf("Expected a busy runner, got %+v", got)
	}

	event.Result = "succeeded"
	for range 2 {
		if err := m.JobCompleted(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	m.wg.Wait()

	if m.Get(r.ID) != nil {
		t.Error("Expected the runner to be deleted")
	}
	if !slices.Equal(b.deleted, []string{r.Name}) {
		t.Errorf("Expected the instance to be deleted once, got %v", b.deleted)
	}
	jobs, err := s.ListJobs(time.Now().Add(-time.Hour), "test-pool")
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Status != "completed" || jobs[0].Result.String != "succeeded" || jobs[0].RunnerID.String != r.ID {
		t.Errorf("Unexpected jobs: %+v", jobs)
	}

	// A late start message must not revive the job
	if err := m.JobStarted(event); err != nil {
		t.Fatal(err)
	}
}

func TestJobStartedBeforeRunnerIsIdle(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	b.onStart = func() {
		runners, _ := s.ListRunners("", "")
		if err := m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: runners[0].Name}); err != nil {
			t.Error(err)
		}
	}
	if r := create(t, m); r.State != StateBusy {
		t.Errorf("Expected the runner to stay busy, got %s", r.State)
	}
}

func TestJobCompletedWithoutRunner(t *testing.T) {
	m, _, b, _ := setupLifecycle(t)
	for _, name := range []string{"", "unknown"} {
		if err := m.JobCompleted(context.Background(), types.JobEvent{RequestID: 1, RunnerName: name}); err != nil {
			t.Errorf("Unexpected error for %q: %v", name, err)
		}
	}
	if len(b.deleted) != 0 {
		t.Errorf("Expected nothing to be deleted, got %v", b.deleted)
	}
}

func TestDeleteAfterRestart(t *testing.T) {
	m, s, b, gh := setupLifecycle(t)
	r := create(t, m)
	gh.known[r.Name] = true

	restarted := NewManager(s, b, Providers{GitHub: gh}, m.poolMgr, Options{}, m.log)
	if err := restarted.Delete(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.deleted, []string{r.Name}) || !slices.Equal(gh.removed, []int64{42}) {
		t.Errorf("Expected instance and registration to be removed, got %v and %v", b.deleted, gh.removed)
	}
}

func TestReconcile(t *testing.T) {
	m, s, _, gh := setupLifecycle(t)
	addStored(t, s, "gone", StateBusy, time.Hour)
	addStored(t, s, "known", StateBusy, time.Hour)
	addStored(t, s, "recent", StateIdle, 0)
	gh.known["known"] = true

	gh.err = errors.New("unavailable")
	m.check(context.Background())
	m.wg.Wait()
	if m.Get("gone") == nil {
		t.Error("Expected runners to be kept when GitHub is unavailable")
	}

	gh.err = nil
	m.check(context.Background())
	m.wg.Wait()
	if m.Get("gone") != nil {
		t.Error("Expected the unknown runner to be deleted")
	}
	if m.Get("known") == nil || m.Get("recent") == nil {
		t.Error("Expected the known and recent runners to be kept")
	}
}

func TestStartRemovesInterruptedRunners(t *testing.T) {
	m, s, _, _ := setupLifecycle(t)
	addStored(t, s, "interrupted", StateProvisioning, time.Minute)
	addStored(t, s, "idle", StateIdle, time.Minute)

	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Stop()

	if m.Get("interrupted") != nil {
		t.Error("Expected the interrupted runner to be removed")
	}
	if m.Get("idle") == nil {
		t.Error("Expected the idle runner to be kept")
	}
}

// runEndScript runs endScript with the files in root.
func (b *fakeBackend) runEndScript(ctx context.Context, cmd []string) (*types.ExecResult, error) {
	args := slices.Clone(cmd[1:])
	for i, arg := range args {
		if i > 1 && strings.HasPrefix(arg, "/") {
			args[i] = b.root + arg
		}
	}
	args[1] = strings.NewReplacer("/proc/", b.root+"/proc/", "/sys/", b.root+"/sys/").Replace(args[1])
	return cli.Run(ctx, exec.CommandContext(ctx, cmd[0], args...), nil)
}

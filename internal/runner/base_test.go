package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const day = 24 * time.Hour

var errTest = errors.New("test failure")

// fakeCloner is a backend with machines that only have a name. The hooks run
// without its mutex, and before an operation takes effect.
type fakeCloner struct {
	types.Backend

	mu       sync.Mutex
	machines map[string]types.InstanceSpec
	calls    []string
	keyFile  string // Also part of the key, like user data
	onHost   bool   // Whether they run on arvm's host
	// unavailable are the names under which the backend does not work
	unavailable map[string]bool

	onList   func(ctx context.Context) error
	onCreate func(ctx context.Context, name string) error
	onReady  func(ctx context.Context, name string) error
	onBuild  func(ctx context.Context) (*types.ExecResult, error) // Installs the runner in a base
	// onExec runs any command instead of the hooks below if it returns a result
	onExec   func(id string, cmd []string, stdin io.Reader) *types.ExecResult
	onSetup  func(ctx context.Context) (*types.ExecResult, error) // Runs a setup script
	onUser   func() (*types.ExecResult, error)                    // Prepares the user
	onOwner  func() (*types.ExecResult, error)                    // Gives files to the user
	onDocker func(ctx context.Context) (*types.ExecResult, error) // Answers docker info
	// onDockerIn is like onDocker, but also gets the name of the machine
	onDockerIn func(ctx context.Context, name string) (*types.ExecResult, error)
	onSeal     func(ctx context.Context) error
	onClone    func(ctx context.Context, base, name string) error
	onDelete   func(ctx context.Context, name string) error
}

func (b *fakeCloner) Get(name string) (types.Backend, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unavailable[name] {
		return nil, fmt.Errorf("backend %s is %w", name, types.ErrBackendUnavailable)
	}
	return fakeClonerView{f: b}, nil
}

func (b *fakeCloner) Configured(string) (types.Backend, error) { return fakeClonerView{f: b}, nil }

// fakeClonerView is the backend, whose Get differs from that of the lookup.
type fakeClonerView struct {
	types.Backend
	f *fakeCloner
}

func (b *fakeCloner) record(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, fmt.Sprintf(format, args...))
}

// recorded returns the calls that start with one of the prefixes.
func (b *fakeCloner) recorded(prefixes ...string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var calls []string
	for _, call := range b.calls {
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(call, p) }) {
			calls = append(calls, call)
		}
	}
	return calls
}

func (b *fakeCloner) add(names ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, name := range names {
		b.machines[name] = types.InstanceSpec{Name: name}
	}
}

func (b *fakeCloner) has(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.machines[name]
	return ok
}

func (v fakeClonerView) Type() types.BackendType { return types.BackendOrbstack }

func (v fakeClonerView) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	v.f.record("create %s cpus=%d memory=%d disk=%d", spec.Name, spec.CPUs, spec.MemoryMB, spec.DiskGB)
	if v.f.onCreate != nil {
		if err := v.f.onCreate(ctx, spec.Name); err != nil {
			return nil, err
		}
	}
	v.f.mu.Lock()
	defer v.f.mu.Unlock()
	v.f.machines[spec.Name] = spec
	return &types.Instance{ID: spec.Name}, nil
}

func (v fakeClonerView) WaitForReady(ctx context.Context, id string, timeout time.Duration) error {
	v.f.record("ready %s", id)
	if v.f.onReady != nil {
		return v.f.onReady(ctx, id)
	}
	return nil
}

func (v fakeClonerView) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	if v.f.onExec != nil {
		if result := v.f.onExec(id, cmd, stdin); result != nil {
			return result, nil
		}
	}
	switch {
	case slices.Equal(cmd, []string{"docker", "info"}):
		v.f.record("docker info %s", id)
		if v.f.onDocker != nil {
			return v.f.onDocker(ctx)
		}
		if v.f.onDockerIn != nil {
			return v.f.onDockerIn(ctx, id)
		}
	case cmd[2] == dockerInstallScript:
		v.f.record("docker install %s", id)
	case cmd[2] == setupScript:
		script, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		v.f.record("setup %s %s", id, script)
		if v.f.onSetup != nil {
			return v.f.onSetup(ctx)
		}
	case cmd[2] == installScript && slices.Contains(cmd, "strict"):
		v.f.record("install %s strict", id)
		if v.f.onBuild != nil {
			return v.f.onBuild(ctx)
		}
	case cmd[2] == installScript:
		v.f.record("install %s", id)
	case cmd[2] == startScript:
		v.f.record("start %s", id)
	case cmd[2] == userScript:
		v.f.record("user %s %s", id, strings.Join(cmd[4:], " "))
		if v.f.onUser != nil {
			return v.f.onUser()
		}
	case cmd[2] == ownerScript:
		v.f.record("owner %s %s", id, strings.Join(cmd[4:], " "))
		if v.f.onOwner != nil {
			return v.f.onOwner()
		}
	}
	return &types.ExecResult{}, nil
}

func (v fakeClonerView) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (v fakeClonerView) OnThisHost(context.Context) bool { return v.f.onHost }

func (v fakeClonerView) Get(ctx context.Context, id string) (*types.Instance, error) {
	if !v.f.has(id) {
		return nil, types.ErrInstanceNotFound
	}
	return &types.Instance{ID: id}, nil
}

func (v fakeClonerView) Delete(ctx context.Context, id string, force bool) error {
	v.f.record("delete %s", id)
	if v.f.onDelete != nil {
		if err := v.f.onDelete(ctx, id); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	v.f.mu.Lock()
	defer v.f.mu.Unlock()
	if _, ok := v.f.machines[id]; !ok {
		return errors.New("no such machine")
	}
	delete(v.f.machines, id)
	return nil
}

// failingImage is an image whose key cannot be computed.
const failingImage = "failing"

func (v fakeClonerView) BaseKey(spec types.InstanceSpec) (string, error) {
	if spec.Image == failingImage {
		return "", errTest
	}
	if v.f.keyFile == "" {
		return spec.Image, nil
	}
	data, err := os.ReadFile(v.f.keyFile)
	return spec.Image + string(data), err
}

func (v fakeClonerView) ListBases(ctx context.Context) ([]string, error) {
	v.f.record("list")
	if v.f.onList != nil {
		if err := v.f.onList(ctx); err != nil {
			return nil, err
		}
	}
	v.f.mu.Lock()
	defer v.f.mu.Unlock()
	var names []string
	for name := range v.f.machines {
		if strings.HasPrefix(name, types.BasePrefix) || strings.HasPrefix(name, types.BuildPrefix) {
			names = append(names, name)
		}
	}
	return names, nil
}

func (v fakeClonerView) SealBase(ctx context.Context, name, newName string) error {
	v.f.record("seal %s %s", name, newName)
	if v.f.onSeal != nil {
		if err := v.f.onSeal(ctx); err != nil {
			return err
		}
	}
	v.f.mu.Lock()
	defer v.f.mu.Unlock()
	delete(v.f.machines, name)
	v.f.machines[newName] = types.InstanceSpec{Name: newName}
	return nil
}

func (v fakeClonerView) Clone(ctx context.Context, base string, spec types.InstanceSpec) (*types.Instance, error) {
	v.f.record("clone %s %s cpus=%d memory=%d disk=%d", base, spec.Name, spec.CPUs, spec.MemoryMB, spec.DiskGB)
	defer v.f.record("cloned %s", base)
	if v.f.onClone != nil {
		if err := v.f.onClone(ctx, base, spec.Name); err != nil {
			return nil, err
		}
	}
	if !v.f.has(base) {
		return nil, fmt.Errorf("base %s was deleted", base)
	}
	v.f.mu.Lock()
	defer v.f.mu.Unlock()
	v.f.machines[spec.Name] = spec
	return &types.Instance{ID: spec.Name}, nil
}

// syncBuffer is a log that can be read while it is written.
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

// baseTest is a manager whose clock only moves when a test says so.
type baseTest struct {
	*testing.T
	m   *Manager
	s   *store.Store
	b   *fakeCloner
	log *syncBuffer

	mu    sync.Mutex
	clock time.Time
	jits  []string // Runners that were registered
}

type baseOptions struct {
	pools       []config.PoolConfig
	maxAges     map[string]time.Duration // 7 days for backend b1 by default
	concurrency int                      // 10 by default
	serverID    string
}

func clonePool(name, backend string) config.PoolConfig {
	return config.PoolConfig{
		Name: name, Backend: backend, Labels: []string{"linux"}, MaxRunners: 10,
		Instance: config.InstanceConfig{Image: "ubuntu:24.04", CPUs: 2, MemoryMB: 4096, DiskGB: 10, User: config.DefaultUser},
	}
}

func newBaseTest(t *testing.T, opts baseOptions) *baseTest {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if opts.pools == nil {
		opts.pools = []config.PoolConfig{clonePool("p1", "b1")}
	}
	if opts.maxAges == nil {
		opts.maxAges = map[string]time.Duration{"b1": 7 * day}
	}
	if opts.concurrency == 0 {
		opts.concurrency = 10
	}
	bt := &baseTest{
		T:     t,
		s:     s,
		b:     &fakeCloner{machines: map[string]types.InstanceSpec{}},
		log:   &syncBuffer{},
		clock: time.Date(2026, 12, 25, 11, 34, 0, 0, time.UTC),
	}
	log := logging.NewWithOutput("debug", bt.log)
	bt.m = NewManager(s, bt.b, Providers{GitHub: &fakeGitHub{known: map[string]bool{}}}, pool.NewManager(opts.pools, s, log), Options{
		RunnerVersion:        "9.9.9",
		ProvisionConcurrency: opts.concurrency,
		BaseMaxAges:          opts.maxAges,
		ServerID:             opts.serverID,
	}, log)
	bt.m.connectInterval = time.Millisecond
	bt.m.bases.now = bt.now
	bt.m.bases.limits.poll = time.Millisecond
	return bt
}

// testBase runs f in fake time, see testConnection. Time does not pass while something
// waits for the lock of the bases.
func testBase(t *testing.T, opts baseOptions, f func(t *testing.T, bt *baseTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		bt := newBaseTest(t, opts)
		bt.s.DB().SetMaxOpenConns(1)
		f(t, bt)
	})
}

// wantTook checks how much fake time passed since start.
func wantTook(t *testing.T, start time.Time, want time.Duration) {
	t.Helper()
	if took := time.Since(start); took != want {
		t.Errorf("Expected it to take %s, took %s", want, took)
	}
}

func (bt *baseTest) now() time.Time {
	bt.mu.Lock()
	defer bt.mu.Unlock()
	return bt.clock
}

func (bt *baseTest) advance(d time.Duration) {
	bt.mu.Lock()
	defer bt.mu.Unlock()
	bt.clock = bt.clock.Add(d)
}

func (bt *baseTest) jit(ctx context.Context, name string) (*types.JITConfig, error) {
	bt.b.record("register %s", name)
	bt.mu.Lock()
	defer bt.mu.Unlock()
	bt.jits = append(bt.jits, name)
	return &types.JITConfig{RunnerID: 42, Encoded: "secret"}, nil
}

// start creates a runner without waiting for it.
func (bt *baseTest) start(ctx context.Context, pool string) string {
	bt.Helper()
	id, err := bt.m.CreateRunner(ctx, pool, bt.jit)
	if err != nil {
		bt.Fatal(err)
	}
	return id
}

// run creates a runner and waits for it and for all builds.
func (bt *baseTest) run(pool string) *Runner {
	bt.Helper()
	id := bt.start(context.Background(), pool)
	bt.m.wg.Wait()
	return bt.m.Get(id)
}

func (bt *baseTest) wantState(id string, state State, message string) {
	bt.Helper()
	r := bt.m.Get(id)
	if r == nil || r.State != state || !strings.Contains(r.ErrorMessage, message) {
		bt.Errorf("Expected a runner that is %s with %q, got %+v", state, message, r)
	}
}

// want compares the calls that start with one of the prefixes.
func (bt *baseTest) want(prefixes []string, want ...string) {
	bt.Helper()
	if got := bt.b.recorded(prefixes...); !slices.Equal(got, want) {
		bt.Errorf("Expected the calls\n%s\ngot\n%s", strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
}

func (bt *baseTest) wantCount(prefix string, want int) {
	bt.Helper()
	if got := bt.b.recorded(prefix); len(got) != want {
		bt.Errorf("Expected %d calls of %q, got %q", want, prefix, got)
	}
}

// waitFor waits for a condition that must become true. It only bounds how long
// a failing test takes.
func (bt *baseTest) waitFor(what string, condition func() bool) {
	for deadline := time.Now().Add(30 * time.Second); !condition(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			bt.Errorf("Timeout waiting for %s", what)
			return
		}
	}
}

func (bt *baseTest) waitForState(id string, state State) {
	bt.waitFor("runner to be "+string(state), func() bool {
		r := bt.m.Get(id)
		return r != nil && r.State == state
	})
}

// waitForLog waits for an entry in the logs of a runner.
func (bt *baseTest) waitForLog(id, text string) {
	bt.waitFor(text, func() bool { return strings.Contains(bt.runnerLogs(id), text) })
}

func (bt *baseTest) runnerLogs(id string) string {
	logs, err := bt.s.ListRunnerLogs(id, 0)
	if err != nil {
		bt.Error(err)
	}
	var text strings.Builder
	for _, l := range logs {
		text.WriteString(l.Message)
	}
	return text.String()
}

// waitForWriter waits until the deletion of a base waits for clones to end. The
// caller must be cloning.
func (bt *baseTest) waitForWriter() {
	bt.waitFor("a base to be deleted", func() bool {
		if bt.m.bases.lock.TryRLock() {
			bt.m.bases.lock.RUnlock()
			return false
		}
		return true
	})
}

func (bt *baseTest) hash(pool string) string {
	bt.Helper()
	hash, err := bt.m.bases.poolHash(bt.m.poolMgr.Get(pool).Config)
	if err != nil {
		bt.Fatal(err)
	}
	return hash
}

// base returns the name of a base of pool p1 with an age.
func (bt *baseTest) base(age time.Duration) string {
	bt.Helper()
	return types.BasePrefix + bt.hash("p1") + "." + bt.now().Add(-age).Format(baseTimeFormat)
}

func (bt *baseTest) builds(success, failed, canceled float64) {
	bt.Helper()
	metricstest.Gather(bt.T, bt.m.metrics).Check(bt.T, "arvm_base_builds_total", metricstest.Series{
		`arvm_base_builds_total{backend="b1",result="success"}`:  success,
		`arvm_base_builds_total{backend="b1",result="error"}`:    failed,
		`arvm_base_builds_total{backend="b1",result="canceled"}`: canceled,
	})
}

func failInstall(ctx context.Context) (*types.ExecResult, error) {
	return &types.ExecResult{ExitCode: 1, Stderr: "no space left"}, nil
}

func TestBase_BuildThenClone(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	r := bt.run("p1")
	bt.wantState(r.ID, StateIdle, "")

	suffix := bt.hash("p1") + ".202612251134"
	if !regexp.MustCompile(`^[0-9a-f]{12}\.\d{12}$`).MatchString(suffix) {
		t.Errorf("Unexpected name: %s", suffix)
	}
	build, base := "arvm.build."+suffix, "arvm.base."+suffix
	bt.want([]string{"create", "ready", "install", "seal", "clone ", "register", "start"},
		"create "+build+" cpus=0 memory=0 disk=0",
		"ready "+build,
		"install "+build+" strict",
		"seal "+build+" "+base,
		"clone "+base+" "+r.Name+" cpus=2 memory=4096 disk=10",
		"ready "+r.Name,
		"register "+r.Name,
		"start "+r.Name,
	)
	bt.builds(1, 0, 0)

	// The next runner only needs a clone
	bt.advance(time.Hour)
	bt.wantState(bt.run("p1").ID, StateIdle, "")
	bt.wantCount("create", 1)
	bt.wantCount("clone ", 2)
}

// All clones have the runner of the base, so its name has to be in the log.
func TestBase_Unchecked(t *testing.T) {
	for output, warnings := range map[string]int{uncheckedLine + "\npackages\n": 1, "packages\n": 0} {
		bt := newBaseTest(t, baseOptions{})
		bt.b.onBuild = func(context.Context) (*types.ExecResult, error) { return &types.ExecResult{Stdout: output}, nil }
		bt.wantState(bt.run("p1").ID, StateIdle, "")
		if got := strings.Count(bt.log.String(), `"base":"`+types.BasePrefix+bt.hash("p1")+`.202612251134"`); got != warnings {
			t.Errorf("Expected %d warnings after %q, got:\n%s", warnings, output, bt.log.String())
		}
	}
}

func TestBase_SharedBuild(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("fails=%v", fails), func(t *testing.T) {
			bt := newBaseTest(t, baseOptions{})
			release := make(chan struct{})
			bt.b.onBuild = func(ctx context.Context) (*types.ExecResult, error) {
				<-release
				if fails {
					return failInstall(ctx)
				}
				return &types.ExecResult{Stdout: "installed\n"}, nil
			}

			first := bt.start(context.Background(), "p1")
			bt.waitFor("the build", func() bool { return len(bt.b.recorded("install")) == 1 })
			second := bt.start(context.Background(), "p1")
			bt.waitForLog(second, "Waiting for base")
			bt.advance(time.Minute)
			close(release)
			bt.m.wg.Wait()

			bt.wantCount("create", 1)
			if fails {
				bt.wantState(first, StateFailed, "no space left")
				bt.wantState(second, StateFailed, "no space left")
				bt.wantCount("clone ", 0)

				// Only a runner created after the failure builds again
				bt.b.onBuild = nil
				bt.advance(time.Second)
				bt.wantState(bt.run("p1").ID, StateIdle, "")
				bt.wantCount("create", 2)
				return
			}
			bt.wantState(first, StateIdle, "")
			bt.wantState(second, StateIdle, "")
			bt.wantCount("clone ", 2)

			// The output of the build only goes to the runner that started it
			if got := bt.runnerLogs(first); got != "installed\n" {
				t.Errorf("Unexpected logs of the first runner: %q", got)
			}
			if got, want := bt.runnerLogs(second), "Waiting for base "+bt.hash("p1")+", which is being built\n"; got != want {
				t.Errorf("Expected %q, got %q", want, got)
			}
		})
	}
}

func TestBase_OneProvisioningSlot(t *testing.T) {
	bt := newBaseTest(t, baseOptions{concurrency: 1})
	bt.wantState(bt.run("p1").ID, StateIdle, "")

	bt = newBaseTest(t, baseOptions{concurrency: 1})
	release := make(chan struct{})
	bt.b.onBuild = func(ctx context.Context) (*types.ExecResult, error) {
		<-release
		return failInstall(ctx)
	}
	first := bt.start(context.Background(), "p1")
	bt.waitFor("the build", func() bool { return len(bt.b.recorded("install")) == 1 })
	second := bt.start(context.Background(), "p1")
	bt.advance(time.Minute)
	close(release)
	bt.m.wg.Wait()
	bt.wantState(first, StateFailed, "no space left")
	bt.wantState(second, StateFailed, "no space left")
	bt.wantCount("create", 1)
}

// A build can complete after a runner listed the bases, but before it waits.
func TestBase_CompletedWhileChoosing(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	spec := instanceSpec("r", bt.m.poolMgr.Get("p1").Config)
	b, _ := bt.b.Get("b1")
	built := bt.m.bases.built(bt.hash("p1"))
	bt.run("p1")
	if err := bt.m.bases.wait(context.Background(), b, "b1", bt.hash("p1"), "r", bt.now(), built, baseSpec{InstanceSpec: spec}); err != nil {
		t.Fatal(err)
	}
	bt.m.wg.Wait()
	bt.wantCount("create", 1)
}

func TestBase_CloneFails(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.add(bt.base(0))
	bt.b.onClone = func(context.Context, string, string) error { return errTest }
	bt.wantState(bt.run("p1").ID, StateFailed, "test failure")
	bt.wantCount("install", 0)
	bt.wantCount("register", 0)
}

func TestBase_ListFails(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.onList = func(context.Context) error { return errTest }
	bt.wantState(bt.run("p1").ID, StateFailed, "failed to list bases")
	bt.wantCount("create", 0)
	bt.wantCount("clone", 0)
}

func TestBase_NewestIsCloned(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.add(bt.base(2*day), bt.base(day), bt.base(3*day), "arvm.base.000000000000.202612251133", "arvm.base.other")
	r := bt.run("p1")
	bt.want([]string{"clone "}, "clone "+bt.base(day)+" "+r.Name+" cpus=2 memory=4096 disk=10")
	bt.wantCount("create", 0)
}

func nestedPool() config.PoolConfig {
	p := clonePool("p1", "b1")
	p.Instance.Nested = true
	return p
}

// hang blocks until its context ends, as a command does that hangs. The limits
// of the tests that use it are much shorter than its own.
func (bt *baseTest) hang(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(20 * time.Second):
		bt.Error("Expected a time limit")
		return errTest
	}
}

func TestBase_WaitsForDocker(t *testing.T) {
	testBase(t, baseOptions{pools: []config.PoolConfig{nestedPool()}}, func(t *testing.T, bt *baseTest) {
		attempts := 0
		bt.b.onDocker = func(context.Context) (*types.ExecResult, error) {
			if attempts++; attempts%3 != 0 {
				return &types.ExecResult{ExitCode: 1, Stderr: "cannot connect"}, nil
			}
			return &types.ExecResult{}, nil
		}
		r := bt.run("p1")
		bt.wantState(r.ID, StateIdle, "")
		base := bt.base(0)
		build := strings.Replace(base, types.BasePrefix, types.BuildPrefix, 1)
		bt.want([]string{"docker info", "seal", "register"},
			"docker info "+build, "docker info "+build, "docker info "+build, "seal "+build+" "+base,
			"docker info "+r.Name, "docker info "+r.Name, "docker info "+r.Name, "register "+r.Name)

		bt.m.bases.limits.docker = 20 * time.Millisecond
		bt.b.onDocker = func(ctx context.Context) (*types.ExecResult, error) { return nil, bt.hang(ctx) }
		start := time.Now()
		bt.wantState(bt.run("p1").ID, StateFailed, "docker did not start within 20ms")
		wantTook(t, start, 20*time.Millisecond)
		bt.wantCount("register", 1)
	})
}

func TestBase_BuildWithoutDockerFails(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebuild=%v", rebuild), func(t *testing.T) {
			testBase(t, baseOptions{pools: []config.PoolConfig{nestedPool()}}, func(t *testing.T, bt *baseTest) {
				bt.m.bases.limits.docker = 20 * time.Millisecond
				old, build := bt.base(8*day), strings.Replace(bt.base(0), types.BasePrefix, types.BuildPrefix, 1)
				// Only the Docker of the old base works
				bt.b.onDockerIn = func(ctx context.Context, name string) (*types.ExecResult, error) {
					if name == build {
						return &types.ExecResult{ExitCode: 1, Stderr: "cannot connect"}, nil
					}
					return &types.ExecResult{}, nil
				}
				if rebuild {
					bt.b.add(old)
				}
				start := time.Now()
				r := bt.run("p1")
				wantTook(t, start, 20*time.Millisecond)

				if rebuild {
					bt.wantState(r.ID, StateIdle, "")
					if !bt.b.has(old) {
						t.Error("Expected the old base to be kept")
					}
				} else {
					bt.wantState(r.ID, StateFailed, "docker did not start within 20ms: exit code 1: cannot connect")
				}
				bt.wantCount("seal", 0)
				bt.want([]string{"delete"}, "delete "+build)
				bt.builds(0, 1, 0)
			})
		})
	}
}

// writeScript creates a shell script that stands in for a command.
func writeScript(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDockerInstallScript(t *testing.T) {
	tests := []struct {
		name  string
		curl  string
		fails bool
		runs  bool // The installer
	}{
		{"installs", `while [ $# -gt 1 ] && [ "$1" != -o ]; do shift; done; echo 'touch "$MARKER"' >"$2"`, false, true},
		{"installer fails", `while [ $# -gt 1 ] && [ "$1" != -o ]; do shift; done; echo 'touch "$MARKER"; exit 3' >"$2"`, true, true},
		{"download fails", "exit 22", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Docker may be installed on the host, so only link what is needed
			bin, marker := t.TempDir(), filepath.Join(t.TempDir(), "installed")
			for _, name := range []string{"sh", "mktemp", "rm", "touch"} {
				path, err := exec.LookPath(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
					t.Fatal(err)
				}
			}
			writeScript(t, filepath.Join(bin, "curl"), tt.curl)
			run := func() error {
				cmd := exec.Command("bash", "-c", dockerInstallScript)
				cmd.Env = []string{"PATH=" + bin, "MARKER=" + marker, "TMPDIR=" + t.TempDir()}
				return cmd.Run()
			}
			if err := run(); (err != nil) != tt.fails {
				t.Errorf("Expected fails=%v, got %v", tt.fails, err)
			}
			if _, err := os.Stat(marker); (err == nil) != tt.runs {
				t.Errorf("Expected the installer to run: %v, got %v", tt.runs, err)
			}

			// Nothing is downloaded if Docker is there
			writeScript(t, filepath.Join(bin, "docker"), "")
			writeScript(t, filepath.Join(bin, "curl"), "exit 22")
			if err := run(); err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
		})
	}
}

// installTest is an instance in which the install script for the Actions runner runs,
// with commands that stand in for those that need the network.
type installTest struct {
	// Directories that take the place of /home/runner, which does not exist unless a
	// test creates it, and of /root
	home, root string
	download   string // Has the files of the downloaded runner
	bin        string // The only directory in PATH
	env        []string
	script     string // installScript unless a test changes it
	unchecked  bool   // Whether the last run printed uncheckedLine
}

func newInstallTest(t *testing.T) *installTest {
	t.Helper()
	dir := t.TempDir()
	it := &installTest{script: installScript, home: filepath.Join(dir, "home"), root: filepath.Join(dir, "root"), download: filepath.Join(dir, "download"), bin: filepath.Join(dir, "bin")}
	for _, d := range []string{it.root, it.bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"bash", "cp", "mkdir", "rm", "touch"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(it.bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	it.command(t, "uname", "echo x86_64")
	it.command(t, "curl", `echo "$PWD $*" >>"`+dir+`/downloads"`)
	it.command(t, "tar", `cp -R "`+it.download+`/." .`)
	writeRunner(t, it.download, "echo 9.9.9; echo a warning >&2")
	return it
}

func (it *installTest) command(t *testing.T, name, script string) {
	t.Helper()
	writeScript(t, filepath.Join(it.bin, name), script)
}

// writeRunner writes a complete runner to dir, whose listener runs a script.
func writeRunner(t *testing.T, dir, listener string) {
	t.Helper()
	writeScript(t, filepath.Join(dir, "bin/Runner.Listener"), listener)
	writeScript(t, filepath.Join(dir, "bin/installdependencies.sh"), "touch dependencies")
	writeScript(t, filepath.Join(dir, "externals/node24/bin/node"), "")
	writeScript(t, filepath.Join(dir, "bin/Runner.Worker"), "")
	writeScript(t, filepath.Join(dir, "run.sh"), "")
	writeScript(t, filepath.Join(dir, "run-helper.sh.template"), "")
}

// run runs the script. It returns the downloads, each with the directory in which it
// ran, and what the script printed to stdout, without uncheckedLine, and stderr.
func (it *installTest) run(t *testing.T, args ...string) (downloads []string, stdout, stderr string, err error) {
	t.Helper()
	script := strings.NewReplacer("/home/runner", it.home, "/root", it.root).Replace(it.script)
	cmd := exec.Command("bash", append([]string{"-c", script, "install", "9.9.9"}, args...)...)
	cmd.Env = append([]string{"PATH=" + it.bin}, it.env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	stdout = strings.Replace(out.String(), uncheckedLine+"\n", "", 1)
	it.unchecked = stdout != out.String()
	recorded, readErr := os.ReadFile(filepath.Join(filepath.Dir(it.bin), "downloads"))
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		t.Fatal(readErr)
	}
	return strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")[:strings.Count(string(recorded), "\n")], stdout, errOut.String(), err
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// The end of the script, after a download.
func TestInstallScript(t *testing.T) {
	const (
		works  = "echo 9.9.9; echo a warning >&2"
		broken = "echo no ICU package >&2; exit 134"
		// What is printed for a runner that does not start
		message = "the Actions runner does not start in this image: no ICU package\n"
		// What is printed if the packages of a base cannot be installed
		missing = "could not install the packages that the Actions runner needs: packages\n"
	)
	tests := []struct {
		name     string
		unpacked string
		depsExit int
		args     []string
		fails    bool
		stderr   string
	}{
		{"new", works, 0, nil, false, ""},
		{"new base", works, 0, []string{"strict"}, false, ""},
		{"dependencies fail", works, 1, nil, false, ""},
		{"dependencies of a base fail", works, 1, []string{"strict"}, true, missing},
		{"does not start", broken, 0, nil, true, message},
		{"dependencies fail and does not start", broken, 1, nil, true, message},
		{"runner of a base does not start", broken, 0, []string{"strict"}, true, message},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it := newInstallTest(t)
			writeRunner(t, it.download, tt.unpacked)
			writeScript(t, filepath.Join(it.download, "bin/installdependencies.sh"), fmt.Sprintf("echo packages >&2; exit %d", tt.depsExit))
			downloads, stdout, stderr, err := it.run(t, tt.args...)
			if len(downloads) != 1 || (err != nil) != tt.fails {
				t.Errorf("Expected a download and fails=%v, got %v and %v", tt.fails, downloads, err)
			}
			// Only the reason is on stderr, since the error has all of that
			wantOut := "packages\n"
			if tt.stderr == missing {
				wantOut = ""
			}
			if stdout != wantOut || stderr != tt.stderr {
				t.Errorf("Expected %q and %q on stderr, got %q and %q", wantOut, tt.stderr, stdout, stderr)
			}
		})
	}
}

// An image can have a runner. It is used if it is the one that arvm would install.
func TestInstallScript_RunnerInImage(t *testing.T) {
	const (
		installed  = "Actions runner 9.9.9 is already installed\n"
		incomplete = "Replacing an incomplete Actions runner with 9.9.9\n"
		broken     = "Replacing an Actions runner that does not start with 9.9.9\n"
		// Prints its log around the version, as the runner does
		logs = `[ "$ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT" != 1 ] || echo before
echo 9.9.9
[ "$ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT" != 1 ] || echo after`
	)
	remove := func(name string) func(*testing.T, *installTest, string) {
		return func(t *testing.T, _ *installTest, dir string) {
			t.Helper()
			if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	notExecutable := func(name string) func(*testing.T, *installTest, string) {
		return func(t *testing.T, _ *installTest, dir string) {
			t.Helper()
			if err := os.Chmod(filepath.Join(dir, name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name     string
		listener string
		// change changes the instance, whose runner is in dir
		change   func(t *testing.T, it *installTest, dir string)
		args     []string
		download bool
		stdout   string
	}{
		{"wanted version", "echo 9.9.9", nil, nil, false, installed},
		{"wanted version for a base", "echo 9.9.9", nil, []string{"strict"}, false, installed},
		{"older", "echo 9.9.8", nil, nil, true, "Replacing Actions runner 9.9.8 with 9.9.9\n"},
		{"newer", "echo 9.10.0", nil, nil, true, "Replacing Actions runner 9.10.0 with 9.9.9\n"},
		{"log on stdout", logs, func(_ *testing.T, it *installTest, _ string) {
			it.env = append(it.env, "ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1")
		}, nil, false, installed},
		{"no run.sh", "echo 9.9.9", remove("run.sh"), nil, true, incomplete},
		{"run.sh not executable", "echo 9.9.9", notExecutable("run.sh"), nil, true, incomplete},
		{"no template of the helper", "echo 9.9.9", remove("run-helper.sh.template"), nil, true, incomplete},
		{"no worker", "echo 9.9.9", remove("bin/Runner.Worker"), nil, true, incomplete},
		{"worker not executable", "echo 9.9.9", notExecutable("bin/Runner.Worker"), nil, true, incomplete},
		{"no file in externals", "echo 9.9.9", remove("externals/node24/bin/node"), nil, true, incomplete},
		{"no externals", "echo 9.9.9", remove("externals"), nil, true, incomplete},
		{"library missing", "echo no ICU package >&2; exit 134", nil, nil, true, broken},
		{"killed by a signal", "kill -ABRT $$", nil, nil, true, broken},
		{"no curl and tar", "echo 9.9.9", func(t *testing.T, it *installTest, _ string) {
			remove("curl")(t, it, it.bin)
			remove("tar")(t, it, it.bin)
		}, nil, false, installed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it := newInstallTest(t)
			dir := filepath.Join(it.home, "actions-runner")
			writeRunner(t, dir, tt.listener)
			if tt.change != nil {
				tt.change(t, it, dir)
			}
			downloads, stdout, stderr, err := it.run(t, tt.args...)
			if err != nil || stderr != "" {
				t.Errorf("Unexpected error %v, %q", err, stderr)
			}
			if stdout != tt.stdout {
				t.Errorf("Expected %q, got %q", tt.stdout, stdout)
			}
			if (len(downloads) == 1) != tt.download || exists(t, filepath.Join(dir, "dependencies")) != tt.download {
				t.Errorf("Expected a download and its packages: %v, got %v", tt.download, downloads)
			}
			for _, name := range []string{"run.sh", "run-helper.sh.template", "bin/Runner.Worker", "externals/node24/bin/node"} {
				if !exists(t, filepath.Join(dir, name)) {
					t.Errorf("Expected a complete runner, but %s is missing", name)
				}
			}
		})
	}
}

func TestInstallScript_Location(t *testing.T) {
	it := newInstallTest(t)
	writeRunner(t, filepath.Join(it.root, "actions-runner"), "echo 9.9.9")
	if downloads, _, _, err := it.run(t); err != nil || len(downloads) != 0 {
		t.Errorf("Expected the runner in /root to be used, got %v, %v", downloads, err)
	}

	// It is not used if jobs run in /home/runner, also if that has a runner itself
	writeRunner(t, it.home, "echo 9.9.9")
	downloads, stdout, _, err := it.run(t)
	if err != nil || stdout != "" {
		t.Errorf("Expected no output, got %q, %v", stdout, err)
	}
	want := filepath.Join(it.home, "actions-runner") + " "
	if len(downloads) != 1 || !strings.HasPrefix(downloads[0], want) {
		t.Errorf("Expected a download in %s, got %v", want, downloads)
	}
}

// The kernel cannot run a file for another architecture. It must not run as a script.
func TestInstallScript_OtherArchitecture(t *testing.T) {
	it := newInstallTest(t)
	it.command(t, "uname", "echo aarch64")
	dir := filepath.Join(it.home, "actions-runner")
	writeRunner(t, dir, "")
	marker := filepath.Join(it.root, "marker")
	header := make([]byte, 64)
	copy(header, "\x7fELF\x02\x01\x01")
	header[16], header[18], header[19], header[20] = 2, 0xfe, 0xfe, 1 // An executable for an unknown machine
	if err := os.WriteFile(filepath.Join(dir, "bin/Runner.Listener"), append(header, "\ntouch "+marker+"\n"...), 0o755); err != nil {
		t.Fatal(err)
	}

	downloads, stdout, stderr, err := it.run(t)
	if err != nil || stderr != "" || stdout != "Replacing an Actions runner that does not start with 9.9.9\n" {
		t.Errorf("Unexpected result %q, %q, %v", stdout, stderr, err)
	}
	if len(downloads) != 1 || !strings.Contains(downloads[0], "/actions-runner-linux-arm64-9.9.9.tar.gz ") {
		t.Errorf("Expected a download for arm64, got %v", downloads)
	}
	if exists(t, marker) {
		t.Error("Expected the file not to run as a script")
	}
}

func TestInstallScript_Replace(t *testing.T) {
	it := newInstallTest(t)
	dir := filepath.Join(it.home, "actions-runner")
	writeRunner(t, dir, "echo 9.9.8")
	for _, name := range []string{"bin/old", "externals/old", "keep"} {
		writeScript(t, filepath.Join(dir, name), "")
	}
	check := func(old bool) {
		t.Helper()
		for name, want := range map[string]bool{"bin/old": old, "externals/old": old, "keep": true} {
			if got := exists(t, filepath.Join(dir, name)); got != want {
				t.Errorf("Expected %s to exist: %v, got %v", name, want, got)
			}
		}
	}

	curl, err := os.ReadFile(filepath.Join(it.bin, "curl"))
	if err != nil {
		t.Fatal(err)
	}
	it.command(t, "curl", "exit 22")
	if _, _, _, err := it.run(t); err == nil {
		t.Error("Expected an error without a download")
	}
	check(true)

	it.command(t, "curl", strings.TrimPrefix(string(curl), "#!/bin/sh\n"))
	if _, _, _, err := it.run(t); err != nil {
		t.Error(err)
	}
	check(false)
}

// The scripts change files in their directory, so they must not go on in another one.
func TestInstallScript_NoDirectory(t *testing.T) {
	for script, name := range map[string]string{installScript: "actions-runner", giteaInstallScript: "gitea-runner"} {
		for kind, prepare := range map[string]func(path string) error{
			"file":        func(path string) error { return os.WriteFile(path, nil, 0o600) },
			"broken link": func(path string) error { return os.Symlink("missing", path) },
		} {
			t.Run(name+" is a "+kind, func(t *testing.T) {
				it := newInstallTest(t)
				it.script = script
				for _, file := range []string{"bin/tool", "externals/file"} {
					writeScript(t, filepath.Join(it.root, file), "")
				}
				if err := prepare(filepath.Join(it.root, name)); err != nil {
					t.Fatal(err)
				}
				// The mkdir of some systems does not name the directory
				if real, err := exec.LookPath("mkdir"); err != nil {
					t.Fatal(err)
				} else if err := os.Remove(filepath.Join(it.bin, "mkdir")); err != nil {
					t.Fatal(err)
				} else {
					it.command(t, "mkdir", real+` "$@" 2>/dev/null || { echo Already exists >&2; exit 1; }`)
				}
				downloads, _, stderr, err := it.run(t)
				want := "could not create the directory " + filepath.Join(it.root, name) + ": Already exists\n"
				if err == nil || stderr != want || len(downloads) != 0 {
					t.Errorf("Expected %q and no download, got %v, %q, %v", want, err, stderr, downloads)
				}
				for _, file := range []string{"bin/tool", "externals/file"} {
					if !exists(t, filepath.Join(it.root, file)) {
						t.Errorf("Expected %s to stay", file)
					}
				}
			})
		}
	}
}

func TestBase_Hash(t *testing.T) {
	userData := filepath.Join(t.TempDir(), "user-data.yaml")
	writeUserData := func(content string) {
		t.Helper()
		if err := os.WriteFile(userData, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash := func(settings map[string]string, version string, change func(spec *types.InstanceSpec)) string {
		t.Helper()
		b, err := orbstack.New(config.BackendConfig{Name: "b1", Settings: settings}, logging.New("error"))
		if err != nil {
			t.Fatal(err)
		}
		spec := types.InstanceSpec{Name: "r", Image: "ubuntu:24.04", UserData: userData}
		if change != nil {
			change(&spec)
		}
		h, err := (&bases{m: &Manager{runnerVersion: version}}).hash(b, baseSpec{InstanceSpec: spec})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	writeUserData("#cloud-config\n")
	original := hash(nil, "1.0.0", nil)
	if got := hash(nil, "1.0.0", func(s *types.InstanceSpec) { s.CPUs, s.MemoryMB, s.DiskGB, s.Name = 2, 4096, 10, "other" }); got != original {
		t.Error("Expected limits not to change the hash")
	}
	if got := hash(nil, "1.0.0", func(s *types.InstanceSpec) { s.Arch = "amd64" }); got != original {
		t.Error("Expected amd64 to be the default architecture")
	}

	hashes := map[string]string{
		"original":        original,
		"image":           hash(nil, "1.0.0", func(s *types.InstanceSpec) { s.Image = "ubuntu:22.04" }),
		"arch":            hash(nil, "1.0.0", func(s *types.InstanceSpec) { s.Arch = "arm64" }),
		"isolated":        hash(map[string]string{"isolated": "false"}, "1.0.0", nil),
		"isolate_network": hash(map[string]string{"isolate_network": "false"}, "1.0.0", nil),
		"nested":          hash(nil, "1.0.0", func(s *types.InstanceSpec) { s.Nested = true }),
		"no user data":    hash(nil, "1.0.0", func(s *types.InstanceSpec) { s.UserData = "" }),
		"runner version":  hash(nil, "1.0.1", nil),
	}
	writeUserData("#cloud-config\npackages: [git]\n")
	hashes["user data"] = hash(nil, "1.0.0", nil)

	seen := map[string]string{}
	for name, h := range hashes {
		if other, ok := seen[h]; ok {
			t.Errorf("Expected different hashes for %s and %s", name, other)
		}
		seen[h] = name
	}
}

func TestBase_FailedBuildIsDeleted(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%v", canceled), func(t *testing.T) {
			bt := newBaseTest(t, baseOptions{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bt.b.onBuild = func(ctx context.Context) (*types.ExecResult, error) {
				if canceled {
					cancel()
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return failInstall(ctx)
			}
			bt.start(ctx, "p1")
			bt.m.wg.Wait()

			build := "arvm.build." + bt.hash("p1") + ".202612251134"
			bt.want([]string{"delete"}, "delete "+build)
			if bt.b.has(build) {
				t.Error("Expected the machine to be deleted")
			}
			bt.wantCount("seal", 0)
		})
	}
}

func TestBase_OldBaseIsReplaced(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	old, renewed := bt.base(8*day), bt.base(0)
	bt.b.add(old)
	// The build only ends after the runner is ready
	release := make(chan struct{})
	bt.b.onBuild = func(context.Context) (*types.ExecResult, error) {
		<-release
		return &types.ExecResult{Stdout: "installed packages\n"}, nil
	}
	id := bt.start(context.Background(), "p1")
	bt.waitForState(id, StateIdle)
	close(release)
	bt.m.wg.Wait()

	bt.want([]string{"clone ", "delete"}, "clone "+old+" "+bt.m.Get(id).Name+" cpus=2 memory=4096 disk=10", "delete "+old)
	if bt.b.has(old) || !bt.b.has(renewed) {
		t.Error("Expected the old base to be replaced")
	}
	if got := bt.runnerLogs(id); got != "" {
		t.Errorf("Expected no output of the build in the runner's logs, got %q", got)
	}
	if !strings.Contains(bt.log.String(), "installed packages") {
		t.Error("Expected the output of the build in arvm's log")
	}
	bt.builds(1, 0, 0)
}

func TestBase_RebuildFails(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	old := bt.base(8 * day)
	bt.b.add(old)
	bt.b.onBuild = failInstall

	for _, step := range []struct {
		advance time.Duration
		builds  int
	}{{0, 1}, {59 * time.Minute, 1}, {2 * time.Minute, 2}} {
		bt.advance(step.advance)
		bt.wantState(bt.run("p1").ID, StateIdle, "")
		bt.wantCount("create", step.builds)
	}
	if !bt.b.has(old) {
		t.Error("Expected the old base to be kept")
	}
	if !strings.Contains(bt.log.String(), "Failed to build base") {
		t.Error("Expected the failure to be logged")
	}
	bt.builds(0, 2, 0)
}

func TestBase_ShortestAgeApplies(t *testing.T) {
	for _, tt := range []struct {
		name   string
		image  string
		builds int
	}{{"shared", "ubuntu:24.04", 1}, {"not shared", "ubuntu:22.04", 0}} {
		t.Run(tt.name, func(t *testing.T) {
			other := clonePool("p2", "b2")
			other.Instance.Image = tt.image
			bt := newBaseTest(t, baseOptions{
				pools:   []config.PoolConfig{clonePool("p1", "b1"), other},
				maxAges: map[string]time.Duration{"b1": 7 * day, "b2": day},
			})
			bt.b.add(bt.base(2 * day))
			bt.wantState(bt.run("p1").ID, StateIdle, "")
			bt.wantCount("create", tt.builds)
		})
	}
}

func TestBase_OtherHashIsNotUsed(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.add("arvm.base.000000000000.202612251133")
	bt.b.onBuild = failInstall
	bt.wantState(bt.run("p1").ID, StateFailed, "no space left")
	bt.wantCount("clone", 0)
}

func TestBase_BuildTimeLimits(t *testing.T) {
	tests := []struct {
		name string
		set  func(bt *baseTest)
		want string
	}{
		{"total", func(bt *baseTest) {
			bt.m.bases.limits.build = 20 * time.Millisecond
			bt.b.onBuild = func(ctx context.Context) (*types.ExecResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, "took longer than 20ms"},
		{"ready", func(bt *baseTest) {
			bt.m.bases.limits.ready = 20 * time.Millisecond
			bt.b.onReady = func(ctx context.Context, name string) error {
				<-ctx.Done()
				return ctx.Err()
			}
		}, "instance not ready"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testBase(t, baseOptions{}, func(t *testing.T, bt *baseTest) {
				tt.set(bt)
				start := time.Now()
				ids := []string{bt.start(context.Background(), "p1"), bt.start(context.Background(), "p1")}
				bt.m.wg.Wait()
				wantTook(t, start, 20*time.Millisecond)
				for _, id := range ids {
					bt.wantState(id, StateFailed, tt.want)
				}
				bt.wantCount("create", 1)
				bt.wantCount("delete arvm.build.", 1)
				bt.wantCount("seal", 0)
				bt.builds(0, 1, 0)
			})
		})
	}
}

func TestBase_CloneTimeLimit(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.m.bases.limits.clone = 20 * time.Millisecond
	old := bt.base(8 * day)
	bt.b.add(old)
	bt.b.onClone = func(ctx context.Context, base, name string) error {
		if base != old {
			return nil
		}
		bt.waitForWriter()
		<-ctx.Done()
		return ctx.Err()
	}

	bt.wantState(bt.run("p1").ID, StateFailed, "context deadline exceeded")
	bt.want([]string{"cloned", "delete arvm.base."}, "cloned "+old, "delete "+old)
	bt.m.bases.limits.clone = time.Minute
	bt.wantState(bt.run("p1").ID, StateIdle, "")
}

func TestBase_DeleteTimeLimit(t *testing.T) {
	testBase(t, baseOptions{}, func(t *testing.T, bt *baseTest) {
		bt.m.bases.limits.remove = 20 * time.Millisecond
		bt.b.add(bt.base(8 * day))
		bt.b.onDelete = func(ctx context.Context, name string) error {
			<-ctx.Done()
			return ctx.Err()
		}
		start := time.Now()
		bt.wantState(bt.run("p1").ID, StateIdle, "")
		wantTook(t, start, 20*time.Millisecond)
		if !strings.Contains(bt.log.String(), "Failed to delete base") {
			t.Error("Expected the error to be logged")
		}
		bt.wantState(bt.run("p1").ID, StateIdle, "")
	})
}

// removals are the ways in which a runner can be gone while it is provisioned.
var removals = map[string]func(s *store.Store, name string) error{
	"terminating": func(s *store.Store, name string) error {
		r, err := s.GetRunnerByName(name)
		if err != nil {
			return err
		}
		r.State = string(StateTerminating)
		return s.UpdateRunner(r)
	},
	"record deleted": func(s *store.Store, name string) error {
		r, err := s.GetRunnerByName(name)
		if err != nil {
			return err
		}
		return s.DeleteRunner(r.ID)
	},
}

func TestBase_RunnerDeletedDuringBuild(t *testing.T) {
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			bt := newBaseTest(t, baseOptions{})
			release := make(chan struct{})
			bt.b.onBuild = func(context.Context) (*types.ExecResult, error) {
				<-release
				return &types.ExecResult{}, nil
			}
			id := bt.start(context.Background(), "p1")
			bt.waitFor("the build", func() bool { return len(bt.b.recorded("install")) == 1 })
			if err := remove(bt.s, bt.m.Get(id).Name); err != nil {
				t.Fatal(err)
			}
			close(release)
			bt.m.wg.Wait()

			bt.wantCount("seal", 1)
			bt.wantCount("clone", 0)
			bt.wantCount("register", 0)
		})
	}
}

// Backends do not know an instance before it is created, so deleting it earlier
// seems to work.
func TestRunnerDeletedWhileCreated(t *testing.T) {
	for _, cloning := range []bool{true, false} {
		for _, fails := range []bool{true, false} {
			t.Run(fmt.Sprintf("cloning=%v fails=%v", cloning, fails), func(t *testing.T) {
				opts := baseOptions{}
				if !cloning {
					opts.maxAges = map[string]time.Duration{}
				}
				bt := newBaseTest(t, opts)
				bt.b.add(bt.base(0))
				var name string
				var d *deletion
				hook := func(runner string) error {
					name = runner
					r, err := bt.s.GetRunnerByName(name)
					if err != nil {
						return err
					}
					if d, err = bt.m.startDelete(r.ID); err != nil {
						t.Error(err)
						return err
					}
					time.Sleep(20 * time.Millisecond)
					bt.wantState(r.ID, StateTerminating, "")
					bt.wantCount("delete", 0)
					if active, err := bt.m.poolMgr.ActiveRunners("p1"); err != nil || active != 1 {
						t.Errorf("Expected the runner to count, got %d, %v", active, err)
					}
					if fails {
						// The machine can exist even so
						bt.b.add(name)
						return errTest
					}
					return nil
				}
				bt.b.onClone = func(_ context.Context, _, name string) error { return hook(name) }
				bt.b.onCreate = func(_ context.Context, name string) error { return hook(name) }
				if r := bt.run("p1"); r != nil {
					t.Errorf("Expected the record to be deleted, got %+v", r)
				}
				if d == nil || d.err != nil {
					t.Errorf("Expected the deletion to succeed, got %+v", d)
				}

				bt.want([]string{"delete"}, "delete "+name)
				if bt.b.has(name) {
					t.Error("Expected the machine to be deleted")
				}
				bt.wantCount("install", 0)
				bt.wantCount("register", 0)
			})
		}
	}
}

func TestBase_StartupCleanup(t *testing.T) {
	other := clonePool("p2", "b2")
	other.Instance.Image = "ubuntu:22.04"
	plain := clonePool("p3", "b3")
	plain.Instance.Image = "debian:12"
	newTest := func(t *testing.T) (bt *baseTest, keep, remove []string) {
		bt = newBaseTest(t, baseOptions{
			pools:   []config.PoolConfig{clonePool("p1", "b1"), other, plain},
			maxAges: map[string]time.Duration{"b1": 7 * day, "b2": day},
		})
		keep = []string{bt.base(day), "arvm.base." + bt.hash("p2") + ".202612240000", "arvm.base.mine", "unrelated"}
		remove = []string{
			"arvm.build." + bt.hash("p1") + ".202612251100",
			bt.base(2 * day),
			"arvm.base.000000000000.202612251133",
			"arvm.base." + bt.hash("p3") + ".202612251133", // Its backend does not clone
		}
		bt.b.add(append(slices.Clone(keep), remove...)...)
		return bt, keep, remove
	}

	t.Run("deletes what is not needed", func(t *testing.T) {
		bt, keep, remove := newTest(t)
		if err := bt.m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer bt.m.Stop()
		for _, name := range keep {
			if !bt.b.has(name) {
				t.Errorf("Expected %s to be kept", name)
			}
		}
		for _, name := range remove {
			if bt.b.has(name) {
				t.Errorf("Expected %s to be deleted", name)
			}
		}
		bt.wantCount("delete", len(remove))
	})

	t.Run("listing fails", func(t *testing.T) {
		bt, _, _ := newTest(t)
		bt.b.onList = func(context.Context) error { return errTest }
		if err := bt.m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer bt.m.Stop()
		if !strings.Contains(bt.log.String(), "Failed to list bases") {
			t.Error("Expected the error to be logged")
		}
	})

	t.Run("deleting fails", func(t *testing.T) {
		bt, _, remove := newTest(t)
		bt.b.onDelete = func(context.Context, string) error { return errTest }
		if err := bt.m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer bt.m.Stop()
		if !strings.Contains(bt.log.String(), "Failed to delete base") {
			t.Error("Expected the error to be logged")
		}
		bt.wantCount("delete", len(remove))
	})

	t.Run("cloning disabled", func(t *testing.T) {
		bt := newBaseTest(t, baseOptions{maxAges: map[string]time.Duration{}})
		bt.b.add("arvm.build.000000000000.202612251100")
		if err := bt.m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		bt.m.Stop()
		bt.wantCount("list", 0)
		bt.wantCount("delete", 0)
	})
}

// A rebuild can complete while a runner is between choosing the old base and
// cloning it. The fake fails to clone a base that is gone.
func TestBase_NotDeletedWhileCloned(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	old := bt.base(8 * day)
	bt.b.add(old)
	bt.b.onClone = func(context.Context, string, string) error {
		bt.waitFor("the new base", func() bool { return bt.b.has(bt.base(0)) })
		bt.waitForWriter()
		return nil
	}
	bt.wantState(bt.run("p1").ID, StateIdle, "")
	bt.want([]string{"cloned", "delete"}, "cloned "+old, "delete "+old)
}

func TestBase_DeletionWaitsForClone(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	base := bt.base(0)
	bt.b.add(base)
	cloning := make(chan struct{})
	bt.b.onClone = func(context.Context, string, string) error {
		close(cloning)
		bt.waitForWriter()
		return nil
	}
	id := bt.start(context.Background(), "p1")
	<-cloning
	b, _ := bt.b.Get("b1")
	bt.m.bases.remove(context.Background(), b, base)
	bt.m.wg.Wait()
	bt.wantState(id, StateIdle, "")
	bt.want([]string{"cloned", "delete"}, "cloned "+base, "delete "+base)
}

func TestBase_StopWaitsForBuild(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bt.b.add(bt.base(8 * day))
	bt.b.onBuild = func(ctx context.Context) (*types.ExecResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	bt.b.onDelete = func(context.Context, string) error {
		<-bt.m.stopCh // Stop has been called
		return nil
	}

	if err := bt.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	id := bt.start(ctx, "p1")
	bt.waitForState(id, StateIdle)
	cancel()
	bt.m.Stop()

	build := "arvm.build." + bt.hash("p1") + ".202612251134"
	if bt.b.has(build) {
		t.Error("Expected the machine to be deleted before Stop returned")
	}
	bt.want([]string{"delete"}, "delete "+build)
	bt.wantCount("seal", 0)
	bt.builds(0, 0, 1)
}

func TestBase_BuildResults(t *testing.T) {
	// A killed command only reports its signal
	killed := func(ctx context.Context, name string) error {
		<-ctx.Done()
		return errors.New("signal: killed")
	}

	bt := newBaseTest(t, baseOptions{})
	bt.builds(0, 0, 0)
	bt.run("p1")
	bt.builds(1, 0, 0)

	bt = newBaseTest(t, baseOptions{})
	bt.b.onCreate = killed
	bt.m.bases.limits.build = 20 * time.Millisecond
	bt.run("p1")
	bt.builds(0, 1, 0)

	bt = newBaseTest(t, baseOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bt.b.onCreate = func(ctx context.Context, name string) error {
		cancel()
		return killed(ctx, name)
	}
	bt.start(ctx, "p1")
	bt.m.wg.Wait()
	bt.builds(0, 0, 1)
}

func TestBase_DurationIncludesBuild(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.onCreate = func(context.Context, string) error {
		time.Sleep(200 * time.Millisecond)
		return nil
	}
	bt.run("p1")
	got := metricstest.Gather(t, bt.m.metrics)[`arvm_runner_provisioning_duration_seconds_sum{backend="b1",pool="p1"}`]
	if got < 0.2 {
		t.Errorf("Expected at least 200 ms, got %v seconds", got)
	}
}

func TestBase_NoCounterWithoutCloning(t *testing.T) {
	bt := newBaseTest(t, baseOptions{maxAges: map[string]time.Duration{}})
	bt.run("p1")
	metricstest.Gather(t, bt.m.metrics).Check(t, "arvm_base", metricstest.Series{})
	bt.wantCount("list", 0)
	bt.wantCount("create arvm-p1-", 1)
}

// A runner that waits for a build has no machine yet, so deleting it must not
// ask the backend to delete one.
func TestBase_DeleteWhileWaiting(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	release := make(chan struct{})
	bt.b.onBuild = func(context.Context) (*types.ExecResult, error) {
		<-release
		return &types.ExecResult{}, nil
	}
	starter := bt.start(context.Background(), "p1")
	bt.waitFor("the build", func() bool { return len(bt.b.recorded("install")) == 1 })
	waiter := bt.start(context.Background(), "p1")
	bt.waitForLog(waiter, "Waiting for base")

	for _, id := range []string{starter, waiter} {
		if err := bt.m.Delete(context.Background(), id); err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if r := bt.m.Get(id); r != nil {
			t.Errorf("Expected the record to be deleted, got %+v", r)
		}
	}
	if active, err := bt.m.poolMgr.ActiveRunners("p1"); err != nil || active != 0 {
		t.Errorf("Expected no active runners, got %d and %v", active, err)
	}
	close(release)
	bt.m.wg.Wait()

	// The build still completes, for the next runner
	bt.wantCount("seal", 1)
	bt.wantCount("clone", 0)
	bt.wantCount("delete", 0)
	bt.wantCount("register", 0)
}

// The ID of the server goes to the backend, but does not make another base necessary.
func TestServerIDInSpec(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaa"
	server := func(bt *baseTest, name string) string {
		bt.b.mu.Lock()
		defer bt.b.mu.Unlock()
		return bt.b.machines[name].Server
	}

	bt := newBaseTest(t, baseOptions{serverID: id})
	// The hash is that of a server without an ID
	base := newBaseTest(t, baseOptions{}).base(0)
	bt.b.add(base)
	if r := bt.run("p1"); server(bt, r.Name) != id {
		t.Errorf("Expected a clone for %s, got %q", id, server(bt, r.Name))
	}
	bt.wantCount("clone ", 1)
	bt.wantCount("create ", 0)

	bt = newBaseTest(t, baseOptions{serverID: id, maxAges: map[string]time.Duration{}})
	if r := bt.run("p1"); server(bt, r.Name) != id {
		t.Errorf("Expected an instance for %s, got %q", id, server(bt, r.Name))
	}
}

func TestBase_RestartWhileCloning(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.add(bt.base(0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var name string
	bt.b.onClone = func(ctx context.Context, _, runner string) error {
		// The machine exists by the time that arvm stops
		name = runner
		bt.b.add(name)
		cancel()
		return ctx.Err()
	}
	id := bt.start(ctx, "p1")
	bt.m.wg.Wait()
	if !bt.b.has(name) {
		t.Fatal("Expected the machine to be left behind")
	}

	// arvm can also be killed before it marks the runner as failed
	r, err := bt.s.GetRunner(id)
	if err != nil {
		t.Fatal(err)
	}
	r.State = string(StateProvisioning)
	if err := bt.s.UpdateRunner(r); err != nil {
		t.Fatal(err)
	}
	restarted := NewManager(bt.s, bt.b, Providers{GitHub: bt.m.ghClient}, bt.m.poolMgr, Options{RunnerVersion: "9.9.9", BaseMaxAges: bt.m.bases.maxAges}, bt.m.log)
	if err := restarted.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted.Stop()
	if bt.b.has(name) || bt.m.Get(id) != nil {
		t.Error("Expected the runner and its machine to be deleted")
	}
	if !bt.b.has(bt.base(0)) {
		t.Error("Expected the base to be kept")
	}
}

// The backend reads the user data after its hash was computed.
func TestBase_UserDataChangesDuringBuild(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	file := filepath.Join(t.TempDir(), "user-data.yaml")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	bt.b.keyFile = file
	changed := false
	bt.b.onCreate = func(context.Context, string) error {
		if changed {
			return nil
		}
		changed = true
		return os.WriteFile(file, []byte("new"), 0o600)
	}
	bt.wantState(bt.run("p1").ID, StateFailed, "the user data or the setup script changed while the base was built")
	bt.wantCount("seal", 0)
	bt.wantCount("clone", 0)
	bt.wantCount("delete arvm.build.", 1)

	// The next runner needs a base with the new contents
	bt.wantState(bt.run("p1").ID, StateIdle, "")
	bt.wantCount("seal", 1)
}

func TestBase_OneRebuildAtATime(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.add(bt.base(8 * day))
	release := make(chan struct{})
	bt.b.onBuild = func(context.Context) (*types.ExecResult, error) {
		<-release
		return &types.ExecResult{}, nil
	}
	for range 2 {
		bt.waitForState(bt.start(context.Background(), "p1"), StateIdle)
	}
	close(release)
	bt.m.wg.Wait()
	bt.wantCount("create", 1)
	bt.wantCount("clone ", 2)
}

func TestBase_CleanupKeepsBasesOfUnknownHash(t *testing.T) {
	broken := clonePool("p2", "b1")
	broken.Instance.Image = failingImage
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{clonePool("p1", "b1"), broken}})
	const unknown, older = "arvm.base.000000000000.202612251133", "arvm.base.000000000000.202612251132"
	const build = "arvm.build.000000000000.202612251133"
	bt.b.add(unknown, older, build, bt.base(0))
	bt.m.bases.cleanup(context.Background())

	if !bt.b.has(unknown) || !bt.b.has(bt.base(0)) {
		t.Error("Expected a base that may be in use to be kept")
	}
	if bt.b.has(older) || bt.b.has(build) {
		t.Error("Expected the older base and the unfinished build to be deleted")
	}
	if !strings.Contains(bt.log.String(), "Failed to find out which base a pool uses") {
		t.Error("Expected the error to be logged")
	}
}

func TestBase_BuildTimeIsUTC(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.mu.Lock()
	bt.clock = bt.clock.In(time.FixedZone("test", -5*60*60))
	bt.mu.Unlock()
	bt.run("p1")
	if name := "arvm.base." + bt.hash("p1") + ".202612251134"; !bt.b.has(name) {
		t.Errorf("Expected %s, got %q", name, bt.b.recorded("seal"))
	}
}

func TestBase_OtherTimeLimits(t *testing.T) {
	t.Run("listing at startup", func(t *testing.T) {
		testBase(t, baseOptions{}, func(t *testing.T, bt *baseTest) {
			bt.m.bases.limits.remove = 20 * time.Millisecond
			bt.b.onList = bt.hang
			start := time.Now()
			if err := bt.m.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			bt.m.Stop()
			wantTook(t, start, 20*time.Millisecond)
			bt.wantCount("list", 1)
		})
	})
	t.Run("listing before cloning", func(t *testing.T) {
		testBase(t, baseOptions{}, func(t *testing.T, bt *baseTest) {
			bt.m.bases.limits.clone = 20 * time.Millisecond
			bt.b.onList = bt.hang
			start := time.Now()
			bt.wantState(bt.run("p1").ID, StateFailed, "failed to list bases: context deadline exceeded")
			wantTook(t, start, 20*time.Millisecond)
		})
	})
	t.Run("listing after a build", func(t *testing.T) {
		testBase(t, baseOptions{}, func(t *testing.T, bt *baseTest) {
			bt.m.bases.limits.remove = 20 * time.Millisecond
			bt.b.add(bt.base(8 * day))
			bt.b.onList = func(ctx context.Context) error {
				if bt.b.has(bt.base(0)) {
					return bt.hang(ctx)
				}
				return nil
			}
			start := time.Now()
			bt.wantState(bt.run("p1").ID, StateIdle, "")
			wantTook(t, start, 20*time.Millisecond)
			bt.wantCount("list", 2)
		})
	})
	t.Run("deleting a failed build", func(t *testing.T) {
		testBase(t, baseOptions{}, func(t *testing.T, bt *baseTest) {
			if bt.m.deleteTimeout != 30*time.Second {
				t.Errorf("Expected 30 seconds, got %s", bt.m.deleteTimeout)
			}
			bt.m.deleteTimeout = 20 * time.Millisecond
			bt.b.onBuild = failInstall
			bt.b.onDelete = func(ctx context.Context, name string) error { return bt.hang(ctx) }
			start := time.Now()
			bt.wantState(bt.run("p1").ID, StateFailed, "no space left")
			wantTook(t, start, 20*time.Millisecond)
			if !strings.Contains(bt.log.String(), "Failed to delete the machine of a failed build") {
				t.Error("Expected the error to be logged")
			}
		})
	})
}

// Deleting a runner marks it as terminating before it deletes its record.
// Provisioning that starts in between must not undo that.
func TestRunnerDeletedBeforeProvisioning(t *testing.T) {
	for _, cloning := range []bool{true, false} {
		t.Run(fmt.Sprintf("cloning=%v", cloning), func(t *testing.T) {
			opts := baseOptions{concurrency: 1}
			if !cloning {
				opts.maxAges = map[string]time.Duration{}
			}
			bt := newBaseTest(t, opts)
			bt.b.add(bt.base(0))

			// Keep the runner waiting for a slot until it is terminating
			bt.m.provisionSem <- struct{}{}
			id := bt.start(context.Background(), "p1")
			if err := removals["terminating"](bt.s, bt.m.Get(id).Name); err != nil {
				t.Fatal(err)
			}
			<-bt.m.provisionSem
			bt.m.wg.Wait()

			bt.wantState(id, StateTerminating, "")
			bt.want([]string{"create", "clone", "register"})
		})
	}
}

func TestBase_RunnerDeletedWhileChoosing(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	bt.b.add(bt.base(0))
	bt.b.onList = func(context.Context) error {
		runners, err := bt.s.ListRunners("", "")
		if err != nil {
			return err
		}
		return removals["terminating"](bt.s, runners[0].Name)
	}
	bt.wantState(bt.run("p1").ID, StateTerminating, "")
	bt.wantCount("list", 1)
	bt.want([]string{"clone", "delete", "register"})
}

func TestBase_RebuildKeepsOtherBases(t *testing.T) {
	bt := newBaseTest(t, baseOptions{})
	const other = "arvm.base.000000000000.202612250000"
	old := bt.base(8 * day)
	bt.b.add(old, other)
	bt.wantState(bt.run("p1").ID, StateIdle, "")
	bt.want([]string{"delete"}, "delete "+old)
	if !bt.b.has(other) || !bt.b.has(bt.base(0)) {
		t.Error("Expected the new base and that of another pool to be kept")
	}
}

func TestBase_Providers(t *testing.T) {
	onGitea := clonePool("p2", "b1")
	onGitea.Provider = config.ProviderGitea
	newTest := func(t *testing.T) *baseTest {
		bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{clonePool("p1", "b1"), onGitea}})
		bt.m.giteaRunnerVersion = bt.m.runnerVersion
		return bt
	}

	t.Run("hash", func(t *testing.T) {
		bt := newTest(t)
		hub, tea := bt.hash("p1"), bt.hash("p2")
		if hub == tea {
			t.Error("Expected different bases although the versions are the same")
		}
		bt.m.giteaRunnerVersion = "6.6.7"
		if bt.hash("p1") != hub || bt.hash("p2") == tea {
			t.Error("Expected the version of gitea-runner to only change its own bases")
		}
		// GitHub's bases do not have the provider in their hash
		b, _ := bt.b.Get("b1")
		key, err := b.(types.Cloner).BaseKey(instanceSpec("", clonePool("p1", "b1")))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal([]any{key, false, "9.9.9", map[string]string{"user": "runner"}})
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:])[:12] != hub {
			t.Error("Expected the hash of GitHub's bases not to change")
		}
	})
	t.Run("startup", func(t *testing.T) {
		bt := newTest(t)
		names := []string{"arvm.base." + bt.hash("p1") + ".202612250000", "arvm.base." + bt.hash("p2") + ".202612250000"}
		bt.b.add(names...)
		if err := bt.m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer bt.m.Stop()
		for _, name := range names {
			if !bt.b.has(name) {
				t.Errorf("Expected %s to be kept", name)
			}
		}
	})
	t.Run("first Gitea runner", func(t *testing.T) {
		bt := newTest(t)
		if r := bt.run("p2"); r.State != StateIdle {
			t.Errorf("Unexpected runner: %+v", r)
		}
		calls := bt.b.recorded("clone ", "register")
		if len(calls) != 2 || !strings.HasPrefix(calls[0], "clone") || !strings.HasPrefix(calls[1], "register") {
			t.Errorf("Expected one registration after cloning, got %q", calls)
		}
	})
}

// runGiteaInstall runs the script with commands that stand in for those of an
// instance. It returns what was downloaded and the version that is installed then.
func runGiteaInstall(t *testing.T, installed, checksum string, args ...string) (urls, version string, err error) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	runner := func(version string) string { return "#!/bin/sh\necho gitea-runner version v" + version + "\n" }
	if installed != "" {
		writeScript(t, filepath.Join(home, "gitea-runner/gitea-runner"), "echo gitea-runner version v"+installed)
	}
	build := filepath.Join(home, "build")
	if err := os.WriteFile(build, []byte(runner("6.6.6")), 0o600); err != nil {
		t.Fatal(err)
	}
	if checksum == "" {
		sum := sha256.Sum256([]byte(runner("6.6.6")))
		checksum = hex.EncodeToString(sum[:]) + "  gitea-runner-6.6.6-linux-amd64\n"
	}
	if err := os.WriteFile(build+".sha256", []byte(checksum), 0o600); err != nil {
		t.Fatal(err)
	}
	writeScript(t, filepath.Join(bin, "uname"), "echo x86_64")
	writeScript(t, filepath.Join(bin, "curl"), `echo "$4" >>"`+home+`/urls"
[ "$5 $6" = "--proto =https" ] || exit 2
case "$4" in *.sha256) cp "`+build+`.sha256" "$3" ;; *) cp "`+build+`" "$3" ;; esac`)

	script := strings.ReplaceAll(giteaInstallScript, "/home/runner", home)
	cmd := exec.Command("bash", append([]string{"-c", script, "install"}, args...)...)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin:/sbin"}
	err = cmd.Run()
	if left, globErr := filepath.Glob(filepath.Join(home, "gitea-runner/download*")); globErr != nil || len(left) != 0 {
		t.Errorf("Expected no downloaded files, got %v, %v", left, globErr)
	}
	data, _ := os.ReadFile(filepath.Join(home, "urls"))
	output, _ := exec.Command(filepath.Join(home, "gitea-runner/gitea-runner"), "--version").Output()
	return string(data), strings.TrimPrefix(strings.TrimSpace(string(output)), "gitea-runner version v"), err
}

func TestGiteaInstallScript(t *testing.T) {
	const url = "https://dl.gitea.com/gitea-runner/6.6.6/gitea-runner-6.6.6-linux-amd64\n"
	const downloads = url + "https://dl.gitea.com/gitea-runner/6.6.6/gitea-runner-6.6.6-linux-amd64.sha256\n"
	sum := sha256.Sum256([]byte("#!/bin/sh\necho gitea-runner version v6.6.6\n"))
	for _, tt := range []struct {
		name, installed, checksum string
		urls, version             string
		fails                     bool
	}{
		{"new", "", "", downloads, "6.6.6", false},
		{"installed", "6.6.6", "", "", "6.6.6", false},
		{"other version installed", "6.6.5", "", downloads, "6.6.6", false},
		{"checksum without a newline", "", hex.EncodeToString(sum[:]), downloads, "6.6.6", false},
		{"wrong checksum", "", strings.Repeat("0", 64) + "  x\n", downloads, "", true},
		{"wrong checksum with other version", "6.6.5", strings.Repeat("0", 64) + "  x\n", downloads, "6.6.5", true},
		{"no checksum", "", "\n", downloads, "", true},
		{"error page", "", "<html>not found</html>\n", downloads, "", true},
	} {
		for _, args := range [][]string{{"6.6.6"}, {"6.6.6", "strict"}} {
			t.Run(fmt.Sprintf("%s, %d arguments", tt.name, len(args)), func(t *testing.T) {
				urls, version, err := runGiteaInstall(t, tt.installed, tt.checksum, args...)
				if urls != tt.urls || version != tt.version || (err != nil) != tt.fails {
					t.Errorf("Expected %q, version %q and fails=%v, got %q, %q and %v", tt.urls, tt.version, tt.fails, urls, version, err)
				}
			})
		}
	}
}

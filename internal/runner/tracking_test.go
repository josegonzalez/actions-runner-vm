package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const provisioningFailures = `arvm_runner_provisioning_failures_total{backend="test-backend",pool="test-pool"}`

// later moves the manager's clock. The store still uses the real time.
func later(m *Manager, d time.Duration) {
	m.now = func() time.Time { return time.Now().Add(d) }
}

// tracked is a manager with fakes that a test can block.
type tracked struct {
	*testing.T
	m   *Manager
	s   *store.Store
	b   *fakeBackend
	gh  *fakeGitHub
	log *syncBuffer
}

func newTracked(t *testing.T) *tracked {
	t.Helper()
	m, s, b, gh := setupLifecycle(t)
	log := &syncBuffer{}
	m.log = logging.NewWithOutput("debug", log)
	return &tracked{T: t, m: m, s: s, b: b, gh: gh, log: log}
}

// add stores a runner whose instance has its name. It has a GitHub ID if
// registered is set.
func (tt *tracked) add(name string, state State, registered bool, age time.Duration) {
	tt.Helper()
	addStored(tt.T, tt.s, name, state, age)
	query := "UPDATE runners SET instance_id = id WHERE id = ?"
	if registered {
		query = "UPDATE runners SET instance_id = id, github_runner_id = 42 WHERE id = ?"
	}
	if _, err := tt.s.DB().Exec(query, name); err != nil {
		tt.Fatal(err)
	}
}

// check does a round of checks and waits for the deletions that it starts.
func (tt *tracked) check() {
	tt.m.check(context.Background())
	tt.m.wg.Wait()
}

// startOnce starts the manager, and returns after its first round of checks.
func (tt *tracked) startOnce() {
	tt.Helper()
	if err := tt.m.Start(context.Background()); err != nil {
		tt.Fatal(err)
	}
	tt.m.Stop()
}

// restart replaces the manager by one that has nothing in memory.
func (tt *tracked) restart(gh GitHubClient) {
	tt.m = NewManager(tt.s, tt.b, Providers{GitHub: gh}, tt.m.poolMgr, Options{}, tt.m.log)
	tt.m.connectInterval = time.Millisecond
}

// want checks a runner's state, and whether it has an instance.
func (tt *tracked) want(id string, state State, instance bool) {
	tt.Helper()
	r := tt.m.Get(id)
	if r == nil || r.State != state || (r.InstanceID != "") != instance {
		tt.Errorf("Expected %s to be %s with instance=%v, got %+v", id, state, instance, r)
	}
}

func (tt *tracked) wantGone(id string) {
	tt.Helper()
	if r := tt.m.Get(id); r != nil {
		tt.Errorf("Expected %s to be gone, got %+v", id, r)
	}
}

func (tt *tracked) wantCalls(call string, want int) {
	tt.Helper()
	if got := tt.b.calls.count(call); got != want {
		tt.Errorf("Expected %d calls of %q, got %v", want, call, tt.b.calls.get())
	}
}

func (tt *tracked) wantFailures(want int) {
	tt.Helper()
	var events int
	if err := tt.s.DB().QueryRow("SELECT COUNT(*) FROM events WHERE event_type = 'runner_failed'").Scan(&events); err != nil {
		tt.Fatal(err)
	}
	counted := metricstest.Gather(tt.T, tt.m.metrics)[provisioningFailures]
	if events != want || int(counted) != want || tt.m.poolMgr.BackingOff("test-pool") != (want > 0) {
		tt.Errorf("Expected %d failures, got %d events, %v in the metrics and backing off=%v", want, events, counted, tt.m.poolMgr.BackingOff("test-pool"))
	}
}

func (tt *tracked) wantWarnings(id string, want int) {
	tt.Helper()
	if got := strings.Count(tt.log.String(), `"command":"arvmctl runner delete `+id+`"`); got != want {
		tt.Errorf("Expected %d warnings about %s, got %d in %s", want, id, got, tt.log.String())
	}
}

// start creates a runner without waiting for it.
func (tt *tracked) start() string {
	tt.Helper()
	id, err := tt.m.CreateRunner(context.Background(), "test-pool", fakeJIT)
	if err != nil {
		tt.Fatal(err)
	}
	return id
}

func (tt *tracked) jobStarted(id string) {
	if err := tt.m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: tt.m.Get(id).Name}); err != nil {
		tt.Error(err)
	}
}

// failStart makes the start script fail.
func (tt *tracked) failStart() {
	tt.b.results = map[string]*types.ExecResult{startScript: {ExitCode: 1, Stderr: "connection lost"}}
}

func (tt *tracked) answer(answer types.Removal, err error) {
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return answer, err }
}

var (
	errGitHub      = errors.New("status 500")
	errUnreachable = fmt.Errorf("%w: connection refused", types.ErrProviderUnavailable)
)

// answers are what GitHub can say about a runner whose setup failed, and what
// happens to the runner.
var answers = []struct {
	name     string
	answer   types.Removal
	err      error
	state    State
	instance bool
	failures int
}{
	{"removed", types.RemovalDone, nil, StateFailed, false, 1},
	{"has a job", types.RemovalHasJob, nil, StateIdle, true, 0},
	{"unknown", types.RemovalUnknown, nil, StateIdle, true, 0},
	{"error", "", errGitHub, StateFailed, true, 1},
}

func TestSetupFailsAfterRegistration(t *testing.T) {
	for _, a := range answers {
		t.Run(a.name, func(t *testing.T) {
			tt := newTracked(t)
			tt.failStart()
			tt.answer(a.answer, a.err)
			id := tt.start()
			tt.m.wg.Wait()
			tt.want(id, a.state, a.instance)
			tt.wantCalls("remove", 1)
			tt.wantFailures(a.failures)
			if a.err != nil {
				tt.wantWarnings(id, 1)
			}
		})
	}
}

func TestJobStartsWhileRemovalIsAsked(t *testing.T) {
	for _, a := range answers {
		if a.answer == types.RemovalDone {
			continue // GitHub never removes a runner with a job
		}
		t.Run(a.name, func(t *testing.T) {
			tt := newTracked(t)
			tt.failStart()
			var id string
			created := make(chan struct{})
			tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
				<-created
				tt.jobStarted(id)
				return a.answer, a.err
			}
			id = tt.start()
			close(created)
			tt.m.wg.Wait()
			tt.want(id, StateBusy, true)
			tt.wantCalls("delete", 0)
			tt.wantFailures(0)
		})
	}
}

func TestSetupFailsWithJob(t *testing.T) {
	tt := newTracked(t)
	tt.failStart()
	tt.b.onStart = func() {
		runners, _ := tt.s.ListRunners("", "")
		tt.jobStarted(runners[0].ID)
	}
	id := tt.start()
	tt.m.wg.Wait()
	tt.want(id, StateBusy, true)
	tt.wantCalls("remove", 0)
	tt.wantFailures(0)
}

func TestStopDuringSetup(t *testing.T) {
	tt := newTracked(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tt.failStart()
	tt.b.onStart = cancel
	id, err := tt.m.CreateRunner(ctx, "test-pool", fakeJIT)
	if err != nil {
		t.Fatal(err)
	}
	tt.m.wg.Wait()
	tt.want(id, StateRegistering, true)
	tt.wantCalls("remove", 0)
	tt.wantCalls("delete", 0)
	tt.wantFailures(0)
}

// If arvm stops while it asks, it must not take the canceled request for an
// answer.
func TestStopWhileRemovalIsAsked(t *testing.T) {
	tt := newTracked(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tt.failStart()
	tt.gh.onRemove = func(ctx context.Context, _ string) (types.Removal, error) {
		cancel()
		return "", ctx.Err()
	}
	id, err := tt.m.CreateRunner(ctx, "test-pool", fakeJIT)
	if err != nil {
		t.Fatal(err)
	}
	tt.m.wg.Wait()
	tt.want(id, StateRegistering, true)
	tt.wantFailures(0)
}

func TestStopBeforeRegistration(t *testing.T) {
	tt := newTracked(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	id, err := tt.m.CreateRunner(ctx, "test-pool", func(ctx context.Context, _ string) (*types.JITConfig, error) {
		cancel()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	tt.m.wg.Wait()
	tt.want(id, StateProvisioning, true)
	tt.wantFailures(0)

	// The next start deletes it
	tt.restart(tt.gh)
	tt.startOnce()
	tt.wantGone(id)
	tt.wantCalls("remove", 0)
}

func TestStart_InterruptedRunners(t *testing.T) {
	t.Run("has a job", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateRegistering, true, time.Minute)
		tt.answer(types.RemovalHasJob, nil)
		tt.startOnce()
		tt.want("r1", StateIdle, true)
		tt.wantCalls("delete", 0)
	})
	t.Run("unknown", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateRegistering, true, time.Minute)
		tt.startOnce()
		tt.want("r1", StateIdle, true)
	})
	t.Run("no job", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateRegistering, true, time.Minute)
		tt.answer(types.RemovalDone, nil)
		tt.startOnce()
		tt.wantGone("r1")
		if want := []string{"remove", "output", "delete"}; !slices.Equal(tt.b.calls.get(), want) {
			t.Errorf("Expected %v, got %v", want, tt.b.calls.get())
		}
		tt.wantFailures(0)
	})
	t.Run("not registered", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateProvisioning, false, time.Minute)
		tt.startOnce()
		tt.wantGone("r1")
		tt.wantCalls("delete", 1)
		tt.wantCalls("remove", 0)
	})
	t.Run("not registered and deleting fails", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateProvisioning, false, time.Minute)
		tt.b.onDelete = func(context.Context, string) error { return errTest }
		tt.startOnce()
		tt.want("r1", StateTerminating, true)
	})
}

func TestStart_GitHubDoesNotAnswer(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateRegistering, true, time.Minute)
	tt.add("r2", StateRegistering, true, time.Minute)
	tt.answer("", errUnreachable)
	tt.startOnce()
	tt.want("r1", StateRegistering, true)
	tt.want("r2", StateRegistering, true)
	tt.wantCalls("remove", 1) // The other runner waits for the next minute

	// A runner that is being set up is not asked about
	tt.add("new", StateRegistering, true, 0)
	var asked []string
	tt.gh.onRemove = func(_ context.Context, name string) (types.Removal, error) {
		asked = append(asked, name)
		return types.RemovalDone, nil
	}
	tt.check()
	tt.wantGone("r1")
	tt.wantGone("r2")
	tt.want("new", StateRegistering, true)
	// It starts after the one that failed
	if !slices.Equal(asked, []string{"r2", "r1"}) {
		t.Errorf("Expected requests for r2 and r1, got %v", asked)
	}
}

func TestStart_JobOfInterruptedRunner(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateRegistering, true, time.Minute)
	tt.answer("", errGitHub)
	tt.startOnce()
	tt.jobStarted("r1")
	tt.check()
	tt.want("r1", StateBusy, true)
	tt.wantCalls("remove", 1)
}

// The setup of a runner fails while something else already asks GitHub about it.
func TestSetupFailsDuringRemoval(t *testing.T) {
	for _, a := range answers {
		if a.answer == types.RemovalUnknown {
			continue
		}
		t.Run(a.name, func(t *testing.T) {
			tt := newTracked(t)
			tt.failStart()
			asked, started, release := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
			tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
				asked <- struct{}{}
				<-release
				return a.answer, a.err
			}
			other := make(chan struct{})
			tt.b.onStart = func() {
				runners, _ := tt.s.ListRunners("", "")
				go func() {
					defer close(other)
					wanted := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
					_, _ = tt.m.removeUnlessBusy(context.Background(), runners[0].ID, false, wanted, func(r *store.Runner, answer types.Removal, err error) {
						if answer == types.RemovalDone {
							if _, err := tt.m.terminate(r, true); err != nil {
								t.Error(err)
							}
						}
					})
				}()
				<-asked
				close(started)
			}
			id := tt.start()
			<-started
			// The setup must not ask before the other request has ended
			time.Sleep(50 * time.Millisecond)
			tt.wantCalls("remove", 1)
			close(release)
			<-other
			tt.m.wg.Wait()

			if a.answer == types.RemovalDone {
				tt.wantGone(id)
				tt.wantCalls("remove", 1)
				tt.wantCalls("delete", 1)
				tt.wantFailures(0)
				return
			}
			tt.wantCalls("remove", 2)
			tt.want(id, a.state, a.instance)
			tt.wantFailures(a.failures)
		})
	}
}

func TestDeleteWaitsForRemoval(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateTerminating, true, 6*time.Minute)
	asked, release := make(chan struct{}), make(chan struct{})
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
		close(asked) // Panics if there is a second request
		<-release
		return types.RemovalDone, nil
	}
	first := make(chan struct{})
	go func() { defer close(first); tt.m.check(context.Background()) }()
	<-asked
	tt.m.check(context.Background())

	deleted := make(chan error, 1)
	go func() { deleted <- tt.m.Delete(context.Background(), "r1") }()
	waitFor(t, func() bool { return tt.b.instance.Deletes() == 1 })
	time.Sleep(50 * time.Millisecond)
	if tt.m.Get("r1") == nil {
		t.Error("Expected the record to stay until GitHub answers")
	}
	close(release)
	if err := <-deleted; err != nil {
		t.Error(err)
	}
	<-first
	tt.m.wg.Wait()
	tt.wantGone("r1")
	tt.wantCalls("remove", 1)
	tt.wantCalls("delete", 1)
}

func TestMarkStaysUntilAnswerIsApplied(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateRegistering, true, 0)
	marked := false
	always := func(*store.Runner) bool { return true }
	_, err := tt.m.removeUnlessBusy(context.Background(), "r1", false, always, func(*store.Runner, types.Removal, error) {
		marked = tt.m.removals["r1"] != nil
	})
	if err != nil || !marked {
		t.Errorf("Expected the runner to be marked, got %v, %v", marked, err)
	}
	if len(tt.m.removals) > 0 {
		t.Errorf("Expected no marks to be left, got %v", tt.m.removals)
	}
}

// A second removal must not start before the answer has changed the state.
func TestSecondRemovalBeforeAnswerIsApplied(t *testing.T) {
	tt := newTracked(t)
	tt.failStart()
	asked, release := make(chan struct{}, 2), make(chan struct{})
	tt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
		asked <- struct{}{}
		<-release
		if tt.b.calls.count("remove") > 1 {
			return types.RemovalUnknown, nil // It was removed by the first request
		}
		return types.RemovalDone, nil
	}
	id := tt.start()
	<-asked
	tt.m.mu.Lock()
	close(release)
	time.Sleep(20 * time.Millisecond) // The answer now waits for the mutex
	second := make(chan struct{})
	go func() {
		defer close(second)
		registering := func(r *store.Runner) bool { return r.State == string(StateRegistering) }
		_, _ = tt.m.removeUnlessBusy(context.Background(), id, true, registering, func(r *store.Runner, answer types.Removal, err error) {
			tt.m.keepIdle(r, answer)
		})
	}()
	time.Sleep(20 * time.Millisecond)
	tt.m.mu.Unlock()
	<-second
	tt.m.wg.Wait()
	tt.wantCalls("remove", 1)
	tt.want(id, StateFailed, false)
}

func TestNoProvider(t *testing.T) {
	t.Run("terminating", func(t *testing.T) {
		tt := newTracked(t)
		tt.restart(nil)
		tt.add("r1", StateTerminating, true, 6*time.Minute)
		tt.check()
		tt.wantGone("r1")
		tt.wantCalls("delete", 1)
	})
	t.Run("may have a job", func(t *testing.T) {
		tt := newTracked(t)
		tt.restart(nil)
		tt.add("failed", StateFailed, true, 6*time.Minute)
		tt.add("registering", StateRegistering, true, 6*time.Minute)
		tt.startOnce()
		later(tt.m, 6*time.Minute)
		tt.check()
		for _, want := range []int{1, 2} {
			tt.want("failed", StateFailed, true)
			tt.want("registering", StateRegistering, true)
			tt.wantWarnings("failed", want)
			tt.wantWarnings("registering", want)
			later(tt.m, 25*time.Hour)
			tt.check()
		}
		tt.wantCalls("delete", 0)
	})
	t.Run("gitea", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("failed", StateFailed, true, 6*time.Minute)
		tt.add("registering", StateRegistering, true, 6*time.Minute)
		if _, err := tt.s.DB().Exec("UPDATE runners SET provider = 'gitea'"); err != nil {
			t.Fatal(err)
		}
		tt.startOnce()
		tt.want("failed", StateFailed, false)
		tt.wantGone("registering")
		tt.wantCalls("remove", 0)
	})
	t.Run("busy", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateFailed, true, time.Minute)
		tt.jobStarted("r1")
		tt.restart(nil)
		tt.startOnce()
		later(tt.m, time.Hour)
		tt.check()
		tt.want("r1", StateBusy, true)
		if usage, err := tt.m.poolMgr.GetUsage("test-pool"); err != nil || usage.Serving != 1 || usage.Active != 1 {
			t.Errorf("Expected one runner for jobs, got %+v, %v", usage, err)
		}
	})
}

func TestErrorKeepsInstance(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateFailed, true, 6*24*time.Hour)
	tt.answer("", errGitHub)
	tt.check()
	later(tt.m, 6*time.Minute)
	tt.check()
	tt.wantCalls("remove", 2)
	tt.want("r1", StateFailed, true)
	tt.wantWarnings("r1", 1)
	later(tt.m, 25*time.Hour)
	tt.check()
	tt.want("r1", StateFailed, true)
	tt.wantWarnings("r1", 2)
	tt.wantCalls("delete", 0)

	if err := tt.m.Delete(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	tt.wantGone("r1")
	tt.wantCalls("delete", 1)
}

func TestJobStartsOnFailedRunner(t *testing.T) {
	tt := newTracked(t)
	tt.failStart()
	tt.answer("", errGitHub)
	id := tt.start()
	tt.m.wg.Wait()
	tt.jobStarted(id)
	tt.want(id, StateBusy, true)
	if r := tt.m.Get(id); r.ErrorMessage != "" || r.CurrentJobID != 5 {
		t.Errorf("Unexpected runner: %+v", r)
	}
	tt.wantFailures(1)

	tt = newTracked(t)
	addStored(t, tt.s, "deleted", StateFailed, 0)
	tt.jobStarted("deleted")
	tt.want("deleted", StateFailed, false)
}

// A late message must not bring back a runner whose instance is being deleted.
func TestJobStartsDuringDeletion(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateFailed, true, 6*time.Minute)
	tt.b.onDelete = func(context.Context, string) error { tt.jobStarted("r1"); return nil }
	tt.check()
	tt.want("r1", StateFailed, false)
}

func TestDeletionIsRetried(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateTerminating, false, 6*time.Minute)
	tt.b.onDelete = func(context.Context, string) error { return errTest }
	tt.check()
	tt.want("r1", StateTerminating, true)
	if active, err := tt.m.poolMgr.ActiveRunners("test-pool"); err != nil || active != 1 {
		t.Errorf("Expected the runner to count, got %d, %v", active, err)
	}

	later(tt.m, time.Minute)
	tt.check()
	tt.wantCalls("delete", 1)

	// Also after a restart
	tt.restart(tt.gh)
	later(tt.m, 6*time.Minute)
	tt.b.onDelete = nil
	tt.startOnce()
	tt.wantCalls("delete", 2)
	tt.wantGone("r1")
}

func TestRetryAsksFirst(t *testing.T) {
	for _, state := range []State{StateTerminating, StateFailed} {
		for _, a := range answers {
			t.Run(string(state)+" "+a.name, func(t *testing.T) {
				tt := newTracked(t)
				tt.add("r1", state, true, 6*time.Minute)
				tt.answer(a.answer, a.err)
				tt.check()
				tt.wantCalls("remove", 1)
				switch {
				case !a.answer.Gone():
					tt.want("r1", state, true)
					tt.wantCalls("delete", 0)
					later(tt.m, time.Minute)
					tt.check()
					tt.wantCalls("remove", 1)
				case state == StateFailed:
					tt.want("r1", state, false)
				default:
					tt.wantGone("r1")
				}
			})
		}
	}
}

func TestForgetsMissingInstances(t *testing.T) {
	t.Run("instance does not exist", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateIdle, true, 0)
		tt.b.onDelete = func(context.Context, string) error { return errTest }
		tt.b.getErr = fmt.Errorf("%w: r1", types.ErrInstanceNotFound)
		if err := tt.m.Delete(context.Background(), "r1"); err != nil {
			t.Error(err)
		}
		tt.wantGone("r1")
	})
	t.Run("host does not answer", func(t *testing.T) {
		tt := newTracked(t)
		tt.add("r1", StateIdle, true, 0)
		tt.b.onDelete = func(context.Context, string) error { return errTest }
		tt.b.getErr = errors.New("connection refused")
		if err := tt.m.Delete(context.Background(), "r1"); !errors.Is(err, errTest) {
			t.Errorf("Expected the error of the backend, got %v", err)
		}
		tt.want("r1", StateTerminating, true)
	})
	t.Run("backend is not configured", func(t *testing.T) {
		tt := newTracked(t)
		coord, err := backend.NewCoordinator(nil, metrics.New(), tt.m.log)
		if err != nil {
			t.Fatal(err)
		}
		tt.m.backends = coord
		tt.add("r1", StateTerminating, false, 6*time.Minute)
		tt.check()
		tt.wantGone("r1")
		if !strings.Contains(tt.log.String(), "backend not found: b") {
			t.Errorf("Expected an error in the log, got %s", tt.log.String())
		}
	})
}

func TestFailedRunner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(tt *tracked)
		want  []string
	}{
		{"install script", func(tt *tracked) {
			tt.b.results = map[string]*types.ExecResult{installScript: {ExitCode: 1}}
		}, []string{"console", "delete"}},
		{"start script", func(tt *tracked) {
			tt.failStart()
			tt.answer(types.RemovalDone, nil)
		}, []string{"remove", "console", "output", "delete"}},
		{"never created", func(tt *tracked) {
			tt.b.createErr = errTest
			tt.b.getErr = types.ErrInstanceNotFound
			tt.b.onDelete = func(context.Context, string) error { return errTest }
		}, []string{"console", "delete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := newTracked(t)
			tc.setup(tt)
			id := tt.start()
			tt.m.wg.Wait()
			tt.want(id, StateFailed, false)
			if got := tt.b.calls.get(); !slices.Equal(got, tc.want) {
				t.Errorf("Expected %v, got %v", tc.want, got)
			}
			tt.wantFailures(1)

			later(tt.m, 4*time.Minute)
			tt.check()
			tt.want(id, StateFailed, false)
			later(tt.m, 6*time.Minute)
			tt.check()
			tt.wantGone(id)
			tt.wantCalls("delete", 1)
		})
	}
}

// The console log is saved right away if the instance is kept, and only once.
func TestFailedRunnerSavesConsoleOnce(t *testing.T) {
	tt := newTracked(t)
	tt.b.instance.SetConsole("kernel panic\n")
	tt.failStart()
	tt.answer("", errGitHub)
	id := tt.start()
	tt.m.wg.Wait()
	if logs := getLogs(t, tt.m, id); strings.Count(logs, "kernel panic") != 1 {
		t.Errorf("Expected the console log, got %q", logs)
	}
	tt.answer(types.RemovalDone, nil)
	later(tt.m, 6*time.Minute)
	tt.check()
	tt.want(id, StateFailed, false)
	if logs := getLogs(t, tt.m, id); strings.Count(logs, "kernel panic") != 1 {
		t.Errorf("Expected the console log once, got %q", logs)
	}
}

func TestFailedRunnerGivesBackItsPlace(t *testing.T) {
	tt := newTracked(t)
	tt.m.provisionSem = make(chan struct{}, 1)
	release := make(chan struct{})
	tt.b.onDelete = func(context.Context, string) error { <-release; return nil }
	tt.b.createErr = errTest
	first := tt.start()
	waitFor(t, func() bool { return tt.b.calls.count("delete") == 1 })
	tt.b.createErr = nil
	second := tt.start()
	waitFor(t, func() bool { return tt.m.Get(second).State == StateIdle })
	tt.want(first, StateFailed, true)
	close(release)
	tt.m.wg.Wait()
	tt.want(first, StateFailed, false)
}

func TestDeletionsDoNotBlockChecks(t *testing.T) {
	tt := newTracked(t)
	release := make(chan struct{})
	tt.b.onDelete = func(_ context.Context, id string) error {
		if id != "unknown" {
			<-release
		}
		return nil
	}
	for i := range 3 {
		tt.add(fmt.Sprintf("r%d", i), StateTerminating, false, 6*time.Minute)
	}
	tt.m.check(context.Background())
	tt.add("unknown", StateIdle, true, time.Hour)
	tt.m.check(context.Background())
	waitFor(t, func() bool { return tt.m.Get("unknown") == nil })
	close(release)
	tt.m.wg.Wait()
	tt.wantCalls("delete", 4)
}

func TestDeletionLimits(t *testing.T) {
	tt := newTracked(t)
	release := make(chan struct{})
	tt.b.onDelete = func(context.Context, string) error { <-release; return nil }
	done := make(chan error, 8)
	remove := func(id string) { go func() { done <- tt.m.Delete(context.Background(), id) }() }

	tt.add("r0", StateIdle, false, 0)
	remove("r0")
	waitFor(t, func() bool { return tt.b.calls.count("delete") == 1 })
	remove("r0")
	time.Sleep(20 * time.Millisecond)
	tt.wantCalls("delete", 1)

	for i := range 5 {
		id := fmt.Sprintf("r%d", i+1)
		tt.add(id, StateIdle, false, 0)
		remove(id)
	}
	waitFor(t, func() bool { return tt.b.calls.count("delete") == 5 })
	time.Sleep(20 * time.Millisecond)
	tt.wantCalls("delete", 5)

	// Another backend has its own places
	tt.add("other", StateIdle, false, 0)
	if _, err := tt.s.DB().Exec("UPDATE runners SET backend_type = 'other' WHERE id = 'other'"); err != nil {
		t.Fatal(err)
	}
	remove("other")
	waitFor(t, func() bool { return tt.b.calls.count("delete") == 6 })

	close(release)
	for range 8 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	tt.wantCalls("delete", 7)
}

func TestLookupsEndWithOutage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		exists func(ctx context.Context, name string) (bool, error)
		want   int
		took   time.Duration
	}{
		{"never answers", func(ctx context.Context, _ string) (bool, error) { <-ctx.Done(); return false, ctx.Err() }, 1, 10 * time.Second},
		{"unreachable", func(context.Context, string) (bool, error) { return false, errUnreachable }, 1, 0},
		{"500", func(context.Context, string) (bool, error) { return false, errGitHub }, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConnection(t, func(t *testing.T, ct *connectionTest) {
				ct.gh.onExists = tc.exists
				ct.add("r1", StateIdle, true, time.Hour)
				ct.add("r2", StateIdle, true, time.Hour)
				start := time.Now()
				ct.check()
				if took := time.Since(start); took != tc.took {
					t.Errorf("Expected the check to take %s, took %s", tc.took, took)
				}
				if got := ct.b.calls.count("exists r1") + ct.b.calls.count("exists r2"); got != tc.want {
					t.Errorf("Expected %d requests, got %d", tc.want, got)
				}
				ct.want("r1", StateIdle, true)
				ct.want("r2", StateIdle, true)
			})
		})
	}
}

// An outage only delays runners that need an answer.
func TestOutageDoesNotDelayOtherDeletions(t *testing.T) {
	tt := newTracked(t)
	tt.answer("", errUnreachable)
	tt.add("r1", StateTerminating, true, 6*time.Minute)
	tt.add("r2", StateFailed, true, 6*time.Minute)
	tt.add("unregistered", StateTerminating, false, 6*time.Minute)
	tt.check()
	tt.wantGone("unregistered")
	tt.wantCalls("remove", 1)
	tt.want("r1", StateTerminating, true)
	tt.want("r2", StateFailed, true)
}

func TestDeleteGoesOnWithoutCaller(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateBusy, true, 0)
	release := make(chan struct{})
	tt.b.onDelete = func(context.Context, string) error { <-release; return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := tt.m.Delete(ctx, "r1"); !errors.Is(err, ErrDeleting) {
		t.Errorf("Expected ErrDeleting, got %v", err)
	}
	tt.want("r1", StateTerminating, true)
	close(release)
	tt.m.wg.Wait()
	tt.wantGone("r1")
}

// Deleting a failed runner while its instance is already being deleted also
// deletes its record.
func TestDeleteDuringDeletionOfFailedRunner(t *testing.T) {
	tt := newTracked(t)
	release := make(chan struct{})
	tt.b.createErr = errTest
	tt.b.onDelete = func(context.Context, string) error { <-release; return nil }
	id := tt.start()
	waitFor(t, func() bool { return tt.b.calls.count("delete") == 1 })
	d, err := tt.m.startDelete(id)
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	<-d.done
	tt.wantGone(id)
	tt.wantCalls("delete", 1)
}

func TestDeleteAfterStop(t *testing.T) {
	tt := newTracked(t)
	tt.startOnce()
	tt.add("r1", StateIdle, true, 0)
	if err := tt.m.Delete(context.Background(), "r1"); !errors.Is(err, errStopped) {
		t.Errorf("Expected errStopped, got %v", err)
	}
	tt.want("r1", StateIdle, true)

	// A job that completes meanwhile is not forgotten
	if err := tt.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: "r1"}); err != nil {
		t.Fatal(err)
	}
	tt.want("r1", StateTerminating, true)
}

// An instance that is created while its runner is deleted by hand is tracked too.
func TestInstanceOfDeletedRunnerIsTracked(t *testing.T) {
	bt := newBaseTest(t, baseOptions{maxAges: map[string]time.Duration{}})
	fails := true
	var name string
	bt.b.onCreate = func(_ context.Context, n string) error {
		name = n
		r, err := bt.s.GetRunnerByName(n)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := bt.m.Delete(ctx, r.ID); !errors.Is(err, ErrDeleting) {
			t.Errorf("Expected ErrDeleting, got %v", err)
		}
		return nil
	}
	bt.b.onDelete = func(context.Context, string) error {
		if fails {
			return errTest
		}
		return nil
	}
	id := bt.start(context.Background(), "p1")
	bt.m.wg.Wait()
	if r := bt.m.Get(id); r == nil || r.State != StateTerminating || r.InstanceID != name {
		t.Errorf("Expected the instance to be tracked, got %+v", r)
	}

	fails = false
	later(bt.m, 6*time.Minute)
	bt.m.check(context.Background())
	bt.m.wg.Wait()
	if bt.b.has(name) || bt.m.Get(id) != nil {
		t.Error("Expected the instance and the record to be deleted")
	}
}

// Stopping ends the creation. The next start deletes what it left.
func TestStopWhileDeletionWaitsForCreation(t *testing.T) {
	bt := newBaseTest(t, baseOptions{maxAges: map[string]time.Duration{}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bt.m.ctx = ctx
	bt.b.onCreate = func(ctx context.Context, n string) error {
		r, err := bt.s.GetRunnerByName(n)
		if err != nil {
			return err
		}
		if _, err := bt.m.startDelete(r.ID); err != nil {
			return err
		}
		cancel()
		waitFor(t, func() bool {
			bt.m.mu.Lock()
			defer bt.m.mu.Unlock()
			return len(bt.m.deletions) == 0
		})
		return ctx.Err()
	}
	id := bt.start(ctx, "p1")
	bt.m.wg.Wait()
	if r := bt.m.Get(id); r == nil || r.State != StateTerminating || r.InstanceID == "" {
		t.Errorf("Expected the instance to be tracked, got %+v", r)
	}
	bt.wantCount("delete", 0)
}

// A long outage must not hide which runners are kept.
func TestOutageWarnsAboutSkippedRunners(t *testing.T) {
	tt := newTracked(t)
	ids := []string{"f1", "f2", "i1", "i2", "t1"}
	for _, id := range ids {
		state := map[byte]State{'f': StateFailed, 'i': StateRegistering, 't': StateTerminating}[id[0]]
		tt.add(id, state, true, 6*time.Minute)
	}
	tt.answer("", errUnreachable)
	tt.startOnce()
	tt.check()
	for _, id := range ids {
		tt.wantWarnings(id, 1)
	}
	later(tt.m, 25*time.Hour)
	tt.check()
	for _, id := range ids {
		tt.wantWarnings(id, 2)
	}
	tt.wantCalls("remove", 3)
}

// A request that always fails must not keep the other runners from being checked.
func TestChecksStartAfterFailedRunner(t *testing.T) {
	tt := newTracked(t)
	tt.add("a", StateRegistering, true, time.Hour)
	tt.add("b", StateFailed, true, time.Hour)
	tt.add("c", StateIdle, true, time.Hour)
	fails := "a"
	tt.gh.onRemove = func(_ context.Context, name string) (types.Removal, error) {
		if name == fails {
			return "", errUnreachable
		}
		return types.RemovalDone, nil
	}
	tt.startOnce()
	tt.want("b", StateFailed, true)
	tt.wantCalls("exists c", 0)
	tt.check()
	tt.want("a", StateRegistering, true)
	tt.want("b", StateFailed, false)
	tt.wantGone("c")
	fails = ""
	tt.check()
	tt.wantGone("a")
}

// Errors have output of the instance, which can contain escape sequences.
func TestSetupErrorIsCleaned(t *testing.T) {
	tt := newTracked(t)
	tt.b.results = map[string]*types.ExecResult{installScript: {ExitCode: 1, Stderr: "\x1b[2Jno space left"}}
	id := tt.start()
	tt.m.wg.Wait()
	if got := tt.m.Get(id).ErrorMessage; !strings.HasSuffix(got, ": ?[2Jno space left") {
		t.Errorf("Expected a message without escape sequences, got %q", got)
	}
}

// The pool is delayed before the console log is read, which can take long.
func TestBackoffStartsWithFailure(t *testing.T) {
	tt := newTracked(t)
	tt.failStart()
	tt.answer("", errGitHub)
	delayed := false
	tt.b.onConsole = func() { delayed = tt.m.poolMgr.BackingOff("test-pool") }
	tt.start()
	tt.m.wg.Wait()
	if !delayed {
		t.Error("Expected the pool to be delayed")
	}
}

// Reading the output of an instance that hangs must not take the places of
// deletions.
func TestReadsDoNotDelayDeletions(t *testing.T) {
	tt := newTracked(t)
	hang := make(chan struct{})
	tt.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) {
		<-hang
		return nil, errTest
	})
	for i := range readsPerBackend + 2 {
		id := fmt.Sprintf("r%02d", i)
		tt.add(id, StateIdle, true, 0)
		if _, err := tt.m.startDelete(id); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return tt.b.calls.count("output") == readsPerBackend })
	time.Sleep(20 * time.Millisecond)
	tt.wantCalls("output", readsPerBackend)
	tt.wantCalls("delete", 0)

	tt.add("other", StateIdle, false, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tt.m.Delete(ctx, "other"); err != nil {
		t.Error(err)
	}
	close(hang)
	tt.m.wg.Wait()
	tt.wantCalls("delete", readsPerBackend+3)
}

// A deletion by hand whose first attempt fails is only repeated without a job, so
// the log says how to insist.
func TestDeletionByHandOfRunnerWithJob(t *testing.T) {
	tt := newTracked(t)
	tt.add("r1", StateBusy, true, 0)
	tt.answer(types.RemovalHasJob, nil)
	tt.b.onDelete = func(context.Context, string) error { return errTest }
	if err := tt.m.Delete(context.Background(), "r1"); err == nil {
		t.Error("Expected an error")
	}
	later(tt.m, 6*time.Minute)
	tt.check()
	tt.want("r1", StateTerminating, true)
	tt.wantCalls("delete", 1)
	tt.wantWarnings("r1", 1)

	// The next deletion by hand warns again
	if err := tt.m.Delete(context.Background(), "r1"); err == nil {
		t.Error("Expected an error")
	}
	tt.check()
	tt.wantCalls("delete", 2)
	tt.wantWarnings("r1", 2)
}

// The runner can be gone before the command that starts it returns.
func TestJobEndsBeforeStartReturns(t *testing.T) {
	for name, exitCode := range map[string]int{"works": 0, "fails": 1} {
		t.Run(name, func(t *testing.T) {
			tt := newTracked(t)
			tt.m.poolMgr.ProvisionFailed("test-pool", "r1")
			tt.b.results = map[string]*types.ExecResult{startScript: {ExitCode: exitCode}}
			tt.b.onStart = func() {
				runners, _ := tt.s.ListRunners("", "")
				event := types.JobEvent{RequestID: 5, RunnerName: runners[0].Name, Result: "succeeded"}
				if err := errors.Join(tt.m.JobStarted(event), tt.m.JobCompleted(context.Background(), event)); err != nil {
					t.Error(err)
				}
				waitFor(t, func() bool { return tt.m.Get(runners[0].ID) == nil })
			}
			tt.start()
			tt.m.wg.Wait()
			tt.wantFailures(0)
			const provisioned = `arvm_runner_provisioning_duration_seconds_count{backend="test-backend",pool="test-pool"}`
			if got := metricstest.Gather(t, tt.m.metrics)[provisioned]; got != 1 {
				t.Errorf("Expected the runner to be counted, got %v", got)
			}
			if failed := strings.Contains(tt.log.String(), "Setting up a runner failed"); failed != (exitCode != 0) {
				t.Errorf("Expected a warning only if the command fails, got %s", tt.log.String())
			}
			if len(tt.m.settingUp) > 0 {
				t.Errorf("Expected nothing to be left in memory, got %v", tt.m.settingUp)
			}
		})
	}
}

func TestFailedRunnerCountsUntilItsInstanceIsGone(t *testing.T) {
	tt := newTracked(t)
	limited := tt.m.poolMgr.Snapshot()[0].Config
	limited.MaxRunners = 1
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{limited}, tt.s, tt.m.log)
	disp := dispatcher.New(10, tt.m, tt.m.poolMgr, tt.m.log)
	converge := func(want int) {
		t.Helper()
		tt.m.poolMgr.ProvisionSucceeded("test-pool") // The backoff is over
		if err := disp.Converge(context.Background(), tt.m.poolMgr.Groups()[0], dispatcher.Demand{Assigned: 1}, fakeJIT); err != nil {
			t.Fatal(err)
		}
		runners, err := tt.s.ListRunners("", "")
		if err != nil || len(runners) != want {
			t.Errorf("Expected %d runners, got %d, %v", want, len(runners), err)
		}
	}

	release := make(chan struct{})
	tt.b.onDelete = func(context.Context, string) error { <-release; return nil }
	tt.b.createErr = errTest
	converge(1)
	waitFor(t, func() bool { return tt.b.calls.count("delete") == 1 })
	converge(1)
	usage, err := tt.m.poolMgr.GetUsage("test-pool")
	if err != nil || usage.Serving != 0 || usage.Active != 1 {
		t.Errorf("Expected the runner to count, but not for jobs, got %+v, %v", usage, err)
	}

	close(release)
	tt.m.wg.Wait()
	tt.b.createErr = nil
	converge(2)
	tt.m.wg.Wait()
}

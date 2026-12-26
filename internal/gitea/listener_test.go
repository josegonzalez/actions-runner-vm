package gitea

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
	"github.com/rs/zerolog"
)

var errServer = errors.New("the server answered 500")

// fakeAPI has jobs like a Gitea server. A job in hidden is in no list.
type fakeAPI struct {
	mu      sync.Mutex
	jobs    map[int64]Job
	hidden  map[int64]bool
	busy    bool
	getErrs map[int64]error
	gets    []int64
	// runnerGets is how often a runner was asked for
	runnerGets int
	lists      int
	listErr    error
	runningErr error // Only for the list of running jobs
	// onGet can wait
	onGet func(ctx context.Context, id int64)
	// onList can change a list or wait
	onList func(ctx context.Context, status string, list *JobList)
	jits   [][]string
}

func (f *fakeAPI) ListJobs(ctx context.Context, status string) (*JobList, error) {
	f.mu.Lock()
	f.lists++
	list, err, onList := &JobList{}, f.listErr, f.onList
	if err == nil && status == JobInProgress {
		err = f.runningErr
	}
	for _, id := range slices.Sorted(maps.Keys(f.jobs)) {
		if job := f.jobs[id]; job.Status == status && !f.hidden[id] {
			list.Jobs = append(list.Jobs, job)
		}
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if onList != nil {
		onList(ctx, status, list)
	}
	return list, ctx.Err()
}

func (f *fakeAPI) GetJob(ctx context.Context, repository string, id int64) (*Job, error) {
	f.mu.Lock()
	f.gets = append(f.gets, id)
	onGet := f.onGet
	f.mu.Unlock()
	if onGet != nil {
		onGet(ctx, id)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.getErrs[id]; err != nil {
		return nil, err
	}
	job, ok := f.jobs[id]
	if !ok || job.Repository != repository {
		return nil, ErrNotFound
	}
	return &job, nil
}

func (f *fakeAPI) GetRunner(_ context.Context, id int64) (*Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runnerGets++
	return &Runner{ID: id, Busy: f.busy}, nil
}

func (f *fakeAPI) JITConfigurer(labels []string) types.JITConfigurer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jits = append(f.jits, labels)
	return func(context.Context, string) (*types.JITConfig, error) { return nil, errServer }
}

// listenerTest is a listener with a fake server, dispatcher and job tracker. It is
// the fake dispatcher and job tracker itself.
type listenerTest struct {
	*testing.T
	l     *Listener
	api   *fakeAPI
	pools *pool.Manager
	store *store.Store
	log   *bytes.Buffer

	mu        sync.Mutex
	demand    map[string]dispatcher.Demand // By the labels of the group
	converges int
	events    []string
	last      types.JobEvent
	eventErr  error
	checked   []time.Time // When the polls began after which JobsChecked was called
	// unanswered has the runners of the last call of JobsChecked
	unanswered []string
	waited     []string // How long the jobs waited, for each event with that
	// onConverge may wait
	onConverge func()
	// create makes Converge create runners like the real dispatcher
	create *dispatcher.Dispatcher
	// runnerCtx is that of the last Converge
	runnerCtx context.Context
}

func (lt *listenerTest) Converge(ctx context.Context, g pool.Group, demand dispatcher.Demand, jit types.JITConfigurer) error {
	lt.mu.Lock()
	lt.converges++
	lt.runnerCtx = ctx
	lt.demand[strings.Join(g.Labels, ",")] = demand
	onConverge := lt.onConverge
	lt.mu.Unlock()
	if onConverge != nil {
		onConverge()
	}
	if lt.create != nil {
		return lt.create.Converge(ctx, g, demand, jit)
	}
	return nil
}

func (lt *listenerTest) JobStarted(event types.JobEvent) error {
	return lt.event(event, "started")
}

func (lt *listenerTest) JobCompleted(_ context.Context, event types.JobEvent) error {
	return lt.event(event, "completed "+event.Result)
}

func (lt *listenerTest) JobGivenBack(runner string, event types.JobEvent, forget bool) error {
	what := "given back by " + runner
	if !forget {
		what += ", record kept"
	}
	return lt.event(event, what)
}

func (lt *listenerTest) JobsChecked(began time.Time, unanswered []string) {
	lt.checked = append(lt.checked, began)
	lt.unanswered = slices.Sorted(slices.Values(unanswered))
}

func (lt *listenerTest) event(event types.JobEvent, what string) error {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.eventErr != nil {
		return lt.eventErr
	}
	if event.Provider != config.ProviderGitea {
		lt.Errorf("Unexpected provider in %+v", event)
	}
	lt.last = event
	if event.Waited != nil {
		lt.waited = append(lt.waited, fmt.Sprintf("%d %s", event.RequestID, *event.Waited))
	}
	lt.events = append(lt.events, strings.TrimSpace(fmt.Sprintf("%d on %d %s", event.RequestID, event.RunnerID, what)))
	return nil
}

func giteaPool(name string, labels ...string) config.PoolConfig {
	return config.PoolConfig{Name: name, Provider: config.ProviderGitea, Backend: "b", MaxRunners: 5, Labels: labels}
}

func newListenerTest(t *testing.T, pools ...config.PoolConfig) *listenerTest {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	lt := &listenerTest{
		T: t, store: s, log: &bytes.Buffer{}, demand: map[string]dispatcher.Demand{},
		api: &fakeAPI{jobs: map[int64]Job{}, hidden: map[int64]bool{}, getErrs: map[int64]error{}},
	}
	log := logging.NewWithOutput("debug", zerolog.SyncWriter(lt.log))
	lt.pools = pool.NewManager(pools, s, log)
	lt.l = NewListener(lt.api, 10*time.Second, lt.pools, s, lt, lt, log)
	return lt
}

// runner stores a runner of a pool with an ID in Gitea.
func (lt *listenerTest) runner(name, poolName string, id int64, state string) {
	lt.Helper()
	now := time.Now()
	r := &store.Runner{ID: name, Name: name, PoolID: poolName, BackendType: "b", Provider: config.ProviderGitea, State: state, CreatedAt: now, UpdatedAt: now}
	if err := lt.store.CreateRunner(r); err != nil {
		lt.Fatal(err)
	}
	r.GitHubRunnerID.Int64, r.GitHubRunnerID.Valid = id, true
	if err := lt.store.UpdateRunner(r); err != nil {
		lt.Fatal(err)
	}
}

func (lt *listenerTest) storeJob(id int64, runner string) {
	lt.Helper()
	job := &store.Job{Provider: config.ProviderGitea, GitHubJobID: id, PoolID: "a", Status: "in_progress", QueuedAt: time.Now()}
	job.Repository.String, job.Repository.Valid = "o/r", true
	job.GitHubRunID.Int64, job.GitHubRunID.Valid = 5, true
	if err := lt.store.CreateJob(job); err != nil {
		lt.Fatal(err)
	}
	job.RunnerID.String, job.RunnerID.Valid = runner, true
	if err := lt.store.UpdateJob(job); err != nil {
		lt.Fatal(err)
	}
}

func (lt *listenerTest) queued(id int64, labels ...string) {
	lt.api.jobs[id] = Job{ID: id, Status: JobQueued, Labels: labels, Repository: "o/r", RunID: 5}
}

func (lt *listenerTest) running(id, runnerID int64, runnerName string, labels ...string) {
	lt.api.jobs[id] = Job{ID: id, Status: JobInProgress, Labels: labels, Repository: "o/r", RunID: 5, RunnerID: runnerID, RunnerName: runnerName}
}

// completed ends a job as Gitea does, which forgets the name of its runner.
func (lt *listenerTest) completed(id, runnerID int64, conclusion string) {
	lt.api.jobs[id] = Job{ID: id, Status: JobCompleted, Conclusion: conclusion, Repository: "o/r", RunID: 5, RunnerID: runnerID}
}

func (lt *listenerTest) poll() {
	lt.Helper()
	if err := lt.l.poll(lt.Context(), lt.Context()); err != nil {
		lt.Errorf("Unexpected error: %v", err)
	}
	lt.l.converge(lt.Context(), lt.Context())
}

// later moves the listener's clock.
func (lt *listenerTest) later(d time.Duration) {
	before := lt.l.now
	lt.l.now = func() time.Time { return before().Add(d) }
}

// wantDemand checks the demand of all groups, given as labels, assigned and running
// jobs. Groups that are left out must have none.
func (lt *listenerTest) wantDemand(want map[string]dispatcher.Demand) {
	lt.Helper()
	got := maps.Clone(lt.demand)
	maps.DeleteFunc(got, func(_ string, d dispatcher.Demand) bool { return d == dispatcher.Demand{} })
	if !maps.Equal(got, want) {
		lt.Errorf("Expected demand %+v, got %+v", want, got)
	}
}

func (lt *listenerTest) wantEvents(want ...string) {
	lt.Helper()
	if !slices.Equal(lt.events, want) {
		lt.Errorf("Expected events %q, got %q", want, lt.events)
	}
}

func (lt *listenerTest) wantLogged(text string, times int) {
	lt.Helper()
	if n := strings.Count(lt.log.String(), text); n != times {
		lt.Errorf("Expected %q %d times in the log, got %d:\n%s", text, times, n, lt.log)
	}
}

type demands = map[string]dispatcher.Demand

func TestListener_Demand(t *testing.T) {
	disabled := func(p config.PoolConfig) config.PoolConfig {
		p.Enabled = new(false)
		return p
	}
	linux, x64, arm := giteaPool("a", "linux"), giteaPool("b", "linux", "x64"), giteaPool("c", "arm64", "linux")
	one := func(group string, assigned, running int) demands {
		return demands{group: {Assigned: assigned, Running: running}}
	}
	for _, tt := range []struct {
		name  string
		pools []config.PoolConfig
		setup func(lt *listenerTest)
		want  demands
	}{
		{"fewest labels", []config.PoolConfig{linux, x64}, func(lt *listenerTest) { lt.queued(1, "linux") }, one("linux", 1, 0)},
		{"fewest labels before lowest key", []config.PoolConfig{linux, arm}, func(lt *listenerTest) { lt.queued(1, "linux") }, one("linux", 1, 0)},
		{"lowest key", []config.PoolConfig{x64, arm}, func(lt *listenerTest) { lt.queued(1, "linux") }, one("arm64,linux", 1, 0)},
		{"best group disabled", []config.PoolConfig{disabled(linux), x64}, func(lt *listenerTest) { lt.queued(1, "linux") }, one("linux,x64", 1, 0)},
		{"all groups disabled", []config.PoolConfig{disabled(linux), disabled(x64)}, func(lt *listenerTest) { lt.queued(1, "linux") }, one("linux", 1, 0)},
		{"other case", []config.PoolConfig{linux}, func(lt *listenerTest) { lt.queued(1, "Linux") }, one("linux", 1, 0)},
		{"other case in the pool", []config.PoolConfig{giteaPool("a", "Linux", "ARM64")}, func(lt *listenerTest) { lt.queued(1, "linux", "Arm64") }, one("arm64,linux", 1, 0)},
		{"all labels needed", []config.PoolConfig{linux, x64}, func(lt *listenerTest) { lt.queued(1, "x64", "linux") }, one("linux,x64", 1, 0)},
		{"labels too long", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.api.jobs[1] = Job{ID: 1, Status: JobQueued, LabelsTooLong: true, Repository: "o/r"}
		}, demands{}},
		{"GitHub pool", []config.PoolConfig{{Name: "a", MaxRunners: 5, Labels: []string{"linux"}}}, func(lt *listenerTest) { lt.queued(1, "linux") }, demands{}},
		{"unknown runner", []config.PoolConfig{linux}, func(lt *listenerTest) { lt.running(1, 99, "r99", "linux") }, demands{}},
		{"busy runner", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "busy")
			lt.running(1, 42, "r1", "linux")
		}, one("linux", 1, 1)},
		{"terminating runner", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "terminating")
			lt.running(1, 42, "r1", "linux")
		}, demands{}},
		{"kept runner", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "kept")
			lt.running(1, 42, "r1", "linux")
		}, demands{}},
		{"failed runner", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "failed")
			lt.running(1, 42, "r1", "linux")
		}, demands{}},
		{"draining and completed runners", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "draining")
			lt.runner("r2", "a", 43, "completed")
			lt.running(1, 42, "r1", "linux")
			lt.running(2, 43, "r2", "linux")
		}, demands{}},
		{"runner of another name", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "idle")
			lt.running(1, 42, "other", "linux")
		}, demands{}},
		{"pool moved to GitHub", []config.PoolConfig{{Name: "a", Provider: "github", MaxRunners: 5, Labels: []string{"linux"}}, x64}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "busy")
			lt.running(1, 42, "r1", "linux")
		}, demands{}},
		{"runner of another group", []config.PoolConfig{x64, linux}, func(lt *listenerTest) {
			lt.runner("r1", "b", 42, "busy")
			lt.running(1, 42, "r1", "linux")
			lt.queued(2, "linux", "x64")
		}, one("linux,x64", 2, 1)},
		{"in both lists", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "busy")
			lt.running(1, 42, "r1", "linux")
			lt.api.onList = func(_ context.Context, status string, list *JobList) {
				if status == JobQueued {
					list.Jobs = []Job{{ID: 1, Status: JobQueued, Labels: []string{"linux"}, Repository: "o/r"}}
				}
			}
		}, one("linux", 1, 1)},
		{"in both lists, on an unknown runner", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.running(1, 99, "r99", "linux")
			lt.api.onList = func(_ context.Context, status string, list *JobList) {
				if status == JobQueued {
					list.Jobs = []Job{{ID: 1, Status: JobQueued, Labels: []string{"linux"}, Repository: "o/r"}}
				}
			}
		}, demands{}},
		{"same ID as an old job", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "busy")
			lt.storeJob(1, "r1")
			lt.queued(1, "linux")
		}, one("linux", 1, 0)},
		{"in no list but running", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "busy")
			lt.running(1, 42, "r1", "linux")
			lt.poll()
			lt.api.hidden[1] = true
		}, one("linux", 1, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lt := newListenerTest(t, tt.pools...)
			tt.setup(lt)
			lt.poll()
			lt.wantDemand(tt.want)
		})
	}
}

func TestListener_JobsWithoutPool(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.queued(1)
	lt.queued(2, "evil\x1b[31m\nlabel")
	lt.queued(3, "x64", "windows")
	lt.queued(4, "Windows", "x64")
	lt.poll()
	lt.poll()
	lt.wantDemand(demands{})
	lt.wantLogged("No Gitea pool has the labels of a job", 2)
	lt.wantLogged("\x1b", 0)
	lt.wantLogged(`"jobs":3,`, 2)
	if len(lt.l.tracked) != 0 {
		t.Errorf("Expected no job to be tracked, got %d", len(lt.l.tracked))
	}

	for id := range int64(500) {
		lt.queued(id+10, fmt.Sprintf("label-%d", id))
	}
	lt.poll()
	lt.wantLogged("No Gitea pool has the labels of a job", maxLabelSets)
	lt.wantLogged("Not logging further labels", 1)
}

// Jobs that an incomplete list lacks still wait until Gitea says something else.
func TestListener_IncompleteLists(t *testing.T) {
	for name, change := range map[string]func(list *JobList){
		"incomplete": func(list *JobList) { list.Incomplete = errListLimit },
		"skipped":    func(list *JobList) { list.Skipped = []error{errTextTooLong} },
	} {
		t.Run(name, func(t *testing.T) {
			lt := newListenerTest(t, giteaPool("a", "linux"))
			lt.runner("r1", "a", 42, "busy")
			lt.runner("r2", "a", 43, "busy")
			for id := range int64(4) {
				lt.queued(id+1, "linux")
			}
			lt.running(5, 42, "r1", "linux")
			lt.poll()
			lt.wantDemand(demands{"linux": {Assigned: 5, Running: 1}})

			lt.api.onList = func(_ context.Context, _ string, list *JobList) { change(list) }
			for id := range int64(5) {
				lt.api.hidden[id+1] = true
				lt.api.getErrs[id+1] = errServer
			}
			lt.running(6, 43, "r2", "linux") // Also the jobs of such a list are tracked
			lt.poll()
			lt.poll()
			lt.wantDemand(demands{"linux": {Assigned: 6, Running: 2}})
			lt.wantLogged("Some jobs of Gitea may be missing", 1)

			// One still waits, one is over, one is blocked and one is gone
			clear(lt.api.getErrs)
			lt.completed(2, 0, "cancelled")
			lt.api.jobs[3] = Job{ID: 3, Status: "waiting", Labels: []string{"linux"}, Repository: "o/r"}
			lt.api.getErrs[4] = ErrRepositoryNotFound
			lt.poll()
			lt.wantDemand(demands{"linux": {Assigned: 3, Running: 2}})

			// A complete list is right without asking
			lt.api.onList = nil
			lt.api.getErrs[1] = errServer
			lt.poll()
			lt.wantDemand(demands{"linux": {Assigned: 2, Running: 2}})
			lt.wantEvents("5 on 42 started", "6 on 43 started")
		})
	}
}

func TestListener_Tracking(t *testing.T) {
	start := func(t *testing.T) *listenerTest {
		t.Helper()
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		lt.running(7, 42, "r1", "linux")
		lt.poll()
		lt.wantEvents("7 on 42 started")
		return lt
	}

	t.Run("event", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		at := func(minute int) time.Time { return time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC) }
		job := Job{
			ID: 7, RunID: 3, Name: "build", Labels: []string{"linux"}, Status: JobInProgress, RunnerID: 42, RunnerName: "r1",
			CreatedAt: at(1), StartedAt: at(2), Repository: "o/r",
		}
		lt.api.jobs[7] = job
		lt.poll()
		want := types.JobEvent{
			Provider: "gitea", RequestID: 7, RunID: 3, RunnerID: 42, RunnerName: "r1", Labels: []string{"linux"},
			Repository: "o/r", JobName: "build", QueuedAt: at(1), StartedAt: at(2),
		}
		if fmt.Sprint(lt.last) != fmt.Sprint(want) {
			t.Errorf("Expected %+v, got %+v", want, lt.last)
		}
		job.Status, job.Conclusion, job.RunnerName, job.CompletedAt = JobCompleted, "success", "", at(3)
		lt.api.jobs[7] = job
		lt.poll()
		want.RunnerName, want.Result, want.FinishedAt = "", "succeeded", at(3)
		if fmt.Sprint(lt.last) != fmt.Sprint(want) {
			t.Errorf("Expected %+v, got %+v", want, lt.last)
		}
	})
	for conclusion, result := range map[string]string{
		"success": "succeeded", "failure": "failed", "cancelled": "canceled", "skipped": "skipped", "evil": "",
	} {
		t.Run(conclusion, func(t *testing.T) {
			lt := start(t)
			lt.poll()
			lt.completed(7, 42, conclusion)
			lt.poll()
			lt.poll()
			lt.wantEvents("7 on 42 started", strings.TrimSpace("7 on 42 completed "+result))
			if len(lt.l.tracked) != 0 || len(lt.api.gets) != 1 {
				t.Errorf("Expected the job to be forgotten after one request, got %d, %v", len(lt.l.tracked), lt.api.gets)
			}
		})
	}
	t.Run("being canceled", func(t *testing.T) {
		lt := start(t)
		lt.api.hidden[7] = true
		lt.poll()
		lt.poll()
		lt.wantEvents("7 on 42 started")
		lt.completed(7, 42, "cancelled")
		lt.poll()
		lt.wantEvents("7 on 42 started", "7 on 42 completed canceled")
	})
	t.Run("completed before the next poll", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "idle")
		lt.queued(7, "linux")
		lt.poll()
		lt.completed(7, 42, "success")
		lt.poll()
		lt.wantEvents("7 on 42 completed succeeded")
	})
	t.Run("canceled without a runner", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.queued(7, "linux")
		lt.queued(8, "linux")
		lt.poll()
		lt.completed(7, 0, "cancelled")
		delete(lt.api.jobs, 8)
		lt.poll()
		lt.poll()
		lt.wantEvents()
		lt.wantDemand(demands{})
		if len(lt.api.gets) != 2 {
			t.Errorf("Expected one request for each job, got %v", lt.api.gets)
		}
	})
	for name, err := range map[string]error{"500": errServer, "unconfirmed 404": errors.New("the server answered 404"), "repository not found": ErrRepositoryNotFound} {
		t.Run(name, func(t *testing.T) {
			lt := start(t)
			lt.completed(7, 42, "success")
			lt.api.getErrs[7] = err
			lt.poll()
			lt.poll()
			lt.wantEvents("7 on 42 started")
			lt.wantDemand(demands{"linux": {Assigned: 1, Running: 1}})
			lt.wantLogged("Cannot tell whether a job is completed", 1)
			delete(lt.api.getErrs, 7)
			lt.poll()
			lt.wantEvents("7 on 42 started", "7 on 42 completed succeeded")
		})
	}
	t.Run("confirmed 404", func(t *testing.T) {
		lt := start(t)
		delete(lt.api.jobs, 7)
		lt.poll()
		lt.wantEvents("7 on 42 started", "7 on 42 completed")
	})
	t.Run("re-run", func(t *testing.T) {
		lt := start(t)
		lt.completed(7, 42, "failure")
		lt.runner("r2", "a", 43, "idle")
		lt.running(8, 43, "r2", "linux")
		lt.poll()
		lt.completed(8, 43, "success")
		lt.poll()
		lt.wantEvents("7 on 42 started", "8 on 43 started", "7 on 42 completed failed", "8 on 43 completed succeeded")
	})
	t.Run("poll fails", func(t *testing.T) {
		lt := start(t)
		answered := lt.l.LastResponse()
		lt.queued(8, "linux")
		lt.poll()
		lt.completed(7, 42, "success")
		lt.api.listErr = errServer
		before := lt.converges
		if err := lt.l.poll(t.Context(), t.Context()); !errors.Is(err, errServer) {
			t.Errorf("Expected the error, got %v", err)
		}
		lt.l.converge(t.Context(), t.Context())
		if lt.converges == before {
			t.Error("Expected to look for missing runners with the last demand")
		}
		lt.wantDemand(demands{"linux": {Assigned: 2, Running: 1}})
		lt.wantEvents("7 on 42 started")
		if answered.IsZero() {
			t.Error("Expected the time of the last answer")
		}
	})
	t.Run("recording fails", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "idle")
		lt.running(7, 42, "r1", "linux")
		lt.eventErr = errors.New("disk full")
		lt.poll()
		lt.eventErr = nil
		lt.poll()
		lt.wantEvents("7 on 42 started")
		lt.completed(7, 42, "success")
		lt.eventErr = errors.New("disk full")
		lt.poll()
		lt.eventErr = nil
		lt.poll()
		lt.wantEvents("7 on 42 started", "7 on 42 completed succeeded")
	})
	// The name is empty by the end, so it could then not be told apart
	t.Run("runner of another name", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "idle")
		lt.queued(7, "linux")
		lt.poll()
		lt.running(7, 42, "other", "linux")
		lt.poll()
		lt.completed(7, 42, "success")
		lt.poll()
		lt.wantEvents()
	})
}

func TestListener_StoredJobs(t *testing.T) {
	for _, tt := range []struct {
		name      string
		runner    bool // The runner's row still exists
		completed bool
		want      []string
	}{
		{"completed", true, true, []string{"7 on 42 completed succeeded"}},
		{"completed, without its runner", false, true, []string{"7 on 42 completed succeeded"}},
		{"gone", true, false, []string{"7 on 42 completed"}},
		{"gone, without its runner", false, false, []string{"7 on 0 completed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lt := newListenerTest(t, giteaPool("a", "linux"))
			if tt.runner {
				lt.runner("r1", "a", 42, "busy")
			}
			lt.storeJob(7, "r1")
			if tt.completed {
				lt.completed(7, 42, "success")
			}
			lt.poll()
			lt.wantEvents(tt.want...)
		})
	}
	t.Run("still running, without its runner", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.storeJob(7, "r1")
		lt.running(7, 42, "r1", "linux")
		lt.poll()
		lt.wantEvents()
		lt.wantDemand(demands{})
		lt.completed(7, 42, "success")
		lt.poll()
		lt.wantEvents("7 on 42 completed succeeded")
	})
	t.Run("being canceled", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		lt.storeJob(7, "r1")
		lt.running(7, 42, "r1", "linux")
		lt.api.hidden[7] = true
		lt.poll()
		lt.wantDemand(demands{"linux": {Assigned: 1, Running: 1}})
	})
}

func TestListener_TrackingEnds(t *testing.T) {
	pollFor := func(lt *listenerTest, d time.Duration) {
		for passed := time.Duration(0); passed < d; passed += 20 * time.Minute {
			lt.later(20 * time.Minute)
			lt.poll()
		}
	}
	t.Run("no runner", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.queued(6, "linux")
		lt.poll()
		lt.api.hidden[6] = true
		lt.api.getErrs[6] = errServer
		lt.storeJob(7, "r1")
		lt.l.loaded = false
		lt.api.getErrs[7] = errServer
		pollFor(lt, 23*time.Hour)
		if len(lt.l.tracked) != 2 {
			t.Errorf("Expected both jobs to be tracked, got %d", len(lt.l.tracked))
		}
		pollFor(lt, 2*time.Hour)
		if len(lt.l.tracked) != 0 {
			t.Errorf("Expected no job to be tracked, got %d", len(lt.l.tracked))
		}
		lt.wantEvents()
		lt.wantLogged("arvm stops asking", 1)
	})
	t.Run("still waiting", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.queued(6, "linux")
		lt.poll()
		lt.api.hidden[6] = true
		pollFor(lt, 30*time.Hour)
		lt.wantDemand(demands{"linux": {Assigned: 1}})
	})
	t.Run("runner exists", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		lt.running(7, 42, "r1", "linux")
		lt.poll()
		lt.api.hidden[7] = true
		lt.api.getErrs[7] = errServer
		pollFor(lt, 50*time.Hour)
		lt.wantEvents("7 on 42 started")
		if len(lt.l.tracked) != 1 {
			t.Error("Expected the job to be tracked")
		}
	})
	t.Run("repository is gone", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		lt.running(7, 42, "r1", "linux")
		lt.poll()
		lt.api.hidden[7] = true
		lt.api.getErrs[7] = ErrRepositoryNotFound
		lt.api.busy = true
		pollFor(lt, 30*time.Hour)
		lt.api.busy = false
		pollFor(lt, 23*time.Hour)
		lt.api.busy = true
		lt.poll()
		lt.api.busy = false
		pollFor(lt, 23*time.Hour)
		lt.later(5 * time.Hour) // Nothing is known about this time
		pollFor(lt, 23*time.Hour)
		lt.wantEvents("7 on 42 started")
		pollFor(lt, 2*time.Hour)
		lt.wantEvents("7 on 42 started", "7 on 42 completed")
	})
}

// Many jobs that end at once must not hold up the next poll, nor those of arvm's
// runners.
func TestListener_LookupLimit(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	for id := range int64(150) {
		lt.queued(id+1, "linux")
	}
	lt.runner("r1", "a", 42, "busy")
	lt.running(500, 42, "r1", "linux")
	lt.poll()
	for id := range lt.api.jobs {
		lt.api.hidden[id] = true
		lt.api.getErrs[id] = errServer
	}
	lt.poll()
	if len(lt.api.gets) != 1+maxLookups || lt.api.gets[0] != 500 {
		t.Errorf("Expected 1+%d requests, starting with the job of a runner, got %d: %v", maxLookups, len(lt.api.gets), lt.api.gets)
	}
	// Newer ones must not be asked for first
	lt.later(time.Minute)
	for id := range int64(100) {
		lt.queued(id+600, "linux")
	}
	lt.api.hidden = map[int64]bool{}
	lt.poll()
	for id := range lt.api.jobs {
		lt.api.hidden[id] = true
		lt.api.getErrs[id] = errServer
	}
	lt.later(time.Minute)
	lt.poll()
	lt.later(time.Minute)
	lt.poll()
	lt.later(time.Minute)
	lt.poll()
	asked := map[int64]bool{}
	for _, id := range lt.api.gets {
		asked[id] = true
	}
	if len(asked) != 251 {
		t.Errorf("Expected all jobs to have their turn, got %d", len(asked))
	}
}

// A job without an answer has its turn again, although new ones never stop.
func TestListener_LookupTurns(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.queued(1, "linux")
	lt.api.getErrs[1] = errServer
	for i := range int64(10) {
		for id := range int64(150) {
			lt.queued(1000*(i+1)+id, "linux")
		}
		lt.poll()
		lt.later(10 * time.Second)
		for id := range lt.api.jobs {
			lt.api.hidden[id] = true
		}
	}
	if n := len(slices.DeleteFunc(lt.api.gets, func(id int64) bool { return id != 1 })); n < 3 {
		t.Errorf("Expected several requests for the oldest job, got %d", n)
	}
}

func TestListener_NoDemandBeforeFirstPoll(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.l.converge(t.Context(), t.Context())
	if lt.converges != 0 {
		t.Error("Expected nothing to happen before the jobs are known")
	}
	lt.poll()
	if lt.converges != 1 || len(lt.api.jits) != 1 || !slices.Equal(lt.api.jits[0], []string{"linux"}) {
		t.Errorf("Expected one check with the labels of the pool, got %d, %v", lt.converges, lt.api.jits)
	}
}

// The clock of a synctest bubble only moves while all of its goroutines wait.
func TestListener_Loops(t *testing.T) {
	run := func(t *testing.T, name string, f func(t *testing.T, lt *listenerTest, lists func() int)) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lt.l.wake = make(chan struct{}, 1)
				f(t, lt, func() int {
					synctest.Wait()
					lt.api.mu.Lock()
					defer lt.api.mu.Unlock()
					return lt.api.lists
				})
			})
		})
	}

	run(t, "wait after a listing", func(t *testing.T, lt *listenerTest, lists func() int) {
		lt.api.onList = func(ctx context.Context, _ string, _ *JobList) {
			select {
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
			}
		}
		_ = lt.l.Start(t.Context())
		_ = lt.l.Start(t.Context())
		time.Sleep(69 * time.Second) // Two lists take a minute
		if n := lists(); n != 2 {
			t.Errorf("Expected 2 lists, got %d", n)
		}
		time.Sleep(2 * time.Second)
		if n := lists(); n != 3 {
			t.Errorf("Expected a third list 10 seconds after the last one, got %d", n)
		}
		lt.l.Stop() // Also during a list
		lt.l.Stop()
	})
	run(t, "backoff", func(t *testing.T, lt *listenerTest, lists func() int) {
		lt.l.interval = time.Second
		lt.api.listErr = errServer
		_ = lt.l.Start(t.Context())
		defer lt.l.Stop()
		for i, wait := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
			if n := lists(); n != i+1 {
				t.Fatalf("Expected %d requests, got %d", i+1, n)
			}
			time.Sleep(wait * time.Second)
		}
		lt.api.mu.Lock()
		lt.api.listErr = nil
		lt.api.mu.Unlock()
		time.Sleep(300 * time.Second)
		lists()
		lt.api.mu.Lock()
		lt.api.listErr = errServer
		before := lt.api.lists
		lt.api.mu.Unlock()
		time.Sleep(7 * time.Second) // After 1 second, and 5 seconds later
		if n := lists(); n != before+2 {
			t.Errorf("Expected the wait to start again, got %d requests", n-before)
		}
	})
	// failOnce lets the second poll fail after a first one that works
	failOnce := func(lt *listenerTest) {
		lists := 0
		lt.api.onList = func(_ context.Context, _ string, list *JobList) {
			if lists++; lists == 2 {
				lt.api.mu.Lock()
				defer lt.api.mu.Unlock()
				lt.api.listErr = errServer
			}
		}
	}
	for name, tt := range map[string]struct{ interval, retry time.Duration }{
		"long interval":    {10 * time.Minute, 10 * time.Second},
		"default interval": {10 * time.Second, 10 * time.Second},
		"short interval":   {time.Second, 5 * time.Second},
	} {
		run(t, "one failure with a "+name, func(t *testing.T, lt *listenerTest, lists func() int) {
			lt.l.interval = tt.interval
			failOnce(lt)
			_ = lt.l.Start(t.Context())
			defer lt.l.Stop()
			time.Sleep(tt.interval) // The second poll fails
			lists()
			failedAt := time.Now()
			if since := failedAt.Sub(lt.l.LastResponse()); since != tt.interval {
				t.Fatalf("Expected the last answer %s ago, got %s", tt.interval, since)
			}
			lt.api.mu.Lock()
			lt.api.listErr = nil
			lt.queued(1, "linux")
			lt.api.mu.Unlock()
			time.Sleep(tt.retry - time.Millisecond)
			if lists(); lt.l.LastResponse().After(failedAt) {
				t.Errorf("Expected no request before %s", tt.retry)
			}
			time.Sleep(time.Millisecond)
			lists()
			if since := time.Since(lt.l.LastResponse()); since != 0 {
				t.Errorf("Expected an answer %s after the failure, the last one is %s ago", tt.retry, since)
			}
			lt.wantDemand(demands{"linux": {Assigned: 1}})
		})
	}
	run(t, "wake", func(t *testing.T, lt *listenerTest, lists func() int) {
		lt.l.interval, lt.l.convergeInterval = time.Hour, time.Hour
		_ = lt.l.Start(t.Context())
		defer lt.l.Stop()
		if n := lists(); n != 2 || lt.converges != 1 {
			t.Fatalf("Expected a check after the first poll, got %d lists and %d checks", n, lt.converges)
		}
		block := make(chan struct{})
		lt.onConverge = func() { <-block }
		lt.l.Wake()
		synctest.Wait()
		for range 20 {
			lt.l.Wake()
		}
		close(block)
		if n := lists(); n != 2 || lt.converges != 3 {
			t.Errorf("Expected 2 more checks and no poll, got %d lists and %d checks", n, lt.converges)
		}
	})
	run(t, "regular checks", func(t *testing.T, lt *listenerTest, lists func() int) {
		lt.l.interval = time.Hour
		_ = lt.l.Start(t.Context())
		defer lt.l.Stop()
		time.Sleep(35 * time.Second)
		if lists(); lt.converges != 4 {
			t.Errorf("Expected a check every 10 seconds, got %d", lt.converges)
		}
	})
}

// useDispatcher creates runners with the real dispatcher.
func (lt *listenerTest) useDispatcher(maxRunners int, c dispatcher.RunnerCreator) {
	lt.create = dispatcher.New(maxRunners, c, lt.pools, logging.NewWithOutput("error", lt.log))
}

// creator stores runners that wait for a job at once.
type creator struct {
	lt      *listenerTest
	next    int64
	created []string // The pools
}

func (c *creator) CreateRunner(_ context.Context, poolName string, _ types.JITConfigurer) (string, error) {
	c.next++
	name := fmt.Sprintf("r%d", c.next)
	c.lt.runner(name, poolName, c.next, "idle")
	c.created = append(c.created, poolName)
	return name, nil
}

func TestListener_Places(t *testing.T) {
	a, z := giteaPool("a", "a"), giteaPool("z", "z")
	withMin := func(p config.PoolConfig, n int) config.PoolConfig {
		p.MinRunners = n
		return p
	}
	limited := func(p config.PoolConfig, n int) config.PoolConfig {
		p.MaxRunners = n
		return p
	}
	for _, tt := range []struct {
		name  string
		limit int
		pools []config.PoolConfig
		jobs  []string // Labels, oldest first
		want  []string
	}{
		{"oldest first", 2, []config.PoolConfig{a, z}, []string{"z", "a", "a", "a"}, []string{"z", "a"}},
		{"in turns", 4, []config.PoolConfig{a, z}, []string{"z", "a", "z", "a", "a"}, []string{"z", "a", "z", "a"}},
		{"enough places", 9, []config.PoolConfig{a, z}, []string{"z", "a", "a"}, []string{"z", "a", "a"}},
		{"group at its limit", 3, []config.PoolConfig{a, limited(z, 1)}, []string{"z", "z", "a", "a"}, []string{"z", "a", "a"}},
		{"min_runners after jobs", 3, []config.PoolConfig{withMin(a, 2), z}, []string{"z", "a"}, []string{"z", "a", "a"}},
		{"no place for min_runners", 3, []config.PoolConfig{withMin(a, 1), z}, []string{"a", "z", "z"}, []string{"a", "z", "z"}},
		{"min_runners without jobs", 3, []config.PoolConfig{withMin(a, 2), withMin(z, 1)}, nil, []string{"a", "a", "z"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lt := newListenerTest(t, tt.pools...)
			c := &creator{lt: lt}
			lt.useDispatcher(tt.limit, c)
			want := demands{}
			for i, label := range tt.jobs {
				lt.queued(int64(i+1), label)
				want[label] = dispatcher.Demand{Assigned: want[label].Assigned + 1}
			}
			lt.poll()
			if !slices.Equal(c.created, tt.want) {
				t.Errorf("Expected runners in %q, got %q", tt.want, c.created)
			}
			lt.wantDemand(want) // The dispatcher has the whole demand in the end
			lt.poll()
			if len(c.created) != len(tt.want) {
				t.Errorf("Expected no more runners, got %q", c.created)
			}
		})
	}

	t.Run("idle runners take the oldest jobs", func(t *testing.T) {
		lt := newListenerTest(t, a, z)
		c := &creator{lt: lt, next: 10}
		lt.useDispatcher(2, c)
		lt.runner("r1", "a", 1, "idle")
		for i, label := range []string{"a", "z", "a"} {
			lt.queued(int64(i+1), label)
		}
		lt.poll()
		if !slices.Equal(c.created, []string{"z"}) {
			t.Errorf("Expected a runner in z, got %q", c.created)
		}
	})
	t.Run("pool that waits after a failure", func(t *testing.T) {
		lt := newListenerTest(t, a, z)
		c := &creator{lt: lt}
		lt.useDispatcher(2, c)
		lt.pools.ProvisionFailed("z", "r1")
		for i, label := range []string{"z", "z", "a", "a"} {
			lt.queued(int64(i+1), label)
		}
		lt.poll()
		if !slices.Equal(c.created, []string{"a", "a"}) {
			t.Errorf("Expected both places for a, got %q", c.created)
		}
	})
}

// Users can create and cancel jobs as fast as they like.
func TestListener_ManyJobs(t *testing.T) {
	t.Run("replaced in each poll", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		id := int64(1000)
		for i := range 30 {
			clear(lt.api.jobs)
			if i < 25 {
				lt.running(1, 42, "r1", "linux")
			} else {
				lt.completed(1, 42, "success")
			}
			for range 5000 {
				id++
				lt.queued(id, "linux")
			}
			lt.poll()
			lt.later(10 * time.Second)
			if n := len(lt.l.tracked); n > maxMissing+5001 {
				t.Fatalf("Expected at most %d jobs to be tracked, got %d", maxMissing+5001, n)
			}
			lt.wantDemand(demands{"linux": {Assigned: 5000 + min(1, max(0, 25-i)), Running: min(1, max(0, 25-i))}})
			if i == 25 { // The end of a job is noticed at once
				lt.wantEvents("1 on 42 started", "1 on 42 completed succeeded")
				if err := lt.store.DeleteRunner("r1"); err != nil {
					t.Fatal(err)
				}
			}
			if i == 24 {
				if err := lt.store.DeleteRunner("r1"); err != nil {
					t.Fatal(err)
				}
				lt.runner("r1", "a", 42, "terminating")
			}
		}
		lt.wantLogged("Too many jobs left the lists", 1)
	})
	t.Run("canceled with incomplete lists", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		for id := range int64(2000) {
			lt.queued(id+1, "linux")
		}
		lt.api.onList = func(_ context.Context, _ string, list *JobList) { list.Incomplete = errListLimit }
		lt.poll()
		for id := range int64(2000) {
			lt.completed(id+1, 0, "cancelled")
		}
		polls := 0
		for ; lt.demand["linux"].Assigned > 0 && polls < 100; polls++ {
			lt.poll()
			lt.later(10 * time.Second)
		}
		if polls != 2000/maxLookups {
			t.Errorf("Expected the demand to be right after %d polls, got %d", 2000/maxLookups, polls)
		}
	})
	t.Run("deleted repository", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.queued(9000, "linux") // Its end must not wait for the others either
		for id := range int64(5000) {
			lt.queued(id+1, "linux")
			job := lt.api.jobs[id+1]
			job.Repository = "o/gone"
			lt.api.jobs[id+1] = job
			lt.api.getErrs[id+1] = ErrRepositoryNotFound
		}
		lt.runner("r1", "a", 42, "idle")
		lt.poll()
		clear(lt.api.jobs)
		lt.completed(9000, 42, "success")
		lt.poll()
		lt.wantEvents("9000 on 42 completed succeeded")
		if len(lt.api.gets) != 2 || len(lt.l.tracked) != 0 {
			t.Errorf("Expected one request for each repository, got %d, and %d tracked jobs", len(lt.api.gets), len(lt.l.tracked))
		}
	})
}

// The runner manager waits for the result of a job until a whole poll is over.
func TestListener_JobsChecked(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.runner("r1", "a", 42, "idle")
	lt.running(7, 42, "r1", "linux")
	now := time.Now()
	lt.l.now = func() time.Time { return now }
	lt.poll()
	first := now
	lt.completed(7, 42, "failure")
	lt.api.onGet = func(context.Context, int64) {
		if len(lt.checked) != 1 {
			t.Errorf("Expected no second call before the end of the poll, got %v", lt.checked)
		}
		now = now.Add(time.Second)
	}
	now = now.Add(time.Minute)
	second := now
	lt.poll()
	lt.wantEvents("7 on 42 started", "7 on 42 completed failed")
	if !slices.Equal(lt.checked, []time.Time{first, second}) {
		t.Errorf("Expected calls with the beginning of each poll, got %v", lt.checked)
	}

	lt.api.listErr = errServer
	if err := lt.l.poll(t.Context(), t.Context()); err == nil || len(lt.checked) != 2 {
		t.Errorf("Expected no call after a poll that failed, got %v, %v", lt.checked, err)
	}
}

// Only the runners whose job may have ended without arvm knowing it wait longer.
func TestListener_Unanswered(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	want := func(when string, runners ...string) {
		t.Helper()
		if lt.poll(); !slices.Equal(lt.unanswered, runners) {
			t.Errorf("%s: expected %q, got %q", when, runners, lt.unanswered)
		}
	}
	for id := range int64(3) {
		name := fmt.Sprintf("r%d", id+1)
		lt.runner(name, "a", 40+id, "busy")
		lt.running(id+1, 40+id, name, "linux")
	}
	want("all are listed")
	lt.queued(9, "linux")
	lt.poll()
	lt.completed(1, 40, "failure")
	lt.completed(2, 41, "failure")
	delete(lt.api.jobs, 9)
	lt.api.getErrs[1], lt.api.getErrs[9] = errServer, errServer
	want("a request fails", "r1")
	lt.wantEvents("1 on 40 started", "2 on 41 started", "3 on 42 started", "2 on 41 completed failed")
	lt.api.getErrs[1] = ErrRepositoryNotFound
	want("the repository is gone")
	lt.api.getErrs[1] = errServer
	want("it fails again", "r1")
	lt.running(1, 40, "r1", "linux")
	want("it is in the list again")
	lt.completed(1, 40, "failure")
	delete(lt.api.getErrs, 1)
	want("an answer")

	// Too many jobs for one poll
	for id := range int64(maxLookups + 1) {
		lt.runner(fmt.Sprintf("s%d", id), "a", 100+id, "busy")
		lt.running(100+id, 100+id, fmt.Sprintf("s%d", id), "linux")
	}
	lt.poll()
	for id := range int64(maxLookups + 1) {
		lt.completed(100+id, 100+id, "failure")
	}
	want("left out because of the limit", fmt.Sprintf("s%d", maxLookups))
	want("the rest")
}

func TestListener_Waits(t *testing.T) {
	ended := func(lt *listenerTest, id int64, ran time.Duration) {
		lt.completed(id, 42, "success")
		job := lt.api.jobs[id]
		// The clock of Gitea is wrong
		job.StartedAt = time.Now().Add(-1000 * time.Hour)
		job.CompletedAt = job.StartedAt.Add(ran)
		lt.api.jobs[id] = job
	}
	type step func(lt *listenerTest)
	queued := func(lt *listenerTest) { lt.queued(7, "linux") }
	running := func(lt *listenerTest) { lt.running(7, 42, "r1", "linux") }
	blocked := func(lt *listenerTest) { lt.api.jobs[7] = Job{ID: 7, Status: "waiting", Repository: "o/r", RunID: 5} }
	nothing := func(*listenerTest) {}
	outage := func(lt *listenerTest) { lt.api.listErr = errServer }
	over := func(lt *listenerTest) { lt.api.listErr = nil }
	both := func(steps ...step) step {
		return func(lt *listenerTest) {
			for _, s := range steps {
				s(lt)
			}
		}
	}
	incomplete := func(on bool) step {
		return func(lt *listenerTest) {
			lt.api.onList = func(_ context.Context, _ string, list *JobList) {
				if on {
					list.Incomplete = errListLimit
				}
			}
		}
	}
	only := func(incomplete string) step {
		return func(lt *listenerTest) {
			lt.api.onList = func(_ context.Context, status string, list *JobList) {
				if status == incomplete {
					list.Incomplete = errListLimit
				}
			}
		}
	}
	skipped := func(on bool) step {
		return func(lt *listenerTest) {
			lt.api.onList = func(_ context.Context, _ string, list *JobList) {
				if on {
					list.Skipped = []error{errTextTooLong}
				}
			}
		}
	}
	restart := func(lt *listenerTest) {
		now := lt.l.now
		lt.l = NewListener(lt.api, 10*time.Second, lt.pools, lt.store, lt, lt, lt.l.log)
		lt.l.now = now
	}
	// There is a poll after each step, and 10 seconds between two of them
	for name, tt := range map[string]struct {
		steps []step
		want  []string
	}{
		"waits":                                       {[]step{nothing, queued, nothing, running, nothing}, []string{"7 20s"}},
		"blocked first":                               {[]step{nothing, blocked, nothing, queued, running}, []string{"7 10s"}},
		"waits since before arvm":                     {[]step{queued, nothing, running}, nil},
		"runs since before arvm":                      {[]step{running}, nil},
		"restart":                                     {[]step{nothing, queued, restart, nothing, running}, nil},
		"restart while it runs":                       {[]step{nothing, queued, running, restart, nothing}, []string{"7 10s"}},
		"never seen waiting":                          {[]step{nothing, running}, []string{"7 0s"}},
		"never seen after an outage":                  {[]step{nothing, outage, both(over, running)}, nil},
		"never seen, incomplete list":                 {[]step{incomplete(true), both(incomplete(false), running)}, nil},
		"never seen, incomplete list of queued jobs":  {[]step{only(JobQueued), both(only(""), running)}, nil},
		"never seen, incomplete list of running jobs": {[]step{only(JobInProgress), both(only(""), running)}, nil},
		"never seen, skipped job":                     {[]step{skipped(true), both(skipped(false), running)}, []string{"7 0s"}},
		"half an outage": {[]step{nothing, func(lt *listenerTest) { lt.api.runningErr = errServer },
			func(lt *listenerTest) { lt.api.runningErr = nil; running(lt) }}, nil},
		"ends before its start": {[]step{nothing, queued, func(lt *listenerTest) { ended(lt, 7, -time.Second) }}, nil},
		"unknown end": {[]step{nothing, queued, func(lt *listenerTest) {
			running(lt)
			lt.eventErr = errServer
		}, func(lt *listenerTest) {
			delete(lt.api.jobs, 7)
			lt.eventErr = nil
		}}, nil},
		"outage":                    {[]step{nothing, queued, outage, nothing, both(over, running)}, []string{"7 30s"}},
		"appears during an outage":  {[]step{nothing, outage, queued, over, running}, []string{"7 10s"}},
		"canceled":                  {[]step{nothing, queued, func(lt *listenerTest) { lt.completed(7, 0, "cancelled") }, nothing}, nil},
		"short job":                 {[]step{nothing, queued, nothing, func(lt *listenerTest) { ended(lt, 7, 4*time.Second) }}, []string{"7 16s"}},
		"job longer than the polls": {[]step{nothing, queued, func(lt *listenerTest) { ended(lt, 7, time.Minute) }}, []string{"7 0s"}},
		"short job without times":   {[]step{nothing, queued, func(lt *listenerTest) { lt.completed(7, 42, "success") }}, nil},
		"given back":                {[]step{nothing, queued, running, queued, nothing, running}, []string{"7 10s"}},
		"another job with the ID": {[]step{nothing, queued, running, func(lt *listenerTest) {
			lt.api.jobs[7] = Job{ID: 7, Status: JobQueued, Labels: []string{"linux"}, Repository: "o/r", RunID: 6}
		}, nothing, func(lt *listenerTest) {
			lt.api.jobs[7] = Job{ID: 7, Status: JobInProgress, Labels: []string{"linux"}, Repository: "o/r", RunID: 6, RunnerID: 42, RunnerName: "r1"}
		}}, []string{"7 10s", "7 20s"}},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newListenerTest(t, giteaPool("a", "linux"))
			lt.runner("r1", "a", 42, "idle")
			now := time.Now()
			lt.l.now = func() time.Time { return now }
			for _, s := range tt.steps {
				s(lt)
				_ = lt.l.poll(t.Context(), t.Context())
				now = now.Add(10 * time.Second)
			}
			if !slices.Equal(lt.waited, tt.want) {
				t.Errorf("Expected %q, got %q", tt.want, lt.waited)
			}
		})
	}
}

// The answer about a job that is over can come late, which must not make its wait longer.
func TestListener_WaitsWithoutAnswer(t *testing.T) {
	for _, polls := range []int{0, 1, 3, 6} {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "idle")
		now := time.Now()
		lt.l.now = func() time.Time { return now }
		poll := func() {
			lt.poll()
			now = now.Add(time.Minute)
		}
		poll()
		lt.queued(7, "linux")
		poll()
		lt.completed(7, 42, "success")
		job := lt.api.jobs[7]
		job.StartedAt, job.CompletedAt = now.Add(-10*time.Second), now.Add(-5*time.Second)
		lt.api.jobs[7] = job
		lt.api.getErrs[7] = errServer
		for range polls {
			poll()
		}
		delete(lt.api.getErrs, 7)
		poll()
		if want := []string{"7 55s"}; !slices.Equal(lt.waited, want) {
			t.Errorf("%d polls without an answer: expected %q, got %q", polls, want, lt.waited)
		}
	}
}

// What arvm remembers about the waits has an end.
func TestListener_WaitsAreForgotten(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.poll()
	lt.queued(1, "linux")
	lt.queued(2, "linux")
	lt.queued(3, "linux")
	lt.poll()
	lt.completed(1, 0, "cancelled")
	delete(lt.api.jobs, 2)
	lt.api.getErrs[2] = ErrRepositoryNotFound
	lt.poll()
	lt.poll()
	if len(lt.l.waits) != 1 || lt.l.waits[3] == nil {
		t.Errorf("Expected only job 3 to be left, got %v", lt.l.waits)
	}

	// Beyond the limit, a job is not taken for one that did not wait
	lt.runner("r1", "a", 42, "idle")
	for id := int64(1000); len(lt.l.waits) < maxWaits; id++ {
		lt.l.waits[id], lt.l.tracked[id] = &wait{}, &trackedJob{}
	}
	now := time.Now()
	lt.l.now = func() time.Time { return now }
	update := func(running int64, queued ...int64) {
		var lists [2]JobList
		for _, id := range queued {
			lt.queued(id, "linux")
			lists[0].Jobs = append(lists[0].Jobs, lt.api.jobs[id])
		}
		if running != 0 {
			lt.running(running, 42, "r1", "linux")
			lists[1].Jobs = []Job{lt.api.jobs[running]}
		}
		lt.l.update(&lists[0], &lists[1])
		now = now.Add(10 * time.Second)
	}
	update(0, 4, 5)
	if len(lt.l.waits) > maxWaits {
		t.Errorf("Expected at most %d jobs, got %d", maxWaits, len(lt.l.waits))
	}
	for id := range lt.l.waits {
		if id >= 1000 {
			delete(lt.l.waits, id)
			delete(lt.l.tracked, id)
		}
	}
	update(4, 5)
	update(5, 6)
	if len(lt.waited) != 0 {
		t.Errorf("Expected no wait of jobs without room, got %q", lt.waited)
	}
	update(6)
	if want := []string{"6 10s"}; !slices.Equal(lt.waited, want) {
		t.Errorf("Expected %q once there is room, got %q", want, lt.waited)
	}
}

// A kept runner is not registered any more, so its ID is 0 like that of no runner.
func TestListener_KeptRunner(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.runner("r1", "a", 0, "kept")
	lt.running(7, 0, "", "linux")
	lt.poll()
	lt.wantEvents()
}

// keepsJobs fails to record that jobs left their runners.
type keepsJobs struct{ *listenerTest }

func (keepsJobs) JobGivenBack(string, types.JobEvent, bool) error { return errServer }

func TestListener_GivenBack(t *testing.T) {
	start := func(t *testing.T) *listenerTest {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.runner("r1", "a", 42, "busy")
		lt.runner("r2", "a", 43, "idle")
		lt.running(7, 42, "r1", "linux")
		lt.poll()
		return lt
	}
	const started, back = "7 on 42 started", "7 on 42 given back by r1"
	t.Run("waits again", func(t *testing.T) {
		lt := start(t)
		lt.queued(7, "linux")
		lt.poll()
		lt.poll()
		lt.wantEvents(started, back)
		lt.wantDemand(demands{"linux": {Assigned: 1}})
		lt.running(7, 42, "r1", "linux")
		lt.poll()
		lt.wantEvents(started, back, started)
	})
	t.Run("recording fails", func(t *testing.T) {
		lt := start(t)
		lt.queued(7, "linux")
		lt.eventErr = errServer
		lt.poll()
		lt.eventErr = nil
		lt.poll()
		lt.wantEvents(started, back)
	})
	t.Run("waits again but is not listed", func(t *testing.T) {
		lt := start(t)
		lt.queued(7, "linux")
		lt.api.hidden[7] = true
		lt.poll()
		lt.wantEvents(started, back)
		lt.wantDemand(demands{"linux": {Assigned: 1}})
	})
	t.Run("has another runner", func(t *testing.T) {
		lt := start(t)
		lt.running(7, 43, "r2", "linux")
		lt.poll()
		lt.wantEvents(started, back, "7 on 43 started")
	})
	t.Run("has a runner that is not arvm's", func(t *testing.T) {
		lt := start(t)
		lt.running(7, 99, "other", "linux")
		lt.poll()
		lt.wantEvents(started, back)
		lt.wantDemand(demands{})
	})
	t.Run("completed on another runner", func(t *testing.T) {
		lt := start(t)
		lt.completed(7, 43, "success")
		lt.poll()
		lt.wantEvents(started, back, "7 on 43 completed succeeded")
	})
	// Completing it on its old runner would end the runner's next job
	t.Run("canceled while it waited", func(t *testing.T) {
		lt := start(t)
		lt.completed(7, 0, "cancelled")
		lt.running(8, 42, "r1", "linux")
		lt.poll()
		lt.poll()
		lt.wantEvents(started, "8 on 42 started", back, "8 on 42 started")
	})
	t.Run("canceled while it waited, recording fails", func(t *testing.T) {
		lt := start(t)
		lt.completed(7, 0, "cancelled")
		lt.eventErr = errServer
		lt.poll()
		lt.eventErr = nil
		lt.poll()
		lt.wantEvents(started, back)
	})
	t.Run("runner has another job", func(t *testing.T) {
		lt := start(t)
		lt.queued(7, "linux")
		lt.running(8, 42, "r1", "linux")
		lt.poll()
		lt.wantEvents(started, back, "8 on 42 started")
	})
	// Gitea was installed again, so that the IDs stand for others
	t.Run("same IDs", func(t *testing.T) {
		lt := start(t)
		lt.runner("new", "a", 42, "idle")
		lt.running(7, 42, "new", "linux")
		lt.poll()
		lt.wantEvents(started, started)
	})
	t.Run("same ID with labels of no pool after a restart", func(t *testing.T) {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.storeJob(7, "r1")
		lt.queued(7, "windows")
		lt.poll()
		lt.wantEvents("7 on 0 given back by r1")
		if len(lt.l.tracked) != 0 {
			t.Error("Expected the job not to be tracked")
		}
	})
	// The runner that a job had was deleted, so that nothing says which ID it had
	restarted := func(t *testing.T) *listenerTest {
		lt := newListenerTest(t, giteaPool("a", "linux"))
		lt.storeJob(7, "r1")
		lt.runner("r2", "a", 43, "idle")
		return lt
	}
	const left = "7 on 0 given back by r1"
	t.Run("has another runner after a restart", func(t *testing.T) {
		lt := restarted(t)
		lt.running(7, 43, "r2", "linux")
		lt.eventErr = errServer
		lt.poll()
		lt.eventErr = nil
		lt.poll()
		lt.wantEvents(left, "7 on 43 started")
		lt.wantDemand(demands{"linux": {Assigned: 1, Running: 1}})
	})
	t.Run("waits again after a restart", func(t *testing.T) {
		lt := restarted(t)
		lt.queued(7, "linux")
		lt.poll()
		lt.wantEvents(left)
		lt.wantDemand(demands{"linux": {Assigned: 1}})
	})
	t.Run("completed on another runner after a restart", func(t *testing.T) {
		lt := restarted(t)
		lt.completed(7, 43, "success")
		lt.l.jobs = keepsJobs{lt}
		lt.poll()
		lt.wantEvents() // Otherwise the job would have two records
		lt.l.jobs = lt
		lt.poll()
		lt.wantEvents(left, "7 on 43 completed succeeded")
	})
	t.Run("has the runner whose ID was not known", func(t *testing.T) {
		lt := restarted(t)
		lt.runner("r1", "a", 42, "busy")
		lt.running(7, 42, "r1", "linux")
		job := lt.api.jobs[7]
		known := job
		known.RunnerID = 0
		if lt.l.hasLeft(&trackedJob{stored: true, runner: "r1", job: known}, job) {
			t.Error("Expected the job to be on the same runner")
		}
	})
	// These may be about the runner that is gone
	t.Run("may not have moved", func(t *testing.T) {
		lt := restarted(t)
		lt.running(7, 42, "", "linux")
		lt.poll()
		lt.wantEvents()
		lt.completed(7, 0, "cancelled")
		lt.poll()
		lt.wantEvents("7 on 0 completed canceled")
	})
	// Gitea was installed again
	for name, change := range map[string]func(job *Job){
		"run":         func(job *Job) { job.RunID = 3 },
		"unknown run": func(job *Job) { job.RunID = 0 },
		"repository":  func(job *Job) { job.Repository = "o/other" },
	} {
		t.Run("same ID in another "+name, func(t *testing.T) {
			lt := start(t)
			lt.running(7, 43, "r2", "linux")
			job := lt.api.jobs[7]
			change(&job)
			lt.api.jobs[7] = job
			lt.poll()
			lt.wantEvents(started, back+", record kept", "7 on 43 started")
			lt.wantDemand(demands{"linux": {Assigned: 1, Running: 1}})
		})
		t.Run("same ID in another "+name+" after a restart", func(t *testing.T) {
			lt := restarted(t)
			lt.running(7, 43, "r2", "linux")
			job := lt.api.jobs[7]
			change(&job)
			lt.api.jobs[7] = job
			lt.poll()
			want := []string{"7 on 43 started"}
			if name == "run" { // Otherwise it can be the same job
				want = []string{left + ", record kept", "7 on 43 started"}
			}
			lt.wantEvents(want...)
			lt.wantDemand(demands{"linux": {Assigned: 1, Running: 1}})
		})
	}
	// The result of a job that arvm never had must not go to the record of another one
	t.Run("same ID in another run, completed on a runner that is not arvm's", func(t *testing.T) {
		for _, restart := range []bool{false, true} {
			lt, want := start(t), []string{started, back + ", record kept"}
			if restart {
				lt, want = restarted(t), []string{left + ", record kept"}
			}
			lt.completed(7, 99, "success")
			job := lt.api.jobs[7]
			job.RunID = 3
			lt.api.jobs[7] = job
			lt.poll()
			lt.poll()
			lt.wantEvents(want...)
			if len(lt.l.tracked) != 0 {
				t.Error("Expected the job not to be tracked")
			}
		}
	})
	// The IDs of the runners start again too
	t.Run("same ID in another run, completed on a runner with the same ID", func(t *testing.T) {
		lt := start(t)
		lt.completed(7, 42, "success")
		job := lt.api.jobs[7]
		job.RunID = 3
		lt.api.jobs[7] = job
		lt.poll()
		lt.poll()
		lt.wantEvents(started, back+", record kept")
	})
	t.Run("same ID in another run, completed on another runner of arvm", func(t *testing.T) {
		lt := start(t)
		lt.completed(7, 43, "success")
		job := lt.api.jobs[7]
		job.RunID = 3
		lt.api.jobs[7] = job
		lt.poll()
		lt.wantEvents(started, back+", record kept", "7 on 43 completed succeeded")
	})
}

func TestJob_Same(t *testing.T) {
	job := Job{ID: 7, Repository: "o/r", RunID: 5}
	for _, tt := range []struct {
		a, b Job
		want bool
	}{
		{job, job, true},
		{job, Job{ID: 7, Repository: "o/r", RunID: 6}, false},
		{job, Job{ID: 7, Repository: "o/s", RunID: 5}, false},
		{Job{ID: 7, Repository: "o/r"}, Job{ID: 7, Repository: "o/r"}, false},
		{Job{ID: 7, RunID: 5}, Job{ID: 7, RunID: 5}, false},
	} {
		if got := tt.a.same(tt.b); got != tt.want {
			t.Errorf("%+v and %+v: expected %t, got %t", tt.a, tt.b, tt.want, got)
		}
	}
	// A renamed repository or an unknown run is no sure sign of another job
	for runs, want := range map[[2]int64]bool{{5, 6}: true, {5, 5}: false, {0, 5}: false, {5, 0}: false} {
		if got := (Job{Repository: "o/r", RunID: runs[0]}).replacedBy(Job{Repository: "o/s", RunID: runs[1]}); got != want {
			t.Errorf("%v: expected %t, got %t", runs, want, got)
		}
	}
}

func TestListener_SlowLookups(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	for id := range int64(5) {
		name := fmt.Sprintf("r%d", id)
		lt.runner(name, "a", 42+id, "busy")
		lt.running(id+1, 42+id, name, "linux")
	}
	for id := range int64(10) {
		lt.queued(id+10, "linux")
	}
	lt.poll()
	for id := range lt.api.jobs {
		lt.api.hidden[id] = true
	}
	lt.completed(5, 46, "success")
	synctest.Test(t, func(t *testing.T) {
		lt.api.onGet = func(ctx context.Context, id int64) {
			if id != 5 && id != 15 {
				<-ctx.Done()
			}
		}
		lt.l.wake = make(chan struct{}, 1)
		start := time.Now()
		poll := func() {
			if err := lt.l.poll(context.Background(), context.Background()); err != nil {
				t.Error(err)
			}
		}
		poll()
		if took := time.Since(start); took > 2*lookupsTimeout {
			t.Errorf("Expected the requests to end after %s, took %s", 2*lookupsTimeout, took)
		}
		poll()
		for _, id := range []int64{1, 2, 3, 4, 5, 10, 11, 12, 13, 14, 15} {
			if !slices.Contains(lt.api.gets, id) {
				t.Errorf("Expected each job to have its turn, but %d had none in %v", id, lt.api.gets)
			}
		}
	})
	if !slices.Contains(lt.events, "5 on 46 completed succeeded") {
		t.Errorf("Expected the end of job 5, got %q", lt.events)
	}
}

// Runners that are being created must not end with the listener.
func TestListener_RunnerContext(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checked := make(chan struct{}, 10)
	lt.onConverge = func() { checked <- struct{}{} }
	if err := lt.l.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-checked
	lt.l.Stop()
	if err := lt.runnerCtx.Err(); err != nil {
		t.Errorf("Expected the context of the runners to go on, got %v", err)
	}
	cancel()
	if lt.runnerCtx.Err() == nil {
		t.Error("Expected the context of the runners to end with that of Start")
	}
}

// world is a simple Gitea server with runners, and a stand-in for the runner manager.
type world struct {
	*listenerTest
	*creator
	rnd     *rand.Rand
	jobOf   map[int64]int64 // By the ID of the runner
	dead    map[int64]bool
	ends    map[int64]int
	overrun map[int64]int // How many newer jobs started before a waiting one
}

func (w *world) set(name, state string, job int64) {
	if _, err := w.store.DB().Exec("UPDATE runners SET state = ?, current_job_id = ? WHERE id = ?", state, sql.NullInt64{Int64: job, Valid: job != 0}, name); err != nil {
		w.Fatal(err)
	}
}

func (w *world) event(event types.JobEvent, name string) (*store.Runner, bool) {
	r, err := w.store.GetRunnerByProviderID("gitea", event.RunnerID)
	if err != nil || r == nil {
		w.Fatalf("%s of an unknown runner: %+v, %v", name, event, err)
	}
	return r, r.CurrentJobID.Int64 == event.RequestID
}

func (w *world) JobStarted(event types.JobEvent) error {
	if r, _ := w.event(event, "start"); r.State == "idle" {
		w.set(r.ID, "busy", event.RequestID)
	}
	return nil
}

func (w *world) JobsChecked(time.Time, []string) {}

func (w *world) JobGivenBack(_ string, event types.JobEvent, _ bool) error {
	if r, same := w.event(event, "return"); same {
		w.set(r.ID, "idle", 0)
	}
	return nil
}

func (w *world) JobCompleted(_ context.Context, event types.JobEvent) error {
	if r, _ := w.store.GetRunnerByProviderID("gitea", event.RunnerID); r == nil {
		return nil // It was idle, and deleted before the end of its job was noticed
	}
	r, same := w.event(event, "end")
	if r.CurrentJobID.Valid && !same {
		return nil
	}
	if job := w.jobOf[event.RunnerID]; job != 0 {
		w.Errorf("The runner %d was deleted at the end of job %d, but has job %d", event.RunnerID, event.RequestID, job)
	}
	return w.store.DeleteRunner(r.ID)
}

// step lets Gitea and its runners do something.
func (w *world) step(create bool) {
	if create {
		for range w.rnd.IntN(4) {
			label := "a"
			if w.rnd.IntN(4) == 0 {
				label = "z"
			}
			w.queued(int64(len(w.api.jobs)+1), label)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(w.api.jobs)) {
		job := w.api.jobs[id]
		switch {
		case job.Status == JobQueued && w.rnd.IntN(60) == 0:
			w.completed(id, 0, "cancelled")
		case job.Status == JobInProgress && w.rnd.IntN(60) == 0: // Given back, and the runner is gone
			delete(w.jobOf, job.RunnerID)
			w.dead[job.RunnerID] = true
			w.queued(id, job.Labels...)
		case job.Status == JobInProgress && w.rnd.IntN(20) == 0: // Being canceled
			w.api.hidden[id] = true
		case job.Status == JobInProgress && w.ends[id] <= 0:
			delete(w.jobOf, job.RunnerID)
			w.dead[job.RunnerID] = true
			delete(w.api.hidden, id)
			w.completed(id, job.RunnerID, "success")
		}
		w.ends[id]--
	}

	runners, err := w.store.ListRunners("", "")
	if err != nil {
		w.Fatal(err)
	}
	if len(runners) > 3 {
		w.Errorf("Expected at most 3 runners, got %d", len(runners))
	}
	for _, r := range runners {
		id := r.GitHubRunnerID.Int64
		if w.dead[id] {
			// Like the check of idle runners. A busy one is kept until its job ends
			if r.State == "idle" && w.rnd.IntN(3) == 0 {
				_ = w.store.DeleteRunner(r.ID)
			}
			continue
		}
		if w.jobOf[id] != 0 || w.rnd.IntN(3) == 0 {
			continue
		}
		for _, jobID := range slices.Sorted(maps.Keys(w.api.jobs)) {
			if job := w.api.jobs[jobID]; job.Status == JobQueued && job.Labels[0] == r.PoolID {
				w.running(jobID, id, r.Name, job.Labels...)
				w.jobOf[id], w.ends[jobID] = jobID, 1+w.rnd.IntN(5)
				for old, job := range w.api.jobs {
					if old < jobID && job.Status == JobQueued {
						w.overrun[old]++
					}
				}
				break
			}
		}
	}
}

// Whatever happens, no runner is deleted during a job, no job waits forever, and none
// is overtaken by many others.
func TestListener_Random(t *testing.T) {
	for seed := range uint64(5) {
		lt := newListenerTest(t, giteaPool("a", "a"), giteaPool("z", "z"))
		w := &world{
			listenerTest: lt, creator: &creator{lt: lt}, rnd: rand.New(rand.NewPCG(seed, 0)),
			jobOf: map[int64]int64{}, dead: map[int64]bool{}, ends: map[int64]int{}, overrun: map[int64]int{},
		}
		lt.l.jobs = w
		lt.useDispatcher(3, w.creator)
		lt.api.onList = func(_ context.Context, _ string, list *JobList) {
			if w.rnd.IntN(4) == 0 {
				list.Incomplete = errListLimit
				list.Jobs = slices.DeleteFunc(list.Jobs, func(Job) bool { return w.rnd.IntN(3) == 0 })
			}
		}
		done := func() bool {
			for _, job := range lt.api.jobs {
				if job.Status != JobCompleted {
					return false
				}
			}
			runners, _ := lt.store.ListRunners("", "")
			// Runners whose job was canceled wait for the next one
			return !slices.ContainsFunc(runners, func(r *store.Runner) bool { return r.State != "idle" })
		}
		for i := 0; i < 100 || !done(); i++ {
			if i == 3000 {
				t.Fatalf("Seed %d: some jobs never end:\n%+v", seed, lt.api.jobs)
			}
			w.step(i < 100)
			clear(lt.api.getErrs)
			for id := range lt.api.jobs {
				if w.rnd.IntN(4) == 0 {
					lt.api.getErrs[id] = errServer
				}
			}
			lt.api.listErr = nil
			if w.rnd.IntN(10) == 0 {
				lt.api.listErr = errServer
			}
			_ = lt.l.poll(t.Context(), t.Context())
			lt.l.converge(t.Context(), t.Context())
			lt.later(10 * time.Second)
		}
		most := 0
		for _, n := range w.overrun {
			most = max(most, n)
		}
		if most > 8 {
			t.Errorf("Seed %d: a job was overtaken by %d newer ones", seed, most)
		}
		t.Logf("Seed %d: %d jobs, %d runners, overtaken by at most %d", seed, len(lt.api.jobs), len(w.created), most)
	}
}

// arvm can have no record of the runners any more, for example after it was stopped for
// long. Jobs of a repository that is gone must then not use up the requests of each poll.
func TestListener_RepositoryAndRunnersGone(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	const gone = 3 * maxLookups
	var want []string
	for id := range int64(gone) {
		lt.storeJob(id+1, fmt.Sprintf("r%d", id+1))
		lt.api.getErrs[id+1] = ErrRepositoryNotFound
		want = append(want, fmt.Sprintf("%d on 0 completed", id+1))
	}
	// Its runner is still known, so the job can still run
	lt.runner("r900", "a", 90, "busy")
	lt.storeJob(900, "r900")
	lt.api.getErrs[900] = ErrRepositoryNotFound
	lt.api.busy = true
	// A job of another repository that ended while arvm was stopped
	lt.runner("r1000", "a", 100, "busy")
	job := &store.Job{Provider: config.ProviderGitea, GitHubJobID: 1000, PoolID: "a", Status: "in_progress", QueuedAt: time.Now()}
	job.Repository.String, job.Repository.Valid = "o/other", true
	job.RunnerID.String, job.RunnerID.Valid = "r1000", true
	if err := lt.store.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	if err := lt.store.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	lt.api.jobs[1000] = Job{ID: 1000, Status: JobCompleted, Conclusion: "success", Repository: "o/other", RunnerID: 100}

	// Until the end can be recorded, the jobs stay
	lt.eventErr = errServer
	lt.poll()
	if n := len(lt.l.tracked); n != gone+2 {
		t.Errorf("Expected all %d jobs to be tracked, got %d", gone+2, n)
	}
	lt.eventErr = nil

	lt.later(time.Second)
	lt.poll()
	slices.Sort(lt.events)
	want = append(want, "1000 on 100 completed succeeded")
	slices.Sort(want)
	lt.wantEvents(want...)
	if len(lt.l.tracked) != 1 || lt.l.tracked[900] == nil {
		t.Errorf("Expected only the job of the known runner to be tracked, got %d jobs", len(lt.l.tracked))
	}
	lt.wantLogged("Completed jobs without a result", 1)
	lt.wantLogged(`"jobs":300`, 1)
	if n := len(lt.api.gets); n > maxLookups+5 {
		t.Errorf("Expected few requests after the first poll, got %d", n)
	}
}

// A busy runner does not take the next job, so it must not count as free when one place
// is left.
func TestListener_PlacesWithBusyRunner(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "a"), giteaPool("z", "z"))
	c := &creator{lt: lt, next: 10}
	lt.useDispatcher(2, c)
	lt.runner("r1", "z", 1, "busy")
	lt.running(1, 1, "r1", "z")
	for i, label := range []string{"z", "a", "a"} {
		lt.queued(int64(i+2), label)
	}
	lt.poll()
	if !slices.Equal(c.created, []string{"z"}) {
		t.Errorf("Expected the last place for the oldest waiting job, which is for z, got %q", c.created)
	}
}

func TestListener_ForgetsOldestFirst(t *testing.T) {
	const batch, excess = 6000, 2*6000 - maxMissing
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.api.onGet = func(_ context.Context, id int64) {
		lt.api.mu.Lock()
		defer lt.api.mu.Unlock()
		lt.api.getErrs[id] = errServer
	}
	// The first jobs to leave have the higher IDs
	for _, first := range []int64{10001, 1} {
		for id := range int64(batch) {
			lt.queued(first+id, "linux")
		}
		lt.poll()
		lt.later(10 * time.Second)
		clear(lt.api.jobs)
	}
	lt.poll()
	kept := map[bool]int{} // By whether the job left first
	for id := range lt.l.tracked {
		kept[id > 10000]++
	}
	if kept[true] != batch-excess || kept[false] != batch {
		t.Errorf("Expected %d of the jobs that left first and %d others, got %d and %d", batch-excess, batch, kept[true], kept[false])
	}
}

// The job that waits the longest for an answer comes first, whether arvm asked for it or
// had no request left.
func TestListener_LookupOrder(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	start := time.Now().Add(-time.Hour)
	at := func(minute int) time.Time { return start.Add(time.Duration(minute) * time.Minute) }
	for id, times := range map[int64]struct{ missing, asked time.Time }{
		1: {at(10), at(50)},
		2: {at(40), time.Time{}},
		3: {at(20), time.Time{}},
		4: {at(10), at(30)},
		5: {at(55), at(5)}, // It was in a list again in between
	} {
		lt.l.tracked[id] = &trackedJob{job: Job{ID: id, Repository: "o/r"}, missing: times.missing, asked: times.asked}
	}
	_, others := lt.l.update(&JobList{}, &JobList{})
	var got []int64
	for _, m := range others {
		got = append(got, m.id)
	}
	if want := []int64{3, 4, 2, 1, 5}; !slices.Equal(got, want) {
		t.Errorf("Expected the order %v, got %v", want, got)
	}
}

// The runner manager can delete a runner while arvm asks for its job. If the repository is
// gone too, the job is completed, so that there is nothing more to warn of or to ask for.
func TestListener_RunnerDeletedDuringLookup(t *testing.T) {
	lt := newListenerTest(t, giteaPool("a", "linux"))
	lt.runner("r1", "a", 42, "busy")
	lt.storeJob(7, "r1")
	lt.api.getErrs[7] = ErrRepositoryNotFound
	lt.api.onGet = func(context.Context, int64) {
		if err := lt.store.DeleteRunner("r1"); err != nil {
			t.Error(err)
		}
	}
	lt.poll()
	lt.wantEvents("7 on 42 completed")
	lt.wantLogged("Cannot tell whether", 0)
	if n := lt.api.runnerGets; n != 0 {
		t.Errorf("Expected no request for the runner, got %d", n)
	}
}

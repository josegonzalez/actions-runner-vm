package gitea

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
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
	lists   int
	listErr error
	// onList can change a list or wait
	onList func(ctx context.Context, status string, list *JobList)
	jits   [][]string
}

func (f *fakeAPI) ListJobs(ctx context.Context, status string) (*JobList, error) {
	f.mu.Lock()
	f.lists++
	list, err, onList := &JobList{}, f.listErr, f.onList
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

func (f *fakeAPI) GetJob(_ context.Context, repository string, id int64) (*Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, id)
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
	store *store.Store
	log   *bytes.Buffer

	mu        sync.Mutex
	demand    map[string]dispatcher.Demand // By the labels of the group
	converges int
	events    []string
	last      types.JobEvent
	eventErr  error
	// onConverge may wait
	onConverge func()
}

func (lt *listenerTest) Converge(_ context.Context, g pool.Group, demand dispatcher.Demand, _ types.JITConfigurer) error {
	lt.mu.Lock()
	lt.converges++
	lt.demand[strings.Join(g.Labels, ",")] = demand
	onConverge := lt.onConverge
	lt.mu.Unlock()
	if onConverge != nil {
		onConverge()
	}
	return nil
}

func (lt *listenerTest) JobStarted(event types.JobEvent) error {
	return lt.event(event, "started")
}

func (lt *listenerTest) JobCompleted(_ context.Context, event types.JobEvent) error {
	return lt.event(event, "completed "+event.Result)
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
	lt.l = NewListener(lt.api, 10*time.Second, pool.NewManager(pools, s, log), s, lt, lt, log)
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
	if err := lt.store.CreateJob(job); err != nil {
		lt.Fatal(err)
	}
	job.RunnerID.String, job.RunnerID.Valid = runner, true
	if err := lt.store.UpdateJob(job); err != nil {
		lt.Fatal(err)
	}
}

func (lt *listenerTest) queued(id int64, labels ...string) {
	lt.api.jobs[id] = Job{ID: id, Status: JobQueued, Labels: labels, Repository: "o/r"}
}

func (lt *listenerTest) running(id, runnerID int64, runnerName string, labels ...string) {
	lt.api.jobs[id] = Job{ID: id, Status: JobInProgress, Labels: labels, Repository: "o/r", RunnerID: runnerID, RunnerName: runnerName}
}

// completed ends a job as Gitea does, which forgets the name of its runner.
func (lt *listenerTest) completed(id, runnerID int64, conclusion string) {
	lt.api.jobs[id] = Job{ID: id, Status: JobCompleted, Conclusion: conclusion, Repository: "o/r", RunnerID: runnerID}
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
		{"failed runner", []config.PoolConfig{linux}, func(lt *listenerTest) {
			lt.runner("r1", "a", 42, "failed")
			lt.running(1, 42, "r1", "linux")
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
	lt.poll()
	lt.poll()
	lt.wantDemand(demands{})
	lt.wantLogged("No Gitea pool has the labels of a job", 1)
	lt.wantLogged("\x1b", 0)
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
	if len(lt.api.gets) != maxLookups || lt.api.gets[0] != 500 {
		t.Errorf("Expected %d requests, starting with the job of a runner, got %d: %v", maxLookups, len(lt.api.gets), lt.api.gets)
	}
	lt.later(time.Minute)
	lt.poll()
	asked := map[int64]bool{}
	for _, id := range lt.api.gets {
		asked[id] = true
	}
	if len(asked) != 151 {
		t.Errorf("Expected all jobs to have their turn, got %d", len(asked))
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

package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const giteaToken = "0123456789abcdef0123456789abcdef01234567"

// giteaFile is what gitea.Client.Register returns as the .runner file.
func giteaFile(id int64, name string) string {
	return fmt.Sprintf("{\n  \"id\": %d,\n  \"uuid\": \"u\",\n  \"name\": %q,\n  \"token\": %q,\n  \"ephemeral\": true\n}\n", id, name, giteaToken)
}

// fakeGitea has runners and jobs like a Gitea server. The hooks may be nil.
type fakeGitea struct {
	calls *callLog

	mu       sync.Mutex
	runners  map[int64]*gitea.Runner
	disabled map[int64]bool
	jobs     map[int64]gitea.Job

	onGet     func(id int64) error
	onDisable func(id int64) error
	onDelete  func(id int64) error
	onGetJob  func(id int64) (*gitea.Job, error)
	// onList gets the number of the list, starting with 1
	onList func(ctx context.Context, n int, list *gitea.JobList) error
	lists  int
}

func newFakeGitea(calls *callLog) *fakeGitea {
	return &fakeGitea{calls: calls, runners: map[int64]*gitea.Runner{}, disabled: map[int64]bool{}, jobs: map[int64]gitea.Job{}}
}

func (g *fakeGitea) add(id int64, name, status string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.runners[id] = &gitea.Runner{ID: id, Name: name, Status: status, Ephemeral: true}
}

func (g *fakeGitea) has(id int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.runners[id] != nil
}

func (g *fakeGitea) GetRunner(_ context.Context, id int64) (*gitea.Runner, error) {
	g.calls.add(fmt.Sprintf("get %d", id))
	if g.onGet != nil {
		if err := g.onGet(id); err != nil {
			return nil, err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if r := g.runners[id]; r != nil {
		runner := *r
		return &runner, nil
	}
	return nil, fmt.Errorf("failed to get Gitea runner %d: %w", id, gitea.ErrNotFound)
}

func (g *fakeGitea) DisableRunner(_ context.Context, id int64) error {
	g.calls.add(fmt.Sprintf("disable %d", id))
	if g.onDisable != nil {
		if err := g.onDisable(id); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runners[id] == nil {
		return gitea.ErrNotFound
	}
	g.disabled[id] = true
	return nil
}

func (g *fakeGitea) DeleteRunner(ctx context.Context, id int64) error {
	g.calls.add(fmt.Sprintf("unregister %d", id))
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.onDelete != nil {
		if err := g.onDelete(id); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.runners, id)
	return nil
}

func (g *fakeGitea) GetJob(_ context.Context, _ string, id int64) (*gitea.Job, error) {
	g.calls.add(fmt.Sprintf("job %d", id))
	if g.onGetJob != nil {
		return g.onGetJob(id)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if job, ok := g.jobs[id]; ok {
		return &job, nil
	}
	return nil, gitea.ErrNotFound
}

func (g *fakeGitea) ListJobs(ctx context.Context, status string) (*gitea.JobList, error) {
	g.calls.add("list " + status)
	g.mu.Lock()
	g.lists++
	n, list := g.lists, &gitea.JobList{}
	for _, job := range g.jobs {
		if job.Status == status {
			list.Jobs = append(list.Jobs, job)
		}
	}
	g.mu.Unlock()
	if g.onList != nil {
		if err := g.onList(ctx, n, list); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// jit registers runner 42 like the client does.
func (g *fakeGitea) jit(_ context.Context, name string) (*types.JITConfig, error) {
	g.calls.add("register")
	g.add(42, name, "offline")
	return &types.JITConfig{RunnerID: 42, Encoded: giteaFile(42, name), Secrets: []string{giteaToken}}, nil
}

// giteaTest is a manager with a GitHub and a Gitea client. All pools use Gitea unless
// a test changes that.
type giteaTest struct {
	*tracked
	g *fakeGitea
}

func newGiteaTest(t *testing.T) *giteaTest {
	t.Helper()
	tt := newTracked(t)
	gt := &giteaTest{tracked: tt, g: newFakeGitea(tt.b.calls)}
	gt.usePool(config.ProviderGitea, 10)
	gt.replaceManager(Providers{GitHub: tt.gh, Gitea: gt.g})
	return gt
}

// testGitea runs f in fake time, see testConnection.
func testGitea(t *testing.T, f func(t *testing.T, gt *giteaTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.s.DB().SetMaxOpenConns(1)
		f(t, gt)
	})
}

// replaceManager replaces the manager by one that has nothing in memory.
func (gt *giteaTest) replaceManager(providers Providers) {
	gt.m = NewManager(gt.s, gt.b, providers, gt.m.poolMgr, Options{RunnerVersion: "9.9.9", GiteaRunnerVersion: "6.6.6"}, gt.m.log)
	gt.m.connectInterval = time.Millisecond
	if gt.m.gitea != nil {
		gt.m.gitea.settle = 5 * time.Millisecond
	}
}

func (gt *giteaTest) usePool(provider string, maxRunners int) {
	gt.m.poolMgr = pool.NewManager([]config.PoolConfig{
		{Name: "test-pool", Provider: provider, Backend: "test-backend", MaxRunners: maxRunners, Labels: []string{"linux"}, Instance: config.InstanceConfig{User: config.DefaultUser}},
	}, gt.s, gt.m.log)
}

// store adds a runner with an instance and an ID at its provider.
func (gt *giteaTest) store(name, provider string, id int64, state State, age time.Duration) {
	gt.Helper()
	gt.add(name, state, true, age)
	if _, err := gt.s.DB().Exec("UPDATE runners SET provider = ?, github_runner_id = ? WHERE id = ?", provider, id, name); err != nil {
		gt.Fatal(err)
	}
}

// both adds a runner to arvm and Gitea.
func (gt *giteaTest) both(name string, id int64, state State, status string, age time.Duration) {
	gt.Helper()
	gt.store(name, config.ProviderGitea, id, state, age)
	gt.g.add(id, name, status)
}

func (gt *giteaTest) startGitea(ctx context.Context) string {
	gt.Helper()
	id, err := gt.m.CreateRunner(ctx, "test-pool", gt.g.jit)
	if err != nil {
		gt.Fatal(err)
	}
	return id
}

func (gt *giteaTest) failGiteaStart() {
	gt.b.results = map[string]*types.ExecResult{giteaStartScript: {ExitCode: 1, Stderr: "connection lost"}}
}

func (gt *giteaTest) wantDisabled(id string, want bool) {
	gt.Helper()
	r, err := gt.s.GetRunner(id)
	if err != nil || r == nil || r.Disabled != want {
		gt.Errorf("Expected disabled=%v, got %+v, %v", want, r, err)
	}
}

func (gt *giteaTest) wantUsage(serving, active int) {
	gt.Helper()
	usage, err := gt.m.poolMgr.GetUsage("test-pool")
	if err != nil || usage != (pool.Usage{Serving: serving, Active: active}) {
		gt.Errorf("Expected serving=%d active=%d, got %+v, %v", serving, active, usage, err)
	}
}

func (gt *giteaTest) jobs() []*store.Job {
	gt.Helper()
	jobs, err := gt.s.ListJobs(time.Now().Add(-24*time.Hour), "")
	if err != nil {
		gt.Fatal(err)
	}
	slices.SortFunc(jobs, func(a, b *store.Job) int { return int(a.ID - b.ID) })
	return jobs
}

func (gt *giteaTest) jobStarted(id, runnerID int64, runnerName string) {
	gt.Helper()
	if err := gt.m.JobStarted(types.JobEvent{Provider: "gitea", RequestID: id, RunnerID: runnerID, RunnerName: runnerName, Repository: "o/r"}); err != nil {
		gt.Error(err)
	}
}

func (gt *giteaTest) jobCompleted(id, runnerID int64, runnerName string) {
	gt.Helper()
	if err := gt.m.JobCompleted(context.Background(), types.JobEvent{Provider: "gitea", RequestID: id, RunnerID: runnerID, RunnerName: runnerName, Result: "succeeded"}); err != nil {
		gt.Error(err)
	}
	gt.m.wg.Wait()
}

func TestGitea_Start(t *testing.T) {
	gt := newGiteaTest(t)
	id := gt.startGitea(context.Background())
	gt.m.wg.Wait()
	gt.want(id, StateIdle, true)
	if len(gt.b.execs) != 4 {
		t.Fatalf("Expected commands for the user, the runner, its owner and the start, got %d", len(gt.b.execs))
	}
	install, start := gt.b.execs[1], gt.b.execs[3]
	if want := []string{"bash", "-c", giteaInstallScript, "install", "6.6.6", "", "runner"}; !slices.Equal(install.cmd, want) {
		t.Errorf("Unexpected install command: %q", install.cmd)
	}
	if want := []string{"bash", "-c", giteaStartScript, "start", "", "runner", "", "container"}; !slices.Equal(start.cmd, want) {
		t.Errorf("Unexpected start command: %q", start.cmd)
	}
	if want := giteaFile(42, gt.m.Get(id).Name); start.stdin != want {
		t.Errorf("Expected the .runner file on stdin, got %q", start.stdin)
	}
	gt.wantUsage(1, 1)
}

func TestGitea_InstallFails(t *testing.T) {
	gt := newGiteaTest(t)
	gt.b.results = map[string]*types.ExecResult{giteaInstallScript: {ExitCode: 1, Stderr: "sha256sum: WARNING: 1 computed checksum did NOT match"}}
	id := gt.startGitea(context.Background())
	gt.m.wg.Wait()
	gt.want(id, StateFailed, false)
	gt.wantCalls("register", 0)
}

func TestGitea_RunnerExists(t *testing.T) {
	missing, status := errors.New("404 page not found"), errors.New("status 500")
	for _, tt := range []struct {
		name   string
		change func(g *fakeGitea)
		kept   bool
	}{
		{"exists", func(*fakeGitea) {}, true},
		{"confirmed 404", func(g *fakeGitea) { delete(g.runners, 42) }, false},
		{"plain 404", func(g *fakeGitea) { g.onGet = func(int64) error { return missing } }, true},
		{"error", func(g *fakeGitea) { g.onGet = func(int64) error { return status } }, true},
		{"other name", func(g *fakeGitea) { g.runners[42].Name = "someone else's" }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateBusy, "online", time.Hour)
			tt.change(gt.g)
			gt.check()
			if tt.kept {
				gt.want("r1", StateBusy, true)
			} else {
				gt.wantGone("r1")
			}
			gt.wantCalls("get 42", 1)
			gt.wantCalls("unregister 42", 0)
			gt.wantCalls("disable 42", 0)
		})
	}
}

func TestGitea_Offline(t *testing.T) {
	const hour = time.Hour
	job := gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 42}
	for _, tt := range []struct {
		name     string
		age      time.Duration
		change   func(gt *giteaTest) // Between the checks
		gone     bool
		disabled bool
	}{
		{"no job", hour, func(*giteaTest) {}, true, false},
		{"online again", hour, func(gt *giteaTest) { gt.g.add(42, "r1", "online") }, false, false},
		{"updated a minute ago", 0, func(*giteaTest) {}, false, false},
		{"has a job", hour, func(gt *giteaTest) { gt.g.jobs[7] = job }, false, false},
		{"list fails", hour, func(gt *giteaTest) {
			gt.g.onList = func(context.Context, int, *gitea.JobList) error { return errors.New("status 500") }
		}, false, true},
		{"lookup fails", hour, func(gt *giteaTest) { gt.g.onGet = func(int64) error { return errTest } }, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "offline", tt.age)
			gt.check()
			gt.want("r1", StateIdle, true)
			gt.wantCalls("disable 42", 0)
			tt.change(gt)
			gt.check()
			if tt.gone {
				gt.wantGone("r1")
				if gt.g.has(42) {
					t.Error("Expected the registration to be deleted")
				}
				gt.wantUsage(0, 0)
				return
			}
			gt.want("r1", StateIdle, true)
			gt.wantDisabled("r1", tt.disabled)
			if !gt.g.has(42) {
				t.Error("Expected the runner to stay registered")
			}
			serving := 1
			if tt.disabled {
				serving = 0 // Its pool can create another
			}
			gt.wantUsage(serving, 1)
		})
	}
}

// Two checks must see the runner offline in a row.
func TestGitea_OfflineInTurns(t *testing.T) {
	gt := newGiteaTest(t)
	for range 3 {
		gt.g.add(42, "r1", "offline")
		if gt.m.Get("r1") == nil {
			gt.store("r1", "gitea", 42, StateIdle, time.Hour)
		}
		gt.check()
		gt.g.add(42, "r1", "online")
		gt.check()
	}
	gt.want("r1", StateIdle, true)
	gt.wantCalls("disable 42", 0)
}

func TestGitea_SetupFailsAfterRegistration(t *testing.T) {
	inProgress := gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 42}
	for _, tt := range []struct {
		name     string
		change   func(gt *giteaTest)
		state    State
		instance bool
		disabled bool
	}{
		{"no job", func(*giteaTest) {}, StateFailed, false, true},
		{"job of another runner", func(gt *giteaTest) {
			gt.g.jobs[7] = gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 41}
		}, StateFailed, false, true},
		{"job in both lists", func(gt *giteaTest) { gt.g.jobs[7] = inProgress }, StateIdle, true, false},
		{"job only in the second list", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, n int, list *gitea.JobList) error {
				if n == 2 {
					list.Jobs = append(list.Jobs, inProgress)
				}
				return nil
			}
		}, StateIdle, true, false},
		{"job in an incomplete list", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, _ int, list *gitea.JobList) error {
				list.Jobs, list.Incomplete = append(list.Jobs, inProgress), errTest
				return nil
			}
		}, StateIdle, true, false},
		{"incomplete list", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, _ int, list *gitea.JobList) error { list.Incomplete = errTest; return nil }
		}, StateFailed, true, true},
		{"incomplete second list", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, n int, list *gitea.JobList) error {
				if n == 2 {
					list.Incomplete = errTest
				}
				return nil
			}
		}, StateFailed, true, true},
		{"skipped job", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, _ int, list *gitea.JobList) error { list.Skipped = []error{errTest}; return nil }
		}, StateFailed, true, true},
		{"listing fails", func(gt *giteaTest) {
			gt.g.onList = func(context.Context, int, *gitea.JobList) error { return errTest }
		}, StateFailed, true, true},
		{"disabling fails", func(gt *giteaTest) { gt.g.onDisable = func(int64) error { return errTest } }, StateFailed, true, true},
		{"deleting fails", func(gt *giteaTest) { gt.g.onDelete = func(int64) error { return errTest } }, StateFailed, true, true},
		{"lookup fails", func(gt *giteaTest) { gt.g.onGet = func(int64) error { return errTest } }, StateFailed, true, true},
		{"busy", func(gt *giteaTest) {
			gt.b.onStart, gt.b.onExec = nil, func(_ context.Context, script string) error {
				if script == giteaStartScript {
					gt.g.mu.Lock()
					defer gt.g.mu.Unlock()
					gt.g.runners[42].Busy = true
				}
				return nil
			}
		}, StateIdle, true, false},
		{"busy after the lists", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, n int, _ *gitea.JobList) error {
				gt.g.mu.Lock()
				defer gt.g.mu.Unlock()
				gt.g.runners[42].Busy = n == 2
				return nil
			}
		}, StateIdle, true, false},
		{"unknown", func(gt *giteaTest) {
			gt.g.onDisable = func(int64) error { return gitea.ErrNotFound }
		}, StateIdle, true, true},
		{"unknown after the lists", func(gt *giteaTest) {
			gt.g.onList = func(_ context.Context, n int, _ *gitea.JobList) error {
				gt.g.mu.Lock()
				defer gt.g.mu.Unlock()
				if n == 2 {
					delete(gt.g.runners, 42)
				}
				return nil
			}
		}, StateIdle, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.failGiteaStart()
			tt.change(gt)
			id := gt.startGitea(context.Background())
			gt.m.wg.Wait()
			gt.want(id, tt.state, tt.instance)
			gt.wantDisabled(id, tt.disabled)
			if tt.instance {
				gt.wantCalls("delete", 0)
			}
			if tt.state == StateFailed && tt.instance {
				gt.wantWarnings(id, 1)
				gt.wantUsage(0, 1)
			}
		})
	}
}

// A job that is being canceled is in no list, but still runs.
func TestGitea_StoredJob(t *testing.T) {
	for _, tt := range []struct {
		name string
		job  func(id int64) (*gitea.Job, error)
		kept bool
	}{
		{"in progress", func(id int64) (*gitea.Job, error) { return &gitea.Job{ID: id, Status: gitea.JobInProgress}, nil }, true},
		{"completed", func(id int64) (*gitea.Job, error) { return &gitea.Job{ID: id, Status: gitea.JobCompleted}, nil }, false},
		{"error", func(int64) (*gitea.Job, error) { return nil, errTest }, true},
		{"gone", func(int64) (*gitea.Job, error) { return nil, gitea.ErrNotFound }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "online", time.Hour)
			gt.jobStarted(7, 42, "r1")
			// Deleting it by hand did not work the first time
			if _, err := gt.s.DB().Exec("UPDATE runners SET state = 'terminating', updated_at = created_at"); err != nil {
				t.Fatal(err)
			}
			gt.g.onGetJob = tt.job
			gt.check()
			if tt.kept {
				gt.want("r1", StateTerminating, true)
				gt.wantCalls("delete", 0)
				gt.wantWarnings("r1", 1)
			} else {
				gt.wantGone("r1")
			}
			gt.wantCalls("job 7", 1)
		})
	}
}

func TestGitea_SeveralStoredJobs(t *testing.T) {
	inProgress := gitea.Job{Status: gitea.JobInProgress, RunnerID: 42}
	for _, tt := range []struct {
		name string
		jobs map[int64]any // A job or an error
		has  bool
		err  error
	}{
		{"error, then not found", map[int64]any{7: errTest, 8: gitea.ErrNotFound}, false, errTest},
		{"not found, then error", map[int64]any{7: gitea.ErrNotFound, 8: errTest}, false, errTest},
		{"error and a job", map[int64]any{7: errTest, 8: inProgress}, true, nil},
		{"a job and an error", map[int64]any{7: inProgress, 8: errTest}, true, nil},
		{"not found and completed", map[int64]any{7: gitea.ErrNotFound, 8: gitea.Job{Status: gitea.JobCompleted, RunnerID: 42}}, false, gitea.ErrNotFound},
		{"waits again and has another runner", map[int64]any{7: gitea.Job{Status: gitea.JobQueued}, 8: gitea.Job{Status: gitea.JobInProgress, RunnerID: 43}}, false, nil},
		{"unknown status", map[int64]any{7: gitea.Job{Status: "new", RunnerID: 42}}, true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "online", time.Hour)
			for id := range tt.jobs {
				gt.jobStarted(id, 42, "r1")
			}
			gt.g.onGetJob = func(id int64) (*gitea.Job, error) {
				if job, ok := tt.jobs[id].(gitea.Job); ok {
					return &job, nil
				}
				return nil, tt.jobs[id].(error)
			}
			has, err := gt.m.gitea.hasStoredJob(context.Background(), "r1", 42)
			if has != tt.has || !errors.Is(err, tt.err) {
				t.Errorf("Expected %v and %v, got %v and %v", tt.has, tt.err, has, err)
			}
		})
	}
}

// Events can come after a job has ended. One that has ended without a result may have had
// to make room for another job with its ID.
func TestGitea_EventAfterEnd(t *testing.T) {
	for _, tt := range []struct {
		name           string
		result         string
		repository     string
		runID          int64
		starts, stored bool
	}{
		{"end", "", "o/r", 3, false, true},
		{"end, nothing known", "", "", 0, false, true},
		{"end, renamed", "", "o/new", 3, false, true},
		{"end, renamed, no run", "", "o/new", 0, false, false},
		{"end, other run", "", "o/r", 4, false, false},
		{"start", "", "o/r", 3, true, true},
		{"start, renamed", "", "o/new", 3, true, false},
		{"start, other run", "", "o/r", 4, true, false},
		{"end, renamed, has a result", "succeeded", "o/new", 0, false, true},
		{"end, other run, has a result", "succeeded", "o/new", 4, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "online", time.Hour)
			gt.must(gt.m.JobStarted(types.JobEvent{Provider: "gitea", RequestID: 7, RunnerID: 42, RunnerName: "r1", Repository: "o/r", RunID: 3}))
			job := gt.jobs()[0]
			job.CompletedAt = sql.NullTime{Time: time.Now(), Valid: true}
			job.Result = sql.NullString{String: tt.result, Valid: tt.result != ""}
			gt.must(gt.s.UpdateJob(job))
			r, err := gt.s.GetRunner("r1")
			if err != nil {
				t.Fatal(err)
			}
			got, err := gt.m.storedJob(r, types.JobEvent{Provider: "gitea", RequestID: 7, RunnerID: 42, Repository: tt.repository, RunID: tt.runID}, tt.starts)
			if err != nil || (got != nil) != tt.stored {
				t.Errorf("Expected the stored job: %t, got %+v, %v", tt.stored, got, err)
			}
		})
	}
}

func TestGitea_JobGivenBack(t *testing.T) {
	givenBack := func(gt *giteaTest, id int64) {
		gt.Helper()
		if err := gt.m.JobGivenBack("r1", types.JobEvent{Provider: "gitea", RequestID: id, RunnerID: 42, RunnerName: "r1"}, true); err != nil {
			gt.Error(err)
		}
	}
	// The repository of the first job is gone, so Gitea cannot say whether it is over
	t.Run("ID stands for another job", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.g.onGetJob = func(int64) (*gitea.Job, error) { return nil, gitea.ErrRepositoryNotFound }
		gt.jobStarted(7, 42, "r1")
		if err := gt.m.JobGivenBack("r1", types.JobEvent{Provider: "gitea", RequestID: 7}, false); err != nil {
			t.Fatal(err)
		}
		gt.want("r1", StateIdle, true)
		if hasJob, err := gt.m.gitea.hasStoredJob(t.Context(), "r1", 42); hasJob || err != nil {
			t.Errorf("Expected no job to be left, got %t, %v", hasJob, err)
		}
		gt.jobCompleted(7, 99, "other")
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Status != "completed" || jobs[0].Result.Valid || !jobs[0].CompletedAt.Valid {
			t.Errorf("Expected one job that ended without a result, got %+v", jobs)
		}

		gt.jobStarted(7, 42, "r1") // Late
		gt.want("r1", StateIdle, true)
		event := types.JobEvent{Provider: "gitea", RequestID: 7, RunnerID: 42, RunnerName: "r1", Repository: "o/r", RunID: 9, Result: "succeeded"}
		gt.must(gt.m.JobStarted(event))
		gt.want("r1", StateBusy, true)
		for range 2 {
			gt.must(gt.m.JobCompleted(t.Context(), event))
		}
		gt.m.wg.Wait()
		if jobs := gt.jobs(); len(jobs) != 2 || jobs[0].Result.Valid || jobs[1].Result.String != "succeeded" {
			t.Errorf("Expected another job with a result, got %+v", jobs)
		}
	})
	t.Run("repository was renamed", func(t *testing.T) {
		for _, starts := range []bool{true, false} {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "online", time.Hour)
			event := types.JobEvent{Provider: "gitea", RequestID: 7, RunnerID: 42, RunnerName: "r1", Repository: "o/r", RunID: 3}
			gt.must(gt.m.JobStarted(event))
			gt.must(gt.m.JobGivenBack("r1", event, false))
			event.Repository = "o/new"
			if starts { // Gitea gave it to the same runner again
				gt.must(gt.m.JobStarted(event))
				gt.want("r1", StateBusy, true)
				if n := len(gt.jobs()); n != 2 {
					t.Errorf("Expected another record, got %d", n)
				}
				continue
			}
			event.Result = "succeeded"
			gt.must(gt.m.JobCompleted(t.Context(), event))
			gt.m.wg.Wait()
			if n := len(gt.jobs()); n != 1 {
				t.Errorf("Expected the job to have one record, got %d", n)
			}
		}
	})
	t.Run("job was stopped", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "r1")
		gt.must(gt.s.SetJobStopped("r1", "1h", time.Now()))
		givenBack(gt, 8) // Not its job
		if r, err := gt.s.GetRunner("r1"); err != nil || !r.JobStoppedAt.Valid {
			t.Errorf("Expected the mark to stay, got %+v, %v", r, err)
		}
		givenBack(gt, 7)
		gt.want("r1", StateIdle, true)
		if r, err := gt.s.GetRunner("r1"); err != nil || r.JobStoppedAt.Valid || r.JobStopLimit.Valid {
			t.Errorf("Expected no mark of a stopped job, got %+v, %v", r, err)
		}
	})
	t.Run("runner is gone", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "offline", time.Hour)
		gt.jobStarted(7, 42, "r1")
		givenBack(gt, 7)
		gt.want("r1", StateIdle, true)
		if r := gt.m.Get("r1"); r.CurrentJobID != 0 || len(gt.jobs()) != 0 {
			t.Errorf("Expected nothing to be left of the job, got %+v, %+v", r, gt.jobs())
		}
		later(gt.m, 5*time.Minute)
		gt.check()
		gt.check()
		gt.wantGone("r1")
	})
	t.Run("gets it again", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "r1")
		givenBack(gt, 7)
		gt.jobStarted(7, 42, "r1")
		gt.want("r1", StateBusy, true)
		gt.jobCompleted(7, 42, "")
		gt.wantGone("r1")
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Result.String != "succeeded" {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("busy with another job", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(8, 42, "r1")
		givenBack(gt, 7)
		gt.want("r1", StateBusy, true)
	})
	t.Run("terminating", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", 0)
		gt.jobStarted(7, 42, "r1")
		if _, err := gt.s.DB().Exec("UPDATE runners SET state = 'terminating'"); err != nil {
			t.Fatal(err)
		}
		givenBack(gt, 7)
		gt.want("r1", StateTerminating, true)
		if jobs := gt.jobs(); len(jobs) != 0 {
			t.Errorf("Expected nothing to be left of the job, got %+v", jobs)
		}
	})
	t.Run("record is gone", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.both("r2", 43, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "r1")
		gt.jobStarted(8, 43, "r2")
		if err := gt.s.DeleteRunner("r1"); err != nil {
			t.Fatal(err)
		}
		givenBack(gt, 7)
		givenBack(gt, 8) // Not a job of r1
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].RunnerID.String != "r2" {
			t.Errorf("Expected only the job of r2, got %+v", jobs)
		}
		gt.want("r2", StateBusy, true)
	})
	t.Run("ended", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "r1")
		gt.jobCompleted(7, 42, "")
		givenBack(gt, 7)
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Result.String != "succeeded" {
			t.Errorf("Expected the job to be kept, got %+v", jobs)
		}
	})
}

// While Gitea cannot be reached, a round of checks only asks about one runner. Once it
// can be reached, the next round asks about all.
func TestGitea_ChecksDuringOutage(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		ids := []string{"r0", "r1", "r2", "r3", "r4"}
		states := []State{StateTerminating, StateFailed, StateRegistering, StateTerminating, StateIdle}
		for i, id := range ids {
			gt.both(id, int64(40+i), states[i], "online", time.Hour)
		}
		gt.must(gt.s.SetRunnerDisabled("r4", true))
		requests := func() (n int) {
			for i := range ids {
				n += gt.b.calls.count(fmt.Sprintf("get %d", 40+i))
			}
			return n
		}
		gt.g.onGet = func(int64) error { return errUnreachable }
		gt.startOnce()
		before := requests()
		for i := range 5 {
			gt.check()
			gt.m.wg.Wait()
			if got := requests() - before; got != i+1 {
				t.Errorf("Expected %d requests after round %d, got %d", i+1, i+1, got)
			}
		}
		for _, id := range ids {
			gt.wantWarnings(id, 1)
		}
		gt.g.onGet = nil
		gt.check()
		gt.m.wg.Wait()
		for i, id := range ids {
			if states[i] == StateFailed {
				gt.want(id, StateFailed, false)
			} else {
				gt.wantGone(id)
			}
		}
	})
}

// If Gitea can be reached, but not be asked whether a runner has a job, for example
// since the token lacks a permission, the attempt counts.
func TestGitea_RemovalFailsAlways(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.both("r1", 42, StateTerminating, "online", time.Hour)
		gt.both("r2", 43, StateFailed, "online", time.Hour)
		gt.g.onDisable = func(int64) error { return errUnreachable }
		for i, want := range []int{1, 1, 1, 2} {
			if want == 2 {
				later(gt.m, 6*time.Minute)
			}
			gets := gt.b.calls.count("get 42") + gt.b.calls.count("get 43")
			gt.check()
			gt.m.wg.Wait()
			if got := gt.b.calls.count("get 42") + gt.b.calls.count("get 43"); (i == 1 || i == 2) && got != gets {
				t.Errorf("Expected no request before an attempt is due, got %d", got-gets)
			}
			gt.wantCalls("disable 42", want)
			gt.wantCalls("disable 43", want)
		}
	})
}

// Runners that are checked in the same round share the wait and the lists.
func TestGitea_SharedLists(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.m.gitea.settle = giteaSettle
		for i := range int64(8) {
			gt.both(fmt.Sprintf("r%d", i), 40+i, StateFailed, "online", time.Hour)
		}
		gt.g.jobs[7] = gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 43}
		start := time.Now()
		gt.check()
		if elapsed := time.Since(start); elapsed != giteaSettle {
			t.Errorf("Expected a wait of %s after disabling the runners, took %s", giteaSettle, elapsed)
		}
		gt.wantCalls("list in_progress", 2)
		for i := range int64(8) {
			gt.want(fmt.Sprintf("r%d", i), StateFailed, i == 3)
		}
	})
}

// The lists must start late enough after each runner was disabled.
func TestGitea_ListsStartAfterWait(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.m.gitea.settle, gt.m.gitea.gather = 60*time.Millisecond, 100*time.Millisecond
		var mu sync.Mutex
		disabled := map[int64]time.Time{}
		var lists []time.Time
		gt.g.onDisable = func(id int64) error { mu.Lock(); defer mu.Unlock(); disabled[id] = time.Now(); return nil }
		gt.g.onList = func(context.Context, int, *gitea.JobList) error {
			mu.Lock()
			defer mu.Unlock()
			lists = append(lists, time.Now())
			return nil
		}
		var wg sync.WaitGroup
		for i := range int64(10) {
			name := fmt.Sprintf("r%d", i)
			gt.both(name, i+1, StateIdle, "online", time.Hour)
			wg.Add(1)
			go func() {
				defer wg.Done()
				answer, err := gt.m.gitea.RemoveUnlessBusy(context.Background(), name, i+1)
				mu.Lock()
				defer mu.Unlock()
				n := 0
				for _, at := range lists {
					if at.Sub(disabled[i+1]) >= 60*time.Millisecond {
						n++
					}
				}
				if answer != types.RemovalDone || err != nil || n < 2 {
					t.Errorf("Expected %s to be removed after two later lists, got %q, %v and %d", name, answer, err, n)
				}
			}()
			time.Sleep(25 * time.Millisecond)
		}
		wg.Wait()
		// They come for too long to share everything, so there are two groups
		if len(lists) != 4 {
			t.Errorf("Expected 4 lists, got %d", len(lists))
		}
	})
}

// Asking about Gitea's runners takes a while, which must not delay other checks.
func TestGitea_DoesNotHoldUpChecks(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 42, StateFailed, "online", time.Hour)
	release := make(chan struct{})
	gt.g.onList = func(context.Context, int, *gitea.JobList) error { <-release; return nil }
	done := make(chan struct{})
	go func() {
		defer close(done)
		gt.m.check(context.Background())
		gt.m.check(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("Expected the checks not to wait for the lists")
	}
	close(release)
	<-done
	gt.m.wg.Wait()
	gt.wantCalls("disable 42", 1)
	gt.want("r1", StateFailed, false)
}

func TestGitea_RemoveLimit(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.both("r1", 42, StateFailed, "online", time.Hour)
		gt.g.onList = func(ctx context.Context, _ int, _ *gitea.JobList) error { <-ctx.Done(); return ctx.Err() }
		start := time.Now()
		gt.check()
		if elapsed := time.Since(start); elapsed != giteaRemoveLimit {
			t.Errorf("Expected to give up after %s, took %s", giteaRemoveLimit, elapsed)
		}
		gt.want("r1", StateFailed, true)
		gt.wantDisabled("r1", true)
		if gt.m.gitea.open != nil {
			t.Error("Expected nobody to join the lists that ended")
		}
	})
}

// The limit can end while runners still wait for the lists.
func TestGitea_LimitWhileWaiting(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.m.gitea.settle = 2 * giteaRemoveLimit
		gt.both("r1", 1, StateIdle, "online", time.Hour)
		gt.both("r2", 2, StateIdle, "online", time.Hour)
		go func() { _, _ = gt.m.gitea.RemoveUnlessBusy(context.Background(), "r1", 1) }()
		time.Sleep(time.Second)
		if _, err := gt.m.gitea.RemoveUnlessBusy(context.Background(), "r2", 2); err == nil {
			t.Error("Expected an error")
		}
		synctest.Wait()
		if gt.m.gitea.open != nil {
			t.Error("Expected nobody to join the lists that ended")
		}
	})
}

// The answer after an error comes from a later check, also after a restart.
func TestGitea_AsksUntilAnswer(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 42, StateIdle, "offline", time.Hour)
	gt.g.onList = func(context.Context, int, *gitea.JobList) error { return errTest }
	gt.check()
	gt.check()
	gt.wantDisabled("r1", true)
	gt.wantUsage(0, 1)

	gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
	gt.g.add(42, "r1", "online")
	gt.check()
	gt.want("r1", StateIdle, true)
	gt.wantCalls("disable 42", 2)

	gt.g.onList = nil
	gt.g.jobs[7] = gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 42}
	gt.check()
	gt.wantDisabled("r1", false) // It counts as the runner of its job
	gt.wantUsage(1, 1)

	// A runner that is disabled counts again once its job is known
	if err := gt.s.SetRunnerDisabled("r1", true); err != nil {
		t.Fatal(err)
	}
	gt.wantUsage(0, 1)
	gt.jobStarted(7, 42, "r1")
	gt.wantUsage(1, 1)
}

// A user must not be able to keep a runner forever with jobs that cannot be listed.
func TestGitea_ListsStayIncomplete(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 42, StateFailed, "online", time.Hour)
	gt.g.onList = func(_ context.Context, _ int, list *gitea.JobList) error { list.Incomplete = errTest; return nil }
	var passed time.Duration
	pass := func(d time.Duration) {
		passed += d
		now := func() time.Time { return time.Now().Add(passed) }
		gt.m.now, gt.m.gitea.now = now, now
	}
	checkFor := func(d time.Duration) {
		for end := passed + d; passed < end; {
			gt.check()
			pass(6 * time.Minute)
		}
	}
	setBusy := func(busy bool) { gt.g.runners[42].Busy = busy }

	checkFor(23 * time.Hour)
	setBusy(true)
	gt.check()
	setBusy(false)
	pass(6 * time.Minute)
	checkFor(23 * time.Hour)
	gt.want("r1", StateFailed, true)
	// Nothing is known about a time without answers
	pass(5 * time.Hour)
	checkFor(23 * time.Hour)
	gt.want("r1", StateFailed, true)
	checkFor(2 * time.Hour)
	if r := gt.m.Get("r1"); r != nil {
		t.Errorf("Expected the runner to be deleted after a day, got %+v", r)
	}
	if !strings.Contains(gt.log.String(), "never busy for a long time") {
		t.Error("Expected a warning")
	}
}

// It does not matter for how long a runner was not busy if arvm knows of a job.
func TestGitea_StoredJobCannotBeChecked(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stored bool
		job    error
		kept   bool
	}{
		{"no stored job", false, errTest, false},
		{"error", true, errTest, true},
		{"repository not found", true, gitea.ErrRepositoryNotFound, true},
		{"job not found", true, gitea.ErrNotFound, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateTerminating, "online", time.Hour)
			if tt.stored {
				gt.jobStarted(7, 42, "r1")
			}
			gt.g.onList = func(context.Context, int, *gitea.JobList) error { return errTest }
			gt.g.onGetJob = func(int64) (*gitea.Job, error) { return nil, tt.job }
			for passed := time.Duration(0); passed < 30*time.Hour; passed += 6 * time.Minute {
				now := func() time.Time { return time.Now().Add(passed) }
				gt.m.now, gt.m.gitea.now = now, now
				gt.check()
				if passed < 23*time.Hour && gt.m.Get("r1") == nil {
					t.Fatalf("The runner was already deleted after %s", passed)
				}
			}
			if kept := gt.m.Get("r1") != nil; kept != tt.kept {
				t.Errorf("Expected kept=%v after 30 hours, got %v", tt.kept, kept)
			}
		})
	}
}

func TestGitea_BusyRunnerIsNotDisabled(t *testing.T) {
	gt := newGiteaTest(t)
	gt.both("r1", 42, StateFailed, "online", time.Hour)
	gt.g.runners[42].Busy = true
	gt.check()
	gt.want("r1", StateFailed, true)
	gt.wantCalls("disable 42", 0)
	gt.wantDisabled("r1", false)
}

func TestGitea_Deregister(t *testing.T) {
	unavailable := fmt.Errorf("%w: connection refused", types.ErrProviderUnavailable)
	for _, tt := range []struct {
		name    string
		change  func(g *fakeGitea)
		deletes int
		err     error
	}{
		{"exists", func(*fakeGitea) {}, 1, nil},
		{"gone", func(g *fakeGitea) { delete(g.runners, 42) }, 0, nil},
		{"other name", func(g *fakeGitea) { g.runners[42].Name = "someone else's" }, 0, nil},
		{"lookup answers 500", func(g *fakeGitea) { g.onGet = func(int64) error { return errTest } }, 0, nil},
		{"unavailable", func(g *fakeGitea) { g.onGet = func(int64) error { return unavailable } }, 0, ErrDeleting},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			gt.both("r1", 42, StateIdle, "online", time.Hour)
			tt.change(gt.g)
			if err := gt.m.Delete(context.Background(), "r1"); !errors.Is(err, tt.err) || (tt.err == nil) != (err == nil) {
				t.Errorf("Expected %v, got %v", tt.err, err)
			}
			gt.wantCalls("delete", 1)
			gt.wantCalls("unregister 42", tt.deletes)
			gt.wantCalls("list in_progress", 0) // Without its instance, it cannot have a job
			if tt.err == nil {
				gt.wantGone("r1")
			} else {
				gt.want("r1", StateTerminating, false)
			}
		})
	}
}

// The registration must not be left behind because the provider could not be asked
// for a while.
func TestDeregisterIsRetried(t *testing.T) {
	for _, provider := range []string{"github", "gitea"} {
		setup := func(t *testing.T) (gt *giteaTest, answer func(err error), requests func() int) {
			gt = newGiteaTest(t)
			gt.usePool(provider, 10)
			gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
			gt.store("r1", provider, 42, StateBusy, time.Hour)
			gt.g.add(42, "r1", "online")
			answer = func(err error) {
				gt.gh.onRemove = func(context.Context, string) (types.Removal, error) {
					if err != nil {
						return "", err
					}
					return types.RemovalDone, nil
				}
				gt.g.onGet = func(int64) error { return err }
			}
			requests = func() int { return gt.b.calls.count("remove") + gt.b.calls.count("get 42") }
			return gt, answer, requests
		}

		t.Run(provider+" answers later", func(t *testing.T) {
			gt, answer, requests := setup(t)
			answer(errUnreachable)
			if err := gt.m.Delete(context.Background(), "r1"); !errors.Is(err, ErrDeleting) {
				t.Errorf("Expected ErrDeleting, got %v", err)
			}
			gt.want("r1", StateTerminating, false)
			gt.wantUsage(0, 0) // The host has room again
			if active, err := gt.m.poolMgr.ActiveRunners(""); err != nil || active != 0 {
				t.Errorf("Expected no active runner, got %d, %v", active, err)
			}

			later(gt.m, time.Minute)
			gt.check()
			if requests() != 1 {
				t.Errorf("Expected no request after a minute, got %d", requests())
			}

			// Also after a restart
			gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
			later(gt.m, 6*time.Minute)
			gt.check()
			gt.want("r1", StateTerminating, false)
			if requests() != 2 {
				t.Errorf("Expected a second request, got %d", requests())
			}

			later(gt.m, 12*time.Minute)
			answer(nil)
			gt.check()
			gt.wantGone("r1")
			gt.wantCalls("delete", 1)
		})
		// Otherwise it would never be old enough to be forgotten
		t.Run(provider+" does not answer a second deletion", func(t *testing.T) {
			gt, answer, _ := setup(t)
			answer(errUnreachable)
			_ = gt.m.Delete(context.Background(), "r1")
			first, err := gt.s.GetRunner("r1")
			if err != nil || first == nil || !first.CompletedAt.Valid {
				t.Fatalf("Expected the time at which the instance was gone, got %+v, %v", first, err)
			}
			time.Sleep(5 * time.Millisecond)
			_ = gt.m.Delete(context.Background(), "r1")
			second, err := gt.s.GetRunner("r1")
			if err != nil || second == nil || !second.CompletedAt.Time.Equal(first.CompletedAt.Time) {
				t.Errorf("Expected the time to stay %v, got %+v, %v", first.CompletedAt.Time, second, err)
			}
		})
		t.Run(provider+" never answers", func(t *testing.T) {
			gt, answer, _ := setup(t)
			answer(errUnreachable)
			_ = gt.m.Delete(context.Background(), "r1")
			later(gt.m, 23*time.Hour)
			gt.check()
			gt.want("r1", StateTerminating, false)
			later(gt.m, 25*time.Hour)
			gt.check()
			gt.wantGone("r1")
			if !strings.Contains(gt.log.String(), "it may stay registered") {
				t.Error("Expected an error in the log")
			}
		})
		t.Run(provider+" refuses", func(t *testing.T) {
			gt, answer, _ := setup(t)
			answer(errGitHub)
			if err := gt.m.Delete(context.Background(), "r1"); err != nil {
				t.Error(err)
			}
			gt.wantGone("r1")
		})
	}
}

func TestGitea_RegistrationIsDiscarded(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(gt *giteaTest, cancel func())
		// state is empty if the runner has no record in the end
		state    State
		instance bool
	}{
		{"saving the ID fails", func(gt *giteaTest, _ func()) {
			if _, err := gt.s.DB().Exec(`CREATE TRIGGER t BEFORE UPDATE OF github_runner_id ON runners WHEN NEW.github_runner_id IS NOT NULL
				BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
				gt.Fatal(err)
			}
		}, StateFailed, false},
		{"runner is deleted", func(gt *giteaTest, _ func()) {
			runners, _ := gt.s.ListRunners("", "")
			if err := gt.m.Delete(context.Background(), runners[0].ID); err != nil {
				gt.Error(err)
			}
		}, "", false},
		{"arvm stops", func(_ *giteaTest, cancel func()) { cancel() }, StateProvisioning, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gt := newGiteaTest(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			id, err := gt.m.CreateRunner(ctx, "test-pool", func(ctx context.Context, name string) (*types.JITConfig, error) {
				tt.setup(gt, cancel)
				return gt.g.jit(ctx, name)
			})
			if err != nil {
				t.Fatal(err)
			}
			gt.m.wg.Wait()
			if gt.g.has(42) {
				t.Error("Expected no runner to be left in Gitea")
			}
			if len(gt.b.execs) != 3 {
				t.Errorf("Expected the runner not to be started, got %d commands", len(gt.b.execs))
			}
			gt.wantCalls("list in_progress", 0) // It cannot have a job
			if tt.state == "" {
				gt.wantGone(id)
			} else {
				gt.want(id, tt.state, tt.instance)
			}
			if strings.Contains(gt.log.String(), giteaToken) {
				t.Error("Found the token in the log")
			}

			// The next start has nothing to ask
			if tt.state == StateProvisioning {
				gt.replaceManager(Providers{Gitea: gt.g})
				gets := gt.b.calls.count("get 42")
				gt.startOnce()
				gt.wantGone(id)
				gt.wantCalls("get 42", gets)
			}
		})
	}
}

// If the registration cannot be removed at once, it is removed with the runner.
func TestGitea_DiscardingFails(t *testing.T) {
	gt := newGiteaTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gt.g.onDelete = func(int64) error { return errTest }
	id, err := gt.m.CreateRunner(ctx, "test-pool", func(ctx context.Context, name string) (*types.JITConfig, error) {
		cancel()
		return gt.g.jit(ctx, name)
	})
	if err != nil {
		t.Fatal(err)
	}
	gt.m.wg.Wait()
	gt.want(id, StateRegistering, true)
	gt.g.onDelete = nil
	gt.replaceManager(Providers{Gitea: gt.g})
	gt.startOnce()
	gt.wantGone(id)
	if gt.g.has(42) {
		t.Error("Expected the registration to be removed")
	}
}

func TestGitea_JobEvents(t *testing.T) {
	t.Run("whole job", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "r1")
		gt.jobStarted(7, 42, "r1")
		gt.want("r1", StateBusy, true)
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Status != "in_progress" {
			t.Fatalf("Unexpected jobs: %+v", jobs)
		}
		delete(gt.g.runners, 42)
		gt.jobCompleted(7, 42, "")
		gt.wantGone("r1")
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Result.String != "succeeded" {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("only the end", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobCompleted(7, 42, "")
		gt.wantGone("r1")
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Result.String != "succeeded" || jobs[0].RunnerID.String != "r1" {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("row already deleted", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "r1")
		if err := gt.s.DeleteRunner("r1"); err != nil {
			t.Fatal(err)
		}
		gt.jobCompleted(7, 42, "")
		if jobs := gt.jobs(); len(jobs) != 1 || jobs[0].Result.String != "succeeded" {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("job never had a runner", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobCompleted(7, 0, "")
		gt.want("r1", StateIdle, true)
		if jobs := gt.jobs(); len(jobs) != 0 {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("other name", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "other")
		gt.jobCompleted(7, 42, "other")
		gt.want("r1", StateIdle, true)
		if jobs := gt.jobs(); len(jobs) != 0 {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("newest runner", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.store("old", "gitea", 42, StateIdle, 2*time.Hour)
		gt.both("new", 42, StateIdle, "online", time.Hour)
		gt.jobCompleted(7, 42, "")
		gt.wantGone("new")
		gt.want("old", StateIdle, true)
	})
	// Gitea was installed again, so its IDs repeat
	t.Run("completed job with the same ID", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("a", 41, StateIdle, "online", 2*time.Hour)
		gt.jobCompleted(7, 41, "a")
		gt.both("b", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "b")
		gt.want("b", StateBusy, true)
		if jobs := gt.jobs(); len(jobs) != 2 || jobs[1].RunnerID.String != "b" || jobs[1].CompletedAt.Valid {
			t.Errorf("Unexpected jobs: %+v", jobs)
		}
	})
	t.Run("unfinished job with the same ID", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("a", 41, StateIdle, "online", 2*time.Hour)
		gt.jobStarted(7, 41, "a")
		if err := gt.s.DeleteRunner("a"); err != nil {
			t.Fatal(err)
		}
		gt.both("b", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(7, 42, "b")
		jobs := gt.jobs()
		if len(jobs) != 2 || jobs[0].RunnerID.String != "a" || jobs[0].CompletedAt.Valid || jobs[1].RunnerID.String != "b" {
			t.Fatalf("Unexpected jobs: %+v", jobs)
		}
		gt.jobCompleted(7, 42, "")
		if jobs = gt.jobs(); jobs[0].CompletedAt.Valid || !jobs[1].CompletedAt.Valid {
			t.Errorf("Expected only the second job to be completed, got %+v", jobs)
		}
	})
	t.Run("another job of a busy runner", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.both("r1", 42, StateIdle, "online", time.Hour)
		gt.jobStarted(8, 42, "r1")
		gt.jobCompleted(7, 42, "")
		gt.want("r1", StateBusy, true)
	})
}

func TestMovedPool(t *testing.T) {
	t.Run("idle GitHub runner", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.usePool("gitea", 1)
		gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
		gt.store("old", "github", 42, StateIdle, time.Minute)
		gt.gh.known["old"] = true
		gt.wantUsage(0, 1)
		gt.m.RemoveMoved(context.Background())
		gt.m.wg.Wait()
		gt.wantGone("old")
		gt.wantUsage(0, 0)
	})
	t.Run("GitHub does not know a runner that changed just now", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.store("old", "github", 42, StateIdle, time.Minute)
		gt.answer(types.RemovalUnknown, nil)
		gt.m.RemoveMoved(context.Background())
		gt.check()
		gt.want("old", StateIdle, true)
		gt.wantCalls("remove", 2)
		later(gt.m, 5*time.Minute)
		gt.check()
		gt.wantGone("old")
	})
	t.Run("GitHub refuses, fails and agrees", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.store("old", "github", 42, StateIdle, time.Hour)
		gt.answer(types.RemovalHasJob, nil)
		gt.m.RemoveMoved(context.Background())
		gt.check()
		gt.want("old", StateIdle, true)
		gt.answer("", errGitHub)
		gt.check()
		gt.want("old", StateIdle, true)
		gt.wantCalls("delete", 0)
		gt.answer(types.RemovalDone, nil)
		gt.check()
		gt.wantGone("old")
	})
	t.Run("busy GitHub runner", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.usePool("gitea", 1)
		gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
		gt.store("old", "github", 42, StateBusy, time.Hour)
		gt.gh.known["old"] = true
		gt.m.RemoveMoved(context.Background())
		gt.check()
		gt.want("old", StateBusy, true)
		gt.wantCalls("remove", 0)
		gt.wantUsage(0, 1)

		// There is no room for a new one until it is gone
		d := dispatcher.New(10, gt.m, gt.m.poolMgr, gt.m.log)
		converge := func() {
			t.Helper()
			if err := d.Converge(context.Background(), gt.m.poolMgr.Groups()[0], dispatcher.Demand{Assigned: 1}, gt.g.jit); err != nil {
				t.Fatal(err)
			}
			gt.m.wg.Wait()
		}
		converge()
		gt.wantCalls("register", 0)
		delete(gt.gh.known, "old")
		gt.check()
		gt.wantGone("old")
		converge()
		gt.wantCalls("register", 1)
	})
	t.Run("Gitea runner that is not busy but has a job", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.usePool("github", 10)
		gt.replaceManager(Providers{GitHub: gt.gh, Gitea: gt.g})
		gt.both("old", 42, StateIdle, "online", time.Hour)
		gt.g.jobs[7] = gitea.Job{ID: 7, Status: gitea.JobInProgress, RunnerID: 42}
		gt.m.RemoveMoved(context.Background())
		gt.m.wg.Wait()
		gt.check()
		gt.want("old", StateIdle, true)
		delete(gt.g.jobs, 7)
		gt.check()
		gt.wantGone("old")
	})
	t.Run("Gitea is not configured", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.usePool("github", 10)
		gt.replaceManager(Providers{GitHub: gt.gh})
		gt.store("idle", "gitea", 42, StateIdle, time.Hour)
		gt.store("busy", "gitea", 43, StateBusy, time.Hour)
		if _, err := gt.s.DB().Exec("UPDATE runners SET pool_id = 'removed' WHERE id = 'idle'"); err != nil {
			t.Fatal(err)
		}
		gt.m.RemoveMoved(context.Background())
		gt.check()
		gt.wantGone("idle")
		gt.want("busy", StateBusy, true)
		gt.wantWarnings("busy", 1)
		if err := gt.m.Delete(context.Background(), "busy"); err != nil {
			t.Error(err)
		}
		gt.wantGone("busy")
		gt.wantCalls("remove", 0)
	})
	t.Run("GitHub is not configured", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.replaceManager(Providers{Gitea: gt.g})
		gt.store("idle", "github", 42, StateIdle, time.Hour)
		gt.store("busy", "github", 43, StateBusy, time.Hour)
		gt.m.RemoveMoved(context.Background())
		gt.check()
		gt.check()
		for name, state := range map[string]State{"idle": StateIdle, "busy": StateBusy} {
			gt.want(name, state, true)
			gt.wantWarnings(name, 1)
		}
	})
	t.Run("GitHub never answers", func(t *testing.T) {
		testGitea(t, func(t *testing.T, gt *giteaTest) {
			for i := range int64(5) {
				gt.store(fmt.Sprintf("r%d", i), "github", i+1, StateIdle, time.Hour)
			}
			gt.gh.onRemove = func(ctx context.Context, _ string) (types.Removal, error) { <-ctx.Done(); return "", ctx.Err() }
			start := time.Now()
			gt.m.RemoveMoved(context.Background())
			if elapsed := time.Since(start); elapsed != gt.m.requestTimeout {
				t.Errorf("Expected to go on after one limit of %s, took %s", gt.m.requestTimeout, elapsed)
			}
			gt.wantCalls("remove", 1)
			for i := range 5 {
				gt.want(fmt.Sprintf("r%d", i), StateIdle, true)
			}
		})
	})
	t.Run("removed pool", func(t *testing.T) {
		gt := newGiteaTest(t)
		gt.store("r1", "github", 42, StateIdle, time.Hour)
		gt.gh.known["r1"] = true
		if _, err := gt.s.DB().Exec("UPDATE runners SET pool_id = 'removed'"); err != nil {
			t.Fatal(err)
		}
		gt.m.RemoveMoved(context.Background())
		gt.check()
		gt.want("r1", StateIdle, true)
		gt.wantCalls("remove", 0)
	})
}

// Requests of the real client and its errors must fit what the manager does.
func TestGitea_ClientFits(t *testing.T) {
	var _ GiteaClient = (*gitea.Client)(nil)
	c, err := gitea.NewClient(config.GiteaConfig{URL: "http://127.0.0.1:1", Token: "t", Scope: config.ScopeConfig{Type: "instance"}}, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetRunner(context.Background(), 42); !isOutage(err) {
		t.Errorf("Expected an outage, got %v", err)
	}
}

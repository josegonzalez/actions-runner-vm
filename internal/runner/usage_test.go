package runner

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// usageOf returns what the only job used.
func (tt *tracked) usageOf() store.JobUsage {
	tt.Helper()
	jobs, err := tt.s.ListJobs(time.Now().Add(-24*time.Hour), "")
	if err != nil || len(jobs) != 1 {
		tt.Fatalf("Expected one job, got %v, %v", jobs, err)
	}
	return jobs[0].Usage
}

func (tt *tracked) wantUsageOfJob(want store.JobUsage) {
	tt.Helper()
	if got := tt.usageOf(); got != want {
		tt.Errorf("Expected %+v, got %+v", want, got)
	}
}

func number(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }

var (
	usageLine = "312410000 3092368588 4096"
	usageWant = store.JobUsage{
		CPUSeconds:      sql.NullFloat64{Float64: 312.41, Valid: true},
		MemoryPeakBytes: number(3092368588),
		DiskUsedBytes:   number(4096),
	}
)

func TestUsage_Saved(t *testing.T) {
	for name, end := range map[string]func(et *endingTest){
		"after the job": func(et *endingTest) { et.complete("succeeded") },
		"unknown to GitHub": func(et *endingTest) {
			before := time.Now().Add(-time.Hour)
			if _, err := et.s.DB().Exec("UPDATE runners SET busy_at = ?, updated_at = ?", before, before); err != nil {
				et.Fatal(err)
			}
			et.check()
		},
		"deleted by a person": func(et *endingTest) { et.delete(); et.m.wg.Wait() },
	} {
		t.Run(name, func(t *testing.T) {
			et := newEndingTest(t, types.BackendFirecracker, StateIdle, map[string]string{runnerLogPath: "output\n", jobusage.Path: usageLine + "\n"})
			et.jobStarted("r1")
			et.wantUsageOfJob(store.JobUsage{})
			end(et)
			et.wantUsageOfJob(usageWant)
			et.wantEntries("runner", "output\n")
		})
	}
}

func TestUsage_WithoutJob(t *testing.T) {
	et := newEndingTest(t, types.BackendFirecracker, StateIdle, map[string]string{jobusage.Path: usageLine + "\n"})
	et.delete()
	et.m.wg.Wait()
	et.wantGone("r1")
	if jobs, err := et.s.ListJobs(time.Time{}, ""); err != nil || len(jobs) != 0 {
		t.Errorf("Expected no job, got %v, %v", jobs, err)
	}
}

// Whatever a job writes into the file, everything else is still saved.
func TestUsage_Changed(t *testing.T) {
	for name, content := range map[string]string{
		"empty": "", "text": "a b c\n", "fields": "1 2 3 4\n", "lines": "1 2 3\n0 9 0 0 0 0 0\n", "negative": "-1 2 3\n", "large": strings.Repeat("1", 1<<20), "large line": "1 2 3" + strings.Repeat(" ", 1<<20),
	} {
		t.Run(name, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateIdle, map[string]string{runnerLogPath: "output\n", cgroupCounter: "oom_kill 1\n", jobusage.Path: content})
			et.memory(0)
			et.jobStarted("r1")
			et.complete("succeeded")
			et.wantUsageOfJob(store.JobUsage{})
			et.wantEntries("runner", "output\n")
			et.wantEntries(logLevelInstance, "1 process was killed for lack of memory.\n")
			if et.warnings() != 0 {
				t.Errorf("Expected no warning, got %s", et.log)
			}
		})
	}
}

func TestUsage_NoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tt := newTracked(t)
		tt.b.instance.OnRead(func(ctx context.Context) (*types.ExecResult, error) { <-ctx.Done(); return nil, ctx.Err() })
		sizes := 0
		tt.b.disk = func(context.Context) (int64, error) { sizes++; return 5, nil }
		id := tt.start()
		tt.m.wg.Wait()
		tt.jobStarted(id)
		began := time.Now()
		if err := tt.m.JobCompleted(t.Context(), types.JobEvent{RequestID: 5, RunnerName: tt.m.Get(id).Name, Result: "succeeded"}); err != nil {
			t.Fatal(err)
		}
		tt.m.wg.Wait()
		tt.wantGone(id)
		tt.wantUsageOfJob(store.JobUsage{})
		if took := time.Since(began); took != tt.m.logTimeout {
			t.Errorf("Expected to wait for %s, got %s", tt.m.logTimeout, took)
		}
		if sizes != 1 {
			t.Errorf("Expected only the size at the start, got %d", sizes)
		}
	})
}

// The backend measures the disk, at the start and at the end.
func TestUsage_DiskOfBackend(t *testing.T) {
	const gb = 1 << 30
	size := func(n int64) func(context.Context) (int64, error) {
		return func(context.Context) (int64, error) { return n, nil }
	}
	fails := func(context.Context) (int64, error) { return 0, errTest }
	hangs := func(ctx context.Context) (int64, error) { <-ctx.Done(); return 0, ctx.Err() }
	for name, tc := range map[string]struct {
		start, end func(context.Context) (int64, error)
		want       sql.NullInt64
	}{
		"larger":          {size(2 * gb), size(5 * gb), number(3 * gb)},
		"empty at first":  {size(0), size(5), number(5)},
		"smaller":         {size(5), size(2), number(0)},
		"fails at first":  {fails, size(5), sql.NullInt64{}},
		"hangs at first":  {hangs, size(5), sql.NullInt64{}},
		"fails later":     {size(2), fails, sql.NullInt64{}},
		"hangs later":     {size(2), hangs, sql.NullInt64{}},
		"cannot tell yet": {nil, size(5), sql.NullInt64{}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tt := newTracked(t)
				tt.b.instance.Append("output\n")
				tt.b.instance.SetUsage("- 10 -")
				tt.b.disk = tc.start
				began, started := time.Now(), time.Duration(-1)
				tt.b.onStart = func() { started = time.Since(began) }
				id := tt.start()
				synctest.Wait()
				if started != 0 {
					t.Errorf("Expected the runner to start at once, got %s", started)
				}
				tt.m.wg.Wait()
				tt.jobStarted(id)
				tt.b.disk = tc.end
				runner := tt.m.Get(id).Name
				began = time.Now()
				if err := tt.m.JobCompleted(t.Context(), types.JobEvent{RequestID: 5, RunnerName: runner, Result: "succeeded"}); err != nil {
					t.Fatal(err)
				}
				tt.m.wg.Wait()
				tt.wantGone(id)
				tt.wantUsageOfJob(store.JobUsage{MemoryPeakBytes: number(10), DiskEndBytes: tc.want})
				if logs, err := tt.m.GetLogs(t.Context(), id); err != nil || logs != "[runner] output\n" {
					t.Errorf("Expected the output, got %q, %v", logs, err)
				}
				if took := time.Since(began); took > tt.m.logTimeout {
					t.Errorf("Expected to wait for %s at most, got %s", tt.m.logTimeout, took)
				}
			})
		})
	}
}

// What happens in a kept machine after the job does not count.
func TestUsage_Kept(t *testing.T) {
	testKept(t, func(t *testing.T, kt *keptTest) {
		kt.busy("r1", "test-pool", time.Minute)
		kt.exec("UPDATE runners SET disk_start_bytes = 100")
		kt.b.disk = func(context.Context) (int64, error) { return 300, nil }
		kt.b.instance.SetUsage(usageLine)
		kt.end("r1", "failed", time.Now())
		kt.want("r1", StateKept, true)
		want := usageWant
		want.DiskEndBytes = number(200)
		kt.wantUsageOfJob(want)

		kt.b.disk = func(context.Context) (int64, error) { return 9000, nil }
		kt.b.instance.SetUsage("999 999 999")
		kt.restart(kt.gh)
		kt.check()
		kt.after(31 * time.Minute)
		kt.check()
		kt.wantCalls("delete", 1)
		kt.wantUsageOfJob(want)
	})
}

var _ types.DiskMeter = backendView{}

// Reading the numbers and asking the backend share a time limit.
func TestUsage_SharedLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tt := newTracked(t)
		tt.b.disk = func(context.Context) (int64, error) { return 5, nil }
		id := tt.start()
		tt.m.wg.Wait()
		tt.jobStarted(id)
		tt.b.disk = func(ctx context.Context) (int64, error) { <-ctx.Done(); return 0, ctx.Err() }
		tt.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) {
			time.Sleep(tt.m.logTimeout / 2)
			return &types.ExecResult{Stdout: "0 0 0 0 0 0 0\n7000000 8 -\n"}, nil
		})
		began := time.Now()
		if err := tt.m.JobCompleted(t.Context(), types.JobEvent{RequestID: 5, RunnerName: tt.m.Get(id).Name, Result: "succeeded"}); err != nil {
			t.Fatal(err)
		}
		tt.m.wg.Wait()
		if took := time.Since(began); took != tt.m.logTimeout {
			t.Errorf("Expected to wait for %s, got %s", tt.m.logTimeout, took)
		}
		tt.wantUsageOfJob(store.JobUsage{CPUSeconds: sql.NullFloat64{Float64: 7, Valid: true}, MemoryPeakBytes: number(8)})
	})
}

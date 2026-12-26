package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// jobTimeTest has a pool whose jobs may run for an hour, and one without a limit.
type jobTimeTest struct {
	*connectionTest
	cancel context.CancelFunc
	jobs   map[string]int64 // By runner
}

// testJobTime runs f in fake time, see testConnection.
func testJobTime(t *testing.T, f func(t *testing.T, jt *jobTimeTest)) {
	t.Helper()
	testConnection(t, func(t *testing.T, ct *connectionTest) {
		ct.m.poolMgr = pool.NewManager([]config.PoolConfig{
			{Name: "test-pool", Backend: "test-backend", MaxRunners: 10, MaxJobTime: "1h"},
			{Name: "free", Backend: "test-backend", MaxRunners: 10},
		}, ct.s, ct.m.log)
		f(t, &jobTimeTest{connectionTest: ct, jobs: map[string]int64{}})
	})
}

// busy stores a runner with a job of its own, the first one with the ID 7, that started some time ago.
func (jt *jobTimeTest) busy(name, poolName string, since time.Duration) {
	jt.Helper()
	jt.add(name, StateIdle, true, since)
	jt.exec("UPDATE runners SET pool_id = ? WHERE id = ?", poolName, name)
	jt.jobs[name] = int64(7 + len(jt.jobs))
	if err := jt.m.JobStarted(types.JobEvent{RequestID: jt.jobs[name], RunnerName: name, JobName: "build " + name}); err != nil {
		jt.Fatal(err)
	}
	jt.exec("UPDATE runners SET busy_at = ? WHERE id = ?", time.Now().Add(-since), name)
}

func (jt *jobTimeTest) exec(query string, args ...any) {
	jt.Helper()
	if _, err := jt.s.DB().Exec(query, args...); err != nil {
		jt.Fatal(err)
	}
}

// start runs the loop and nothing else, so that only it can delete runners.
func (jt *jobTimeTest) start() {
	ctx, cancel := context.WithCancel(jt.Context())
	jt.cancel = cancel
	m := jt.m
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.jobTimeLoop(ctx)
	}()
}

func (jt *jobTimeTest) stop() {
	jt.cancel()
	jt.m.wg.Wait()
}

func (jt *jobTimeTest) after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (jt *jobTimeTest) wantSignals(want int) {
	jt.Helper()
	jt.b.mu.Lock()
	defer jt.b.mu.Unlock()
	n := 0
	for _, call := range jt.b.execs {
		if call.cmd[2] == stopScript {
			n++
		}
	}
	if n != want {
		jt.Errorf("Expected %d signals, got %d", want, n)
	}
}

// lostRunners returns the runners that count as lost when their instances are deleted.
func (jt *jobTimeTest) lostRunners() *[]string {
	lost := &[]string{}
	jt.b.onDelete = func(_ context.Context, id string) error {
		jt.m.mu.Lock()
		defer jt.m.mu.Unlock()
		if jt.m.endings[id].lost {
			*lost = append(*lost, id)
		}
		return nil
	}
	return lost
}

// wantRecords checks how often it was recorded that the job of a runner is stopped.
func (jt *jobTimeTest) wantRecords(id string, want int) {
	jt.Helper()
	logs, err := jt.s.ListRunnerLogs(id, 0)
	if err != nil {
		jt.Fatal(err)
	}
	n := 0
	for _, l := range logs {
		if l.Level == logLevelLimit {
			n++
			if l.Message != "The job ran longer than max_job_time (1h), stopping it\n" {
				jt.Errorf("Unexpected log entry %q", l.Message)
			}
		}
	}
	rows, err := jt.s.DB().Query("SELECT data FROM events WHERE event_type = 'job_time_limit' AND entity_type = 'runner' AND entity_id = ?", id)
	if err != nil {
		jt.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	events := 0
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			jt.Fatal(err)
		}
		events++
		if data != fmt.Sprintf(`{"job":"build %s","job_id":%d,"limit":"1h","pool":"test-pool"}`, id, jt.jobs[id]) {
			jt.Errorf("Unexpected event %s", data)
		}
	}
	lines := 0
	for line := range strings.Lines(jt.log.String()) {
		if strings.Contains(line, "The job ran longer than max_job_time") && strings.Contains(line, `"runner":"`+id+`"`) {
			lines++
			if !strings.Contains(line, "test-pool") || !strings.Contains(line, "build "+id) || !strings.Contains(line, "1h") {
				jt.Errorf("Expected the pool, the job and the limit in %s", line)
			}
		}
	}
	if n != want || events != want || lines != want {
		jt.Errorf("Expected %d of each for %s, got %d log entries, %d events and %d lines", want, id, n, events, lines)
	}
}

func TestJobTime_Limit(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		// After the first round, a minute after the start
		jt.busy("short", "test-pool", 58*time.Minute+30*time.Second)
		jt.busy("long", "test-pool", 61*time.Minute)
		jt.busy("free", "free", 10*time.Hour)
		jt.busy("removed", "not-configured", 10*time.Hour)
		jt.start()
		defer jt.stop()

		jt.after(59 * time.Second)
		jt.wantSignals(0) // Its job may have ended while arvm was stopped
		jt.after(2 * time.Second)
		jt.wantSignals(1)
		jt.wantRecords("long", 1)
		jt.wantRecords("short", 0)

		jt.after(time.Minute)
		jt.wantSignals(2)
		jt.wantRecords("short", 1)
		jt.want("long", StateBusy, true)

		jt.after(time.Minute)
		jt.wantGone("long")
		jt.wantRecords("long", 1)
		jt.after(time.Hour)
		jt.wantGone("short")
		jt.wantSignals(2)
		jt.want("free", StateBusy, true)
		jt.want("removed", StateBusy, true)

		var status string
		if err := jt.s.DB().QueryRow("SELECT status FROM jobs WHERE runner_id = 'long'").Scan(&status); err != nil || status != "unknown" {
			t.Errorf("Expected that the end of the job is unknown, got %q, %v", status, err)
		}
	})
}

// The runner is asked before anything else can delete it, also while providers cannot be
// reached and arvm is paused.
func TestJobTime_WithoutProvider(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		// Each question takes longer than the runner may
		noAnswer := func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Minute):
				return types.ErrProviderUnavailable
			}
		}
		jt.m.requestTimeout = time.Hour
		jt.gh.onExists = func(ctx context.Context, _ string) (bool, error) { return false, noAnswer(ctx) }
		jt.gh.onRemove = func(ctx context.Context, _ string) (types.Removal, error) { return "", noAnswer(ctx) }
		jt.must(jt.m.poolMgr.Pause())
		for _, id := range []string{"r1", "r2", "r3"} {
			jt.busy(id, "test-pool", 2*time.Hour)
		}
		jt.exec("UPDATE runners SET updated_at = ?", time.Now().Add(-time.Hour)) // So that arvm asks about them
		jt.must(jt.m.Start(t.Context()))
		jt.after(61 * time.Second)
		jt.wantSignals(3)
		jt.after(2 * time.Minute)
		if len(jt.b.deleted) != 3 {
			t.Errorf("Expected all instances to be deleted, got %v", jt.b.deleted)
		}
		jt.m.Stop()
	})
}

// Only a runner that is still busy with the same job is deleted with its job.
func TestJobTime_OtherRunners(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		const old = 48 * time.Hour
		for _, state := range []State{StatePending, StateProvisioning, StateRegistering, StateIdle, StateTerminating, StateFailed} {
			jt.add(string(state), state, true, old)
			// Even with the time of a job
			jt.exec("UPDATE runners SET busy_at = ?, current_job_id = 7 WHERE id = ?", time.Now().Add(-old), string(state))
		}
		jt.busy("no-time", "test-pool", old)
		jt.exec("UPDATE runners SET busy_at = NULL WHERE id = 'no-time'")
		jt.busy("future", "test-pool", -old)
		jt.busy("just-started", "test-pool", 0)
		jt.exec("UPDATE runners SET created_at = ? WHERE id = 'just-started'", time.Now().Add(-old))

		jt.start()
		defer jt.stop()
		jt.after(10 * time.Minute)
		jt.wantSignals(0)
		if len(jt.b.deleted) > 0 {
			t.Errorf("Expected no instance to be deleted, got %v", jt.b.deleted)
		}
	})
}

func TestJobTime_ChangesMeanwhile(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(jt *jobTimeTest)
		state  State // At the end, or empty if the runner is gone
	}{
		"idle": {func(jt *jobTimeTest) {
			jt.exec("UPDATE runners SET state = 'idle', current_job_id = NULL, busy_at = NULL")
		}, StateIdle},
		"another job": {func(jt *jobTimeTest) {
			jt.exec("UPDATE runners SET current_job_id = 8, busy_at = ?", time.Now())
		}, StateBusy},
		"same job, started again": {func(jt *jobTimeTest) { jt.exec("UPDATE runners SET busy_at = ?", time.Now()) }, StateBusy},
		"being deleted":           {func(jt *jobTimeTest) { jt.exec("UPDATE runners SET state = 'terminating'") }, StateTerminating},
		"record gone":             {func(jt *jobTimeTest) { jt.exec("DELETE FROM runners") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
				jt.busy("r1", "test-pool", 2*time.Hour)
				jt.start()
				defer jt.stop()
				jt.after(90 * time.Second)
				jt.wantSignals(1)
				tt.change(jt)
				jt.after(10 * time.Minute)
				if len(jt.b.deleted) > 0 {
					t.Errorf("Expected the instance to stay, got %v", jt.b.deleted)
				}
				if tt.state == "" {
					jt.wantGone("r1")
				} else {
					jt.want("r1", tt.state, true)
				}
			})
		})
	}
}

// The end of the job arrives in time. Its runner is not lost, whatever the result is.
func TestJobTime_Completed(t *testing.T) {
	for _, result := range []string{"canceled", "failed", "succeeded", "abandoned"} {
		t.Run(result, func(t *testing.T) {
			testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
				jt.busy("r1", "test-pool", 2*time.Hour)
				lost := jt.lostRunners()
				jt.start()
				defer jt.stop()
				jt.after(80 * time.Second)
				jt.wantSignals(1)
				jt.must(jt.m.JobCompleted(t.Context(), types.JobEvent{RequestID: 7, RunnerName: "r1", Result: result}))
				jt.after(10 * time.Minute)
				jt.wantGone("r1")
				if !slices.Equal(jt.b.deleted, []string{"r1"}) {
					t.Errorf("Expected one deletion, got %v", jt.b.deleted)
				}
				if len(*lost) > 0 {
					t.Error("Expected that the runner is not lost")
				}
				jt.wantRecords("r1", 1)
				job, err := jt.s.GetJobOfRunner("github", 7, "r1")
				if err != nil || job == nil || job.Result.String != result || job.Status != "completed" {
					t.Errorf("Expected the result %s, got %+v, %v", result, job, err)
				}
			})
		})
	}
}

// GitHub can forget the runner before its completion arrives.
func TestJobTime_UnknownRunner(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		lost := jt.lostRunners()
		jt.busy("stopped", "test-pool", 2*time.Hour)
		jt.busy("lost", "free", 2*time.Hour)
		jt.exec("UPDATE runners SET updated_at = ?", time.Now().Add(-time.Hour))
		jt.start()
		defer jt.stop()
		jt.after(61 * time.Second)
		for _, id := range []string{"stopped", "lost"} {
			jt.must(jt.m.deleteUnknown(id))
		}
		jt.after(time.Second)
		if !slices.Equal(*lost, []string{"lost"}) || len(jt.b.deleted) != 2 {
			t.Errorf("Expected that both are deleted and one is lost, got %v and %v", jt.b.deleted, *lost)
		}
	})
}

func TestJobTime_NoAnswer(t *testing.T) {
	for name, set := range map[string]func(b *fakeBackend){
		"no process": func(b *fakeBackend) {
			b.results = map[string]*types.ExecResult{stopScript: {ExitCode: 1, Stderr: "no process"}}
		},
		"error": func(b *fakeBackend) { b.onExec = func(context.Context, string) error { return errors.New("broken") } },
		"until its limit": func(b *fakeBackend) {
			b.onExec = func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
		},
		"never returns": func(b *fakeBackend) {
			b.onExec = func(context.Context, string) error { time.Sleep(time.Hour); return nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
				set(jt.b)
				jt.busy("r1", "test-pool", 2*time.Hour)
				jt.start()
				jt.after(2*time.Minute + 59*time.Second)
				jt.want("r1", StateBusy, true)
				jt.wantSignals(1)
				jt.after(2 * time.Second)
				jt.wantGone("r1")
				if !strings.Contains(jt.log.String(), "Could not ask a runner to stop its job") {
					t.Errorf("Expected a warning, got %s", jt.log)
				}
				jt.stop()
				time.Sleep(time.Hour)
			})
		})
	}
}

func TestJobTime_Restart(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.start()
		jt.after(90 * time.Second)
		jt.stop()
		jt.want("r1", StateBusy, true)

		jt.restart(jt.gh)
		jt.start()
		defer jt.stop()
		jt.after(61 * time.Second)
		jt.wantSignals(2)
		jt.want("r1", StateBusy, true)
		jt.after(2 * time.Minute)
		jt.wantGone("r1")
		jt.wantRecords("r1", 1)
	})
}

// The runner is also deleted if that fails first, arvm is restarted, and GitHub refuses to
// remove it because of the job. Others are kept then.
func TestJobTime_DeletionRepeated(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return types.RemovalHasJob, nil }
		jt.b.onDelete = func(context.Context, string) error { return errors.New("host is down") }
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.start()
		jt.after(4 * time.Minute)
		jt.stop()
		jt.want("r1", StateTerminating, true)

		jt.add("other", StateTerminating, true, time.Hour)
		jt.b.onDelete = nil
		jt.restart(jt.gh)
		time.Sleep(retryDelay)
		jt.check()
		jt.wantGone("r1")
		jt.want("other", StateTerminating, true)
	})
}

// stopScript looks at all processes of the machine, so the names must be ones that only
// this test has. Those of real runners would stop the runner that runs the test.
func TestStopScript(t *testing.T) {
	const waiting = "ARVM_TEST_WAITING"
	if os.Getenv(waiting) != "" {
		time.Sleep(time.Minute)
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Needs /proc")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// The name of a process is that of the link that it was started with
	start := func(name string) *exec.Cmd {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.Symlink(self, path); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
		cmd := exec.Command(path, "-test.run=^TestStopScript$")
		cmd.Env = append(os.Environ(), waiting+"=1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	signaled := func(cmd *exec.Cmd) bool {
		_ = cmd.Wait()
		return cmd.ProcessState.String() == "signal: terminated"
	}
	name := fmt.Sprintf("arvmt-%d", os.Getpid())
	stop := func() (string, error) {
		output, err := exec.Command("sh", "-c", stopScript, "stop", name).CombinedOutput()
		return string(output), err
	}
	wantNone := func() {
		t.Helper()
		if output, err := stop(); err == nil || output != "no process "+name+" got the signal\n" {
			t.Errorf("Expected an error without a process, got %q, %v", output, err)
		}
	}

	wantNone()
	first, second, other := start(name), start(name), start(name+"x")
	if output, err := stop(); err != nil || output != "" {
		t.Errorf("Unexpected answer %q, %v", output, err)
	}
	// Both have ended, but nothing has waited for them yet
	for _, cmd := range []*exec.Cmd{first, second} {
		stat := fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid)
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(stat); err != nil || strings.Contains(string(data), ") Z ") || time.Now().After(end) {
				break
			}
		}
	}
	wantNone()
	if !signaled(first) || !signaled(second) {
		t.Errorf("Expected both processes %s to get the signal", name)
	}
	if err := other.Process.Kill(); err != nil || signaled(other) {
		t.Errorf("Expected %sx not to get the signal, got %v", name, err)
	}
}

// setLimit changes max_job_time, as a restart with another configuration does.
func (jt *jobTimeTest) setLimit(limit string) {
	jt.m.poolMgr = pool.NewManager([]config.PoolConfig{
		{Name: "test-pool", Backend: "test-backend", MaxRunners: 10, MaxJobTime: limit},
	}, jt.s, jt.m.log)
}

// arvm is restarted with a higher limit while the runner is asked to stop, and it goes on.
func TestJobTime_HigherLimit(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.start()
		jt.after(90 * time.Second)
		jt.stop()
		jt.wantRecords("r1", 1)

		jt.restart(jt.gh)
		jt.setLimit("4h")
		jt.start()
		defer jt.stop()
		jt.after(5 * time.Minute)
		jt.want("r1", StateBusy, true)
		jt.wantSignals(1)
		jt.wantStopped("r1", "")
		jt.after(2 * time.Hour)
		jt.wantGone("r1")
		jt.wantSignals(2)

		var entries, events int
		if err := jt.s.DB().QueryRow("SELECT COUNT(*) FROM runner_logs WHERE level = 'limit' AND message LIKE '%(4h)%'").Scan(&entries); err != nil {
			t.Fatal(err)
		}
		if err := jt.s.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE event_type = 'job_time_limit' AND data LIKE '%"limit":"4h"%'`).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if lines := strings.Count(jt.log.String(), `"limit":"4h"`); entries != 1 || events != 1 || lines != 1 {
			t.Errorf("Expected one of each for the new limit, got %d log entries, %d events and %d lines", entries, events, lines)
		}
	})
}

// The new limit is over too before arvm has forgotten the first stop.
func TestJobTime_SlightlyHigherLimit(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.start()
		jt.after(90 * time.Second)
		jt.wantStopped("r1", "1h")
		jt.stop()
		jt.restart(jt.gh)
		jt.setLimit("2h1m")
		jt.start()
		defer jt.stop()
		jt.after(61 * time.Second)
		jt.wantStopped("r1", "2h1m")
	})
}

// Without the limit, a runner that disappears later is lost like any other. The time at
// which the runner was asked to stop counts, since it can still end the job because of that.
func TestJobTime_LimitRemoved(t *testing.T) {
	for _, tt := range []struct {
		wait time.Duration
		lost bool
	}{{90 * time.Second, false}, {10 * time.Minute, true}} {
		testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
			jt.busy("r1", "test-pool", 2*time.Hour)
			jt.start()
			jt.after(61 * time.Second)
			jt.stop()

			jt.restart(jt.gh)
			jt.setLimit("")
			jt.start()
			defer jt.stop()
			lost := jt.lostRunners()
			jt.after(tt.wait)
			if err := jt.m.deleteUnknown("r1"); err != nil {
				t.Fatal(err)
			}
			jt.after(time.Minute)
			jt.wantGone("r1")
			if got := len(*lost) == 1; got != tt.lost {
				t.Errorf("Expected lost to be %t after %s, got %t", tt.lost, tt.wait, got)
			}
		})
	}
}

// The logs of a runner can be deleted before the runner.
func TestJobTime_WithoutLogs(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.b.onDelete = func(context.Context, string) error { return errors.New("host is down") }
		jt.gh.onRemove = func(context.Context, string) (types.Removal, error) { return types.RemovalHasJob, nil }
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.start()
		jt.after(4 * time.Minute)
		jt.stop()
		jt.exec("DELETE FROM runner_logs")
		// Only a runner that arvm was deleting is deleted without asking
		jt.add("failed", StateFailed, true, time.Hour)
		if err := jt.s.SetJobStopped("failed", "1h", time.Now()); err != nil {
			t.Fatal(err)
		}
		jt.b.onDelete = nil
		time.Sleep(retryDelay)
		jt.check()
		jt.wantGone("r1")
		jt.want("failed", StateFailed, true)
	})
}

// A runner that is being asked to stop does not delay the end of arvm.
func TestJobTime_StopManager(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.m.mu.Lock()
		jt.m.running = true
		jt.m.mu.Unlock()
		jt.start()
		jt.after(61 * time.Second)
		jt.wantSignals(1)
		begin := time.Now()
		jt.m.Stop()
		if took := time.Since(begin); took > 0 {
			t.Errorf("Expected no waiting, took %s", took)
		}
		jt.want("r1", StateBusy, true)
		jt.cancel()
	})
}

func (jt *jobTimeTest) wantStopped(id, limit string) {
	jt.Helper()
	r, err := jt.s.GetRunner(id)
	if err != nil {
		jt.Fatal(err)
	}
	if r.JobStoppedAt.Valid != (limit != "") || r.JobStopLimit.String != limit {
		jt.Errorf("Expected the limit %q, got %+v and %+v", limit, r.JobStoppedAt, r.JobStopLimit)
	}
}

// The two minutes are over for the first job, not for the one that the runner has now.
func TestJobTime_AnotherLongJob(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.start()
		defer jt.stop()
		jt.after(90 * time.Second)
		jt.exec("UPDATE runners SET current_job_id = 8")
		jt.after(2 * time.Minute)
		jt.want("r1", StateBusy, true)
		jt.after(5 * time.Minute)
		jt.wantSignals(2)
		jt.wantGone("r1")
	})
}

func TestJobTime_Process(t *testing.T) {
	testJobTime(t, func(t *testing.T, jt *jobTimeTest) {
		jt.busy("r1", "test-pool", 2*time.Hour)
		jt.busy("r2", "test-pool", 2*time.Hour)
		jt.exec("UPDATE runners SET provider = 'gitea' WHERE id = 'r2'")
		jt.start()
		jt.after(61 * time.Second)
		jt.stop()
		var got []string
		for _, call := range jt.b.execs {
			got = append(got, call.cmd[len(call.cmd)-1])
		}
		slices.Sort(got)
		if want := []string{"Runner.Listener", "gitea-runner"}; !slices.Equal(got, want) {
			t.Errorf("Expected signals to %q, got %q", want, got)
		}
	})
}

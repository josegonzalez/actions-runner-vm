package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	vmCounter     = "/proc/vmstat"
	cgroupCounter = "/sys/fs/cgroup/memory.events"
	diagDir       = "/home/runner/actions-runner/_diag/"
)

// endingTest is a manager whose runner r1 has an instance with real files.
type endingTest struct{ *tracked }

func newEndingTest(t *testing.T, typ types.BackendType, state State, files map[string]string) *endingTest {
	t.Helper()
	tt := newTracked(t)
	tt.b.typ, tt.b.root = typ, t.TempDir()
	tt.m.logTimeout = time.Minute // A busy machine can need long for the race detector
	tt.add("r1", state, true, time.Hour)
	et := &endingTest{tt}
	for name, content := range files {
		et.write(name, content)
	}
	return et
}

func (et *endingTest) write(name, content string) {
	et.Helper()
	path := et.b.root + name
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		et.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		et.Fatal(err)
	}
}

// memory changes the memory_mb of the pool, or removes the pool.
func (et *endingTest) memory(mb int) {
	pools := []config.PoolConfig{{Name: "test-pool", Backend: "test-backend", MaxRunners: 10, Instance: config.InstanceConfig{MemoryMB: mb}}}
	if mb < 0 {
		pools = nil
	}
	et.m.poolMgr = pool.NewManager(pools, et.s, et.m.log)
}

// entries returns the logs of r1 with a level.
func (et *endingTest) entries(level string) (messages []string) {
	et.Helper()
	logs, err := et.s.ListRunnerLogs("r1", 0)
	if err != nil {
		et.Fatal(err)
	}
	for _, l := range logs {
		if l.Level == level {
			messages = append(messages, l.Message)
		}
	}
	return messages
}

func (et *endingTest) wantEntries(level string, want ...string) {
	et.Helper()
	if got := et.entries(level); !slices.Equal(got, want) {
		et.Errorf("Expected %q at the level %s, got %.300q", want, level, got)
	}
}

func (et *endingTest) complete(result string) {
	et.Helper()
	if err := et.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: "r1", Result: result}); err != nil {
		et.Fatal(err)
	}
	et.m.wg.Wait()
}

func (et *endingTest) delete() {
	et.Helper()
	if err := et.m.Delete(context.Background(), "r1"); err != nil {
		et.Fatal(err)
	}
}

func (et *endingTest) warnings() int { return strings.Count(et.log.String(), `"level":"warn"`) }

func TestEnding_KilledForMemory(t *testing.T) {
	events := func(kills int) string {
		return fmt.Sprintf("low 0\nhigh 0\nmax 9\noom 5\noom_kill %d\noom_group_kill 0\n", kills)
	}
	vmstat := func(kills int) string { return fmt.Sprintf("pgfault 7\noom_kill %d\nswap_ra 0\n", kills) }
	both := map[string]string{cgroupCounter: events(2), vmCounter: vmstat(9)}
	for name, tc := range map[string]struct {
		typ    types.BackendType
		files  map[string]string
		memory int
		want   string
	}{
		"docker":                     {types.BackendDocker, both, 4096, "2 processes were killed for lack of memory. The pool's memory_mb is now 4096.\n"},
		"orbstack":                   {types.BackendOrbstack, both, 8192, "2 processes were killed for lack of memory. The pool's memory_mb is now 8192.\n"},
		"incus container":            {types.BackendIncusContainer, both, 0, "2 processes were killed for lack of memory.\n"},
		"incus VM":                   {types.BackendIncusVM, both, 0, "9 processes were killed for lack of memory.\n"},
		"lxd":                        {types.BackendLXD, both, 0, "9 processes were killed for lack of memory.\n"},
		"firecracker":                {types.BackendFirecracker, both, 0, "9 processes were killed for lack of memory.\n"},
		"one":                        {types.BackendDocker, map[string]string{cgroupCounter: events(1)}, 0, "1 process was killed for lack of memory.\n"},
		"removed pool":               {types.BackendDocker, both, -1, "2 processes were killed for lack of memory.\n"},
		"none":                       {types.BackendDocker, map[string]string{cgroupCounter: events(0)}, 4096, ""},
		"only the counter of others": {types.BackendIncusContainer, map[string]string{vmCounter: vmstat(9)}, 4096, ""},
		"no counter":                 {types.BackendFirecracker, nil, 4096, ""},
	} {
		t.Run(name, func(t *testing.T) {
			et := newEndingTest(t, tc.typ, StateBusy, tc.files)
			et.memory(tc.memory)
			et.write(runnerLogPath, "Running job: build\n")
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			et.b.onDelete = func(context.Context, string) error {
				et.wantEntries(logLevelInstance, want...)
				return nil
			}
			et.complete("failed")
			et.wantGone("r1")
			et.wantCalls("delete", 1)
			et.wantEntries(logLevelInstance, want...)
			et.wantEntries("runner", "Running job: build\n")
			if et.warnings() != 0 {
				t.Errorf("Expected no warning, got %s", et.log)
			}
		})
	}
}

func TestEnding_Diag(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	long := "start\n" + strings.Repeat(line, 1000) // 100 KB
	files := map[string]string{
		diagDir + "Runner_20261226-100000-utc.log": "older\n",
		diagDir + "Runner_20261226-110000-utc.log": "newer\nno end",
		diagDir + "Worker_20261226-110001-utc.log": long,
		diagDir + "pages/x.log":                    "page\n",
	}
	whole := (maxDiagBytes / len(line)) * len(line)
	want := "End of the newest Runner_*.log:\nnewer\nno end\nEnd of the newest Worker_*.log:\n" + long[len(long)-whole:]
	online := func(et *endingTest) { et.gh.known["r1"] = true }
	for name, tc := range map[string]struct {
		state State
		run   func(et *endingTest)
		lost  bool
	}{
		"busy, and unknown to GitHub": {StateBusy, func(et *endingTest) { et.check() }, true},
		"idle, and unknown to GitHub": {StateIdle, func(et *endingTest) { et.check() }, true},
		"idle, and not connected": {StateIdle, func(et *endingTest) {
			online(et)
			et.gh.onConnection = func(context.Context, string) (types.Connection, error) { return types.ConnectionOffline, nil }
			et.check()
			et.check()
		}, true},
		"given up by GitHub": {StateBusy, func(et *endingTest) { et.complete("abandoned") }, true},
		"failed job":         {StateBusy, func(et *endingTest) { et.complete("failed") }, false},
		"deleted by a user":  {StateBusy, func(et *endingTest) { et.delete() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, tc.state, files)
			tc.run(et)
			et.wantGone("r1")
			if len(et.m.endings) != 0 {
				t.Errorf("Expected nothing to be left in memory, got %v", et.m.endings)
			}
			if tc.lost {
				et.wantEntries(logLevelDiag, want)
			} else {
				et.wantEntries(logLevelDiag)
			}
		})
	}
	t.Run("long log of the listener", func(t *testing.T) {
		et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{diagDir + "Runner_1.log": long})
		et.check()
		et.wantEntries(logLevelDiag, "End of the newest Runner_*.log:\n"+long[len(long)-whole:])
	})
	t.Run("both directories", func(t *testing.T) {
		et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{
			"/root/actions-runner/_diag/Worker_2.log": "root\n", diagDir + "Worker_1.log": "home\n",
		})
		et.check()
		et.wantEntries(logLevelDiag, "End of the newest Worker_*.log:\nhome\n")
	})
	t.Run("other directory", func(t *testing.T) {
		et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{"/root/actions-runner/_diag/Worker_1.log": "a\n"})
		et.check()
		et.wantEntries(logLevelDiag, "End of the newest Worker_*.log:\na\n")
	})
	t.Run("no logs", func(t *testing.T) {
		et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{diagDir + "Worker_1.log/x": "a directory\n"})
		et.check()
		et.wantGone("r1")
		et.wantEntries(logLevelDiag)
	})
}

// A message about the job can arrive while the runner is already being deleted.
func TestEnding_LateMessage(t *testing.T) {
	et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{diagDir + "Worker_1.log": "a\n"})
	fail := true
	et.b.onDelete = func(context.Context, string) error {
		if fail {
			return errTest
		}
		return nil
	}
	et.check()
	et.complete("failed")
	fail = false
	et.delete()
	et.wantEntries(logLevelDiag, "End of the newest Worker_*.log:\na\n")
}

// A runner whose job succeeded was not lost, whatever arvm learns first.
func TestEnding_Succeeded(t *testing.T) {
	const id, name, other = "0a1b2c3d-7a53-4c0e-9b2e-3d1f4a5b6c7d", "arvm-test-pool-0a1b2c3d", "0a1b2c3e"
	complete := func(et *endingTest, result string) {
		et.Helper()
		if err := et.m.JobCompleted(context.Background(), types.JobEvent{RequestID: 5, RunnerName: name, Result: result}); err != nil {
			et.Error(err)
		}
	}
	message := func(et *endingTest, result string) {
		complete(et, result)
		et.m.wg.Wait()
	}
	for title, tc := range map[string]struct {
		run  func(et *endingTest)
		kept bool
	}{
		"check first":               {func(et *endingTest) { et.check(); message(et, "succeeded") }, false},
		"check first, other result": {func(et *endingTest) { et.check(); message(et, "failed") }, true},
		"check first, abandoned":    {func(et *endingTest) { et.check(); message(et, "abandoned") }, true},
		"message first":             {func(et *endingTest) { message(et, "succeeded"); et.check() }, false},
		"restart, check first":      {func(et *endingTest) { et.restart(et.gh); et.check(); message(et, "succeeded") }, false},
		"restart, message first":    {func(et *endingTest) { et.restart(et.gh); message(et, "succeeded"); et.check() }, false},
		"restart after the check":   {func(et *endingTest) { et.check(); et.restart(et.gh); message(et, "succeeded") }, false},
		"while the instance cannot be deleted": {func(et *endingTest) {
			et.b.onDelete = func(context.Context, string) error { return errTest }
			et.check()
			message(et, "succeeded")
			et.b.onDelete = nil
			if err := et.m.Delete(context.Background(), id); err != nil {
				et.Error(err)
			}
		}, false},
		"while the instance is read": {func(et *endingTest) {
			et.b.root = ""
			et.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) {
				complete(et, "succeeded")
				return &types.ExecResult{Stdout: "0 7 0 0 0 0 2\n\noutput\na\n"}, nil
			})
			et.check()
		}, false},
	} {
		t.Run(title, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{runnerLogPath: "output\n", diagDir + "Worker_1.log": "a\n"})
			if _, err := et.s.DB().Exec("UPDATE runners SET id = ?, name = ?", id, name); err != nil {
				t.Fatal(err)
			}
			if err := et.s.AddRunnerLog(other, logLevelDiag, "of another runner", 0); err != nil {
				t.Fatal(err)
			}
			tc.run(et)
			et.wantGone(id)
			want := []string{"runner"}
			if tc.kept {
				want = []string{"runner", logLevelDiag}
			}
			for id, want := range map[string][]string{id: want, other: {logLevelDiag}} {
				logs, err := et.s.ListRunnerLogs(id, 0)
				if err != nil {
					t.Fatal(err)
				}
				var levels []string
				for _, l := range logs {
					levels = append(levels, l.Level)
				}
				if !slices.Equal(levels, want) {
					t.Errorf("Expected the logs %v of %s, got %v", want, id, levels)
				}
			}
		})
	}
}

func TestEnding_HiddenContent(t *testing.T) {
	jit := "eyIucnVubmVyIjoi" + strings.Repeat("Ab1", 100)
	for _, log := range []string{"Runner", "Worker"} {
		t.Run(log, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{diagDir + log + "_1.log": "jit " + jit + "\n\x1b[31mred\nknown-secret\n"})
			et.m.jitConfigs.Store("r1", func() []string { return []string{"known-secret"} })
			et.check()
			et.wantEntries(logLevelDiag, "End of the newest "+log+"_*.log:\njit "+strings.Repeat("*", len(jit))+"\n?[31mred\n************\n")
		})
	}
}

// internal/hide has the tests of what looks like a secret.
func TestEnding_HidesSecrets(t *testing.T) {
	arvm := "arvm_" + strings.Repeat("0123abcd", 8)
	et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{
		diagDir + "Runner_1.log": arvm + "\n",
		diagDir + "Worker_1.log": `{"run": "echo\nghp_` + strings.Repeat("MadeUp0", 5) + `", "url": "https:\/\/bob:made@host\/a?sig=made", "b": 1}` + "\n",
	})
	et.check()
	et.wantEntries(logLevelDiag, "End of the newest Runner_*.log:\n[hidden]\nEnd of the newest Worker_*.log:\n"+
		`{"run": "echo\n[hidden]", "url": "https:\/\/host\/a", "b": 1}`+"\n")
}

// Only the end of a log is read, which can start within a token.
func TestEnding_CutToken(t *testing.T) {
	first := "token ghp_" + strings.Repeat("MadeUp0", 5) + " end\n"
	rest := "next line\n" + strings.Repeat("x", maxDiagBytes-40) + "\n"
	et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{diagDir + "Worker_1.log": first + rest})
	et.check()
	et.wantEntries(logLevelDiag, "End of the newest Worker_*.log:\n"+rest)
}

// What is hidden can depend on what is replaced or left out in another step.
func TestCleanDiag_Order(t *testing.T) {
	token := "ghp_" + strings.Repeat("MadeUp0", 5)
	line := strings.Repeat("MadeUp0/", 8) + "\n"
	for _, tt := range []struct {
		text, want string
		start      int64
	}{
		// A known secret is hidden as a whole, also if only a part of it looks like one
		{"a start/" + token + "/end b\n", "a " + strings.Repeat("*", len("start/"+token+"/end")) + " b\n", 0},
		// A key starts in the line that is left out
		{"a -----BEGIN PRIVATE KEY-----\n" + line + line + "next line\n", "next line\n", 1},
	} {
		if got := cleanDiag(tt.text, tt.start, []string{"start/" + token + "/end"}); got != tt.want {
			t.Errorf("Expected %q, got %q", tt.want, got)
		}
	}
}

// Without a usable counter, everything else is still stored.
func TestEnding_InvalidCounter(t *testing.T) {
	for _, value := range []string{"", "many", "-1", `1\n2`, "0x10", "9223372036854775807", "99999999999999999999999"} {
		t.Run(value, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{
				cgroupCounter: "oom_kill " + value + "\n", runnerLogPath: "output\n", diagDir + "Worker_1.log": "a\n",
			})
			et.check()
			et.wantGone("r1")
			et.wantEntries(logLevelInstance)
			et.wantEntries("runner", "output\n")
			et.wantEntries(logLevelDiag, "End of the newest Worker_*.log:\na\n")
			if et.warnings() != 0 {
				t.Errorf("Expected no warning, got %s", et.log)
			}
		})
	}
}

// A job controls the content, but not where a part ends.
func TestEnding_ContentLikeSizes(t *testing.T) {
	fake := "0 5 7 0 5 0 0\nhelloEnd of the newest Runner_*.log:\nfake\n"
	et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{runnerLogPath: fake, diagDir + "Runner_1.log": "real\n"})
	et.check()
	et.wantEntries("runner", fake)
	et.wantEntries(logLevelDiag, "End of the newest Runner_*.log:\nreal\n")
	et.wantEntries(logLevelInstance)
}

func TestEnding_InvalidSizes(t *testing.T) {
	big := strings.Repeat("a\n", maxDiagBytes)
	for name, answer := range map[string]string{
		"negative":           "0 7 1 0 -2 0 0\n\nhello",
		"output too long":    fmt.Sprintf("0 %d 1 0 0 0 0\n\n%s", maxLogBytes+2, strings.Repeat("a\n", maxLogBytes/2+1)),
		"log too long":       fmt.Sprintf("0 0 1 0 %d 0 0\n\n%s", len(big), big),
		"other log too long": fmt.Sprintf("0 0 1 0 0 0 %d\n\n%s", len(big), big),
		"too much":           "0 5 1 0 0 0 0\n\nhello and more",
		"too little":         "0 50 1 0 0 0 0\n\nhello",
		"overflow":           "0 9223372036854775807 1 0 9223372036854775807 0 7\n\nhello",
		"no number":          "0 5 0 x 0 0 0\nhello",
		"too few":            "0 5 1\n\nhello",
		"too many":           "0 5 1 0 0 0 0 0\n\nhello",
		"empty":              "",
	} {
		t.Run(name, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateBusy, nil)
			et.b.root = ""
			et.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) { return &types.ExecResult{Stdout: answer}, nil })
			et.check()
			et.wantGone("r1")
			for _, level := range []string{"runner", logLevelDiag, logLevelInstance} {
				et.wantEntries(level)
			}
			if et.warnings() != 1 {
				t.Errorf("Expected one warning, got %s", et.log)
			}
		})
	}
}

func TestEnding_TimeLimit(t *testing.T) {
	et := newEndingTest(t, types.BackendDocker, StateBusy, nil)
	et.b.root = ""
	hang := make(chan struct{})
	defer close(hang)
	et.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) { <-hang; return nil, errTest })
	et.m.logTimeout = 100 * time.Millisecond
	et.check()
	et.wantGone("r1")
	et.wantCalls("delete", 1)
	if et.warnings() != 1 {
		t.Errorf("Expected one warning, got %s", et.log)
	}
}

// arvm reads the instance again if deleting it failed.
func TestEnding_Retries(t *testing.T) {
	for _, readable := range []bool{true, false} {
		t.Run(fmt.Sprintf("readable again=%t", readable), func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateBusy, map[string]string{
				cgroupCounter: "oom_kill 1\n", diagDir + "Worker_1.log": "first\n", runnerLogPath: "output\n",
			})
			et.memory(0)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			et.m.followEvery = time.Millisecond
			var followed strings.Builder
			started, done := make(chan struct{}, 1), make(chan error, 1)
			go func() {
				done <- et.m.FollowLogs(ctx, "r1", func(text string) error {
					followed.WriteString(text)
					select {
					case started <- struct{}{}:
					default:
					}
					return nil
				})
			}()
			<-started

			failures := 0
			et.b.onDelete = func(context.Context, string) error {
				if failures++; failures <= 2 {
					return errTest
				}
				return nil
			}
			et.check()
			et.write(cgroupCounter, "oom_kill 8\n")
			et.write(diagDir+"Worker_1.log", "second\n")
			if !readable {
				et.b.root = ""
				et.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) { return nil, errTest })
			}
			if err := et.m.Delete(ctx, "r1"); !errors.Is(err, errTest) {
				t.Errorf("Expected the deletion to fail, got %v", err)
			}
			et.delete()
			et.wantEntries(logLevelInstance, "1 process was killed for lack of memory.\n")
			et.wantEntries(logLevelDiag, "End of the newest Worker_*.log:\nfirst\n")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{"[instance] 1 process was killed", "[diag] first\n", "[runner] output\n"} {
				if got := strings.Count(followed.String(), line); got != 1 {
					t.Errorf("Expected %q once, got it %d times in %q", line, got, followed.String())
				}
			}
		})
	}
}

// dockerBackends returns a Docker backend, as the server uses it, whose docker command
// is a script. In a container that does not run, it cannot execute anything.
func dockerBackends(t *testing.T, state string) backends {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *inspect*) cat <<'EOF'
[{"Name": "/r1", "State": ` + state + `}]
EOF
    ;;
  *exec*) echo "container is not running" >&2; exit 1 ;;
  *rm*) if [ -e "` + dir + `/fail" ]; then echo "cannot remove" >&2; exit 1; fi ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	b, err := docker.New(config.BackendConfig{Name: "b"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	return backends{backend.Instrument(b, metrics.New()), filepath.Join(dir, "fail")}
}

type backends struct {
	b    types.Backend
	fail string // Deletions fail while this file exists
}

func (b backends) Get(string) (types.Backend, error) { return b.b, nil }

func (b backends) Configured(string) (types.Backend, error) { return b.b, nil }

func TestEnding_StoppedContainer(t *testing.T) {
	const stopped = "The container stopped with exit code 137.\n"
	for name, tc := range map[string]struct {
		state string
		run   func(et *endingTest)
		want  []string
	}{
		"out of memory": {`{"Status": "exited", "ExitCode": 137, "OOMKilled": true}`, func(et *endingTest) { et.check() },
			[]string{stopped + "Docker reports that it ran out of memory.\n"}},
		"other reason": {`{"Status": "exited", "ExitCode": 137, "OOMKilled": false}`, func(et *endingTest) { et.check() }, []string{stopped}},
		"GitHub ended the job": {`{"Status": "exited", "ExitCode": 137}`, func(et *endingTest) { et.complete("failed") },
			[]string{stopped}},
		"running": {`{"Status": "running", "ExitCode": 0}`, func(et *endingTest) { et.check() }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			et := newEndingTest(t, types.BackendDocker, StateBusy, nil)
			et.m.backends = dockerBackends(t, tc.state)
			tc.run(et)
			et.wantGone("r1")
			et.wantEntries(logLevelInstance, tc.want...)
			et.wantEntries(logLevelDiag)
		})
	}

	// arvm stops the container itself when it deletes it
	t.Run("after a deletion failed", func(t *testing.T) {
		et := newEndingTest(t, types.BackendDocker, StateBusy, nil)
		running, exited := dockerBackends(t, `{"Status": "running"}`), dockerBackends(t, `{"Status": "exited", "ExitCode": 137}`)
		if err := os.WriteFile(running.fail, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", filepath.Dir(running.fail)+string(os.PathListSeparator)+os.Getenv("PATH"))
		et.m.backends = running
		et.check()
		et.want("r1", StateTerminating, true)
		t.Setenv("PATH", filepath.Dir(exited.fail)+string(os.PathListSeparator)+os.Getenv("PATH"))
		et.m.backends = exited
		et.delete()
		et.wantEntries(logLevelInstance)
	})
}

// Gitea's runner has no _diag.
func TestEnding_Gitea(t *testing.T) {
	gt := newGiteaTest(t)
	gt.b.typ, gt.b.root = types.BackendDocker, t.TempDir()
	et := &endingTest{gt.tracked}
	gt.store("r1", "gitea", 42, StateBusy, time.Hour)
	et.write(cgroupCounter, "oom_kill 1\n")
	et.write(diagDir+"Worker_1.log", "a\n")
	et.memory(0)
	et.check()
	et.wantGone("r1")
	et.wantEntries(logLevelInstance, "1 process was killed for lack of memory.\n")
	et.wantEntries(logLevelDiag)
}

// Not every message is about a runner of this arvm.
func TestSucceeded_UnknownRunner(t *testing.T) {
	et := newEndingTest(t, types.BackendDocker, StateBusy, nil)
	if err := et.s.AddRunnerLog("0a1b2c3d", logLevelDiag, "kept", 0); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{config.ProviderGitHub, config.ProviderGitea} {
		for _, name := range []string{"", "other", "other-0a1b2c3d", "arvm--0a1b2c3d", "arvm-pool-0a1b2c3d-old", "arvm-pool-0a1b2c3d\n"} {
			if err := et.m.JobCompleted(context.Background(), types.JobEvent{Provider: provider, RequestID: 5, RunnerName: name, Result: "succeeded"}); err != nil {
				t.Errorf("Expected no error for %q at %s, got %v", name, provider, err)
			}
		}
	}
	if logs, err := et.s.ListRunnerLogs("0a1b2c3d", 0); err != nil || len(logs) != 1 {
		t.Errorf("Expected the logs to be kept, got %v, %v", logs, err)
	}
}

// A job can change the tools that print the output, so little of their errors is logged.
func TestReadRemains_LongError(t *testing.T) {
	et := newEndingTest(t, types.BackendDocker, StateIdle, nil)
	et.b.root = "" // Answers instead of files
	et.b.instance.OnRead(func(context.Context) (*types.ExecResult, error) {
		return &types.ExecResult{ExitCode: 3, Stderr: "first" + strings.Repeat("ä", 1<<18) + "\x1b[31mlast"}, nil
	})
	r, err := et.s.GetRunner("r1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = et.m.readRemains(t.Context(), r)
	if err == nil || !strings.HasPrefix(err.Error(), "exit code 3: ") || !strings.HasSuffix(err.Error(), "last") {
		t.Fatalf("Expected the exit code and the end of the text, got %.400v", err)
	}
	if text := err.Error(); len(text) > 350 || strings.Contains(text, "\x1b") || !utf8.ValidString(text) {
		t.Errorf("Expected a short and clean text, got %d bytes: %.400q", len(text), text)
	}
}

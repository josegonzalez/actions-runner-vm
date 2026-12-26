package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// setupFile returns the path of a setup script.
func setupFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "setup.sh")
	writeFile(t, path, content)
	return path
}

func withScript(p config.PoolConfig, path string) config.PoolConfig {
	p.Instance.SetupScript = path
	return p
}

const testSetup = "#!/bin/sh\necho pulled\n"

// starting makes Docker answer at every third request.
func starting() func() (*types.ExecResult, error) {
	attempts := 0
	return func() (*types.ExecResult, error) {
		if attempts++; attempts%3 != 0 {
			return &types.ExecResult{ExitCode: 1, Stderr: "cannot connect"}, nil
		}
		return &types.ExecResult{}, nil
	}
}

func TestSetupScript_RunsInBase(t *testing.T) {
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(nestedPool(), setupFile(t, testSetup))}})
	docker := starting()
	bt.b.onDocker = func(context.Context) (*types.ExecResult, error) { return docker() }
	bt.b.onSetup = func(context.Context) (*types.ExecResult, error) {
		return &types.ExecResult{Stdout: "pulled\n"}, nil
	}
	r := bt.run("p1")
	bt.wantState(r.ID, StateIdle, "")
	base := bt.base(0)
	build := strings.Replace(base, types.BasePrefix, types.BuildPrefix, 1)
	prefixes := []string{"docker", "install", "setup", "seal", "register"}
	inBase := []string{
		"docker install " + build,
		"install " + build + " strict",
		"docker info " + build, "docker info " + build, "docker info " + build,
		"setup " + build + " " + testSetup,
		"seal " + build + " " + base,
	}
	inClone := func(name string) []string {
		return []string{"docker info " + name, "docker info " + name, "docker info " + name, "register " + name}
	}
	bt.want(prefixes, append(inBase, inClone(r.Name)...)...)
	if logs := bt.runnerLogs(r.ID); !strings.Contains(logs, "pulled\n") {
		t.Errorf("Expected the output of the script in the logs, got %q", logs)
	}

	// The next one uses the base
	second := bt.run("p1")
	bt.wantState(second.ID, StateIdle, "")
	bt.want(prefixes, slices.Concat(inBase, inClone(r.Name), inClone(second.Name))...)
}

// startSetup creates a runner without cloning whose pool has a setup script. calls are
// the commands that set it up, in their order.
func (tt *tracked) startSetup(script, provider string) (id string, calls []string) {
	tt.Helper()
	p := withScript(tt.m.poolMgr.Get("test-pool").Config, setupFile(tt.T, script))
	p.Instance.Nested, p.Provider = true, provider
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
	tt.m.bases.limits.poll = time.Millisecond
	names := map[string]string{
		dockerInstallScript: "install Docker", installScript: "install", giteaInstallScript: "install",
		setupScript: "setup", startScript: "start", giteaStartScript: "start",
	}
	hook := tt.b.onExec
	tt.b.onExec = func(ctx context.Context, script string) error {
		tt.b.calls.add(names[script])
		if hook != nil {
			return hook(ctx, script)
		}
		return nil
	}
	id, err := tt.m.CreateRunner(context.Background(), "test-pool", func(ctx context.Context, name string) (*types.JITConfig, error) {
		tt.b.calls.add("register")
		return fakeJIT(ctx, name)
	})
	if err != nil {
		tt.Fatal(err)
	}
	tt.m.wg.Wait()
	steps := []string{"install Docker", "install", "docker info", "setup", "register", "start"}
	return id, slices.DeleteFunc(tt.b.calls.get(), func(c string) bool { return !slices.Contains(steps, c) })
}

func TestSetupScript_WithoutCloning(t *testing.T) {
	for _, tc := range []struct {
		typ      types.BackendType
		provider string
		want     []string
	}{
		{types.BackendFirecracker, config.ProviderGitHub, []string{"install Docker", "install", "docker info", "docker info", "docker info", "setup", "register", "start"}},
		{types.BackendFirecracker, config.ProviderGitea, []string{"install Docker", "install", "docker info", "docker info", "docker info", "setup", "register", "start"}},
		{types.BackendDocker, config.ProviderGitHub, []string{"install Docker", "install", "setup", "register", "start"}},
	} {
		t.Run(string(tc.typ)+" "+tc.provider, func(t *testing.T) {
			tt := newTracked(t)
			tt.b.typ = tc.typ
			tt.b.onDocker = starting()
			tt.b.results = map[string]*types.ExecResult{setupScript: {Stdout: "pulled\n", Stderr: "a warning\n"}}
			id, calls := tt.startSetup(testSetup, tc.provider)
			tt.want(id, StateIdle, true)
			if !slices.Equal(calls, tc.want) {
				t.Errorf("Expected %v, got %v", tc.want, calls)
			}
			for _, e := range tt.b.execs {
				if e.cmd[2] == setupScript && e.stdin != testSetup {
					t.Errorf("Expected the script on stdin, got %q", e.stdin)
				}
			}
			logs, err := tt.s.ListRunnerLogs(id, 0)
			if err != nil || len(logs) != 1 || logs[0].Level != logLevelSetup || logs[0].Message != "pulled\na warning\n" {
				t.Errorf("Expected the output of the script, got %+v, %v", logs, err)
			}
		})
	}
}

func TestSetupScript_Fails(t *testing.T) {
	stderr := &types.ExecResult{ExitCode: 3, Stdout: "pulled\n", Stderr: "no space"}
	stdout := &types.ExecResult{ExitCode: 3, Stdout: "no space", Stderr: "\n"}
	const want = "setup script failed with exit code 3: no space"
	for name, result := range map[string]*types.ExecResult{"stderr": stderr, "stdout": stdout} {
		t.Run("without cloning, "+name, func(t *testing.T) {
			tt := newTracked(t)
			tt.b.typ = types.BackendFirecracker
			tt.b.results = map[string]*types.ExecResult{setupScript: result}
			id, calls := tt.startSetup(testSetup, config.ProviderGitHub)
			tt.want(id, StateFailed, false)
			tt.wantMessage(id, want)
			if slices.Contains(calls, "register") {
				t.Errorf("Expected no registration, got %v", calls)
			}
			logs, err := tt.s.ListRunnerLogs(id, 0)
			if err != nil || (len(logs) > 0 && logs[0].Message == "pulled\n") != (result == stderr) {
				t.Errorf("Expected the other output in the logs, got %+v, %v", logs, err)
			}
		})
		t.Run("in a base, "+name, func(t *testing.T) {
			bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(clonePool("p1", "b1"), setupFile(t, testSetup))}})
			bt.b.onSetup = func(context.Context) (*types.ExecResult, error) { return result, nil }
			bt.wantState(bt.run("p1").ID, StateFailed, want)
			bt.wantCount("seal", 0)
			bt.wantCount("register", 0)
			bt.wantCount("delete arvm.build.", 1)
		})
	}
}

func TestSetupScript_LongOutputInLog(t *testing.T) {
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(clonePool("p1", "b1"), setupFile(t, testSetup))}})
	bt.b.onSetup = func(context.Context) (*types.ExecResult, error) {
		return &types.ExecResult{ExitCode: 3, Stderr: strings.Repeat("x", 1<<20) + "the end"}, nil
	}
	bt.run("p1")
	for line := range strings.SplitSeq(bt.log.String(), "\n") {
		if strings.Contains(line, "Failed to build base") && (len(line) > 10<<10 || !strings.Contains(line, "exit code 3") || !strings.Contains(line, "the end")) {
			t.Errorf("Expected the start and the end of the error, got %d bytes", len(line))
		}
	}
}

// The output of a script can be in errors that only arvm's log has.
func TestLongErrorsInLog(t *testing.T) {
	long := errors.New("the start " + strings.Repeat("x", 1<<20) + " the end")
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	late, cancelLate := context.WithTimeout(context.Background(), 0)
	defer cancelLate()
	for message, report := range map[string]func(tt *tracked){
		"Setting up a runner was interrupted": func(tt *tracked) { tt.m.setupFailed(stopped, "r1", long) },
		"Setting up a runner failed after it was started": func(tt *tracked) {
			tt.add("r1", StateBusy, true, 0)
			tt.m.settingUp["r1"] = true
			tt.m.setupFailed(context.Background(), "r1", long)
		},
		"Stopped a step at its time limit": func(tt *tracked) {
			_ = tt.m.limitError(context.Background(), late, time.Second, "r1", long)
		},
	} {
		t.Run(message, func(t *testing.T) {
			tt := newTracked(t)
			report(tt)
			log := tt.log.String()
			if !strings.Contains(log, message) || !strings.Contains(log, "the start") || !strings.Contains(log, "the end") || len(log) > 10<<10 {
				t.Errorf("Expected a short entry with the start and the end of the error, got %d bytes", len(log))
			}
		})
	}
}

func TestSetupScript_Limits(t *testing.T) {
	const limit = 50 * time.Millisecond
	const want = "setup script took longer than 50ms"
	t.Run("without cloning", func(t *testing.T) {
		tt := newTracked(t)
		tt.b.typ = types.BackendFirecracker
		tt.m.limits.setup = limit
		tt.hangIn(setupScript)
		id, _ := tt.startSetup(testSetup, config.ProviderGitHub)
		tt.want(id, StateFailed, false)
		tt.wantMessage(id, want)
	})
	t.Run("in a base", func(t *testing.T) {
		bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(clonePool("p1", "b1"), setupFile(t, testSetup))}})
		bt.m.limits.setup = limit
		bt.b.onSetup = func(ctx context.Context) (*types.ExecResult, error) { return nil, hang(ctx) }
		bt.wantState(bt.run("p1").ID, StateFailed, want)
		bt.wantCount("delete arvm.build.", 1)
	})

	// What the script printed until then is in the error, and so in the logs
	stopped := &types.ExecResult{ExitCode: -1, Stdout: "pulling one\npulling two\n", Stderr: "slow network\n"}
	const wantOutput = want + ", output: pulling one\npulling two\nslow network"
	t.Run("output without cloning", func(t *testing.T) {
		tt := newTracked(t)
		tt.b.typ = types.BackendFirecracker
		tt.m.limits.setup = limit
		tt.b.results = map[string]*types.ExecResult{setupScript: stopped}
		tt.hangIn(setupScript)
		id, _ := tt.startSetup(testSetup, config.ProviderGitHub)
		tt.want(id, StateFailed, false)
		tt.wantMessage(id, wantOutput)
		logs, err := tt.s.ListRunnerLogs(id, 0)
		if err != nil || !slices.ContainsFunc(logs, func(l store.RunnerLog) bool { return strings.Contains(l.Message, wantOutput) }) {
			t.Errorf("Expected the output in the logs, got %+v, %v", logs, err)
		}
	})
	// The installation can use up the time that the script would have had
	for name, tc := range map[string]struct {
		result *types.ExecResult
		want   string
	}{
		"output at the limit of all steps":    {stopped, "took longer than 1m0s: setup script failed: signal: killed: context deadline exceeded, output: pulling one\npulling two\nslow network"},
		"no output at the limit of all steps": {nil, "took longer than 1m0s"},
	} {
		t.Run(name, func(t *testing.T) {
			tt := newTracked(t)
			tt.b.results = map[string]*types.ExecResult{setupScript: tc.result}
			tt.hangIn(setupScript)
			limited, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			cfg := config.InstanceConfig{User: config.DefaultUser, SetupScript: setupFile(t, testSetup)}
			err := tt.m.prepareInstance(limited, tt.b.asBackend(), "r1", "r1", tt.m.software(config.ProviderGitHub), cfg, func(err error) error {
				return tt.m.limitError(context.Background(), limited, time.Minute, "r1", err)
			})
			if err == nil || err.Error() != tc.want {
				t.Errorf("Expected the error %q, got %v", tc.want, err)
			}
		})
	}
	t.Run("output in a base", func(t *testing.T) {
		bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(clonePool("p1", "b1"), setupFile(t, testSetup))}})
		bt.m.limits.setup = limit
		bt.b.onSetup = func(ctx context.Context) (*types.ExecResult, error) { return stopped, hang(ctx) }
		bt.wantState(bt.run("p1").ID, StateFailed, wantOutput)
	})

	// The time for the script comes on top of that for the rest
	left := func(ctx context.Context) time.Duration {
		end, ok := ctx.Deadline()
		if !ok {
			return 0
		}
		return time.Until(end).Round(time.Minute)
	}
	for script, want := range map[string]time.Duration{"": 30 * time.Minute, testSetup: time.Hour} {
		t.Run(fmt.Sprintf("whole limit, script=%v", script != ""), func(t *testing.T) {
			path := ""
			if script != "" {
				path = setupFile(t, script)
			}
			bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(clonePool("p1", "b1"), path)}})
			bt.b.onBuild = func(ctx context.Context) (*types.ExecResult, error) {
				if got := left(ctx); got != want {
					t.Errorf("Expected %s for a build, got %s", want, got)
				}
				return &types.ExecResult{}, nil
			}
			bt.wantState(bt.run("p1").ID, StateIdle, "")

			tt := newTracked(t)
			p := withScript(tt.m.poolMgr.Get("test-pool").Config, path)
			tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
			checked := false
			tt.b.onExec = func(ctx context.Context, script string) error {
				if got := left(ctx); script == installScript && got != want {
					t.Errorf("Expected %s without cloning, got %s", want, got)
				}
				checked = checked || script == installScript
				return nil
			}
			tt.start()
			tt.m.wg.Wait()
			if !checked {
				t.Error("Expected the runner to be installed")
			}
		})
	}
}

func TestSetupScript_Hash(t *testing.T) {
	b, err := orbstack.New(config.BackendConfig{Name: "b1"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{runnerVersion: "1.0.0", giteaRunnerVersion: "1.0.0"}
	hash := func(path, provider string) (string, error) {
		return (&bases{m: m}).hash(b, baseSpec{types.InstanceSpec{Name: "r", Image: "ubuntu:24.04", Nested: true, SetupScript: path, User: config.RootUser}, provider})
	}
	// The hashes from before there were setup scripts, so that bases are kept
	for provider, want := range map[string]string{config.ProviderGitHub: "0a2d43a26e68", config.ProviderGitea: "30747af3a412"} {
		none, err := hash("", provider)
		if err != nil || none != want {
			t.Errorf("Expected %s without a script for %s, got %s, %v", want, provider, none, err)
		}
		first, err := hash(setupFile(t, testSetup), provider)
		if err != nil || first == none {
			t.Errorf("Expected another hash with a script, got %s, %v", first, err)
		}
		if other, err := hash(setupFile(t, testSetup), provider); err != nil || other != first {
			t.Errorf("Expected the path not to matter, got %s and %s, %v", first, other, err)
		}
		// Neither is valid UTF-8, which JSON strings cannot tell apart
		one, err1 := hash(setupFile(t, testSetup+"\xfe"), provider)
		two, err2 := hash(setupFile(t, testSetup+"\xff"), provider)
		if err := errors.Join(err1, err2); err != nil || one == two || one == first {
			t.Errorf("Expected one byte to matter, got %s, %s and %s, %v", first, one, two, err)
		}
	}
	for _, path := range []string{filepath.Join(t.TempDir(), "missing"), setupFile(t, "echo pulled\n")} {
		if _, err := hash(path, config.ProviderGitHub); err == nil || !strings.Contains(err.Error(), "setup_script") {
			t.Errorf("Expected an error for %s, got %v", path, err)
		}
	}
}

// A base must have what its hash says.
func TestSetupScript_ChangesDuringBuild(t *testing.T) {
	for _, tc := range []struct{ name, changes, during string }{
		{"script while the machine is created", "script", "create"},
		{"script while the runner is installed", "script", "install"},
		{"user data while the machine is created", "user data", "create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script, userData := setupFile(t, testSetup), setupFile(t, "#cloud-config\n")
			bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withScript(clonePool("p1", "b1"), script)}})
			bt.b.keyFile = userData
			changed := false
			change := func(step string) {
				if changed || step != tc.during {
					return
				}
				changed = true
				path := map[string]string{"script": script, "user data": userData}[tc.changes]
				writeFile(t, path, "#!/bin/sh\necho new\n")
			}
			bt.b.onCreate = func(context.Context, string) error { change("create"); return nil }
			bt.b.onBuild = func(context.Context) (*types.ExecResult, error) { change("install"); return &types.ExecResult{}, nil }
			bt.wantState(bt.run("p1").ID, StateFailed, "the user data or the setup script changed while the base was built")
			bt.wantCount("setup", 0)
			bt.wantCount("seal", 0)
			bt.wantCount("delete arvm.build.", 1)

			bt.wantState(bt.run("p1").ID, StateIdle, "")
			bt.wantCount("setup", 1)
		})
	}
}

func TestSetupScript_Shell(t *testing.T) {
	run := func(t *testing.T, script string) (stdout, stderr string, code int) {
		t.Helper()
		root := t.TempDir()
		cmd := exec.Command("bash", "-c", strings.ReplaceAll(setupScript, "/root", root))
		cmd.Stdin = strings.NewReader(script)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); cmd.ProcessState == nil {
			t.Fatal(err)
		}
		if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
			t.Errorf("Expected no copy of the script, got %v, %v", left, err)
		}
		return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
	}
	if stdout, stderr, code := run(t, "#!/bin/bash\nread -r x; echo \"[$x] $#\"\n"); stdout != "[] 0\n" || stderr != "" || code != 0 {
		t.Errorf("Expected an empty stdin and no arguments, got %q, %q, %d", stdout, stderr, code)
	}
	if stdout, stderr, code := run(t, "#!/bin/sh\necho pulled\necho no space >&2\nexit 3\n"); stdout != "pulled\n" || stderr != "no space\n" || code != 3 {
		t.Errorf("Expected the output and the exit code, got %q, %q, %d", stdout, stderr, code)
	}
	if stdout, _, code := run(t, "#!/usr/bin/awk -f\nBEGIN { print \"awk\" }\n"); stdout != "awk\n" || code != 0 {
		t.Errorf("Expected the first line to choose the interpreter, got %q, %d", stdout, code)
	}
	if _, stderr, code := run(t, "#!/missing\n"); stderr == "" || code == 0 {
		t.Errorf("Expected an error without the interpreter, got %q, %d", stderr, code)
	}
}

// startScriptIn returns a start script for the runner in dir. It uses no files outside
// of dir, except for its log.
func startScriptIn(dir, log, script string) string {
	return strings.NewReplacer(runnerLogPath, log, jobusage.Path, "/dev/null/usage",
		"/home/runner/actions-runner", dir, "/home/runner/gitea-runner", dir,
		"/etc/environment", filepath.Join(dir, "environment"),
		"/opt/hostedtoolcache", filepath.Join(dir, "hostedtoolcache"),
	).Replace(script)
}

// A script can create /home/runner after the runner was installed in /root.
func TestSetupScript_CreatesHome(t *testing.T) {
	dir := t.TempDir()
	home, root := filepath.Join(dir, "home"), filepath.Join(dir, "root")
	runner := filepath.Join(root, "actions-runner")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	p := withScript(clonePool("p1", "b1"), setupFile(t, "#!/bin/sh\nmkdir '"+home+"'\n"))
	p.Instance.User = config.RootUser // Others always have a home
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{p}})
	replace := strings.NewReplacer(runnerLogPath, filepath.Join(dir, "log"), jobusage.Path, "/dev/null/usage", "/home/runner", home, "/root", root,
		"/etc/environment", filepath.Join(dir, "environment"), "/opt/hostedtoolcache", filepath.Join(dir, "tools"))
	bt.b.onExec = func(id string, cmd []string, stdin io.Reader) *types.ExecResult {
		if cmd[2] == installScript {
			bt.b.record("install %s", id)
			writeScript(t, filepath.Join(runner, "run.sh"), "touch started")
			return &types.ExecResult{}
		}
		real := exec.Command("bash", append([]string{"-c", replace.Replace(cmd[2])}, cmd[3:]...)...)
		real.Stdin = stdin
		if output, err := real.CombinedOutput(); err != nil {
			return &types.ExecResult{ExitCode: 1, Stderr: string(output)}
		}
		return &types.ExecResult{}
	}
	bt.wantState(bt.run("p1").ID, StateIdle, "")
	bt.wantCount("install", 1)
	if !exists(t, home) {
		t.Error("Expected the script to create the directory")
	}
	waitFor(t, func() bool { return exists(t, filepath.Join(runner, "started")) })
}

// startTest runs a start script with a runner that writes its variables to a file.
type startTest struct {
	dir    string
	script string
	runner string
	env    []string
	// args and variables are for the script
	args      []string
	variables string
}

func newStartTest(t *testing.T, provider string) *startTest {
	t.Helper()
	st := &startTest{dir: t.TempDir(), script: startScript, runner: "run.sh", env: []string{"PATH=/usr/bin:/bin"}, args: startArgs("", config.RootUser, "", types.BackendDocker)}
	st.args = append([]string{"start"}, st.args...)
	if provider == config.ProviderGitea {
		st.script, st.runner = giteaStartScript, "gitea-runner"
	}
	writeScript(t, filepath.Join(st.dir, st.runner), `echo "arguments: $*"; env -0 >variables; mv variables started`)
	return st
}

// run returns the variables of the runner and its log.
func (st *startTest) run(t *testing.T) (vars map[string]string, log string) {
	t.Helper()
	logFile := filepath.Join(st.dir, "log")
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, append([]string{"-c", startScriptIn(st.dir, logFile, st.script)}, st.args...)...)
	cmd.Env = st.env
	cmd.Stdin = startInput("config", st.variables)
	if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("Unexpected result: %v, %q", err, output)
	}
	started := filepath.Join(st.dir, "started")
	waitFor(t, func() bool { return exists(t, started) })
	data, err := os.ReadFile(started)
	if err != nil {
		t.Fatal(err)
	}
	vars = make(map[string]string)
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(data), "\x00"), "\x00") {
		name, value, _ := strings.Cut(entry, "=")
		vars[name] = value
	}
	output, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	return vars, string(output)
}

var providers = []string{config.ProviderGitHub, config.ProviderGitea}

func TestStartScript_Environment(t *testing.T) {
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			st := newStartTest(t, provider)
			st.env = []string{"PATH=/opt/img:/usr/bin:/bin", "KEPT=instance", "REPLACED=instance", "NAME=instance", "VALUE=instance"}
			writeFile(t, filepath.Join(st.dir, "environment"), strings.Join([]string{
				"# x",
				`PATH="/opt/t/bin:/usr/bin::relative:/opt/t/bin:$HOME/bin:/opt/*"`,
				"JAVA_HOME=/opt/java 21",
				"export Q='a b'",
				"2X=1",
				"D=$(touch marker)",
				"B=`touch marker`",
				"REPLACED=file",
				"QUOTE='",
				"EMPTY=",
				"  INDENTED=1  ",
				"WINDOWS=\"1\"\r",
				"no assignment",
				"TWICE=1",
				"TWICE=2",
				"LAST=no newline",
			}, "\n"))
			vars, _ := st.run(t)
			for name, want := range map[string]string{
				"PATH": "/opt/t/bin:/opt/*:/opt/img:/usr/bin:/bin", "JAVA_HOME": "/opt/java 21", "Q": "a b",
				"D": "$(touch marker)", "B": "`touch marker`", "KEPT": "instance", "REPLACED": "file",
				"NAME": "instance", "VALUE": "instance", "QUOTE": "'", "EMPTY": "", "INDENTED": "1",
				"WINDOWS": "1", "TWICE": "2", "LAST": "no newline",
			} {
				if got, ok := vars[name]; !ok || got != want {
					t.Errorf("Expected %s=%q, got %q", name, want, got)
				}
			}
			if _, ok := vars["2X"]; ok || exists(t, filepath.Join(st.dir, "marker")) {
				t.Error("Expected the other lines to be skipped, and nothing to run")
			}
		})
	}
}

func TestStartScript_NamesOfTheScript(t *testing.T) {
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			// SHELLOPTS would keep the runner from doing anything
			st := newStartTest(t, provider)
			writeFile(t, filepath.Join(st.dir, "environment"), "UID=5\nEUID=5\nPPID=5\nBASHOPTS=x\nBASH_VERSINFO=5\nSHELLOPTS=noexec\nRUNNER_LOG=/x\nACTIONS_RUNNER_INPUT_JITCONFIG=file\n")
			vars, log := st.run(t)
			if vars["RUNNER_LOG"] != "/x" || !strings.HasPrefix(log, "arguments:") {
				t.Errorf("Expected the variable and the output in the log, got %v and %q", vars, log)
			}
			if provider == config.ProviderGitHub && vars["ACTIONS_RUNNER_INPUT_JITCONFIG"] != "config" {
				t.Errorf("Expected the JIT config to stay, got %v", vars)
			}
		})
	}
}

// bash runs the file in BASH_ENV before anything else, but that is only for the runner.
func TestStartScript_BashEnv(t *testing.T) {
	for _, provider := range providers {
		for _, content := range []string{"echo noise\n", "exit 3\n"} {
			t.Run(provider+" "+content, func(t *testing.T) {
				st := newStartTest(t, provider)
				file := filepath.Join(st.dir, "bash-env")
				writeFile(t, file, content)
				writeFile(t, filepath.Join(st.dir, "environment"), "BASH_ENV="+file+"\n")
				vars, _ := st.run(t)
				if want := filepath.Join(st.dir, "hostedtoolcache"); vars["RUNNER_TOOL_CACHE"] != want || vars["BASH_ENV"] != file {
					t.Errorf("Expected the tool cache %s and the variable, got %v", want, vars)
				}
			})
		}
	}
}

// An image can have a link in place of the configuration.
func TestStartScript_ConfigurationIsLink(t *testing.T) {
	st := newStartTest(t, config.ProviderGitea)
	other := filepath.Join(st.dir, "other")
	writeFile(t, other, "kept")
	if err := os.Symlink(other, filepath.Join(st.dir, "arvm.yaml")); err != nil {
		t.Fatal(err)
	}
	st.run(t)
	if data, err := os.ReadFile(other); err != nil || string(data) != "kept" {
		t.Errorf("Expected the target of the link not to change, got %q, %v", data, err)
	}
}

func TestStartScript_ToolCache(t *testing.T) {
	inDir := func(name string) func(t *testing.T, st *startTest) {
		return func(t *testing.T, st *startTest) {
			t.Helper()
			if err := os.MkdirAll(filepath.Join(st.dir, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	file := func(name, content string) func(t *testing.T, st *startTest) {
		return func(t *testing.T, st *startTest) { t.Helper(); writeFile(t, filepath.Join(st.dir, name), content) }
	}
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, st *startTest)
		// The tool cache for each provider. arvm's directory is "default". GitHub's
		// runner reads all three variables itself
		github, gitea string
	}{
		{"nothing", nil, "default", "default"},
		{"directory exists", inDir("hostedtoolcache"), "default", "default"},
		{"empty in the file", file("environment", "RUNNER_TOOL_CACHE=\n"), "default", "default"},
		{"RUNNER_TOOL_CACHE", file("environment", "RUNNER_TOOL_CACHE=/x\n"), "/x", "/x"},
		{"RUNNER_TOOLSDIRECTORY", file("environment", "RUNNER_TOOLSDIRECTORY=/x\n"), "", "/x"},
		{"AGENT_TOOLSDIRECTORY", file("environment", "AGENT_TOOLSDIRECTORY=/x\n"), "", "/x"},
		{"all", file("environment", "AGENT_TOOLSDIRECTORY=/x\nRUNNER_TOOLSDIRECTORY=/y\nRUNNER_TOOL_CACHE=/z\n"), "/z", "/z"},
		{"two", file("environment", "AGENT_TOOLSDIRECTORY=/x\nRUNNER_TOOLSDIRECTORY=/y\n"), "", "/y"},
		{"instance", func(_ *testing.T, st *startTest) { st.env = append(st.env, "AGENT_TOOLSDIRECTORY=/x") }, "", "/x"},
		{"used before", inDir("_work/_tool"), "", "default"},
		{".env of the runner", file(".env", "LANG=C\nAGENT_TOOLSDIRECTORY=/x\n"), "", "default"},
		{"other .env of the runner", file(".env", "LANG=C\n"), "default", "default"},
		{"cannot be created", file("hostedtoolcache", ""), "", ""},
	} {
		for provider, want := range map[string]string{config.ProviderGitHub: tc.github, config.ProviderGitea: tc.gitea} {
			t.Run(tc.name+" "+provider, func(t *testing.T) {
				st := newStartTest(t, provider)
				if tc.prepare != nil {
					tc.prepare(t, st)
				}
				vars, log := st.run(t)
				tools := filepath.Join(st.dir, "hostedtoolcache")
				if want == "default" {
					want = tools
					writeFile(t, filepath.Join(tools, "tool"), "")
				}
				if got := vars["RUNNER_TOOL_CACHE"]; got != want {
					t.Errorf("Expected the tool cache %q, got %q", want, got)
				}
				if provider == config.ProviderGitea {
					// It only takes the tool cache from its configuration
					configured, err := os.ReadFile(filepath.Join(st.dir, "arvm.yaml"))
					hasConfig := err == nil && string(configured) == "runner: {envs: {RUNNER_TOOL_CACHE: \"${RUNNER_TOOL_CACHE}\"}}\n"
					wantLog := "arguments: daemon\n"
					if want != "" {
						wantLog = "arguments: --config arvm.yaml daemon\n"
					}
					if hasConfig != (want != "") || log != wantLog {
						t.Errorf("Expected a configuration: %v, got %q and %q, %v", want != "", configured, log, err)
					}
				}
			})
		}
	}
}

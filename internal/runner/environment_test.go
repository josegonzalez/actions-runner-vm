package runner

import (
	"bytes"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// everyByte has all that a value can have.
func everyByte() string {
	var b strings.Builder
	for c := 1; c < 256; c++ {
		if c != '\n' {
			b.WriteByte(byte(c))
		}
	}
	return b.String()
}

func TestStartScript_PoolVariables(t *testing.T) {
	env := map[string]string{
		"Z": "3", "Q": "a 'b' $HOME", "EMPTY": "", "SPACES": " \t a \t ", "UTF8": "Grüße 🚀", "BYTES": everyByte(), "EQUALS": "=a=b",
		"BACKSLASH": `\n\`, "WINDOWS": "a\r", "COMMAND": "$(touch marker)`touch marker`",
		// Names that the script or bash use
		"LINE": "1", "ARVM_RUN": "2", "ARVM_VARIABLES": "3", "ARVM_CONFIG": "4", "ARVM_USER": "5", "CONFIG": "6", "RUNNER_LOG": "/x", "DIR": "7", "LC_ALL": "xx",
		"PATH": "/opt/pool:/usr/bin",
	}
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			st := newStartTest(t, provider)
			st.env = []string{"PATH=/usr/bin:/bin", "X=1", "Y=1", "Z=1"}
			st.variables = jobVariables(config.InstanceConfig{Env: env, JobStartedHook: "/host/a"})
			writeFile(t, filepath.Join(st.dir, "environment"), "Y=2\nZ=2\nPath=/opt/other\nPATH=/opt/file\nACTIONS_RUNNER_HOOK_JOB_STARTED=/x\n")
			vars, log := st.run(t)
			want := map[string]string{"X": "1", "Y": "2", "Path": "/opt/other", "ACTIONS_RUNNER_HOOK_JOB_STARTED": startedHookPath}
			for name, value := range env {
				want[name] = value
			}
			want["PATH"] = "/opt/pool:/opt/file:/usr/bin:/bin"
			for name, value := range want {
				if got, ok := vars[name]; !ok || got != value {
					t.Errorf("Expected %s=%q, got %q", name, value, got)
				}
			}
			if _, ok := vars["ACTIONS_RUNNER_HOOK_JOB_COMPLETED"]; ok {
				t.Error("Expected no variable for the other hook")
			}
			if exists(t, filepath.Join(st.dir, "marker")) || !strings.Contains(log, "arguments:") {
				t.Errorf("Expected nothing to run and the output in the log, got %q", log)
			}
			if provider == config.ProviderGitea {
				if data, err := os.ReadFile(filepath.Join(st.dir, ".runner")); err != nil || string(data) != "config\n" {
					t.Errorf("Expected only the registration in the file, got %q, %v", data, err)
				}
			}
		})
	}
}

// bash evaluates the values of some names, which could run a command as root.
func TestStartScript_BashNames(t *testing.T) {
	names := append([]string{
		"BASH_SUBSHELL", "BASH_ARGV0", "BASH_COMPAT", "BASH_MONOSECONDS", "ACTIONS_RUNNER_INPUT_URL", "actions_runner_input_jitconfig",
	}, config.BashNames...)
	others := []string{"COLUMNS", "FUNCNEST", "HISTSIZE", "LINES", "MAILCHECK", "OPTARG", "TMOUT", "A"}
	for _, provider := range providers {
		st := newStartTest(t, provider)
		value := "a[$(touch " + st.dir + "/marker)0]"
		writeFile(t, filepath.Join(st.dir, "environment"), strings.Join(append(names, others...), "="+value+"\n")+"="+value+"\n")
		vars, _ := st.run(t)
		for _, name := range names {
			if vars[name] == value {
				t.Errorf("%s: expected %s to be skipped", provider, name)
			}
		}
		if vars["A"] != value || exists(t, filepath.Join(st.dir, "marker")) {
			t.Errorf("%s: expected the other variables and no command, got %v", provider, vars)
		}
	}
}

// Nothing in a terminal can stop the runner, whatever version of bash an instance has.
func TestStartScript_Signals(t *testing.T) {
	for _, provider := range providers {
		st := newStartTest(t, provider)
		writeScript(t, filepath.Join(st.dir, st.runner), "kill -INT $$; kill -QUIT $$; echo survived; env -0 >variables; mv variables started")
		if _, log := st.run(t); log != "survived\n" {
			t.Errorf("%s: expected the runner to ignore the signals, got %q", provider, log)
		}
	}
}

func TestStartScript_PoolToolCache(t *testing.T) {
	for _, provider := range providers {
		st := newStartTest(t, provider)
		st.variables = "AGENT_TOOLSDIRECTORY=/x\n"
		vars, _ := st.run(t)
		want := map[string]string{config.ProviderGitHub: "", config.ProviderGitea: "/x"}[provider]
		if vars["AGENT_TOOLSDIRECTORY"] != "/x" || vars["RUNNER_TOOL_CACHE"] != want || exists(t, filepath.Join(st.dir, "hostedtoolcache")) {
			t.Errorf("%s: expected the tool cache of the pool, got %v", provider, vars)
		}
	}
}

// asUser makes a start script start the runner as another user, which is this one.
func (st *startTest) asUser(t *testing.T, bin string) {
	t.Helper()
	user := "tester:x:" + strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()) + "::" + st.dir + ":/bin/sh"
	writeScript(t, filepath.Join(bin, "getent"), "echo '"+user+"'")
	writeScript(t, filepath.Join(bin, "setpriv"), `shift 3; exec "$@"`)
	if err := os.Symlink(st.dir, filepath.Join(st.dir, "actions-runner")); err != nil {
		t.Fatal(err)
	}
	st.script = strings.ReplaceAll(st.script, `cd "$ARVM_HOME/gitea-runner"`, `cd "$ARVM_HOME"`)
	st.args = []string{"start", "", "tester", "", "container"}
}

// Everyone on the host can see the arguments of processes in a container. The runner must
// also have the process ID of the background job, for what follows it.
func TestStartScript_Arguments(t *testing.T) {
	for _, provider := range providers {
		for _, user := range []bool{false, true} {
			t.Run(provider+" "+strconv.FormatBool(user), func(t *testing.T) {
				st := newStartTest(t, provider)
				bin := t.TempDir()
				if user {
					st.asUser(t, bin)
				}
				real := func(name string) string { // A Mac has no setpriv, which is always replaced
					path, _ := exec.LookPath(name)
					return path
				}
				calls, pids := filepath.Join(st.dir, "calls"), filepath.Join(st.dir, "pids")
				measured := filepath.Join(st.dir, "measured")
				for _, name := range []string{"nohup", "env", "sh", "setpriv"} {
					path := filepath.Join(bin, name)
					run := "exec '" + real(name) + `' "$@"`
					if data, err := os.ReadFile(path); err == nil {
						_, run, _ = strings.Cut(string(data), "\n")
					}
					writeScript(t, path, `echo "`+name+` $*" >>'`+calls+`'
case "$*" in *arvm-usage*) ;; *) echo $$ >>'`+pids+`' ;; esac
`+run)
				}
				// The script that measures the job is the only other process
				const clean = "env -i PATH="
				usageBin := t.TempDir()
				writeScript(t, filepath.Join(usageBin, "bash"), "{ printf '%s\\n' \"$@\"; echo ==; /usr/bin/env; } >'"+measured+".new'; mv '"+measured+".new' '"+measured+"'")
				if !strings.Contains(st.script, clean) {
					t.Fatal("Expected that the measuring script starts without variables")
				}
				st.script = strings.Replace(st.script, clean, clean+usageBin+":", 1)
				writeScript(t, filepath.Join(st.dir, st.runner), "echo $$ >>'"+pids+`'; /usr/bin/env -0 >variables; echo "home $HOME"; mv variables started`)
				st.env = []string{"PATH=" + bin + ":/usr/bin:/bin:/usr/sbin"} // chown is there on a Mac
				// Root must not start these
				other := t.TempDir()
				for _, name := range []string{"nohup", "setpriv"} {
					writeScript(t, filepath.Join(other, name), "echo other >>'"+calls+"'")
				}
				st.variables = "A=s3cret\nRUNNER_TOOL_CACHE=/s3cret\nPATH=" + other + "\n"
				writeFile(t, filepath.Join(st.dir, "environment"), "B=s3cret\n")
				vars, log := st.run(t)
				if vars["A"] != "s3cret" || vars["B"] != "s3cret" {
					t.Errorf("Expected the variables, got %v", vars)
				}
				if wantHome := "home " + st.dir + "\n"; user && log != wantHome {
					t.Errorf("Expected %q, got %q", wantHome, log)
				}
				data, err := os.ReadFile(calls)
				if err != nil || !strings.Contains(string(data), "nohup ") || strings.Contains(string(data), "setpriv ") != user {
					t.Fatalf("Unexpected calls %q, %v", data, err)
				}
				if strings.Contains(string(data), "s3cret") || strings.Contains(string(data), "other") || !strings.HasPrefix(vars["PATH"], other+":") {
					t.Errorf("Expected no values in the arguments and no programs of the pool, got %q with %s", data, vars["PATH"])
				}
				ids, err := os.ReadFile(pids)
				if list := strings.Fields(string(ids)); err != nil || len(list) < 2 || len(slices.Compact(list)) != 1 {
					t.Fatalf("Expected a single process, got %q, %v", ids, err)
				}
				waitFor(t, func() bool { return exists(t, measured) })
				data, err = os.ReadFile(measured)
				if err != nil {
					t.Fatal(err)
				}
				args, env, _ := strings.Cut(string(data), "\n==\n")
				// It waits for the process of the runner
				if want := "\narvm-usage\ncontainer\n" + strings.Fields(string(ids))[0]; !strings.Contains(args+"\n", want+"\n") {
					t.Errorf("Expected %q in the arguments, got %q", want, args)
				}
				if strings.Contains(args, "s3cret") || slices.Contains(strings.Split(args, "\n"), "config") {
					t.Errorf("Expected no values and no credentials in the arguments, got %q", args)
				}
				for line := range strings.Lines(env) {
					switch name, _, _ := strings.Cut(line, "="); name {
					case "PATH", "LC_ALL", "PWD", "SHLVL", "_":
					default:
						t.Errorf("Expected no other variables for the measuring script, got %q", line)
					}
				}
				if strings.Contains(env, other) || !strings.Contains(env, "PATH="+usageBin) {
					t.Errorf("Expected a PATH without the pool's, got %q", env)
				}
			})
		}
	}
}

func TestHookScript(t *testing.T) {
	dir := t.TempDir()
	path, other := filepath.Join(dir, "arvm", "job-started.sh"), filepath.Join(dir, "other")
	writeFile(t, other, "kept")
	copyHook := func(content string) {
		t.Helper()
		cmd := exec.Command("bash", "-c", "umask 077\n"+hookScript, "hook", path)
		cmd.Stdin = strings.NewReader(content)
		if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
			t.Fatalf("Unexpected result: %v, %q", err, output)
		}
	}
	copyHook("first")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	content := "echo hello\n" + everyByte()
	copyHook(content)
	if data, err := os.ReadFile(path); err != nil || string(data) != content {
		t.Errorf("Expected the hook, got %q, %v", data, err)
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "kept" {
		t.Errorf("Expected the target of the link not to change, got %q, %v", data, err)
	}
	for _, p := range []string{filepath.Dir(path), path} {
		if info, err := os.Lstat(p); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("Expected that all users can read %s, got %v, %v", p, info, err)
		}
	}
}

func TestReadJobHook(t *testing.T) {
	if script, err := ReadJobHook(setupFile(t, "echo a\n")); err != nil || string(script) != "echo a\n" {
		t.Errorf("Expected a script without an interpreter to be fine, got %q, %v", script, err)
	}
	for want, path := range map[string]string{
		"Windows line endings":  setupFile(t, "echo a\r\necho b\r\n"),
		"larger than 1 MiB":     setupFile(t, strings.Repeat("a", maxSetupScript+1)),
		"not a regular file":    t.TempDir(),
		"no such file or direc": "/missing/hook",
	} {
		if _, err := ReadJobHook(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Expected %q, got %v", want, err)
		}
	}
}

// scripts are the names of the scripts that a runner needs.
var scripts = map[string]string{
	dockerInstallScript: "docker", userScript: "user", installScript: "install", giteaInstallScript: "install", setupScript: "setup",
	ownerScript: "owner", hookScript: "hook", startScript: "start", giteaStartScript: "start",
}

func TestJobHooks_Copied(t *testing.T) {
	started, completed := setupFile(t, "echo started\n"), setupFile(t, "echo completed\n")
	for _, tc := range []struct {
		name                 string
		started, completed   string
		result               *types.ExecResult // Of a copy
		want                 []string
		wantState            State
		wantInput, wantError string
	}{
		{"none", "", "", nil, nil, StateIdle, "secret\n", ""},
		{"one", "", completed, nil, []string{completedHookPath + ":echo completed\n"}, StateIdle,
			"secret\n\nACTIONS_RUNNER_HOOK_JOB_COMPLETED=" + completedHookPath + "\n", ""},
		{"two", started, completed, nil, []string{startedHookPath + ":echo started\n", completedHookPath + ":echo completed\n"}, StateIdle,
			"secret\n\nACTIONS_RUNNER_HOOK_JOB_STARTED=" + startedHookPath + "\nACTIONS_RUNNER_HOOK_JOB_COMPLETED=" + completedHookPath + "\n", ""},
		{"cannot be read", "/missing", "", nil, nil, StateFailed, "", "failed to read job_started_hook"},
		{"cannot be copied", started, "", &types.ExecResult{ExitCode: 1, Stderr: "disk full"}, []string{startedHookPath + ":echo started\n"}, StateFailed, "", "failed to copy job_started_hook: exit code 1: disk full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := newTracked(t)
			if tc.result != nil {
				tt.b.results = map[string]*types.ExecResult{hookScript: tc.result}
			}
			p := tt.m.poolMgr.Get("test-pool").Config
			p.Instance.JobStartedHook, p.Instance.JobCompletedHook = tc.started, tc.completed
			tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
			id := tt.start()
			tt.m.wg.Wait()
			tt.want(id, tc.wantState, tc.wantState == StateIdle)
			if r := tt.m.Get(id); r == nil || !strings.HasPrefix(r.ErrorMessage, tc.wantError) {
				t.Errorf("Expected the error %q, got %+v", tc.wantError, r)
			}
			var copied []string
			input := ""
			for _, e := range tt.b.execs {
				switch scripts[e.cmd[2]] {
				case "hook":
					copied = append(copied, e.cmd[4]+":"+e.stdin)
				case "start":
					input = e.stdin
				}
			}
			if !slices.Equal(copied, tc.want) || input != tc.wantInput {
				t.Errorf("Expected the hooks %q and the input %q, got %q and %q", tc.want, tc.wantInput, copied, input)
			}
		})
	}
}

// The variables and hooks are not in a base. It is prepared for another tool cache than
// that of the pool, so each clone needs that check.
func TestPoolVariables_Cloning(t *testing.T) {
	plain, other := clonePool("p1", "b1"), clonePool("p2", "b1")
	plain.Instance.User, other.Instance.User = "runner", "runner"
	other.Instance.Env = map[string]string{"A": "1", "RUNNER_TOOL_CACHE": "/x"}
	other.Instance.JobStartedHook = setupFile(t, "echo a\n")
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{plain, other}})
	inputs := map[string]string{} // By the instance and the script
	bt.b.onExec = func(id string, cmd []string, stdin io.Reader) *types.ExecResult {
		if name := scripts[cmd[2]]; name == "owner" || name == "hook" || name == "start" {
			if stdin == nil {
				inputs[id+" "+name] = "none"
				return nil
			}
			data, err := io.ReadAll(stdin)
			if err != nil {
				t.Error(err)
			}
			inputs[id+" "+name] = string(data)
		}
		return nil
	}
	first, second := bt.run("p1"), bt.run("p2")
	bt.wantState(first.ID, StateIdle, "")
	bt.wantState(second.ID, StateIdle, "")
	bt.wantCount("seal", 1)
	build := strings.Replace(bt.base(0), types.BasePrefix, types.BuildPrefix, 1)
	lines := "A=1\nRUNNER_TOOL_CACHE=/x\nACTIONS_RUNNER_HOOK_JOB_STARTED=" + startedHookPath + "\n"
	start := inputs[first.Name+" start"]
	want := map[string]string{
		build + " owner": "none", first.Name + " start": start,
		second.Name + " owner": lines, second.Name + " hook": "echo a\n", second.Name + " start": start + "\n" + lines,
	}
	if strings.Count(start, "\n") != 1 || !maps.Equal(inputs, want) {
		t.Errorf("Expected the inputs %q, got %q", want, inputs)
	}
}

func TestPoolVariables_NotLogged(t *testing.T) {
	tt := newTracked(t)
	var log bytes.Buffer
	tt.m.log = logging.NewWithOutput("debug", &log)
	p := tt.m.poolMgr.Get("test-pool").Config
	p.Instance.Env = map[string]string{"A": "s3cret"}
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
	id := tt.start()
	tt.m.wg.Wait()
	tt.want(id, StateIdle, true)
	for _, e := range tt.b.execs {
		if strings.Contains(strings.Join(e.cmd, " "), "s3cret") {
			t.Errorf("Expected no value in the arguments, got %q", e.cmd)
		}
	}
	if strings.Contains(log.String(), "s3cret") {
		t.Errorf("Expected no value in the log, got %s", log.String())
	}
}

func TestPoolVariables_WithoutCloning(t *testing.T) {
	tt := newTracked(t)
	p := withUserName(tt.m.poolMgr.Get("test-pool").Config, "runner")
	p.Instance.Env = map[string]string{"AGENT_TOOLSDIRECTORY": "/x"}
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
	id := tt.start()
	tt.m.wg.Wait()
	tt.want(id, StateIdle, true)
	var inputs []string
	for _, e := range tt.b.execs {
		if e.cmd[2] == ownerScript {
			inputs = append(inputs, e.stdin)
		}
	}
	if !slices.Equal(inputs, []string{"AGENT_TOOLSDIRECTORY=/x\n"}) {
		t.Errorf("Expected the script to run once with the variables, got %q", inputs)
	}
}

func TestSetsToolCache(t *testing.T) {
	for name, want := range map[string]bool{"RUNNER_TOOL_CACHE": true, "RUNNER_TOOLSDIRECTORY": true, "AGENT_TOOLSDIRECTORY": true, "A": false} {
		if got := setsToolCache(config.InstanceConfig{Env: map[string]string{name: ""}}); got != want {
			t.Errorf("Expected %v for %s, got %v", want, name, got)
		}
	}
}

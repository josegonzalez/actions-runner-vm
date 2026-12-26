package arvm

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// shellTest has the open database of a server, and tools that do nothing.
type shellTest struct {
	*testing.T
	s       *store.Store
	db      string
	config  string
	started [][]string // The commands that replaced arvm
	environ []string   // The environment of the last one
	onStart func()
}

var errReplaced = errors.New("replaced")

func newShellTest(t *testing.T) *shellTest {
	t.Helper()
	st := &shellTest{T: t, db: filepath.Join(t.TempDir(), "state.db")}
	fakeOwnership(t, 1000, nil, nil)
	st.config = writeFile(t, databaseConfig(st.db)+"backends:\n  - {name: here, type: docker}\n  - {name: far, type: docker, remote: 'ssh://pi@pi1'}\n  - {name: mac, type: orbstack}\n", t.TempDir(), "config.yaml")
	bin := t.TempDir()
	for _, tool := range []string{"docker", "orb"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SUDO_USER", "")

	s, err := store.NewLocked(st.db, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	st.s = s

	savedTerminal, savedReplace, savedUser := hasTerminal, replaceProcess, currentUser
	t.Cleanup(func() {
		hasTerminal, replaceProcess, currentUser = savedTerminal, savedReplace, savedUser
		shellPrint, shellCmd.SilenceUsage = false, false
	})
	hasTerminal = func() bool { return true }
	currentUser = func() (*user.User, error) { return &user.User{Username: "bob"}, nil }
	replaceProcess = func(_ string, words []string, environ []string) error {
		st.started, st.environ = append(st.started, words), environ
		if st.onStart != nil {
			st.onStart()
		}
		return errReplaced
	}
	return st
}

// add stores a runner whose ID is its name with an x before it.
func (st *shellTest) add(name, backend string, state runner.State, instance string) {
	st.Helper()
	r := &store.Runner{ID: "x" + name, Name: name, PoolID: "p", BackendType: backend, State: string(state)}
	if err := st.s.CreateRunner(r); err != nil {
		st.Fatal(err)
	}
	r.InstanceID = sql.NullString{String: instance, Valid: instance != ""}
	if state == runner.StateBusy || state == runner.StateKept {
		r.CurrentJobID = sql.NullInt64{Int64: 7, Valid: true}
	}
	if err := st.s.UpdateRunner(r); err != nil {
		st.Fatal(err)
	}
}

func (st *shellTest) run(args ...string) (string, error) {
	st.Helper()
	shellCmd.Flags().Init(shellCmd.Name(), 0) // Forgets the last --
	return execute(st.T, append([]string{"shell", "--config", st.config}, args...)...)
}

// records returns the events and the log entries of a runner.
func (st *shellTest) records(id string) (events, logs []string) {
	st.Helper()
	rows, err := st.s.DB().Query("SELECT actor, data FROM events WHERE event_type = 'shell_opened' AND entity_type = 'runner' AND entity_id = ?", id)
	if err != nil {
		st.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var actor, data string
		if err := rows.Scan(&actor, &data); err != nil {
			st.Fatal(err)
		}
		events = append(events, actor+" "+data)
	}
	if err := rows.Err(); err != nil {
		st.Fatal(err)
	}
	entries, err := st.s.ListRunnerLogs(id, 0)
	if err != nil {
		st.Fatal(err)
	}
	for _, l := range entries {
		logs = append(logs, l.Level+": "+l.Message)
	}
	return events, logs
}

func (st *shellTest) wantNothing(id string) {
	st.Helper()
	if events, logs := st.records(id); len(events)+len(logs)+len(st.started) > 0 {
		st.Errorf("Expected nothing to be recorded or started, got %q, %q and %q", events, logs, st.started)
	}
}

func TestShell_Runner(t *testing.T) {
	st := newShellTest(t)
	st.add("r1", "here", runner.StateRegistering, "machine")
	for _, name := range []string{"xr1", "r1"} {
		if out, err := st.run(name); !errors.Is(err, errReplaced) {
			t.Errorf("Unexpected answer %q, %v", out, err)
		}
	}
	want := append([]string{"docker", "exec", "-it", "machine"}, shell.Open...)
	if len(st.started) != 2 || !slices.Equal(st.started[0], want) || !slices.Equal(st.started[1], want) {
		t.Errorf("Expected %q twice, got %q", want, st.started)
	}
}

// orb would pass more on to the machine.
func TestShell_Environment(t *testing.T) {
	// The values can be secrets of whoever runs the test
	names := func(environment []string) (names []string) {
		for _, variable := range environment {
			name, _, _ := strings.Cut(variable, "=")
			names = append(names, name)
		}
		return names
	}
	st := newShellTest(t)
	st.add("r1", "mac", runner.StateIdle, "machine")
	st.add("r2", "here", runner.StateIdle, "machine")
	for _, name := range []string{"HTTPS_PROXY", "DOCKER_HOST", "ORBENV", "TERM", "LC_ALL"} {
		t.Setenv(name, "made-up")
	}
	for name, want := range map[string]map[string]bool{
		"r1": {"HTTPS_PROXY": false, "DOCKER_HOST": false, "ORBENV": false, "TERM": true, "LC_ALL": true},
		"r2": {"HTTPS_PROXY": true, "DOCKER_HOST": true},
	} {
		if _, err := st.run(name); !errors.Is(err, errReplaced) {
			t.Fatalf("Expected a start, got %v", err)
		}
		for variable, kept := range want {
			if slices.Contains(st.environ, variable+"=made-up") != kept {
				t.Errorf("%s: expected %s to be kept: %t, got %q", name, variable, kept, names(st.environ))
			}
		}
		if !slices.Contains(st.environ, "PATH="+os.Getenv("PATH")) {
			t.Errorf("%s: expected the PATH of the test, got %q", name, names(st.environ))
		}
	}
}

// A shell can stay open for hours, so arvm must not keep the database open. SQLite
// removes this file with the last connection.
func TestShell_DatabaseClosed(t *testing.T) {
	st := newShellTest(t)
	st.add("r1", "here", runner.StateIdle, "machine")
	if err := st.s.Close(); err != nil {
		t.Fatal(err)
	}
	currentUser = func() (*user.User, error) {
		if _, err := os.Stat(st.db + "-wal"); err != nil {
			t.Errorf("Expected the file while the database is open: %v", err)
		}
		return &user.User{Username: "bob"}, nil
	}
	st.onStart = func() { checkMissing(t, st.db+"-wal") }
	if _, err := st.run("r1"); !errors.Is(err, errReplaced) || len(st.started) != 1 {
		t.Errorf("Expected a start, got %q, %v", st.started, err)
	}
}

func TestShell_Refused(t *testing.T) {
	st := newShellTest(t)
	st.add("ending", "here", runner.StateTerminating, "machine")
	st.add("waiting", "here", runner.StatePending, "")
	st.add("starting", "here", runner.StateProvisioning, "")
	st.add("empty", "here", runner.StateKept, "")
	st.add("removed", "old", runner.StateIdle, "machine")
	for name, want := range map[string]string{
		"ending": "is terminating", "waiting": "is pending", "starting": "is provisioning and has no machine",
		"empty":   "is kept and has no machine",
		"removed": "the backend old of the runner is not in the configuration", "nobody": "runner not found: nobody",
	} {
		if _, err := st.run(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: expected an error with %q, got %v", name, want, err)
		}
		st.wantNothing("x" + name)
	}
}

func TestShell_Arguments(t *testing.T) {
	st := newShellTest(t)
	st.add("r1", "here", runner.StateIdle, "machine")
	for _, tt := range []struct {
		want string
		args []string
	}{{"is missing", nil}, {"is missing", []string{"--", "r1"}}, {"must follow --", []string{"r1", "ls"}}, {"must follow --", []string{"r1", "x", "--", "ls"}}} {
		if _, err := st.run(tt.args...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: expected an error with %q, got %v", tt.args, tt.want, err)
		}
	}
	st.wantNothing("xr1")
}

func TestShell_Print(t *testing.T) {
	st := newShellTest(t)
	st.add("r1", "far", runner.StateBusy, "machine")
	out, err := st.run("r1", "--print", "--", "echo", "it's a")
	if want := `docker -H ssh://pi@pi1 exec -it machine echo 'it'\''s a'` + "\n"; err != nil || out != want {
		t.Errorf("Expected %q, got %q, %v", want, out, err)
	}
	// Such as in $(arvm shell r1 --print)
	hasTerminal = func() bool { return false }
	for want, args := range map[string][]string{" exec -it machine sh ": nil, " exec -i machine ls\n": {"--", "ls"}} {
		if out, err := st.run(append([]string{"r1", "--print"}, args...)...); err != nil || !strings.Contains(out, want) {
			t.Errorf("Expected %q, got %q, %v", want, out, err)
		}
	}
	st.wantNothing("xr1")
}

// The arguments, the input and the exit code pass through a real replacement of arvm.
func TestShell_Process(t *testing.T) {
	const arguments = "ARVM_TEST_SHELL"
	if args := os.Getenv(arguments); args != "" {
		rootCmd.SetArgs(strings.Split(args, "|"))
		_ = Execute()
		os.Exit(99)
	}
	st := newShellTest(t)
	st.add("r1", "here", runner.StateIdle, "machine")
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nprintf '<%s>' \"$@\"\ncat\nshift 3\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestShell_Process$")
	cmd.Env = append(os.Environ(), arguments+"=shell|--config|"+st.config+"|r1|--|sh|-c|exit 3")
	cmd.Stdin = strings.NewReader("input")
	out, err := cmd.Output()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 3 || string(out) != "<exec><-i><machine><sh><-c><exit 3>input" {
		t.Errorf("Expected exit code 3 and no terminal, got %q, %v", out, err)
	}
	if events, _ := st.records("xr1"); len(events) != 1 {
		t.Errorf("Expected one event, got %q", events)
	}
}

func TestShell_Record(t *testing.T) {
	for _, tt := range []struct {
		name, user, sudo string
		state            runner.State
		args             []string
		event            string
	}{
		{"shell in a busy runner", "bob", "", runner.StateBusy, nil, `bob {"job_id":7,"pool":"p","user":"bob"}`},
		{"command", "bob", "", runner.StateIdle, []string{"--", "cat", "/etc/os-release"}, `bob {"pool":"p","user":"bob"}`},
		{"with sudo", "root", "alice", runner.StateIdle, nil, `root {"pool":"p","sudo_user":"alice","user":"root"}`},
		{"kept runner", "bob", "", runner.StateKept, nil, `bob {"job_id":7,"pool":"p","user":"bob"}`},
		{"root", "root", "", runner.StateFailed, nil, `root {"pool":"p","user":"root"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := newShellTest(t)
			st.add("r1", "here", tt.state, "machine")
			currentUser = func() (*user.User, error) { return &user.User{Username: tt.user}, nil }
			t.Setenv("SUDO_USER", tt.sudo)
			st.onStart = func() {
				events, logs := st.records("xr1")
				if !slices.Equal(events, []string{tt.event}) || !slices.Equal(logs, []string{"shell: A shell or command was started with arvm shell\n"}) {
					t.Errorf("Unexpected records before the start: %q and %q", events, logs)
				}
			}
			out, err := st.run(append([]string{"r1"}, tt.args...)...)
			if !errors.Is(err, errReplaced) || len(st.started) != 1 {
				t.Errorf("Expected one start, got %q, %v", st.started, err)
			}
			want := 0
			if tt.state == runner.StateBusy {
				want = 1
			}
			if got := strings.Count(out, "A job is running on this runner"); got != want {
				t.Errorf("Expected %d warnings, got %q", want, out)
			}
		})
	}
}

// Without a record nothing is started, and without a tool nothing is recorded.
func TestShell_NotStarted(t *testing.T) {
	st := newShellTest(t)
	st.add("r1", "here", runner.StateIdle, "machine")
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	if _, err := st.run("r1"); err == nil || !strings.Contains(err.Error(), "needs docker") {
		t.Errorf("Expected an error about docker, got %v", err)
	}
	st.wantNothing("xr1")

	t.Setenv("PATH", path)
	for _, table := range []string{"events", "runner_logs"} {
		if _, err := st.s.DB().Exec("CREATE TRIGGER no BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT, 'refused'); END"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.run("r1"); err == nil || !strings.Contains(err.Error(), "could not be recorded") || len(st.started) > 0 {
			t.Errorf("%s: expected an error and no start, got %q, %v", table, st.started, err)
		}
		if _, err := st.s.DB().Exec("DROP TRIGGER no"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestShell_Database(t *testing.T) {
	st := newShellTest(t)
	missing := filepath.Join(t.TempDir(), "other.db")
	st.config = writeFile(t, databaseConfig(missing), t.TempDir(), "config.yaml")
	if _, err := st.run("r1"); err == nil || !strings.Contains(err.Error(), "other.db") {
		t.Errorf("Expected an error about the database, got %v", err)
	}
	checkMissing(t, missing)
}

func TestShell_ReadOnlyDatabase(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to every file")
	}
	st := newShellTest(t)
	st.add("r1", "here", runner.StateIdle, "machine")
	if err := st.s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(st.db, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := st.run("r1"); err == nil || errors.Is(err, errReplaced) || len(st.started) > 0 {
		t.Errorf("Expected an error and no start, got %q, %v", st.started, err)
	}
}

// The files that root creates belong to the user of the server before the tool starts,
// since it can run for hours. SQLite only leaves them if someone else uses the database.
func TestShell_Root(t *testing.T) {
	st := newShellTest(t)
	st.add("r1", "here", runner.StateIdle, "machine")
	if err := st.s.Close(); err != nil {
		t.Fatal(err)
	}
	checkMissing(t, st.db+"-wal")
	var server *store.Store
	currentUser = func() (*user.User, error) {
		var err error
		if server, err = store.New(st.db); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		return &user.User{Username: "root"}, nil
	}
	calls := fakeOwnership(t, 0, map[string][2]int{filepath.Dir(st.db): {1000, 1000}}, nil)
	st.onStart = func() {
		if !slices.Contains(chownedPaths(*calls), st.db+"-wal") {
			t.Errorf("Expected the new file to have the owner of the directory, got %v", *calls)
		}
	}
	if _, err := st.run("r1"); !errors.Is(err, errReplaced) || len(st.started) != 1 {
		t.Errorf("Expected a start, got %q, %v", st.started, err)
	}
}

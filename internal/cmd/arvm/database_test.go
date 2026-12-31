package arvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// databaseTest is a data directory with a database, and a directory for backups.
type databaseTest struct {
	*testing.T
	dir, path, backup string
	links             string // A directory with a link to the database, if there is one
}

func newDatabaseTest(t *testing.T) *databaseTest {
	t.Helper()
	dt := &databaseTest{T: t, dir: t.TempDir()}
	dt.path = filepath.Join(dt.dir, "state.db")
	dt.backup = filepath.Join(t.TempDir(), "backup")
	dt.change(func(s *store.Store) {})
	return dt
}

// change opens the database and changes it.
func (dt *databaseTest) change(f func(s *store.Store)) {
	dt.Helper()
	s, err := store.New(dt.path)
	if err != nil {
		dt.Fatal(err)
	}
	f(s)
	if err := s.Close(); err != nil {
		dt.Fatal(err)
	}
}

func (dt *databaseTest) addRunner(name, backend string, age time.Duration) {
	dt.Helper()
	dt.change(func(s *store.Store) {
		at := time.Now().Add(-age)
		if err := s.CreateRunner(&store.Runner{ID: name, Name: name, PoolID: "p", BackendType: backend, State: "idle", CreatedAt: at, UpdatedAt: at}); err != nil {
			dt.Fatal(err)
		}
		if _, err := s.DB().Exec("UPDATE runners SET instance_id = id, github_runner_id = 42 WHERE id = ?", name); err != nil {
			dt.Fatal(err)
		}
	})
}

func (dt *databaseTest) runnerNames() []string {
	dt.Helper()
	var names []string
	dt.change(func(s *store.Store) {
		runners, err := s.ListRunners("", "")
		if err != nil {
			dt.Fatal(err)
		}
		for _, r := range runners {
			names = append(names, r.Name)
		}
	})
	slices.Sort(names)
	return names
}

func (dt *databaseTest) files() []string {
	dt.Helper()
	entries, err := os.ReadDir(dt.dir)
	if err != nil {
		dt.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// run runs an arvm database command for the database. A terminal is only there
// if there is an answer.
func (dt *databaseTest) run(answer io.Reader, args ...string) (string, error) {
	dt.Helper()
	config := writeFile(dt.T, databaseConfig(dt.path), dt.TempDir(), "config.yaml")
	saved := hasTerminal
	hasTerminal = func() bool { return answer != nil }
	rootCmd.SetIn(answer)
	defer func() {
		hasTerminal = saved
		rootCmd.SetIn(nil)
		databaseRestoreYes = false
		databaseRestoreCmd.Flags().Lookup("yes").Changed = false
	}()
	return execute(dt.T, append([]string{"database", "--config", config}, args...)...)
}

func (dt *databaseTest) mustRun(args ...string) string {
	dt.Helper()
	out, err := dt.run(nil, args...)
	if err != nil {
		dt.Fatalf("Unexpected error: %v, %s", err, out)
	}
	return out
}

func TestDatabaseBackup_Output(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.addRunner("r1", "b", 0)
	dt.change(func(s *store.Store) {
		for i := range 2 {
			if err := s.CreateJob(&store.Job{GitHubJobID: int64(i), PoolID: "p", Status: "queued", QueuedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		for range 3 {
			if _, _, err := s.CreateToken("t", []string{store.ScopeRead}, 0); err != nil {
				t.Fatal(err)
			}
		}
	})
	// A server that runs does not matter
	s, err := store.NewLocked(dt.path, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	out := dt.mustRun("backup", dt.backup)
	info, err := os.Stat(dt.backup)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("Backup: %s\nSize: %d bytes\nRunners: 1\nJobs: 2\nTokens: 3\n", dt.backup, info.Size())
	if out != want {
		t.Errorf("Expected %q, got %q", want, out)
	}

	if _, err := dt.run(nil, "backup", dt.backup); err == nil || !strings.Contains(err.Error(), "already exists, so choose another name") {
		t.Errorf("Expected an error for an existing file, got %v", err)
	}
	if after, err := os.Stat(dt.backup); err != nil || !os.SameFile(info, after) || after.Size() != info.Size() {
		t.Errorf("Expected the file to be unchanged, got %v, %v", after, err)
	}
}

func TestDatabaseBackup_NoDatabase(t *testing.T) {
	dt := newDatabaseTest(t)
	if err := os.Remove(dt.path); err != nil {
		t.Fatal(err)
	}
	if _, err := dt.run(nil, "backup", dt.backup); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Expected an error, got %v", err)
	}
	if files := dt.files(); len(files) != 0 {
		t.Errorf("Expected no new files, got %v", files)
	}
}

// asRoot makes the commands run as root in directories that only root can change,
// except for the given owners.
func (dt *databaseTest) asRoot(owners map[string][2]int) {
	dt.Helper()
	calls := fakeOwnership(dt.T, 0, owners, nil)
	saved := pathMode
	pathMode = func(path string, info os.FileInfo) os.FileMode {
		for _, dir := range []string{dt.dir, filepath.Dir(dt.backup)} {
			if real, err := filepath.EvalSymlinks(dir); err == nil && strings.HasPrefix(path, real) {
				return saved(path, info)
			}
		}
		return 0o755 // The temporary directory can be shared
	}
	dt.Cleanup(func() {
		pathMode = saved
		if len(*calls) != 0 {
			dt.Errorf("Expected no changes of owners, got %v", *calls)
		}
	})
}

func TestDatabase_Root(t *testing.T) {
	const user = 987654
	owned := [2]int{user, user}
	for name, tc := range map[string]struct {
		change func(dt *databaseTest) map[string][2]int // Returns the owners
		want   string
		target bool // Only matters for the target of a backup
	}{
		"own directories": {func(dt *databaseTest) map[string][2]int { return nil }, "", false},
		"directory of another user": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{dt.dir: owned, dt.path: owned}
		}, "sudo -u '#987654' arvm database ", false},
		"directory above": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{filepath.Dir(dt.dir): owned, filepath.Dir(filepath.Dir(dt.backup)): owned}
		}, "make sure that only root can change", false},
		"database of another user": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{dt.path: owned}
		}, "make sure that only root can change {db}. ", false},
		"-wal file of another user": {func(dt *databaseTest) map[string][2]int {
			if err := os.WriteFile(dt.path+"-wal", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return map[string][2]int{dt.path + "-wal": owned}
		}, "make sure that only root can change", false},
		"server of root": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{dt.dir: owned}
		}, "If the server runs as root, make sure that only root can change", false},
		"writable directory": {func(dt *databaseTest) map[string][2]int {
			chmod(t, dt.dir, 0o770)
			return nil
		}, "can be changed by other users", false},
		"sticky directory": {func(dt *databaseTest) map[string][2]int {
			chmod(t, dt.dir, 0o777|os.ModeSticky)
			return nil
		}, "can be changed by other users", false},
		"writable database": {func(dt *databaseTest) map[string][2]int {
			chmod(t, dt.path, 0o620)
			return nil
		}, "can be changed by other users", false},
		"database that a group can write": {func(dt *databaseTest) map[string][2]int {
			chmod(t, dt.path, 0o664)
			return nil
		}, "{db} can be changed by other users. If the server runs as root, make sure that only root can change {db}. ", false},
		"directory above with the same owner": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{filepath.Dir(dt.dir): owned, dt.dir: owned, dt.path: owned}
		}, "with the same arguments: sudo -u '#987654' arvm database ", false},
		"directory above with another owner": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{filepath.Dir(dt.dir): {user + 1, user}, dt.dir: owned, dt.path: owned}
		}, "make sure that only root can change {above}. ", false},
		"database with another owner": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{dt.dir: owned, dt.path: {user + 1, user}}
		}, "make sure that only root can change {dir}. ", false},
		"directory with another owner": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{filepath.Dir(dt.dir): owned, dt.path: owned}
		}, "make sure that only root can change {above}. ", false},
		"root directory": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{"/": owned}
		}, "make sure that only root can change /. ", false},
		"data directory through a link of another user": {func(dt *databaseTest) map[string][2]int {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dt.dir, filepath.Join(home, "data")); err != nil {
				t.Fatal(err)
			}
			dt.path = filepath.Join(home, "data", "state.db")
			dt.links = home
			return map[string][2]int{home: owned}
		}, "make sure that only root can change {links}. ", false},
		"link of another user": {func(dt *databaseTest) map[string][2]int {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(home, "link.db")
			if err := os.Symlink(dt.path, link); err != nil {
				t.Fatal(err)
			}
			dt.path = link
			return map[string][2]int{home: owned}
		}, "root does not use a database", false},
		"target of another user": {func(dt *databaseTest) map[string][2]int {
			return map[string][2]int{filepath.Dir(dt.backup): owned}
		}, "Choose another directory", true},
		"writable target": {func(dt *databaseTest) map[string][2]int {
			chmod(t, filepath.Dir(dt.backup), 0o777|os.ModeSticky)
			return nil
		}, "Choose another directory", true},
	} {
		t.Run(name, func(t *testing.T) {
			dt := newDatabaseTest(t)
			for _, dir := range []*string{&dt.dir, &dt.backup, &dt.path} {
				parent, err := filepath.EvalSymlinks(filepath.Dir(*dir))
				if err != nil {
					t.Fatal(err)
				}
				*dir = filepath.Join(parent, filepath.Base(*dir))
			}
			dt.mustRun("backup", dt.backup)
			dt.addRunner("new", "b", 0)
			file, second := dt.path, dt.backup+"2"
			dt.asRoot(tc.change(dt))
			want := strings.NewReplacer("{db}", file, "{dir}", dt.dir, "{above}", filepath.Dir(dt.dir), "{links}", dt.links).Replace(tc.want)
			before := dt.files()

			check := func(command string, err error, refused bool) {
				t.Helper()
				if !refused {
					if err != nil {
						t.Errorf("%s: unexpected error %v", command, err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: expected %q, got %v", command, want, err)
				}
				if err != nil && strings.Contains(err.Error(), "sudo") != strings.Contains(want, "sudo") {
					t.Errorf("%s: expected a user only if it owns everything, got %v", command, err)
				}
				if files := dt.files(); !slices.Equal(files, before) {
					t.Errorf("%s: expected no new files, got %v", command, files)
				}
			}
			_, err := dt.run(nil, "backup", second)
			check("backup", err, tc.want != "")
			if _, statErr := os.Lstat(second); (statErr == nil) != (tc.want == "") {
				t.Errorf("Unexpected state of the backup: %v", statErr)
			}
			_, err = dt.run(nil, "restore", "--yes", dt.backup)
			check("restore", err, tc.want != "" && !tc.target)
			_ = os.Remove(file + "-wal")
			dt.path = file
			if restored := len(dt.runnerNames()) == 0; restored != (tc.want == "" || tc.target) {
				t.Errorf("Unexpected restored=%v", restored)
			}
		})
	}
}

func TestUserName(t *testing.T) {
	saved := lookupUser
	defer func() { lookupUser = saved }()
	for name, want := range map[string]string{
		"arvm":        "arvm",
		"build-1.x_":  "build-1.x_",
		"-x":          "'-x'",
		"first last":  "'first last'",
		`DOMAIN\it's`: `'DOMAIN\it'\''s'`,
		"":            "'#7'",
	} {
		lookupUser = func(id string) (*user.User, error) {
			if name == "" {
				return nil, user.UnknownUserIdError(7)
			}
			return &user.User{Username: name}, nil
		}
		if got := userName(7); got != want {
			t.Errorf("Expected %s, got %s", want, got)
		}
	}
}

// The command fails and says why, so that a timer shows it.
func TestDatabaseBackup_UnknownIndex(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.change(func(s *store.Store) {
		if _, err := s.DB().Exec("CREATE INDEX my_index ON jobs(repository)"); err != nil {
			t.Fatal(err)
		}
	})
	_, err := dt.run(nil, "backup", dt.backup)
	if err == nil || !strings.Contains(err.Error(), `failed to back up the database: a backup of `) ||
		!strings.Contains(err.Error(), `the index "my_index" of its table "jobs"`) || !strings.Contains(err.Error(), `DROP INDEX "my_index";`) {
		t.Errorf("Expected an error with the index, got %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(dt.backup)); err != nil || len(entries) != 0 {
		t.Errorf("Expected no file, got %v, %v", entries, err)
	}
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// Another user than that of the server would create a file that the server cannot
// change.
func TestDatabaseRestore_AnotherUser(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new", "b", 0)
	file, err := filepath.EvalSymlinks(dt.path)
	if err != nil {
		t.Fatal(err)
	}
	fakeOwnership(t, 1000, map[string][2]int{file: {987654, 987654}}, nil)
	if _, err := dt.run(nil, "restore", "--yes", dt.backup); err == nil || !strings.Contains(err.Error(), "belongs to '#987654', so run this command as that user") {
		t.Errorf("Expected an error, got %v", err)
	}
	if names := dt.runnerNames(); len(names) != 1 {
		t.Errorf("Expected no change, got %v", names)
	}
}

func TestDatabaseRestore(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.addRunner("old", "b", 0)
	var id, secret string
	dt.change(func(s *store.Store) {
		token, text, err := s.CreateToken("t", []string{store.ScopeRead}, 0)
		if err != nil {
			t.Fatal(err)
		}
		id, secret = token.ID, text
	})
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new\x1b[31m\u202e\nrunner", "backend\ttwo", 0)
	dt.change(func(s *store.Store) {
		if _, err := s.RevokeToken(id); err != nil {
			t.Fatal(err)
		}
	})

	out := dt.mustRun("restore", "--yes", dt.backup)
	for _, want := range []string{
		"Runners: 1\n", "Tokens: 1, 1 of them valid\n", "Tokens are those of the backup (valid: 1)",
		"Tokens that were revoked since the backup work again: 1\n", "before you start the server",
		"new?[31m??runner  backend?two\n", "Restored ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Expected %q in %s", want, out)
		}
	}
	if strings.Contains(out, "Nothing was changed") {
		t.Errorf("Expected no note that nothing was changed, got %s", out)
	}
	if regexp.MustCompile(`(?m)^ +old `).MatchString(out) {
		t.Errorf("Expected only the new runner, got %s", out)
	}
	if names := dt.runnerNames(); !slices.Equal(names, []string{"old"}) {
		t.Errorf("Expected the runner of the backup, got %v", names)
	}
	dt.change(func(s *store.Store) {
		if token, err := s.FindToken(secret); err != nil || token == nil {
			t.Errorf("Expected the token to be valid again, got %v, %v", token, err)
		}
	})

	kept := regexp.MustCompile(`copied to (\S+)`).FindStringSubmatch(out)
	if kept == nil {
		t.Fatalf("Expected the path of the previous database, got %s", out)
	}
	if strings.Contains(out, "cannot be restored as it is") {
		t.Errorf("Expected a copy that can be restored, got %s", out)
	}
	dt.change(func(s *store.Store) {
		if _, err := s.DB().Exec("CREATE INDEX my_index ON jobs(repository)"); err != nil {
			t.Fatal(err)
		}
	})
	out = dt.mustRun("restore", "--yes", kept[1])
	if !regexp.MustCompile(`copied to \S+\nIt cannot be restored as it is: .*"my_index".*DROP INDEX "my_index";\n`).MatchString(out) {
		t.Errorf("Expected a note about the unknown index in the copy, got %s", out)
	}
	if names := dt.runnerNames(); len(names) != 2 {
		t.Errorf("Expected both runners again, got %v", names)
	}
}

func TestDatabaseRestore_Question(t *testing.T) {
	for _, tt := range []struct {
		name     string
		answer   io.Reader
		yes      bool
		restored bool
		fails    bool
	}{
		{"n", strings.NewReader("n\n"), false, false, false},
		{"end of input", strings.NewReader("y"), false, false, false},
		{"y", strings.NewReader("y\n"), false, true, false},
		{"no terminal", nil, false, false, true},
		{"no terminal and --yes", nil, true, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dt := newDatabaseTest(t)
			dt.mustRun("backup", dt.backup)
			dt.addRunner("new", "b", 0)
			args := []string{"restore", dt.backup}
			if tt.yes {
				args = append(args, "--yes")
			}
			out, err := dt.run(tt.answer, args...)
			if (err != nil) != tt.fails {
				t.Errorf("Unexpected result %v", err)
			}
			if got := len(dt.runnerNames()) == 0; got != tt.restored {
				t.Errorf("Expected restored=%v, got %s", tt.restored, out)
			}
			if !tt.fails && !strings.Contains(out, "The backup is empty") {
				t.Errorf("Expected a note that the backup is empty, got %s", out)
			}
			if got := strings.Contains(out, "Nothing was changed"); got != (!tt.fails && !tt.restored) {
				t.Errorf("Unexpected note about changes in %s", out)
			}
			for _, name := range dt.files() {
				if !tt.restored && strings.Contains(name, "restore") {
					t.Errorf("Expected no new files, got %s", name)
				}
			}
		})
	}
}

// fullDisk fails after a number of writes.
type fullDisk struct{ left int }

func (f *fullDisk) Write(p []byte) (int, error) {
	if f.left--; f.left < 0 {
		return 0, syscall.ENOSPC
	}
	return len(p), nil
}

// What a restore changes must not get lost, also if no runner is affected.
func TestDatabaseRestore_OutputFails(t *testing.T) {
	for _, tt := range []struct {
		writes   int
		want     string
		restored bool
	}{
		{0, "the database was not replaced: failed to write what the restore changes: no space left on device", false},
		{1, "the database was restored, but not all messages about it could be written: no space left on device", true},
	} {
		dt := newDatabaseTest(t)
		dt.addRunner("same", "b", 0)
		dt.mustRun("backup", dt.backup)
		dt.change(func(s *store.Store) {
			if err := s.SetSetting("x", "y"); err != nil {
				t.Fatal(err)
			}
		})
		config := writeFile(t, databaseConfig(dt.path), t.TempDir(), "config.yaml")
		err := executeTo(&fullDisk{tt.writes}, "database", "--config", config, "restore", "--yes", dt.backup)
		databaseRestoreYes = false
		databaseRestoreCmd.Flags().Lookup("yes").Changed = false
		if err == nil || err.Error() != tt.want {
			t.Errorf("Expected error %q, got %v", tt.want, err)
		}
		dt.change(func(s *store.Store) {
			if _, found, err := s.GetSetting("x"); err != nil || found == tt.restored {
				t.Errorf("Expected restored=%v, got found=%v, %v", tt.restored, found, err)
			}
		})
	}
}

// An answer does not count if its question could not be shown.
func TestConfirm_QuestionFails(t *testing.T) {
	if confirm(strings.NewReader("yes\n"), &fullDisk{}, "Delete it?") {
		t.Error("Expected no confirmation without a question")
	}
	if !confirm(strings.NewReader("yes\n"), io.Discard, "Delete it?") {
		t.Error("Expected a confirmation")
	}
}

// closedPipe waits after the first write until the other end of the pipe is closed.
type closedPipe struct{ first bool }

func (c *closedPipe) Write(p []byte) (int, error) {
	n, err := os.Stdout.Write(p)
	if !c.first {
		c.first = true
		_, _ = io.Copy(io.Discard, os.Stdin) // The test closes it after the pipe
	}
	return n, err
}

// The command runs in a process of its own, since Go ends a program that writes to
// a closed pipe on its standard output.
func TestDatabaseRestore_ClosedPipe(t *testing.T) {
	if config := os.Getenv("ARVM_TEST_CLOSED_PIPE"); config != "" {
		rootCmd.SetOut(&closedPipe{})
		rootCmd.SetArgs([]string{"database", "restore", "--yes", "--config", config, os.Getenv("ARVM_TEST_BACKUP")})
		if Execute() != nil {
			t.Fail()
		}
		return // TestMain then deletes the temporary home
	}

	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new", "b", 0)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDatabaseRestore_ClosedPipe$")
	cmd.Env = append(os.Environ(), "ARVM_TEST_BACKUP="+dt.backup,
		"ARVM_TEST_CLOSED_PIPE="+writeFile(t, databaseConfig(dt.path), t.TempDir(), "config.yaml"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	preview := make([]byte, 1<<16)
	n, err := stdout.Read(preview)
	if err != nil || !strings.HasPrefix(string(preview[:n]), "Backup: ") {
		t.Errorf("Expected what the restore changes, got %q, %v", preview[:n], err)
	}
	_ = stdout.Close()
	_ = stdin.Close()
	_ = cmd.Wait()

	want := "the database was restored, but not all messages about it could be written"
	// With coverage, the exit code is 2, since Go cannot print the report. A signal gives -1
	if cmd.ProcessState.ExitCode() < 1 || !strings.Contains(stderr.String(), want) {
		t.Errorf("Expected a failure and %q, got %s and %s", want, cmd.ProcessState, stderr.String())
	}
	if names := dt.runnerNames(); len(names) != 0 {
		t.Errorf("Expected the database of the backup, got %v", names)
	}
}

// interrupter sends SIGINT once the question was printed, and never answers.
type interrupter struct{ ctx context.Context }

func (r interrupter) Read([]byte) (int, error) {
	_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	<-r.ctx.Done()
	return 0, io.EOF
}

func TestDatabaseRestore_Interrupted(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new", "b", 0)
	_, err := dt.run(interrupter{t.Context()}, "restore", dt.backup)
	if err == nil || !strings.Contains(err.Error(), "canceled, so the database was not replaced") {
		t.Errorf("Expected an error, got %v", err)
	}
	if names := dt.runnerNames(); len(names) != 1 {
		t.Errorf("Expected no change, got %v", names)
	}
	if files := dt.files(); !slices.Equal(files, []string{"state.db", "state.db.lock"}) {
		t.Errorf("Expected no other files, got %v", files)
	}
}

func TestDatabaseRestore_ServerRuns(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new", "b", 0)
	s, err := store.NewLocked(dt.path, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = dt.run(nil, "restore", "--yes", dt.backup)
	if !errors.Is(err, store.ErrLocked) || !strings.Contains(err.Error(), "Stop the server first") {
		t.Errorf("Expected ErrLocked, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if names := dt.runnerNames(); len(names) != 1 {
		t.Errorf("Expected no change, got %v", names)
	}
}

func TestDatabaseRestore_NoDatabase(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.addRunner("old", "b", 0)
	dt.mustRun("backup", dt.backup)
	dt.dir = t.TempDir()
	dt.path = filepath.Join(dt.dir, "state.db")

	out := dt.mustRun("restore", "--yes", dt.backup)
	if strings.Contains(out, "before-restore") || strings.Contains(out, "BACKEND") {
		t.Errorf("Expected neither a copy nor runners, got %s", out)
	}
	if files := dt.files(); !slices.Equal(files, []string{"state.db", "state.db.lock"}) {
		t.Errorf("Expected only the database and its lock, got %v", files)
	}
	if info, err := os.Stat(dt.path); err != nil || info.Mode() != 0o600 {
		t.Errorf("Expected mode 0600, got %v, %v", info, err)
	}
	if names := dt.runnerNames(); !slices.Equal(names, []string{"old"}) {
		t.Errorf("Expected the runner of the backup, got %v", names)
	}
}

func TestDatabaseRestore_Damaged(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	if err := os.WriteFile(dt.path, []byte("damaged database"), 0o640); err != nil {
		t.Fatal(err)
	}
	out := dt.mustRun("restore", "--yes", dt.backup)
	kept := regexp.MustCompile(`(?m)^  (\S+before-restore\S+)$`).FindStringSubmatch(out)
	if kept == nil || !strings.Contains(out, "The current database cannot be read") {
		t.Fatalf("Expected the new name of the damaged database, got %s", out)
	}
	if data, err := os.ReadFile(kept[1]); err != nil || string(data) != "damaged database" {
		t.Errorf("Expected the damaged database, got %q, %v", data, err)
	}
}

// The link stays, and the file that it leads to is replaced.
func TestDatabaseRestore_Link(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.addRunner("old", "b", 0)
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new", "b", 0)
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(dt.path, link); err != nil {
		t.Fatal(err)
	}
	target := dt.path
	dt.path = link
	dt.mustRun("restore", "--yes", dt.backup)
	if to, err := os.Readlink(link); err != nil || to != target {
		t.Errorf("Expected the link to stay, got %q, %v", to, err)
	}
	dt.path = target
	if names := dt.runnerNames(); !slices.Equal(names, []string{"old"}) {
		t.Errorf("Expected the runner of the backup, got %v", names)
	}
}

// goneRunners is a provider that knows no runners.
type goneRunners struct{}

func (goneRunners) RunnerConnection(context.Context, string, int64) (types.Connection, error) {
	return types.ConnectionUnknown, nil
}

func (goneRunners) RemoveUnlessBusy(context.Context, string, int64) (types.Removal, error) {
	return types.RemovalUnknown, nil
}
func (goneRunners) RunnerExists(context.Context, string) (bool, error) { return false, nil }

// goneInstances is a backend whose instances are gone, so that deleting them
// fails.
type goneInstances struct{ *backendtest.Fake }

func (goneInstances) Get(context.Context, string) (*types.Instance, error) {
	return nil, types.ErrInstanceNotFound
}

type oneBackend struct{ types.Backend }

func (b oneBackend) Get(string) (types.Backend, error) { return b.Backend, nil }

func (b oneBackend) Configured(string) (types.Backend, error) { return b.Backend, nil }

// A restored runner that no longer exists is forgotten after the start.
func TestDatabaseRestore_GoneRunner(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.addRunner("gone", "b", time.Hour)
	dt.mustRun("backup", dt.backup)
	dt.change(func(s *store.Store) {
		if err := s.DeleteRunner("gone"); err != nil {
			t.Fatal(err)
		}
	})
	dt.mustRun("restore", "--yes", dt.backup)
	if names := dt.runnerNames(); len(names) != 1 {
		t.Fatalf("Expected the runner of the backup, got %v", names)
	}

	dt.change(func(s *store.Store) {
		log := logging.New("fatal")
		fake := &backendtest.Fake{}
		fake.OnDelete(func(context.Context) error { return errors.New("no such instance") })
		m := runner.NewManager(s, oneBackend{goneInstances{fake}}, runner.Providers{GitHub: goneRunners{}}, pool.NewManager(nil, s, log), runner.Options{}, log)
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer m.Stop()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			r, err := s.GetRunner("gone")
			if err != nil {
				t.Fatal(err)
			}
			if r == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("Expected the runner to be forgotten, got %+v", r)
			}
		}
	})
}

func TestPrintRestore_Runners(t *testing.T) {
	var out bytes.Buffer
	if err := printRestore(&out, "f", &store.Contents{}, store.Changes{
		Unknown:       []*store.Runner{{Name: "r2", BackendType: "b"}},
		Interrupted:   []*store.Runner{{Name: "r1", BackendType: "a\x1b"}},
		RevokedTokens: 4,
	}); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?s)revoked since the backup work again: 4\n.*will not know.*"arvm instance prune" lists the instances and deletes those that are certainly from this server\. Delete the others by name or on the backend yourself:\n.*  r2 +b\n.*deletes them when it starts, even if they have a job:.*  r1 +a\?\n$`).MatchString(out.String()) {
		t.Errorf("Unexpected output %s", out.String())
	}

	out.Reset()
	if err := printRestore(&out, "f", &store.Contents{}, store.Changes{Unreadable: errors.New("damaged")}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "revoked since the backup work again. Their number is unknown") ||
		!strings.Contains(out.String(), `with "arvm instance prune" after the restore: damaged`) {
		t.Errorf("Unexpected output %s", out.String())
	}

	out.Reset()
	if err := printRestore(&out, "f", &store.Contents{}, store.Changes{Unreadable: store.ErrUnfinished}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "The current database has an unfinished change") || strings.Contains(out.String(), "cannot be read") ||
		!strings.Contains(out.String(), `After the restore, look for runners that are newer than the backup with "arvm instance prune"`) {
		t.Errorf("Unexpected output %s", out.String())
	}
}

func TestDatabaseErrors_Clean(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	name := filepath.Join(t.TempDir(), "a\x1b[31m\nb")
	_, err := dt.run(nil, "restore", "--yes", name)
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\n") || !strings.Contains(err.Error(), "a?[31m?b") {
		t.Errorf("Expected a clean error, got %v", err)
	}
	var out bytes.Buffer
	if err := printRestore(&out, name, &store.Contents{}, store.Changes{}); err != nil || strings.Contains(out.String(), "\x1b") {
		t.Errorf("Expected clean output, got %q, %v", out.String(), err)
	}
}

// A restore brings back whether arvm is paused and which pools are disabled.
func TestDatabaseRestore_Pause(t *testing.T) {
	dt := newDatabaseTest(t)
	paused := func() (yes bool) {
		dt.change(func(s *store.Store) {
			m := pool.NewManager([]config.PoolConfig{{Name: "a"}}, s, logging.New("fatal"))
			if err := m.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			_, yes = m.Paused()
			if got := m.Get("a").Enabled; got == yes {
				t.Errorf("Expected pool a to be disabled only with the pause, got enabled=%v", got)
			}
		})
		return yes
	}
	set := func(f func(m *pool.Manager) error) {
		dt.change(func(s *store.Store) {
			m := pool.NewManager([]config.PoolConfig{{Name: "a"}}, s, logging.New("fatal"))
			if err := errors.Join(m.Start(t.Context()), f(m)); err != nil {
				t.Fatal(err)
			}
		})
	}

	before := dt.backup + "-before"
	dt.mustRun("backup", before)
	set(func(m *pool.Manager) error { return errors.Join(m.Pause(), m.Disable("a")) })
	dt.change(func(s *store.Store) {
		if err := errors.Join(s.UpsertPoolState(&store.PoolState{Name: "b", Enabled: true}), s.UpsertPoolState(&store.PoolState{Name: "c\n", Enabled: true})); err != nil {
			t.Fatal(err)
		}
	})
	dt.mustRun("backup", dt.backup)

	if out := dt.mustRun("restore", "--yes", before); !strings.Contains(out, "Paused: no\nPools disabled by a command: none\nPools enabled by a command, also if the configuration disables them: none\n") {
		t.Errorf("Expected no pause in the output, got %s", out)
	}
	if paused() {
		t.Error("Expected the backup from before the pause to end it")
	}
	out := dt.mustRun("restore", "--yes", dt.backup)
	if !strings.Contains(out, "Paused: yes") || !strings.Contains(out, "Pools disabled by a command: a\n") || !strings.Contains(out, "disables them: b, c?\n") {
		t.Errorf("Expected the pause and the pool in the output, got %s", out)
	}
	if !paused() {
		t.Error("Expected the pause of the backup")
	}
}

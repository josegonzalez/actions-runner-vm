package arvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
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

func TestDatabaseBackup_Root(t *testing.T) {
	dt := newDatabaseTest(t)
	calls := fakeOwnership(t, 0, map[string][2]int{dt.dir: {1000, 1000}, dt.path: {1000, 1000}}, nil)
	dt.mustRun("backup", dt.backup)
	for _, suffix := range []string{"-wal", "-shm"} {
		if !slices.Contains(*calls, chownCall{dt.path + suffix, 1000, 1000}) {
			t.Errorf("Expected %s to get the owner of the directory, got %v", suffix, *calls)
		}
	}
	if paths := chownedPaths(*calls); slices.Contains(paths, dt.backup) || slices.Contains(paths, dt.path) {
		t.Errorf("Expected no other changes, got %v", paths)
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
		"new?[31m??runner  backend?two\n", "Restored " + dt.path,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Expected %q in %s", want, out)
		}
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
	dt.mustRun("restore", "--yes", kept[1])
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
			if !tt.fails && !tt.restored && !strings.Contains(out, "Nothing was changed") {
				t.Errorf("Expected a note that nothing was changed, got %s", out)
			}
			for _, name := range dt.files() {
				if !tt.restored && strings.Contains(name, "restore") {
					t.Errorf("Expected no new files, got %s", name)
				}
			}
		})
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

func TestDatabaseRestore_Owner(t *testing.T) {
	for _, tt := range []struct {
		name string
		euid int
		dir  [2]int
		file [2]int
		want int // The new owner, or 0 for no change
		err  string
	}{
		{"root, in the directory of the server's user", 0, [2]int{1000, 1000}, [2]int{1000, 1000}, 1000, ""},
		{"root, in a directory of root", 0, [2]int{}, [2]int{1000, 1000}, 1000, ""},
		{"root, for root", 0, [2]int{}, [2]int{}, 0, ""},
		{"the server's user", 1000, [2]int{1000, 1000}, [2]int{1000, 1000}, 0, ""},
		{"another user", 1000, [2]int{2000, 2000}, [2]int{2000, 2000}, 0, "belongs to user 2000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dt := newDatabaseTest(t)
			dt.mustRun("backup", dt.backup)
			dt.addRunner("new", "b", 0)
			calls := fakeOwnership(t, tt.euid, map[string][2]int{dt.dir: tt.dir, dt.path: tt.file}, nil)
			out, err := dt.run(nil, "restore", "--yes", dt.backup)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Errorf("Expected %q, got %v", tt.err, err)
				}
				if names := dt.runnerNames(); len(names) != 1 {
					t.Errorf("Expected no change, got %v", names)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v, %s", err, out)
			}
			for _, part := range []string{".restore-", ".before-restore-"} {
				got := 0
				for _, c := range *calls {
					if strings.Contains(c.path, part) {
						got = c.uid
					}
				}
				if got != tt.want {
					t.Errorf("Expected %s to be given to %d, got %v", part, tt.want, *calls)
				}
			}
		})
	}

	t.Run("a failure changes nothing", func(t *testing.T) {
		dt := newDatabaseTest(t)
		dt.mustRun("backup", dt.backup)
		dt.addRunner("new", "b", 0)
		fakeOwnership(t, 0, map[string][2]int{dt.dir: {1000, 1000}, dt.path: {1000, 1000}}, errors.New("not permitted"))
		if _, err := dt.run(nil, "restore", "--yes", dt.backup); err == nil {
			t.Error("Expected an error")
		}
		if names := dt.runnerNames(); len(names) != 1 {
			t.Errorf("Expected no change, got %v", names)
		}
	})
}

// A user could make root replace a file elsewhere with a link.
func TestDatabaseRestore_RootFollowsNoForeignLink(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	dt.addRunner("new", "b", 0)
	home := t.TempDir()
	link := filepath.Join(home, "state.db")
	if err := os.Symlink(dt.path, link); err != nil {
		t.Fatal(err)
	}
	fakeOwnership(t, 0, map[string][2]int{home: {1000, 1000}}, nil)
	target := dt.path
	dt.path = link
	if _, err := dt.run(nil, "restore", "--yes", dt.backup); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("Expected an error, got %v", err)
	}
	dt.path = target
	if files := dt.files(); !slices.Equal(files, []string{"state.db"}) {
		t.Errorf("Expected no new files, got %v", files)
	}
	if names := dt.runnerNames(); len(names) != 1 {
		t.Errorf("Expected no change, got %v", names)
	}
}

func TestUntrusted(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		euid, owner int
		mode        os.FileMode
		want        bool
	}{
		{1000, 2000, 0o777, false},
		{0, 0, 0o755, false},
		{0, 1000, 0o700, true},
		{0, 0, 0o770, true},
		{0, 0, 0o777 | os.ModeSticky, false},
	} {
		if err := os.Chmod(dir, tt.mode); err != nil {
			t.Fatal(err)
		}
		fakeOwnership(t, tt.euid, map[string][2]int{dir: {tt.owner, tt.owner}}, nil)
		if got, err := databaseOwnership.untrusted(dir); err != nil || got != tt.want {
			t.Errorf("%+v: got %v, %v", tt, got, err)
		}
	}
}

// goneRunners is a provider that knows no runners.
type goneRunners struct{}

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
		m := runner.NewManager(s, oneBackend{goneInstances{fake}}, goneRunners{}, pool.NewManager(nil, s, log), runner.Options{}, log)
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

func TestDatabaseErrors_Clean(t *testing.T) {
	dt := newDatabaseTest(t)
	dt.mustRun("backup", dt.backup)
	name := filepath.Join(t.TempDir(), "a\x1b[31m\nb")
	_, err := dt.run(nil, "restore", "--yes", name)
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\n") || !strings.Contains(err.Error(), "a?[31m?b") {
		t.Errorf("Expected a clean error, got %v", err)
	}
	var out bytes.Buffer
	if err := printRestore(&out, name, &store.Contents{}, store.LostRunners{}); err != nil || strings.Contains(out.String(), "\x1b") {
		t.Errorf("Expected clean output, got %q, %v", out.String(), err)
	}
}

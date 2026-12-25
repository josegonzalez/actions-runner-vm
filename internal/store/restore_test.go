package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// restoreCase is a state of the data directory before a restore.
type restoreCase struct {
	name string
	// setup creates the files of the current database
	setup func(t *testing.T, path string)
	// healthy is set if the database can be read, and has the event "previous"
	healthy bool
}

// crashed creates a database whose event is only in the -wal file.
func crashed(t *testing.T, path, event string) {
	t.Helper()
	live := filepath.Join(t.TempDir(), "live.db")
	newDatabase(t, live)
	s, err := New(live)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addEvents(t, s, event)
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if suffix == "" && bytes.Contains(data, []byte(event)) || len(data) == 0 {
			t.Fatal("Expected the change to be only in the -wal file")
		}
		writeTestFile(t, path+suffix, data)
	}
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

var restoreCases = []restoreCase{
	{"closed", func(t *testing.T, path string) { newDatabase(t, path, "previous") }, true},
	{"changes in the -wal file", func(t *testing.T, path string) { crashed(t, path, "previous") }, true},
	{"no write-ahead log", func(t *testing.T, path string) {
		newDatabase(t, path, "previous")
		execDatabase(t, path, "PRAGMA journal_mode=DELETE")
	}, true},
	{"text instead of a database", func(t *testing.T, path string) {
		writeTestFile(t, path, []byte("this is not a database at all"))
	}, false},
	{"damaged, with a -wal file", func(t *testing.T, path string) {
		crashed(t, path, "previous")
		damage(t, path)
		writeTestFile(t, path+"-wal", []byte("rest of a -wal file"))
	}, false},
	{"missing", func(t *testing.T, path string) {}, false},
	{"missing, with files that are left", func(t *testing.T, path string) {
		crashed(t, path, "other")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path+"-journal", []byte("rest of a journal"))
	}, false},
}

// differentCases are enough for tests that try every step, since each of them
// replaces the database in another way.
var differentCases = []restoreCase{restoreCases[1], restoreCases[4], restoreCases[6]}

// damage overwrites the tables of a database, but not its header.
func damage(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 100; i < len(data); i++ {
		data[i] = 0xa5
	}
	writeTestFile(t, path, data)
}

// restoreTest is a data directory with a backup elsewhere.
type restoreTest struct {
	*testing.T
	dir, path, backup string
	before            map[string]string // The content of the files, by suffix
}

// testBackup is a backup with the event "restored". Making it once is faster.
var testBackup []byte

func newRestoreTest(t *testing.T, c restoreCase) *restoreTest {
	t.Helper()
	rt := &restoreTest{T: t, dir: t.TempDir(), backup: filepath.Join(t.TempDir(), "backup")}
	rt.path = filepath.Join(rt.dir, "state.db")
	if testBackup == nil {
		source := filepath.Join(t.TempDir(), "source.db")
		newDatabase(t, source, "restored")
		if _, _, err := Backup(t.Context(), source, rt.backup); err != nil {
			t.Fatal(err)
		}
		var err error
		if testBackup, err = os.ReadFile(rt.backup); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, rt.backup, testBackup)
	c.setup(t, rt.path)
	rt.before = rt.contents(rt.path)
	return rt
}

// contents returns the content of the files with a base name, except the -shm
// file and an empty -wal file, which have no changes.
func (rt *restoreTest) contents(base string) map[string]string {
	rt.Helper()
	files := map[string]string{}
	for _, suffix := range FileSuffixes {
		data, err := os.ReadFile(base + suffix)
		if err == nil && suffix != "-shm" && (suffix != "-wal" || len(data) > 0) {
			files[suffix] = string(data)
		}
	}
	return files
}

func (rt *restoreTest) restore(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	rt.Helper()
	lock, err := Lock(rt.path, logging.New("fatal"))
	if err != nil {
		rt.Fatal(err)
	}
	defer lock.Release()
	before, err := os.Stat(rt.path + ".lock")
	if err != nil {
		rt.Fatal(err)
	}
	if opts.Confirm == nil {
		opts.Confirm = func(*Contents, Changes) (bool, error) { return true, nil }
	}
	result, err := Restore(ctx, rt.path, lock, rt.backup, opts)
	if after, statErr := os.Stat(rt.path + ".lock"); statErr != nil || !os.SameFile(before, after) {
		rt.Errorf("Expected the lock file to stay, got %v", statErr)
	}
	if _, lockErr := Lock(rt.path, logging.New("fatal")); !errors.Is(lockErr, ErrLocked) {
		rt.Errorf("Expected the lock to be held until the end, got %v", lockErr)
	}
	return result, err
}

// wantUnchanged checks that the database is as before.
func (rt *restoreTest) wantUnchanged(c restoreCase) {
	rt.Helper()
	if c.healthy {
		if got := eventsOf(rt.T, rt.path); got != "previous" {
			rt.Errorf("Expected all changes of the current database, got %q", got)
		}
		return
	}
	got := rt.contents(rt.path)
	for suffix, content := range rt.before {
		if got[suffix] != content {
			rt.Errorf("Expected %q to be unchanged, got %q", suffix, got[suffix])
		}
	}
	if len(got) != len(rt.before) {
		rt.Errorf("Expected %d files, got %d", len(rt.before), len(got))
	}
}

// wantRestored checks the restored database, also after a start of the server.
func (rt *restoreTest) wantRestored() {
	rt.Helper()
	for _, suffix := range []string{"-wal", "-journal"} {
		if _, err := os.Lstat(rt.path + suffix); err == nil {
			rt.Errorf("Expected no %s file", suffix)
		}
	}
	if got := eventsOf(rt.T, rt.path); got != "restored" {
		rt.Errorf("Expected the content of the backup, got %q", got)
	}
	s, err := New(rt.path)
	if err != nil {
		rt.Fatal(err)
	}
	addEvents(rt.T, s, "new")
	if err := s.Close(); err != nil {
		rt.Error(err)
	}
	if got := eventsOf(rt.T, rt.path); got != "restored new" {
		rt.Errorf("Expected the restored database to work, got %q", got)
	}
}

// wantKept checks what is left of the previous database.
func (rt *restoreTest) wantKept(c restoreCase, result RestoreResult) {
	rt.Helper()
	if c.healthy {
		if len(result.Moved) != 0 || result.Copy == "" {
			rt.Errorf("Expected a copy, got %+v", result)
			return
		}
		if got := eventsOf(rt.T, result.Copy); got != "previous" {
			rt.Errorf("Expected all changes in the copy, got %q", got)
		}
		if info, err := os.Stat(result.Copy); err != nil || info.Mode() != 0o600 {
			rt.Errorf("Expected a copy with mode 0600, got %v, %v", info, err)
		}
		return
	}
	if result.Copy != "" {
		rt.Errorf("Expected no copy, got %s", result.Copy)
	}
	for suffix, content := range rt.before {
		if !slices.ContainsFunc(result.Moved, func(path string) bool {
			data, err := os.ReadFile(path)
			return err == nil && string(data) == content && strings.HasSuffix(path, suffix)
		}) {
			rt.Errorf("Expected the file %q to be kept, got %v", suffix, result.Moved)
		}
	}
}

// temporary returns the names of temporary files.
func (rt *restoreTest) temporary() []string {
	rt.Helper()
	return slices.DeleteFunc(filesIn(rt.T, rt.dir), func(name string) bool {
		return !strings.Contains(name, ".tmp-") && !strings.Contains(name, ".restore-")
	})
}

func (rt *restoreTest) wantNoTemporary() {
	rt.Helper()
	if names := rt.temporary(); len(names) != 0 {
		rt.Errorf("Expected no temporary files, got %v", names)
	}
}

func TestRestore(t *testing.T) {
	for _, c := range restoreCases {
		t.Run(c.name, func(t *testing.T) {
			rt := newRestoreTest(t, c)
			mode := os.FileMode(0o600)
			if _, exists := rt.before[""]; exists {
				mode = 0o640
				if err := os.Chmod(rt.path, mode); err != nil {
					t.Fatal(err)
				}
			}
			result, err := rt.restore(t.Context(), RestoreOptions{})
			if err != nil || !result.Restored {
				t.Fatalf("Expected a restore, got %+v, %v", result, err)
			}
			if info, err := os.Stat(rt.path); err != nil || info.Mode() != mode {
				t.Errorf("Expected mode %o, got %v, %v", mode, info, err)
			}
			rt.wantNoTemporary()
			rt.wantKept(c, result)
			rt.wantRestored()
		})
	}
}

// A failure at any step leaves the current database with all of its changes, and
// the next restore works.
func TestRestore_FailureAtEachStep(t *testing.T) {
	for _, c := range differentCases {
		t.Run(c.name, func(t *testing.T) {
			complete := newRestoreTest(t, c)
			steps := failStep(t, "")
			if _, err := complete.restore(t.Context(), RestoreOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, name := range slices.Clone(*steps) {
				t.Run(name, func(t *testing.T) {
					rt := newRestoreTest(t, c)
					failStep(t, name)
					result, err := rt.restore(t.Context(), RestoreOptions{})
					if !errors.Is(err, errStep) {
						t.Errorf("Expected the error of the step, got %v", err)
					}
					rt.wantNoTemporary()
					if name == "sync directory" {
						if !result.Restored {
							t.Error("Expected the restore to be reported")
						}
						rt.wantRestored()
						return
					}
					if result.Restored || len(result.Moved) > 0 {
						t.Errorf("Expected no restore, got %+v", result)
					}
					rt.wantUnchanged(c)
					for _, file := range filesIn(t, rt.dir) {
						path := filepath.Join(rt.dir, file)
						if strings.Contains(file, "before-restore") && path != result.Copy {
							t.Errorf("Expected no part of a copy, got %s", file)
						}
					}
					if result.Copy != "" {
						rt.wantKept(c, result)
					}

					failStep(t, "")
					result, err = rt.restore(t.Context(), RestoreOptions{})
					if err != nil {
						t.Fatal(err)
					}
					rt.wantKept(c, result)
					rt.wantRestored()
				})
			}
		})
	}
}

func TestRestore_CanceledAtEachStep(t *testing.T) {
	for _, c := range differentCases {
		t.Run(c.name, func(t *testing.T) {
			complete := newRestoreTest(t, c)
			steps := failStep(t, "")
			if _, err := complete.restore(t.Context(), RestoreOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, name := range slices.Clone(*steps) {
				rt := newRestoreTest(t, c)
				ctx, cancel := context.WithCancel(t.Context())
				onStep(t, name, cancel)
				result, err := rt.restore(ctx, RestoreOptions{})
				rt.wantNoTemporary()
				if name == "replace" || name == "sync directory" {
					if err != nil {
						t.Errorf("%s: expected no error, got %v", name, err)
					}
					rt.wantRestored()
					continue
				}
				if !errors.Is(err, context.Canceled) || result.Restored {
					t.Errorf("%s: expected context.Canceled, got %+v, %v", name, result, err)
				}
				rt.wantUnchanged(c)
			}
		})
	}
}

const (
	killPath = "ARVM_TEST_KILL_PATH"
	killAt   = "ARVM_TEST_KILL_AT"
)

// TestRestore_Killed runs this function in another process.
func TestKilledRestore(t *testing.T) {
	path := os.Getenv(killPath)
	if path == "" {
		t.Skip("Only for TestRestore_Killed")
	}
	at, err := strconv.Atoi(os.Getenv(killAt))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	step = func(string) error {
		if n++; n > at {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			// The signal can take a moment. Go would end a process that waits forever
			time.Sleep(time.Minute)
		}
		return nil
	}
	lock, err := Lock(path, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(t.Context(), path, lock, filepath.Join(filepath.Dir(path), "..", "backup"), RestoreOptions{
		Confirm: func(*Contents, Changes) (bool, error) { return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
}

// Killing a restore before any step loses nothing. The database is only missing
// if it was damaged or missing before.
func TestRestore_Killed(t *testing.T) {
	for _, c := range differentCases {
		t.Run(c.name, func(t *testing.T) {
			for at, killed := 0, true; killed; at++ {
				rt := newRestoreTest(t, c)
				// The other process finds the backup next to the directory
				if err := os.Rename(rt.dir, filepath.Join(filepath.Dir(rt.backup), "data")); err != nil {
					t.Fatal(err)
				}
				rt.dir = filepath.Join(filepath.Dir(rt.backup), "data")
				rt.path = filepath.Join(rt.dir, "state.db")

				cmd := exec.Command(os.Args[0], "-test.run=^TestKilledRestore$")
				cmd.Env = append(os.Environ(), killPath+"="+rt.path, killAt+"="+strconv.Itoa(at))
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				killed = errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
				if err != nil && !killed {
					t.Fatalf("Expected it to be killed, got %v: %s", err, out)
				}

				restored := false
				if c.healthy {
					events := eventsOf(t, rt.path)
					restored = events == "restored"
					if !restored && events != "previous" {
						t.Errorf("Step %d: expected one of the databases, got %q", at, events)
					}
				} else if data, err := os.ReadFile(rt.path); err == nil && string(data) != rt.before[""] {
					restored = true
				}
				if restored {
					rt.wantRestored()
				}
				// Every file that was there still is, maybe with another name
				if !c.healthy {
					for suffix, content := range rt.before {
						if !slices.ContainsFunc(filesInAll(t, rt.dir), func(name string) bool {
							data, err := os.ReadFile(filepath.Join(rt.dir, name))
							return err == nil && string(data) == content && strings.HasSuffix(name, suffix)
						}) {
							t.Errorf("Step %d: expected the file %q to be kept", at, suffix)
						}
					}
				}
				for _, name := range rt.temporary() {
					if info, err := os.Stat(filepath.Join(rt.dir, name)); err != nil || info.Mode().Perm()&0o077 != 0 && !c.healthy {
						t.Errorf("Step %d: expected a private temporary file, got %v, %v", at, info, err)
					}
				}
				if restored {
					continue
				}
				result, err := rt.restore(t.Context(), RestoreOptions{})
				if err != nil || !result.Restored {
					t.Errorf("Step %d: expected the next restore to work, got %v", at, err)
					continue
				}
				if c.healthy {
					rt.wantKept(c, result)
				}
				rt.wantRestored()
			}
		})
	}
}

func filesInAll(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRestore_KeptCopy(t *testing.T) {
	c := restoreCases[0]
	rt := newRestoreTest(t, c)
	first, err := rt.restore(t.Context(), RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rt.backup = first.Copy
	second, err := rt.restore(t.Context(), RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := eventsOf(t, rt.path); got != "previous" {
		t.Errorf("Expected the first state again, got %q", got)
	}
	if got := eventsOf(t, second.Copy); second.Copy == first.Copy || got != "restored" {
		t.Errorf("Expected another copy, got %s with %q", second.Copy, got)
	}
}

func TestRestore_RefusedBackup(t *testing.T) {
	damaged := func(t *testing.T, backup string) {
		data, err := os.ReadFile(backup)
		if err != nil {
			t.Fatal(err)
		}
		// Clear a page in the middle, and keep the header and the schema
		page := 4096 * (len(data) / 4096 / 2)
		copy(data[page:], bytes.Repeat([]byte{0xa5}, 4096))
		writeTestFile(t, backup, data)
	}
	exec := func(queries ...string) func(t *testing.T, backup string) {
		return func(t *testing.T, backup string) { execDatabase(t, backup, queries...) }
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, backup string)
		want   string
	}{
		"missing":       {func(t *testing.T, backup string) { _ = os.Remove(backup) }, "no such file"},
		"directory":     {func(t *testing.T, backup string) { _ = os.Remove(backup); _ = os.Mkdir(backup, 0o700) }, "not a regular file"},
		"named pipe":    {func(t *testing.T, backup string) { _ = os.Remove(backup); _ = syscall.Mkfifo(backup, 0o600) }, "not a regular file"},
		"text":          {func(t *testing.T, backup string) { writeTestFile(t, backup, []byte("This is a text file")) }, "not a database"},
		"empty":         {func(t *testing.T, backup string) { writeTestFile(t, backup, nil) }, "it is empty"},
		"other program": {func(t *testing.T, backup string) { _ = os.Remove(backup); newSQLite(t, backup) }, `no table "runners"`},
		"damaged":       {damaged, "damaged"},
		"cut off": {func(t *testing.T, backup string) {
			if err := os.Truncate(backup, 4096*10); err != nil {
				t.Fatal(err)
			}
		}, "malformed"},
		"new column":  {exec("ALTER TABLE jobs ADD COLUMN \"a\u202e\x1b[31m\" TEXT"), `the column "a\u202e\x1b[31m" of its table "jobs"`},
		"new table":   {exec("CREATE TABLE other (id INTEGER)"), `its table "other"`},
		"new trigger": {exec("CREATE TRIGGER t AFTER INSERT ON jobs BEGIN DELETE FROM runners; END"), `its table "t"`},
		"generated column": {
			exec("ALTER TABLE jobs ADD COLUMN extra AS (id + 1)"), `the column "extra (generated)"`,
		},
		"view instead of a table": {
			exec("ALTER TABLE jobs RENAME TO j", "CREATE VIEW jobs AS SELECT * FROM j"), "",
		},
		"view": {
			exec("DROP TABLE events", "CREATE VIEW events AS WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT i AS id FROM n"), `its "events" is not a table`,
		},
		"required view": {
			exec("DROP TABLE runners", "CREATE VIEW runners AS SELECT 1 AS id"), `no table "runners"`,
		},
		"virtual table": {
			exec("DROP TABLE settings", "CREATE VIRTUAL TABLE settings USING rtree(id, a, b)"), "",
		},
		"new index":     {exec("CREATE INDEX other ON jobs(pool_id)"), `the index "other" of its table "jobs"`},
		"changed index": {exec("DROP INDEX idx_jobs_status", "CREATE INDEX idx_jobs_status ON jobs(status, id)"), `the index "idx_jobs_status"`},
		"index with an expression": {
			exec("DROP INDEX idx_jobs_status", "CREATE INDEX idx_jobs_status ON jobs(abs(status))"), `the index "idx_jobs_status"`,
		},
		"partial index": {
			exec("DROP INDEX idx_jobs_status", "CREATE INDEX idx_jobs_status ON jobs(status) WHERE id > 1"), `the index "idx_jobs_status"`,
		},
		"no primary key": {
			exec("DROP TABLE settings", "CREATE TABLE settings (key TEXT, value TEXT, updated_at DATETIME)"), `has no index "sqlite_autoindex_settings_1"`,
		},
		"changes elsewhere": {func(t *testing.T, backup string) { writeTestFile(t, backup+"-wal", []byte("x")) }, "changes that are not in it"},
	} {
		t.Run(name, func(t *testing.T) {
			c := restoreCases[1]
			rt := newRestoreTest(t, c)
			tc.change(t, rt.backup)
			_, err := rt.restore(t.Context(), RestoreOptions{Confirm: func(*Contents, Changes) (bool, error) {
				t.Error("Expected no question")
				return true, nil
			}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Expected an error with %q, got %v", tc.want, err)
			}
			wantFiles(t, rt.dir, "state.db", "state.db.lock")
			rt.wantUnchanged(c)
		})
	}

	t.Run("the database itself", func(t *testing.T) {
		c := restoreCases[1]
		rt := newRestoreTest(t, c)
		rt.backup = filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(rt.path, rt.backup); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.restore(t.Context(), RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "the database itself") {
			t.Errorf("Expected an error, got %v", err)
		}
		rt.wantUnchanged(c)
	})
}

// newSQLite creates a database that is not from arvm.
func newSQLite(t *testing.T, path string) {
	t.Helper()
	writeTestFile(t, path, nil)
	execDatabase(t, path, "CREATE TABLE notes (text TEXT)")
}

func TestRestore_OlderBackup(t *testing.T) {
	rt := newRestoreTest(t, restoreCases[0])
	execDatabase(t, rt.backup, "ALTER TABLE runner_logs DROP COLUMN skipped", "ALTER TABLE jobs DROP COLUMN provider", "DROP TABLE settings", "DROP INDEX idx_events_type")
	if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	rt.wantRestored()
	c, err := openConn(t.Context(), rt.path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if schema, err := c.schema(t.Context()); err != nil || !slices.Contains(schema["jobs"].columns, "provider") || schema["settings"] == nil || len(schema["events"].indexes) != 2 {
		t.Errorf("Expected the start to add what is missing, got %v, %v", schema, err)
	}
}

func TestRestore_NotConfirmed(t *testing.T) {
	for _, c := range restoreCases {
		rt := newRestoreTest(t, c)
		result, err := rt.restore(t.Context(), RestoreOptions{Confirm: func(*Contents, Changes) (bool, error) { return false, nil }})
		if err != nil || result.Restored || result.Copy != "" || len(result.Moved) > 0 {
			t.Errorf("%s: expected no change, got %+v, %v", c.name, result, err)
		}
		rt.wantUnchanged(c)
		rt.wantNoTemporary()
	}
}

func TestRestore_NeedsLock(t *testing.T) {
	rt := newRestoreTest(t, restoreCases[0])
	for _, lock := range []*FileLock{nil, {}} {
		if _, err := Restore(t.Context(), rt.path, lock, rt.backup, RestoreOptions{}); err == nil {
			t.Error("Expected an error without a lock")
		}
	}
}

// Another process that reads the database keeps the changes from being written to
// it.
func TestRestore_DatabaseInUse(t *testing.T) {
	saved := swapTimeout
	swapTimeout = 50
	defer func() { swapTimeout = saved }()

	c := restoreCases[1]
	for name, query := range map[string]string{
		"reads":     "SELECT COUNT(*) FROM events",
		"connected": "",
	} {
		t.Run(name, func(t *testing.T) {
			rt := newRestoreTest(t, c)
			reader, err := openConn(t.Context(), rt.path, "mode=rw")
			if err != nil {
				t.Fatal(err)
			}
			defer reader.close()
			var n int
			if err := reader.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM events").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if query != "" {
				// An older state than the newest, so that the checkpoint must wait
				if _, err := reader.ExecContext(t.Context(), "BEGIN"); err != nil {
					t.Fatal(err)
				}
				if err := reader.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
					t.Fatal(err)
				}
			}
			result, err := rt.restore(t.Context(), RestoreOptions{})
			if !errors.Is(err, ErrInUse) || result.Restored {
				t.Errorf("Expected ErrInUse, got %+v, %v", result, err)
			}
			if info, err := os.Stat(rt.path + "-wal"); err != nil || query != "" && info.Size() == 0 {
				t.Errorf("Expected the -wal file to stay, got %v, %v", info, err)
			}
			rt.wantUnchanged(c)
			rt.wantKept(c, result)
			rt.wantNoTemporary()
		})
	}
}

// A change that is made after the copy would be in neither file.
func TestRestore_ChangedMeanwhile(t *testing.T) {
	for _, name := range []string{"copy", "prepare", "exclude others"} {
		t.Run(name, func(t *testing.T) {
			rt := newRestoreTest(t, restoreCases[1])
			onStep(t, name, func() {
				s, err := New(rt.path)
				if err != nil {
					t.Error(err)
					return
				}
				addEvents(t, s, "late")
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			})
			result, err := rt.restore(t.Context(), RestoreOptions{})
			if err == nil || result.Restored {
				t.Errorf("Expected an error, got %+v", result)
			}
			if got := eventsOf(t, rt.path); got != "previous late" {
				t.Errorf("Expected all changes, got %q", got)
			}
			rt.wantNoTemporary()
		})
	}

	for _, name := range []string{"checkpoint", "leave wal mode", "remove journal", "lock", "replace"} {
		rt := newRestoreTest(t, restoreCases[1])
		onStep(t, name, func() {
			c, err := openConn(t.Context(), rt.path, "mode=rw&_busy_timeout=20")
			if err != nil {
				t.Error(err)
				return
			}
			defer c.close()
			if _, err := c.ExecContext(t.Context(), "DELETE FROM events"); primaryCode(err) != 5 {
				t.Errorf("%s: expected the database to be locked, got %v", name, err)
			}
		})
		if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
			t.Error(err)
		}
		rt.wantRestored()
	}
}

// If the files of a damaged database cannot be put back, the error says where they
// are.
func TestRestore_CannotMoveBack(t *testing.T) {
	rt := newRestoreTest(t, restoreCases[4])
	saved := step
	step = func(name string) error {
		if name == "replace" || name == "move back" {
			return errStep
		}
		return nil
	}
	defer func() { step = saved }()
	_, err := rt.restore(t.Context(), RestoreOptions{})
	if err == nil {
		t.Fatal("Expected an error")
	}
	moved, globErr := filepath.Glob(rt.path + ".before-restore-*")
	if globErr != nil || len(moved) < 2 {
		t.Fatalf("Expected the files, got %v, %v", moved, globErr)
	}
	for _, path := range moved {
		if suffix := strings.TrimLeft(path[len(rt.path+".before-restore-"):], "0123456789TZ"); suffix == "" && !strings.Contains(err.Error(), path+" to ") || !strings.Contains(err.Error(), path) {
			t.Errorf("Expected %s in %v", path, err)
		}
	}
}

// SQLite undoes a change that a crash has interrupted before the copy is made.
func TestRestore_HotJournal(t *testing.T) {
	c := restoreCase{name: "hot journal", healthy: true, setup: func(t *testing.T, path string) {
		live := filepath.Join(t.TempDir(), "live.db")
		newDatabase(t, live, "previous")
		conn, err := openConn(t.Context(), live, "mode=rw&_journal_mode=DELETE")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.close()
		for _, q := range []string{
			"CREATE TABLE IF NOT EXISTS big (x)", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 500) INSERT INTO big SELECT hex(randomblob(500)) FROM n",
			"PRAGMA cache_size=1", "BEGIN", "UPDATE events SET event_type = 'unfinished'", "UPDATE big SET x = 'y' || x",
		} {
			if _, err := conn.ExecContext(t.Context(), q); err != nil {
				t.Fatal(err)
			}
		}
		for _, suffix := range []string{"", "-journal"} {
			data, err := os.ReadFile(live + suffix)
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, path+suffix, data)
		}
	}}
	rt := newRestoreTest(t, c)
	result, err := rt.restore(t.Context(), RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rt.wantKept(c, result)
	rt.wantRestored()
}

func TestRestore_DirectoryNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	c := restoreCases[0]
	rt := newRestoreTest(t, c)
	lock, err := Lock(rt.path, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if err := os.Chmod(rt.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err = Restore(t.Context(), rt.path, lock, rt.backup, RestoreOptions{})
	if chmodErr := os.Chmod(rt.dir, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("Expected a permission error, got %v", err)
	}
	wantFiles(t, rt.dir, "state.db", "state.db.lock")
	rt.wantUnchanged(c)
}

func TestRestore_Changes(t *testing.T) {
	type runner struct {
		id, state, instance string
		provider            int // ID that the provider gave it
	}
	add := func(t *testing.T, s *Store, runners ...runner) {
		t.Helper()
		now := time.Now()
		for _, r := range runners {
			if err := s.CreateRunner(&Runner{ID: r.id, Name: "arvm-" + r.id, PoolID: "p", BackendType: "b", State: r.state, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec("UPDATE runners SET instance_id = NULLIF(?, ''), github_runner_id = NULLIF(?, 0) WHERE id = ?", r.instance, r.provider, r.id); err != nil {
				t.Fatal(err)
			}
		}
	}

	rt := newRestoreTest(t, restoreCases[5])
	source := filepath.Join(t.TempDir(), "source.db")
	s, err := New(source)
	if err != nil {
		t.Fatal(err)
	}
	add(t, s, runner{"r1", "provisioning", "i1", 0}, runner{"r2", "pending", "", 0}, runner{"r3", "idle", "i3", 3}, runner{"r5", "registering", "i5", 0})
	var ids []string
	for range 4 {
		token, _, err := s.CreateToken("t", []string{ScopeRead}, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, token.ID)
	}
	if _, err := s.RevokeToken(ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	rt.backup = filepath.Join(t.TempDir(), "backup")
	if _, _, err := Backup(t.Context(), source, rt.backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, rt.path); err != nil {
		t.Fatal(err)
	}

	if s, err = New(rt.path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`
		UPDATE runners SET state = 'busy', instance_id = 'i' || substr(id, 2), github_runner_id = substr(id, 2) WHERE id != 'r5'
	`); err != nil {
		t.Fatal(err)
	}
	add(t, s, runner{"r4", "busy", "i4", 4}, runner{"gone", "failed", "", 5}, runner{"gone2", "terminating", "", 6}, runner{"left", "failed", "i7", 7})
	for _, id := range ids[:3] {
		if _, err := s.RevokeToken(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	names := func(runners []*Runner) string {
		var names []string
		for _, r := range runners {
			names = append(names, r.Name+" "+r.BackendType)
		}
		return strings.Join(names, ", ")
	}
	if _, err := rt.restore(t.Context(), RestoreOptions{Confirm: func(c *Contents, changes Changes) (bool, error) {
		if changes.Unreadable != nil || c.Runners != 4 {
			t.Errorf("Unexpected %+v, %+v", c, changes)
		}
		if got := names(changes.Unknown); got != "arvm-left b, arvm-r2 b, arvm-r4 b" {
			t.Errorf("Unexpected unknown runners %q", got)
		}
		if got := names(changes.Interrupted); got != "arvm-r1 b" {
			t.Errorf("Unexpected interrupted runners %q", got)
		}
		// The first one was revoked in the backup already
		if c.ValidTokens != 3 || changes.RevokedTokens != 2 {
			t.Errorf("Expected 2 of 3 valid tokens to be revoked, got %d of %d", changes.RevokedTokens, c.ValidTokens)
		}
		return true, nil
	}}); err != nil {
		t.Fatal(err)
	}
}

// Another process can create a database while a damaged one is being replaced. It
// stays, and the files of the damaged one do not get next to it.
func TestRestore_CreatedMeanwhile(t *testing.T) {
	for _, c := range restoreCases[3:] {
		t.Run(c.name, func(t *testing.T) {
			rt := newRestoreTest(t, c)
			onStep(t, "replace", func() { newDatabase(t, rt.path, "created") })
			result, err := rt.restore(t.Context(), RestoreOptions{})
			if err == nil || !strings.Contains(err.Error(), "another process created") || result.Restored {
				t.Fatalf("Expected an error, got %+v, %v", result, err)
			}
			rt.wantNoTemporary()
			for _, suffix := range FileSuffixes[1:] {
				if _, err := os.Lstat(rt.path + suffix); err == nil {
					t.Errorf("Expected no %s file", suffix)
				}
			}
			if got := eventsOf(t, rt.path); got != "created" {
				t.Errorf("Expected the new database, got %q", got)
			}
			kept, globErr := filepath.Glob(rt.path + ".before-restore-*")
			if globErr != nil {
				t.Fatal(globErr)
			}
			for _, path := range kept {
				if !strings.Contains(err.Error(), "is now at "+path) {
					t.Errorf("Expected %s in %v", path, err)
				}
			}
			for suffix, content := range rt.before {
				if !slices.ContainsFunc(kept, func(path string) bool {
					data, err := os.ReadFile(path)
					return err == nil && string(data) == content && strings.HasSuffix(path, suffix)
				}) {
					t.Errorf("Expected the file %q to be kept, got %v", suffix, kept)
				}
			}
		})
	}
}

// A server must not hide an unfinished restore with an empty database.
func TestNewLocked_InterruptedRestore(t *testing.T) {
	for name, refused := range map[string]bool{
		"state.db.before-restore-20260101T000000Z": true,
		"state.db.restore-123":                     true,
		"state.db.lock":                            false,
		"other.db.restore-123":                     false,
	} {
		path := filepath.Join(t.TempDir(), "state.db")
		left := filepath.Join(filepath.Dir(path), name)
		writeTestFile(t, left, nil)
		s, err := NewLocked(path, logging.New("fatal"))
		if err == nil {
			err = s.Close()
		}
		if !refused {
			if err != nil {
				t.Errorf("%s: unexpected error %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), left) || !strings.Contains(err.Error(), "arvm database restore") {
			t.Errorf("%s: expected an error, got %v", name, err)
		}
		if missing(path) != nil {
			t.Errorf("%s: expected no new database", name)
		}
		newDatabase(t, path)
		if s, err = NewLocked(path, logging.New("fatal")); err != nil {
			t.Errorf("%s: expected a start with a database, got %v", name, err)
			continue
		}
		s.Close()
	}
}

// The IDs of jobs go on after those of the backup, since a setting refers to them.
func TestRestore_JobIDs(t *testing.T) {
	rt := newRestoreTest(t, restoreCases[5])
	add := func(s *Store) (id int64) {
		t.Helper()
		if err := s.CreateJob(&Job{GitHubJobID: 1, PoolID: "p", Status: "completed", QueuedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRow("SELECT MAX(id) FROM jobs").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	open := func() *Store {
		t.Helper()
		s, err := New(rt.path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	s := open()
	add(s)
	last := add(s)
	if err := s.SetSetting("github_server_last_old_job", strconv.FormatInt(last, 10)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting(SettingGitHubServer, "github.com"); err != nil {
		t.Fatal(err)
	}
	// Without the stored sequence, the next job would get an ID of an old one
	if _, err := s.db.Exec("DELETE FROM jobs"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Backup(t.Context(), rt.path, rt.backup+"2"); err != nil {
		t.Fatal(err)
	}
	add(s)
	if err := s.SetSetting("github_server_last_old_job", "3"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	rt.backup += "2"
	if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	for key, want := range map[string]string{"github_server_last_old_job": strconv.FormatInt(last, 10), SettingGitHubServer: "github.com"} {
		if got, found, err := s.GetSetting(key); err != nil || !found || got != want {
			t.Errorf("Expected %s to be %q, got %q, %v, %v", key, want, got, found, err)
		}
	}
	if id := add(s); id != last+1 {
		t.Errorf("Expected job %d, got %d", last+1, id)
	}
}

// A check that takes long ends with the context.
func TestCheckBackup_Interrupted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	newDatabase(t, path)
	c, err := openCopy(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = c.each(ctx, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT COUNT(*) FROM n", nil, func(*sql.Rows) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("Expected it to end, got %v after %s", err, time.Since(start))
	}
}

package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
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
		return !strings.Contains(name, ".tmp-") && !strings.Contains(name, ".restore-") && !strings.Contains(name, ".check-")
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
				if err := os.Chmod(rt.path, 0o644); err != nil {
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
			if len(result.Moved) > 0 {
				wantMode(t, mode, result.Moved[0])
			}
			rt.wantNoTemporary()
			rt.wantKept(c, result)
			if result.CopyRefused != nil {
				t.Errorf("Expected a copy that can be restored, got %v", result.CopyRefused)
			}
			rt.wantRestored()
		})
	}
}

// A failure at any step leaves the current database with all of its changes, and
// the next restore works.
func TestRestore_FailureAtEachStep(t *testing.T) {
	for _, c := range append(journalCases(t), differentCases...) {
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
	for _, c := range append(journalCases(t), differentCases...) {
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
	for _, c := range append(journalCases(t), differentCases...) {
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
		"new trigger": {exec("CREATE TRIGGER t AFTER INSERT ON jobs BEGIN DELETE FROM runners; END"), `its trigger "t"`},
		"generated column": {
			exec("ALTER TABLE jobs ADD COLUMN extra AS (id + 1)"), `the computed column "extra"`,
		},
		"view instead of a table": {
			exec("ALTER TABLE jobs RENAME TO j", "CREATE VIEW jobs AS SELECT * FROM j"), "",
		},
		"view": {
			exec("DROP TABLE events", "CREATE VIEW events AS WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT i AS id FROM n"), `its view "events"`,
		},
		"required view": {
			exec("DROP TABLE runners", "CREATE VIEW runners AS SELECT 1 AS id"), `no table "runners"`,
		},
		"virtual table": {
			exec("DROP TABLE settings", "CREATE VIRTUAL TABLE settings USING rtree(id, a, b)"), `its virtual table "settings"`,
		},
		"trigger with the name of a table, before it": {
			exec(
				"CREATE TRIGGER settings AFTER INSERT ON jobs BEGIN DELETE FROM runners; END",
				"CREATE TABLE s AS SELECT * FROM settings", "DROP TABLE settings", "DROP TABLE s",
				"CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at DATETIME NOT NULL)",
			), `its trigger "settings"`,
		},
		"trigger with a name of SQLite": {
			exec(
				"CREATE TRIGGER t AFTER INSERT ON jobs BEGIN DELETE FROM runners; END", "PRAGMA writable_schema=ON",
				"UPDATE sqlite_master SET name = 'sqlite_t', sql = replace(sql, 'TRIGGER t', 'TRIGGER sqlite_t') WHERE type = 'trigger'",
			), `its trigger "sqlite_t"`,
		},
		"token ID that is no UUID":     {exec(insertToken("'admin'")), `the ID "admin" of one of its API tokens is not a UUID`},
		"token ID in capitals":         {exec(insertToken("upper('" + tokenID + "')")), "is not a UUID"},
		"token ID that is not text":    {exec(insertToken("CAST('" + tokenID + "' AS BLOB)")), "is not a UUID"},
		"token without an ID":          {exec(insertToken("NULL")), "the ID NULL of one"},
		"token ID that is not visible": {exec(insertToken("'a' || char(27)")), "is not a UUID"},
		"new index":                    {exec("CREATE INDEX other ON jobs(pool_id)"), `the index "other" of its table "jobs"`},
		"changed index":                {exec("DROP INDEX idx_jobs_status", "CREATE INDEX idx_jobs_status ON jobs(status, id)"), `the index "idx_jobs_status"`},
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

const tokenID = "0b9d6f0e-3c0b-4a55-9d0a-6f1c1f3f7a11"

// insertToken returns a query that adds a token whose ID is an SQL expression.
func insertToken(id string) string {
	return "INSERT INTO api_tokens (id, name, token_hash, scopes, created_at) VALUES (" + id + ", 'ci', 'hash', 'read', '2026-01-01 00:00:00')"
}

// newSQLite creates a database that is not from arvm.
func newSQLite(t *testing.T, path string) {
	t.Helper()
	writeTestFile(t, path, nil)
	execDatabase(t, path, "CREATE TABLE notes (text TEXT)")
}

func TestRestore_OlderBackup(t *testing.T) {
	rt := newRestoreTest(t, restoreCases[0])
	execDatabase(t, rt.backup, "ALTER TABLE runner_logs DROP COLUMN skipped", "ALTER TABLE jobs DROP COLUMN provider", "DROP TABLE settings", "DROP TABLE pools", "DROP INDEX idx_events_type")
	if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	rt.wantRestored()
	c, err := openConn(t.Context(), rt.path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if schema, err := c.schema(t.Context()); err != nil || !slices.Contains(schema["jobs"].columns, column{name: "provider"}) || schema["settings"] == nil || len(schema["events"].indexes) != 2 {
		t.Errorf("Expected the start to add what is missing, got %v, %v", schema, err)
	}
}

// firstSchema has the tables of the first version of arvm.
const firstSchema = `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at DATETIME DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE runners (
	id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, pool_id TEXT NOT NULL, backend_type TEXT NOT NULL,
	instance_id TEXT, github_runner_id INTEGER, jit_config TEXT, state TEXT NOT NULL DEFAULT 'pending',
	current_job_id INTEGER, error_message TEXT, created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP, started_at DATETIME, registered_at DATETIME,
	busy_at DATETIME, completed_at DATETIME
);
CREATE INDEX idx_runners_pool ON runners(pool_id);
CREATE INDEX idx_runners_state ON runners(state);
CREATE TABLE jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT, github_job_id INTEGER NOT NULL, github_run_id INTEGER, runner_id TEXT,
	pool_id TEXT NOT NULL, repository TEXT, workflow_name TEXT, job_name TEXT, labels TEXT,
	status TEXT NOT NULL DEFAULT 'queued', queued_at DATETIME DEFAULT CURRENT_TIMESTAMP, assigned_at DATETIME,
	started_at DATETIME, completed_at DATETIME, result TEXT, FOREIGN KEY (runner_id) REFERENCES runners(id)
);
CREATE INDEX idx_jobs_github_job ON jobs(github_job_id);
CREATE INDEX idx_jobs_runner ON jobs(runner_id);
CREATE INDEX idx_jobs_status ON jobs(status);
CREATE TABLE pools (
	name TEXT PRIMARY KEY, enabled INTEGER DEFAULT 1, current_runners INTEGER DEFAULT 0,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE runner_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT, runner_id TEXT NOT NULL, timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
	level TEXT, message TEXT, FOREIGN KEY (runner_id) REFERENCES runners(id)
);
CREATE INDEX idx_runner_logs_runner ON runner_logs(runner_id);
CREATE TABLE events (
	id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp DATETIME DEFAULT CURRENT_TIMESTAMP, event_type TEXT NOT NULL,
	entity_type TEXT, entity_id TEXT, data TEXT, actor TEXT
);
CREATE INDEX idx_events_type ON events(event_type);
CREATE INDEX idx_events_entity ON events(entity_type, entity_id);
CREATE TABLE api_tokens (
	id TEXT PRIMARY KEY, name TEXT, token_hash TEXT NOT NULL UNIQUE, scopes TEXT,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP, last_used_at DATETIME, expires_at DATETIME, revoked INTEGER DEFAULT 0
);
`

// Databases of all earlier versions can be backed up as they are and restored,
// also with the tables of SQLite itself.
func TestBackup_EarlierVersions(t *testing.T) {
	queries := []string{firstSchema, "INSERT INTO events (event_type) VALUES ('restored')", insertToken("'" + tokenID + "'")}
	for _, version := range []struct {
		name  string
		added []string // Since the version before
	}{
		{"first commit", nil},
		{"with statistics", []string{"ANALYZE"}},
		{"v0.1.0", []string{"ALTER TABLE runner_logs ADD COLUMN skipped INTEGER NOT NULL DEFAULT 0"}},
		{"providers", []string{
			"ALTER TABLE runners ADD COLUMN provider TEXT NOT NULL DEFAULT 'github'",
			"ALTER TABLE jobs ADD COLUMN provider TEXT NOT NULL DEFAULT 'github'",
		}},
		{"settings", []string{"CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at DATETIME NOT NULL)"}},
		{"disabled runners", []string{"ALTER TABLE runners ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0"}},
		{"stopped jobs", []string{
			"ALTER TABLE runners ADD COLUMN job_stopped_at DATETIME",
			"ALTER TABLE runners ADD COLUMN job_stop_limit TEXT",
		}},
		{"ended jobs", []string{"ALTER TABLE runners ADD COLUMN job_ended_at DATETIME"}},
		{"final output", []string{"ALTER TABLE runners ADD COLUMN output_final INTEGER NOT NULL DEFAULT 0"}},
		{"resources of jobs", []string{
			"ALTER TABLE runners ADD COLUMN disk_start_bytes INTEGER",
			"ALTER TABLE jobs ADD COLUMN cpu_seconds REAL",
			"ALTER TABLE jobs ADD COLUMN memory_peak_bytes INTEGER",
			"ALTER TABLE jobs ADD COLUMN disk_used_bytes INTEGER",
			"ALTER TABLE jobs ADD COLUMN disk_end_bytes INTEGER",
		}},
	} {
		queries = append(queries, version.added...)
		t.Run(version.name, func(t *testing.T) {
			rt := newRestoreTest(t, restoreCases[0])
			source := filepath.Join(t.TempDir(), "source.db")
			writeTestFile(t, source, nil)
			execDatabase(t, source, queries...)
			rt.backup += "2"
			if contents, _, err := Backup(t.Context(), source, rt.backup); err != nil || contents.ValidTokens != 1 {
				t.Fatalf("Expected a backup with a token, got %+v, %v", contents, err)
			}
			if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
				t.Fatal(err)
			}
			rt.wantRestored()
		})
	}
}

// A backup that could not be restored is refused, and works after the advice in
// the error was followed.
func TestBackup_Unknown(t *testing.T) {
	for name, tc := range map[string]struct {
		change, want, advice string
	}{
		"index":                     {"CREATE INDEX \"my index\" ON jobs(repository)", `the index "my index" of its table "jobs"`, ""},
		"table with a space":        {"CREATE TABLE \"my notes\" (text TEXT)", `its table "my notes"`, ""},
		"name with a dot":           {"CREATE TABLE \"main.jobs\" (text TEXT)", `its table "main.jobs"`, ""},
		"name with a comment":       {"CREATE TABLE \"jobs--x\" (text TEXT)", `its table "jobs--x"`, ""},
		"changed index":             {"DROP INDEX idx_jobs_status; CREATE INDEX idx_jobs_status ON jobs(status, id)", `the index "idx_jobs_status"`, `DROP INDEX "idx_jobs_status";`},
		"table":                     {"CREATE TABLE notes (text TEXT); CREATE INDEX n ON notes(text)", `its table "notes"`, `DROP TABLE "notes";`},
		"column":                    {"ALTER TABLE jobs ADD COLUMN note TEXT", `the column "note" of its table "jobs"`, `ALTER TABLE "jobs" DROP COLUMN "note";`},
		"computed":                  {"ALTER TABLE jobs ADD COLUMN note AS (id + 1)", `the computed column "note"`, `ALTER TABLE "jobs" DROP COLUMN "note";`},
		"trigger":                   {"CREATE TRIGGER jobs AFTER INSERT ON jobs BEGIN DELETE FROM events; END", `its trigger "jobs"`, `DROP TRIGGER "jobs";`},
		"view":                      {"CREATE VIEW v AS SELECT * FROM jobs", `its view "v"`, `DROP VIEW "v";`},
		"virtual table":             {"CREATE VIRTUAL TABLE a_search USING rtree(id, a, b)", `its virtual table "a_search"`, `DROP TABLE "a_search";`},
		"token ID":                  {insertToken("'admin'"), `the ID "admin" of one of its API tokens is not a UUID`, `DELETE FROM api_tokens WHERE id COLLATE BINARY IS CAST(X'61646D696E' AS TEXT);`},
		"token ID that is not text": {insertToken("X'61'"), `the ID X'61' of`, `DELETE FROM api_tokens WHERE id COLLATE BINARY IS X'61';`},
		"token ID that starts with that of another token": {
			insertToken("'"+tokenID+"'") + ";" + strings.Replace(insertToken("'"+tokenID+"' || char(0) || 'x'"), "'hash'", "'other'", 1),
			`the ID "` + tokenID + `\x00x" of one of its API tokens is not a UUID`,
			"DELETE FROM api_tokens WHERE id COLLATE BINARY IS CAST(X'" + fmt.Sprintf("%X", tokenID+"\x00x") + "' AS TEXT);",
		},
		"token ID with quotes": {insertToken("'it''s'"), `the ID "it's" of`, `DELETE FROM api_tokens WHERE id COLLATE BINARY IS CAST(X'69742773' AS TEXT);`},
		"column with the name of a computed one": {
			"ALTER TABLE api_tokens ADD COLUMN \"expires_at (generated)\" TEXT", `the column "expires_at (generated)" of its table "api_tokens"`, "",
		},
		"name with quotes": {"CREATE INDEX \"a\"\"; b\" ON jobs(repository)", `the index "a\"; b"`, ""},
		"no token ID":      {insertToken("NULL"), `the ID NULL`, `DELETE FROM api_tokens WHERE id COLLATE BINARY IS NULL;`},
		"hidden name":      {"CREATE TABLE \"a\x1b\" (text TEXT)", `its table "a\x1b"`, ""},
		"unique columns":   {"DROP TABLE pools; CREATE TABLE pools (name TEXT PRIMARY KEY, enabled INTEGER UNIQUE)", `the index "sqlite_autoindex_pools_2"`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, target := filepath.Join(dir, "state.db"), filepath.Join(dir, "backup")
			newDatabase(t, path, "restored")
			execDatabase(t, path, tc.change)
			_, _, err := Backup(t.Context(), path, target)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), path) {
				t.Fatalf("Expected an error with %q, got %v", tc.want, err)
			}
			wantFiles(t, dir, "state.db")
			_, advice, found := strings.Cut(err.Error(), "and enter this at its prompt: ")
			if advice != tc.advice || found != (tc.advice != "") {
				t.Fatalf("Expected the advice %q, got %v", tc.advice, err)
			}
			if !found {
				if says := strings.Contains(err.Error(), "remove it with sqlite3"); says == (name == "unique columns") {
					t.Errorf("Unexpected advice in %v", err)
				}
				return
			}

			execDatabase(t, path, advice)
			rt := newRestoreTest(t, restoreCases[0])
			rt.backup = target
			if _, _, err := Backup(t.Context(), path, target); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
				t.Fatal(err)
			}
			rt.wantRestored()
		})
	}
}

// contentsOf returns the entries of the schema and the IDs of the tokens.
func contentsOf(t *testing.T, path string) (entries []string) {
	t.Helper()
	c, err := openConn(t.Context(), path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	err = c.each(t.Context(), "SELECT type || ' ' || name || ' ' || COALESCE(sql, '') FROM sqlite_master UNION ALL SELECT 'token ' || quote(id) FROM api_tokens", nil, func(rows *sql.Rows) error {
		var entry string
		err := rows.Scan(&entry)
		entries = append(entries, entry)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// The statement for a token does not remove one that only the rules of the column
// treat as equal, if someone created the table again with other rules.
func TestBackup_StatementComparesExactly(t *testing.T) {
	for collation, id := range map[string]string{"NOCASE": strings.ToUpper(tokenID), "RTRIM": tokenID + " "} {
		t.Run(collation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			newDatabase(t, path, "restored")
			execDatabase(t, path,
				"DROP TABLE api_tokens",
				"CREATE TABLE api_tokens (id TEXT COLLATE "+collation+", name TEXT, token_hash TEXT NOT NULL, scopes TEXT, created_at DATETIME, last_used_at DATETIME, expires_at DATETIME, revoked INTEGER DEFAULT 0, PRIMARY KEY (id COLLATE BINARY), UNIQUE (token_hash))",
				insertToken("'"+tokenID+"'"),
				strings.Replace(insertToken("'"+id+"'"), "'hash'", "'other'", 1),
			)
			before := contentsOf(t, path)
			_, _, err := Backup(t.Context(), path, path+".backup")
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(id)) {
				t.Fatalf("Expected an error about %q, got %v", id, err)
			}
			_, statement, _ := strings.Cut(err.Error(), "and enter this at its prompt: ")
			execDatabase(t, path, statement)
			want := slices.DeleteFunc(before, func(entry string) bool { return entry == "token '"+id+"'" })
			if got := contentsOf(t, path); !slices.Equal(got, want) {
				t.Errorf("Expected only the token %q to be removed, got %q", id, got)
			}
			if _, _, err := Backup(t.Context(), path, path+".backup"); err != nil {
				t.Errorf("Expected a backup to work then, got %v", err)
			}
		})
	}
}

// The statements work at the prompt of the sqlite3 program. As an argument in a
// shell, which can change their quotes, they remove the same or nothing.
func TestBackup_StatementInSQLite(t *testing.T) {
	program, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 is not installed")
	}
	for name, change := range map[string]string{
		"index":           "CREATE INDEX n ON jobs(repository)",
		"table":           "CREATE TABLE notes (text TEXT)",
		"column":          "ALTER TABLE jobs ADD COLUMN note TEXT",
		"trigger":         "CREATE TRIGGER jobs AFTER INSERT ON jobs BEGIN DELETE FROM events; END",
		"view":            "CREATE VIEW v AS SELECT * FROM jobs",
		"token":           insertToken("'id'"),
		"token of digits": insertToken("'11'"),
		"token of bytes":  insertToken("X'6964'"),
		"no token ID":     insertToken("NULL"),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			newDatabase(t, path, "restored")
			execDatabase(t, path, strings.Replace(insertToken("'"+tokenID+"'"), "'hash'", "'other'", 1), change)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			before := contentsOf(t, path)
			_, _, err = Backup(t.Context(), path, path+".backup")
			if err == nil {
				t.Fatal("Expected an error")
			}
			_, statement, _ := strings.Cut(err.Error(), "and enter this at its prompt: ")

			// Without the end of a statement, the next line would belong to it
			prompt := exec.Command(program, "-init", os.DevNull, "-interactive", path)
			prompt.Stdin = strings.NewReader(statement + "\n.quit\n")
			if out, err := prompt.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v, %s", statement, err, out)
			}
			after := contentsOf(t, path)
			if _, _, err := Backup(t.Context(), path, path+".backup"); err != nil {
				t.Errorf("Expected %s to work at the prompt, got %v", statement, err)
			}

			for _, quote := range []string{"'", `"`} {
				writeTestFile(t, path, data)
				// It can fail
				_ = exec.Command("sh", "-c", program+" -init /dev/null "+`"$0" `+quote+statement+quote, path).Run()
				if got := contentsOf(t, path); !slices.Equal(got, before) && !slices.Equal(got, after) {
					t.Errorf("Expected %s in %s to remove the same or nothing, got %q", statement, quote, got)
				}
			}
		})
	}
}

func TestHarmless(t *testing.T) {
	for _, text := range []string{"a", "a_b1", "é"} {
		if !harmless(text) {
			t.Errorf("Expected %q to be harmless", text)
		}
	}
	// Quotes in a statement can end those around it, so characters of a shell and of
	// SQL matter too
	for _, c := range " -.$`\\!'\";&|<>()*?~#{}[]\n\x00\x1b\u202e\ufffd" {
		if text := "a" + string(c) + "b"; harmless(text) {
			t.Errorf("Expected %q not to be harmless", text)
		}
	}
	if harmless("") {
		t.Error("Expected an empty name not to be harmless")
	}
}

// Without hard links, files are renamed, but never over another one.
func TestRestore_NoHardLinks(t *testing.T) {
	saved := hardLink
	defer func() { hardLink = saved }()
	for _, code := range []syscall.Errno{syscall.EPERM, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		hardLink = func(from, to string) error { return &os.LinkError{Op: "link", Old: from, New: to, Err: code} }
		for _, c := range []restoreCase{restoreCases[4], restoreCases[6]} {
			t.Run(code.Error()+", "+c.name, func(t *testing.T) {
				rt := newRestoreTest(t, c)
				failStep(t, "replace")
				if _, err := rt.restore(t.Context(), RestoreOptions{}); !errors.Is(err, errStep) {
					t.Errorf("Expected the error of the step, got %v", err)
				}
				rt.wantUnchanged(c)

				onStep(t, "replace", func() { writeTestFile(t, rt.path, []byte("new")) })
				if _, err := rt.restore(t.Context(), RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "another process created") {
					t.Errorf("Expected an error, got %v", err)
				}
				if data, err := os.ReadFile(rt.path); err != nil || string(data) != "new" {
					t.Errorf("Expected the new file to stay, got %q, %v", data, err)
				}

				rt = newRestoreTest(t, c)
				failStep(t, "")
				result, err := rt.restore(t.Context(), RestoreOptions{})
				if err != nil {
					t.Fatal(err)
				}
				rt.wantNoTemporary()
				rt.wantKept(c, result)
				rt.wantRestored()
			})
		}
	}

	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	writeTestFile(t, from, []byte("from"))
	writeTestFile(t, to, []byte("to"))
	if err := renameNew(from, to); !errors.Is(err, os.ErrExist) {
		t.Errorf("Expected ErrExist, got %v", err)
	}
	wantFiles(t, dir, "from", "to")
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
	if result.CopyRefused == nil || !strings.Contains(result.CopyRefused.Error(), `its table "big"`) {
		t.Errorf("Expected the unknown table of the copy, got %v", result.CopyRefused)
	}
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
		"state.db.restore-\x1b[31m\u202e":          true,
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
		if err == nil || !strings.Contains(err.Error(), strconv.Quote(left)) || !strings.Contains(err.Error(), "arvm database restore") {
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

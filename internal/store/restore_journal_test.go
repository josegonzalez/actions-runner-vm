package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// leftover is a database whose last change was interrupted, with the file that has what
// SQLite needs. Its event is "previous", and "unfinished" without that file.
type leftover struct{ database, file []byte }

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// interrupted returns a database in the middle of a change, with its -journal file.
func interrupted(t *testing.T) leftover {
	t.Helper()
	live := filepath.Join(t.TempDir(), "live.db")
	newDatabase(t, live, "previous")
	conn, err := openConn(t.Context(), live, "mode=rw&_journal_mode=DELETE")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.close()
	for _, q := range []string{
		"INSERT INTO settings (key, value, updated_at) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 300) SELECT 'k' || i, hex(randomblob(300)), CURRENT_TIMESTAMP FROM n",
		"PRAGMA cache_size=1", "BEGIN", "UPDATE events SET event_type = 'unfinished'", "UPDATE settings SET value = 'y' || value",
	} {
		if _, err := conn.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	return leftover{readTestFile(t, live), readTestFile(t, live+"-journal")}
}

// inWAL returns a database whose event is only in the -wal file.
func inWAL(t *testing.T) leftover {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	crashed(t, path, "previous")
	return leftover{readTestFile(t, path), readTestFile(t, path+"-wal")}
}

var leftoversBy = map[string]func(*testing.T) leftover{"-journal": interrupted, "-wal": inWAL}

func overwritten(data []byte, from, to int) []byte {
	data = bytes.Clone(data)
	for i := from; i < min(to, len(data)); i++ {
		data[i] = 0xa5
	}
	return data
}

// variants returns states of a database, by name.
func variants(database []byte) map[string][]byte {
	return map[string][]byte{
		"healthy":            database,
		"text":               []byte("this is not a database at all"),
		"long text":          bytes.Repeat([]byte("this is not a database at all "), 1000),
		"tables overwritten": overwritten(database, 100, len(database)),
		"partly overwritten": overwritten(database, len(database)/2, len(database)/2+20000),
		"no header":          overwritten(database, 0, 100),
		"empty":              {},
		"cut in half":        database[:len(database)/2],
	}
}

// leftBy returns states of a file that SQLite left, by name. nil stands for no file.
func leftBy(file []byte) map[string][]byte {
	return map[string][]byte{
		"none":            nil,
		"empty":           {},
		"text":            []byte("rest of a file"),
		"long text":       bytes.Repeat([]byte("rest of a file "), 1000),
		"zeros":           make([]byte, 4096),
		"valid":           file,
		"damaged content": overwritten(file, 600, len(file)),
	}
}

// Whatever is left of a database and the file next to it is still there after a restore:
// its changes in a copy, or the files themselves without any change.
func TestRestore_Leftovers(t *testing.T) {
	for suffix, create := range leftoversBy {
		created := create(t)
		files := leftBy(created.file)
		if suffix == "-wal" {
			files["of another database"] = create(t).file
		}
		for database, data := range variants(created.database) {
			for file, left := range files {
				t.Run(fmt.Sprintf("%s, %s %s", database, suffix, file), func(t *testing.T) {
					rt := newRestoreTest(t, restoreCase{setup: func(t *testing.T, path string) {
						writeTestFile(t, path, data)
						if left != nil {
							writeTestFile(t, path+suffix, left)
						}
					}})
					result, err := rt.restore(t.Context(), RestoreOptions{})
					if err != nil {
						t.Fatal(err)
					}
					rt.wantNoTemporary()
					if result.Copy == "" {
						rt.wantKept(restoreCase{}, result)
					} else {
						events := ""
						if database != "empty" {
							events = eventsOf(t, result.Copy)
						}
						if file == "valid" && events != "previous" {
							t.Errorf("Expected the changes in the copy, got %q", events)
						}
						if database == "empty" && len(left) > 0 {
							t.Error("Expected the file next to an empty database to be kept")
						}
					}
					rt.wantRestored()
				})
			}
		}
	}
}

// journalCases are databases with a -journal file that SQLite has to look at first.
func journalCases(t *testing.T) []restoreCase {
	created := interrupted(t)
	write := func(database, journal []byte) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			writeTestFile(t, path, database)
			writeTestFile(t, path+"-journal", journal)
		}
	}
	return []restoreCase{
		{"unfinished change", write(created.database, created.file), true},
		{"unfinished change, damaged", write(variants(created.database)["tables overwritten"], created.file), false},
		{"damaged, with an invalid journal", write([]byte("no database"), []byte("no journal")), false},
	}
}

func TestRestore_CheckOfCopy(t *testing.T) {
	cases := journalCases(t)
	t.Run("private", func(t *testing.T) {
		rt := newRestoreTest(t, cases[0])
		if err := os.Chmod(rt.path, 0o644); err != nil {
			t.Fatal(err)
		}
		checked := 0
		onStep(t, "check undone change", func() {
			for _, name := range rt.temporary() {
				if strings.Contains(name, ".check-") {
					checked++
					wantMode(t, 0o600, filepath.Join(rt.dir, name))
				}
			}
		})
		if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
			t.Fatal(err)
		}
		if checked == 0 {
			t.Error("Expected a copy")
		}
	})
	t.Run("changed meanwhile", func(t *testing.T) {
		rt := newRestoreTest(t, cases[2])
		onStep(t, "copy to check -journal", func() { writeTestFile(t, rt.path, []byte("another change")) })
		if _, err := rt.restore(t.Context(), RestoreOptions{}); !errors.Is(err, ErrInUse) {
			t.Errorf("Expected ErrInUse, got %v", err)
		}
		rt.wantNoTemporary()
	})
	t.Run("replaced by a link", func(t *testing.T) {
		rt := newRestoreTest(t, cases[0])
		onStep(t, "copy to check -journal", func() {
			other := filepath.Join(t.TempDir(), "other")
			if err := errors.Join(os.Rename(rt.path+"-journal", other), os.Symlink(other, rt.path+"-journal")); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := rt.restore(t.Context(), RestoreOptions{}); !errors.Is(err, syscall.ELOOP) {
			t.Errorf("Expected not to follow a link, got %v", err)
		}
		rt.wantNoTemporary()
	})
	t.Run("message", func(t *testing.T) {
		for want, times := range map[string]int{"which is unchanged": 1, "although that worked with a copy": 2} {
			rt := newRestoreTest(t, cases[0])
			saved := step
			step = func(name string) error {
				if name == "undo change" {
					if times--; times == 0 {
						return errStep
					}
				}
				return nil
			}
			_, err := rt.restore(t.Context(), RestoreOptions{})
			step = saved
			if !errors.Is(err, errStep) || !strings.Contains(err.Error(), want) || want != "which is unchanged" && strings.Contains(err.Error(), "unchanged") {
				t.Errorf("Expected an error with %q, got %v", want, err)
			}
		}
	})
	t.Run("message after the change was undone", func(t *testing.T) {
		rt := newRestoreTest(t, cases[0])
		failStep(t, "copy")
		_, err := rt.restore(t.Context(), RestoreOptions{})
		if !errors.Is(err, errStep) || !strings.Contains(err.Error(), "only an unfinished change was undone") {
			t.Errorf("Expected an error that says so, got %v", err)
		}
		rt.wantUnchanged(cases[0])
	})
	t.Run("no space", func(t *testing.T) {
		rt := newRestoreTest(t, cases[1])
		failStep(t, "copy to check ")
		_, err := rt.restore(t.Context(), RestoreOptions{})
		if err == nil || !strings.Contains(err.Error(), "to "+rt.dir+" for a check") {
			t.Errorf("Expected the directory in the error, got %v", err)
		}
		rt.wantUnchanged(cases[1])
	})
}

// A backup changes nothing in the files of the database.
func TestBackup_Leftovers(t *testing.T) {
	for suffix, create := range leftoversBy {
		created := create(t)
		for database, data := range variants(created.database) {
			for file, left := range leftBy(created.file) {
				if left == nil {
					continue
				}
				path := filepath.Join(t.TempDir(), "state.db")
				writeTestFile(t, path, data)
				writeTestFile(t, path+suffix, left)
				_, _, err := Backup(t.Context(), path, filepath.Join(t.TempDir(), "backup"))
				now, readErr := os.ReadFile(path + suffix)
				if !bytes.Equal(readTestFile(t, path), data) || readErr != nil || !bytes.Equal(now, left) {
					t.Errorf("%s, %s %s: expected unchanged files after %v", database, suffix, file, err)
				}
				// SQLite cannot undo a change without writing to the database
				unfinished := suffix == "-journal" && database != "empty" && file != "empty" && file != "zeros"
				if err != nil && strings.Contains(err.Error(), "was interrupted") != unfinished || err == nil && unfinished {
					t.Errorf("%s, %s %s: unexpected error %v", database, suffix, file, err)
				}
				if err != nil && strings.Contains(err.Error(), "the user") {
					t.Errorf("Expected no advice about users, got %v", err)
				}
			}
		}
	}
}

// SQLite would wait for a named pipe forever.
func TestLeftovers_NoRegularFile(t *testing.T) {
	for _, suffix := range FileSuffixes[1:] {
		rt := newRestoreTest(t, restoreCase{setup: func(t *testing.T, path string) { newDatabase(t, path, "previous") }})
		if err := syscall.Mkfifo(rt.path+suffix, 0o600); err != nil {
			t.Fatal(err)
		}
		want := "state.db" + suffix + " is not a regular file"
		if _, err := rt.restore(t.Context(), RestoreOptions{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Expected %q from the restore, got %v", want, err)
		}
		if _, _, err := Backup(t.Context(), rt.path, filepath.Join(t.TempDir(), "backup")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Expected %q from the backup, got %v", want, err)
		}
	}
}

func TestLeftovers_EmptyDatabase(t *testing.T) {
	for _, suffix := range FileSuffixes[1:] {
		rt := newRestoreTest(t, restoreCase{setup: func(t *testing.T, path string) {
			writeTestFile(t, path, nil)
			writeTestFile(t, path+suffix, []byte("left"))
		}})
		if _, _, err := Backup(t.Context(), rt.path, filepath.Join(t.TempDir(), "backup")); err == nil || !strings.Contains(err.Error(), "is empty, but has") {
			t.Errorf("Expected an error about state.db%s, got %v", suffix, err)
		}
		result, err := rt.restore(t.Context(), RestoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Moved) != 2 || !strings.HasSuffix(result.Moved[1], suffix) || string(readTestFile(t, result.Moved[1])) != "left" {
			t.Errorf("Expected to keep state.db%s, got %+v", suffix, result)
		}
		rt.wantRestored()
	}
}

// A database that is not in WAL mode does not use these files, so SQLite leaves them.
func TestRestore_StrayFile(t *testing.T) {
	created := interrupted(t)
	for _, unfinished := range []bool{false, true} {
		rt := newRestoreTest(t, restoreCase{setup: func(t *testing.T, path string) {
			writeTestFile(t, path, created.database)
			writeTestFile(t, path+"-journal", created.file)
			if !unfinished {
				if err := recoverDatabase(t.Context(), path); err != nil {
					t.Fatal(err)
				}
			}
			writeTestFile(t, path+"-shm", []byte("stray"))
		}})
		_, err := rt.restore(t.Context(), RestoreOptions{})
		if !errors.Is(err, ErrInUse) || !strings.Contains(err.Error(), "If no process does, move this file to another directory") {
			t.Fatalf("Expected to be told what to do, got %v", err)
		}
		if strings.Contains(err.Error(), "was already undone") != unfinished {
			t.Errorf("Expected to be told about an undone change: %v, got %v", unfinished, err)
		}
		if err := os.Remove(rt.path + "-shm"); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.restore(t.Context(), RestoreOptions{}); err != nil {
			t.Error(err)
		}
		rt.wantRestored()
	}
}

func TestRestore_ConfirmUnfinished(t *testing.T) {
	cases := journalCases(t)
	rt := newRestoreTest(t, cases[0])
	_, err := rt.restore(t.Context(), RestoreOptions{Confirm: func(_ *Contents, changes Changes) (bool, error) {
		if !errors.Is(changes.Unreadable, ErrUnfinished) {
			t.Errorf("Expected an unfinished change, got %v", changes.Unreadable)
		}
		return false, nil
	}})
	if err != nil {
		t.Error(err)
	}
	rt.wantUnchanged(cases[0])
}

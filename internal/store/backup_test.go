package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var errStep = errors.New("step failed")

// failStep makes the first step with this name fail. An empty name fails none. It
// returns the names of all steps that ran.
func failStep(t *testing.T, name string) *[]string {
	t.Helper()
	var steps []string
	saved := step
	step = func(s string) error {
		steps = append(steps, s)
		if s == name {
			return errStep
		}
		return nil
	}
	t.Cleanup(func() { step = saved })
	return &steps
}

// onStep runs f before the step with this name.
func onStep(t *testing.T, name string, f func()) {
	t.Helper()
	saved := step
	step = func(s string) error {
		if s == name {
			f()
		}
		return nil
	}
	t.Cleanup(func() { step = saved })
}

// newDatabase creates a database with an event for each text.
func newDatabase(t *testing.T, path string, events ...string) {
	t.Helper()
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	addEvents(t, s, events...)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func addEvents(t *testing.T, s *Store, events ...string) {
	t.Helper()
	for _, e := range events {
		if err := s.AddEvent(e, "", "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
}

// execDatabase changes a database file without adding tables.
func execDatabase(t *testing.T, path string, queries ...string) {
	t.Helper()
	c, err := openConn(t.Context(), path, "mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	for _, q := range queries {
		if _, err := c.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// eventsOf returns the events of a database in a line, after checking it.
func eventsOf(t *testing.T, path string) string {
	t.Helper()
	if hasContent(path + "-journal") {
		// SQLite has to undo a change first, which must not change these files
		undone := filepath.Join(t.TempDir(), "undone.db")
		for _, suffix := range []string{"", "-journal"} {
			writeTestFile(t, undone+suffix, readTestFile(t, path+suffix))
		}
		execDatabase(t, undone, "DELETE FROM settings WHERE key = 'none'")
		path = undone
	}
	c, err := openConn(t.Context(), path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if err := c.checkIntegrity(t.Context()); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var events string
	if err := c.QueryRowContext(t.Context(), `SELECT COALESCE(group_concat(event_type, ' ' ORDER BY id), '') FROM events`).Scan(&events); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return events
}

// filesIn returns the names in a directory, without those that SQLite creates to
// read a database.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != "state.db-wal" && e.Name() != "state.db-shm" {
			names = append(names, e.Name())
		}
	}
	return names
}

func wantFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	if got := filesIn(t, dir); !slices.Equal(got, want) {
		t.Errorf("Expected the files %v, got %v", want, got)
	}
}

func TestBackup_WhileWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addEvents(t, s, "e")

	done, writes := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-done:
				writes <- nil
				return
			default:
			}
			// The size stays the same, so that the copies do not take longer and longer
			if _, err := s.db.Exec("UPDATE events SET data = hex(randomblob(20000))"); err != nil {
				writes <- err
				return
			}
		}
	}()
	for i := range 20 {
		target := filepath.Join(dir, fmt.Sprintf("backup%d", i))
		if _, _, err := Backup(t.Context(), path, target); err != nil {
			t.Errorf("Backup %d: %v", i, err)
			continue
		}
		eventsOf(t, target)
	}
	close(done)
	if err := <-writes; err != nil {
		t.Errorf("A write failed: %v", err)
	}
}

func TestBackup_KeepsSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	newDatabase(t, path, "a")
	execDatabase(t, path, "ALTER TABLE runner_logs DROP COLUMN skipped")
	if _, _, err := Backup(t.Context(), path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, path + ".bak"} {
		c, err := openConn(t.Context(), file, "mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		schema, err := c.schema(t.Context())
		if err != nil || schema["runner_logs"] == nil || slices.Contains(schema["runner_logs"].columns, column{name: "skipped"}) {
			t.Errorf("Expected the old columns in %s, got %v, %v", file, schema, err)
		}
		c.close()
	}
}

func TestOpenConn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a b%20?c#d.db")
	plain := filepath.Join(t.TempDir(), "state.db")
	newDatabase(t, plain, "a")
	if err := os.Rename(plain, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Backup(t.Context(), path, path+" ?x=1#.bak"); err != nil {
		t.Fatal(err)
	}
	if got := eventsOf(t, path+" ?x=1#.bak"); got != "a" {
		t.Errorf("Expected the event, got %q", got)
	}

	c, err := openConn(t.Context(), path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if _, err := c.ExecContext(t.Context(), "DELETE FROM events"); err == nil {
		t.Error("Expected a write to fail")
	}
}

func TestBackup_Mode(t *testing.T) {
	for _, umask := range []int{0o022, 0, 0o777} {
		dir := t.TempDir()
		path := filepath.Join(dir, "state.db")
		newDatabase(t, path)
		check := func(when, file string) {
			info, err := os.Stat(file)
			if err != nil || info.Mode().Perm()&^0o600 != 0 {
				t.Errorf("Umask %o, %s: expected at most mode 0600, got %v, %v", umask, when, info, err)
			}
		}
		target := filepath.Join(dir, "backup")
		onStep(t, "copy", func() {
			for _, name := range filesIn(t, dir) {
				if name != "state.db" {
					check("before the copy", filepath.Join(dir, name))
				}
			}
		})
		if _, err := os.Stat(path + "-shm"); err == nil {
			t.Fatal("Expected no other files yet")
		}
		c, err := openConn(t.Context(), path, "mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.runners(t.Context()); err != nil {
			t.Fatal(err)
		}
		old := syscall.Umask(umask)
		_, _, err = Backup(t.Context(), path, target)
		syscall.Umask(old)
		c.close()
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(target); err != nil || info.Mode() != 0o600 {
			t.Errorf("Umask %o: expected mode 0600, got %v, %v", umask, info, err)
		}
	}
}

func TestBackup_FailureLeavesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	newDatabase(t, path, "a")
	steps := failStep(t, "")
	if _, _, err := Backup(t.Context(), path, filepath.Join(t.TempDir(), "backup")); err != nil {
		t.Fatal(err)
	}
	if len(*steps) < 6 {
		t.Fatalf("Expected more steps than %v", *steps)
	}
	for _, name := range *steps {
		dir := t.TempDir()
		failStep(t, name)
		if _, _, err := Backup(t.Context(), path, filepath.Join(dir, "backup")); !errors.Is(err, errStep) {
			t.Errorf("%s: expected an error, got %v", name, err)
		}
		wantFiles(t, dir)

		ctx, cancel := context.WithCancel(t.Context())
		onStep(t, name, cancel)
		_, _, err := Backup(ctx, path, filepath.Join(dir, "backup"))
		if done := strings.Contains(name, "rename") || strings.Contains(name, "directory"); done != (err == nil) {
			t.Errorf("%s: unexpected result of canceling: %v", name, err)
		} else if !done {
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s: expected context.Canceled, got %v", name, err)
			}
			wantFiles(t, dir)
		}
	}
	if got := eventsOf(t, path); got != "a" {
		t.Errorf("Expected an unchanged database, got %q", got)
	}
}

// SQLite leaves the -journal file of a copy if the disk is full.
func TestTempFile_Leftovers(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		dir := t.TempDir()
		tmp, err := createTemp(filepath.Join(dir, "backup.tmp-*"))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, tmp.Name()+"-journal", []byte("x"))
		var want []string
		if renamed {
			want = []string{"backup"}
			if err := tmp.rename(filepath.Join(dir, "backup")); err != nil {
				t.Fatal(err)
			}
		}
		if err := tmp.discard(); err != nil {
			t.Error(err)
		}
		wantFiles(t, dir, want...)
	}
}

func TestTempFile_CloseFails(t *testing.T) {
	dir := t.TempDir()
	tmp, err := createTemp(filepath.Join(dir, "backup.tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tmp.discard(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Expected the error of closing the file, got %v", err)
	}
	wantFiles(t, dir)
}

func TestBackup_NoRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Backup(t.Context(), path, filepath.Join(t.TempDir(), "backup")); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("Expected an error, got %v", err)
	}
}

func TestResolvePath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a", "a/b", "links"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	newDatabase(t, filepath.Join(dir, "a/state.db"))
	for from, to := range map[string]string{
		"links/dir":   filepath.Join(dir, "a/b"),
		"links/file":  "dir/../state.db", // Not links/state.db
		"links/new":   "../a/new.db",
		"links/round": "round",
	} {
		if err := os.Symlink(to, filepath.Join(dir, from)); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{
		"a/state.db":            "a/state.db",
		"links/dir/../state.db": "a/state.db",
		"links//./file":         "a/state.db",
		"links/file?mode=ro":    "a/state.db",
		"links/new":             "a/new.db",
		"links/round":           "",
		"a/missing/state.db":    "",
		"a/state.db/x":          "",
	} {
		var visited []string
		got, err := DatabaseFile(dir+"/"+path, func(path string, _ os.FileInfo) error {
			visited = append(visited, path)
			return nil
		})
		if want == "" {
			if err == nil {
				t.Errorf("%s: expected an error, got %q", path, got)
			}
			continue
		}
		if err != nil || got != filepath.Join(dir, want) {
			t.Errorf("%s: expected %s, got %q, %v", path, want, got, err)
		}
		// Whoever can change the directory of a link decides where it leads
		if strings.HasPrefix(path, "links") && !slices.Contains(visited, filepath.Join(dir, "links")) || visited[0] != "/" {
			t.Errorf("%s: expected all directories, got %v", path, visited)
		}
	}
	wd := t.TempDir()
	t.Chdir(wd)
	if got, err := DatabaseFile("state.db", nil); err != nil || filepath.Base(got) != "state.db" || !filepath.IsAbs(got) {
		t.Errorf("Expected an absolute path, got %q, %v", got, err)
	}
}

func TestBackup_ExistingTarget(t *testing.T) {
	dir := t.TempDir()
	path, target := filepath.Join(dir, "state.db"), filepath.Join(dir, "backup")
	newDatabase(t, path)

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	for name, create := range map[string]func() error{
		"file":          func() error { return os.WriteFile(target, []byte("mine"), 0o644) },
		"empty file":    func() error { return os.WriteFile(target, nil, 0o644) },
		"dangling link": func() error { return os.Symlink(elsewhere, target) },
		"directory":     func() error { return os.Mkdir(target, 0o755) },
	} {
		if err := create(); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Lstat(target)
		_, _, err := Backup(t.Context(), path, target)
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("%s: expected an error, got %v", name, err)
		}
		after, err := os.Lstat(target)
		if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || after.Mode() != before.Mode() {
			t.Errorf("%s: expected it to be unchanged, got %v, %v", name, after, err)
		}
		if _, err := os.Lstat(elsewhere); err == nil {
			t.Error("Expected the link not to be followed")
		}
		wantFiles(t, dir, "backup", "state.db")
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	}

	// Nobody else gets the name during the copy
	onStep(t, "copy", func() {
		if _, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); !errors.Is(err, os.ErrExist) {
			t.Errorf("Expected the name to be taken, got %v", err)
		}
	})
	if _, _, err := Backup(t.Context(), path, target); err != nil {
		t.Fatal(err)
	}

	// A file that replaced the empty one stays
	other := filepath.Join(dir, "other")
	onStep(t, "copy", func() {
		if err := os.Remove(other); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(other, []byte("mine"), 0o600); err != nil {
			t.Error(err)
		}
	})
	if _, _, err := Backup(t.Context(), path, other); err == nil {
		t.Error("Expected an error")
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "mine" {
		t.Errorf("Expected the other file, got %q, %v", got, err)
	}
}

func TestBackup_ReplacedTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "state.db")
	newDatabase(t, path)
	onStep(t, "copy", func() {
		found, err := filepath.Glob(filepath.Join(dir, "backup.tmp-*"))
		if err != nil || len(found) != 1 {
			t.Fatalf("Expected a temporary file, got %v, %v", found, err)
		}
		if err := os.Remove(found[0]); err != nil {
			t.Fatal(err)
		}
	})
	if _, _, err := Backup(t.Context(), path, filepath.Join(dir, "backup")); err == nil {
		t.Error("Expected an error")
	}
	wantFiles(t, dir)
}

func TestBackup_ReservedNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	newDatabase(t, path)
	for _, name := range []string{"state.db-wal", "state.db-shm", "state.db-journal", "state.db.lock", "State.db-WAL", "STATE.DB.LOCK"} {
		if _, _, err := Backup(t.Context(), path, filepath.Join(dir, name)); err == nil {
			t.Errorf("Expected an error for %s", name)
		}
	}
	wantFiles(t, dir, "state.db")
	if _, _, err := Backup(t.Context(), path, filepath.Join(t.TempDir(), "state.db-wal")); err != nil {
		t.Errorf("Expected no error in another directory, got %v", err)
	}
}

func TestBackup_NotArvm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	for _, content := range []string{"", "This is a text file and no database"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Backup(t.Context(), path, filepath.Join(dir, "backup")); err == nil {
			t.Errorf("Expected an error for %q", content)
		}
		wantFiles(t, dir, "state.db")
	}
}

func TestContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	get := func() *Contents {
		t.Helper()
		c, err := openConn(t.Context(), path, "mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer c.close()
		contents, err := c.contents(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return contents
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}

	if c := get(); !c.Newest.IsZero() || c.Runners+c.Jobs+c.Tokens != 0 {
		t.Errorf("Expected an empty database, got %+v", c)
	}

	if c := get(); c.Paused || c.DisabledPools != nil || c.EnabledPools != nil {
		t.Errorf("Expected neither a pause nor disabled pools, got %+v", c)
	}
	if err := s.SetSetting(SettingPausedSince, "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	for name, enabled := range map[string]bool{"b": false, "a": false, "c": true} {
		if err := s.UpsertPoolState(&PoolState{Name: name, Enabled: enabled}); err != nil {
			t.Fatal(err)
		}
	}
	if c := get(); !c.Paused || !slices.Equal(c.DisabledPools, []string{"a", "b"}) {
		t.Errorf("Expected a pause and the pools a and b, got %+v", c)
	}
	if err := errors.Join(s.DeleteSetting(SettingPausedSince), s.DeletePoolState("a"), s.DeletePoolState("a")); err != nil {
		t.Fatal(err)
	}
	if c := get(); c.Paused || !slices.Equal(c.DisabledPools, []string{"b"}) || !slices.Equal(c.EnabledPools, []string{"c"}) {
		t.Errorf("Expected only pool b, got %+v", c)
	}
	// Older versions do not have these
	exec("DROP TABLE settings")
	exec("DROP TABLE pools")
	if c := get(); c.Paused || c.DisabledPools != nil || c.EnabledPools != nil {
		t.Errorf("Expected neither a pause nor disabled pools, got %+v", c)
	}

	// The text of the older time is greater
	exec(`INSERT INTO events (event_type, timestamp) VALUES ('a', '2026-01-01 23:00:00')`)
	exec(`INSERT INTO events (event_type, timestamp) VALUES ('b', '2026-01-01 20:30:00.000-05:00')`)
	if want := time.Date(2026, 1, 2, 1, 30, 0, 0, time.UTC); !get().Newest.Equal(want) {
		t.Errorf("Expected %v, got %v", want, get().Newest)
	}
	exec(`INSERT INTO jobs (github_job_id, pool_id, queued_at, completed_at) VALUES (1, 'p', '2026-01-01 00:00:00', '2026-01-03 00:00:00')`)
	if want := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC); !get().Newest.Equal(want) {
		t.Errorf("Expected %v, got %v", want, get().Newest)
	}

	for _, lifetime := range []time.Duration{0, time.Hour, time.Hour, time.Hour} {
		if _, _, err := s.CreateToken("t", []string{ScopeRead}, lifetime); err != nil {
			t.Fatal(err)
		}
	}
	tokens, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(tokens[1].ID); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE api_tokens SET expires_at = ? WHERE id = ?`, time.Now().Add(-time.Second), tokens[2].ID)
	if c := get(); c.Tokens != 4 || c.ValidTokens != 2 {
		t.Errorf("Expected 2 of 4 tokens to be valid, got %+v", c)
	}
}

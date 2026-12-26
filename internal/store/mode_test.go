package store

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// setUmask sets the umask until the end of the test.
func setUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

// wantMode checks the mode of files.
func wantMode(t *testing.T, want fs.FileMode, paths ...string) {
	t.Helper()
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Error(err)
		} else if got := info.Mode().Perm(); got != want {
			t.Errorf("Expected mode %o for %s, got %o", want, filepath.Base(path), got)
		}
	}
}

// openers are the functions that open a database for the server and for commands.
var openers = map[string]func(path string) (*Store, error){
	"server":  func(path string) (*Store, error) { return NewLocked(path, quiet) },
	"command": NewUnlocked,
}

func TestPrivate_New(t *testing.T) {
	for name, open := range openers {
		for _, mask := range []int{0, 0o022, 0o277} {
			t.Run(name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "state.db")
				setUmask(t, mask)
				s, err := open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
				if err := s.SetSetting("a", "b"); err != nil {
					t.Fatal(err)
				}
				wantMode(t, 0o600, path, path+"-wal", path+"-shm")
			})
		}
	}
}

func TestPrivate_Existing(t *testing.T) {
	for name, open := range openers {
		for _, tt := range []struct{ before, after fs.FileMode }{
			{0o644, 0o640}, {0o664, 0o660}, {0o666, 0o660}, {0o640, 0o640}, {0o600, 0o600},
		} {
			t.Run(name+" "+tt.before.String(), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "state.db")
				crashed(t, path, "kept") // With a -wal file
				writeTestFile(t, path+"-shm", nil)
				files := []string{path, path + "-wal", path + "-shm"}
				for _, file := range files {
					if err := os.Chmod(file, tt.before); err != nil {
						t.Fatal(err)
					}
				}
				s, err := open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
				wantMode(t, tt.after, files...)
				if got := eventsOf(t, path); got != "kept" {
					t.Errorf("Expected the event from before, got %q", got)
				}
			})
		}
	}
}

// New is also for programs that must not change anything, such as arvm doctor.
func TestPrivate_NotByNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	newSQLite(t, path)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	wantMode(t, 0o644, path)
}

func TestMakePrivate_OtherFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	other := filepath.Join(dir, "other")
	put := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(link func(a, b string) error, name string) {
		t.Helper()
		if err := link(other, name); err != nil {
			t.Fatal(err)
		}
	}
	put(other, "text of another program")

	link(os.Symlink, path)
	makePrivate(path)
	wantMode(t, 0o644, other)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	put(path, sqliteHeader)
	linked := filepath.Join(dir, "linked") // With one name, unlike other
	put(linked, "text")
	if err := os.Symlink(linked, path+"-wal"); err != nil {
		t.Fatal(err)
	}
	link(os.Link, path+"-shm")
	if err := syscall.Mkfifo(path+"-journal", 0o600); err != nil {
		t.Fatal(err)
	}
	makePrivate(path) // Must not wait for a writer of the pipe
	wantMode(t, 0o640, path)
	wantMode(t, 0o644, other, linked)
}

func TestMakePrivate_LinkToDatabase(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	link := filepath.Join(dir, "state.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	setUmask(t, 0)
	makePrivate(link)
	wantMode(t, 0o600, target)
	if err := os.Chmod(target, 0o664); err != nil {
		t.Fatal(err)
	}
	makePrivate(link)
	wantMode(t, 0o660, target)
}

func TestMakePrivate_Options(t *testing.T) {
	for options, created := range map[string]bool{
		"": true, "?cache=shared": true, "?mode=rwc": true, "?mode=rw": false, "?mode=ro": false, "?mode=memory": false,
	} {
		path := filepath.Join(t.TempDir(), "state.db")
		makePrivate("file:" + path + options)
		if _, err := os.Stat(path); (err == nil) != created {
			t.Errorf("Expected created=%t for %q, got %v", created, options, err)
		}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	makePrivate(":memory:")
	makePrivate(filepath.Join(dir, "missing", "state.db"))
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("Expected no files, got %v, %v", entries, err)
	}
}

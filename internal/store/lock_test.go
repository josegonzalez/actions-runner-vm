package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

var quiet = logging.New("fatal")

// checkLocked checks if the database at path is locked.
func checkLocked(t *testing.T, path string, want bool) {
	t.Helper()
	l, err := Lock(path, quiet)
	if errors.Is(err, ErrLocked) {
		if !want {
			t.Errorf("Expected %s not to be locked", path)
		}
		return
	}
	if err != nil {
		t.Fatalf("Unexpected error for %s: %v", path, err)
	}
	if want {
		t.Errorf("Expected %s to be locked", path)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	l, err := Lock(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	checkLocked(t, path, true)
	checkLocked(t, filepath.Join(filepath.Dir(path), "other.db"), false)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected no database to be created, got %v", err)
	}
	for range 2 {
		if err := l.Release(); err != nil {
			t.Error(err)
		}
	}
	checkLocked(t, path, false)
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Errorf("Expected the lock file to stay, got %v", err)
	}
}

func TestLock_MissingDirectory(t *testing.T) {
	_, err := Lock(filepath.Join(t.TempDir(), "missing", "state.db"), quiet)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected an error about the directory, got %v", err)
	}
}

// Every path must lock the file that SQLite opens for it.
func TestLock_SameDatabase(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	for _, dir := range []string{"data", "links/deep"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"dir":               "data",
		"absolute.db":       filepath.Join(root, "data", "state.db"),
		"links/relative.db": "../data/state.db",
		"links/chain.db":    "relative.db",
		// ".." is relative to where the link to a directory leads
		"deep":               "links/deep",
		"links/deep/link.db": "../../data/state.db",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	database := filepath.Join(root, "data", "state.db")
	paths := []string{
		"data/state.db", "./data/../data/state.db", "dir/state.db", "absolute.db", "links/relative.db",
		"links/chain.db", "deep/link.db", "data/state.db?x=1", "file:data/state.db", "file:" + database,
		"file://" + database, "file:data/st%61te.db?x=1",
	}

	// Links lead to a missing database first
	for _, exists := range []bool{false, true} {
		t.Run(fmt.Sprintf("exists=%t", exists), func(t *testing.T) {
			for _, path := range paths {
				if !exists {
					if err := os.Remove(database); err != nil && !errors.Is(err, fs.ErrNotExist) {
						t.Fatal(err)
					}
				}
				l, err := Lock(database, quiet)
				if err != nil {
					t.Fatal(err)
				}
				checkLocked(t, path, true)
				if err := l.Release(); err != nil {
					t.Fatal(err)
				}

				s, err := NewLocked(path, quiet)
				if err != nil {
					t.Fatalf("Unexpected error for %s: %v", path, err)
				}
				if _, err := os.Stat(database); err != nil {
					t.Errorf("Expected SQLite to open the database for %s, got %v", path, err)
				}
				checkLocked(t, database, true)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if err := os.Symlink("loop.db", "loop.db"); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock("loop.db", quiet); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("Expected an error about the links, got %v", err)
	}
}

func TestLock_Errors(t *testing.T) {
	defer func() { flock = syscall.Flock }()
	for _, tc := range []struct {
		err         error
		unsupported bool
	}{
		{syscall.ENOTSUP, true},
		{syscall.EOPNOTSUPP, true},
		{syscall.ENOLCK, true},
		{syscall.ENOSYS, true},
		{syscall.EBADF, true},
		{syscall.EIO, false},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			interrupted := false
			flock = func(int, int) error {
				if !interrupted {
					interrupted = true
					return syscall.EINTR
				}
				return tc.err
			}
			var out bytes.Buffer
			l, err := Lock(filepath.Join(t.TempDir(), "state.db"), logging.NewWithOutput("warn", &out))
			if warned := strings.Contains(out.String(), "does not support locks"); warned != tc.unsupported {
				t.Errorf("Expected warning=%t, got %q", tc.unsupported, out.String())
			}
			if !tc.unsupported {
				if !errors.Is(err, tc.err) {
					t.Errorf("Expected %v, got %v", tc.err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if err := l.Release(); err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
		})
	}
}

func TestLock_FileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	umask := syscall.Umask(0o077)
	l, err := Lock(path, quiet)
	syscall.Umask(umask)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path + ".lock")
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("Expected mode 0644, got %v and %v", fi, err)
	}

	if err := os.Chmod(path+".lock", 0o444); err != nil {
		t.Fatal(err)
	}
	checkLocked(t, path, false)

	if os.Getuid() == 0 {
		t.Skip("root can read every file")
	}
	if err := os.Chmod(path+".lock", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path, quiet); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Expected a permission error, got %v", err)
	}
}

func TestLock_DoesNotFollowLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Symlink(target, path+".lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path, quiet); err == nil {
		t.Error("Expected an error")
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected no file to be created, got %v", err)
	}
}

// Only a user who can write to the directory can put something else there.
func TestLock_NotARegularFile(t *testing.T) {
	for name, create := range map[string]func(path string) error{
		"named pipe": func(path string) error { return syscall.Mkfifo(path, 0o644) },
		"directory":  func(path string) error { return os.Mkdir(path, 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			if err := create(path + ".lock"); err != nil {
				t.Fatal(err)
			}
			_, err := Lock(path, quiet)
			if err == nil || !strings.Contains(err.Error(), "state.db.lock is not a regular file") {
				t.Errorf("Expected an error about the lock file, got %v", err)
			}
		})
	}
}

func TestLock_InMemory(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{":memory:", ":memory:?x=1", "file::memory:", "file::memory:?cache=shared"} {
		for range 2 {
			l, err := Lock(path, quiet)
			if err != nil {
				t.Fatalf("Unexpected error for %s: %v", path, err)
			}
			defer l.Release()
		}
	}
	if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
		t.Errorf("Expected no files, got %v and %v", files, err)
	}
}

func TestLock_MessageWithoutOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	l, err := Lock(path+"?x=1", quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	_, err = Lock("file:"+path+"?x=1", quiet)
	if want := "another arvm server is already using file:" + path; err == nil || err.Error() != want {
		t.Errorf("Expected %q, got %v", want, err)
	}
}

func TestNewLocked_ClosesDatabaseFirst(t *testing.T) {
	defer func() { flock = syscall.Flock }()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := NewLocked(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	unlocked := false
	flock = func(fd, how int) error {
		if how == syscall.LOCK_UN {
			unlocked = true
			if err := s.db.Ping(); err == nil {
				t.Error("Expected the database to be closed before the lock is released")
			}
		}
		return syscall.Flock(fd, how)
	}
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if !unlocked {
		t.Error("Expected the lock to be released")
	}
}

func TestNewLocked_ReleasesLockOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocked(path, quiet); err == nil || errors.Is(err, ErrLocked) {
		t.Fatalf("Expected an error about the database, got %v", err)
	}
	checkLocked(t, path, false)
}

// lockHelperEnv has the database that TestLockHelper locks.
const lockHelperEnv = "ARVM_TEST_LOCK_DATABASE"

// TestLockHelper is no test. It is the process that TestLock_ProcessKilled
// kills: it locks a database, starts a child process and prints its ID.
func TestLockHelper(t *testing.T) {
	path := os.Getenv(lockHelperEnv)
	if path == "" {
		t.Skip("only used by TestLock_ProcessKilled")
	}
	l, err := Lock(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("child %d\n", child.Process.Pid)
	// Go ends a process that can only wait forever, and closes files that
	// nothing refers to
	time.Sleep(time.Minute)
	runtime.KeepAlive(l)
}

// A killed process cannot unlock the file, so this shows that its children do
// not inherit the lock.
func TestLock_ProcessKilled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	helper := exec.Command(os.Args[0], "-test.run=^TestLockHelper$")
	helper.Env = append(os.Environ(), lockHelperEnv+"="+path)
	out, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	child := 0
	for lines := bufio.NewScanner(out); child == 0 && lines.Scan(); {
		if pid, ok := strings.CutPrefix(lines.Text(), "child "); ok {
			child, _ = strconv.Atoi(pid)
		}
	}
	if child != 0 {
		defer func() { _ = syscall.Kill(child, syscall.SIGKILL) }()
		checkLocked(t, path, true)
	}
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait() // Fails, since it was killed
	if child == 0 {
		t.Fatal("Expected the helper to start a child process")
	}

	if err := syscall.Kill(child, 0); err != nil {
		t.Fatalf("Expected the child to run, got %v", err)
	}
	checkLocked(t, path, false)
}

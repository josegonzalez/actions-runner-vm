package store

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// ErrLocked means that another process has the lock of a database.
var ErrLocked = errors.New("another arvm server is already using")

// lockUnsupported are the errors of file systems that do not support locks.
// Network file systems return EBADF for a file that is only open for reading.
var lockUnsupported = []error{
	syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOLCK, syscall.ENOSYS, syscall.EBADF,
}

// maxLinks is how many symbolic links in a row lead to a database at most.
const maxLinks = 40

// flock can be replaced in tests.
var flock = syscall.Flock

// FileLock is the lock that a server has on its database.
type FileLock struct {
	// file is nil if the lock was released, or if there is none: for a database
	// in memory, or if the file system does not support locks
	file *os.File
}

// Lock locks the database at path for one server, without opening it. Commands
// that may run next to a server do not need it. It returns ErrLocked if another
// process has the lock. If the file system does not support locks, it only logs
// a warning.
//
// The lock is on a file of its own, since locks on the database itself can
// affect those of SQLite. The system releases it when the process ends, and
// child processes do not inherit it. The file is never deleted: another process
// could lock the deleted file while a third one locks a new one.
func Lock(path string, log *logging.Logger) (*FileLock, error) {
	file, err := databaseFile(path)
	// Messages do not need the options
	path, _, _ = strings.Cut(path, "?")
	if err != nil {
		return nil, fmt.Errorf("failed to lock %s: %w", path, err)
	}
	if file == "" {
		return &FileLock{}, nil
	}
	f, err := openLockFile(file + ".lock")
	if err != nil {
		return nil, fmt.Errorf("failed to lock %s: %w", path, err)
	}

	for {
		err = flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != syscall.EINTR {
			break
		}
	}
	if err == nil {
		return &FileLock{file: f}, nil
	}
	_ = f.Close()
	if err == syscall.EWOULDBLOCK {
		return nil, fmt.Errorf("%w %s", ErrLocked, path)
	}
	if slices.Contains(lockUnsupported, err) {
		log.Warn().Err(err).Str("file", f.Name()).Msg("The file system does not support locks, so make sure that no other arvm server uses this database")
		return &FileLock{}, nil
	}
	return nil, fmt.Errorf("failed to lock %s: %w", f.Name(), err)
}

// Release releases the lock. It can be called more than once.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	// Closing the file is not enough while a child process is being started,
	// which has a copy of it until it runs its program
	return errors.Join(flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
}

// NewLocked locks the database at path, makes its files private, and then opens it like
// New. Closing the store releases the lock.
func NewLocked(path string, log *logging.Logger) (*Store, error) {
	lock, err := Lock(path, log)
	if err != nil {
		return nil, err
	}
	if err := CheckInterruptedRestore(path); err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	s, err := openPrivate(path)
	if err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	s.lock = lock
	// Only the server does this. Commands also open its database while it runs
	if err := s.markJobsWithoutRunner(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if err := s.startJobHistory(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

// NewUnlocked makes the files of the database at path private and then opens it like New,
// for a command that may run next to a server. Like NewLocked, it does not create a
// database if a restore may not have finished.
func NewUnlocked(path string) (*Store, error) {
	if err := CheckInterruptedRestore(path); err != nil {
		return nil, err
	}
	return openPrivate(path)
}

// openLockFile opens a lock file for reading, which is enough to lock it. That
// way, a file that another user created can be locked too. It creates a missing
// file with mode 0644, whatever the umask.
func openLockFile(path string) (*os.File, error) {
	for {
		// The directory can belong to a user with fewer permissions, who must not
		// be able to make arvm create or change a file elsewhere, or wait for
		// someone to write to a named pipe
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err == nil {
			return regularFile(f)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		f, err = os.OpenFile(path, os.O_RDONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			// Another process created it meanwhile
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := f.Chmod(0o644); err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}
}

// regularFile returns f, or closes it and returns an error if it is not a
// regular file.
func regularFile(f *os.File) (*os.File, error) {
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", f.Name())
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// databaseFile returns the file that SQLite opens for a database path, so that
// all paths to it lead to the same lock. The file does not need to exist. It
// returns no file for a database in memory.
func databaseFile(path string) (string, error) {
	path, err := FilePath(path)
	if err != nil || path == "" {
		return "", err
	}

	// Links in the directory lead to the same lock file anyway
	for range maxLinks {
		target, err := os.Readlink(path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			// A missing file, or one that is not a link
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			// filepath.Join would remove ".." without following links
			dir, _ := filepath.Split(path)
			target = dir + target
		}
		path = target
	}
	return "", &fs.PathError{Op: "readlink", Path: path, Err: syscall.ELOOP}
}

// FilePath returns the path of the file in a database path, which can be a
// link. It is empty for a database in memory.
func FilePath(path string) (string, error) {
	// The driver takes what follows a question mark as options
	if i := strings.IndexByte(path, '?'); i > 0 {
		path = path[:i]
	}
	if path == ":memory:" || path == "file::memory:" {
		return "", nil
	}
	if !strings.HasPrefix(path, "file:") {
		return path, nil
	}
	u, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	if u.Opaque != "" {
		return url.PathUnescape(u.Opaque)
	}
	return u.Path, nil
}

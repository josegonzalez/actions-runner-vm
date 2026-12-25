package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	sqlitelib "modernc.org/sqlite/lib"
)

// ErrInUse means that another process uses a database that is to be replaced.
var ErrInUse = errors.New("another process uses the database, so stop it and try again")

// swapTimeout is how many milliseconds a restore waits for other processes.
var swapTimeout = 5000

// RestoreOptions configures Restore.
type RestoreOptions struct {
	// Staged is as for Backup.
	Staged bool
	// Own changes the owner of a new file, if it is set.
	Own func(f *os.File) error
	// Confirm decides whether to go on, after the backup was checked and before
	// anything is changed.
	Confirm func(backup *Contents, lost LostRunners) (bool, error)
}

// LostRunners are runners that arvm does not know after a restore.
type LostRunners struct {
	Runners []*Runner // Only with ID, name, backend, instance and state
	// Unreadable is set if there is a database that could not be read.
	Unreadable error
}

// RestoreResult says what Restore has changed, also if it returns an error.
type RestoreResult struct {
	// Restored is set once the backup is in place.
	Restored bool
	// Copy is the copy of the previous database, if there is one.
	Copy string
	// Moved are the new names of the files of a damaged or lost database.
	Moved []string
}

// Held reports whether the lock is really held, and not just missing because the
// file system does not support it.
func (l *FileLock) Held() bool { return l != nil && l.file != nil }

// Restore replaces the database file at path, which DatabaseFile returned, by a
// backup. The caller must hold the lock of the database. If a step fails, the
// database that was there is still in place, with all of its changes.
func Restore(ctx context.Context, path string, lock *FileLock, backup string, opts RestoreOptions) (result RestoreResult, err error) {
	if !lock.Held() {
		return result, errors.New("the database is not locked")
	}
	r := restore{ctx: ctx, path: path, opts: opts, result: &result}
	r.current, err = os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		r.current, err = nil, nil
	}
	if err != nil {
		return result, err
	}
	if r.current != nil && !r.current.Mode().IsRegular() {
		return result, fmt.Errorf("%s is not a regular file", path)
	}

	// The copy is checked instead of the backup, which could change until then
	if r.next, err = r.copyBackup(backup); err != nil {
		return result, err
	}
	defer func() { err = withCleanup(err, r.next.discard()) }()
	contents, err := checkBackup(ctx, r.next.Name())
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, fmt.Errorf("%s is %w: %w", backup, ErrNotBackup, err)
	}

	if ok, err := opts.Confirm(contents, r.lostRunners(contents)); err != nil || !ok {
		return result, err
	}
	return result, r.replace()
}

// restore is a restore whose backup was confirmed.
type restore struct {
	ctx     context.Context
	path    string
	opts    RestoreOptions
	current fs.FileInfo // nil if there is no database
	next    *tempFile   // The copy of the backup
	result  *RestoreResult
}

// copyBackup copies a backup next to the database.
func (r *restore) copyBackup(backup string) (*tempFile, error) {
	// O_NONBLOCK keeps it from waiting for someone to write to a named pipe
	f, err := os.OpenFile(backup, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if f, err = regularFile(f); err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("%s is %w: it is empty, as after a backup that was killed", backup, ErrNotBackup)
	}
	if r.current != nil && os.SameFile(info, r.current) {
		return nil, fmt.Errorf("%s is the database itself", backup)
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		if extra, err := os.Stat(backup + suffix); err == nil && extra.Size() > 0 {
			return nil, fmt.Errorf("%s is %w: %s has changes that are not in it. Make a complete copy with arvm database backup",
				backup, ErrNotBackup, backup+suffix)
		}
	}

	tmp, err := createTemp(r.path + ".restore-*")
	if err != nil {
		return nil, err
	}
	err = do("copy backup", func() error { return tmp.fill(r.ctx, f.Name()) })
	if err == nil {
		err = do("sync backup", tmp.Sync)
	}
	if err != nil {
		return nil, withCleanup(err, tmp.discard())
	}
	return tmp, nil
}

// checkBackup checks the copy of a backup, and returns what is in it.
func checkBackup(ctx context.Context, file string) (contents *Contents, err error) {
	err = do("check backup", func() error {
		return checkCopy(ctx, file, func(c *conn) error {
			if err := c.requireTables(ctx); err != nil {
				return err
			}
			if err := c.requireKnownSchema(ctx); err != nil {
				return err
			}
			contents, err = c.contents(ctx)
			return err
		})
	})
	return contents, err
}

// lostRunners returns the runners of the current database that are not in the
// backup, except failed ones whose instance is gone.
func (r *restore) lostRunners(backup *Contents) (lost LostRunners) {
	if r.current == nil {
		return lost
	}
	var runners []*Runner
	c, err := openConn(r.ctx, r.path, "mode=ro&_busy_timeout=5000")
	if err == nil {
		defer c.close()
		runners, err = c.runners(r.ctx)
	}
	if err != nil {
		lost.Unreadable = err
		return lost
	}
	for _, runner := range runners {
		if !backup.runnerIDs[runner.ID] && (runner.State != "failed" || runner.InstanceID.String != "") {
			lost.Runners = append(lost.Runners, runner)
		}
	}
	return lost
}

// replace keeps the current database, and puts the backup in its place.
func (r *restore) replace() error {
	name, err := r.freeName()
	if err != nil {
		return err
	}
	if r.current == nil {
		return r.replaceMoved(name)
	}

	old, err := openConn(r.ctx, r.path, "mode=ro&_busy_timeout=5000")
	if err != nil {
		// It does not read the file yet, so this does not show damage
		return keepError(err)
	}
	defer old.close()
	version, err := r.keep(old, name)
	if primaryCode(err) == sqlitelib.SQLITE_READONLY {
		// SQLite must undo an unfinished change first, as at the next start
		if err := r.recover(); err != nil {
			return keepError(err)
		}
		version, err = r.keep(old, name)
	}
	if err != nil && r.ctx.Err() == nil && isDamage(err) {
		old.close()
		return r.replaceMoved(name)
	}
	if err != nil {
		return keepError(err)
	}
	r.result.Copy = name
	return r.replaceHealthy(old, version)
}

func keepError(err error) error {
	return fmt.Errorf("failed to copy the current database, which is unchanged: %w", err)
}

// freeName returns a new name for the current database that is not in use.
func (r *restore) freeName() (string, error) {
	base := r.path + ".before-restore-" + time.Now().UTC().Format("20060102T150405Z")
	name := base
	for i := 2; ; i++ {
		used := false
		for _, suffix := range FileSuffixes {
			if _, err := os.Lstat(name + suffix); err == nil {
				used = true
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
		if !used {
			return name, nil
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
}

// keep copies the current database to a new file. It returns the version that is
// in the copy, or an earlier one.
func (r *restore) keep(old *conn, name string) (int64, error) {
	version, err := old.version(r.ctx)
	if err != nil {
		return 0, err
	}
	_, err = old.copyTo(r.ctx, name, r.opts.Staged, r.opts.Own, nil)
	return version, err
}

// recover lets SQLite undo a change that was not finished when a process ended.
func (r *restore) recover() error {
	c, err := openConn(r.ctx, r.path, "mode=rw&_busy_timeout=5000")
	if err != nil {
		return err
	}
	defer c.close()
	var n int
	return c.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&n)
}

// prepareNext gives the copy of the backup its owner and mode, so that only the
// rename is left.
func (r *restore) prepareNext() error {
	return do("prepare", func() error {
		if r.opts.Own != nil {
			if err := r.opts.Own(r.next.File); err != nil {
				return err
			}
		}
		if r.current != nil {
			if err := r.next.Chmod(r.current.Mode().Perm()); err != nil {
				return err
			}
		}
		return r.next.Sync()
	})
}

// putInPlace gives the copy of the backup the name of the database.
func (r *restore) putInPlace() error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := do("replace", func() error { return r.next.rename(r.path) }); err != nil {
		return fmt.Errorf("failed to replace the database: %w", err)
	}
	r.result.Restored = true
	return nil
}

// syncReplaced makes the rename permanent.
func (r *restore) syncReplaced() error {
	if err := do("sync directory", func() error { return syncDir(filepath.Dir(r.path)) }); err != nil {
		return fmt.Errorf("the backup is restored, but a power failure could still undo that: %w", err)
	}
	return nil
}

// replaceHealthy replaces a database that was copied. old is the connection that
// made the copy of a version.
//
// The -wal file belongs to the database that it is next to. SQLite would apply a
// leftover one to the restored database, and removing it loses changes. So all of
// its changes are written to the current database first, SQLite removes it, and
// nobody can create another one until the backup is in place.
func (r *restore) replaceHealthy(old *conn, version int64) error {
	if err := r.prepareNext(); err != nil {
		return err
	}
	c, err := openConn(r.ctx, r.path, fmt.Sprintf("mode=rw&_busy_timeout=%d", swapTimeout))
	if err != nil {
		return err
	}
	// This also releases the lock, once the database has been replaced
	defer c.close()

	// Something like arvm token create can still change the database. Such a
	// change would be missing in the copy
	changed := errors.New("another process changed the database during the restore, so try again")
	latest, err := c.version(r.ctx)
	if err != nil {
		return err
	}
	if now, err := old.version(r.ctx); err != nil {
		return err
	} else if now != version {
		return changed
	}
	old.close()

	// From here on, other processes cannot use the database. The version must be
	// checked before this connection changes something itself, which hides changes
	// of others
	err = do("exclude others", func() error {
		_, err := c.ExecContext(r.ctx, "PRAGMA locking_mode=EXCLUSIVE; BEGIN IMMEDIATE; COMMIT")
		return err
	})
	if err != nil {
		return inUse(err)
	}
	if now, err := c.version(r.ctx); err != nil {
		return err
	} else if now != latest {
		return changed
	}
	if err := do("checkpoint", func() error { return checkpoint(r.ctx, c) }); err != nil {
		return inUse(err)
	}
	var mode string
	err = do("leave wal mode", func() error {
		return c.QueryRowContext(r.ctx, "PRAGMA journal_mode=DELETE").Scan(&mode)
	})
	if err != nil {
		return inUse(err)
	}
	// The exclusive mode left an empty -journal file. SQLite removes it in the
	// normal mode, when persist mode ends
	err = do("remove journal", func() error {
		_, err := c.ExecContext(r.ctx, "PRAGMA locking_mode=NORMAL; PRAGMA journal_mode=PERSIST; PRAGMA journal_mode=DELETE")
		return err
	})
	if err != nil {
		return inUse(err)
	}
	err = do("lock", func() error {
		_, err := c.ExecContext(r.ctx, "BEGIN EXCLUSIVE")
		return err
	})
	if err != nil {
		return inUse(err)
	}
	// SQLite kept its lock in between, which this makes sure of
	if err := c.QueryRowContext(r.ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return ErrInUse
	}
	if now, err := c.version(r.ctx); err != nil {
		return err
	} else if now != latest {
		return changed
	}
	for _, suffix := range FileSuffixes[1:] {
		if _, err := os.Lstat(r.path + suffix); err == nil {
			return fmt.Errorf("%s still exists: %w", r.path+suffix, ErrInUse)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	if err := r.putInPlace(); err != nil {
		return err
	}
	return r.syncReplaced()
}

// checkpoint writes all changes of the -wal file to the database.
func checkpoint(ctx context.Context, c *conn) error {
	// SQLite reports an incomplete checkpoint in the result, and not as an error
	var busy, pages, written int
	if err := c.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &pages, &written); err != nil {
		return err
	}
	if busy != 0 {
		return ErrInUse
	}
	return nil
}

// inUse replaces SQLite's error that something is locked.
func inUse(err error) error {
	if code := primaryCode(err); code == sqlitelib.SQLITE_BUSY || code == sqlitelib.SQLITE_LOCKED {
		return ErrInUse
	}
	return err
}

// replaceMoved replaces a database that is damaged or lost. Its files get another
// name, since SQLite could apply what is left of them to the restored database.
func (r *restore) replaceMoved(name string) (err error) {
	if err := r.prepareNext(); err != nil {
		return err
	}
	var moved []string // Suffixes
	defer func() {
		if r.result.Restored {
			return
		}
		for i := len(moved) - 1; i >= 0; i-- {
			from, to := name+moved[i], r.path+moved[i]
			if backErr := do("move back", func() error { return os.Rename(from, to) }); backErr != nil {
				err = fmt.Errorf("%w. The current database could not be put back, so rename %s to %s yourself: %w", err, from, to, backErr)
			}
		}
	}()
	// The database comes last, so that it is missing as shortly as possible
	for _, suffix := range append(FileSuffixes[1:len(FileSuffixes):len(FileSuffixes)], "") {
		err := do("move "+suffix, func() error { return os.Rename(r.path+suffix, name+suffix) })
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to rename the current database: %w", err)
		}
		moved = append(moved, suffix)
	}
	if _, err := os.Lstat(r.path); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("another process created %s during the restore, so try again", r.path)
	}

	if err := r.putInPlace(); err != nil {
		return err
	}
	for _, suffix := range FileSuffixes {
		if slices.Contains(moved, suffix) {
			r.result.Moved = append(r.result.Moved, name+suffix)
		}
	}
	return r.syncReplaced()
}

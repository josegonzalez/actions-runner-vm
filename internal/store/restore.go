package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	sqlitelib "modernc.org/sqlite/lib"
)

// ErrInUse means that another process uses a database that is to be replaced.
var ErrInUse = errors.New("another process uses the database, so stop it and try again")

// ErrUnfinished means that a database cannot be read before an unfinished change is undone.
var ErrUnfinished = errors.New("it has an unfinished change")

// swapTimeout is how many milliseconds a restore waits for other processes.
var swapTimeout = 5000

// RestoreOptions configures Restore.
type RestoreOptions struct {
	// Confirm decides whether to go on, after the backup was checked and before
	// anything is changed.
	Confirm func(backup *Contents, changes Changes) (bool, error)
}

// Changes are differences between the current database and a backup that matter
// for a restore. Runners only have an ID, name, backend, instance, ID at the
// provider and state.
type Changes struct {
	// Unknown are runners that arvm does not know afterwards, or whose instance it
	// does not know.
	Unknown []*Runner
	// Interrupted are runners that were not set up yet in the backup, but are now.
	// arvm deletes them at the start, even if they have a job.
	Interrupted []*Runner
	// RevokedTokens counts the tokens that were revoked, and work again afterwards.
	RevokedTokens int
	// Unreadable is set if there is a database that could not be read.
	Unreadable error
}

// RestoreResult says what Restore has changed, also if it returns an error.
type RestoreResult struct {
	// Restored is set once the backup is in place.
	Restored bool
	// Copy is the copy of the previous database, if there is one.
	Copy string
	// CopyRefused says why Copy cannot be restored as it is, for example because
	// someone added an index to the previous database.
	CopyRefused error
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
	if err := checkRegular(path, FileSuffixes[1:]); err != nil {
		return result, err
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

	changes := r.changes(contents)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if ok, err := opts.Confirm(contents, changes); err != nil || !ok {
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
	err = do("copy backup", func() error { return tmp.fill(r.ctx, f) })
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
		c, err := openCopy(ctx, file)
		if err != nil {
			return err
		}
		defer c.close()
		// Views and virtual tables could run anything, so this comes first
		if err := c.requireArvm(ctx); err != nil {
			return err
		}
		if err := c.checkIntegrity(ctx); err != nil {
			return err
		}
		contents, err = c.contents(ctx)
		return err
	})
	return contents, err
}

// changes compares the current database with the backup.
func (r *restore) changes(backup *Contents) (changes Changes) {
	if r.current == nil {
		return changes
	}
	if err := CheckEmpty(r.path); err != nil {
		return Changes{Unreadable: err}
	}
	var runners []*Runner
	var revoked []string
	c, err := openConn(r.ctx, r.path, "mode=ro&_busy_timeout=5000")
	if err == nil {
		defer c.close()
		runners, err = c.runners(r.ctx)
	}
	if err == nil {
		revoked, err = c.revokedTokens(r.ctx)
	}
	if isUnfinished(err) {
		err = ErrUnfinished
	}
	if err != nil {
		return Changes{Unreadable: err}
	}
	for _, now := range runners {
		then := backup.runners[now.ID]
		hasInstance := now.InstanceID.String != ""
		switch {
		case !hasInstance && (now.State == "failed" || now.State == "terminating"):
			// Its instance is gone
		case then == nil, hasInstance && then.InstanceID.String == "":
			changes.Unknown = append(changes.Unknown, now)
		case now.GitHubRunnerID.Int64 != 0 && then.GitHubRunnerID.Int64 == 0:
			changes.Interrupted = append(changes.Interrupted, now)
		}
	}
	for _, id := range revoked {
		if backup.valid[id] {
			changes.RevokedTokens++
		}
	}
	return changes
}

// replace keeps the current database, and puts the backup in its place.
func (r *restore) replace() error {
	// The files can be others since the question
	if err := checkRegular(r.path, FileSuffixes); err != nil {
		return err
	}
	name, err := r.freeName()
	if err != nil {
		return err
	}
	if r.current == nil {
		return r.replaceMoved(name)
	}
	if CheckEmpty(r.path) != nil {
		return r.replaceMoved(name)
	}

	old, err := openConn(r.ctx, r.path, "mode=ro&_busy_timeout=5000")
	if err != nil {
		// It does not read the file yet, so this does not show damage
		return keepError(err)
	}
	defer old.close()
	version, err := r.keep(old, name)
	undone := false
	if primaryCode(err) == sqlitelib.SQLITE_READONLY {
		// SQLite must undo an unfinished change first, as at the next start. If that
		// fails, it has already changed the files, so a copy shows whether it works
		if err = r.tryRecover(); err == nil {
			if err := recoverDatabase(r.ctx, r.path); err != nil {
				return fmt.Errorf("failed to undo an unfinished change in the current database, although that worked with a copy: %w", err)
			}
			undone = true
			if version, err = r.keep(old, name); err != nil && !isDamage(err) {
				return fmt.Errorf("failed to copy the current database, in which only an unfinished change was undone: %w", err)
			}
		}
	}
	if err != nil && r.ctx.Err() == nil && isDamage(err) {
		old.close()
		return r.replaceMoved(name)
	}
	if err != nil {
		return keepError(err)
	}
	r.result.Copy = name
	err = r.replaceHealthy(old, version)
	if err != nil && undone && !r.result.Restored {
		err = fmt.Errorf("%w. An unfinished change in the current database was already undone", err)
	}
	return err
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
	_, err = old.copyTo(r.ctx, name, func(copied *conn) error {
		_, r.result.CopyRefused = copied.restorable(r.ctx)
		return nil
	})
	return version, err
}

// recoverDatabase lets SQLite undo a change that was not finished when a process ended.
func recoverDatabase(ctx context.Context, path string) error {
	return do("undo change", func() error {
		c, err := openConn(ctx, path, "mode=rw&_busy_timeout=5000")
		if err != nil {
			return err
		}
		defer c.close()
		var n int
		return c.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&n)
	})
}

// tryRecover does the same with a private copy of the current database, and checks the
// result. The current files stay as they are. If they are damaged, isDamage reports that
// for the error.
func (r *restore) tryRecover() (err error) {
	tmp, err := createTemp(r.path + ".check-*")
	if err != nil {
		return err
	}
	defer func() { err = withCleanup(err, tmp.discard()) }()

	// Closing a file of the database releases the locks that SQLite has on it in this
	// process. It has none here
	var copied []fs.FileInfo
	for _, suffix := range []string{"", "-wal", "-journal"} {
		info, err := r.copyCurrent(tmp, suffix)
		if err != nil {
			return fmt.Errorf("failed to copy it to %s for a check: %w", filepath.Dir(r.path), err)
		}
		copied = append(copied, info)
	}
	for i, suffix := range []string{"", "-wal", "-journal"} {
		if now, err := os.Lstat(r.path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		} else if err == nil != (copied[i] != nil) || err == nil && !sameState(now, copied[i]) {
			return ErrInUse
		}
	}

	if err := recoverDatabase(r.ctx, tmp.Name()); err != nil {
		return err
	}
	return do("check undone change", func() error {
		c, err := openCopy(r.ctx, tmp.Name())
		if err != nil {
			return err
		}
		defer c.close()
		return c.checkIntegrity(r.ctx)
	})
}

// copyCurrent copies a file of the current database to the temporary one, or to a new one
// next to it. It returns nil if there is no such file.
func (r *restore) copyCurrent(tmp *tempFile, suffix string) (info fs.FileInfo, err error) {
	err = do("copy to check "+suffix, func() error {
		from, err := os.OpenFile(r.path+suffix, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if from, err = regularFile(from); err != nil {
			return err
		}
		defer func() { _ = from.Close() }()
		if info, err = from.Stat(); err != nil {
			return err
		}
		if suffix == "" {
			return tmp.fill(r.ctx, from)
		}
		to, err := os.OpenFile(tmp.Name()+suffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(to, contextReader{r.ctx, from})
		return errors.Join(err, to.Close())
	})
	return info, err
}

// sameState reports whether a file is still the same and was not written to.
func sameState(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// creationWait is longer than a new database is empty while SQLite writes its first change.
const creationWait = 100 * time.Millisecond

// CheckEmpty returns an error if the database at path is empty, but has files of an earlier
// one. SQLite takes it for a new database and deletes them, even if it only reads. A new
// database also has a -journal file at first, so CheckEmpty then looks again after a while.
// It looks at each file before the database, which never gets empty again: if it is empty
// after the file was there, the file is not one of its own. The -wal and -shm files come
// last, since a restore that fails puts them back.
func CheckEmpty(path string) error {
	lost := hasContent(path+"-journal") && isEmpty(path)
	if lost {
		time.Sleep(creationWait)
		lost = hasContent(path+"-journal") && isEmpty(path)
	}
	if lost || (missing(path+"-wal") != nil || missing(path+"-shm") != nil) && isEmpty(path) {
		return fmt.Errorf("%w: %s is empty, but has a -wal, -shm or -journal file", errDamaged, path)
	}
	return nil
}

// isEmpty can be replaced in tests.
var isEmpty = func(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() == 0
}

// checkRegular returns an error if the database at path, or a file that SQLite keeps for it,
// is something else, such as a named pipe. SQLite would wait for that forever.
func checkRegular(path string, suffixes []string) error {
	for _, suffix := range suffixes {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path+suffix)
		}
	}
	return nil
}

func hasContent(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Size() > 0
}

// prepareNext gives the copy of the backup its mode, so that only its name is left
// to change. That is the mode of the current database, but without rights of other users.
func (r *restore) prepareNext() error {
	return do("prepare", func() error {
		if r.current != nil {
			if err := r.next.Chmod(r.current.Mode().Perm() &^ others); err != nil {
				return err
			}
		}
		return r.next.Sync()
	})
}

// putInPlace gives the copy of the backup the name of the database with f.
func (r *restore) putInPlace(f func(target string) error) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := do("replace", func() error { return f(r.path) }); err != nil {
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
			return fmt.Errorf("%s still exists: %w. If no process does, move this file to another directory", r.path+suffix, ErrInUse)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	if err := r.putInPlace(r.next.rename); err != nil {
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
		if !r.result.Restored {
			err = r.moveBack(name, moved, err)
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
		// It has the same content as before, although SQLite cannot read it
		removeOthers(name+suffix, hasOneName)
	}

	// Another process can have created a new database, which must stay
	err = r.putInPlace(r.next.link)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("another process created %s during the restore, so check which database you need", r.path)
	}
	if err != nil {
		return err
	}
	for _, suffix := range FileSuffixes {
		if slices.Contains(moved, suffix) {
			r.result.Moved = append(r.result.Moved, name+suffix)
		}
	}
	return r.syncReplaced()
}

// moveBack gives the files of the current database their names back after err. If
// another process created a new database, they do not belong to it, so they keep
// the new names.
func (r *restore) moveBack(name string, moved []string, err error) error {
	var stay error
	if now, statErr := os.Lstat(r.path); statErr == nil && !os.SameFile(now, r.current) {
		stay = fs.ErrExist
	} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		stay = statErr
	}
	for _, suffix := range FileSuffixes {
		if !slices.Contains(moved, suffix) {
			continue
		}
		from, to := name+suffix, r.path+suffix
		if stay == nil {
			backErr := do("move back", func() error { return renameNew(from, to) })
			if backErr == nil {
				continue
			}
			if suffix == "" {
				stay = backErr // The others only belong to this one
			}
			err = fmt.Errorf("%w. The current database could not be put back, so rename %s to %s yourself: %w", err, from, to, backErr)
			continue
		}
		err = fmt.Errorf("%w. A file of the previous database is now at %s", err, from)
	}
	return err
}

// renameNew renames a file, but does not replace another one.
func renameNew(from, to string) error {
	err := hardLink(from, to)
	if noLinks(err) {
		if err := missing(to); err != nil {
			return err
		}
		return os.Rename(from, to)
	}
	if err != nil {
		return err
	}
	return os.Remove(from)
}

// InterruptedRestoreAdvice is the end of the error of CheckInterruptedRestore.
const InterruptedRestoreAdvice = "Restore a backup with arvm database restore, or move the files of the restore to another directory to start with an empty database"

// CheckInterruptedRestore returns an error if there is no database at path, but
// files of a restore that did not finish. A new database would hide that.
func CheckInterruptedRestore(path string) error {
	file, err := databaseFile(path)
	if err != nil || file == "" {
		return err
	}
	if missing(file) != nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil {
		return nil // Opening the database shows what is wrong
	}
	base := filepath.Base(file)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), base+".before-restore-") || strings.HasPrefix(e.Name(), base+".restore-") {
			return fmt.Errorf("%s is missing, but there is %q, so a restore may not have finished. %s",
				file, filepath.Join(filepath.Dir(file), e.Name()), InterruptedRestoreAdvice)
		}
	}
	return nil
}

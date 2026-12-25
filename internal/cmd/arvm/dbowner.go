package arvm

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// databaseFileSuffixes are the files SQLite keeps next to a database.
var databaseFileSuffixes = []string{"", "-wal", "-shm", "-journal"}

// dbOwnership gives the files that a command running as root creates for the
// database to the owner of the directory that holds it, so that a server
// running as that user can still write to them.
type dbOwnership struct {
	geteuid func() int
	owner   func(path string, fi fs.FileInfo) (uid, gid int, ok bool)
	lchown  func(path string, uid, gid int) error
	fchown  func(f *os.File, uid, gid int) error
}

var databaseOwnership = dbOwnership{
	geteuid: os.Geteuid,
	owner:   fileOwner,
	lchown:  os.Lchown,
	fchown:  (*os.File).Chown,
}

func fileOwner(_ string, fi fs.FileInfo) (int, int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// dbFiles remembers which database files existed before a command opened the
// database, and who should own the ones it creates.
type dbFiles struct {
	o        dbOwnership
	paths    []string
	existed  map[string]bool
	uid, gid int
}

// prepare must be called before the database is opened. It returns nil when
// nothing needs to change ownership: when not running as root, or when the
// directory that holds the database belongs to root.
func (o dbOwnership) prepare(dbPath string) (*dbFiles, error) {
	if o.geteuid() != 0 {
		return nil, nil
	}

	dir := filepath.Dir(dbPath)
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the directory %s that holds the database does not exist, so its owner is unknown: create it, owned by the user that runs the server, or run this command as that user", dir)
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	uid, gid, ok := o.owner(dir, fi)
	if !ok {
		return nil, fmt.Errorf("failed to find the owner of %s", dir)
	}
	if uid == 0 {
		return nil, nil
	}

	f := &dbFiles{o: o, existed: map[string]bool{}, uid: uid, gid: gid}
	for _, suffix := range databaseFileSuffixes {
		path := dbPath + suffix
		f.paths = append(f.paths, path)
		if _, err := os.Lstat(path); err == nil {
			f.existed[path] = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return f, nil
}

// finish gives the owner of the directory every database file that did not
// exist before and still belongs to root. It must be called after the
// database is closed, whether the command succeeded or not. It never follows
// symlinks, and leaves files that existed before alone.
func (f *dbFiles) finish() error {
	if f == nil {
		return nil
	}
	var errs []error
	for _, path := range f.paths {
		if f.existed[path] {
			continue
		}
		fi, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		if uid, _, ok := f.o.owner(path, fi); !ok || uid != 0 {
			continue
		}
		if err := f.o.lchown(path, f.uid, f.gid); err != nil {
			errs = append(errs, fmt.Errorf("failed to give %s to user %d: %w", path, f.uid, err))
		}
	}
	return errors.Join(errs...)
}

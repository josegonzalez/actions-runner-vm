package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/server"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
	"modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

const (
	gb = 1e9
	// lowSpace leads to a warning. Without minSpace, SQLite may not be able to write.
	lowSpace = 10 * gb
	minSpace = 10e6

	// The modes of access(2)
	searchable, writable, readable = 1, 2, 4

	slowFiles = "Check the disk or network file system of the directory"
)

func (d *doctor) fileChecks() []check {
	var checks []check
	if d.cfg.UsesDataDir() {
		checks = append(checks, check{
			name: "data directory", slow: slowFiles,
			run: func(context.Context) []Result { return []Result{d.dataDirectory()} },
		})
	}
	if fc := d.firecracker(); fc != nil {
		checks = append(checks, check{
			name: "Firecracker files", slow: slowFiles,
			run: func(context.Context) []Result { return []Result{d.firecrackerFiles(fc.Settings["data_dir"])} },
		})
		if d.inDataDir(fc.Settings["data_dir"]) {
			checks[len(checks)-1].needs = []string{"data directory"}
		}
	}

	file, err := databaseFile(d.cfg.Database.Path)
	database := check{
		name: "database", slow: slowFiles,
		run: func(ctx context.Context) []Result {
			if err != nil {
				return []Result{problem(err.Error(), "Correct database.path. See "+docs+"configuration.md#storage")}
			}
			return []Result{d.database(ctx, file)}
		},
	}
	if d.inDataDir(file) {
		database.needs = []string{"data directory"}
	}
	return append(checks, database, check{
		name: "disk", slow: slowFiles,
		run: func(context.Context) []Result { return []Result{d.disk(file)} },
	})
}

// firecracker returns the Firecracker backend, of which there is one at most.
func (d *doctor) firecracker() *config.BackendConfig {
	i := slices.IndexFunc(d.cfg.Backends, func(b config.BackendConfig) bool {
		return types.BackendType(b.Type) == types.BackendFirecracker
	})
	if i < 0 {
		return nil
	}
	return &d.cfg.Backends[i]
}

// inDataDir reports whether a file is directly in a data directory that is used.
func (d *doctor) inDataDir(file string) bool {
	return d.cfg.UsesDataDir() && file != "" && filepath.Dir(file) == filepath.Clean(d.cfg.Global.DataDir)
}

// refuse returns a problem for functions that return nil if there is none.
func refuse(text, fix string) *Result {
	r := problem(text, fix)
	return &r
}

func (d *doctor) dataDirectory() Result {
	dir := d.cfg.Global.DataDir
	_, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) && d.cfg.CreatesDataDir() {
		if r := d.canCreate(dir); r != nil {
			return *r
		}
		return ok("%s, which arvm creates", dir)
	}
	if r := d.canUse(dir); r != nil {
		return *r
	}
	return ok("%s", dir)
}

// firecrackerFiles checks the directory of the backend, which creates it with all
// of its parents.
func (d *doctor) firecrackerFiles(dir string) Result {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if r := d.canCreate(dir); r != nil {
			return *r
		}
		return ok("%s, which arvm creates", dir)
	}
	for _, path := range []string{dir, filepath.Join(dir, "images"), filepath.Join(dir, "instances")} {
		if _, err := os.Stat(path); path != dir && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if r := d.canUse(path); r != nil {
			return *r
		}
	}
	return ok("%s", dir)
}

// canUse returns what keeps this user from creating files in a directory, or what
// limits the answer.
func (d *doctor) canUse(dir string) *Result {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(dir+" does not exist", "Create it for the user that runs the server, such as: "+d.create(dir))
	}
	if err != nil {
		return refuse(err.Error(), "Let the user that runs the server open the directory")
	}
	if !info.IsDir() {
		return refuse(dir+" is not a directory", "Set another path in the configuration")
	}
	if err := syscall.Access(dir, writable|searchable); err != nil {
		return d.denied(info, "u+rwx", err, dir)
	}
	if owner, uid := ownerOf(info); d.Euid() == 0 && uid != 0 && d.firecracker() == nil {
		r := warning(
			fmt.Sprintf("%s belongs to %s, but this command runs as root, so it cannot tell what %s may read and write", dir, owner, owner),
			"Run this as the user that runs the server, such as: "+d.asUser(owner, d.path),
		)
		return &r
	}
	return nil
}

// canCreate returns what keeps this user from creating a missing directory with
// its parents.
func (d *doctor) canCreate(dir string) *Result {
	if _, err := os.Lstat(dir); err == nil {
		return refuse(dir+" is a link to something that does not exist", "Create the target of the link, or remove the link")
	}
	parent, info, err := nearest(dir)
	if err != nil {
		return refuse(err.Error(), "Let the user that runs the server open the directory")
	}
	if !info.IsDir() {
		return refuse(fmt.Sprintf("%s cannot be created, since %s is not a directory", dir, parent), "Set another path in the configuration")
	}
	if err := syscall.Access(parent, writable|searchable); err != nil {
		return refuse(
			fmt.Sprintf("%s does not exist, and %s may not create it in %s: %v", dir, d.me(), parent, err),
			"Create it for the user that runs the server, such as: "+d.create(dir),
		)
	}
	return nil
}

// create returns a command that creates a directory for this user.
func (d *doctor) create(dir string) string {
	return "sudo " + shell("install", "-d", "-m", "700", "-o", d.me(), dir)
}

// nearest returns the nearest parent of a path that exists, or the path itself.
func nearest(path string) (string, fs.FileInfo, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	for {
		info, err := os.Stat(path)
		if !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
			return path, info, err
		}
		path = filepath.Dir(path)
	}
}

// denied explains that this user may not write to files with the same owner, or
// to a directory. info is of the first one, and mode is what chmod would have to
// add.
func (d *doctor) denied(info fs.FileInfo, mode string, err error, paths ...string) *Result {
	path := paths[0]
	if errors.Is(err, syscall.EROFS) {
		return refuse(path+" is on a file system that is read-only", "Make the file system writable, or set another path in the configuration")
	}
	me := d.me()
	owner, uid := ownerOf(info)
	if uid == d.Euid() {
		return refuse(fmt.Sprintf("%s may not write to %s: %v", me, path, err), "Run: "+shell(append([]string{"chmod", mode}, paths...)...))
	}
	return refuse(
		fmt.Sprintf("%s may not write to %s, which belongs to %s", me, path, owner),
		fmt.Sprintf("If the server runs as %s, use: %s. If it runs as %s, change the owner: sudo %s",
			owner, d.asUser(owner, d.path), me, shell(append([]string{"chown", me}, paths...)...)),
	)
}

func (d *doctor) me() string { return userName(d.Euid()) }

func userName(uid int) string {
	id := strconv.Itoa(uid)
	if u, err := user.LookupId(id); err == nil && u.Username != "" {
		return u.Username
	}
	return "#" + id
}

func ownerOf(info fs.FileInfo) (name string, uid int) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "another user", -1
	}
	return userName(int(st.Uid)), int(st.Uid)
}

// databaseFile returns the file that SQLite opens for a database path, following
// links like arvm serve does, or an empty string for a database in memory.
func databaseFile(path string) (string, error) {
	path, _, _ = strings.Cut(path, "?")
	if path == ":memory:" || path == "file::memory:" {
		return "", nil
	}
	if strings.HasPrefix(path, "file:") {
		u, err := url.Parse(path)
		if err != nil {
			return "", errors.New("database.path is not a valid address")
		}
		path = u.Path
		if u.Opaque != "" {
			if path, err = url.PathUnescape(u.Opaque); err != nil {
				return "", errors.New("database.path is not a valid address")
			}
		}
	}
	for range 40 {
		target, err := os.Readlink(path)
		if err != nil {
			// The checks of the file report other errors
			return filepath.Abs(path)
		}
		if !filepath.IsAbs(target) {
			dir, _ := filepath.Split(path)
			target = dir + target
		}
		path = target
	}
	return "", fmt.Errorf("%s is a link in a circle", path)
}

func (d *doctor) database(ctx context.Context, file string) Result {
	if file == "" {
		return ok("only in memory")
	}
	var limited *Result
	if !d.inDataDir(file) {
		if limited = d.canUse(filepath.Dir(file)); limited != nil && limited.Status == Problem {
			return *limited
		}
	}

	var denied []string
	var first fs.FileInfo
	var cause error
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		path := file + suffix
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return problem(err.Error(), "Let the user that runs the server open the file")
		}
		if !info.Mode().IsRegular() {
			return problem(path+" is not a regular file", "Set another database.path")
		}
		if err := syscall.Access(path, readable|writable); err != nil {
			if first == nil {
				first, cause = info, err
			}
			// One command changes all files with the same owner
			_, uid := ownerOf(info)
			if _, owner := ownerOf(first); uid == owner {
				denied = append(denied, path)
			}
		}
	}
	if first != nil {
		return *d.denied(first, "u+rw", cause, denied...)
	}
	if r := d.lockFile(file + ".lock"); r != nil {
		return *r
	}

	info, err := os.Stat(file)
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.Size() == 0 {
		if limited != nil {
			return *limited
		}
		return ok("%s, which arvm creates", file)
	}
	if r := d.gitHubServer(ctx, file); r != nil {
		return *r
	}
	if limited != nil {
		return *limited
	}
	return ok("%s", file)
}

// lockFile returns why arvm serve could not lock the file. It does not try, since
// that could keep a server from starting, and cannot tell a lock of the server
// itself from one of another server.
func (d *doctor) lockFile(path string) *Result {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return refuse(err.Error(), "Let the user that runs the server open the file")
	}
	if !info.Mode().IsRegular() {
		return refuse(path+" is not a regular file", "Remove it while arvm is stopped. arvm creates a new one")
	}
	if err := syscall.Access(path, readable); err != nil {
		return refuse(fmt.Sprintf("%s may not read %s: %v", d.me(), path, err), "Run: sudo "+shell("chmod", "644", path))
	}
	return nil
}

// gitHubServer returns why arvm serve would refuse the database: it is damaged, or
// its runners belong to another GitHub server.
func (d *doctor) gitHubServer(ctx context.Context, file string) *Result {
	var err error
	for range 3 {
		if err = d.readDatabase(file); err == nil {
			return nil
		}
		// A server may have just changed the files
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}

	const replace = "Stop arvm and replace the file by a copy, or move it away with its -wal and -shm files. arvm then starts without its runners and API tokens"
	var number *strconv.NumError
	if errors.As(err, &number) {
		return refuse(fmt.Sprintf("%s: %v", file, err), replace)
	}
	var failed *sqlite.Error
	if errors.Is(err, errUnreadable) || errors.As(err, &failed) {
		code := 0
		if failed != nil {
			code = failed.Code() & 0xff
		}
		switch code {
		case sqlitelib.SQLITE_NOTADB, sqlitelib.SQLITE_CORRUPT:
			return refuse(
				fmt.Sprintf("%s is damaged, or not a database: %v", file, err),
				replace,
			)
		case sqlitelib.SQLITE_READONLY:
			err = errors.New("the next start updates the database for this version of arvm")
		}
		r := skipped("cannot tell whether github.api_url still fits the runners in %s: %v", file, err)
		return &r
	}
	return refuse(err.Error(), "Set github.api_url back until the runners are gone. See "+docs+"configuration.md#changing-the-server")
}

var errUnreadable = errors.New("it cannot be read without a change")

// readDatabase makes the check of arvm serve that needs the database. It opens it
// so that SQLite neither writes to any file nor creates one.
func (d *doctor) readDatabase(file string) error {
	if info, err := os.Stat(file + "-journal"); err == nil && info.Size() > 0 {
		return fmt.Errorf("%w, since a change was interrupted", errUnreadable)
	}
	options := "mode=ro&immutable=1"
	if info, err := os.Stat(file + "-wal"); err == nil && info.Size() > 0 {
		// A server is running or was killed, and the file alone is incomplete
		options = "mode=ro&readonly_shm=1"
		if d.Euid() == 0 && !sameOwner(file, file+"-wal", file+"-shm") {
			return fmt.Errorf("%w, since SQLite would change the owner of its files", errUnreadable)
		}
	}
	// store.New adds a question mark and its own options. The first of them, which
	// would change the journal mode, becomes the value of a name that means nothing.
	address := url.URL{Scheme: "file", Path: file, RawQuery: options + "&arvm="}
	s, err := store.New(address.String())
	if err != nil {
		return err
	}
	return errors.Join(server.CheckGitHubServer(d.cfg.GitHub, s), s.Close())
}

func sameOwner(paths ...string) bool {
	var first *syscall.Stat_t
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return false
		}
		if first == nil {
			first = st
		}
		if st.Uid != first.Uid || st.Gid != first.Gid {
			return false
		}
	}
	return true
}

func (d *doctor) disk(database string) Result {
	var dirs []string
	if database != "" {
		dirs = append(dirs, filepath.Dir(database))
	}
	if fc := d.firecracker(); fc != nil {
		dirs = append(dirs, fc.Settings["data_dir"])
	}
	if len(dirs) == 0 {
		return ok("nothing is kept on it")
	}

	lowest, where := uint64(math.MaxUint64), ""
	for _, dir := range dirs {
		dir, _, err := nearest(dir)
		if err != nil {
			return skipped("%v", err)
		}
		free, err := d.Free(dir)
		if err != nil {
			return skipped("the free space of %s is unknown: %v", dir, err)
		}
		if free < lowest {
			lowest, where = free, dir
		}
	}
	const fix = "Delete files that you do not need, or move data_dir or database.path to another disk while arvm is stopped"
	switch {
	case lowest < minSpace:
		return problem(fmt.Sprintf("only %d MB free in %s, too little for the database", lowest/1e6, where), fix)
	case lowest < lowSpace:
		return warning(fmt.Sprintf("only %.1f GB free in %s", float64(lowest)/gb, where), fix)
	}
	return ok("%d GB free", uint64(float64(lowest)/gb))
}

// freeSpace returns how many bytes this user can still write to a file system.
func freeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

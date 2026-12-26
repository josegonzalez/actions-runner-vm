package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	gb = 1e9
	// lowSpace leads to a warning. Without minSpace, SQLite may not be able to write.
	lowSpace = 10 * gb
	minSpace = 10e6

	// The modes of access(2)
	searchable, writable, readable = 1, 2, 4

	correctDatabase = "Correct database.path. See " + docs + "configuration.md#storage"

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
			run: func(context.Context) []Result {
				return []Result{d.firecrackerFiles(fc.Settings["data_dir"], "settings.data_dir of the backend "+d.clean(fc.Name))}
			},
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
				return []Result{problem(err.Error(), correctDatabase)}
			}
			r := d.database(ctx, file)
			return append([]Result{r}, r.more...)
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
	return d.cfg.UsesDataDir() && file != "" && filepath.Clean(dirOf(file)) == filepath.Clean(absolute(d.cfg.Global.DataDir))
}

// refuse returns a problem for functions that return nil if there is none.
func refuse(text, fix string) *Result {
	r := problem(text, fix)
	return &r
}

func (d *doctor) dataDirectory() Result {
	const setting = "global.data_dir"
	dir := d.cfg.Global.DataDir
	_, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) && d.cfg.CreatesDataDir() {
		if r := d.canCreate(dir, setting); r != nil {
			return *r
		}
		return ok("%s, which arvm creates", dir)
	}
	if r := d.canUse(dir, setting); r != nil {
		return *r
	}
	return ok("%s", dir)
}

// firecrackerFiles checks the directory of the backend, which creates it with all
// of its parents.
func (d *doctor) firecrackerFiles(dir, setting string) Result {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if r := d.canCreate(dir, setting); r != nil {
			return *r
		}
		return ok("%s, which arvm creates", dir)
	}
	for _, path := range []string{dir, filepath.Join(dir, "images"), filepath.Join(dir, "instances")} {
		if _, err := os.Lstat(path); path != dir && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if r := d.canUse(path, setting); r != nil {
			return *r
		}
	}
	return ok("%s", dir)
}

// canUse returns what keeps this user from creating files in the directory of a
// setting, or what limits the answer.
func (d *doctor) canUse(dir, setting string) *Result {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if link := brokenPart(dir); link != "" {
			return brokenLink(link)
		}
		return refuse(dir+" does not exist", d.create(dir, setting))
	}
	if err != nil {
		return refuse(err.Error(), "Let the user that runs the server open the directory")
	}
	if !info.IsDir() {
		return refuse(dir+" is not a directory", "Set another path in the configuration")
	}
	if err := syscall.Access(dir, writable|searchable); err != nil {
		return d.deniedDir(dir, setting, info, err)
	}
	if uid := uidOf(info); d.Euid() == 0 && uid != 0 && d.firecracker() == nil {
		r := warning(
			fmt.Sprintf("%s belongs to %s, but this command runs as root, so it cannot tell what %s may read and write", dir, who(uid), who(uid)),
			suchAs(runAsServer, d.asUser(uid, d.path)),
		)
		return &r
	}
	return nil
}

// brokenPart returns the first missing part of a path from its end that is a link
// to something that does not exist, or an empty string if there is none.
func brokenPart(path string) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
			return ""
		}
		if isLink(path) {
			return path
		}
		path = filepath.Dir(path)
	}
}

func brokenLink(dir string) *Result {
	return refuse(dir+" is a link to something that does not exist", "Create the target of the link, or remove the link")
}

// canCreate returns what keeps this user from creating the missing directory of a
// setting with its parents.
func (d *doctor) canCreate(dir, setting string) *Result {
	if link := brokenPart(dir); link != "" {
		return brokenLink(link)
	}
	parent, info, err := nearest(dir)
	if err != nil {
		return refuse(err.Error(), "Let the user that runs the server open the directory")
	}
	if !info.IsDir() {
		return refuse(fmt.Sprintf("%s cannot be created, since %s is not a directory", dir, parent), "Set another path in the configuration")
	}
	if err := syscall.Access(parent, writable|searchable); errors.Is(err, syscall.EROFS) {
		return refuse(parent+" is on a file system that is read-only", readOnlyFix)
	} else if err != nil {
		return refuse(fmt.Sprintf("%s does not exist, and %s may not create it in %s: %v", dir, who(d.Euid()), parent, err), d.create(dir, setting))
	}
	return nil
}

// sharedDirs have files of other programs, also where they do not exist yet.
var sharedDirs = []string{
	"/", "/etc", "/home", "/mnt", "/opt", "/private/etc", "/private/tmp", "/private/var", "/root", "/run", "/srv", "/tmp",
	"/usr", "/usr/local", "/usr/local/etc", "/usr/local/lib", "/usr/local/share", "/usr/local/var",
	"/usr/share", "/var", "/var/db", "/var/lib", "/var/run", "/var/tmp",
}

// create returns how to create the missing directory of a setting for this user.
func (d *doctor) create(dir, setting string) string {
	dir = absolute(dir)
	if short := strings.TrimRight(dir, "/"); short != "" {
		dir = short
	}
	if slices.Contains(sharedDirs, filepath.Clean(dir)) {
		return d.ownDir(setting)
	}
	if command := d.install(dir); command != "" {
		return "Create it for the user that runs the server, such as: " + command
	}
	return d.ownDir(setting)
}

// install returns a command that creates a missing directory for this user. It only
// has sudo if nobody but root can change something on the way to the directory. If
// this user can create it, it needs none. Otherwise there is no command.
func (d *doctor) install(dir string) string {
	parent, info, err := nearest(dir)
	if err != nil || filepath.Clean(dir) != dir || brokenPart(dir) != "" || !info.IsDir() {
		return ""
	}
	if d.onlyBy(parent, 0) == nil {
		return d.shell("sudo", "install", "-d", "-m", "700", "-o", d.me(), dir)
	}
	if uid := uidOf(info); uid == 0 || uid != d.Euid() || isLink(parent) {
		return ""
	}
	command := d.shell("install", "-d", "-m", "700", dir)
	if command != "" && syscall.Access(parent, writable|searchable) != nil {
		return d.shell("chmod", "u+rwx", parent) + " && " + command
	}
	return command
}

// ownDir returns how to give arvm a directory that nothing else uses.
func (d *doctor) ownDir(setting string) string {
	parent := "/var/lib"
	if d.GOOS == "darwin" {
		parent = "/usr/local/var"
	}
	for _, name := range []string{"arvm", "arvm-data", "arvm-data-2", "arvm-data-3"} {
		dir := parent + "/" + name
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		command := d.install(dir)
		if command == "" {
			break
		}
		if setting == databaseSetting {
			dir += "/state.db"
		}
		return "Create a directory that only arvm uses, such as: " + command + ". Then set " + setting + " to " + dir
	}
	return "Create a directory that only arvm uses, for example in " + parent + ", and set " + setting + " to a path in it"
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

const readOnlyFix = "Make the file system writable, or set another path in the configuration"

// deniedDir explains that this user may not write to a directory. It never advises
// to change the owner, since other programs can need the directory.
func (d *doctor) deniedDir(dir, setting string, info fs.FileInfo, err error) *Result {
	if errors.Is(err, syscall.EROFS) {
		return refuse(dir+" is on a file system that is read-only", readOnlyFix)
	}
	uid, me := uidOf(info), who(d.Euid())
	if uid != d.Euid() {
		return refuse(fmt.Sprintf("%s may not write to %s, which belongs to %s", me, dir, who(uid)),
			d.ifServer(uid)+". Otherwise: "+d.ownDir(setting))
	}
	if isLink(dir) {
		return refuse(fmt.Sprintf("%s may not write to %s, which is a link: %v", me, dir, err),
			"Correct the mode of the directory that it leads to, or set "+setting+" to another path")
	}
	command := d.shell("chmod", "u+rwx", absolute(dir))
	if uid == 0 || command == "" {
		return refuse(fmt.Sprintf("%s may not write to %s: %v", me, dir, err), d.ownDir(setting))
	}
	return refuse(fmt.Sprintf("%s may not write to %s: %v", me, dir, err), "Run: "+command)
}

// ifServer returns what to do if the server runs as another user.
func (d *doctor) ifServer(uid int) string {
	if command := d.asUser(uid, d.path); command != "" {
		return fmt.Sprintf("If the server runs as %s, use: %s", who(uid), command)
	}
	return fmt.Sprintf("If the server runs as %s, run this command as that user", who(uid))
}

// deniedFiles explains that this user may not read or write files that have the
// same owner and are in the same directory. info is of the first one.
func (d *doctor) deniedFiles(info fs.FileInfo, plain bool, err error, paths ...string) *Result {
	if errors.Is(err, syscall.EROFS) {
		return refuse(paths[0]+" is on a file system that is read-only", readOnlyFix)
	}
	uid, me := uidOf(info), who(d.Euid())
	look := ""
	switch {
	case isLink(dirOf(paths[0])):
		look = "The directory of the file is a link, so first find out where it leads. "
	case !plain:
		look = "The file has more than one name (hard links), so first find out why. "
	}
	if uid == d.Euid() {
		fix := look + "Let " + d.me() + " read and write the file"
		if command := d.shell(append([]string{"chmod", "u+rw"}, paths...)...); look == "" && command != "" {
			fix = "Run: " + command
		}
		return refuse(fmt.Sprintf("%s may not read and write %s: %v", me, paths[0], err), fix)
	}

	// A command with sudo could change another file, since this user can replace these
	names := make([]string, len(paths))
	for i, path := range paths {
		names[i] = d.clean(path)
	}
	return refuse(fmt.Sprintf("%s may not read and write %s, which belongs to %s", me, paths[0], who(uid)),
		fmt.Sprintf("%s%s. If it runs as %s, stop arvm and change the owner to %s for: %s", look, d.ifServer(uid), me, me, strings.Join(names, ", ")))
}

const databaseSetting = "database.path"

func (d *doctor) database(ctx context.Context, file string) Result {
	if err := tryOptions(d.cfg.Database.Path, file); err != nil {
		return problem(fmt.Sprintf("arvm cannot use database.path: %v", err), "Correct the options in database.path, or remove them. See "+docs+"configuration.md#storage")
	}
	if file == "" {
		return ok("only in memory")
	}
	if info, err := os.Stat(file); err == nil && info.IsDir() {
		return problem(file+" is a directory", "Set database.path to a file")
	}
	var limited *Result
	if !d.inDataDir(file) {
		if limited = d.canUse(dirOf(file), databaseSetting); limited != nil && limited.Status == Problem {
			return *limited
		}
	}
	if r := d.databaseFiles(file); r != nil {
		return *r
	}
	if r := d.lockFile(file + ".lock"); r != nil {
		return *r
	}

	if err := store.CheckInterruptedRestore(d.cfg.Database.Path); err != nil {
		return problem(strings.TrimSuffix(err.Error(), ". "+store.InterruptedRestoreAdvice), store.InterruptedRestoreAdvice)
	}
	if err := store.CheckEmpty(file); err != nil {
		return problem(err.Error(), "Restore a backup with arvm database restore, or move the file away with its -wal, -shm and -journal files. arvm then starts without its runners and API tokens")
	}
	// CheckEmpty can have waited until a server had created it
	info, err := os.Stat(file)
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.Size() == 0 {
		if limited != nil {
			return *limited
		}
		return ok("%s, which arvm creates", file)
	}
	// Before anything opens the database
	if d.Euid() == 0 {
		if r := d.untrusted(file); r != nil {
			return *r
		}
	}
	refused, changes := d.contents(ctx, file)
	if refused != nil {
		return *refused
	}
	r := ok("%s", file)
	r.more = changes
	return r
}

// databaseFiles checks the database and the files that SQLite keeps next to it.
func (d *doctor) databaseFiles(file string) *Result {
	var denied []string
	var first fs.FileInfo
	var cause error
	plain := true
	for _, suffix := range store.FileSuffixes {
		path := file + suffix
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return refuse(err.Error(), "Let the user that runs the server open the file")
		}
		const look = "SQLite makes this file itself. Stop arvm and find out where it comes from"
		switch {
		case suffix != "" && info.Mode()&fs.ModeSymlink != 0:
			return refuse(path+" is a link", look)
		case suffix != "" && !info.Mode().IsRegular():
			return refuse(path+" is not a regular file", look)
		case !info.Mode().IsRegular():
			return refuse(path+" is not a regular file", "Set another database.path")
		case suffix != "" && !isPlain(info):
			return refuse(path+" has more than one name (hard links)", look)
		}
		if err := syscall.Access(path, readable|writable); err != nil {
			if first == nil {
				first, cause = info, err
			}
			// One command changes all files with the same owner
			if uidOf(info) == uidOf(first) {
				denied = append(denied, path)
				plain = plain && isPlain(info)
			}
		}
	}
	if first == nil {
		return nil
	}
	return d.deniedFiles(first, plain, cause, denied...)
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
		// Nothing is in it, and arvm creates a new one that it can read
		fix := "Stop arvm and remove the file"
		dir := dirOf(path)
		if info, err := os.Stat(dir); err == nil && uidOf(info) == d.Euid() && !isLink(dir) {
			if command := d.shell("rm", "-f", path); command != "" {
				fix = "Stop arvm, then run: " + command
			}
		}
		return refuse(fmt.Sprintf("%s may not read %s: %v", who(d.Euid()), path, err), fix)
	}
	return nil
}

var errForeign = errors.New("root does not use a database that another user can change")

// untrusted returns that a database is not opened as root, if another user can
// change it or something on the way to it. arvm database has the same rule.
func (d *doctor) untrusted(file string) *Result {
	server := 0 // The owner of the database or its directory
	check := func(path string, info fs.FileInfo) error {
		if server = uidOf(info); server != 0 {
			return fmt.Errorf("%w, and %s belongs to %s", errForeign, path, who(server))
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%w, and %s can be changed by other users", errForeign, path)
		}
		return nil
	}
	// The configured path shows links that another user can change
	_, err := store.DatabaseFile(d.cfg.Database.Path, check)
	for _, suffix := range store.FileSuffixes[1:] {
		if err != nil {
			break
		}
		info, statErr := os.Lstat(file + suffix)
		if statErr == nil {
			err = check(file+suffix, info)
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			err = statErr
		}
	}
	if err == nil {
		return nil
	}
	if !errors.Is(err, errForeign) {
		r := skipped("%s was not opened: %v", file, err)
		return &r
	}
	for _, path := range []string{dirOf(file), file} {
		if info, err := os.Stat(path); err == nil && uidOf(info) != 0 {
			server = uidOf(info)
		}
	}
	advice := fmt.Sprintf("If the server runs as root, make sure that only root can change %s and the directories above it", dirOf(file))
	if server != 0 {
		advice = suchAs(runAsServer, d.asUser(server, d.path))
	}
	r := skipped("%v. %s", err, advice)
	return &r
}

func (d *doctor) disk(database string) Result {
	var dirs []string
	if database != "" {
		dirs = append(dirs, dirOf(database))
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

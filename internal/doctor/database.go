package doctor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/server"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

// databaseFile returns the file that SQLite opens for a database path, following
// links like arvm serve does, or an empty string for a database in memory.
func databaseFile(path string) (string, error) {
	path, _ = cutOptions(path)
	if path == ":memory:" || path == "file::memory:" {
		return "", nil
	}
	if strings.HasPrefix(path, "file:") {
		u, err := url.Parse(path)
		if err != nil {
			return "", errors.New("database.path is not a valid address")
		}
		if u.Host != "" && u.Host != "localhost" {
			return "", errors.New("database.path has a host, but must start with file:/// for a file on this machine")
		}
		path = u.Path
		if u.Opaque != "" {
			if path, err = url.PathUnescape(u.Opaque); err != nil {
				return "", errors.New("database.path is not a valid address")
			}
		}
	}
	for range 40 {
		if path == "" || strings.HasSuffix(path, "/") || strings.HasSuffix(path, "/.") || strings.HasSuffix(path, "/..") || path == "." || path == ".." {
			return "", errors.New("database.path must be a file, but is a directory")
		}
		target, err := os.Readlink(path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			return absolute(path), nil // Missing, or not a link
		}
		if err != nil {
			return absolute(path), nil // The checks of the file report it
		}
		if !strings.HasPrefix(target, "/") {
			target = path[:strings.LastIndex(path, "/")+1] + target
		}
		path = target
	}
	return "", errors.New("database.path is a link in a circle")
}

// cutOptions splits a database path like the store does.
func cutOptions(path string) (file, options string) {
	if i := strings.IndexByte(path, '?'); i > 0 {
		return path[:i], path[i+1:]
	}
	return path, ""
}

// tryOptions returns an error if arvm serve could not open a database because of
// the options in its path. It tries them on a database in memory. file is the one
// that the path leads to, or empty for a database in memory.
func tryOptions(path, file string) error {
	name, options := cutOptions(path)
	isURL := strings.HasPrefix(name, "file:")
	if options == "" && file != "" {
		return nil
	}
	memory := ":memory:"
	if isURL {
		memory = "file::memory:"
	}
	if options != "" {
		memory += "?" + options
	}

	// Some of them only have an effect on a file, or change what is in memory too
	if values, err := url.ParseQuery(options); isURL && file != "" && err == nil {
		_, missing := os.Stat(file)
		switch mode := values.Get("mode"); {
		case mode == "ro", isTrue(values, "immutable"):
			return errors.New("its options only allow to read the database")
		case mode == "rw" && errors.Is(missing, fs.ErrNotExist):
			return errors.New("its options do not allow to create the database")
		}
	}
	s, err := store.New(memory)
	if err != nil {
		return errors.New("SQLite does not accept its options") // The error has them
	}
	return s.Close()
}

// isTrue reports whether SQLite takes a value as true.
func isTrue(values url.Values, name string) bool {
	switch strings.ToLower(values.Get(name)) {
	case "", "0", "no", "off", "false":
		return false
	}
	return true
}

// contents returns why arvm serve would refuse the database: it is damaged, arvm
// cannot update it, or its runners belong to another GitHub server. Otherwise, it
// returns warnings about what a command has changed.
func (d *doctor) contents(ctx context.Context, file string) (refused *Result, changes []Result) {
	var err error
	for range 3 {
		if changes, err = d.readDatabase(file); err == nil {
			return nil, changes
		}
		// A server may have just changed the files
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}

	var changed server.ChangedServerError
	if errors.As(err, &changed) {
		return refuse(err.Error(), "Set github.api_url back until the runners are gone. See "+docs+"configuration.md#changing-the-server"), nil
	}
	var failed *sqlite.Error
	if errors.As(err, &failed) && !errors.Is(err, errUpdate) {
		switch failed.Code() & 0xff {
		case sqlitelib.SQLITE_READONLY:
			err = fmt.Errorf("%w, since the next start updates it for this version of arvm", errUnreadable)
		case sqlitelib.SQLITE_BUSY, sqlitelib.SQLITE_LOCKED, sqlitelib.SQLITE_CANTOPEN:
			err = fmt.Errorf("%w: %w", errUnreadable, err)
		}
	}
	if errors.Is(err, errUnreadable) {
		r := skipped("cannot tell whether the runners in %s still belong to the configured GitHub server: %v", file, err)
		return &r, nil
	}
	return refuse(fmt.Sprintf("arvm cannot use %s: %v", file, err),
		"Stop arvm and replace the file by a copy, or move it away with its -wal, -shm and -journal files. arvm then starts without its runners and API tokens"), nil
}

var (
	errUnreadable = errors.New("it cannot be read without a change")
	errUpdate     = errors.New("its tables are not those of arvm")
)

// readDatabase makes the checks of arvm serve that need the database. It opens it
// so that SQLite neither writes to any file nor creates one. It returns warnings
// about what a command has changed.
func (d *doctor) readDatabase(file string) (changes []Result, err error) {
	if info, err := os.Stat(file + "-journal"); err == nil && info.Size() > 0 {
		return nil, fmt.Errorf("%w, since a change was interrupted", errUnreadable)
	}
	options := "mode=ro&immutable=1"
	if info, err := os.Stat(file + "-wal"); err == nil && info.Size() > 0 {
		// A server is running or was killed, and the file alone is incomplete
		options = "mode=ro&readonly_shm=1"
		if d.Euid() == 0 && !sameOwner(file, file+"-wal", file+"-shm") {
			return nil, fmt.Errorf("%w, since SQLite would change the owner of its files", errUnreadable)
		}
	}
	// store.New adds a question mark and its own options. The first of them, which
	// would change the journal mode, becomes the value of a name that means nothing.
	u := url.URL{Scheme: "file", Path: file, RawQuery: options + "&arvm="}
	address := u.String()

	schema, err := readSchema(address)
	if err != nil {
		return nil, err
	}
	if err := tryUpdate(schema); err != nil {
		return nil, err
	}
	s, err := store.New(address)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	if err := server.CheckGitHubServer(d.cfg.GitHub, s); err != nil {
		return nil, err
	}
	return d.changedByCommand(s)
}

// changedByCommand warns if arvm is paused, and about pools whose state a command
// changed.
func (d *doctor) changedByCommand(s *store.Store) (changes []Result, err error) {
	since, paused, err := s.GetSetting(store.SettingPausedSince)
	if err != nil {
		return nil, err
	}
	if paused {
		if since != "" {
			since = " since " + since
		}
		changes = append(changes, warning(fmt.Sprintf("arvm is paused%s, so it creates no runners", since), "Run: arvmctl resume"))
	}
	for _, p := range d.cfg.Pools {
		state, err := s.GetPoolState(p.Name)
		if err != nil {
			return nil, err
		}
		switch {
		case state == nil || state.Enabled && p.IsEnabled():
		case state.Enabled:
			changes = append(changes, d.changedPool(p.Name, true, "disable", "the pool %s is enabled by a command, so it gets runners although the configuration disables it"))
		default:
			changes = append(changes, d.changedPool(p.Name, false, "enable", "the pool %s is disabled by a command, so it gets no runners"))
		}
	}
	return changes, nil
}

// changedPool warns about a pool, and how to change it back.
func (d *doctor) changedPool(name string, enabled bool, change, text string) Result {
	fix := "Change it with arvmctl pool " + change
	if command := d.shell("arvmctl", "pool", change, name); command != "" {
		fix = "Run: " + command
	}
	r := warning(fmt.Sprintf(text, name), fix)
	r.learned = func() { d.changed[name] = enabled }
	return r
}

// readSchema returns the commands that created what is in a database.
func readSchema(address string) (commands []string, err error) {
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	rows, err := db.Query(`SELECT sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var command string
		if err := rows.Scan(&command); err != nil {
			return nil, err
		}
		commands = append(commands, command)
	}
	return commands, rows.Err()
}

var copies atomic.Int64

// tryUpdate updates an empty copy of a database in memory like arvm serve would,
// and compares the result with a new database.
func tryUpdate(schema []string) error {
	updated, err := columnsAfterUpdate(schema)
	if err != nil {
		return err
	}
	expected, err := columnsAfterUpdate(nil)
	if err != nil {
		return err
	}
	tables := map[string]bool{}
	for name := range expected {
		tables[name.table] = true
		if _, found := updated[name]; !found {
			return fmt.Errorf("%w: %s.%s is missing", errUpdate, name.table, name.column)
		}
	}
	for name, required := range updated {
		if _, known := expected[name]; required && !known && tables[name.table] {
			return fmt.Errorf("%w: %s has an unknown column %s", errUpdate, name.table, name.column)
		}
	}
	return nil
}

type column struct{ table, column string }

// columnsAfterUpdate returns the columns of all tables after an update, and
// whether each needs a value from arvm.
func columnsAfterUpdate(schema []string) (columns map[column]bool, err error) {
	address := fmt.Sprintf("file:arvm-doctor-%d?mode=memory&cache=shared&arvm=", copies.Add(1))
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return nil, err
	}
	// The copy exists as long as a connection to it
	db.SetMaxOpenConns(1)
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.Ping(); err != nil {
		return nil, err
	}
	for _, command := range schema {
		if _, err := db.Exec(command); err != nil {
			return nil, fmt.Errorf("%w, since its tables cannot be copied: %w", errUnreadable, err)
		}
	}
	s, err := store.New(address)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUpdate, err)
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	rows, err := s.DB().Query(`SELECT lower(m.name), lower(p.name), p."notnull" AND p.dflt_value IS NULL AND p.pk = 0
		FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table'`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	columns = map[column]bool{}
	for rows.Next() {
		var name column
		var required bool
		if err := rows.Scan(&name.table, &name.column, &required); err != nil {
			return nil, err
		}
		columns[name] = required
	}
	return columns, rows.Err()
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

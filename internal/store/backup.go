package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/google/uuid"
	"modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

// FileSuffixes are the endings of the files that SQLite keeps for a database. The
// first one is that of the database itself.
var FileSuffixes = []string{"", "-wal", "-shm", "-journal"}

// requiredTables are in the databases of every version of arvm.
var requiredTables = []string{"runners", "jobs", "api_tokens"}

var (
	// ErrNotBackup means that a file cannot be used as a backup.
	ErrNotBackup = errors.New("not a usable backup")

	// errDamaged means that a database did not pass SQLite's check.
	errDamaged = errors.New("the database is damaged")
)

// step runs before each step that can fail. Tests replace it to make one fail.
var step = func(name string) error { return nil }

// do runs a step.
func do(name string, f func() error) error {
	if err := step(name); err != nil {
		return err
	}
	return f()
}

// Contents describes what is in a database.
type Contents struct {
	Runners, Jobs, Tokens int
	// ValidTokens counts the tokens that are neither revoked nor expired.
	ValidTokens int
	// Newest is the latest time of a runner, job, token or event. It is zero if
	// there is none.
	Newest time.Time
	// Paused is whether arvm starts paused with the database. DisabledPools and
	// EnabledPools are those that a command disabled or enabled, sorted by name.
	Paused        bool
	DisabledPools []string
	EnabledPools  []string

	runners map[string]*Runner // By ID
	valid   map[string]bool    // IDs of the valid tokens
}

// DatabaseFile returns the file that SQLite opens for a database path, without
// options and symbolic links. The file does not need to exist, but its directory
// does. visit is as for ResolvePath.
func DatabaseFile(path string, visit func(path string, info fs.FileInfo) error) (string, error) {
	file, err := FilePath(path)
	if err != nil {
		return "", err
	}
	if file == "" {
		return "", errors.New("the database is only in memory, so it has no file")
	}
	return ResolvePath(file, visit)
}

// ResolvePath returns a path without symbolic links. The last part does not need
// to exist. If visit is set, it is called for every directory that the system
// looks into to find the file, starting with /, and then for the file, if it
// exists. That includes the directories that have a link. An error of visit ends
// the search.
func ResolvePath(path string, visit func(path string, info fs.FileInfo) error) (string, error) {
	if !filepath.IsAbs(path) {
		dir, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = dir + "/" + path
	}
	if visit == nil {
		visit = func(string, fs.FileInfo) error { return nil }
	}
	current := "/"
	info, err := os.Lstat(current)
	if err != nil {
		return "", err
	}
	if err := visit(current, info); err != nil {
		return "", err
	}
	links := 0
	for parts := strings.Split(path, "/"); len(parts) > 0; {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, part)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) && len(parts) == 0 {
			return next, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if links++; links > maxLinks {
				return "", &fs.PathError{Op: "readlink", Path: path, Err: syscall.ELOOP}
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				current = "/"
			}
			parts = append(strings.Split(target, "/"), parts...)
			continue
		}
		if err := visit(next, info); err != nil {
			return "", err
		}
		current = next
	}
	return current, nil
}

// Backup writes a copy of the database file at path to target, which must not
// exist. A server can use the database meanwhile, and nothing in it changes.
// After an error, there is no target.
func Backup(ctx context.Context, path, target string) (contents *Contents, size int64, err error) {
	path, target, err = absolute(path, target)
	if err != nil {
		return nil, 0, err
	}
	if belongsTo(target, path) {
		return nil, 0, fmt.Errorf("%s is a name that arvm needs for the database, so choose another one", target)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s is not a regular file", path)
	}
	if err := checkRegular(path, FileSuffixes[1:]); err != nil {
		return nil, 0, err
	}
	if err := CheckEmpty(path); err != nil {
		return nil, 0, err
	}
	c, err := openConn(ctx, path, "mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, 0, readError(path, err)
	}
	defer c.close()

	size, err = c.copyTo(ctx, target, func(copied *conn) (err error) {
		if contents, err = copied.restorable(ctx); err != nil {
			return fmt.Errorf("a backup of %s could not be restored: %w", path, err)
		}
		return nil
	})
	if err != nil {
		return nil, 0, readError(path, err)
	}
	return contents, size, nil
}

func absolute(a, b string) (string, string, error) {
	a, errA := filepath.Abs(a)
	b, errB := filepath.Abs(b)
	return a, b, errors.Join(errA, errB)
}

// belongsTo reports whether file has one of the names that SQLite and arvm use
// next to the database at path. The case does not matter, since it does not for
// some file systems.
func belongsTo(file, path string) bool {
	suffix, ok := strings.CutPrefix(strings.ToLower(filepath.Base(file)), strings.ToLower(filepath.Base(path)))
	if !ok || suffix != ".lock" && !slices.Contains(FileSuffixes, suffix) {
		return false
	}
	a, errA := os.Stat(filepath.Dir(file))
	b, errB := os.Stat(filepath.Dir(path))
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// readError adds what to do to errors about permissions.
func readError(path string, err error) error {
	if isUnfinished(err) {
		return fmt.Errorf("a change in %s was interrupted, so start and stop the server once, which undoes it, or restore a backup: %w", path, err)
	}
	switch primaryCode(err) {
	case sqlitelib.SQLITE_CANTOPEN, sqlitelib.SQLITE_READONLY, sqlitelib.SQLITE_PERM:
		return fmt.Errorf("failed to read %s, which may need the user that runs the server: %w", path, err)
	}
	return err
}

// isUnfinished reports whether an error means that SQLite must undo an unfinished change
// before it can read a database.
func isUnfinished(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code() == sqlitelib.SQLITE_READONLY_ROLLBACK
}

// primaryCode returns SQLite's code for an error without the details in the
// higher bytes, or 0 if the error is not from SQLite.
func primaryCode(err error) int {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return 0
	}
	return e.Code() & 0xff
}

// conn is a single connection to a database, which arvm's tables are not added to.
type conn struct {
	*sql.Conn
	db *sql.DB
}

// openConn opens the database file at path, which must be absolute, with options
// for SQLite and its driver.
func openConn(ctx context.Context, path, options string) (*conn, error) {
	// Only the URI form can open a file for reading, and it needs escaping
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: options}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	c, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &conn{c, db}, nil
}

// openCopy opens a file that nothing else uses. SQLite creates no files next to
// it, and does not trust what it contains.
func openCopy(ctx context.Context, path string) (*conn, error) {
	return openConn(ctx, path, "mode=ro&immutable=1&_defensive=1&_pragma=trusted_schema(0)")
}

// close can be called more than once. SQLite reports no failure here. What was changed is
// safe once it was committed.
func (c *conn) close() {
	_, _ = c.Close(), c.db.Close()
}

// version returns a number that changes when another connection changes the
// database. Only numbers from the same connection can be compared.
func (c *conn) version(ctx context.Context) (n int64, err error) {
	err = c.QueryRowContext(ctx, "PRAGMA data_version").Scan(&n)
	return n, err
}

// copyTo writes a consistent copy of the database to target, which must not
// exist, with mode 0600. The copy gets its name once it is complete and passed
// SQLite's check and the given one.
func (c *conn) copyTo(ctx context.Context, target string, check func(*conn) error) (size int64, err error) {
	// Nobody else can use the name from here on. O_EXCL does not follow links
	var reserved fs.FileInfo
	var placeholder *os.File
	err = do("reserve", func() (err error) {
		placeholder, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s already exists, so choose another name", target)
		}
		if err != nil {
			return err
		}
		reserved, err = placeholder.Stat()
		return err
	})
	if err != nil {
		return 0, err
	}
	// While it is open, no other file can get its inode number and look the same
	defer func() { _ = placeholder.Close() }()
	isReserved := func() bool {
		info, err := os.Lstat(target)
		return err == nil && os.SameFile(info, reserved)
	}
	defer func() {
		if err != nil && isReserved() {
			err = withCleanup(err, os.Remove(target))
		}
	}()

	tmp, err := createTemp(target + ".tmp-*")
	if err != nil {
		return 0, err
	}
	defer func() { err = withCleanup(err, tmp.discard()) }()

	err = do("copy", func() error {
		_, err := c.ExecContext(ctx, "VACUUM INTO ?", tmp.Name())
		return err
	})
	if err != nil {
		return 0, err
	}
	if err := do("check copy", func() error { return checkCopy(ctx, tmp.Name(), check) }); err != nil {
		return 0, err
	}
	if err := do("sync copy", tmp.Sync); err != nil {
		return 0, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return 0, err
	}

	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if now, err := os.Lstat(target); err != nil || !os.SameFile(now, reserved) || now.Size() != 0 {
		return 0, fmt.Errorf("another program changed %s meanwhile", target)
	}
	if err := do("rename copy", func() error { return tmp.rename(target) }); err != nil {
		return 0, err
	}
	reserved = info
	return info.Size(), do("sync copy directory", func() error { return syncDir(filepath.Dir(target)) })
}

// checkCopy checks a copy that nothing else uses.
func checkCopy(ctx context.Context, file string, check func(*conn) error) error {
	c, err := openCopy(ctx, file)
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.checkIntegrity(ctx); err != nil {
		return err
	}
	if check == nil {
		return nil
	}
	return check(c)
}

// isDamage reports whether an error means that a database is damaged, or is none.
func isDamage(err error) bool {
	code := primaryCode(err)
	return code == sqlitelib.SQLITE_CORRUPT || code == sqlitelib.SQLITE_NOTADB || errors.Is(err, errDamaged)
}

// withCleanup adds an error of removing files to err.
func withCleanup(err, cleanup error) error {
	if cleanup == nil || errors.Is(cleanup, fs.ErrNotExist) {
		return err
	}
	if err == nil {
		return cleanup
	}
	return fmt.Errorf("%w; %w", err, cleanup)
}

// tempFile is a new file that gets its final name once it is complete.
type tempFile struct {
	*os.File
	renamed bool
}

// createTemp creates a file that only its owner can read, whatever the umask. The
// last * of the path is replaced by random text.
func createTemp(path string) (*tempFile, error) {
	var t *tempFile
	err := do("create temporary file", func() error {
		f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path))
		if err != nil {
			return err
		}
		t = &tempFile{File: f}
		if err := f.Chmod(0o600); err != nil {
			return withCleanup(err, t.discard())
		}
		return nil
	})
	return t, err
}

// fill writes the contents of another file to the file.
func (t *tempFile) fill(ctx context.Context, from io.Reader) error {
	_, err := io.Copy(t, contextReader{ctx, from})
	return err
}

// rename gives the file its final name, and replaces what has it.
func (t *tempFile) rename(target string) error {
	info, err := t.Stat()
	if err != nil {
		return err
	}
	if now, err := os.Lstat(t.Name()); err != nil || !os.SameFile(info, now) {
		return fmt.Errorf("another program replaced %s", t.Name())
	}
	if err := os.Rename(t.Name(), target); err != nil {
		return err
	}
	t.renamed = true
	return nil
}

// link gives the file its final name, which must not exist, and keeps the
// temporary one until discard.
func (t *tempFile) link(target string) error {
	info, err := t.Stat()
	if err != nil {
		return err
	}
	if now, err := os.Lstat(t.Name()); err != nil || !os.SameFile(info, now) {
		return fmt.Errorf("another program replaced %s", t.Name())
	}
	err = hardLink(t.Name(), target)
	if noLinks(err) {
		if err := missing(target); err != nil {
			return err
		}
		return t.rename(target)
	}
	return err
}

// hardLink can be replaced in tests.
var hardLink = os.Link

// noLinks reports whether an error means that a file system has no hard links.
func noLinks(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS)
}

// missing returns an error if there is a file.
func missing(path string) error {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return &fs.PathError{Op: "create", Path: path, Err: fs.ErrExist}
}

// discard closes the file and removes its temporary name, with what SQLite leaves
// next to it if the disk is full.
func (t *tempFile) discard() error {
	err := t.Close()
	for _, suffix := range FileSuffixes {
		if suffix != "" || !t.renamed {
			err = withCleanup(err, os.Remove(t.Name()+suffix))
		}
	}
	return err
}

// contextReader stops reading when its context ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// syncDir makes sure that a rename in a directory survives a power failure. Some
// file systems do not support it, and it needs permission to read the directory.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrPermission) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	err = f.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}

// checkIntegrity returns an error if SQLite finds a mistake in the database.
func (c *conn) checkIntegrity(ctx context.Context) error {
	var result string
	if err := c.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("%w: %q", errDamaged, result)
	}
	return nil
}

type table struct {
	columns []column
	indexes map[string]index
}

type column struct {
	name     string // In lower case, since SQLite ignores the case
	computed bool
}

type index struct {
	definition string
	constraint bool // Belongs to a primary key or UNIQUE, and was not created alone
}

// isTable is the condition for rows of sqlite_master that are tables, and neither
// virtual tables nor something else that only has their type.
const isTable = "(type = 'table' AND rootpage > 0 AND sql LIKE 'CREATE TABLE%')"

// schema returns the tables by their name in lower case, without those of SQLite
// itself. It runs nothing that a view or virtual table defines.
func (c *conn) schema(ctx context.Context) (map[string]*table, error) {
	schema := map[string]*table{}
	err := c.each(ctx, `
		SELECT lower(name) FROM sqlite_master
		WHERE `+isTable+` AND lower(substr(name, 1, 7)) != 'sqlite_'
	`, nil, func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		schema[name] = &table{indexes: map[string]index{}}
		return err
	})
	if err != nil {
		return nil, err
	}
	for name, t := range schema {
		err := c.each(ctx, `SELECT lower(name), hidden != 0 FROM pragma_table_xinfo(?)`, []any{name}, func(rows *sql.Rows) error {
			var c column
			err := rows.Scan(&c.name, &c.computed)
			t.columns = append(t.columns, c)
			return err
		})
		if err != nil {
			return nil, err
		}
		err = c.each(ctx, `
			SELECT lower(l.name), l.origin != 'c', concat_ws(' ', l."unique", l.partial, (
				SELECT group_concat(concat_ws(' ', lower(COALESCE(x.name, '(expression)')), x.desc, lower(x.coll)), ', ' ORDER BY x.seqno)
				FROM pragma_index_xinfo(l.name) x WHERE x.key
			)) FROM pragma_index_list(?) l
		`, []any{name}, func(rows *sql.Rows) error {
			var name string
			var i index
			err := rows.Scan(&name, &i.constraint, &i.definition)
			t.indexes[name] = i
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return schema, nil
}

// each calls scan for each row of a query.
func (c *conn) each(ctx context.Context, query string, args []any, scan func(rows *sql.Rows) error) error {
	rows, err := c.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// restorable returns what is in the database, or an error if a restore would refuse
// it. It does not include SQLite's check.
func (c *conn) restorable(ctx context.Context) (*Contents, error) {
	if err := c.requireArvm(ctx); err != nil {
		return nil, err
	}
	return c.contents(ctx)
}

// requireArvm returns an error if the database is not one that a restore accepts:
// it needs the tables of arvm, and nothing that this version of arvm does not know.
// Tables, columns and indexes of older versions can be missing, since the next
// start adds them.
func (c *conn) requireArvm(ctx context.Context) error {
	schema, err := c.schema(ctx)
	if err != nil {
		return err
	}
	for _, name := range requiredTables {
		if schema[name] == nil {
			return fmt.Errorf("it is not a database of arvm, since it has no table %q", name)
		}
	}
	if err := c.requireOnlyTables(ctx); err != nil {
		return err
	}
	known, err := currentSchema(ctx)
	if err != nil {
		return fmt.Errorf("failed to find out the tables of this version: %w", err)
	}

	// The order is always the same, so that the error is too
	for _, name := range slices.Sorted(maps.Keys(schema)) {
		t, want := schema[name], known[name]
		if want == nil {
			return unknownError(fmt.Sprintf("its table %q", name), "DROP TABLE %s", name)
		}
		for _, i := range slices.Sorted(maps.Keys(t.indexes)) {
			got := t.indexes[i]
			if got == want.indexes[i] {
				continue
			}
			what := fmt.Sprintf("the index %q of its table %q", i, name)
			if got.constraint {
				return unknownError(what, "") // It is a part of the table
			}
			return unknownError(what, "DROP INDEX %s", i)
		}
		for _, column := range t.columns {
			if !slices.Contains(want.columns, column) {
				kind := "column"
				if column.computed {
					kind = "computed column"
				}
				return unknownError(fmt.Sprintf("the %s %q of its table %q", kind, column.name, name),
					"ALTER TABLE %s DROP COLUMN %s", name, column.name)
			}
		}
		for i, index := range want.indexes {
			// The next start cannot add these
			if _, found := t.indexes[i]; index.constraint && !found {
				return fmt.Errorf("it is from another program, since its table %q has no index %q", name, i)
			}
		}
	}
	return nil
}

// requireOnlyTables returns an error if the database has something that is neither
// a table nor an index, such as a trigger or a virtual table. No version of arvm
// creates that, so the name does not matter, also not one that SQLite reserves for
// itself.
func (c *conn) requireOnlyTables(ctx context.Context) error {
	var kind, name string
	err := c.QueryRowContext(ctx, `
		SELECT COALESCE(iif(type = 'table', 'virtual table', type), ''), COALESCE(name, '') FROM sqlite_master
		WHERE (type = 'index' OR `+isTable+`) IS NOT TRUE LIMIT 1
	`).Scan(&kind, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	statement := map[string]string{"virtual table": "DROP TABLE %s", "view": "DROP VIEW %s", "trigger": "DROP TRIGGER %s"}[kind]
	if statement == "" {
		kind = "entry" // The type can be any text
	}
	return unknownError(fmt.Sprintf("its %s %q", kind, name), statement, name)
}

// unknownError says that this version of arvm does not know something in a
// database, and how to remove it with an SQL statement for the names. The
// statement is empty if there is none.
func unknownError(what, statement string, names ...string) error {
	err := fmt.Errorf("it is from a newer version of arvm or another program, since this version does not know %s", what)
	if statement == "" {
		return err
	}
	quoted := make([]any, len(names))
	for i, name := range names {
		if !harmless(name) {
			return fmt.Errorf("%w. If it is not from a newer version, %s", err, removeAdvice)
		}
		quoted[i] = `"` + name + `"`
	}
	return fmt.Errorf("%w. If it is not from a newer version, %s: %s;", err, statementAdvice, fmt.Sprintf(statement, quoted...))
}

const (
	// removeAdvice is for something whose name should not be in a statement.
	removeAdvice = "stop the server and remove it with sqlite3, in the file itself or in a copy of it"
	// statementAdvice comes before an SQL statement.
	statementAdvice = "stop the server, open the file or a copy of it with sqlite3, and enter this at its prompt"
)

// harmless reports whether a name from a database can be in a statement that people
// copy. It only has letters, digits and underscores. So it is shown as it is, a shell
// does not change it, and SQLite reads it as the same name or fails if a shell
// removed its quotes.
func harmless(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
}

// currentSchema returns the schema of a new database.
func currentSchema(ctx context.Context) (map[string]*table, error) {
	s, err := New(":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { _ = s.Close() }()
	// Each connection has its own database in memory, and the pool only has one
	c, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	return (&conn{Conn: c}).schema(ctx)
}

// contents reads what is in the database. It only uses columns that all versions
// have.
func (c *conn) contents(ctx context.Context) (*Contents, error) {
	contents := &Contents{}
	var newest sql.NullString
	err := c.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM jobs), (
			SELECT strftime('%Y-%m-%dT%H:%M:%SZ', t) FROM (
				SELECT created_at AS t FROM runners UNION ALL SELECT updated_at FROM runners
				UNION ALL SELECT queued_at FROM jobs UNION ALL SELECT assigned_at FROM jobs
				UNION ALL SELECT started_at FROM jobs UNION ALL SELECT completed_at FROM jobs
				UNION ALL SELECT created_at FROM api_tokens UNION ALL SELECT last_used_at FROM api_tokens
				UNION ALL SELECT timestamp FROM events
			) ORDER BY julianday(t) DESC LIMIT 1
		)
	`).Scan(&contents.Jobs, &newest)
	if err != nil {
		return nil, err
	}
	if newest.Valid {
		if contents.Newest, err = time.Parse(time.RFC3339, newest.String); err != nil {
			return nil, err
		}
	}

	runners, err := c.runners(ctx)
	if err != nil {
		return nil, err
	}
	contents.Runners = len(runners)
	contents.runners = make(map[string]*Runner, len(runners))
	for _, r := range runners {
		contents.runners[r.ID] = r
	}

	if contents.valid, contents.Tokens, err = c.validTokens(ctx); err != nil {
		return nil, err
	}
	contents.ValidTokens = len(contents.valid)
	return contents, c.poolStates(ctx, contents)
}

// poolStates reads whether arvm is paused, and which pools a command enabled or
// disabled. The tables for that are missing in databases of older versions.
func (c *conn) poolStates(ctx context.Context, contents *Contents) error {
	schema, err := c.schema(ctx)
	if err != nil {
		return err
	}
	if schema["settings"] != nil {
		if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM settings WHERE key = ?)`, SettingPausedSince).Scan(&contents.Paused); err != nil {
			return err
		}
	}
	if schema["pools"] == nil {
		return nil
	}
	return c.each(ctx, `SELECT name, enabled FROM pools ORDER BY name`, nil, func(rows *sql.Rows) error {
		var name string
		var enabled bool
		if err := rows.Scan(&name, &enabled); err != nil {
			return err
		}
		if enabled {
			contents.EnabledPools = append(contents.EnabledPools, name)
		} else {
			contents.DisabledPools = append(contents.DisabledPools, name)
		}
		return nil
	})
}

// validTokens returns the IDs of the tokens that are neither revoked nor expired,
// and the number of all tokens. It returns an error if an ID is not a UUID as arvm
// writes it, since such a token could not be found by its ID, for example to
// revoke it.
func (c *conn) validTokens(ctx context.Context) (valid map[string]bool, all int, err error) {
	valid = map[string]bool{}
	err = c.each(ctx, `
		SELECT iif(typeof(id) = 'text', id, ''), quote(id), quote(CAST(id AS BLOB)), revoked, expires_at FROM api_tokens
	`, nil, func(rows *sql.Rows) error {
		var t Token
		var literal, bytes string
		if err := rows.Scan(&t.ID, &literal, &bytes, &t.Revoked, &t.ExpiresAt); err != nil {
			return err
		}
		if id, err := uuid.Parse(t.ID); err != nil || id.String() != t.ID {
			shown := literal
			if strings.HasPrefix(literal, "'") {
				// The hexadecimal value has all of the text, also after a NUL character. If
				// a shell removes its quotes, SQLite finds no such column and fails.
				shown, literal = strconv.Quote(t.ID), "CAST("+bytes+" AS TEXT)"
			}
			return fmt.Errorf("the ID %s of one of its API tokens is not a UUID. To delete the token, %s: DELETE FROM api_tokens WHERE id COLLATE BINARY IS %s;", shown, statementAdvice, literal)
		}
		all++
		if !t.Revoked && !t.Expired() {
			valid[t.ID] = true
		}
		return nil
	})
	return valid, all, err
}

// revokedTokens returns the IDs of the tokens that were revoked.
func (c *conn) revokedTokens(ctx context.Context) (ids []string, err error) {
	err = c.each(ctx, `SELECT id FROM api_tokens WHERE revoked`, nil, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	})
	return ids, err
}

// runners returns the ID, name, backend, instance, ID at the provider and state of
// each runner, by name.
func (c *conn) runners(ctx context.Context) (runners []*Runner, err error) {
	err = c.each(ctx, `
		SELECT id, name, backend_type, instance_id, github_runner_id, state FROM runners ORDER BY name
	`, nil, func(rows *sql.Rows) error {
		r := &Runner{}
		err := rows.Scan(&r.ID, &r.Name, &r.BackendType, &r.InstanceID, &r.GitHubRunnerID, &r.State)
		runners = append(runners, r)
		return err
	})
	return runners, err
}

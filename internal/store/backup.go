package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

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

	runnerIDs map[string]bool
}

// DatabaseFile returns the file that SQLite opens for a database path, without
// options and symbolic links.
func DatabaseFile(path string) (string, error) {
	file, err := databaseFile(path)
	if err != nil {
		return "", err
	}
	if file == "" {
		return "", errors.New("the database is only in memory, so it has no file")
	}
	return filepath.Abs(file)
}

// Backup writes a copy of the database file at path to target, which must not
// exist. A server can use the database meanwhile, and nothing in it changes.
// After an error, there is no target. If staged is set, SQLite writes to the
// system's temporary directory first. That is needed as root if another user can
// change the directory of target, and could otherwise redirect what is written.
func Backup(ctx context.Context, path, target string, staged bool) (contents *Contents, size int64, err error) {
	path, target, err = absolute(path, target)
	if err != nil {
		return nil, 0, err
	}
	if belongsTo(target, path) {
		return nil, 0, fmt.Errorf("%s is a name that arvm needs for the database, so choose another one", target)
	}
	c, err := openConn(ctx, path, "mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, 0, readError(path, err)
	}
	defer c.close()

	size, err = c.copyTo(ctx, target, staged, nil, func(copied *conn) (err error) {
		if err := copied.requireTables(ctx); err != nil {
			return fmt.Errorf("%s is not a database of arvm: %w", path, err)
		}
		contents, err = copied.contents(ctx)
		return err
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
// next to the database at path.
func belongsTo(file, path string) bool {
	suffix, ok := strings.CutPrefix(filepath.Base(file), filepath.Base(path))
	if !ok || suffix != ".lock" && !slices.Contains(FileSuffixes, suffix) {
		return false
	}
	a, errA := os.Stat(filepath.Dir(file))
	b, errB := os.Stat(filepath.Dir(path))
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// readError adds what to do to errors about permissions.
func readError(path string, err error) error {
	switch primaryCode(err) {
	case sqlitelib.SQLITE_CANTOPEN, sqlitelib.SQLITE_READONLY, sqlitelib.SQLITE_PERM:
		return fmt.Errorf("failed to read %s, which may need the user that runs the server: %w", path, err)
	}
	return err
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
		db.Close()
		return nil, err
	}
	return &conn{c, db}, nil
}

// openCopy opens a file that nothing else uses. SQLite creates no files next to
// it, and does not trust what it contains.
func openCopy(ctx context.Context, path string) (*conn, error) {
	return openConn(ctx, path, "mode=ro&immutable=1&_defensive=1&_pragma=trusted_schema(0)")
}

// close can be called more than once.
func (c *conn) close() {
	c.Conn.Close()
	c.db.Close()
}

// version returns a number that changes when another connection changes the
// database. Only numbers from the same connection can be compared.
func (c *conn) version(ctx context.Context) (n int64, err error) {
	err = c.QueryRowContext(ctx, "PRAGMA data_version").Scan(&n)
	return n, err
}

// copyTo writes a consistent copy of the database to target, which must not
// exist, with mode 0600. The copy gets its name once it is complete and passed
// SQLite's check and the given one. own can change the owner of the file.
func (c *conn) copyTo(ctx context.Context, target string, staged bool, own func(*os.File) error, check func(*conn) error) (size int64, err error) {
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
	defer placeholder.Close()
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

	file := tmp.Name()
	if staged {
		dir, err := os.MkdirTemp("", "arvm-backup-")
		if err != nil {
			return 0, err
		}
		defer os.RemoveAll(dir)
		file = filepath.Join(dir, "copy")
	}
	err = do("copy", func() error {
		_, err := c.ExecContext(ctx, "VACUUM INTO ?", file)
		return err
	})
	if err != nil {
		if staged {
			err = fmt.Errorf("failed to write to %s, set TMPDIR to use another directory: %w", filepath.Dir(file), err)
		}
		return 0, err
	}
	if err := do("check copy", func() error { return checkCopy(ctx, file, check) }); err != nil {
		return 0, err
	}
	if staged {
		if err := do("copy staged", func() error { return tmp.fill(ctx, file) }); err != nil {
			return 0, err
		}
	}
	if own != nil {
		if err := do("own copy", func() error { return own(tmp.File) }); err != nil {
			return 0, err
		}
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
func (t *tempFile) fill(ctx context.Context, from string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(t, contextReader{ctx, f})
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

// discard closes the file, and removes it unless it was renamed.
func (t *tempFile) discard() error {
	t.Close()
	if t.renamed {
		return nil
	}
	return os.Remove(t.Name())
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
	defer f.Close()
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

// schema returns the columns of each table, view and trigger. Names are in lower
// case, since SQLite ignores the case.
func (c *conn) schema(ctx context.Context) (map[string][]string, error) {
	rows, err := c.QueryContext(ctx, `
		SELECT lower(m.name), lower(COALESCE(c.name, '')) FROM sqlite_master m
		LEFT JOIN pragma_table_xinfo(m.name) c ON m.type != 'trigger'
		WHERE m.type != 'index' AND lower(substr(m.name, 1, 7)) != 'sqlite_'
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	schema := map[string][]string{}
	for rows.Next() {
		var name, column string
		if err := rows.Scan(&name, &column); err != nil {
			return nil, err
		}
		schema[name] = append(schema[name], column)
	}
	return schema, rows.Err()
}

func (c *conn) requireTables(ctx context.Context) error {
	schema, err := c.schema(ctx)
	if err != nil {
		return err
	}
	for _, table := range requiredTables {
		if schema[table] == nil {
			return fmt.Errorf("it has no table %q", table)
		}
	}
	return nil
}

// requireKnownSchema returns an error if the database has something that this
// version of arvm does not know.
func (c *conn) requireKnownSchema(ctx context.Context) error {
	known, err := currentSchema(ctx)
	if err != nil {
		return fmt.Errorf("failed to find out the tables of this version: %w", err)
	}
	schema, err := c.schema(ctx)
	if err != nil {
		return err
	}
	const newer = "it is from a newer version of arvm or another program, since this version does not know"
	for table, columns := range schema {
		if known[table] == nil {
			return fmt.Errorf("%s its table %q", newer, table)
		}
		for _, column := range columns {
			if !slices.Contains(known[table], column) {
				return fmt.Errorf("%s the column %q of its table %q", newer, column, table)
			}
		}
	}
	return nil
}

// currentSchema returns the schema of a new database.
func currentSchema(ctx context.Context) (map[string][]string, error) {
	dir, err := os.MkdirTemp("", "arvm-schema-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	s, err := New(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	defer s.Close()
	c, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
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
	contents.runnerIDs = make(map[string]bool, len(runners))
	for _, r := range runners {
		contents.runnerIDs[r.ID] = true
	}

	// The same rules as for requests
	tokens, err := (&Store{db: c.db}).ListTokens()
	if err != nil {
		return nil, err
	}
	contents.Tokens = len(tokens)
	for _, t := range tokens {
		if !t.Revoked && !t.Expired() {
			contents.ValidTokens++
		}
	}
	return contents, nil
}

// runners returns the ID, name, backend, instance and state of each runner, by
// name.
func (c *conn) runners(ctx context.Context) ([]*Runner, error) {
	rows, err := c.QueryContext(ctx, `SELECT id, name, backend_type, instance_id, state FROM runners ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runners []*Runner
	for rows.Next() {
		r := &Runner{}
		if err := rows.Scan(&r.ID, &r.Name, &r.BackendType, &r.InstanceID, &r.State); err != nil {
			return nil, err
		}
		runners = append(runners, r)
	}
	return runners, rows.Err()
}

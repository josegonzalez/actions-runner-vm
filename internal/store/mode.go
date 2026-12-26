package store

import (
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// others are the rights of users who are neither the owner nor in the group of a file.
const others fs.FileMode = 0o007

// sqliteHeader is how every database file begins.
const sqliteHeader = "SQLite format 3\x00"

// openPrivate opens the database at path like New, after making its files private.
func openPrivate(path string) (*Store, error) {
	makePrivate(path)
	return New(path)
}

// makePrivate removes the rights of other users from the files of the database at path.
// The group keeps its rights, since someone may use them on purpose. It creates a missing
// database with mode 0600. SQLite gives its other files the same mode.
//
// Only the owner can change the mode, but everyone who may write to the database can use
// it, so it returns no error. If something else is wrong, opening the database shows it.
//
// This process must not have the database open, since closing a file also releases the
// locks that SQLite has on it.
func makePrivate(path string) {
	file, err := databaseFile(path)
	if err != nil || file == "" {
		return
	}
	switch openMode(path) {
	case "", "rwc":
		// This is an empty database for SQLite
		f, err := os.OpenFile(file, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_ = f.Chmod(0o600) // Whatever the umask
			_ = f.Close()
			return
		}
	case "memory":
		return
	}

	// Root must not change a file of another program that a link leads to
	if !removeOthers(file, isDatabase) {
		return
	}
	for _, suffix := range FileSuffixes[1:] {
		removeOthers(file+suffix, hasOneName)
	}
}

// openMode returns how the options of a database path say that SQLite opens the file.
func openMode(path string) string {
	_, options, _ := strings.Cut(path, "?")
	if !strings.HasPrefix(path, "file:") {
		return "" // SQLite does not get them
	}
	values, _ := url.ParseQuery(options)
	return values.Get("mode")
}

// removeOthers takes the rights of other users from a regular file, if it is the right
// one. It does not follow a link. It reports whether it is the right file.
func removeOthers(path string, isRight func(f *os.File) bool) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	if f, err = regularFile(f); err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if !isRight(f) {
		return false
	}
	if info, err := f.Stat(); err == nil && info.Mode()&others != 0 {
		_ = f.Chmod(info.Mode() &^ others)
	}
	return true
}

// isDatabase reports whether a file is a database, or empty like a new one.
func isDatabase(f *os.File) bool {
	header := make([]byte, len(sqliteHeader))
	n, err := io.ReadFull(f, header)
	return n == 0 && errors.Is(err, io.EOF) || string(header) == sqliteHeader
}

// hasOneName reports whether there are no hard links to a file, as SQLite creates none.
func hasOneName(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

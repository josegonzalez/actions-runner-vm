package doctor

import (
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// absolute returns an absolute path. Unlike filepath.Abs, it keeps every part of
// the path, since the parent of a link is not the directory that has the link.
func absolute(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	dir, err := os.Getwd()
	if err != nil {
		return path
	}
	return strings.TrimSuffix(dir, "/") + "/" + path
}

// dirOf returns the directory of a file, with every part of its path.
func dirOf(file string) string {
	dir, _ := filepath.Split(file)
	if short := strings.TrimRight(dir, "/"); short != "" {
		return short
	}
	return dir
}

// isLink reports whether a path itself is a symbolic link.
func isLink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

// isPlain reports whether info is of a regular file with a single name.
func isPlain(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && st.Nlink == 1
}

// uidOf returns the owner of a file.
func uidOf(info fs.FileInfo) int {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return -1
	}
	return int(st.Uid)
}

// me returns the user that runs the checks, for commands such as chown.
func (d *doctor) me() string {
	name, _ := userName(d.Euid())
	return name
}

// userName returns the name of a user, or the number if there is none.
func userName(uid int) (name string, found bool) {
	id := strconv.Itoa(uid)
	if u, err := user.LookupId(id); err == nil && u.Username != "" {
		return u.Username, true
	}
	return id, false
}

// who describes a user in a text.
func who(uid int) string {
	name, found := userName(uid)
	if !found {
		return "user " + name
	}
	return name
}

// sudoName returns a user for sudo -u, which takes a number only after a #.
func sudoName(uid int) string {
	name, found := userName(uid)
	if !found {
		return "#" + name
	}
	return name
}

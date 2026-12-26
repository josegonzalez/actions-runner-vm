// Package diskspace tells how full a file system is.
package diskspace

import "syscall"

// Free returns how many bytes this user can still write to the file system of a directory.
func Free(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

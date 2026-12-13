//go:build linux

package engine

import "golang.org/x/sys/unix"

// readOnlyFilesystem reports whether path is on a filesystem mounted
// read-only. SQLite Online Backup skips such a source: nothing can be writing
// it, so its raw files are already consistent, and a WAL database there
// cannot be opened without write access to its -shm.
func readOnlyFilesystem(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	return st.Flags&unix.ST_RDONLY != 0
}

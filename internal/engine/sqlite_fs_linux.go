//go:build linux

package engine

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// sqliteFDDir lists the process's open descriptors as links to the files
// they hold. sqliteOpenGuard reads it to confirm which file SQLite opened.
const sqliteFDDir = "/proc/self/fd"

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

// ramBackedFilesystem reports whether path is on tmpfs or ramfs, where a
// staged snapshot would take memory from the host and its running apps.
func ramBackedFilesystem(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	return st.Type == unix.TMPFS_MAGIC || st.Type == unix.RAMFS_MAGIC
}

// resolveSQLiteFile stats rel beneath root without following a symbolic
// link at any component and without leaving root, in one openat2 call, so a
// directory swapped for a link mid-walk cannot redirect it. Kernels without
// openat2 (before 5.6) fall back to a per-component walk.
func resolveSQLiteFile(root, rel string) (os.FileInfo, error) {
	dirFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	defer unix.Close(dirFD)
	fd, err := unix.Openat2(dirFD, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if errors.Is(err, unix.ENOSYS) {
		return resolveSQLiteFileByComponent(root, rel)
	}
	if err != nil {
		return nil, &os.PathError{Op: "openat2", Path: rel, Err: err}
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "openat2", Path: rel, Err: errNotRegularSQLite}
	}
	return info, nil
}

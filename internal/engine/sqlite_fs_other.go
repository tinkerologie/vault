//go:build !linux

package engine

import "os"

// sqliteFDDir is empty off Linux: there is no /proc/self/fd, so
// sqliteOpenGuard relies on its before/after path checks alone.
const sqliteFDDir = ""

// readOnlyFilesystem is Linux-only (Unraid); elsewhere no source is treated
// as read-only.
func readOnlyFilesystem(string) bool { return false }

// ramBackedFilesystem is Linux-only (Unraid); elsewhere no staging directory
// is treated as RAM-backed.
func ramBackedFilesystem(string) bool { return false }

// resolveSQLiteFile stats rel beneath root one component at a time, refusing
// a symbolic link at any of them.
func resolveSQLiteFile(root, rel string) (os.FileInfo, error) {
	return resolveSQLiteFileByComponent(root, rel)
}

//go:build unix

package tempdir

import (
	"os"
	"syscall"
)

// ownedByDaemon reports whether info belongs to the user this process runs as.
func ownedByDaemon(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// ownerUID returns the owner of a file, where the platform records one.
func ownerUID(info os.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

//go:build !unix

package tempdir

import "os"

// ownedByDaemon has no ownership model to check off unix.
func ownedByDaemon(os.FileInfo) bool { return true }

// ownerUID is unknown off Unix; the mode checks still apply.
func ownerUID(os.FileInfo) (int, bool) { return 0, false }

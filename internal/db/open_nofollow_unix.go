//go:build unix

package db

import (
	"os"
	"syscall"
)

// openNoFollowFile opens p without following a symlink at the final component.
// Callers must validate p via openFileValidated first.
func openNoFollowFile(p string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(p, flag|syscall.O_NOFOLLOW, perm) // #nosec G304 -- validated by openFileValidated
}

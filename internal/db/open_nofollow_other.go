//go:build !unix

package db

import (
	"fmt"
	"os"
)

// openNoFollowFile rejects a symlink at the final component and opens p on
// platforms without O_NOFOLLOW. Callers must validate p via openFileValidated first.
func openNoFollowFile(p string, flag int, perm os.FileMode) (*os.File, error) {
	if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to follow symlink %q", p)
	}
	return os.OpenFile(p, flag, perm) // #nosec G304 -- validated by openFileValidated
}

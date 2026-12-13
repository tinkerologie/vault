//go:build linux

package snapresume

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// mountInfoPath is the kernel's per-process mount table.
const mountInfoPath = "/proc/self/mountinfo"

// maxXattrBytes bounds an xattr value; system.LOCATIONS lists disk names.
const maxXattrBytes = 4096

type linuxSystem struct{ osCommon }

// DefaultSystem returns the System backed by the running kernel.
func DefaultSystem() System { return linuxSystem{} }

func (linuxSystem) Stat(p string) (FileID, error) {
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		return FileID{}, &os.PathError{Op: "stat", Path: p, Err: err}
	}
	return FileID{Dev: st.Dev, Ino: st.Ino, IsDir: st.Mode&unix.S_IFMT == unix.S_IFDIR}, nil
}

func (linuxSystem) FSMagic(p string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(p, &st); err != nil {
		return 0, &os.PathError{Op: "statfs", Path: p, Err: err}
	}
	return int64(st.Type), nil // #nosec G115 -- f_type is a magic number, not a size
}

func (linuxSystem) Getxattr(p, name string) ([]byte, error) {
	buf := make([]byte, maxXattrBytes)
	n, err := unix.Getxattr(p, name, buf)
	if err != nil {
		if errors.Is(err, unix.ERANGE) {
			return nil, fmt.Errorf("%s on %s exceeds %d bytes", name, p, maxXattrBytes)
		}
		return nil, &os.PathError{Op: "getxattr", Path: p, Err: err}
	}
	return buf[:n], nil
}

func (linuxSystem) MountInfo() ([]Mount, error) {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseMountInfo(f)
}

//go:build linux

package snapresume

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unsafe"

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
	return st.Type, nil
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

// btrfs ioctls from include/uapi/linux/btrfs.h (magic 0x94):
// BTRFS_IOC_SNAP_DESTROY = _IOW(0x94, 15, struct btrfs_ioctl_vol_args) and
// BTRFS_IOC_SUBVOL_GETFLAGS = _IOR(0x94, 25, __u64).
const (
	btrfsIocSnapDestroy   = 0x5000940f
	btrfsIocSubvolGetflag = 0x80089419
	btrfsSubvolRdonly     = 1 << 1
	// btrfsVolArgsSize is sizeof(struct btrfs_ioctl_vol_args): an __s64 fd
	// followed by name[BTRFS_PATH_NAME_MAX + 1].
	btrfsVolArgsSize = 4096
)

func (linuxSystem) DeleteSubvolume(dir, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") || len(name) >= btrfsVolArgsSize-8 {
		return fmt.Errorf("refusing to delete subvolume %q: not a single path component", name)
	}
	// Hold the parent open without following a symlink anywhere in dir.
	dfd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer func() { _ = unix.Close(dfd) }()
	full := dir + "/" + name
	cfd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: full, Err: err}
	}
	defer func() { _ = unix.Close(cfd) }()
	var st unix.Stat_t
	if err := unix.Fstat(cfd, &st); err != nil {
		return &os.PathError{Op: "fstat", Path: full, Err: err}
	}
	var sfs unix.Statfs_t
	if err := unix.Fstatfs(cfd, &sfs); err != nil {
		return &os.PathError{Op: "fstatfs", Path: full, Err: err}
	}
	if sfs.Type != btrfsSuperMagic || st.Ino != btrfsSubvolumeRootIno {
		return fmt.Errorf("refusing to delete %s: not a btrfs subvolume", full)
	}
	var flags uint64
	// #nosec G103 -- BTRFS_IOC_SUBVOL_GETFLAGS writes one __u64 into flags
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(cfd), btrfsIocSubvolGetflag, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		return &os.PathError{Op: "getflags", Path: full, Err: errno}
	}
	if flags&btrfsSubvolRdonly == 0 {
		return fmt.Errorf("refusing to delete %s: not a read-only snapshot", full)
	}
	// Each subvolume has its own st_dev: the name must still be the
	// subvolume just checked.
	var again unix.Stat_t
	if err := unix.Fstatat(dfd, name, &again, unix.AT_SYMLINK_NOFOLLOW); err != nil || again.Dev != st.Dev || again.Ino != st.Ino {
		return fmt.Errorf("refusing to delete %s: it changed while being checked", full)
	}
	var args [btrfsVolArgsSize]byte
	copy(args[8:], name)
	// #nosec G103 -- BTRFS_IOC_SNAP_DESTROY reads struct btrfs_ioctl_vol_args (4096 bytes) from args
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(dfd), btrfsIocSnapDestroy, uintptr(unsafe.Pointer(&args[0]))); errno != 0 {
		return &os.PathError{Op: "btrfs snap destroy", Path: full, Err: errno}
	}
	return nil
}

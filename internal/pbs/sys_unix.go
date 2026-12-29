//go:build unix

package pbs

import (
	"io/fs"
	"os"
	"path"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// inode identifies a file, to find hard links.
type inode struct{ dev, ino uint64 }

func unixStat(info fs.FileInfo) (uid, gid uint32, id inode, links uint64) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, inode{}, 0
	}
	// The field types differ between platforms.
	return st.Uid, st.Gid, inode{uint64(st.Dev), uint64(st.Ino)}, uint64(st.Nlink) //nolint:unconvert
}

// canChown reports whether this process may give files to other owners.
func canChown() bool { return os.Geteuid() == 0 }

// setLinkTime sets the time of a symbolic link itself.
func setLinkTime(root *os.Root, p string, t time.Time) error {
	dir, err := root.Open(path.Dir(p))
	if err != nil {
		return err
	}
	defer dir.Close()
	ts, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	return unix.UtimesNanoAt(int(dir.Fd()), path.Base(p), []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

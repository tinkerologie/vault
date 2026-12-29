//go:build unix

package pbs_test

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// owner is empty without root rights: a restore then keeps the current user.
func owner(info fs.FileInfo) string {
	if os.Geteuid() != 0 {
		return ""
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
}

func fileID(info fs.FileInfo) (id any, links uint64) {
	st := info.Sys().(*syscall.Stat_t)
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, uint64(st.Nlink)
}

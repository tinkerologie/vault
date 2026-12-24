//go:build unix

package runner

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func linkTestOwner(info os.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
}

// setLinkTestGroup gives the link itself a group other than the one new files
// get. Without a second group (or root) the owner check is weaker, not wrong.
func setLinkTestGroup(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	current := int(info.Sys().(*syscall.Stat_t).Gid)
	groups, _ := os.Getgroups()
	if os.Geteuid() == 0 {
		groups = append(groups, 100)
	}
	for _, gid := range groups {
		if gid != current && os.Lchown(path, -1, gid) == nil {
			return
		}
	}
	t.Log("no second group: the link keeps its default owner")
}

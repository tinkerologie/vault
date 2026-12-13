//go:build linux

package flash

import "syscall"

// deviceOf returns the device a path lives on. A variable for tests.
var deviceOf = func(p string) (uint64, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err != nil {
		return 0, false
	}
	return st.Dev, true
}

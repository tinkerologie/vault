//go:build unix

package flash

import (
	"os"
	"syscall"
)

// deviceOf returns the device a path lives on. A variable for tests.
var deviceOf = func(p string) (uint64, bool) {
	info, err := os.Stat(p)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true // #nosec G115 -- device numbers are non-negative
}

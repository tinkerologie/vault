//go:build linux

package flash

import (
	"path/filepath"
	"testing"
)

func TestDeviceOfReadsTheRealDevice(t *testing.T) {
	if _, ok := deviceOf(t.TempDir()); !ok {
		t.Error("deviceOf an existing directory failed")
	}
	if _, ok := deviceOf(filepath.Join(t.TempDir(), "missing")); ok {
		t.Error("deviceOf a missing path succeeded")
	}
}

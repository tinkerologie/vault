//go:build linux

package fsstat

import (
	"math"
	"testing"
)

func TestLinuxStatfsToInfo(t *testing.T) {
	info, err := linuxStatfsToInfo("/boot", msdosSuperMagic, 4096, 1000)
	if err != nil {
		t.Fatalf("linuxStatfsToInfo: %v", err)
	}
	if !info.IsFAT || info.FSType != "vfat/msdos" || info.FreeBytes != 4096000 {
		t.Fatalf("got %+v, want IsFAT=true FSType=vfat/msdos FreeBytes=4096000", info)
	}

	nonFAT, err := linuxStatfsToInfo("/mnt/cache", 0x9123683e, 4096, 2000)
	if err != nil {
		t.Fatalf("linuxStatfsToInfo non-FAT: %v", err)
	}
	if nonFAT.IsFAT || nonFAT.FSType != "" || nonFAT.FreeBytes != 8192000 {
		t.Fatalf("got %+v, want IsFAT=false FreeBytes=8192000", nonFAT)
	}

	overflow, err := linuxStatfsToInfo("/mnt/big", 0, 4096, math.MaxUint64)
	if err != nil {
		t.Fatalf("linuxStatfsToInfo overflow: %v", err)
	}
	if overflow.FreeBytes != math.MaxUint64 {
		t.Fatalf("FreeBytes = %d, want MaxUint64", overflow.FreeBytes)
	}

	if _, err := linuxStatfsToInfo("/bad", 0, 0, 10); err == nil {
		t.Fatal("expected error for zero block size")
	}
}

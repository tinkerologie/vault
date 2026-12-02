//go:build linux

package fsstat

import (
	"fmt"
	"math"
	"syscall"
)

// msdosSuperMagic is Linux's MSDOS_SUPER_MAGIC (0x4d44), reported by statfs
// for both vfat and msdos filesystems.
const msdosSuperMagic = 0x4d44

// StatFilesystem reports caller-available free space and whether path resides
// on a vfat/msdos filesystem subject to FAT32's 4 GiB - 1 single-file ceiling.
func StatFilesystem(path string) (FilesystemInfo, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return FilesystemInfo{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	return linuxStatfsToInfo(path, int64(s.Type), int64(s.Bsize), uint64(s.Bavail)) //nolint:unconvert // Type/Bsize/Bavail widths vary across Linux arches
}

func linuxStatfsToInfo(path string, fsType, bsize int64, bavail uint64) (FilesystemInfo, error) {
	if bsize <= 0 {
		return FilesystemInfo{}, fmt.Errorf("statfs %s: non-positive block size %d", path, bsize)
	}
	ubsize := uint64(bsize)
	var free uint64
	if bavail > math.MaxUint64/ubsize {
		free = math.MaxUint64
	} else {
		free = bavail * ubsize
	}
	isFAT := fsType == msdosSuperMagic
	var fsName string
	if isFAT {
		fsName = "vfat/msdos"
	}
	return FilesystemInfo{
		FreeBytes: free,
		IsFAT:     isFAT,
		FSType:    fsName,
	}, nil
}

//go:build !linux

package fsstat

// StatFilesystem reports caller-available free space via Stat. FAT/MSDOS
// filesystem magic detection is Linux-only; non-Linux platforms report IsFAT
// as false.
func StatFilesystem(path string) (FilesystemInfo, error) {
	u, err := Stat(path)
	if err != nil {
		return FilesystemInfo{}, err
	}
	return FilesystemInfo{
		FreeBytes: u.Free,
		IsFAT:     false,
	}, nil
}

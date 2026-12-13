//go:build !linux

package snapresume

// otherSystem is the non-Linux stub: no statfs magic, xattrs or mountinfo,
// so every mount is ineligible and backups stop and archive as before.
type otherSystem struct{ osCommon }

// DefaultSystem returns the stub System on non-Linux platforms.
func DefaultSystem() System { return otherSystem{} }

func (otherSystem) Stat(string) (FileID, error)             { return FileID{}, ErrUnsupported }
func (otherSystem) FSMagic(string) (int64, error)           { return 0, ErrUnsupported }
func (otherSystem) Getxattr(string, string) ([]byte, error) { return nil, ErrUnsupported }
func (otherSystem) MountInfo() ([]Mount, error)             { return nil, ErrUnsupported }
func (otherSystem) DeleteSubvolume(string, string) error    { return ErrUnsupported }

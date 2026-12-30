package mount

import (
	"errors"
)

// ErrFUSENotSupported is returned when attempting to mount FUSE on non-Linux platforms.
var ErrFUSENotSupported = errors.New("fuse: read-only mounts are only supported on Linux")

// RefusedError says why a Restore Point cannot be mounted: something about the
// backup or this server that a retry does not change (#1041). Reason is written
// for the person who asked and holds no path, address or credential.
type RefusedError struct {
	Reason string
	Err    error
}

func (e *RefusedError) Error() string {
	if e.Err == nil || e.Err.Error() == e.Reason {
		return "mount: " + e.Reason
	}
	return "mount: " + e.Reason + ": " + e.Err.Error()
}

func (e *RefusedError) Unwrap() error { return e.Err }

const (
	reasonClassic     = "Only deduplicated backups can be mounted. Restore this backup to a custom location to look at its files."
	reasonNoManifests = "This Restore Point has no files to mount."
	reasonNoFUSE      = "This server cannot start a FUSE mount. Check that /dev/fuse and fusermount3 are available. You can restore to a custom location instead."
)

// MountHandle controls an active FUSE mount.
type MountHandle interface {
	Unmount() error
	MountPath() string
}

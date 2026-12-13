package snapresume

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Filesystem magic numbers from statfs(2) f_type (linux/magic.h; ZFS's
// from zfs_vfsops). Defined here because golang.org/x/sys/unix has no
// constant for ZFS.
const (
	zfsSuperMagic   = 0x2fc12fc1
	btrfsSuperMagic = 0x9123683e
	fuseSuperMagic  = 0x65735546
)

// btrfsSubvolumeRootIno is the inode number of every btrfs subvolume root
// (BTRFS_FIRST_FREE_OBJECTID).
const btrfsSubvolumeRootIno = 256

// FileID identifies a path's inode.
type FileID struct {
	Dev   uint64
	Ino   uint64
	IsDir bool
}

// System is every operating-system call Snapshot-and-Resume makes. The
// production value talks to the kernel and the zfs/btrfs/mount binaries;
// tests substitute a fake so no real ZFS or btrfs is ever needed.
type System interface {
	EvalSymlinks(path string) (string, error)
	Stat(path string) (FileID, error)
	// FSMagic returns statfs(2) f_type for path.
	FSMagic(path string) (int64, error)
	// Getxattr reads one extended attribute in-process (no getfattr).
	Getxattr(path, name string) ([]byte, error)
	MountInfo() ([]Mount, error)
	// Run executes one of the fixed binaries (zfs, btrfs, mount, umount)
	// without a shell. A failure is a *CommandError carrying stderr.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	MkdirAll(path string, perm os.FileMode) error
	Remove(path string) error
	// DeleteSubvolume deletes the read-only btrfs subvolume name inside
	// dir. dir is opened without following any symlink and held open;
	// name is re-checked through that handle (a subvolume root, read-only,
	// not a symlink) and deleted by name in that same directory.
	DeleteSubvolume(dir, name string) error
}

// ErrUnsupported is returned by the non-Linux System for kernel calls that
// only Linux has; every mount is then ineligible and Vault falls back to
// stop-and-archive.
var ErrUnsupported = errors.New("snapshot-and-resume needs Linux")

// CommandError is a failed command with its stderr.
type CommandError struct {
	Name   string
	Args   []string
	Stderr string
	Err    error
}

func (e *CommandError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		return fmt.Sprintf("%s %s: %v", e.Name, strings.Join(e.Args, " "), e.Err)
	}
	return fmt.Sprintf("%s %s: %v: %s", e.Name, strings.Join(e.Args, " "), e.Err, msg)
}

func (e *CommandError) Unwrap() error { return e.Err }

// maxCommandOutput bounds what a command may print before Vault stops
// reading it (a pool with many snapshots lists one line each).
const maxCommandOutput = 16 << 20

// allowedBinaries are the only commands System.Run executes.
var allowedBinaries = map[string]bool{"zfs": true, "btrfs": true, "mount": true, "umount": true}

// runCommand is the production Run, shared by every platform.
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	if !allowedBinaries[name] {
		return nil, fmt.Errorf("snapshot-and-resume: refusing to run %q", name)
	}
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = maxCommandOutput, 64<<10
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed binary from allowedBinaries, arguments validated by the caller, no shell
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &CommandError{Name: name, Args: args, Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

// limitedBuffer keeps at most limit bytes and drops the rest.
type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// osCommon holds the System methods that are the same on every platform.
type osCommon struct{}

func (osCommon) EvalSymlinks(p string) (string, error) { return filepath.EvalSymlinks(p) }
func (osCommon) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return runCommand(ctx, name, args...)
}
func (osCommon) MkdirAll(p string, perm os.FileMode) error { return os.MkdirAll(p, perm) }
func (osCommon) Remove(p string) error                     { return os.Remove(p) }

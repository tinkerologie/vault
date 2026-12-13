package snapresume

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// fakeSystem is an in-memory host: a set of existing paths, symlinks,
// per-tree filesystem magic, xattrs, a mount table and a command log. Its
// zfs/btrfs/mount commands keep snapshot state so a test can see what was
// created and destroyed.
type fakeSystem struct {
	mu      sync.Mutex
	exists  map[string]bool
	links   map[string]string // exact path -> target
	magic   map[string]int64  // tree root -> magic (longest prefix wins)
	inodes  map[string]uint64 // path -> inode (default 1000)
	xattrs  map[string]string
	mounts  []Mount
	calls   []string
	snaps   map[string]bool // "ds@name" or btrfs snapshot path
	failRun func(name string, args []string) error
	statErr map[string]error
	removed []string
	mkdirs  []string
	zfsList string // extra lines for zfs list (pre-existing snapshots)
	// snapdirDisabled hides <mountpoint>/.zfs (zfs snapdir=disabled).
	snapdirDisabled bool
	btrfsLst        map[string]string
	deleteErr       error // DeleteSubvolume failure
}

func newFakeSystem() *fakeSystem {
	return &fakeSystem{
		exists: map[string]bool{}, links: map[string]string{}, magic: map[string]int64{},
		inodes: map[string]uint64{}, xattrs: map[string]string{}, snaps: map[string]bool{},
		statErr: map[string]error{}, btrfsLst: map[string]string{},
	}
}

// addPath marks p and every ancestor as existing.
func (f *fakeSystem) addPath(p string) {
	for q := p; q != "/" && q != "."; q = filepath.Dir(q) {
		f.exists[q] = true
	}
}

func (f *fakeSystem) EvalSymlinks(p string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p = filepath.Clean(p)
	for i := 0; i < 8; i++ {
		changed := false
		for from, to := range f.links {
			if p == from || strings.HasPrefix(p, from+"/") {
				p = to + strings.TrimPrefix(p, from)
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	if !f.exists[p] {
		return "", &os.PathError{Op: "lstat", Path: p, Err: fs.ErrNotExist}
	}
	return p, nil
}

func (f *fakeSystem) Stat(p string) (FileID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.statErr[p]; err != nil {
		return FileID{}, err
	}
	if i := strings.Index(p, "/.zfs/snapshot/"); i >= 0 {
		name := strings.SplitN(p[i+len("/.zfs/snapshot/"):], "/", 2)[0]
		for s := range f.snaps {
			if strings.HasSuffix(s, "@"+name) && !f.snapdirDisabled {
				return FileID{Dev: 2, Ino: 4, IsDir: true}, nil
			}
		}
		return FileID{}, &os.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
	}
	if !f.exists[p] {
		return FileID{}, &os.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
	}
	ino, ok := f.inodes[p]
	if !ok {
		ino = 1000
	}
	return FileID{Dev: 1, Ino: ino, IsDir: true}, nil
}

func (f *fakeSystem) FSMagic(p string) (int64, error) {
	best, magic := "", int64(0)
	for root, m := range f.magic {
		if (p == root || strings.HasPrefix(p, root+"/")) && len(root) > len(best) {
			best, magic = root, m
		}
	}
	if best == "" {
		return 0, errors.New("no filesystem")
	}
	return magic, nil
}

func (f *fakeSystem) Getxattr(p, name string) ([]byte, error) {
	v, ok := f.xattrs[p+"|"+name]
	if !ok {
		return nil, errors.New("no data available")
	}
	return []byte(v), nil
}

func (f *fakeSystem) MountInfo() ([]Mount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Mount(nil), f.mounts...), nil
}

func (f *fakeSystem) MkdirAll(p string, _ os.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mkdirs = append(f.mkdirs, p)
	for q := p; q != "/" && q != "."; q = filepath.Dir(q) {
		f.exists[q] = true
	}
	return nil
}

func (f *fakeSystem) Remove(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, p)
	delete(f.exists, p)
	return nil
}

func (f *fakeSystem) DeleteSubvolume(dir, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "delete-subvolume "+dir+" "+name)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	p := filepath.Join(dir, name)
	delete(f.snaps, p)
	delete(f.exists, p)
	return nil
}

func (f *fakeSystem) commandLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeSystem) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, line)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.failRun != nil {
		if err := f.failRun(name, args); err != nil {
			return nil, err
		}
	}
	switch {
	case name == "zfs" && args[0] == "snapshot":
		f.snaps[args[len(args)-1]] = true
	case name == "zfs" && args[0] == "destroy":
		target := args[len(args)-1]
		if !f.snaps[target] {
			return nil, &CommandError{Name: name, Args: args, Stderr: "could not find any snapshots to destroy", Err: errors.New("exit status 1")}
		}
		delete(f.snaps, target)
	case name == "zfs" && args[0] == "list":
		var lines []string
		for s := range f.snaps {
			if strings.Contains(s, "@") {
				lines = append(lines, s)
			}
		}
		sort.Strings(lines)
		return []byte(strings.Join(lines, "\n") + "\n" + f.zfsList), nil
	case name == "btrfs" && args[0] == "subvolume" && args[1] == "snapshot":
		dst := args[len(args)-1]
		f.snaps[dst] = true
		for q := dst; q != "/"; q = filepath.Dir(q) {
			f.exists[q] = true
		}
		f.inodes[dst] = btrfsSubvolumeRootIno
	case name == "btrfs" && args[0] == "subvolume" && args[1] == "list":
		return []byte(f.btrfsLst[args[len(args)-1]]), nil
	case name == "mount":
		dir := args[len(args)-1]
		f.mounts = append(f.mounts, Mount{Root: "/", MountPoint: dir, FSType: "zfs", Source: args[len(args)-2]})
		f.exists[dir] = true
	case name == "umount":
		dir := args[len(args)-1]
		for i, m := range f.mounts {
			if m.MountPoint == dir {
				f.mounts = append(f.mounts[:i], f.mounts[i+1:]...)
				break
			}
		}
	default:
		return nil, fmt.Errorf("fake: unexpected command %s", line)
	}
	return nil, nil
}

// fixedClock returns a constant time for deterministic snapshot names.
func fixedClock() time.Time { return time.Date(2026, 12, 13, 10, 42, 7, 0, time.UTC) }

// zfsHost is an Unraid host with a ZFS pool "cache" whose appdata share is
// a dataset, and an exclusive-share symlink /mnt/user/appdata.
func zfsHost() *fakeSystem {
	f := newFakeSystem()
	f.mounts = []Mount{
		{Root: "/", MountPoint: "/", FSType: "rootfs", Source: "rootfs"},
		{Root: "/", MountPoint: "/mnt/cache", FSType: "zfs", Source: "cache"},
		{Root: "/", MountPoint: "/mnt/cache/appdata", FSType: "zfs", Source: "cache/appdata"},
		{Root: "/", MountPoint: "/mnt/user", FSType: "fuse.shfs", Source: "shfs"},
		{Root: "/", MountPoint: "/mnt/disk1", FSType: "xfs", Source: "/dev/md1p1"},
	}
	f.magic["/mnt/cache"] = zfsSuperMagic
	f.magic["/mnt/user"] = fuseSuperMagic
	f.magic["/mnt/disk1"] = 0x58465342 // XFS
	f.links["/mnt/user/appdata"] = "/mnt/cache/appdata"
	for _, p := range []string{"/mnt/cache/appdata/plex/config", "/mnt/cache/appdata/plex/db", "/mnt/cache/appdata/sonarr", "/mnt/disk1/media", "/mnt/user/media"} {
		f.addPath(p)
	}
	return f
}

// btrfsHost is an Unraid host with a btrfs pool "fast" mounted at its top
// level, whose appdata share is its own subvolume.
func btrfsHost() *fakeSystem {
	f := newFakeSystem()
	f.mounts = []Mount{
		{Root: "/", MountPoint: "/mnt/fast", FSType: "btrfs", Source: "/dev/nvme0n1p1"},
		{Root: "/", MountPoint: "/mnt/user", FSType: "fuse.shfs", Source: "shfs"},
	}
	f.magic["/mnt/fast"] = btrfsSuperMagic
	f.magic["/mnt/user"] = fuseSuperMagic
	f.inodes["/mnt/fast"] = btrfsSubvolumeRootIno
	f.inodes["/mnt/fast/appdata"] = btrfsSubvolumeRootIno
	f.btrfsLst["/mnt/fast"] = "ID 256 gen 5 top level 5 path appdata\n"
	for _, p := range []string{"/mnt/fast/appdata/plex/config", "/mnt/fast/appdata/sonarr", "/mnt/user/appdata/plex/config", "/mnt/user/appdata/sonarr"} {
		f.addPath(p)
	}
	f.xattrs["/mnt/user/appdata/plex/config|system.LOCATIONS"] = "fast"
	f.xattrs["/mnt/user/appdata/sonarr|system.LOCATIONS"] = "fast"
	return f
}

func newTestManager(sys System) *Manager {
	m := New(sys)
	m.now = fixedClock
	return m
}

// activeCount reports how many snapshots the registry still protects.
func (m *Manager) activeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

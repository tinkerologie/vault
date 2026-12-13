// Package snapresume implements Snapshot-and-Resume (ADR 0017): a stopped
// container's appdata is captured in a short-lived read-only ZFS or btrfs
// snapshot so the container can start again at once while Vault archives
// from the snapshot.
//
// Only snapshots Vault creates are ever destroyed: ZFS snapshots named
// @vault_appdata_<YYYYMMDD_HHMMSS>_<seq> and btrfs snapshots named
// .vault_snap_<YYYYMMDD_HHMMSS>_<seq>, one at a time, never recursively.
package snapresume

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Filesystem names a snapshot-capable filesystem.
type Filesystem string

// Snapshot-capable filesystems.
const (
	ZFS   Filesystem = "zfs"
	Btrfs Filesystem = "btrfs"
)

// Snapshot name prefixes. ZFS's is distinct from ZFSHandler's vault_backup_
// so the two lifecycles never touch each other's snapshots.
const (
	ZFSPrefix   = "vault_appdata_"
	BtrfsPrefix = ".vault_snap_"
)

var (
	// zfsSnapRE and btrfsSnapRE are the exact names Vault creates. Destroy
	// and the orphan reaper refuse anything else.
	zfsSnapRE   = regexp.MustCompile(`^vault_appdata_[0-9]{8}_[0-9]{6}_[0-9]+$`)
	btrfsSnapRE = regexp.MustCompile(`^\.vault_snap_[0-9]{8}_[0-9]{6}_[0-9]+$`)
	// datasetRE is a ZFS filesystem name: pool/child..., no snapshot or
	// bookmark part, no leading dash.
	datasetRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*(/[A-Za-z0-9_.:-]+)*$`)
	// locationRE is an Unraid disk or pool name from system.LOCATIONS.
	locationRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// IsVaultSnapshotName reports whether base is the name of a btrfs snapshot
// directory Vault created. Archivers skip such directories so a snapshot
// placed inside a share is never backed up (ADR 0017).
func IsVaultSnapshotName(base string) bool { return btrfsSnapRE.MatchString(base) }

// mntRoot is where Unraid mounts its disks and pools.
const mntRoot = "/mnt"

// nonPoolDirs are /mnt entries that are not a single disk or pool.
var nonPoolDirs = map[string]bool{
	"user": true, "user0": true, "disks": true, "remotes": true, "addons": true,
	"rootshare": true, "RecycleBin": true, "vault-fuse": true,
}

// defaultRunDir is where a snapshot is mounted when its dataset hides
// .zfs (snapdir=disabled).
const defaultRunDir = "/run/vault/snap"

// commandTimeout bounds one zfs/btrfs/mount command.
const commandTimeout = 2 * time.Minute

// IneligibleError explains why a container cannot use Snapshot-and-Resume;
// the backup falls back to stop-and-archive.
type IneligibleError struct{ Reason string }

func (e *IneligibleError) Error() string { return "snapshot-and-resume not possible: " + e.Reason }

func ineligible(format string, args ...any) error {
	return &IneligibleError{Reason: fmt.Sprintf(format, args...)}
}

// Manager plans, takes and cleans up Snapshot-and-Resume snapshots. It is
// safe for concurrent use; Default is the process-wide instance whose
// in-flight snapshots the orphan reaper leaves alone.
type Manager struct {
	sys    System
	now    func() time.Time
	runDir string
	seq    atomic.Uint64

	mu     sync.Mutex
	active map[string]int // "ds@snap" or btrfs snapshot path -> users
	// reapMu keeps the orphan reaper out while any Session is live: Take
	// read-locks it until Release, ReapOrphans write-locks it.
	reapMu sync.RWMutex
}

// New returns a Manager over sys.
func New(sys System) *Manager {
	return &Manager{sys: sys, now: time.Now, runDir: defaultRunDir, active: map[string]int{}}
}

// Default is the Manager backed by the running kernel.
var Default = New(DefaultSystem())

// target is one dataset or subvolume to snapshot.
type target struct {
	fs Filesystem
	// ZFS.
	dataset, mountPoint string
	// btrfs: subvol is the subvolume root, snapDir the directory the
	// snapshot is created in (inside the share, never the pool root).
	subvol, snapDir string
}

func (t target) key() string {
	if t.fs == ZFS {
		return "zfs:" + t.dataset
	}
	return "btrfs:" + t.subvol
}

// base is the directory whose snapshot holds rel paths.
func (t target) base() string {
	if t.fs == ZFS {
		return t.mountPoint
	}
	return t.subvol
}

type sourceRef struct {
	target int
	rel    string
}

// Plan is a checked set of snapshots that together cover every source
// handed to Manager.Plan. One snapshot is planned per unique dataset or
// subvolume, however many sources (or containers) share it.
type Plan struct {
	m       *Manager
	fs      Filesystem
	targets []target
	sources map[string]sourceRef
}

// Filesystem reports the planned snapshots' filesystem.
func (p *Plan) Filesystem() Filesystem { return p.fs }

// Targets lists the planned datasets (ZFS) or subvolume roots (btrfs).
func (p *Plan) Targets() []string {
	out := make([]string, len(p.targets))
	for i, t := range p.targets {
		if t.fs == ZFS {
			out[i] = t.dataset
		} else {
			out[i] = t.subvol
		}
	}
	return out
}

// Plan checks that every source (a container bind-mount source as Docker
// reports it) can be captured by a read-only snapshot: each must resolve to
// a single ZFS dataset or btrfs subvolume on an Unraid disk or pool, with no
// mount or subvolume nested below it. It is all-or-nothing: any source that
// cannot be snapshotted makes the whole plan ineligible (*IneligibleError).
// Plan only reads; nothing is created until Take.
func (m *Manager) Plan(sources []string) (*Plan, error) {
	uniq := map[string]bool{}
	var list []string
	for _, s := range sources {
		if s = filepath.Clean(s); !uniq[s] {
			uniq[s] = true
			list = append(list, s)
		}
	}
	if len(list) == 0 {
		return nil, ineligible("no volumes to snapshot")
	}
	sort.Strings(list)
	mounts, err := m.sys.MountInfo()
	if err != nil {
		return nil, ineligible("cannot read the mount table: %v", err)
	}
	p := &Plan{m: m, sources: map[string]sourceRef{}}
	byKey := map[string]int{}
	realBySource := map[string]string{}
	for _, src := range list {
		real, t, err := m.resolve(src, mounts)
		if err != nil {
			return nil, err
		}
		if p.fs == "" {
			p.fs = t.fs
		} else if p.fs != t.fs {
			return nil, ineligible("the volumes span ZFS and btrfs")
		}
		idx, ok := byKey[t.key()]
		if !ok {
			idx = len(p.targets)
			byKey[t.key()] = idx
			p.targets = append(p.targets, t)
		}
		rel, err := filepath.Rel(t.base(), real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return nil, ineligible("%s is outside %s", src, t.base())
		}
		p.sources[src] = sourceRef{target: idx, rel: rel}
		realBySource[src] = real
	}
	if p.fs == Btrfs {
		if err := m.checkNestedSubvolumes(p, realBySource, mounts); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// resolve maps one source to its real path and snapshot target.
func (m *Manager) resolve(src string, mounts []Mount) (string, target, error) {
	if !filepath.IsAbs(src) {
		return "", target{}, ineligible("%s is not an absolute path", src)
	}
	real, err := m.sys.EvalSymlinks(src)
	if err != nil {
		return "", target{}, ineligible("cannot resolve %s: %v", src, err)
	}
	real = filepath.Clean(real)
	if isUnder(real, "/mnt/user") {
		if real, err = m.resolveShfs(src, real); err != nil {
			return "", target{}, err
		}
	}
	pool, ok := poolOf(real)
	if !ok {
		return "", target{}, ineligible("%s is not on an Unraid pool or disk under /mnt", src)
	}
	if real == filepath.Join(mntRoot, pool) {
		return "", target{}, ineligible("%s is a pool root", src)
	}
	for _, part := range strings.Split(real, "/") {
		if part == ".zfs" || IsVaultSnapshotName(part) {
			return "", target{}, ineligible("%s is inside a snapshot", src)
		}
	}
	magic, err := m.sys.FSMagic(real)
	if err != nil {
		return "", target{}, ineligible("cannot identify the filesystem of %s: %v", src, err)
	}
	var fs Filesystem
	switch magic {
	case zfsSuperMagic:
		fs = ZFS
	case btrfsSuperMagic:
		fs = Btrfs
	default:
		return "", target{}, ineligible("%s is on a filesystem that is not ZFS or btrfs", src)
	}
	mnt, ok := containingMount(real, mounts)
	if !ok || mnt.FSType != string(fs) {
		return "", target{}, ineligible("%s has no %s mount in the mount table", src, strings.ToUpper(string(fs)))
	}
	if nested, ok := nestedMount(real, mounts); ok {
		return "", target{}, ineligible("%s has a nested mount %s; a snapshot would miss its contents", src, nested)
	}
	if fs == ZFS {
		if !datasetRE.MatchString(mnt.Source) {
			return "", target{}, ineligible("%s is on an unexpected dataset name %q", src, mnt.Source)
		}
		if mnt.Root != "/" {
			// A bind mount of part of a dataset: .zfs and the snapshot's
			// root are the dataset's, not this mount point's.
			return "", target{}, ineligible("%s is on a mount that mounts only %s of dataset %s; only a dataset mounted at its root can be snapshotted", src, mnt.Root, mnt.Source)
		}
		return real, target{fs: ZFS, dataset: mnt.Source, mountPoint: mnt.MountPoint}, nil
	}
	subvol, err := m.subvolumeRoot(real, mnt.MountPoint)
	if err != nil {
		return "", target{}, ineligible("cannot find the btrfs subvolume of %s: %v", src, err)
	}
	if poolRoot := filepath.Join(mntRoot, pool); subvol == poolRoot {
		// Shares on a default Unraid btrfs pool are plain directories in
		// the top-level subvolume. Snapshotting it would capture every
		// share, docker.img and vdisks, pin the whole pool's space and
		// leave a pool-sized tree inside a share the mover may walk.
		share := strings.SplitN(strings.TrimPrefix(real, poolRoot+"/"), "/", 2)[0]
		return "", target{}, ineligible("%s: the share %s is not its own btrfs subvolume; only a share or folder that is a subvolume can be snapshotted", src, share)
	}
	// The snapshot sits inside the subvolume it captures, so it is never
	// at a pool root (where Unraid would show it as a share).
	return real, target{fs: Btrfs, subvol: subvol, snapDir: subvol}, nil
}

// resolveShfs maps a non-exclusive /mnt/user path to the single disk or
// pool that holds it, read in-process from shfs's system.LOCATIONS xattr.
func (m *Manager) resolveShfs(src, real string) (string, error) {
	magic, err := m.sys.FSMagic(real)
	if err != nil || magic != fuseSuperMagic {
		return "", ineligible("%s is under /mnt/user but is not an Unraid user share", src)
	}
	raw, err := m.sys.Getxattr(real, "system.LOCATIONS")
	if err != nil {
		return "", ineligible("cannot read system.LOCATIONS for %s: %v", src, err)
	}
	locs := parseLocations(raw)
	if len(locs) != 1 {
		return "", ineligible("%s spans %d disks or pools (%s); only a share on a single pool can be snapshotted", src, len(locs), strings.Join(locs, ", "))
	}
	if !locationRE.MatchString(locs[0]) || nonPoolDirs[locs[0]] {
		return "", ineligible("%s reports an unexpected location %q", src, locs[0])
	}
	rel := strings.TrimPrefix(real, "/mnt/user")
	candidate := filepath.Join(mntRoot, locs[0], rel)
	resolved, err := m.sys.EvalSymlinks(candidate)
	if err != nil || filepath.Clean(resolved) != candidate {
		return "", ineligible("%s does not resolve to %s on its pool", src, candidate)
	}
	return candidate, nil
}

// parseLocations splits shfs's system.LOCATIONS value. webgui's Browse.php
// splits it on commas; a whitespace separator is accepted too, and a NUL
// terminator from older releases is ignored.
func parseLocations(raw []byte) []string {
	return strings.FieldsFunc(string(raw), func(r rune) bool {
		return r == ',' || r == 0 || unicode.IsSpace(r)
	})
}

// poolOf returns the /mnt/<pool> component of p when p is on a disk or
// pool (not /mnt/user, /mnt/disks, ...).
func poolOf(p string) (string, bool) {
	if !isUnder(p, mntRoot) {
		return "", false
	}
	name := strings.SplitN(strings.TrimPrefix(p, mntRoot+"/"), "/", 2)[0]
	if name == "" || nonPoolDirs[name] || !locationRE.MatchString(name) {
		return "", false
	}
	return name, true
}

// isUnder reports whether p is dir or below it.
func isUnder(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// containingMount returns the mount with the longest mount point holding p.
func containingMount(p string, mounts []Mount) (Mount, bool) {
	var best Mount
	found := false
	for _, mt := range mounts {
		if isUnder(p, mt.MountPoint) || mt.MountPoint == "/" {
			if !found || len(mt.MountPoint) > len(best.MountPoint) {
				best, found = mt, true
			}
		}
	}
	return best, found
}

// nestedMount returns a mount strictly below p. ZFS's own .zfs/snapshot
// automounts are not data and are ignored.
func nestedMount(p string, mounts []Mount) (string, bool) {
	for _, mt := range mounts {
		if mt.MountPoint == p || !isUnder(mt.MountPoint, p) {
			continue
		}
		if strings.Contains(mt.MountPoint+"/", "/.zfs/snapshot/") {
			continue
		}
		return mt.MountPoint, true
	}
	return "", false
}

// subvolumeRoot walks up from p (inclusive) to the nearest btrfs subvolume
// root, staying within the mount.
func (m *Manager) subvolumeRoot(p, mountPoint string) (string, error) {
	for q := p; isUnder(q, mountPoint); q = filepath.Dir(q) {
		id, err := m.sys.Stat(q)
		if err != nil {
			return "", err
		}
		if id.Ino == btrfsSubvolumeRootIno {
			return q, nil
		}
		if q == mountPoint {
			break
		}
	}
	return "", errors.New("no subvolume root at or above the path")
}

package snapresume

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// reapPollInterval is how often a waiting reaper checks for live sessions.
const reapPollInterval = 20 * time.Millisecond

// tempMountRE is the mount point name Take uses for snapdir=disabled.
var tempMountRE = regexp.MustCompile(`^vault_appdata_[0-9]{8}_[0-9]{6}_[0-9]+_[0-9]+$`)

// ReapReport lists what ReapOrphans removed and what it could not.
type ReapReport struct {
	Removed []string
	Errors  []error
}

// ReapOrphans removes Snapshot-and-Resume leftovers of an earlier crash or
// failed cleanup: temporary snapshot mounts under /run/vault/snap, ZFS
// snapshots named @vault_appdata_<YYYYMMDD_HHMMSS>_<seq> and btrfs
// subvolumes named .vault_snap_<YYYYMMDD_HHMMSS>_<seq>. Nothing else is
// touched — not ZFSHandler's vault_backup_ snapshots, not Sanoid's or the
// operator's — and snapshots this process is still using are skipped. It
// runs at daemon startup and before a Backup Run that uses
// Snapshot-and-Resume.
func (m *Manager) ReapOrphans(ctx context.Context) ReapReport {
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	var rep ReapReport
	// Wait for live sessions to be released. TryLock polling, unlike Lock,
	// never blocks a new Take behind a waiting reaper.
	for !m.reapMu.TryLock() {
		select {
		case <-ctx.Done():
			rep.Errors = append(rep.Errors, errors.New("skipped: Snapshot-and-Resume snapshots are in use"))
			return rep
		case <-time.After(reapPollInterval):
		}
	}
	defer m.reapMu.Unlock()
	mounts, err := m.sys.MountInfo()
	if err != nil {
		if !errors.Is(err, ErrUnsupported) {
			rep.Errors = append(rep.Errors, fmt.Errorf("reading the mount table: %w", err))
		}
		return rep
	}
	hasZFS := false
	btrfsMounts := map[string]Mount{}
	for _, mt := range mounts {
		switch {
		case isUnder(mt.MountPoint, m.runDir) && mt.MountPoint != m.runDir:
			m.reapTempMount(ctx, mt, &rep)
		case mt.FSType == string(ZFS):
			hasZFS = true
		case mt.FSType == string(Btrfs) && isUnder(mt.MountPoint, mntRoot):
			if _, seen := btrfsMounts[mt.Source]; !seen || mt.Root == "/" {
				btrfsMounts[mt.Source] = mt
			}
		}
	}
	if hasZFS {
		m.reapZFS(ctx, &rep)
	}
	for _, mt := range btrfsMounts {
		m.reapBtrfs(ctx, mt, &rep)
	}
	return rep
}

func (m *Manager) reapTempMount(ctx context.Context, mt Mount, rep *ReapReport) {
	base := filepath.Base(mt.MountPoint)
	if !tempMountRE.MatchString(base) || filepath.Dir(mt.MountPoint) != m.runDir {
		return
	}
	if ds, snap, ok := strings.Cut(mt.Source, "@"); ok && m.isActive(ds+"@"+snap) {
		return
	}
	if _, err := m.sys.Run(ctx, "umount", mt.MountPoint); err != nil {
		rep.Errors = append(rep.Errors, err)
		return
	}
	_ = m.sys.Remove(mt.MountPoint)
	rep.Removed = append(rep.Removed, mt.MountPoint)
}

func (m *Manager) reapZFS(ctx context.Context, rep *ReapReport) {
	out, err := m.sys.Run(ctx, "zfs", "list", "-H", "-t", "snapshot", "-o", "name")
	if err != nil {
		rep.Errors = append(rep.Errors, fmt.Errorf("listing ZFS snapshots: %w", err))
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		ds, snap, ok := strings.Cut(strings.TrimSpace(line), "@")
		if !ok || !zfsSnapRE.MatchString(snap) || m.isActive(ds+"@"+snap) {
			continue
		}
		if err := m.destroyZFS(ctx, ds, snap); err != nil {
			rep.Errors = append(rep.Errors, err)
			continue
		}
		rep.Removed = append(rep.Removed, ds+"@"+snap)
	}
}

func (m *Manager) reapBtrfs(ctx context.Context, mt Mount, rep *ReapReport) {
	subs, err := m.listSubvolumes(ctx, mt)
	if err != nil {
		rep.Errors = append(rep.Errors, fmt.Errorf("listing btrfs subvolumes of %s: %w", mt.MountPoint, err))
		return
	}
	for _, p := range subs {
		if !IsVaultSnapshotName(filepath.Base(p)) || m.isActive(p) {
			continue
		}
		if err := m.deleteBtrfs(ctx, p); err != nil {
			rep.Errors = append(rep.Errors, err)
			continue
		}
		rep.Removed = append(rep.Removed, p)
	}
}

// ProbeFilesystem reports whether path (typically the appdata share) is on
// a single ZFS or btrfs pool, for the Job wizard's Snapshot-and-Resume
// hint. It only reads, runs no command, and returns "" when snapshots are
// not possible or cannot be determined.
func (m *Manager) ProbeFilesystem(path string) Filesystem {
	mounts, err := m.sys.MountInfo()
	if err != nil {
		return ""
	}
	_, t, err := m.resolve(filepath.Clean(path), mounts)
	if err != nil {
		return ""
	}
	return t.fs
}

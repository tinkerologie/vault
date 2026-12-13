package snapresume

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// releaseTimeout bounds a whole Release; it runs on a context detached
// from the Backup Run so a cancelled run still cleans up.
const releaseTimeout = 5 * time.Minute

// busyRetryDelay is the pause before retrying a destroy that found the
// snapshot busy (an automount still settling).
var busyRetryDelay = 2 * time.Second

// nextName returns <YYYYMMDD_HHMMSS>_<seq>; the process-wide sequence keeps
// names unique within one second.
func (m *Manager) nextName() string {
	return m.now().Format("20060102_150405") + "_" + strconv.FormatUint(m.seq.Add(1), 10)
}

// taken is one created snapshot.
type taken struct {
	t target
	// zfsSnap is "dataset@name" (ZFS); btrfsPath the snapshot directory.
	zfsSnap, btrfsPath string
	// readRoot is where the snapshot of t.base() is readable.
	readRoot string
	// tempMount is a mount point Vault made for snapdir=disabled.
	tempMount string
}

// Session is a set of taken snapshots. Read volumes through ReadPath, and
// call Release (normally deferred) when archiving is done.
type Session struct {
	plan    *Plan
	taken   []taken
	once    sync.Once
	release func()
}

// Filesystem reports the snapshots' filesystem.
func (s *Session) Filesystem() Filesystem { return s.plan.fs }

// ReadPath maps a planned source to the same path inside its snapshot.
func (s *Session) ReadPath(source string) (string, bool) {
	ref, ok := s.plan.sources[filepath.Clean(source)]
	if !ok {
		return "", false
	}
	return filepath.Join(s.taken[ref.target].readRoot, ref.rel), true
}

// Release unmounts and destroys every snapshot of the session. It ignores
// the caller's cancellation (it runs on its own bounded context), never
// fails, and is safe to call more than once; anything it cannot remove is
// logged and left for the orphan reaper.
func (s *Session) Release() { s.once.Do(s.release) }

// Take creates the planned snapshots (one per dataset or subvolume, all
// under one name) and makes each readable. If any step fails, everything
// already created is removed before the error is returned, so the caller
// can fall back to stop-and-archive with nothing left behind.
func (p *Plan) Take(ctx context.Context) (*Session, error) {
	m := p.m
	// Held until Release so the orphan reaper never runs beside a live
	// session (RUnlock from another goroutine is allowed).
	m.reapMu.RLock()
	name := m.nextName()
	s := &Session{plan: p}
	s.release = func() {
		m.releaseAll(s.taken)
		m.reapMu.RUnlock()
	}
	// The plan was made before the container stopped, which can take
	// minutes; the mover or the operator may have changed where the data
	// lives meanwhile. Check again right before snapshotting.
	if err := p.recheck(); err != nil {
		s.Release()
		return nil, err
	}
	for i, t := range p.targets {
		tk, err := m.takeOne(ctx, t, name, i)
		if tk.zfsSnap != "" || tk.btrfsPath != "" {
			s.taken = append(s.taken, tk)
		}
		if err != nil {
			s.Release()
			return nil, err
		}
	}
	return s, nil
}

func (m *Manager) takeOne(ctx context.Context, t target, name string, idx int) (taken, error) {
	cctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	tk := taken{t: t}
	if t.fs == Btrfs {
		path := filepath.Join(t.snapDir, BtrfsPrefix+name)
		// Registered before it exists, so no reaper can see it unprotected.
		m.track(path, 1)
		if _, err := m.sys.Run(cctx, "btrfs", "subvolume", "snapshot", "-r", t.subvol, path); err != nil {
			// A failed snapshot can still leave the subvolume behind; it
			// stays registered until Release removes it.
			if _, statErr := m.sys.Stat(path); statErr == nil {
				tk.btrfsPath = path
			} else {
				m.track(path, -1)
			}
			return tk, fmt.Errorf("creating btrfs snapshot of %s: %w", t.subvol, err)
		}
		tk.btrfsPath = path
		tk.readRoot = path // the snapshot is of the subvolume root
		return tk, nil
	}
	snap := t.dataset + "@" + ZFSPrefix + name
	m.track(snap, 1)
	if _, err := m.sys.Run(cctx, "zfs", "snapshot", snap); err != nil {
		m.track(snap, -1)
		return tk, fmt.Errorf("creating ZFS snapshot %s: %w", snap, err)
	}
	tk.zfsSnap = snap
	dotZFS := filepath.Join(t.mountPoint, ".zfs", "snapshot", ZFSPrefix+name)
	if _, err := m.sys.Stat(dotZFS); err == nil {
		tk.readRoot = dotZFS
		return tk, nil
	}
	// snapdir=disabled (OpenZFS 2.3+) hides .zfs: mount the snapshot
	// read-only on a mount point of Vault's own.
	dir := filepath.Join(m.runDir, ZFSPrefix+name+"_"+strconv.Itoa(idx))
	if err := m.sys.MkdirAll(dir, 0o700); err != nil {
		return tk, fmt.Errorf("creating snapshot mount point %s: %w", dir, err)
	}
	if _, err := m.sys.Run(cctx, "mount", "-t", "zfs", "-o", "ro", snap, dir); err != nil {
		_ = m.sys.Remove(dir)
		return tk, fmt.Errorf("mounting ZFS snapshot %s: %w", snap, err)
	}
	tk.tempMount = dir
	tk.readRoot = dir
	return tk, nil
}

// releaseAll removes snapshots in reverse creation order.
func (m *Manager) releaseAll(tks []taken) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	for i := len(tks) - 1; i >= 0; i-- {
		tk := tks[i]
		if tk.tempMount != "" {
			if _, err := m.sys.Run(ctx, "umount", tk.tempMount); err != nil {
				log.Printf("snapshot-and-resume: unmounting %s: %v (left for the orphan reaper)", tk.tempMount, err)
			} else if err := m.sys.Remove(tk.tempMount); err != nil {
				log.Printf("snapshot-and-resume: removing mount point %s: %v", tk.tempMount, err)
			}
		}
		var err error
		switch {
		case tk.zfsSnap != "":
			ds, snap, _ := strings.Cut(tk.zfsSnap, "@")
			err = m.destroyZFS(ctx, ds, snap)
			m.track(tk.zfsSnap, -1)
		case tk.btrfsPath != "":
			err = m.deleteBtrfs(ctx, tk.btrfsPath)
			m.track(tk.btrfsPath, -1)
		}
		if err != nil {
			log.Printf("snapshot-and-resume: %v (left for the orphan reaper)", err)
		}
	}
}

// destroyZFS destroys exactly one Vault snapshot, never recursively. A
// busy snapshot is retried once, then marked for deferred destruction
// (zfs destroy -d), which completes once holds or clones are gone; a
// snapshot that no longer exists counts as destroyed.
func (m *Manager) destroyZFS(ctx context.Context, dataset, snap string) error {
	if !datasetRE.MatchString(dataset) || !zfsSnapRE.MatchString(snap) {
		return fmt.Errorf("refusing to destroy %s@%s: not a Vault Snapshot-and-Resume snapshot", dataset, snap)
	}
	full := dataset + "@" + snap
	_, err := m.sys.Run(ctx, "zfs", "destroy", full)
	if err == nil || zfsGone(err) {
		return nil
	}
	if zfsBusy(err) {
		select {
		case <-ctx.Done():
		case <-time.After(busyRetryDelay):
		}
		if _, err = m.sys.Run(ctx, "zfs", "destroy", full); err == nil || zfsGone(err) {
			return nil
		}
	}
	if zfsBusy(err) || zfsHeld(err) {
		_, derr := m.sys.Run(ctx, "zfs", "destroy", "-d", full)
		if derr == nil || zfsGone(derr) {
			return nil
		}
		err = errors.Join(err, derr)
	}
	return fmt.Errorf("destroying ZFS snapshot %s: %w", full, err)
}

func stderrOf(err error) string {
	var ce *CommandError
	if errors.As(err, &ce) {
		return strings.ToLower(ce.Stderr)
	}
	return ""
}

func zfsBusy(err error) bool { return strings.Contains(stderrOf(err), "dataset is busy") }
func zfsHeld(err error) bool {
	s := stderrOf(err)
	return strings.Contains(s, "being held") || strings.Contains(s, "snapshot is cloned")
}
func zfsGone(err error) bool {
	s := stderrOf(err)
	return strings.Contains(s, "could not find any snapshots") || strings.Contains(s, "does not exist")
}

// deleteBtrfs deletes exactly one Vault btrfs snapshot after checking that
// the path is clean and absolute, carries the Vault name, is not reached
// through a symlink, and is a subvolume root. The delete itself goes
// through System.DeleteSubvolume, which holds the parent directory open
// without following symlinks and re-checks the entry there, so a path
// swapped after these checks cannot redirect it. Never recursive.
func (m *Manager) deleteBtrfs(ctx context.Context, path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("refusing to delete %s: not a clean absolute path", path)
	}
	if !IsVaultSnapshotName(filepath.Base(path)) {
		return fmt.Errorf("refusing to delete %s: not a Vault snapshot name", path)
	}
	if real, err := m.sys.EvalSymlinks(path); err != nil {
		return fmt.Errorf("refusing to delete %s: %w", path, err)
	} else if real != path {
		return fmt.Errorf("refusing to delete %s: it resolves elsewhere (%s)", path, real)
	}
	id, err := m.sys.Stat(path)
	if err != nil {
		return fmt.Errorf("refusing to delete %s: %w", path, err)
	}
	if id.Ino != btrfsSubvolumeRootIno {
		return fmt.Errorf("refusing to delete %s: not a btrfs subvolume", path)
	}
	if err := m.sys.DeleteSubvolume(filepath.Dir(path), filepath.Base(path)); err != nil {
		return fmt.Errorf("deleting btrfs snapshot %s: %w", path, err)
	}
	return nil
}

// recheck resolves every planned source again and refuses to go on when
// any of them is no longer eligible or now maps to another snapshot target.
func (p *Plan) recheck() error {
	m := p.m
	mounts, err := m.sys.MountInfo()
	if err != nil {
		return ineligible("cannot read the mount table after the container stopped: %v", err)
	}
	realBySource := map[string]string{}
	for src, ref := range p.sources {
		real, t, err := m.resolve(src, mounts)
		if err != nil {
			return ineligible("%s changed after the container stopped: %s", src, reasonOf(err))
		}
		want := p.targets[ref.target]
		rel, relErr := filepath.Rel(t.base(), real)
		if t.key() != want.key() || t.base() != want.base() || relErr != nil || rel != ref.rel {
			return ineligible("%s changed after the container stopped: it now resolves to %s", src, real)
		}
		realBySource[src] = real
	}
	if p.fs == Btrfs {
		if err := m.checkNestedSubvolumes(p, realBySource, mounts); err != nil {
			return ineligible("eligibility changed after the container stopped: %s", reasonOf(err))
		}
	}
	return nil
}

// reasonOf is an IneligibleError's reason, or the error's text.
func reasonOf(err error) string {
	var inel *IneligibleError
	if errors.As(err, &inel) {
		return inel.Reason
	}
	return err.Error()
}

// track counts in-flight snapshots so the orphan reaper leaves them alone.
func (m *Manager) track(id string, delta int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[id] += delta; m.active[id] <= 0 {
		delete(m.active, id)
	}
}

func (m *Manager) isActive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active[id] > 0
}

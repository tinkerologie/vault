package mount

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/ws"
)

// DefaultIdleTimeout is the default duration after which an inactive mount is auto-unmounted (30 minutes).
const DefaultIdleTimeout = 30 * time.Minute

type activeMount struct {
	handle  MountHandle
	adapter storage.Adapter
}

func closeAdapter(a storage.Adapter) {
	if closer, ok := a.(io.Closer); ok {
		_ = closer.Close()
	}
}

// Mount roots. Variables so tests can redirect them away from the host /mnt.
var (
	// addonsRoot is Unraid's namespace for plugin and remote mounts. Anything
	// else created directly under /mnt is flagged by Fix Common Problems as an
	// invalid folder (#446).
	addonsRoot = "/mnt/addons"
	// legacyMountRoot is where releases up to v2026.09.01 put FUSE mounts.
	legacyMountRoot = "/mnt/vault-fuse"
	// tempRoot returns the parent for the fallback mount root.
	tempRoot = os.TempDir
)

const mountRootName = "vault-fuse"

// DefaultMountRoots lists every root Vault may have used for default FUSE
// mounts, for cleanup that must not leave Vault directories under /mnt.
func DefaultMountRoots() []string {
	return []string{legacyMountRoot, filepath.Join(addonsRoot, mountRootName)}
}

// Manager orchestrates FUSE mounts, SQLite persistence, and WebSocket notifications.
type Manager struct {
	db           *db.DB
	hub          *ws.Hub
	serverKey    []byte
	baseMountDir string
	// baseIsDefault is false when the base came from fuse_mount_base_dir or
	// SetBaseMountDir; only the default base falls back to the temp dir.
	baseIsDefault bool

	mu           sync.Mutex
	activeMounts map[int64]activeMount
	stopSweeper  chan struct{}
	startOnce    sync.Once
	sweeper      sync.WaitGroup
	stopOnce     sync.Once
}

// NewManager creates a mount lifecycle manager. It creates no directories;
// a mount's directory is created only when that mount starts.
func NewManager(d *db.DB, hub *ws.Hub, serverKey []byte) *Manager {
	baseDir, isDefault := "", true
	if d != nil {
		if custom, err := d.GetSetting("fuse_mount_base_dir", docsmeta.DefaultFor("fuse_mount_base_dir")); err == nil && custom != "" {
			baseDir, isDefault = custom, false
		}
	}
	if isDefault {
		baseDir = defaultBaseMountDir()
	}
	return &Manager{
		db:            d,
		hub:           hub,
		serverKey:     append([]byte(nil), serverKey...),
		baseMountDir:  baseDir,
		baseIsDefault: isDefault,
		activeMounts:  make(map[int64]activeMount),
		stopSweeper:   make(chan struct{}),
	}
}

// SetBaseMountDir overrides the base mount directory.
func (m *Manager) SetBaseMountDir(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.baseMountDir = dir
	m.baseIsDefault = false
}

// defaultBaseMountDir resolves the default mount root without creating it:
// /mnt/addons/vault-fuse when Unraid's /mnt/addons exists, otherwise a
// directory under the system temp dir.
func defaultBaseMountDir() string {
	if info, err := os.Stat(addonsRoot); err == nil && info.IsDir() {
		return filepath.Join(addonsRoot, mountRootName)
	}
	return fallbackBaseMountDir()
}

func fallbackBaseMountDir() string {
	return filepath.Join(tempRoot(), mountRootName)
}

// sessionMountDir creates and returns the directory for a mount session. An
// explicit target is used as given. Otherwise the directory goes under the
// base, and when the default base cannot be created (for example a read-only
// /mnt/addons) it retries once under the temp-dir fallback.
func (m *Manager) sessionMountDir(targetDir string, sessID int64) (string, error) {
	if targetDir != "" {
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return "", fmt.Errorf("mount: create target %s: %w", targetDir, err)
		}
		return targetDir, nil
	}
	m.mu.Lock()
	base, isDefault := m.baseMountDir, m.baseIsDefault
	m.mu.Unlock()

	name := fmt.Sprintf("mount-%d", sessID)
	dir := filepath.Join(base, name)
	err := os.MkdirAll(dir, 0o755)
	if err == nil {
		return dir, nil
	}
	if fallback := fallbackBaseMountDir(); isDefault && fallback != base {
		log.Printf("WARN mount: cannot create %s (%v); using %s", dir, err, fallback)
		dir = filepath.Join(fallback, name)
		if err = os.MkdirAll(dir, 0o755); err == nil {
			return dir, nil
		}
	}
	return "", fmt.Errorf("mount: create mount directory %s: %w", dir, err)
}

// Start launches the periodic idle sweeper and cleans up stale mounts from previous daemon runs.
func (m *Manager) Start(ctx context.Context) {
	m.startOnce.Do(func() {
		if ctx.Err() != nil {
			return
		}
		m.CleanupStale(ctx)
		m.cleanupOrphanedSessionDirs()
		m.cleanupLegacyRoot()
		m.sweeper.Go(func() { m.runIdleSweeper(ctx) })
	})
}

// Stop joins the idle sweeper before unmounting active sessions.
// The runtime has already joined any handlers that could create a mount.
func (m *Manager) Stop(ctx context.Context) {
	m.stopOnce.Do(func() {
		close(m.stopSweeper)
		// Join startup, or prevent it from starting if Stop won the race.
		m.startOnce.Do(func() {})
		m.sweeper.Wait()

		m.mu.Lock()
		ids := make([]int64, 0, len(m.activeMounts))
		for id := range m.activeMounts {
			ids = append(ids, id)
		}
		m.mu.Unlock()

		for _, id := range ids {
			if err := m.Unmount(ctx, id); err != nil {
				log.Printf("WARN mount: %v", err)
				m.mu.Lock()
				entry := m.activeMounts[id]
				m.mu.Unlock()
				if handle, ok := entry.handle.(interface{ finishUnmount(error) error }); ok {
					if handle.finishUnmount(err) == nil {
						_ = m.Unmount(ctx, id)
					} else {
						// Retain the session for stale cleanup on restart.
						closeAdapter(entry.adapter)
					}
				}
			}
		}
	})
}

// CleanupStale cleans up orphaned mounts from crashes or restarts.
func (m *Manager) CleanupStale(ctx context.Context) {
	if m.db == nil {
		return
	}
	stale, err := m.db.CleanupStaleMountSessions()
	if err != nil {
		log.Printf("WARN mount: cleanup stale sessions query: %v", err)
		return
	}

	m.mu.Lock()
	roots := []string{m.baseMountDir, legacyMountRoot}
	m.mu.Unlock()

	for _, s := range stale {
		log.Printf("INFO mount: cleaning up stale mount %s (session %d)", s.MountPath, s.ID)
		if err := unmountPath(s.MountPath); err != nil {
			log.Printf("WARN mount: keeping %s, unmount failed: %v", s.MountPath, err)
			continue
		}
		if !withinAnyRoot(s.MountPath, roots) {
			continue
		}
		removeEmptyDir(s.MountPath)
	}
}

// cleanupLegacyRoot removes the pre-#446 /mnt/vault-fuse root once nothing is
// left in it. Only empty mount-<id> directories and the root itself are
// removed, never recursively, so nothing that is still mounted or holds data
// can be deleted.
func (m *Manager) cleanupLegacyRoot() {
	m.mu.Lock()
	base := m.baseMountDir
	m.mu.Unlock()
	if filepath.Clean(base) == filepath.Clean(legacyMountRoot) {
		return
	}
	if !sweepSessionDirs(legacyMountRoot) {
		return
	}
	if err := os.Remove(legacyMountRoot); err != nil {
		log.Printf("INFO mount: keeping legacy mount root %s: %v", legacyMountRoot, err)
		return
	}
	log.Printf("INFO mount: removed legacy mount root %s", legacyMountRoot)
}

// cleanupOrphanedSessionDirs removes empty mount-<id> directories left under
// the current base by an earlier run. A session whose unmount failed is marked
// stopped by CleanupStale, so without this sweep its directory would never be
// retried. Live mount points are kept: os.Remove refuses a busy or non-empty
// directory, and nothing is unmounted here because a `vault mount` CLI
// session may share the base.
func (m *Manager) cleanupOrphanedSessionDirs() {
	m.mu.Lock()
	base := m.baseMountDir
	m.mu.Unlock()
	if base != "" {
		sweepSessionDirs(base)
	}
}

// sweepSessionDirs removes the empty mount-<id> directories directly inside
// root. It reports false when root is not a real directory or cannot be read.
func sweepSessionDirs(root string) bool {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		log.Printf("WARN mount: read mount root %s: %v", root, err)
		return false
	}
	for _, e := range entries {
		if !e.IsDir() || !isSessionDirName(e.Name()) {
			continue
		}
		removeEmptyDir(filepath.Join(root, e.Name()))
	}
	return true
}

// RemoveEmptyMountRoot removes root when it is a real directory holding
// nothing but empty mount-<id> session directories. It never follows symlinks
// or removes other content; a missing root is not an error.
func RemoveEmptyMountRoot(root string) error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	sweepSessionDirs(root)
	return os.Remove(root)
}

func isSessionDirName(name string) bool {
	id, ok := strings.CutPrefix(name, "mount-")
	if !ok || id == "" {
		return false
	}
	_, err := strconv.ParseInt(id, 10, 64)
	return err == nil
}

// withinAnyRoot reports whether p sits strictly below one of roots.
func withinAnyRoot(p string, roots []string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// removeEmptyDir removes p only when it is a real directory (not a symlink);
// os.Remove refuses non-empty directories and busy mount points.
func removeEmptyDir(p string) {
	info, err := os.Lstat(p)
	if err != nil || !info.IsDir() {
		return
	}
	if err := os.Remove(p); err != nil {
		log.Printf("INFO mount: keeping %s: %v", p, err)
	}
}

func (m *Manager) broadcast(eventType string, data any) {
	if m.hub == nil {
		return
	}
	payload := map[string]any{
		"type": eventType,
		"data": data,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	m.hub.Broadcast(b)
}

func (m *Manager) getIdleTimeout() time.Duration {
	if m.db == nil {
		return DefaultIdleTimeout
	}
	val, err := m.db.GetSetting("fuse_mount_idle_minutes", docsmeta.DefaultFor("fuse_mount_idle_minutes"))
	if err != nil || val == "" {
		return DefaultIdleTimeout
	}
	mins, err := strconv.Atoi(val)
	if err != nil || mins < 0 {
		return DefaultIdleTimeout
	}
	if mins == 0 {
		return 0 // Disabled
	}
	return time.Duration(mins) * time.Minute
}

// idleSweepInterval is how often the idle sweeper runs. A variable only so
// tests can shorten it.
var idleSweepInterval = time.Minute

func (m *Manager) runIdleSweeper(ctx context.Context) {
	ticker := time.NewTicker(idleSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopSweeper:
			return
		case <-ticker.C:
			m.sweepIdle(ctx, time.Now())
		}
	}
}

// sweepIdle unmounts every active session inactive for longer than the
// configured idle timeout as of now. A timeout of 0 disables the sweep.
func (m *Manager) sweepIdle(ctx context.Context, now time.Time) {
	timeout := m.getIdleTimeout()
	if timeout <= 0 {
		return
	}
	active, err := m.ListActive()
	if err != nil {
		return
	}
	for _, s := range active {
		if now.Sub(s.LastActivityAt) > timeout {
			log.Printf("INFO mount: session %d (%s) inactive for %v; unmounting", s.ID, s.MountPath, timeout)
			_ = m.Unmount(ctx, s.ID)
		}
	}
}

// MountRestorePoint mounts a deduplicated restore point at a new mount directory.
func (m *Manager) MountRestorePoint(ctx context.Context, jobID, rpID int64) (*db.MountSession, error) {
	return m.MountRestorePointTo(ctx, jobID, rpID, "")
}

// MountRestorePointTo mounts a deduplicated restore point at targetDir (or default if targetDir is empty).
func (m *Manager) MountRestorePointTo(ctx context.Context, jobID, rpID int64, targetDir string) (*db.MountSession, error) {
	if m.db == nil {
		return nil, errors.New("mount: nil db")
	}

	job, err := m.db.GetJob(jobID)
	if err != nil {
		return nil, fmt.Errorf("mount: get job %d: %w", jobID, err)
	}

	rp, rpErr := m.db.GetRestorePoint(rpID)
	if rpErr == nil && rp.JobID != jobID {
		return nil, fmt.Errorf("mount: restore point %d of job %d: %w", rpID, jobID, db.ErrNotFound)
	}
	destID := job.StorageDestID
	if rpErr == nil {
		destID = db.EffectiveStorageDestID(rp, job)
	}

	dest, err := m.db.GetStorageDestination(destID)
	if err != nil {
		return nil, fmt.Errorf("mount: get storage %d: %w", destID, err)
	}

	if err := dest.Check(destsupport.Mount); err != nil {
		reason := err.Error()
		if destsupport.Supports(dest.Type, true, destsupport.Mount) {
			reason = reasonClassic
		}
		return nil, &RefusedError{Reason: reason, Err: err}
	}

	if rpErr != nil {
		return nil, fmt.Errorf("mount: get restore point %d: %w", rpID, rpErr)
	}

	adapter, err := deststore.Open(dest, destsupport.Mount)
	if err != nil {
		return nil, fmt.Errorf("mount: init storage adapter: %w", err)
	}
	adapterClosed := false
	defer func() {
		if !adapterClosed {
			closeAdapter(adapter)
		}
	}()

	// Server key first; when it does not match (a recovered server), the
	// configured backup passphrase opens the repository through its escrow.
	repo, err := dedup.OpenRepoWithFallbackContext(ctx, m.db, adapter, dest.ID, m.serverKey, runner.ResolvePassphraseFrom(m.db, m.serverKey))
	if err != nil {
		if hint := dedup.UnlockHint(err); hint != "" {
			return nil, &RefusedError{Reason: hint, Err: err}
		}
		return nil, fmt.Errorf("mount: open dedup repo: %w", err)
	}

	manifests, warning, note, err := readableManifests(repo, rp, job.Name)
	if err != nil {
		return nil, err
	}

	notShown := strings.TrimSpace(warning + " " + note)

	// Create a preliminary session row in DB to obtain a unique ID
	sessID, err := m.db.CreateMountSession(db.MountSession{
		JobID:          jobID,
		RestorePointID: &rpID,
		StorageDestID:  dest.ID,
		MountPath:      "",
		Error:          notShown,
	})
	if err != nil {
		return nil, fmt.Errorf("mount: create session record: %w", err)
	}

	mountDir, err := m.sessionMountDir(targetDir, sessID)
	if err != nil {
		_ = m.db.UpdateMountSessionStatus(sessID, "failed", err.Error())
		m.broadcast("mount.failed", map[string]any{
			"session_id": sessID,
			"error":      err.Error(),
		})
		return nil, err
	}

	// Update session with final mount directory
	if err := m.db.UpdateMountSessionPath(sessID, mountDir); err != nil {
		_ = os.Remove(mountDir)
		return nil, fmt.Errorf("mount: update session path: %w", err)
	}

	m.broadcast("mount.started", map[string]any{
		"session_id": sessID,
		"mount_path": mountDir,
		"job_id":     jobID,
	})

	var lastPersisted atomic.Int64
	activityCallback := func() {
		now := time.Now().Unix()
		prev := lastPersisted.Load()
		if now-prev < 15 {
			return
		}
		if !lastPersisted.CompareAndSwap(prev, now) {
			return
		}
		_ = m.db.UpdateMountSessionActivity(sessID)
	}

	handle, err := mountManifests(ctx, repo, manifests, mountDir, activityCallback)
	if err != nil {
		_ = m.db.UpdateMountSessionStatus(sessID, "failed", err.Error())
		_ = os.Remove(mountDir)
		m.broadcast("mount.failed", map[string]any{
			"session_id": sessID,
			"error":      err.Error(),
		})
		return nil, fmt.Errorf("mount: start FUSE mount: %w", err)
	}

	m.mu.Lock()
	m.activeMounts[sessID] = activeMount{handle: handle, adapter: adapter}
	m.mu.Unlock()
	adapterClosed = true

	if warning != "" {
		log.Printf("WARN mount: session %d, restore point %d: %s", sessID, rpID, warning)
		details, _ := json.Marshal(map[string]int64{"job_id": jobID, "restore_point_id": rpID, "session_id": sessID})
		m.db.LogActivity("warn", "restore", fmt.Sprintf("Mount of a Restore Point of %s is incomplete: %s", job.Name, warning), string(details))
	}

	session, err := m.db.GetMountSession(sessID)
	if err != nil {
		session = db.MountSession{
			ID:             sessID,
			JobID:          jobID,
			JobName:        job.Name,
			RestorePointID: &rpID,
			StorageDestID:  dest.ID,
			StorageName:    dest.Name,
			MountPath:      mountDir,
			Status:         "active",
			StartedAt:      time.Now(),
			LastActivityAt: time.Now(),
			Error:          notShown,
		}
	}

	m.broadcast("mount.active", session)
	return &session, nil
}

// readableManifests returns the manifests of the items that a mount of rp can
// show, by item name. warning says which items it cannot read, and note which
// classic ones it leaves out; each may be empty. It is an error when there is
// nothing to show.
func readableManifests(repo *dedup.Repo, rp db.RestorePoint, jobName string) (manifests map[string]dedup.Manifest, warning, note string, err error) {
	ids, idsErr := rp.ManifestIDs()
	manifests = make(map[string]dedup.Manifest, len(ids.Items))
	hidden := make(map[string]bool)
	var unread []error
	for _, item := range slices.Sorted(maps.Keys(ids.Items)) {
		id := ids.Items[item]
		manifest, getErr := repo.GetManifest(id)
		if getErr != nil {
			unread = append(unread, fmt.Errorf("mount: get manifest %x for item %s: %w", id[:4], item, getErr))
			hidden[item] = true
			continue
		}
		manifests[item] = manifest
	}
	var fault *db.ManifestIDsError
	if errors.As(idsErr, &fault) {
		for _, item := range fault.Items {
			hidden[item] = true
		}
	}

	// Without a readable entry per item, the row's ID may still have one.
	if len(manifests) == 0 && ids.Row != nil {
		manifest, getErr := repo.GetManifest(*ids.Row)
		if getErr != nil {
			return nil, "", "", cmp.Or(errors.Join(unread...), fmt.Errorf("mount: get manifest %x: %w", ids.Row[:8], getErr))
		}
		name := cmp.Or(manifest.Item, jobName)
		manifests[name] = manifest
		delete(hidden, name)
	}
	if len(manifests) == 0 {
		return nil, "", "", cmp.Or(errors.Join(unread...), error(&RefusedError{Reason: reasonNoManifests}))
	}
	for _, err := range unread { // the mount goes ahead, so nobody else reports them
		log.Printf("WARN %v", err)
	}

	switch {
	case len(hidden) > 0:
		warning = "Vault cannot read the backup data of these items, so they are not shown: " + db.QuoteItemNames(slices.Sorted(maps.Keys(hidden))) + "."
	case fault != nil && len(fault.Items) == 0:
		warning = fmt.Sprintf("Some items may not be shown: %v.", fault)
	}
	if classic := classicItems(rp, ids); len(classic) > 0 {
		note = "These items are saved as ordinary archives, which a mount cannot show. Restore them to look at their files: " + db.QuoteItemNames(classic) + "."
	}
	if len(ids.Items) > 0 {
		if possible := rp.UnconfirmedItems(); len(possible) > 0 {
			note = strings.TrimSpace(note + " This backup may also hold these items as ordinary archives, which a mount cannot show. Restore them to look at their files: " + db.QuoteItemNames(possible) + ".")
		}
	}
	return manifests, warning, note, nil
}

// classicItems returns the items that a mixed point records as classic ones,
// sorted. A point without a manifest per item has only one item.
func classicItems(rp db.RestorePoint, ids db.ManifestIDs) []string {
	if len(ids.Items) == 0 {
		return nil
	}
	var classic []string
	items, _ := rp.BackedUpItems()
	for _, item := range slices.Sorted(maps.Keys(items)) {
		if _, dedup, err := rp.ItemManifest(item); err == nil && !dedup {
			classic = append(classic, item)
		}
	}
	return classic
}

// Unmount cleanly unmounts an active or orphaned mount session.
func (m *Manager) Unmount(ctx context.Context, sessionID int64) error {
	m.mu.Lock()
	entry, hasEntry := m.activeMounts[sessionID]
	delete(m.activeMounts, sessionID)
	m.mu.Unlock()

	var mountPath string
	var unmountErr error
	if hasEntry && entry.handle != nil {
		mountPath = entry.handle.MountPath()
		unmountErr = entry.handle.Unmount()
	}

	var sessionRowFound bool
	if m.db != nil {
		if s, err := m.db.GetMountSession(sessionID); err == nil {
			sessionRowFound = true
			if mountPath == "" {
				mountPath = s.MountPath
			}
		}
	}

	if !hasEntry && !sessionRowFound {
		return fmt.Errorf("mount: session %d not found: %w", sessionID, db.ErrNotFound)
	}

	if mountPath != "" {
		// Only orphaned sessions (no in-process handle) need external platform unmount.
		if !hasEntry || entry.handle == nil {
			if err := unmountPath(mountPath); err != nil && unmountErr == nil {
				unmountErr = err
			}
		}
		_ = os.Remove(mountPath)
	}

	if unmountErr != nil {
		if hasEntry {
			m.mu.Lock()
			m.activeMounts[sessionID] = entry
			m.mu.Unlock()
		}
		return fmt.Errorf("mount: unmount session %d: %w", sessionID, unmountErr)
	}

	if hasEntry && entry.adapter != nil {
		closeAdapter(entry.adapter)
	}

	if m.db != nil && sessionRowFound {
		_ = m.db.UpdateMountSessionStatus(sessionID, "stopped", "")
	}

	m.broadcast("mount.unmounted", map[string]any{
		"session_id": sessionID,
		"mount_path": mountPath,
	})
	return nil
}

// ListActive returns all active mount sessions from the database.
func (m *Manager) ListActive() ([]db.MountSession, error) {
	if m.db == nil {
		return nil, nil
	}
	return m.db.ListMountSessions(true)
}

// Get returns details for a single mount session.
func (m *Manager) Get(sessionID int64) (db.MountSession, error) {
	if m.db == nil {
		return db.MountSession{}, errors.New("mount: nil db")
	}
	return m.db.GetMountSession(sessionID)
}

// unmountPath detaches a mount point. A variable so tests can simulate the
// platform outcome: unprivileged Linux reports EPERM even for a plain,
// unmounted directory.
var unmountPath = unmountPlatform

// mountManifests starts the platform FUSE mount. A variable so tests can
// exercise the manager's session lifecycle without a FUSE device.
var mountManifests = MountManifests

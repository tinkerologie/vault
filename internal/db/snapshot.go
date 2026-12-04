package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinkerologie/vault/internal/fsstat"
	"github.com/tinkerologie/vault/internal/safepath"
	"modernc.org/sqlite"
)

// rotatedSnapshotsKept is the number of timestamped snapshot copies
// retained under <snapshot_dir>/rotated/. Older files are pruned.
const rotatedSnapshotsKept = 7

const (
	// fat32MaxFileSize is FAT32/vfat/msdos's 4 GiB - 1 byte single-file limit.
	fat32MaxFileSize uint64 = (1 << 32) - 1
	// usbShadowFreeHeadroomBytes reserves 64 MiB safety headroom above the
	// shadow artifact size on the target boot filesystem.
	usbShadowFreeHeadroomBytes uint64 = 64 << 20
)

// USBShadowOutcome describes what happened to the USB shadow during a flush.
type USBShadowOutcome int

const (
	USBShadowWritten USBShadowOutcome = iota
	USBShadowDisabled
	USBShadowSkipped
	USBShadowThrottled
	USBShadowFailed
)

// FlushResult reports the separate outcomes of persisting the primary pool
// Configuration Snapshot and the optional USB shadow copy.
type FlushResult struct {
	SnapshotErr   error
	ShadowOutcome USBShadowOutcome
	ShadowErr     error
	ShadowReason  string
}

type usbPreflightSkipError struct {
	reason string
}

func (e *usbPreflightSkipError) Error() string {
	return e.reason
}

// SnapshotManager handles SQLite backup/restore between the working database
// and a persistent snapshot file on disk.
type SnapshotManager struct {
	db                  *DB
	snapshotPath        string
	defaultSnapshotPath string // default path used when override is cleared.
	usbBackupPath       string // USB flash shadow copy path.
	usbBackupEnabled    bool   // whether USB shadow writes are enabled.
	workingDedupDir     string // RAM fallback dir for dedup.db when snapshot dir is under /boot.
	auth                *SnapshotAuth
	lastSnapshot        time.Time
	lastUSBBackup       time.Time
	usbMinInterval      time.Duration // minimum interval between USB writes.
	restorationInfo     *RestorationInfo
	mu                  sync.Mutex

	usbStatFS     func(string) (fsstat.FilesystemInfo, error)
	usbSourceSize func(string) (int64, error)

	// usbMu serialises USB shadow eligibility changes, preflight checks,
	// shadow publication, and disable-time removal so a queued writer cannot
	// recreate a shadow after disable returns.
	usbMu sync.Mutex

	// flushPending guards ScheduleFlush so a burst of config changes coalesces
	// into a single background flush. flushDebounce is the coalescing window.
	flushPending  atomic.Bool
	flushDebounce time.Duration
	flushMu       sync.Mutex
	flushStop     chan struct{}
	flushStopOnce sync.Once
	flushWorkers  sync.WaitGroup
	closeOnce     sync.Once
	closeErr      error

	// destGen tracks destination/policy mutations under mu so shutdown
	// deduplication invalidates if paths or USB policy change mid-drain.
	destGen          uint64
	shutdownMu       sync.Mutex
	shutdownBaseline *shutdownBaseline

	// writeMu serialises backupWorkingDBToPath: the debounced flush, the
	// periodic ticker, and post-backup finalization can overlap, and two
	// concurrent backups into the same <dest>.tmp would corrupt it before
	// the rename (CodeRabbit review on #182).
	writeMu sync.Mutex
	// saveMu keeps a save, its envelope and its rotated copy together, so
	// overlapping saves cannot pair one save's bytes with another's envelope.
	saveMu sync.Mutex

	// Test-only synchronization hooks invoked right before acquiring mutexes.
	beforeSaveMuLock  func()
	beforeWriteMuLock func()
	beforeUSBMuLock   func()
	afterUSBChunkCopy func()
}

// SnapshotMigration reports the outcome of moving the database to a new
// location, so the UI can confirm the move rather than only that the setting
// was saved. Completed is false when the previous location could not be fully
// retired — the new location still holds current data in that case, but the
// old copy (or part of it) remains and Warning explains why.
type SnapshotMigration struct {
	From         string `json:"from"`
	To           string `json:"to"`
	FilesRetired int    `json:"files_retired"`
	Completed    bool   `json:"completed"`
	Warning      string `json:"warning,omitempty"`
}

// RestorationInfo records which source was used to restore the database at
// startup. This is used by the health endpoint to report degraded state.
type RestorationInfo struct {
	Source string `json:"source"` // "primary", "default_cache", "usb_backup", "fresh"
	Path   string `json:"path"`   // filesystem path used for restoration
	Reason string `json:"reason"` // human-readable explanation
}

// NewSnapshotManager creates a SnapshotManager that will save/restore snapshots
// to/from the given path. The defaultPath is used as the fallback when
// SetSnapshotPath is called with an empty string.
func NewSnapshotManager(database *DB, snapshotPath, defaultPath string) *SnapshotManager {
	return &SnapshotManager{
		db:                  database,
		snapshotPath:        snapshotPath,
		defaultSnapshotPath: defaultPath,
		usbMinInterval:      1 * time.Hour,
		flushDebounce:       2 * time.Second,
		flushStop:           make(chan struct{}),
		usbStatFS:           fsstat.StatFilesystem,
		usbSourceSize:       statRegularFileSize,
	}
}

func statRegularFileSize(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// SetUSBBackupPath enables the USB shadow backup at the given path (empty disables it).
func (sm *SnapshotManager) SetUSBBackupPath(path string) {
	sm.ConfigureUSBBackup(path, path != "")
}

// ConfigureUSBBackup configures the USB shadow target path and whether USB
// shadow persistence is enabled. Keeping the path while disabled allows
// runtime re-enabling without restarting the daemon.
func (sm *SnapshotManager) ConfigureUSBBackup(path string, enabled bool) {
	if path != "" {
		validPath, err := validateSnapshotPath(path)
		if err != nil {
			log.Printf("Warning: invalid USB backup path: %v", err)
			return
		}
		path = validPath
	}
	sm.usbMu.Lock()
	defer sm.usbMu.Unlock()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.usbBackupPath = path
	sm.usbBackupEnabled = enabled && path != ""
	sm.destGen++
}

// USBBackupEnabled reports whether USB shadow persistence is currently active.
func (sm *SnapshotManager) USBBackupEnabled() bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.usbBackupEnabled && sm.usbBackupPath != ""
}

// USBBackupPath returns the active USB shadow path, or empty when disabled.
func (sm *SnapshotManager) USBBackupPath() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if !sm.usbBackupEnabled {
		return ""
	}
	return sm.usbBackupPath
}

func (sm *SnapshotManager) configuredUSBBackupPath() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.usbBackupPath
}

// SetUSBBackupPolicy updates the runtime USB shadow eligibility flag without
// performing disk I/O. Useful when applying combined path and toggle updates.
func (sm *SnapshotManager) SetUSBBackupPolicy(enabled bool) {
	sm.usbMu.Lock()
	defer sm.usbMu.Unlock()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.usbBackupEnabled = enabled && sm.usbBackupPath != ""
	sm.destGen++
}

// SetUSBBackupEnabled enables or disables the USB shadow copy at runtime.
// Disabling serializes with any in-flight USB writers and deletes owned shadow
// and temporary files from the boot device. Enabling forces an immediate flush
// bypassing the throttle interval.
func (sm *SnapshotManager) SetUSBBackupEnabled(enabled bool) FlushResult {
	return sm.SetUSBBackupEnabledContext(context.Background(), enabled)
}

// SetUSBBackupEnabledContext enables or disables the USB shadow copy at runtime
// while propagating ctx to any immediate flush.
func (sm *SnapshotManager) SetUSBBackupEnabledContext(ctx context.Context, enabled bool) FlushResult {
	if !enabled {
		if sm.beforeUSBMuLock != nil {
			sm.beforeUSBMuLock()
		}
		sm.usbMu.Lock()
		defer sm.usbMu.Unlock()
		sm.mu.Lock()
		sm.usbBackupEnabled = false
		sm.destGen++
		usbPath := sm.usbBackupPath
		sm.mu.Unlock()
		if err := retireUSBShadowArtifacts(usbPath); err != nil {
			return FlushResult{
				ShadowOutcome: USBShadowDisabled,
				ShadowErr:     err,
				ShadowReason:  fmt.Sprintf("removing USB shadow files at %s: %v", usbPath, err),
			}
		}
		return FlushResult{ShadowOutcome: USBShadowDisabled}
	}

	if err := ctx.Err(); err != nil {
		return FlushResult{
			ShadowOutcome: USBShadowFailed,
			ShadowErr:     err,
			ShadowReason:  err.Error(),
		}
	}

	sm.usbMu.Lock()
	sm.mu.Lock()
	usbPath := sm.usbBackupPath
	if usbPath != "" {
		sm.usbBackupEnabled = true
		sm.destGen++
	}
	sm.mu.Unlock()
	sm.usbMu.Unlock()

	if usbPath == "" {
		return FlushResult{
			ShadowOutcome: USBShadowDisabled,
			ShadowReason:  "USB backup path is not configured",
		}
	}
	return sm.FlushToUSBResultContext(ctx)
}

// RetireUSBBackupArtifacts removes any owned USB shadow and temp files from
// the configured USB backup path without changing policy.
func (sm *SnapshotManager) RetireUSBBackupArtifacts() error {
	sm.usbMu.Lock()
	defer sm.usbMu.Unlock()
	sm.mu.Lock()
	usbPath := sm.usbBackupPath
	sm.mu.Unlock()
	return retireUSBShadowArtifacts(usbPath)
}

// SetUSBStatFSFunc overrides the target filesystem probe used before USB shadow
// writes. Passing nil restores fsstat.StatFilesystem.
func (sm *SnapshotManager) SetUSBStatFSFunc(fn func(string) (fsstat.FilesystemInfo, error)) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if fn == nil {
		sm.usbStatFS = fsstat.StatFilesystem
		return
	}
	sm.usbStatFS = fn
}

// SetUSBSourceSizeFunc overrides the source file sizer used during USB shadow
// preflight. Passing nil restores os.Stat sizing.
func (sm *SnapshotManager) SetUSBSourceSizeFunc(fn func(string) (int64, error)) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if fn == nil {
		sm.usbSourceSize = statRegularFileSize
		return
	}
	sm.usbSourceSize = fn
}

// SetWorkingDedupDir configures the RAM working directory used as a fallback
// for dedup.db when a configured snapshot path is under /boot.
func (sm *SnapshotManager) SetWorkingDedupDir(dir string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.workingDedupDir = dir
}

// SetRestorationInfo records which source was used for DB restoration.
func (sm *SnapshotManager) SetRestorationInfo(info *RestorationInfo) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.restorationInfo = info
}

// RestorationSource returns the restoration info recorded at startup.
func (sm *SnapshotManager) RestorationSource() *RestorationInfo {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.restorationInfo
}

// SnapshotPath returns the persistent snapshot location.
func (sm *SnapshotManager) SnapshotPath() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.snapshotPath
}

// DefaultSnapshotPath returns the default snapshot path set at construction.
func (sm *SnapshotManager) DefaultSnapshotPath() string {
	return sm.defaultSnapshotPath
}

// validateSnapshotPath rejects input containing path traversal components and
// returns the cleaned absolute path.
func validateSnapshotPath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("snapshot path must not be empty")
	}

	// Reject ".." components BEFORE cleaning — filepath.Clean would silently
	// normalise them away, defeating traversal detection.  Use forward-slash
	// splitting so the check works regardless of OS path separator.
	if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return "", fmt.Errorf("path traversal not allowed in snapshot path")
	}

	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("resolve snapshot path: %w", err)
	}

	// Defence-in-depth: verify the normalised absolute path contains no
	// traversal components by checking path elements, not substrings, so
	// legitimate names like "backups..2026" are not rejected. This also
	// serves as a CodeQL-recognised sanitiser barrier for go/path-injection.
	if slices.Contains(strings.Split(filepath.ToSlash(absPath), "/"), "..") {
		return "", fmt.Errorf("path traversal not allowed in snapshot path")
	}

	return absPath, nil
}

// removeValidated deletes p only when it is an absolute, traversal-free path.
// Both the direct traversal check and validateSnapshotPath run so CodeQL's
// go/path-injection sanitizer barrier holds on every caller without rejecting
// legitimate multi-dot filenames (such as Go's sanitized subtest TempDir names).
func removeValidated(p string) error {
	if !filepath.IsAbs(p) || strings.Contains(p, "../") || strings.Contains(p, "..\\") || strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "\\..") {
		return fmt.Errorf("refusing to remove suspicious path %q", p)
	}
	valid, err := validateSnapshotPath(p)
	if err != nil {
		return fmt.Errorf("refusing to remove suspicious path %q: %w", p, err)
	}
	if !filepath.IsAbs(valid) || strings.Contains(valid, "../") || strings.Contains(valid, "..\\") || strings.HasSuffix(valid, "/..") || strings.HasSuffix(valid, "\\..") {
		return fmt.Errorf("refusing to remove suspicious path %q", p)
	}
	return os.Remove(valid)
}

// mkdirAllValidated creates dir only when it is an absolute, traversal-free
// path. Same barrier, and same reason for it, as removeValidated.
func mkdirAllValidated(dir string, perm os.FileMode) error {
	if !filepath.IsAbs(dir) || strings.Contains(dir, "../") || strings.Contains(dir, "..\\") || strings.HasSuffix(dir, "/..") || strings.HasSuffix(dir, "\\..") {
		return fmt.Errorf("refusing to create suspicious path %q", dir)
	}
	valid, err := validateSnapshotPath(dir)
	if err != nil {
		return fmt.Errorf("refusing to create suspicious path %q: %w", dir, err)
	}
	if !filepath.IsAbs(valid) || strings.Contains(valid, "../") || strings.Contains(valid, "..\\") || strings.HasSuffix(valid, "/..") || strings.HasSuffix(valid, "\\..") {
		return fmt.Errorf("refusing to create suspicious path %q", dir)
	}
	return os.MkdirAll(valid, perm)
}

// statValidated inspects p only when it is an absolute, traversal-free path.
func statValidated(p string) (os.FileInfo, error) {
	if !filepath.IsAbs(p) || strings.Contains(p, "../") || strings.Contains(p, "..\\") || strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "\\..") {
		return nil, fmt.Errorf("refusing to inspect suspicious path %q", p)
	}
	valid, err := validateSnapshotPath(p)
	if err != nil {
		return nil, fmt.Errorf("refusing to inspect suspicious path %q: %w", p, err)
	}
	if !filepath.IsAbs(valid) || strings.Contains(valid, "../") || strings.Contains(valid, "..\\") || strings.HasSuffix(valid, "/..") || strings.HasSuffix(valid, "\\..") {
		return nil, fmt.Errorf("refusing to inspect suspicious path %q", p)
	}
	return os.Stat(valid)
}

// renameValidated renames src to dst after verifying both paths through
// validateSnapshotPath and the absolute/traversal-free CodeQL barrier.
func renameValidated(src, dst string) error {
	if !filepath.IsAbs(src) || strings.Contains(src, "../") || strings.Contains(src, "..\\") || strings.HasSuffix(src, "/..") || strings.HasSuffix(src, "\\..") {
		return fmt.Errorf("refusing to rename suspicious source path %q", src)
	}
	validSrc, err := validateSnapshotPath(src)
	if err != nil {
		return fmt.Errorf("refusing to rename suspicious source path %q: %w", src, err)
	}
	if !filepath.IsAbs(validSrc) || strings.Contains(validSrc, "../") || strings.Contains(validSrc, "..\\") || strings.HasSuffix(validSrc, "/..") || strings.HasSuffix(validSrc, "\\..") {
		return fmt.Errorf("refusing to rename suspicious source path %q", src)
	}
	if !filepath.IsAbs(dst) || strings.Contains(dst, "../") || strings.Contains(dst, "..\\") || strings.HasSuffix(dst, "/..") || strings.HasSuffix(dst, "\\..") {
		return fmt.Errorf("refusing to rename suspicious destination path %q", dst)
	}
	validDst, err := validateSnapshotPath(dst)
	if err != nil {
		return fmt.Errorf("refusing to rename suspicious destination path %q: %w", dst, err)
	}
	if !filepath.IsAbs(validDst) || strings.Contains(validDst, "../") || strings.Contains(validDst, "..\\") || strings.HasSuffix(validDst, "/..") || strings.HasSuffix(validDst, "\\..") {
		return fmt.Errorf("refusing to rename suspicious destination path %q", dst)
	}
	return os.Rename(validSrc, validDst)
}

func openFileValidated(p string, flag int, perm os.FileMode) (*os.File, error) {
	if !filepath.IsAbs(p) || strings.Contains(p, "../") || strings.Contains(p, "..\\") || strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "\\..") {
		return nil, fmt.Errorf("refusing to open suspicious path %q", p)
	}
	valid, err := validateSnapshotPath(p)
	if err != nil {
		return nil, fmt.Errorf("refusing to open suspicious path %q: %w", p, err)
	}
	if !filepath.IsAbs(valid) || strings.Contains(valid, "../") || strings.Contains(valid, "..\\") || strings.HasSuffix(valid, "/..") || strings.HasSuffix(valid, "\\..") {
		return nil, fmt.Errorf("refusing to open suspicious path %q", p)
	}
	return os.OpenFile(valid, flag, perm) // #nosec G304 -- validated above
}

func openValidated(p string) (*os.File, error) {
	if !filepath.IsAbs(p) || strings.Contains(p, "../") || strings.Contains(p, "..\\") || strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "\\..") {
		return nil, fmt.Errorf("refusing to open suspicious path %q", p)
	}
	valid, err := validateSnapshotPath(p)
	if err != nil {
		return nil, fmt.Errorf("refusing to open suspicious path %q: %w", p, err)
	}
	if !filepath.IsAbs(valid) || strings.Contains(valid, "../") || strings.Contains(valid, "..\\") || strings.HasSuffix(valid, "/..") || strings.HasSuffix(valid, "\\..") {
		return nil, fmt.Errorf("refusing to open suspicious path %q", p)
	}
	return os.Open(valid) // #nosec G304 -- validated above
}

func chtimesValidated(p string, atime, mtime time.Time) error {
	if !filepath.IsAbs(p) || strings.Contains(p, "../") || strings.Contains(p, "..\\") || strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "\\..") {
		return fmt.Errorf("refusing to update timestamps on suspicious path %q", p)
	}
	valid, err := validateSnapshotPath(p)
	if err != nil {
		return fmt.Errorf("refusing to update timestamps on suspicious path %q: %w", p, err)
	}
	if !filepath.IsAbs(valid) || strings.Contains(valid, "../") || strings.Contains(valid, "..\\") || strings.HasSuffix(valid, "/..") || strings.HasSuffix(valid, "\\..") {
		return fmt.Errorf("refusing to update timestamps on suspicious path %q", p)
	}
	return os.Chtimes(valid, atime, mtime)
}

// SnapshotCommitError wraps a failure from the commit callback passed to
// SetSnapshotPathWithCommitContext after the snapshot and dedup cache were
// staged, allowing callers to distinguish configuration persistence failures
// from snapshot write errors.
type SnapshotCommitError struct {
	Err error
}

func (e *SnapshotCommitError) Error() string {
	return fmt.Sprintf("persisting snapshot path configuration: %v", e.Err)
}

func (e *SnapshotCommitError) Unwrap() error {
	return e.Err
}

// CheckSnapshotDedupCollision rejects snapshot paths whose basename is
// dedup.db (or a dedup.db sidecar/temp artifact) or whose resolved path
// collides with curDedupPaths or the target dedup.db path for candidatePath.
func CheckSnapshotDedupCollision(candidatePath string, curDedupPaths ...string) error {
	return checkSnapshotDedupCollision(candidatePath, "", curDedupPaths...)
}

func checkSnapshotDedupCollision(candidatePath, workingDedupDir string, curDedupPaths ...string) error {
	validSnap, err := validateSnapshotPath(candidatePath)
	if err != nil {
		return err
	}
	resolvedSnap, err := safepath.ResolveExistingPrefix(validSnap)
	if err != nil {
		resolvedSnap = validSnap
	}
	base := filepath.Base(validSnap)
	if base == "dedup.db" || strings.HasPrefix(base, "dedup.db-") || strings.HasPrefix(base, "dedup.db.") {
		return fmt.Errorf("snapshot path %q cannot use reserved dedup.db filename", candidatePath)
	}
	targets := append([]string(nil), curDedupPaths...)
	if !IsBootPath(filepath.Dir(validSnap)) {
		targets = append(targets, filepath.Join(filepath.Dir(validSnap), "dedup.db"))
	} else if workingDedupDir != "" {
		targets = append(targets, filepath.Join(workingDedupDir, "dedup.db"))
	}
	for _, t := range targets {
		if t == "" || isMemoryDB(t) {
			continue
		}
		if err := checkSnapshotVsDedupCollision(validSnap, resolvedSnap, t); err != nil {
			return err
		}
	}
	return nil
}

func checkSnapshotVsDedupCollision(snapCleaned, snapResolved, dedupPath string) error {
	dedupCleaned, err := filepath.Abs(filepath.Clean(dedupPath))
	if err != nil {
		return fmt.Errorf("resolve dedup db path: %w", err)
	}
	dedupResolved, err := safepath.ResolveExistingPrefix(dedupCleaned)
	if err != nil {
		dedupResolved = dedupCleaned
	}
	for _, pair := range []struct{ s, d string }{
		{snapCleaned, dedupCleaned},
		{snapResolved, dedupResolved},
	} {
		if pair.s == pair.d {
			return fmt.Errorf("snapshot path %q collides with dedup database %q", snapCleaned, dedupCleaned)
		}
		if filepath.Dir(pair.s) == filepath.Dir(pair.d) {
			sBase := filepath.Base(pair.s)
			dBase := filepath.Base(pair.d)
			if sBase == dBase ||
				strings.HasPrefix(sBase, dBase+"-") ||
				strings.HasPrefix(sBase, dBase+".") ||
				strings.HasPrefix(dBase, sBase+"-") ||
				strings.HasPrefix(dBase, sBase+".") {
				return fmt.Errorf("snapshot basename %q collides with dedup database %q", sBase, dBase)
			}
		}
	}
	return nil
}

// SetSnapshotPath points the manager at newPath (empty selects the default),
// writes a current snapshot there and retires the previous location. The
// returned SnapshotMigration describes that move, or is nil when there was
// nothing to move (first configuration, or the path did not change).
func (sm *SnapshotManager) SetSnapshotPath(newPath string) (*SnapshotMigration, error) {
	return sm.SetSnapshotPathContext(context.Background(), newPath)
}

// SetSnapshotPathContext points the manager at newPath (empty selects the
// default), writes a current snapshot there honoring ctx, and retires the
// previous location.
func (sm *SnapshotManager) SetSnapshotPathContext(ctx context.Context, newPath string) (*SnapshotMigration, error) {
	return sm.SetSnapshotPathWithCommitContext(ctx, newPath, nil)
}

// SetSnapshotPathWithCommitContext points the manager at newPath (empty selects
// the default), writes a current snapshot and stages any dedup.db move, invokes
// commitFn (e.g. persisting SNAPSHOT_PATH to vault.cfg) BEFORE retiring the old
// snapshot, rotated copies, or old dedup.db, and rolls back on commitFn failure.
func (sm *SnapshotManager) SetSnapshotPathWithCommitContext(ctx context.Context, newPath string, commitFn func() error) (*SnapshotMigration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if newPath == "" {
		newPath = sm.defaultSnapshotPath
	}

	validPath, err := validateSnapshotPath(newPath)
	if err != nil {
		return nil, fmt.Errorf("validating snapshot path: %w", err)
	}
	if _, err := safepath.CheckSnapshotLocation(validPath); err != nil {
		return nil, fmt.Errorf("validating snapshot path: %w", err)
	}

	sm.saveMu.Lock()
	defer sm.saveMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sm.mu.Lock()
	oldPath := sm.snapshotPath
	oldLastSnapshot := sm.lastSnapshot
	workingDedupDir := sm.workingDedupDir
	sm.mu.Unlock()

	curDedup := ""
	if sm.db != nil {
		curDedup = sm.db.DedupPath()
	}
	if err := checkSnapshotDedupCollision(validPath, workingDedupDir, curDedup); err != nil {
		return nil, fmt.Errorf("validating snapshot path: %w", err)
	}

	var (
		targetDedup   string
		prevLastDedup string
		updatedLast   bool
	)
	if sm.db != nil && curDedup != "" && !isMemoryDB(curDedup) {
		candidate := targetDedupPathForSnapshot(validPath, curDedup, workingDedupDir)
		absTarget, err := normalizeAndValidateDedupDBPath(candidate, sm.db.Path())
		if err != nil {
			return nil, fmt.Errorf("moving dedup database to new path: %w", err)
		}
		if !sameDedupDBLocation(curDedup, absTarget) {
			targetDedup = absTarget
			prevLastDedup, _ = sm.db.GetSetting(SettingLastDedupDBPath, "")
			if err := sm.db.SetSetting(SettingLastDedupDBPath, absTarget); err != nil {
				return nil, fmt.Errorf("recording target dedup database path: %w", err)
			}
			updatedLast = true
		}
	}
	rollbackLastDedup := func() {
		if updatedLast && sm.db != nil {
			if rbErr := sm.db.SetSetting(SettingLastDedupDBPath, prevLastDedup); rbErr != nil {
				log.Printf("Warning: rolling back %s: %v", SettingLastDedupDBPath, rbErr)
			}
			updatedLast = false
		}
	}

	if err := mkdirAllValidated(filepath.Dir(validPath), 0o750); err != nil {
		rollbackLastDedup()
		return nil, fmt.Errorf("creating snapshot directory: %w", err)
	}

	// Save a fresh snapshot to the new location before switching active state.
	if err := sm.saveSnapshotToPathLocked(ctx, validPath); err != nil {
		rollbackLastDedup()
		return nil, fmt.Errorf("saving initial snapshot at new path: %w", err)
	}

	var dedupStage *stagedDedupMove
	if targetDedup != "" {
		var dedupErr error
		dedupStage, dedupErr = sm.db.prepareDedupDBMove(ctx, targetDedup)
		if dedupErr != nil {
			rollbackLastDedup()
			if oldPath != validPath {
				_ = removeValidated(validPath)
				if sm.SnapshotAuth() != nil {
					_ = removeValidated(envelopePath(validPath))
				}
			}
			return nil, fmt.Errorf("moving dedup database to new path: %w", dedupErr)
		}
	}
	committed := false
	defer func() {
		if !committed && dedupStage != nil {
			dedupStage.abort()
		}
	}()

	sm.mu.Lock()
	sm.snapshotPath = validPath
	sm.destGen++
	sm.lastSnapshot = time.Now()
	sm.mu.Unlock()

	if commitFn != nil {
		if commitErr := commitFn(); commitErr != nil {
			sm.mu.Lock()
			sm.snapshotPath = oldPath
			sm.lastSnapshot = oldLastSnapshot
			sm.destGen++
			sm.mu.Unlock()

			if dedupStage != nil {
				dedupStage.abort()
				dedupStage = nil
			}
			rollbackLastDedup()
			if oldPath != validPath {
				_ = removeValidated(validPath)
				_ = removeValidated(validPath + ".tmp")
				if sm.SnapshotAuth() != nil {
					_ = removeValidated(envelopePath(validPath))
				}
			}
			return nil, &SnapshotCommitError{Err: commitErr}
		}
	}

	var (
		oldDedupPath string
		newDedupPath string
		dedupMoved   bool
	)
	if dedupStage != nil {
		oldDedupPath, newDedupPath = dedupStage.commit()
		dedupMoved = true
	}
	committed = true

	// Rotation is best-effort; failure must not surface to the caller.
	sm.rotateSnapshot()

	// The new location now holds current data and configuration is persisted,
	// so the old location can be retired: changing the database location moves
	// it rather than leaving a copy. Retire old dedup.db files BEFORE
	// retireSnapshotArtifacts so an old ".vault" directory is empty when
	// retireSnapshotArtifacts cleans it up.
	var dedupMig *SnapshotMigration
	if dedupMoved {
		dedupMig = retireDedupFiles(oldDedupPath, newDedupPath)
	}
	mig := sm.retireSnapshotArtifacts(oldPath, validPath)
	if dedupMig != nil {
		if mig == nil {
			mig = dedupMig
		} else {
			mig.FilesRetired += dedupMig.FilesRetired
			if !dedupMig.Completed {
				mig.Completed = false
				if mig.Warning != "" {
					mig.Warning += "; " + dedupMig.Warning
				} else {
					mig.Warning = dedupMig.Warning
				}
			}
		}
	}
	return mig, nil
}

func targetDedupPathForSnapshot(validPath, curDedup, workingDedupDir string) string {
	if !IsBootPath(filepath.Dir(validPath)) {
		return filepath.Join(filepath.Dir(validPath), "dedup.db")
	}
	if workingDedupDir != "" {
		return filepath.Join(workingDedupDir, "dedup.db")
	}
	return curDedup
}

// retireSnapshotArtifacts deletes the snapshot files Vault owns at oldPath
// once newPath holds a freshly written snapshot, so switching the database
// location moves the data instead of copying it. Without this the previous
// location keeps a stale vault.db that the boot-time freshest-source scan
// still ranks as a restore candidate (see cli.restoreWithFallback), which is
// how a location change could later be silently undone.
//
// Deletion is deliberately conservative:
//   - nothing is removed until the new snapshot is confirmed present and
//     non-empty, so a failed switch always leaves the old copy recoverable;
//   - only files Vault itself writes are removed (<base>, <base>.tmp and
//     rotated/<base>.*), never a user-chosen directory, which may be a share
//     or pool root such as /mnt/garbage;
//   - the parent directory is removed only when it is Vault's own ".vault"
//     directory and is already empty.
//
// The returned SnapshotMigration reports the outcome so the caller can tell
// the user whether the move completed. A failure to unlink a leftover file is
// never fatal: the location change itself has already succeeded, so it is
// reported as an incomplete migration rather than an error.
func (sm *SnapshotManager) retireSnapshotArtifacts(oldPath, newPath string) *SnapshotMigration {
	if oldPath == "" || oldPath == newPath {
		return nil
	}
	oldValid, err := validateSnapshotPath(oldPath)
	if err != nil {
		log.Printf("snapshot migration: skipping cleanup of previous location: %v", err)
		return &SnapshotMigration{
			From: oldPath, To: newPath,
			Warning: "previous location could not be read, so it was left untouched",
		}
	}
	if oldValid == newPath {
		return nil
	}

	m := &SnapshotMigration{From: oldValid, To: newPath}

	// Confirm the new snapshot actually landed before deleting anything.
	if fi, statErr := statValidated(newPath); statErr != nil || fi.Size() == 0 {
		log.Printf("snapshot migration: new snapshot %s is not usable — leaving %s in place",
			newPath, oldValid)
		m.Warning = "the new copy could not be verified, so the database was left at its previous location"
		return m
	}

	failed := 0
	for _, p := range []string{oldValid, oldValid + ".tmp"} {
		switch err := removeValidated(p); {
		case err == nil:
			m.FilesRetired++
		case !os.IsNotExist(err):
			log.Printf("snapshot migration: removing %s: %v", p, err)
			failed++
		}
	}

	oldDir := filepath.Dir(oldValid)
	base := filepath.Base(oldValid)
	rotatedDir := filepath.Join(oldDir, "rotated")
	if entries, readErr := os.ReadDir(rotatedDir); readErr == nil {
		for _, e := range entries {
			// Rotated copies are always "<base>.<timestamp>" — anything else
			// in this directory is not ours and is left untouched.
			if e.IsDir() || !strings.HasPrefix(e.Name(), base+".") {
				continue
			}
			if err := removeValidated(filepath.Join(rotatedDir, e.Name())); err != nil {
				log.Printf("snapshot migration: removing rotated copy %s: %v", e.Name(), err)
				failed++
				continue
			}
			m.FilesRetired++
		}
		// Succeeds only when empty, so foreign files are never forced out.
		_ = removeValidated(rotatedDir)
	}

	// ".vault" is Vault's own default directory, so dropping it once empty is
	// safe. Any other directory belongs to the user and is left alone.
	if filepath.Base(oldDir) == ".vault" {
		_ = removeValidated(oldDir)
	}

	m.Completed = failed == 0
	if !m.Completed {
		m.Warning = fmt.Sprintf("%d file(s) could not be removed from %s", failed, oldDir)
	}
	log.Printf("snapshot migration: database moved to %s (%d file(s) retired from %s, completed=%t)",
		newPath, m.FilesRetired, oldDir, m.Completed)
	return m
}

// LastSnapshot returns the time of the last successful snapshot (mutex-protected).
func (sm *SnapshotManager) LastSnapshot() time.Time {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.lastSnapshot
}

// SaveSnapshot copies the working DB to the snapshot path using the SQLite
// backup API.
func (sm *SnapshotManager) SaveSnapshot() error {
	return sm.SaveSnapshotContext(context.Background())
}

// SaveSnapshotContext copies the working DB to the snapshot path using the
// stepped SQLite online backup API, honoring cooperative cancellation between
// 256-page batches and before publication.
func (sm *SnapshotManager) SaveSnapshotContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sm.beforeSaveMuLock != nil {
		sm.beforeSaveMuLock()
	}
	sm.saveMu.Lock()
	defer sm.saveMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	sm.mu.Lock()
	snapshotPath := sm.snapshotPath
	sm.mu.Unlock()

	if err := sm.saveSnapshotToPathLocked(ctx, snapshotPath); err != nil {
		return err
	}

	sm.mu.Lock()
	sm.lastSnapshot = time.Now()
	sm.mu.Unlock()

	// Rotation is best-effort; failure must not surface to the caller.
	sm.rotateSnapshot()
	return nil
}

func (sm *SnapshotManager) saveSnapshotToPathLocked(ctx context.Context, snapshotPath string) error {
	validPath, err := validateSnapshotPath(snapshotPath)
	if err != nil {
		return fmt.Errorf("validating snapshot path: %w", err)
	}
	if _, err := safepath.CheckSnapshotLocation(validPath); err != nil {
		return fmt.Errorf("validating snapshot path: %w", err)
	}

	if err := mkdirAllValidated(filepath.Dir(validPath), 0o750); err != nil {
		return fmt.Errorf("create snapshot directory: %w", err)
	}

	// Best-effort PASSIVE WAL checkpoint so frames flow into main.db without
	// blocking concurrent WAL readers or waiting on pinned read snapshots.
	// The Online Backup API copies any remaining committed WAL frames.
	if conn, cerr := sm.db.Conn(ctx); cerr == nil {
		_, ckErr := conn.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
		_ = conn.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ckErr != nil {
			log.Printf("snapshot: wal_checkpoint(PASSIVE) failed: %v (continuing)", ckErr)
		}
	} else if ctx.Err() != nil {
		return ctx.Err()
	}

	// Atomic write: temp file + rename so a crash mid-save can never
	// corrupt the previous good snapshot (issue #182).
	if err := sm.backupWorkingDBToPathContext(ctx, validPath); err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	// Primary publication has succeeded; finish authentication and bookkeeping.
	if auth := sm.SnapshotAuth(); auth != nil {
		if err := auth.Sign(validPath); err != nil {
			return fmt.Errorf("authenticate snapshot: %w", err)
		}
	}
	return nil
}

// rotateSnapshot copies the freshly-saved snapshot to a timestamped file
// under <snapshot_dir>/rotated/ and prunes the directory to the newest
// rotatedSnapshotsKept files. Failures are logged but never returned —
// rotation must not block the snapshot pipeline.
//
// The snapshotPath field is set via SetSnapshotPath (validated) and
// NewSnapshotManager (admin-configured), so it is trusted at runtime.
// We nevertheless route through validateSnapshotPath here so the
// CodeQL go/path-injection sanitiser barrier (see validateSnapshotPath
// godoc, snapshot.go) fires on this code path — the same shape used by
// SaveSnapshot / RestoreFromSnapshot. Without it CodeQL flags every
// downstream os.Stat / os.MkdirAll / os.Link / os.Open / os.ReadDir /
// os.Remove call as "uncontrolled data used in path expression".
func (sm *SnapshotManager) rotateSnapshot() {
	sm.mu.Lock()
	snapshotPath := sm.snapshotPath
	sm.mu.Unlock()

	if snapshotPath == "" {
		return
	}
	validPath, err := validateSnapshotPath(snapshotPath)
	if err != nil {
		log.Printf("snapshot rotation: validate path: %v", err)
		return
	}
	if _, err := os.Stat(validPath); err != nil {
		log.Printf("snapshot rotation: source missing: %v", err)
		return
	}

	// The snapshot directory may be writable by others, so "rotated" and the
	// copy are reached through a handle pinned to it: a symlink planted at
	// "rotated" cannot lead the copy or the pruning anywhere else.
	dir, err := filepath.EvalSymlinks(filepath.Dir(validPath))
	if err != nil {
		log.Printf("snapshot rotation: resolve %s: %v", filepath.Dir(validPath), err)
		return
	}
	root, err := safepath.OpenPinnedDir(dir)
	if err != nil {
		log.Printf("snapshot rotation: open %s: %v", dir, err)
		return
	}
	defer root.Close()
	if err := root.Mkdir("rotated", 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		log.Printf("snapshot rotation: mkdir rotated in %s: %v", dir, err)
		return
	}
	rotated, err := openRealSubdir(root, "rotated")
	if err != nil {
		log.Printf("snapshot rotation: %s/rotated: %v", dir, err)
		return
	}
	defer rotated.Close()

	base := filepath.Base(validPath)
	// UTC + dashes only — works on every filesystem.
	stamp := time.Now().UTC().Format("2006-01-02T15-04-05.000000000")
	name := base + "." + stamp

	// Prefer hardlink (atomic, instant on same FS). Fall back to byte copy
	// on cross-device failure.
	if err := root.Link(base, filepath.Join("rotated", name)); err != nil {
		if copyErr := copyIntoRoot(root, base, rotated, name); copyErr != nil {
			log.Printf("snapshot rotation: copy %s -> rotated/%s failed: %v (link error: %v)",
				validPath, name, copyErr, err)
			return
		}
	}
	if auth := sm.SnapshotAuth(); auth != nil {
		dstPath := filepath.Join(dir, "rotated", name)
		if err := auth.copyEnvelope(validPath, dstPath); err != nil {
			log.Printf("snapshot rotation: authenticate %s: %v", dstPath, err)
		}
	}

	sm.pruneRotated(filepath.Join(dir, "rotated"))
}

// openRealSubdir opens name inside root, refusing a symlink or non-directory.
func openRealSubdir(root *os.Root, name string) (*os.Root, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("not a real directory")
	}
	sub, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if opened, err := sub.Stat("."); err != nil || !os.SameFile(info, opened) {
		_ = sub.Close()
		return nil, errors.New("changed while being opened")
	}
	return sub, nil
}

// copyIntoRoot copies src in from into a new file name in to, mode 0600.
func copyIntoRoot(from *os.Root, src string, to *os.Root, name string) error {
	in, err := from.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := to.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

const usbCopyChunkSize = 256 << 10

func copyFile(src, dst string) error {
	return copyFileContext(context.Background(), src, dst, nil)
}

func copyFileContext(ctx context.Context, src, dst string, afterChunk func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := openValidated(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := openFileValidated(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, usbCopyChunkSize)
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				_ = out.Close()
				return writeErr
			}
			if afterChunk != nil {
				afterChunk()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = out.Close()
			return readErr
		}
	}
	if err := ctx.Err(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func (sm *SnapshotManager) pruneRotated(dir string) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		log.Printf("snapshot rotation: readdir %s: %v", dir, err)
		return
	}
	root, err := safepath.OpenPinnedDir(parent)
	if err != nil {
		log.Printf("snapshot rotation: readdir %s: %v", dir, err)
		return
	}
	defer root.Close()
	rotated, err := openRealSubdir(root, filepath.Base(dir))
	if err != nil {
		log.Printf("snapshot rotation: readdir %s: %v", dir, err)
		return
	}
	defer rotated.Close()
	pruneRotatedIn(rotated, dir)
}

// pruneRotatedIn keeps the newest rotatedSnapshotsKept entries of rotated.
func pruneRotatedIn(rotated *os.Root, display string) {
	f, err := rotated.Open(".")
	if err != nil {
		log.Printf("snapshot rotation: readdir %s: %v", display, err)
		return
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		log.Printf("snapshot rotation: readdir %s: %v", display, err)
		return
	}
	if len(entries) <= rotatedSnapshotsKept {
		return
	}
	// Filenames embed a sortable timestamp, so lexical sort = chronological.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries[:len(entries)-rotatedSnapshotsKept] {
		if err := rotated.Remove(e.Name()); err != nil {
			log.Printf("snapshot rotation: remove %s: %v", filepath.Join(display, e.Name()), err)
		}
		_ = removeValidated(envelopePath(filepath.Join(display, e.Name())))
	}
}

// backupWorkingDBToPathContext runs the SQLite Online Backup API against a
// sibling temp file and renames it into place only after Finish succeeds.
// Writing the destination in place meant a crash / power loss / ENOSPC mid-save
// corrupted the previous good copy — the disaster-recovery snapshot itself
// (issue #182).
func (sm *SnapshotManager) backupWorkingDBToPathContext(ctx context.Context, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Callers pass already-validated paths, but re-validate here so this
	// function is safe standalone AND so the CodeQL go/path-injection
	// sanitiser barrier (see validateSnapshotPath godoc) fires on every
	// downstream os.Remove / NewBackup / os.Rename — the same pattern
	// rotateSnapshot documents.
	validDest, err := validateSnapshotPath(dest)
	if err != nil {
		return fmt.Errorf("validating backup destination: %w", err)
	}
	dest = validDest

	// One writer per destination at a time — overlapping flush/ticker/
	// post-backup saves must not interleave writes into the same temp file.
	if sm.beforeWriteMuLock != nil {
		sm.beforeWriteMuLock()
	}
	sm.writeMu.Lock()
	defer sm.writeMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	tmp := dest + ".tmp"
	_ = removeValidated(tmp)

	if err := sm.db.onlineBackup(ctx, tmp, backupPagesPerStep); err != nil {
		_ = removeValidated(tmp)
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = removeValidated(tmp)
		return err
	}
	if err := renameValidated(tmp, dest); err != nil {
		_ = removeValidated(tmp)
		return fmt.Errorf("activating snapshot: %w", err)
	}
	return nil
}

// RestoreFromSnapshot copies the snapshot file into the working DB using the
// SQLite restore API. If the snapshot file does not exist, it logs a message
// and returns nil (no-op for first run).
func (sm *SnapshotManager) RestoreFromSnapshot() error {
	sm.mu.Lock()
	snapshotPath := sm.snapshotPath
	sm.mu.Unlock()

	validPath, err := validateSnapshotPath(snapshotPath)
	if err != nil {
		return fmt.Errorf("validating snapshot path: %w", err)
	}

	if _, err := os.Lstat(validPath); os.IsNotExist(err) {
		log.Printf("no snapshot file at %s, skipping restore", validPath)
		return nil
	}
	privateCopy, removeCopy, err := copySnapshotPrivately(validPath)
	if err != nil {
		return err
	}
	defer removeCopy()

	conn, err := sm.db.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Close()

	err = conn.Raw(func(driverConn any) error {
		type restorer interface {
			NewRestore(string) (*sqlite.Backup, error)
		}
		bck, err := driverConn.(restorer).NewRestore(privateCopy)
		if err != nil {
			return err
		}
		for more := true; more; {
			more, err = bck.Step(-1)
			if err != nil {
				return err
			}
		}
		return bck.Finish()
	})
	if err != nil {
		return fmt.Errorf("restore snapshot: %w", err)
	}

	sm.mu.Lock()
	sm.lastSnapshot = time.Now()
	sm.mu.Unlock()
	return nil
}

// FlushToUSB saves the primary snapshot and immediately forces a USB shadow
// copy regardless of the throttle interval. Call this after configuration
// changes (job/storage/settings CRUD) so the USB flash always has fresh data.
// The USB backup is attempted even if the primary snapshot fails, since the
// USB backup copies directly from the working in-memory DB.
//
// Intentional USB skips (disabled or preflight-rejected due to FAT32 ceiling or
// insufficient free space) are reported as nil error here so regular pool
// flushes continue succeeding; callers that require a confirmed USB write
// (startup cleanup, credential scrub, re-enable feedback) use FlushToUSBResult.
func (sm *SnapshotManager) FlushToUSB() error {
	res := sm.FlushToUSBResult()
	return errors.Join(res.SnapshotErr, res.ShadowErr)
}

// FlushToUSBResult saves the primary snapshot and forces an unthrottled USB
// shadow attempt, returning separate outcomes for the pool snapshot and shadow.
func (sm *SnapshotManager) FlushToUSBResult() FlushResult {
	return sm.FlushToUSBResultContext(context.Background())
}

// FlushToUSBResultContext saves the primary snapshot and forces an unthrottled
// USB shadow attempt honoring ctx.
func (sm *SnapshotManager) FlushToUSBResultContext(ctx context.Context) FlushResult {
	snapErr := sm.SaveSnapshotContext(ctx)
	outcome, reason, usbErr := sm.saveUSBBackupWithOutcome(ctx, true, snapErr == nil)
	return FlushResult{
		SnapshotErr:   snapErr,
		ShadowOutcome: outcome,
		ShadowErr:     usbErr,
		ShadowReason:  reason,
	}
}

// RefreshUSBBackupContext forces an unthrottled USB shadow copy from the
// current primary snapshot without re-saving or rotating the pool snapshot.
func (sm *SnapshotManager) RefreshUSBBackupContext(ctx context.Context) FlushResult {
	outcome, reason, usbErr := sm.saveUSBBackupWithOutcome(ctx, true, true)
	return FlushResult{
		ShadowOutcome: outcome,
		ShadowErr:     usbErr,
		ShadowReason:  reason,
	}
}

// ScheduleFlush asynchronously flushes the working DB to the primary snapshot
// and USB flash after a short debounce, coalescing a burst of config changes
// into a single flush. Unlike FlushToUSB it never blocks the caller, so config
// mutations (job/storage/settings CRUD) return immediately instead of waiting
// on slow flash I/O — deleting several jobs in a row no longer serialises N
// multi-second flushes on the request path, which made the daemon appear
// unresponsive (issue #143). Durability is still guaranteed on shutdown by
// FlushBeforeShutdown in the pre-shutdown hook (which cancels queued debounce
// timers and joins in-flight flushes) and the conditional final flush in Close.
func (sm *SnapshotManager) ScheduleFlush() {
	sm.flushMu.Lock()
	defer sm.flushMu.Unlock()
	select {
	case <-sm.flushStop:
		return
	default:
	}
	if !sm.flushPending.CompareAndSwap(false, true) {
		return // a flush is already queued; it will capture this change too
	}
	debounce := sm.flushDebounce
	sm.flushWorkers.Go(func() {
		timer := time.NewTimer(debounce)
		defer timer.Stop()
		select {
		case <-sm.flushStop:
			sm.flushPending.Store(false)
			return
		case <-timer.C:
		}
		// Clear before flushing so a change committed during the flush schedules
		// a fresh flush rather than being dropped.
		sm.flushPending.Store(false)
		if err := sm.FlushToUSB(); err != nil {
			log.Printf("Warning: debounced config flush failed: %v", err)
		}
	})
}

type shutdownBaseline struct {
	db               *DB
	reopenGen        uint64
	destGen          uint64
	observerDB       *sql.DB
	observerConn     *sql.Conn
	dataVersion      int64
	snapshotPath     string
	usbBackupPath    string
	usbBackupEnabled bool
}

func (b *shutdownBaseline) matchesLocked(sm *SnapshotManager) bool {
	if b == nil || sm == nil || b.db == nil {
		return false
	}
	return sm.db == b.db &&
		b.db.reopenGeneration() == b.reopenGen &&
		sm.destGen == b.destGen &&
		sm.snapshotPath == b.snapshotPath &&
		sm.usbBackupPath == b.usbBackupPath &&
		sm.usbBackupEnabled == b.usbBackupEnabled
}

func (sm *SnapshotManager) baselineMatches(b *shutdownBaseline) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return b.matchesLocked(sm)
}

func (b *shutdownBaseline) close() {
	if b == nil {
		return
	}
	if b.observerConn != nil {
		_ = b.observerConn.Close()
		b.observerConn = nil
	}
	if b.observerDB != nil {
		_ = b.observerDB.Close()
		b.observerDB = nil
	}
}

func openShutdownObserver(database *DB) (*sql.DB, *sql.Conn, int64, error) {
	if database == nil {
		return nil, nil, 0, errors.New("database is nil")
	}
	dbPath := database.Path()
	if isMemoryDB(dbPath) || strings.HasPrefix(strings.ToLower(dbPath), "file:") {
		return nil, nil, 0, errors.New("shutdown observer requires a file-backed database")
	}
	const observerQuery = "mode=ro" +
		"&_pragma=query_only(ON)" +
		"&_pragma=busy_timeout(30000)"
	dsn, err := sqliteFileURI(dbPath, observerQuery)
	if err != nil {
		return nil, nil, 0, err
	}
	obsDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, nil, 0, err
	}
	obsDB.SetMaxOpenConns(1)
	obsDB.SetMaxIdleConns(1)

	ctx := context.Background()
	conn, err := obsDB.Conn(ctx)
	if err != nil {
		_ = obsDB.Close()
		return nil, nil, 0, err
	}
	var version int64
	if err := conn.QueryRowContext(ctx, "PRAGMA main.data_version").Scan(&version); err != nil {
		_ = conn.Close()
		_ = obsDB.Close()
		return nil, nil, 0, err
	}
	return obsDB, conn, version, nil
}

func (sm *SnapshotManager) stopFlushWorkers() {
	sm.flushStopOnce.Do(func() {
		sm.flushMu.Lock()
		close(sm.flushStop)
		sm.flushMu.Unlock()
	})
	sm.flushWorkers.Wait()
}

// FlushBeforeShutdown cancels queued debounced flushes, joins any in-flight
// debounced flush, and synchronously writes the pre-drain snapshot and USB
// shadow (when enabled). For file-backed databases, it samples
// PRAGMA main.data_version on a separate read-only connection before flushing so
// Close can skip a redundant second FlushToUSB when no database commits or
// destination changes occur during worker drain.
func (sm *SnapshotManager) FlushBeforeShutdown() error {
	sm.stopFlushWorkers()

	sm.shutdownMu.Lock()
	defer sm.shutdownMu.Unlock()

	if sm.shutdownBaseline != nil {
		sm.shutdownBaseline.close()
		sm.shutdownBaseline = nil
	}

	sm.mu.Lock()
	database := sm.db
	snapPath := sm.snapshotPath
	usbPath := sm.usbBackupPath
	usbEnabled := sm.usbBackupEnabled
	destGen := sm.destGen
	sm.mu.Unlock()

	var (
		obsDB     *sql.DB
		obsConn   *sql.Conn
		ver       int64
		reopenGen uint64
		obsReady  bool
	)
	if database != nil {
		reopenGen = database.reopenGeneration()
		if d, c, v, err := openShutdownObserver(database); err == nil {
			obsDB, obsConn, ver, obsReady = d, c, v, true
		}
	}

	res := sm.FlushToUSBResult()
	flushErr := errors.Join(res.SnapshotErr, res.ShadowErr)
	if flushErr != nil || !obsReady {
		if obsConn != nil {
			_ = obsConn.Close()
		}
		if obsDB != nil {
			_ = obsDB.Close()
		}
		return flushErr
	}

	candidate := &shutdownBaseline{
		db:               database,
		reopenGen:        reopenGen,
		destGen:          destGen,
		observerDB:       obsDB,
		observerConn:     obsConn,
		dataVersion:      ver,
		snapshotPath:     snapPath,
		usbBackupPath:    usbPath,
		usbBackupEnabled: usbEnabled,
	}

	if !sm.baselineMatches(candidate) {
		candidate.close()
		return nil
	}

	sm.shutdownBaseline = candidate
	return nil
}

func (sm *SnapshotManager) canSkipShutdownFlush(baseline *shutdownBaseline) bool {
	if baseline == nil || baseline.observerConn == nil || baseline.db == nil {
		return false
	}

	if !sm.baselineMatches(baseline) {
		return false
	}

	var currentVersion int64
	if err := baseline.observerConn.QueryRowContext(context.Background(), "PRAGMA main.data_version").Scan(&currentVersion); err != nil {
		return false
	}
	if currentVersion != baseline.dataVersion {
		return false
	}

	return sm.baselineMatches(baseline)
}

// Close cancels queued flushes, joins in-flight writes and conditionally
// persists the final DB (skipping a redundant FlushToUSB when
// FlushBeforeShutdown already captured an identical database state).
func (sm *SnapshotManager) Close() error {
	sm.closeOnce.Do(func() {
		sm.stopFlushWorkers()

		sm.shutdownMu.Lock()
		baseline := sm.shutdownBaseline
		sm.shutdownBaseline = nil
		sm.shutdownMu.Unlock()
		defer baseline.close()

		if sm.canSkipShutdownFlush(baseline) {
			return
		}
		sm.closeErr = sm.FlushToUSB()
	})
	return sm.closeErr
}

// SaveSnapshotAndUSBBackup saves the primary snapshot and, if enough time has
// passed, also writes a throttled USB shadow copy.
// The USB backup is attempted even if the primary snapshot fails.
func (sm *SnapshotManager) SaveSnapshotAndUSBBackup() error {
	return sm.SaveSnapshotAndUSBBackupContext(context.Background())
}

// SaveSnapshotAndUSBBackupContext saves the primary snapshot with cooperative
// cancellation and, unless canceled, also writes a throttled USB shadow copy.
func (sm *SnapshotManager) SaveSnapshotAndUSBBackupContext(ctx context.Context) error {
	snapErr := sm.SaveSnapshotContext(ctx)
	if snapErr != nil && ctx.Err() != nil {
		return snapErr
	}
	_ = sm.saveUSBBackupContext(ctx, false, snapErr == nil) // throttled; failures are logged
	return snapErr
}

func (sm *SnapshotManager) saveUSBBackupContext(ctx context.Context, force, fromSnapshot bool) error {
	_, _, err := sm.saveUSBBackupWithOutcome(ctx, force, fromSnapshot)
	return err
}

// saveUSBBackupWithOutcome writes a shadow copy of the database to USB flash.
// If force is false, the write is throttled to usbMinInterval to reduce flash wear.
//
// When fromSnapshot is true (the primary snapshot save in the same flush
// succeeded), the shadow is a byte-copy of that exact snapshot artifact and
// carries the artifact's mtime. This makes the two persistent copies
// identical by construction — a mutation committed between the snapshot and
// USB writes can never make the shadow silently newer — so the boot-time
// freshest-source selection (issue #241) sees an exact mtime tie and reports
// the primary as the restore source. When the primary save failed, the shadow
// is captured from the live working DB via a staged standalone backup first so
// WAL contents are measured before preflighting the boot filesystem.
func (sm *SnapshotManager) saveUSBBackupWithOutcome(ctx context.Context, force, fromSnapshot bool) (USBShadowOutcome, string, error) {
	if err := ctx.Err(); err != nil {
		return USBShadowFailed, err.Error(), err
	}

	sm.usbMu.Lock()
	defer sm.usbMu.Unlock()

	sm.mu.Lock()
	enabled := sm.usbBackupEnabled
	usbPath := sm.usbBackupPath
	snapshotPath := sm.snapshotPath
	lastBackup := sm.lastUSBBackup
	interval := sm.usbMinInterval
	sm.mu.Unlock()

	if !enabled || usbPath == "" {
		return USBShadowDisabled, "", nil
	}

	validPath, err := validateSnapshotPath(usbPath)
	if err != nil {
		log.Printf("Warning: invalid USB backup path: %v", err)
		return USBShadowFailed, err.Error(), fmt.Errorf("invalid USB backup path: %w", err)
	}

	if !force && !lastBackup.IsZero() && time.Since(lastBackup) < interval {
		return USBShadowThrottled, "", nil
	}

	if err := mkdirAllValidated(filepath.Dir(validPath), 0o750); err != nil {
		log.Printf("Warning: failed to create USB backup directory: %v", err)
		return USBShadowFailed, err.Error(), fmt.Errorf("create USB backup directory: %w", err)
	}

	if fromSnapshot {
		// No live-DB fallback here: a mutation committed after the successful
		// primary save would give the shadow divergent content with a newer
		// mtime — the exact hazard the artifact copy exists to prevent. On
		// failure or preflight skip keep the previous shadow; the next flush retries.
		if err := sm.copySnapshotArtifactContext(ctx, snapshotPath, validPath); err != nil {
			var skipErr *usbPreflightSkipError
			if errors.As(err, &skipErr) {
				log.Printf("Warning: skipping USB shadow backup to %s: %s — keeping previous USB shadow", validPath, skipErr.reason)
				return USBShadowSkipped, skipErr.reason, nil
			}
			log.Printf("Warning: USB backup copy from snapshot failed: %v — keeping previous USB shadow", err)
			return USBShadowFailed, err.Error(), fmt.Errorf("USB backup copy from snapshot: %w", err)
		}
	} else {
		if err := sm.backupWorkingDBToUSBWithPreflight(ctx, validPath); err != nil {
			var skipErr *usbPreflightSkipError
			if errors.As(err, &skipErr) {
				log.Printf("Warning: skipping USB shadow backup to %s: %s — keeping previous USB shadow", validPath, skipErr.reason)
				return USBShadowSkipped, skipErr.reason, nil
			}
			log.Printf("Warning: USB backup failed: %v", err)
			return USBShadowFailed, err.Error(), fmt.Errorf("USB backup: %w", err)
		}
	}

	sm.mu.Lock()
	sm.lastUSBBackup = time.Now()
	sm.mu.Unlock()
	log.Printf("USB shadow backup saved to %s", validPath)
	return USBShadowWritten, "", nil
}

// preflightUSBShadow checks the standalone artifact size and target parent
// filesystem capacity/type before touching any temp or destination file on USB.
func (sm *SnapshotManager) preflightUSBShadow(srcPath, destPath string) error {
	sm.mu.Lock()
	statFS := sm.usbStatFS
	sourceSizer := sm.usbSourceSize
	sm.mu.Unlock()
	if statFS == nil {
		statFS = fsstat.StatFilesystem
	}
	if sourceSizer == nil {
		sourceSizer = statRegularFileSize
	}

	rawSize, err := sourceSizer(srcPath)
	if err != nil {
		return &usbPreflightSkipError{
			reason: fmt.Sprintf("unable to inspect source size for %s: %v", srcPath, err),
		}
	}
	if rawSize < 0 {
		return &usbPreflightSkipError{
			reason: fmt.Sprintf("invalid negative source size %d for %s", rawSize, srcPath),
		}
	}
	sourceSize := uint64(rawSize)

	destDir := filepath.Dir(destPath)
	fsInfo, err := statFS(destDir)
	if err != nil {
		return &usbPreflightSkipError{
			reason: fmt.Sprintf("unable to inspect filesystem for %s: %v", destDir, err),
		}
	}

	if fsInfo.IsFAT && sourceSize >= fat32MaxFileSize {
		return &usbPreflightSkipError{
			reason: fmt.Sprintf("database size (%d bytes) reaches FAT32 single-file limit (%d bytes) on %s", sourceSize, fat32MaxFileSize, destDir),
		}
	}

	if sourceSize > math.MaxUint64-usbShadowFreeHeadroomBytes || fsInfo.FreeBytes < sourceSize+usbShadowFreeHeadroomBytes {
		return &usbPreflightSkipError{
			reason: fmt.Sprintf("insufficient free space on %s (%d bytes free, need %d bytes + %d MiB headroom)", destDir, fsInfo.FreeBytes, sourceSize, usbShadowFreeHeadroomBytes>>20),
		}
	}
	return nil
}

// backupWorkingDBToUSBWithPreflight builds a standalone SQLite Online Backup
// artifact on the working filesystem first so WAL contents are included in the
// preflight size check before writing to the boot device.
func (sm *SnapshotManager) backupWorkingDBToUSBWithPreflight(ctx context.Context, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	validDest, err := validateSnapshotPath(dest)
	if err != nil {
		return fmt.Errorf("validating backup destination: %w", err)
	}

	stageBase := ""
	if dbPath := sm.db.Path(); dbPath != "" && dbPath != ":memory:" {
		stageBase = filepath.Dir(dbPath)
	}
	stageDir, err := os.MkdirTemp(stageBase, "vault-usb-stage-*")
	if err != nil && stageBase != "" {
		stageDir, err = os.MkdirTemp("", "vault-usb-stage-*")
	}
	if err != nil {
		return fmt.Errorf("creating USB shadow staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	stageFile := filepath.Join(stageDir, "vault.db")
	if err := sm.db.BackupToFile(ctx, stageFile); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := sm.preflightUSBShadow(stageFile, validDest); err != nil {
		return err
	}

	sm.writeMu.Lock()
	defer sm.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	tmp := validDest + ".tmp"
	_ = removeValidated(tmp)
	if err := copyFileContext(ctx, stageFile, tmp, sm.afterUSBChunkCopy); err != nil {
		_ = removeValidated(tmp)
		return fmt.Errorf("copy staged USB backup: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = removeValidated(tmp)
		return err
	}
	if err := renameValidated(tmp, validDest); err != nil {
		_ = removeValidated(tmp)
		return fmt.Errorf("activating snapshot: %w", err)
	}
	return nil
}

// copySnapshotArtifactContext copies the primary snapshot file to dest in
// bounded chunks, checking ctx between chunks and before activating the file.
func (sm *SnapshotManager) copySnapshotArtifactContext(ctx context.Context, snapshotPath, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	validSnap, err := validateSnapshotPath(snapshotPath)
	if err != nil {
		return fmt.Errorf("validating snapshot source: %w", err)
	}
	// Callers pass an already-validated dest; re-validate so this function is
	// safe standalone (same pattern as backupWorkingDBToPath).
	validDest, err := validateSnapshotPath(dest)
	if err != nil {
		return fmt.Errorf("validating USB copy destination: %w", err)
	}
	dest = validDest

	sm.writeMu.Lock()
	defer sm.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Stat under writeMu so the recorded mtime matches the bytes copied —
	// a concurrent flush cannot swap the snapshot between stat and copy.
	fi, err := statValidated(validSnap)
	if err != nil {
		return fmt.Errorf("stat snapshot source: %w", err)
	}
	if _, err := statValidated(filepath.Dir(dest)); err != nil {
		return fmt.Errorf("stat USB backup directory: %w", err)
	}
	if err := sm.preflightUSBShadow(validSnap, dest); err != nil {
		return err
	}

	tmp := dest + ".tmp"
	_ = removeValidated(tmp)
	if err := copyFileContext(ctx, validSnap, tmp, sm.afterUSBChunkCopy); err != nil {
		_ = removeValidated(tmp)
		return fmt.Errorf("copy snapshot artifact: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = removeValidated(tmp)
		return err
	}
	if err := chtimesValidated(tmp, fi.ModTime(), fi.ModTime()); err != nil {
		log.Printf("Warning: preserving snapshot mtime on USB copy: %v", err)
	}
	if err := ctx.Err(); err != nil {
		_ = removeValidated(tmp)
		return err
	}
	if err := renameValidated(tmp, dest); err != nil {
		_ = removeValidated(tmp)
		return fmt.Errorf("activating USB copy: %w", err)
	}
	return nil
}

// retireUSBShadowArtifacts removes strictly allowlisted USB shadow and temp
// filenames owned by Vault inside the validated parent directory.
func retireUSBShadowArtifacts(usbPath string) error {
	if usbPath == "" {
		return nil
	}
	validPath, err := validateSnapshotPath(usbPath)
	if err != nil {
		return fmt.Errorf("validating USB backup path: %w", err)
	}
	dir := filepath.Dir(validPath)
	base := filepath.Base(validPath)
	targets := []string{
		base,
		base + ".tmp",
		base + "-wal",
		base + "-shm",
		base + "-journal",
		base + ".tmp-wal",
		base + ".tmp-shm",
		base + ".tmp-journal",
	}
	removed, err := safepath.RemoveAllowlistedFiles(dir, targets)
	if removed > 0 {
		log.Printf("Removed %d USB shadow artifact(s) from %s", removed, dir)
	}
	return err
}

// IntegrityCheck runs PRAGMA integrity_check on the working database.
// Convenience for the restore fallback chain.
func (sm *SnapshotManager) IntegrityCheck() error {
	return sm.db.IntegrityCheck()
}

// HasConfiguration reports whether the working database holds at least one
// job or storage destination. Convenience for the restore fallback chain.
func (sm *SnapshotManager) HasConfiguration(ctx context.Context) (bool, error) {
	summary, err := sm.db.ValidateHasConfiguration(ctx)
	if err != nil {
		return false, fmt.Errorf("checking restored configuration: %w", err)
	}
	return summary.HasConfiguration, nil
}

// copySnapshotPrivately validates a snapshot's location and copies it, with its
// -wal sidecar, through a pinned handle into a daemon-owned private directory.
// SQLite only takes a pathname, so restoring from this copy means a snapshot path
// swapped for a symlink after validation cannot feed the daemon another file. The
// WAL comes along because it can hold committed changes after an abrupt stop.
func copySnapshotPrivately(path string) (string, func(), error) {
	cleaned, err := safepath.CheckSnapshotLocation(path)
	if err != nil {
		return "", nil, fmt.Errorf("validating snapshot path: %w", err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(cleaned))
	if err != nil {
		return "", nil, fmt.Errorf("resolving snapshot directory: %w", err)
	}
	name := filepath.Base(cleaned)
	// Checked again in resolved form: the handle below follows no symlinks, so
	// this is the location actually read even if the path changed just now.
	if _, err := safepath.CheckSnapshotLocation(filepath.Join(parent, name)); err != nil {
		return "", nil, fmt.Errorf("validating snapshot path: %w", err)
	}
	root, err := safepath.OpenPinnedDir(parent)
	if err != nil {
		return "", nil, fmt.Errorf("opening snapshot directory: %w", err)
	}
	defer root.Close()
	dir, err := os.MkdirTemp("", "vault-snapshot-restore-*") // mode 0700
	if err != nil {
		return "", nil, fmt.Errorf("creating private snapshot copy: %w", err)
	}
	remove := func() { _ = os.RemoveAll(dir) }
	if err := copyRegularFromRoot(root, name, filepath.Join(dir, "snapshot.db")); err != nil {
		remove()
		return "", nil, fmt.Errorf("copying snapshot %s: %w", cleaned, err)
	}
	wal := filepath.Join(dir, "snapshot.db-wal")
	if err := copyRegularFromRoot(root, name+"-wal", wal); err != nil && !errors.Is(err, os.ErrNotExist) {
		remove()
		return "", nil, fmt.Errorf("copying snapshot WAL %s-wal: %w", cleaned, err)
	}
	return filepath.Join(dir, "snapshot.db"), remove, nil
}

// copyRegularFromRoot copies the regular file name from root to dst, mode 0600.
func copyRegularFromRoot(root *os.Root, name, dst string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	src, err := root.Open(name)
	if err != nil {
		return err
	}
	defer src.Close()
	if opened, err := src.Stat(); err != nil || !opened.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- dst is inside a directory this process just created
	if err != nil {
		return err
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// RestoreFromPath restores the database from the specified source path.
// Returns an error if the file doesn't exist or restoration fails.
func (sm *SnapshotManager) RestoreFromPath(sourcePath string) error {
	validPath, err := validateSnapshotPath(sourcePath)
	if err != nil {
		return fmt.Errorf("validating source path: %w", err)
	}

	if _, err := os.Lstat(validPath); os.IsNotExist(err) {
		return fmt.Errorf("snapshot file does not exist: %s", validPath)
	}
	privateCopy, removeCopy, err := copySnapshotPrivately(validPath)
	if err != nil {
		return err
	}
	defer removeCopy()

	conn, err := sm.db.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Close()

	err = conn.Raw(func(driverConn any) error {
		type restorer interface {
			NewRestore(string) (*sqlite.Backup, error)
		}
		bck, err := driverConn.(restorer).NewRestore(privateCopy)
		if err != nil {
			return err
		}
		for more := true; more; {
			more, err = bck.Step(-1)
			if err != nil {
				return err
			}
		}
		return bck.Finish()
	})
	if err != nil {
		return fmt.Errorf("restore from %s: %w", validPath, err)
	}

	sm.mu.Lock()
	sm.lastSnapshot = time.Now()
	sm.mu.Unlock()
	return nil
}

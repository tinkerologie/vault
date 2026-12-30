package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/tempdir"
	"github.com/tinkerologie/vault/internal/unraid"
)

// FolderHandler implements Handler for arbitrary filesystem directories.
// It backs up directory trees as tar.gz archives (reusing the tarDirectory/
// untarDirectory helpers from container.go).
type FolderHandler struct{}

// NewFolderHandler creates a new FolderHandler.
func NewFolderHandler() (*FolderHandler, error) {
	return &FolderHandler{}, nil
}

// ListItems returns well-known folder presets on Unraid (e.g. Flash Drive).
// Custom folder paths are managed by the frontend and stored in job_items.
func (h *FolderHandler) ListItems() ([]BackupItem, error) {
	items := []BackupItem{}

	// Flash Drive preset — always listed if /boot exists.
	if info, err := os.Stat(flashBootRoot); err == nil && info.IsDir() {
		// New Flash Drive items start with the whole drive and logs/ left out.
		settings := map[string]any{
			"path":                   flash.Root,
			"preset":                 flash.Preset,
			flash.SettingScope:       flash.ScopeFull,
			flash.SettingIncludeLogs: false,
		}
		// When the Recycle Bin plugin is installed it keeps deleted files in a
		// per-share ".Recycle.Bin" folder (on flash, /boot/.Recycle.Bin). Offer
		// it as a recommended exclusion so the UI can pre-fill it and users
		// don't back up their trash (issue #204).
		if unraid.RecycleBinInstalled() {
			settings["recommended_exclusions"] = []string{unraid.RecycleBinDir}
		}
		items = append(items, BackupItem{
			Name:     "Flash Drive",
			Type:     "folder",
			Settings: settings,
		})
	}

	return items, nil
}

// Backup creates a tar.gz archive of the configured path.
// If item.Settings["changed_since"] is set (RFC3339 timestamp), only files
// modified after that time are included (for incremental/differential backups).
func (h *FolderHandler) Backup(ctx context.Context, item BackupItem, destDir string, progress ProgressFunc) (*BackupResult, error) {
	result := &BackupResult{ItemName: item.Name}
	item, flashOpts, isFlash := flashAwareItem(item)

	srcPath, _ := item.Settings["path"].(string)
	if srcPath == "" {
		return nil, fmt.Errorf("folder path not specified in settings")
	}

	srcPath = filepath.Clean(srcPath)
	if _, err := safepath.CheckFolderLocation(srcPath); err != nil {
		return nil, fmt.Errorf("refusing to back up: %w", err)
	}

	// Preserve the user-configured path for folder_meta.json so that
	// restore targets the share path (e.g. /mnt/user/myshare), not the
	// internally-resolved cache path (e.g. /mnt/cache/myshare).
	originalPath := srcPath

	// Resolve symlinks so cache-only Unraid shares (which appear as
	// symlinks under /mnt/user/ pointing to /mnt/cache/) are traversed
	// correctly by filepath.Walk, which uses os.Lstat and does not follow
	// symbolic links.
	if resolved, err := filepath.EvalSymlinks(srcPath); err == nil {
		srcPath = resolved
	}

	if _, err := os.Stat(srcPath); err != nil {
		return nil, fmt.Errorf("source path not accessible: %w", err)
	}

	progress(item.Name, 5, "resolved source path "+srcPath)

	if err := os.MkdirAll(destDir, 0750); err != nil {
		return nil, fmt.Errorf("creating dest dir: %w", err)
	}

	progress(item.Name, 10, "archiving "+srcPath)

	// Skip wasted CPU on media-heavy folders by downgrading to no-op
	// compression when most of the source is already-compressed bytes.
	effectiveCompression := MaybeDowngradeCompression(srcPath, item.Compression)
	archiveName := "data.tar" + archiveExt(effectiveCompression)
	archivePath := filepath.Join(destDir, archiveName)

	// Determine if this is an incremental/differential backup.
	var changedSince time.Time
	if cs, ok := item.Settings["changed_since"].(string); ok && cs != "" {
		if t, err := time.Parse(time.RFC3339, cs); err == nil {
			changedSince = t
		}
	}

	// Honour user path exclusions (e.g. the flash drive's own recycle-bin
	// folder), matching the dedup BackupChunked path (issue #204).
	exclusions := extractExcludePaths(item.Settings)

	// When destDir (the staging directory) is located within srcPath, automatically
	// exclude it so the backup does not archive its own staging directory (issue #366).
	cleanDest := filepath.Clean(destDir)
	if resolvedDest, err := filepath.EvalSymlinks(destDir); err == nil {
		cleanDest = resolvedDest
	}
	isInside := func(rel string) bool {
		return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	excludeStaging := func(root, target string) {
		if rel, err := filepath.Rel(root, target); err == nil && isInside(rel) {
			parent := filepath.Dir(target)
			if filepath.Base(parent) == tempdir.StageDirName {
				if relParent, err := filepath.Rel(root, parent); err == nil && isInside(relParent) {
					exclusions = append(exclusions, relParent)
					return
				}
			}
			exclusions = append(exclusions, rel)
		}
	}
	excludeStaging(srcPath, cleanDest)
	if originalPath != srcPath {
		excludeStaging(originalPath, destDir)
	}

	// Previous backup's effective listing (item-relative paths), used to detect
	// NEW files with stale mtimes in differential/incremental runs (issue #320).
	prevPaths := prevListingSet(item.Settings)

	// SQLite Online Backup (#791): opt-in for folder items. The snapshots
	// stage in destDir, which the exclusions above already keep out of the
	// archive when it lies inside the source.
	var sq *sqliteItemSnapshots
	if !isFlash && SQLiteOnlineBackupEnabled("folder", item.Settings) {
		if readOnlyFilesystem(srcPath) {
			log.Printf("engine: %s: %s is read-only; SQLite Online Backup skipped", item.Name, srcPath)
		} else {
			sq = newSQLiteItemSnapshots(item.Name, destDir)
			var releaseSQLite func()
			var ref time.Time
			if !changedSince.IsZero() {
				ref = sqliteReference(item.Settings)
			}
			ctx, releaseSQLite = sq.prepareVolume(ctx, sqliteVolume{
				Root: srcPath, Label: originalPath, Exclusions: exclusions,
				ChangedSince: ref, Parent: parentInListing(prevPaths),
			})
			defer releaseSQLite()
		}
	}

	// Files the archiver could not read intact are reported rather than
	// aborting the run — a single bad block used to fail every flash backup
	// until the offending file was deleted (issue #393).
	// Size the work first so archiving reports real progress (#456).
	ctx, _ = ensureItemProgress(ctx, item.Name, PhaseProcessing, func() (int64, int64) {
		files, bytes, _ := scanTotals(ctx, item.Name, srcPath, exclusions, changedSince, prevPaths)
		return files, bytes
	})

	var skippedFiles []string
	if !changedSince.IsZero() {
		// Incremental/differential: only archive files modified since the reference time.
		var err error
		if skippedFiles, err = tarDirectoryFilteredReporting(ctx, srcPath, archivePath, changedSince, exclusions, effectiveCompression, prevPaths); err != nil {
			return nil, fmt.Errorf("archiving changed files in %s: %w", srcPath, err)
		}
	} else {
		var err error
		if skippedFiles, err = tarDirectoryReporting(ctx, srcPath, archivePath, exclusions, effectiveCompression); err != nil {
			return nil, fmt.Errorf("archiving %s: %w", srcPath, err)
		}
	}
	recordSkippedFiles(result, skippedFiles)
	recordSpecialFiles(ctx, result, srcPath)
	result.Files = append(result.Files, backupFileInfo(archivePath))

	// Best-effort sidecar index for partial restore. Failures here are
	// logged via the returned error path but never abort the backup —
	// without the index, restore simply falls back to whole-archive
	// extraction (its prior behaviour).
	if err := WriteTarIndex(archivePath); err != nil {
		// Treat indexing as advisory: log and continue.
		_ = err
	} else {
		result.Files = append(result.Files, backupFileInfo(archivePath+IndexSuffix))
	}

	// Authoritative point-in-time listing (full effective file set after
	// exclusions) — lets chain restore prune files deleted or newly excluded
	// since the base full backup (issue #231). Best-effort like the index.
	if err := writeEffectiveListing(srcPath, archivePath, exclusions, listingSkips(ctx, skippedFiles), listingSnapshots(ctx)); err != nil {
		_ = err
	} else {
		result.Files = append(result.Files, backupFileInfo(archivePath+ListingSuffix))
	}

	// Store source path metadata so restore knows the original location.
	// Use the pre-resolution path so restores target the user-configured
	// share path, not the internal symlink target.
	progress(item.Name, 90, "writing folder metadata")

	metaPath := filepath.Join(destDir, "folder_meta.json")
	meta := map[string]any{"path": originalPath, "name": item.Name}
	if isFlash {
		// Recorded so the restore and ZIP export paths can recognise a Flash
		// Drive Backup, and its scope, from the archive alone.
		meta["preset"] = flash.Preset
		meta[flash.SettingScope] = flashOpts.Scope
		meta[flash.SettingIncludeLogs] = flashOpts.IncludeLogs
	}
	if !isFlash {
		if root := rootEntry(srcPath); root != nil {
			meta["root"] = root
		}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("encoding folder metadata: %w", err)
	}
	if err := os.WriteFile(metaPath, metaJSON, 0600); err != nil {
		return nil, fmt.Errorf("writing folder metadata: %w", err)
	}
	result.Files = append(result.Files, backupFileInfo(metaPath))

	// Folder items carry no Database Dump metadata file: the report alone
	// drives the Partial Backup and the size history.
	if rep, ok := sq.report(); ok {
		ReportDatabaseDump(ctx, result, rep)
	}

	progress(item.Name, 100, "backup complete")
	result.Success = true
	return result, nil
}

// flashBootRoot is the boot drive the Flash Drive scopes resolve under. A
// variable so fixture tests can point it at a temporary tree.
var flashBootRoot = flash.Root

// flashAwareItem routes a Flash Drive item (a folder item with the flash
// preset) through the Flash Drive rules: its source becomes the scope's root,
// whatever path it was saved with, and the safety exclusion floor (plus logs/
// unless opted in) is added to the user's exclusions. Any other item is
// returned unchanged, so custom folder items that point at /boot keep their
// own behaviour. The caller's settings map is not modified.
func flashAwareItem(item BackupItem) (BackupItem, flash.Options, bool) {
	if !flash.IsPresetSettings(item.Settings) {
		return item, flash.Options{}, false
	}
	opts := flash.OptionsFrom(item.Settings)
	settings := make(map[string]any, len(item.Settings)+2)
	for k, v := range item.Settings {
		settings[k] = v
	}
	settings["path"] = opts.SourcePath(flashBootRoot)
	settings["exclude_paths"] = append(slices.Clone(extractExcludePaths(item.Settings)), opts.Exclusions()...)
	item.Settings = settings
	return item, opts, true
}

// folderMeta is the part of folder_meta.json that a restore reads.
type folderMeta struct {
	Path string `json:"path"`
	// Root is the mode and owner of the folder itself, nil in backups from
	// before it was recorded.
	Root *dedup.ManifestEntry `json:"root"`
}

// decodeFolderMeta returns the zero value for metadata that does not parse.
func decodeFolderMeta(data []byte) folderMeta {
	var meta folderMeta
	if json.Unmarshal(data, &meta) != nil {
		return folderMeta{}
	}
	return meta
}

// Restore extracts the backup archive to its original path or an override destination.
func (h *FolderHandler) Restore(ctx context.Context, item BackupItem, sourceDir string, progress ProgressFunc) error {
	progress(item.Name, 10, "reading metadata")

	// Check for restore destination override first.
	destPath, _ := item.Settings["restore_destination"].(string)

	isCustom := destPath != ""

	// Fall back to path from settings.
	if destPath == "" {
		destPath, _ = item.Settings["path"].(string)
	}
	imported := ctx.Value(pathFromOtherServerKey{}) != nil
	fromJob := !isCustom && destPath != "" && !imported

	// Try reading stored metadata if settings don't have the path. It comes
	// from backup storage, so it gets the operator-destination policy below
	// and never the wider allowance a local job's own path has.
	var meta folderMeta
	if data, err := os.ReadFile(filepath.Join(sourceDir, "folder_meta.json")); err == nil { // #nosec G304 — sourceDir + fixed filename
		meta = decodeFolderMeta(data)
	}
	if destPath == "" {
		destPath = meta.Path
	}

	if destPath == "" {
		return fmt.Errorf("cannot determine restore path: no path in settings or metadata")
	}
	if err := flash.CheckBootRootTarget(destPath); err != nil {
		return err
	}
	if err := refuseFlashBootRestore(item, sourceDir, destPath); err != nil {
		return err
	}

	if imported {
		if err := CheckOtherServerFolderTarget(destPath); err != nil {
			return err
		}
	}

	var err error
	target, reviewed := ctx.Value(reviewedFolderTargetKey{}).(ReviewedFolderTarget)
	if reviewed {
		if err := target.Check(); err != nil {
			return err
		}
		destPath = target.Resolved
	} else {
		destPath, err = ResolveFolderRestoreTarget(destPath, fromJob)
		if err != nil {
			return err
		}
	}

	if err := refuseFlashBootRestore(item, sourceDir, destPath); err != nil {
		return err
	}
	if err := flash.CheckBootRootTarget(destPath); err != nil {
		return err
	}

	progress(item.Name, 30, "restoring to "+destPath)

	archivePath, err := findArchive(sourceDir, "data.tar")
	if err != nil {
		return fmt.Errorf("backup archive not found: %w", err)
	}

	root := planRestoredRoot(ctx, item, destPath, reviewed && target.Original || !reviewed && !isCustom)
	if reviewed {
		err = createReviewedFolder(destPath)
	} else {
		err = mkdirRestored(destPath, 0o750)
	}
	if err != nil {
		return fmt.Errorf("creating restore dir %s: %w", destPath, err)
	}

	// Partial-restore filter from the file-picker. nil = extract everything
	// (the legacy whole-archive path).
	include := extractRestoreFilePaths(item.Settings)

	// Replace the target rather than merging into it, when the restore asked
	// for that (issue #321). Declines for a partial restore, which would
	// otherwise delete every file the user did not pick.
	if reviewed {
		if clean, _ := item.Settings[SettingCleanDestination].(bool); clean {
			if err := clearPinnedRestoreTarget(destPath); err != nil {
				return err
			}
		}
	} else if err := cleanRestoreDestination(item, destPath, include); err != nil {
		return err
	}

	ctx, _ = ensureItemProgress(ctx, item.Name, PhaseProcessing, nil)
	if err := untarDirectoryFiltered(ctx, archivePath, destPath, include); err != nil {
		return fmt.Errorf("extracting to %s: %w", destPath, err)
	}
	root.apply(meta.Root)

	progress(item.Name, 100, "restore complete")
	return nil
}

// BackupChunked walks the source tree and writes every regular file's content
// into the dedup repo, accumulating a Manifest that lists per-file chunk IDs.
// Returns the manifest's chunk ID (the runner persists it as
// restore_point.manifest_id). The repo's Flush is NOT called here — the
// runner flushes once per backup run after all items complete, to amortise
// packer flushes across multiple items.
//
// Symbolic links are recorded in Manifest.Links and never followed. Sockets,
// fifos, and other non-regular files are skipped with a log line; the run
// continues. Directories are recorded with their permission
// bits so Restore can recreate them with the same mode. Empty files produce
// a manifest entry with zero chunks (not an error).
func (h *FolderHandler) BackupChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.ID, error) {
	item, _, isFlash := flashAwareItem(item)
	if p, _ := item.Settings["path"].(string); p != "" {
		if _, err := safepath.CheckFolderLocation(p); err != nil {
			return dedup.ID{}, fmt.Errorf("refusing to back up: %w", err)
		}
	}
	// SQLite Online Backup (#791), opt-in for folder items, runs only once
	// the path is authorised. The snapshots stage where the runner points
	// Database Dumps; a RAM-backed staging directory is capped.
	var sq *sqliteItemSnapshots
	if p, _ := item.Settings["path"].(string); p != "" && !isFlash && SQLiteOnlineBackupEnabled("folder", item.Settings) {
		root := filepath.Clean(p)
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		if readOnlyFilesystem(root) {
			log.Printf("engine: %s: %s is read-only; SQLite Online Backup skipped", item.Name, root)
		} else {
			stage, _ := ctx.Value(dumpStageDirKey{}).(string)
			sq = newSQLiteItemSnapshots(item.Name, stage)
			var ref time.Time
			if _, has := parseChangedSince(item.Settings); has && parent != nil {
				ref = sqliteReference(item.Settings)
			}
			var release func()
			ctx, release = sq.prepareVolume(ctx, sqliteVolume{
				Root: root, Label: filepath.Clean(p), Exclusions: extractExcludePaths(item.Settings),
				ChangedSince: ref, Parent: parentInManifest(parent),
			})
			defer release()
		}
	}
	id, err := h.backupChunkedWithPolicy(ctx, item, repo, parent, progress, safepath.CheckFolderLocation)
	if err == nil {
		if rep, ok := sq.report(); ok {
			ReportDatabaseDump(ctx, nil, rep)
		}
	}
	return id, err
}

// checkContainerMountSource authorizes a container mount source before
// backupMountChunked chunks it. A variable so tests can observe the decision:
// a named volume's real data directory cannot be created outside a Docker host.
var checkContainerMountSource = safepath.CheckContainerMountSource

// backupMountChunked chunks one container mount for ContainerHandler. The
// source is authorized as a container mount source, which also admits a
// named volume's data directory under /var/lib/docker (issue #746). It is
// unexported so a folder item, which users configure, can never reach it.
//
// readPath, when it differs from the item's path, is where the mount is
// actually read: a Snapshot-and-Resume snapshot of it (#799). The policy
// is checked on the mount's own path; readPath is a Vault-created snapshot
// of that path and never comes from settings.
func (h *FolderHandler) backupMountChunked(ctx context.Context, item BackupItem, readPath string, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.ID, error) {
	if p, _ := item.Settings["path"].(string); readPath != "" && readPath != p {
		if _, err := checkContainerMountSource(p); err != nil {
			return dedup.ID{}, fmt.Errorf("refusing to back up: %w", err)
		}
		settings := maps.Clone(item.Settings)
		settings["path"] = readPath
		item.Settings = settings
		return h.backupChunkedWithPolicy(ctx, item, repo, parent, progress, func(string) (string, error) { return readPath, nil })
	}
	return h.backupChunkedWithPolicy(ctx, item, repo, parent, progress, checkContainerMountSource)
}

// backupChunkedWithPolicy authorizes the item's path with policy, then chunks
// it and writes its manifest.
func (h *FolderHandler) backupChunkedWithPolicy(ctx context.Context, item BackupItem, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc, policy func(string) (string, error)) (dedup.ID, error) {
	if p, _ := item.Settings["path"].(string); p != "" {
		if _, err := policy(p); err != nil {
			return dedup.ID{}, fmt.Errorf("refusing to back up: %w", err)
		}
	}
	m, totalBytes, skipped, err := h.buildChunkedManifest(ctx, item, repo, parent, progress)
	if err != nil {
		return dedup.ID{}, err
	}
	manifestID, err := repo.PutManifest(item.Name, m)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("folder: write manifest for %q: %w", item.Name, err)
	}
	if progress != nil {
		msg := fmt.Sprintf("manifest written (%d entries, %s)", len(m.Files), humanizeBytes(float64(totalBytes)))
		if skipped > 0 {
			msg += fmt.Sprintf(", %d skipped", skipped)
		}
		progress(item.Name, 100, msg)
	}
	return manifestID, nil
}

// buildChunkedManifest performs the walk-and-chunk pass and returns the
// in-memory manifest WITHOUT persisting it, so a caller can attach extra
// out-of-tree data (e.g. PluginHandler's .plg installer) to the manifest
// before the single PutManifest. Returns the manifest, total bytes chunked,
// and the number of inaccessible paths that were skipped.
func (h *FolderHandler) buildChunkedManifest(ctx context.Context, item BackupItem, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.Manifest, int64, int, error) {
	srcPath, _ := item.Settings["path"].(string)
	if srcPath == "" {
		return dedup.Manifest{}, 0, 0, fmt.Errorf("folder: missing path setting")
	}
	srcPath = filepath.Clean(srcPath)
	// Resolve symlinks so cache-only Unraid shares (symlinks under
	// /mnt/user/ → /mnt/cache/) are traversed by filepath.Walk which
	// uses os.Lstat and does not follow symbolic links.
	if resolved, err := filepath.EvalSymlinks(srcPath); err == nil {
		srcPath = resolved
	}

	// Honour user exclusion patterns, matching the classic tar path
	// (tarDirectoryFiltered). For container volumes these arrive already
	// mapped to volume-relative paths via mapExclusionsToVolume.
	exclusions := extractExcludePaths(item.Settings)
	changedSince, hasChangedSince := parseChangedSince(item.Settings)
	chunker, err := dedup.NewChunker(repo.SplitterSecret())
	if err != nil {
		return dedup.Manifest{}, 0, 0, fmt.Errorf("folder: init chunker: %w", err)
	}

	// Open srcPath as a rooted handle so file opens during the walk go
	// through root.Open(rel) — race-safe against symlink TOCTOU traversal
	// (gosec G122). Matches the pattern used by tarDirectory in container.go.
	root, err := os.OpenRoot(srcPath)
	if err != nil {
		return dedup.Manifest{}, 0, 0, fmt.Errorf("folder: open source root: %w", err)
	}
	defer root.Close()

	// Size the tree first so chunking reports real progress (#456). Files
	// carried forward from the parent count as done when they are reached.
	ctx, counter := ensureItemProgress(ctx, item.Name, PhaseProcessing, func() (int64, int64) {
		files, bytes, _ := scanTotals(ctx, item.Name, srcPath, exclusions, time.Time{}, nil)
		return files, bytes
	})

	m := dedup.Manifest{Version: dedup.ManifestVersion, Item: item.Name, Files: map[string]dedup.ManifestEntry{}}
	if !flash.IsPresetSettings(item.Settings) {
		m.Root = rootEntry(srcPath)
	}
	sqlite := sqliteVolumeSetFrom(ctx)
	var totalBytes int64
	var skipped int
	if progress != nil {
		progress(item.Name, 10, "walking source tree "+srcPath)
	}
	err = filepath.Walk(srcPath, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			// An inaccessible SOURCE ROOT is a broken backup, not a skip —
			// silently succeeding with an empty manifest would mask it.
			if p == srcPath {
				return fmt.Errorf("folder: source path inaccessible: %w", walkErr)
			}
			// Log-and-skip inaccessible paths instead of aborting the whole
			// item — matching the classic tar path's semantics so the same
			// job doesn't hard-fail only on dedup destinations (issue #174).
			log.Printf("engine: chunked: skipping inaccessible path %s: %v", p, walkErr)
			skipped++
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, _ := filepath.Rel(srcPath, p)
		if rel == "." {
			return nil
		}
		// Skip excluded paths before recording or chunking. A matching
		// directory is pruned entirely (SkipDir) so its subtree is never
		// walked — common backup tools behave the same way (an absolute dir
		// pattern "is not saved and not traversed").
		if shouldExcludePath(rel, exclusions) || sqlite.omitted(p) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Links always come from this run's walk, never from the parent.
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := readSourceLink(root, rel)
			if err != nil {
				log.Printf("engine: chunked: skipping unreadable symlink %s: %v", rel, err)
				skipped++
				return nil
			}
			if m.Links == nil {
				m.Links = map[string]dedup.ManifestLink{}
			}
			uid, gid := fileOwner(info)
			m.Links[rel] = newManifestLink(target, info.ModTime(), uid, gid)
			return nil
		}
		entry := dedup.ManifestEntry{
			Mode:    recordedMode(info),
			ModTime: info.ModTime().UTC().Format(time.RFC3339),
			Size:    info.Size(),
			IsDir:   info.IsDir(),
		}
		setManifestOwner(&entry, info)
		if info.IsDir() {
			m.Files[rel] = entry
			return nil
		}
		if !info.Mode().IsRegular() {
			log.Printf("engine: skipping non-regular file %s (mode %v)", rel, info.Mode())
			return nil
		}
		// changed_since filtering is ONLY applied when a parent manifest is
		// supplied (differential/incremental) so an unchanged file can be
		// carried forward from the parent instead of being omitted — keeping
		// the resulting manifest COMPLETE for single-point restore. Deleted
		// files are never walked, so they are not carried forward and
		// deletions still take effect (issue #320).
		//
		// Without a parent (a full backup, a newly-added item, or a missing
		// parent manifest), there is nothing to carry forward from, so
		// changed_since is ignored and the tree is chunked FULLY. Applying the
		// filter with a nil parent would silently drop every file whose mtime
		// predates the reference — the literal "new items missing" data loss
		// class from issue #320.
		// A database replaced by a fresh SQLite snapshot (#791) is chunked
		// from the snapshot, never carried forward or read raw.
		// A parent entry that is itself a snapshot is carried forward only
		// while this run keeps that snapshot; otherwise the database is
		// stored afresh, so it never pairs with a newer raw -wal.
		if hasChangedSince {
			sqlite.recheckCarried(p, info.ModTime(), changedSince)
		}
		sub, snapshotted := sqlite.substitute(p)
		if parent != nil && hasChangedSince && !snapshotted && !info.ModTime().After(changedSince) {
			if pe, ok := parent.Files[rel]; ok && !pe.IsDir && (!pe.SQLiteSnapshot || sqlite.carriedSnapshot(p)) {
				m.Files[rel] = carriedEntry(pe, entry)
				counter.addBytes(info.Size())
				counter.addFile()
				return nil
			}
			// Not in the parent manifest: a NEW file whose mtime predates the
			// reference (e.g. copied in with timestamps preserved). Fall
			// through and chunk it so it is not silently dropped — carrying
			// forward is only valid when the parent already has the entry
			// (issue #320).
		}
		warnIfSparse(rel, info)
		var f *os.File
		var openErr error
		if snapshotted {
			f, openErr = os.Open(sub.staged) // #nosec G304 -- a Vault-staged snapshot
			entry.Size = sub.size
			entry.SQLiteSnapshot = true
		} else {
			f, openErr = root.Open(rel)
		}
		if openErr != nil && snapshotted {
			return fmt.Errorf("folder: opening SQLite snapshot of %s: %w", rel, openErr)
		}
		if openErr != nil {
			log.Printf("engine: chunked: skipping unopenable file %s: %v", rel, openErr)
			skipped++
			return nil
		}
		defer f.Close()
		ids := []dedup.ID{}
		if err := chunker.Split(f, func(chunk []byte) error {
			id, err := repo.Put(chunk)
			if err != nil {
				return err
			}
			ids = append(ids, id)
			counter.addBytes(int64(len(chunk)))
			return nil
		}); err != nil {
			return fmt.Errorf("folder: chunk %s: %w", rel, err)
		}
		entry.Chunks = ids
		m.Files[rel] = entry
		totalBytes += entry.Size
		counter.addFile()
		if progress != nil {
			progress(item.Name, -1, fmt.Sprintf("chunked %s", rel))
		}
		return nil
	})
	if err != nil {
		return dedup.Manifest{}, 0, 0, fmt.Errorf("folder: walk %q: %w", item.Name, err)
	}

	if progress != nil {
		progress(item.Name, 90, fmt.Sprintf("chunking complete (%d entries, %s)", len(m.Files), humanizeBytes(float64(totalBytes))))
	}

	if skipped > 0 {
		log.Printf("engine: chunked: %s: %d inaccessible path(s) skipped", item.Name, skipped)
	}
	return m, totalBytes, skipped, nil
}

// RestoreChunked reads the Manifest at manifestID and reconstructs the file
// tree under destPath. Directories are restored first (sorted shallowest-to-
// deepest) with their recorded mode (defaulting to 0o755 when zero), then
// files are written in sorted order for determinism. Each file's chunks are
// fetched in order and concatenated; mtime is preserved via os.Chtimes.
// Empty files (zero chunks) are created as zero-byte files. Symbolic links are
// created last, so nothing is written through one (see chunkedTree).
func (h *FolderHandler) RestoreChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, manifestID dedup.ID, destPath string, progress ProgressFunc) error {
	if custom, _ := item.Settings["restore_destination"].(string); custom != "" {
		if _, err := safepath.CheckCustomRestoreDestination(custom); err != nil {
			return err
		}
	} else if destPath != "" {
		if _, err := safepath.CheckFolderLocation(destPath); err != nil {
			return err
		}
	}
	if ctx.Value(pathFromOtherServerKey{}) != nil {
		custom, _ := item.Settings["restore_destination"].(string)
		path, _ := item.Settings["path"].(string)
		if err := CheckOtherServerFolderTarget(cmp.Or(destPath, custom, path)); err != nil {
			return err
		}
	}
	tree, err := h.restoreChunkedTreeContent(ctx, item, repo, manifestID, destPath, progress)
	if err != nil {
		return err
	}
	if err := tree.finish(ctx); err != nil {
		return err
	}
	tree.root.apply(tree.manifest.Root)
	return nil
}

// restoreChunkedTree extracts a manifest into destPath. Callers authorize the
// destination; container volumes and plugin configs have their own policies.
func (h *FolderHandler) restoreChunkedTree(ctx context.Context, item BackupItem, repo ContainerRestoreRepository, manifestID dedup.ID, destPath string, progress ProgressFunc) error {
	tree, err := h.restoreChunkedTreeContent(ctx, item, repo, manifestID, destPath, progress)
	if err != nil {
		return err
	}
	return tree.finish(ctx)
}

// restoreChunkedTreeContent is restoreChunkedTree without the last step: the
// caller must finish the returned tree once nothing more will be written.
func (h *FolderHandler) restoreChunkedTreeContent(ctx context.Context, item BackupItem, repo ContainerRestoreRepository, manifestID dedup.ID, destPath string, progress ProgressFunc) (*chunkedTree, error) {
	if destPath == "" {
		if rd, ok := item.Settings["restore_destination"].(string); ok && rd != "" {
			destPath = rd
		} else if p, ok := item.Settings["path"].(string); ok && p != "" {
			destPath = p
		}
	}
	if destPath == "" {
		return nil, fmt.Errorf("cannot determine restore path: no path in settings or argument")
	}

	normalizedDestPath, err := normalizeRestorePath(destPath)
	if err != nil {
		return nil, err
	}
	destPath = normalizedDestPath
	// Refuse what the item and target alone settle before fetching the
	// manifest; its files are checked once it is here.
	if err := refuseBootDriveChunked(item, dedup.Manifest{}, destPath); err != nil {
		return nil, err
	}

	m, err := repo.GetManifest(manifestID)
	if err != nil {
		return nil, err
	}
	if err := refuseBootDriveChunked(item, m, destPath); err != nil {
		return nil, err
	}
	// Before the destination is cleared.
	if err := m.ValidateLinks(); err != nil {
		return nil, err
	}

	custom, _ := item.Settings["restore_destination"].(string)
	root := planRestoredRoot(ctx, item, destPath, custom == "")
	if err := cleanRestoreDestination(item, destPath, extractRestoreFilePaths(item.Settings)); err != nil {
		return nil, err
	}
	tree, err := h.restoreChunkedEntries(ctx, item, m, repo.Get, destPath, progress)
	if err != nil {
		return nil, err
	}
	tree.root = root
	return tree, nil
}

func (h *FolderHandler) restoreChunkedEntries(ctx context.Context, item BackupItem, m dedup.Manifest, get func(dedup.ID) ([]byte, error), destPath string, progress ProgressFunc) (*chunkedTree, error) {
	// Split entries into dirs and files so we can MkdirAll before writing
	// any file content. Manifest paths originated from filepath.Walk at
	// backup time so they should be clean relative paths, but the manifest
	// is stored off-host and could in principle be tampered with — every
	// entry path is therefore re-validated through safepath.JoinEntry
	// to guarantee the resulting path stays inside destPath (CWE-22).
	// Honour the partial-restore file picker: when restore_file_paths is
	// set, only reconstruct the selected entries (and descendants of any
	// selected directory) — mirroring untarDirectoryFiltered's semantics.
	includePaths := extractRestoreFilePaths(item.Settings)
	include := newIncludeSet(includePaths)

	var dirs, files []string
	for p, e := range m.Files {
		if !include.matches(p) {
			continue
		}
		if e.IsDir {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
	}
	var links []string
	for p := range m.Links {
		if include.matches(p) {
			links = append(links, p)
		}
	}
	if _, inChain := chainStepFrom(ctx); !inChain {
		// Before anything is written.
		if err := include.missingError(); err != nil {
			return nil, err
		}
	}
	if len(includePaths) > 0 {
		// The picker sends leaf files, so the directories that contain them
		// never match the filter. Restore their recorded mode and owner too,
		// instead of leaving them to the file-parent MkdirAll as daemon-owned
		// 0755 (#442).
		dirs = append(dirs, manifestAncestorDirs(m.Files, dirs, slices.Concat(files, links))...)
	}
	sort.Strings(dirs)
	// Directory metadata is applied after every file is written: a directory
	// restored read-only, or owned by an account the daemon is not, would
	// otherwise block the writes that still have to happen inside it.
	dirMetas := make([]chunkedDirMeta, 0, len(dirs))
	cleanDest := filepath.Clean(destPath)
	destPrefix := cleanDest + string(filepath.Separator)
	for _, d := range dirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		full, err := safepath.JoinEntry(destPath, d, true)
		if err != nil {
			return nil, fmt.Errorf("restore mkdir %s: %w", d, err)
		}
		if (full != cleanDest && !strings.HasPrefix(full, destPrefix)) || strings.Contains(full, "../") || !restorePathSafe(full) {
			return nil, fmt.Errorf("refusing to restore directory to suspicious path %q", full)
		}
		if err := resolveWithinBase(destPath, full); err != nil {
			return nil, fmt.Errorf("restore mkdir %s: %w", d, err)
		}
		mode := os.FileMode(m.Files[d].Mode)
		if mode == 0 {
			mode = 0o755
		}
		// Writable by the daemon while the restore runs whatever the recorded
		// mode is — the files inside still have to be written. The real mode
		// is applied in the deferred pass at the end.
		if err := mkdirOverLink(ctx, cleanDest, full, mode, len(includePaths) > 0); err != nil {
			return nil, fmt.Errorf("restore mkdir %s: %w", d, err)
		}
		uid, gid := m.Files[d].Owner()
		dirMetas = append(dirMetas, chunkedDirMeta{full: full, mode: mode, uid: uid, gid: gid})
	}

	sort.Strings(files)
	// The manifest knows exactly what will be written, so restore progress
	// is determinate from the start (#456).
	var restoreBytes int64
	for _, fp := range files {
		restoreBytes += m.Files[fp].Size
	}
	ctx, counter := ensureItemProgress(ctx, item.Name, PhaseProcessing, func() (int64, int64) {
		return int64(len(files)), restoreBytes
	})
	sqliteGuard := newSQLiteRestoreGuard()
	for _, fp := range files {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		e := m.Files[fp]
		full, err := safepath.JoinEntry(destPath, fp, false)
		if err != nil {
			return nil, fmt.Errorf("restore %s: %w", fp, err)
		}
		if !strings.HasPrefix(full, destPrefix) || strings.Contains(full, "../") || !restorePathSafe(full) {
			return nil, fmt.Errorf("refusing to restore to suspicious path %q", full)
		}
		if err := resolveWithinBase(destPath, full); err != nil {
			return nil, fmt.Errorf("restore %s: %w", fp, err)
		}
		if err := mkdirRestored(filepath.Dir(full), 0o755); err != nil {
			return nil, err
		}
		mode := os.FileMode(e.Mode)
		if mode == 0 {
			mode = 0o644
		}
		var written int64
		err = writeOverLink(cleanDest, full, mode, func(out *os.File) error {
			hw := sqliteGuard.writer(out)
			for _, cid := range e.Chunks {
				if err := ctx.Err(); err != nil {
					return err
				}
				body, err := get(cid)
				if err != nil {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, err := hw.Write(body); err != nil {
					return err
				}
				written += int64(len(body))
				counter.addBytes(int64(len(body)))
			}
			sqliteGuard.note(fp, hw)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("restore %s: %w", fp, err)
		}
		RestoreTallyFrom(ctx).Add(written)
		counter.addFile()
		// O_CREATE only applies the mode when it creates the file, so a
		// restore over an existing tree needs the mode set explicitly.
		uid, gid := e.Owner()
		fileTime, _ := time.Parse(time.RFC3339, e.ModTime)
		applyRestoredMeta(cleanDest, full, restoredMeta{mode: &mode, uid: uid, gid: gid, modTime: fileTime})
		if progress != nil {
			progress(item.Name, -1, fmt.Sprintf("restored %s", fp))
		}
	}
	// Before any directory goes back to its recorded (possibly read-only)
	// mode, drop sidecars that would be replayed over a restored database.
	if err := sqliteGuard.clear(cleanDest); err != nil {
		return nil, err
	}
	return &chunkedTree{base: cleanDest, manifest: m, links: links, dirs: dirMetas}, nil
}

// manifestAncestorDirs returns the manifest directory entries that are
// ancestors of the matched entries but were not matched themselves. Only
// directories recorded in the manifest are returned, so a partial restore
// never creates a directory the backup did not contain.
func manifestAncestorDirs(entries map[string]dedup.ManifestEntry, matchedDirs, matchedFiles []string) []string {
	seen := make(map[string]struct{}, len(matchedDirs))
	for _, d := range matchedDirs {
		seen[d] = struct{}{}
	}
	var out []string
	for _, p := range slices.Concat(matchedDirs, matchedFiles) {
		for parent := path.Dir(p); parent != "." && parent != "/" && parent != ""; parent = path.Dir(parent) {
			if _, ok := seen[parent]; ok {
				break
			}
			seen[parent] = struct{}{}
			if e, ok := entries[parent]; ok && e.IsDir {
				out = append(out, parent)
			}
		}
	}
	return out
}

// extractRestoreFilePaths reads the "restore_file_paths" setting injected
// by the runner from the API and returns it as a []string. The setting can
// arrive as []string (direct call), []any (decoded from JSON), or be
// absent — all three cases produce a sensible result. Returns nil for the
// "extract everything" case so callers can use the result directly.
func extractRestoreFilePaths(settings map[string]any) []string {
	raw, ok := settings["restore_file_paths"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// extractExcludePaths reads the "exclude_paths" setting and returns it as a
// []string. The setting can arrive as []string (delegated from
// ContainerHandler.BackupChunked, which maps container-side exclusions to
// volume-relative paths) or []any (decoded straight from a job's JSON
// settings). Returns nil when absent so callers can use the result directly.
func extractExcludePaths(settings map[string]any) []string {
	raw, ok := settings["exclude_paths"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// refuseBootDriveChunked applies the boot-drive boundary to a deduplicated
// restore into destPath: no folder over /boot, /boot/config or a folder that
// contains them, and no Flash Drive Backup onto the boot drive at all. A
// deduplicated point records no source path, so an older Flash Drive Backup
// whose Job item has lost the preset is known by its files.
func refuseBootDriveChunked(item BackupItem, m dedup.Manifest, destPath string) error {
	if err := refuseFlashBootRestore(item, "", destPath); err != nil {
		return err
	}
	if err := flash.CheckBootRootTarget(destPath); err != nil {
		return err
	}
	if _, bootTree := flash.LooksLikeBootTree(func(p string) bool { _, ok := m.Files[p]; return ok }); bootTree {
		return flash.CheckRestoreTarget(destPath)
	}
	return nil
}

// refuseFlashBootRestore is the engine's own copy of the boot-drive boundary
// the runner enforces: a Flash Drive item (flash preset in its settings, or a
// folder_meta.json in sourceDir whose preset or recorded source path says so)
// is never extracted onto the live boot drive, whichever caller reached the
// engine.
func refuseFlashBootRestore(item BackupItem, sourceDir, destPath string) error {
	isFlash := flash.IsPresetSettings(item.Settings)
	if !isFlash && sourceDir != "" {
		if data, err := os.ReadFile(filepath.Join(sourceDir, "folder_meta.json")); err == nil { // #nosec G304 -- sourceDir is private staging plus a fixed name
			_, isFlash = flash.FromFolderMeta(data)
		}
	}
	if !isFlash {
		return nil
	}
	return flash.CheckRestoreTarget(destPath)
}

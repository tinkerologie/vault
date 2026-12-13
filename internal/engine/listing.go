package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
)

// ListingSuffix is appended to an archive path to derive the effective-listing
// sidecar filename: data.tar.zst -> data.tar.zst.listing.json.
//
// Unlike the tar index (which describes only the files INSIDE this archive —
// for an incremental, just the changed files), the listing records the FULL
// effective file set of the source at backup time, after exclusions. The
// chain-restore prune pass uses it as the authoritative point-in-time file
// set so files deleted or newly excluded after the base full backup are not
// resurrected by the chain overlay (issue #231).
const ListingSuffix = ".listing.json"

// WriteEffectiveListing walks srcPath with the same exclusion semantics as
// the archive walk and writes the full effective listing sidecar next to the
// archive. Files the archiver skipped (e.g. unreadable bad blocks or permission
// errors) can be passed in skipped; they are omitted from the listing so
// subsequent differential/incremental runs do not treat them as already
// captured (issues #320, #393). Best-effort from the engine's perspective — callers
// may log and ignore failures; without a listing, chain restore simply skips
// the prune pass (its prior behaviour).
func WriteEffectiveListing(srcPath, archivePath string, exclusions []string, skipped ...[]string) error {
	var skip []string
	if len(skipped) > 0 {
		skip = skipped[0]
	}
	return writeEffectiveListing(srcPath, archivePath, exclusions, skip, nil)
}

// writeEffectiveListing is WriteEffectiveListing that also marks the paths
// in snapshots (slash-separated, relative to srcPath) as SQLite snapshots.
func writeEffectiveListing(srcPath, archivePath string, exclusions, skipped []string, snapshots map[string]struct{}) error {
	// Resolve symlinks so cache-only Unraid shares are traversed correctly.
	if resolved, err := filepath.EvalSymlinks(srcPath); err == nil {
		srcPath = resolved
	}

	var skippedSet map[string]struct{}
	if len(skipped) > 0 {
		skippedSet = make(map[string]struct{}, len(skipped))
		for _, s := range skipped {
			clean := filepath.ToSlash(filepath.Clean(s))
			skippedSet[clean] = struct{}{}
		}
	}

	idx := TarIndex{Version: tarIndexVersion, Archive: filepath.Base(archivePath)}

	err := filepath.Walk(srcPath, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			if p == srcPath {
				return fmt.Errorf("listing: source path inaccessible: %w", walkErr)
			}
			return nil // skip inaccessible entries, matching the tar walk
		}
		rel, err := filepath.Rel(srcPath, p)
		if err != nil || rel == "." {
			return nil
		}
		if shouldExcludePath(rel, exclusions) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if skippedSet != nil {
			if _, ok := skippedSet[slashRel]; ok {
				return nil
			}
		}
		// Match the archive walk's eligibility: special file types are never
		// archived, so they must not appear in the authoritative listing
		// either (a listed-but-unarchivable path would shield a stale file
		// from the prune pass).
		if info.Mode()&(os.ModeSocket|os.ModeCharDevice|os.ModeDevice|os.ModeNamedPipe) != 0 {
			return nil
		}
		idx.Files = append(idx.Files, TarIndexEntry{
			Path:    slashRel,
			Size:    info.Size(),
			Mode:    fmt.Sprintf("%04o", info.Mode().Perm()),
			ModTime: info.ModTime().UTC().Format("2006-01-02T15:04:05Z07:00"),
			IsDir:   info.IsDir(),
		})
		if _, snap := snapshots[slashRel]; snap && !info.IsDir() {
			idx.Files[len(idx.Files)-1].SQLiteSnapshot = true
		}
		return nil
	})
	if err != nil {
		return err
	}

	data, err := json.Marshal(idx)
	if err != nil {
		return fmt.Errorf("listing: marshal: %w", err)
	}
	if err := os.WriteFile(archivePath+ListingSuffix, data, 0600); err != nil {
		return fmt.Errorf("listing: write: %w", err)
	}
	return nil
}

// sqliteSnapshotListingMark prefixes, in a parent-listing path set, an extra
// entry for each database the parent archived as a verified SQLite snapshot
// (#791). Listing paths are relative and never start with "/", so a marked
// entry cannot collide with a real file.
const sqliteSnapshotListingMark = "/sqlite-snapshot/"

// ListingPaths returns the path set a differential needs from a parent's
// effective listing: every path, plus a marked entry for each database the
// parent holds as a SQLite snapshot.
func ListingPaths(idx TarIndex) []string {
	paths := make([]string, 0, len(idx.Files))
	for _, f := range idx.Files {
		paths = append(paths, f.Path)
		if f.SQLiteSnapshot {
			paths = append(paths, sqliteSnapshotListingMark+f.Path)
		}
	}
	return paths
}

// prevListingSet parses the "prev_listing_paths" setting (injected by the
// runner for differential/incremental classic folder backups) into a lookup
// set of item-relative paths. Returns nil when the setting is absent or empty,
// so tarDirectoryFilteredReporting degrades to its mtime-only behaviour.
func prevListingSet(settings map[string]any) map[string]struct{} {
	raw, ok := settings["prev_listing_paths"]
	if !ok || raw == nil {
		return nil
	}
	paths := stringSlice(raw)
	if paths == nil {
		return nil
	}
	return pathsToSet(paths)
}

// stringSlice normalises a settings value that may be a Go []string or a
// JSON-decoded []any into []string. Returns nil when the value is not a
// slice of strings.
func stringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		paths := make([]string, 0, len(v))
		for _, p := range v {
			if s, ok := p.(string); ok {
				paths = append(paths, s)
			}
		}
		return paths
	}
	return nil
}

func pathsToSet(paths []string) map[string]struct{} {
	set := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		set[p] = struct{}{}
	}
	return set
}

// prevVolumeListingSet parses the "prev_volume_listing_paths" setting (injected
// by the runner for differential/incremental classic container backups) into a
// per-volume lookup keyed by mount source host path -> volume-relative path
// set recorded in the parent restore point's per-volume effective listing.
// Returns nil when the setting is absent, so pathChangedSinceWithPrev and
// tarDirectoryFilteredReporting degrade to their mtime-only behaviour. Both the
// typed map[string][]string (direct runner->engine calls) and the JSON-decoded
// map[string]any forms are accepted.
func prevVolumeListingSet(settings map[string]any) map[string]map[string]struct{} {
	raw, ok := settings["prev_volume_listing_paths"]
	if !ok || raw == nil {
		return nil
	}
	out := map[string]map[string]struct{}{}
	switch v := raw.(type) {
	case map[string][]string:
		for src, paths := range v {
			out[src] = pathsToSet(paths)
		}
	case map[string]any:
		for src, val := range v {
			if paths := stringSlice(val); paths != nil {
				out[src] = pathsToSet(paths)
			}
		}
	}
	return out
}

// prevVolumeResolvedSources parses the "prev_volume_resolved_sources" setting
// (injected by the runner for differential/incremental classic container
// backups) into mount source host path -> the symlink-resolved path the
// parent restore point's per-volume effective listing was keyed to.
//
// Returns nil when the setting is absent, which is also what a parent taken
// before issue #353 produces; reuseParentVolumeListing then falls back to
// trusting the listing only for a source that resolves to itself. Both the
// typed map[string]string (direct runner->engine calls) and the JSON-decoded
// map[string]any forms are accepted.
func prevVolumeResolvedSources(settings map[string]any) map[string]string {
	raw, ok := settings["prev_volume_resolved_sources"]
	if !ok || raw == nil {
		return nil
	}
	out := map[string]string{}
	switch v := raw.(type) {
	case map[string]string:
		maps.Copy(out, v)
	case map[string]any:
		for src, val := range v {
			if resolved, isStr := val.(string); isStr {
				out[src] = resolved
			}
		}
	}
	return out
}

// recordSkippedFiles adds paths the classic tar path could not archive intact
// to result.Meta under MetaSkippedFiles, appending to whatever a previous call
// recorded so a container with several volumes reports all of them (issue
// #393). An empty slice records nothing, so a healthy backup carries no key at
// all and every existing Meta consumer is unaffected.
func recordSkippedFiles(result *BackupResult, skipped []string) {
	if result == nil || len(skipped) == 0 {
		return
	}
	if result.Meta == nil {
		result.Meta = map[string]any{}
	}
	existing, _ := result.Meta[MetaSkippedFiles].([]string)
	result.Meta[MetaSkippedFiles] = append(existing, skipped...)
}

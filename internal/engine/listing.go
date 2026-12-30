package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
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

	idx := TarIndex{Version: tarIndexVersion, Archive: filepath.Base(archivePath), LinksMarked: true}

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
		entry := listingEntry(slashRel, info)
		idx.Files = append(idx.Files, entry)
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

// More marks of the same form. symlinkListingMark prefixes an extra entry for
// each link, dirListingMark one for each directory. A listing that does not say
// which entries are links instead holds unmarkedLinksListing, and an extra entry
// for each path with its metadata.
// accessListingMark prefixes an extra entry with the mode and owner of a path,
// and accessRecordedListing says that the listing has them. For the root of a
// volume, which no listing contains, rootAccessListing says so.
const (
	symlinkListingMark    = "/symlink/"
	dirListingMark        = "/dir/"
	metadataListingMark   = "/metadata/"
	unmarkedLinksListing  = "/unmarked-links"
	accessListingMark     = "/access/"
	accessRecordedListing = "/access-recorded"
	rootAccessListing     = "/root-access-recorded"
)

// listingEntry describes a path as an effective listing records it.
func listingEntry(rel string, info os.FileInfo) TarIndexEntry {
	entry := TarIndexEntry{
		Path:      rel,
		Size:      info.Size(),
		Mode:      listingMode(info),
		ModTime:   listingModTime(info),
		IsDir:     info.IsDir(),
		IsSymlink: info.Mode()&os.ModeSymlink != 0,
	}
	if uid, gid := fileOwner(info); uid >= 0 && gid >= 0 {
		entry.UID, entry.GID = &uid, &gid
	}
	return entry
}

func listingMode(info os.FileInfo) string {
	return fmt.Sprintf("%04o", recordedMode(info))
}

func listingModTime(info os.FileInfo) string {
	return info.ModTime().UTC().Format("2006-01-02T15:04:05Z07:00")
}

func metadataListingEntry(path string, size int64, mode, modTime string) string {
	return fmt.Sprintf("%s%d/%s/%s/%s", metadataListingMark, size, mode, modTime, path)
}

func accessListingEntry(path, mode string, uid, gid int) string {
	return fmt.Sprintf("%s%s/%d/%d/%s", accessListingMark, mode, uid, gid, path)
}

// VolumeRootAccess returns the entries to add to ListingPaths for the mode and
// owner of a volume's own root directory.
func VolumeRootAccess(mode uint32, uid, gid int) []string {
	return []string{rootAccessListing, accessListingEntry(".", fmt.Sprintf("%04o", mode), uid, gid)}
}

// accessChanged reports whether the mode or owner of rel differs from what the
// parent listing set prev recorded. A chmod or chown leaves the modification
// time alone. The change time would show it too, but containers that chown their
// data at every start update that without changing anything. It is false when
// the parent did not hold rel or did not record its owner. Releases up to
// v2026.12.00 did not, and of a directory they recorded only the permissions:
// those are compared here, and the mode of a file in parentHolds.
func accessChanged(prev map[string]struct{}, rel string, info os.FileInfo) bool {
	if _, held := prev[rel]; !held && rel != "." {
		return false
	}
	return entryAccessChanged(prev, listingEntry(rel, info))
}

// entryAccessChanged is accessChanged for a path that a listing describes.
func entryAccessChanged(prev map[string]struct{}, e TarIndexEntry) bool {
	recorded := accessRecordedListing
	if e.Path == "." {
		recorded = rootAccessListing
	} else if _, held := prev[e.Path]; !held {
		return false
	}
	if _, ok := prev[recorded]; !ok {
		if _, earlier := prev[unmarkedLinksListing]; !earlier || !e.IsDir || e.Path == "." {
			return false
		}
		mode, err := strconv.ParseUint(e.Mode, 8, 32)
		if err != nil {
			return true
		}
		_, same := prev[accessListingEntry(e.Path, fmt.Sprintf("%04o", mode&0o777), -1, -1)]
		return !same
	}
	if e.UID == nil || e.GID == nil {
		return false
	}
	_, same := prev[accessListingEntry(e.Path, e.Mode, *e.UID, *e.GID)]
	return !same
}

// ListingPaths returns the path set a differential needs from a parent's
// effective listing: every path, plus marked entries for the databases the
// parent holds as SQLite snapshots and for what parentHolds and accessChanged
// need to know.
func ListingPaths(idx TarIndex) []string {
	paths := make([]string, 0, len(idx.Files))
	if !idx.LinksMarked {
		paths = append(paths, unmarkedLinksListing)
	}
	accessRecorded := false
	for _, f := range idx.Files {
		paths = append(paths, f.Path)
		if f.IsDir {
			paths = append(paths, dirListingMark+f.Path)
		}
		if f.UID != nil && f.GID != nil {
			accessRecorded = true
			paths = append(paths, accessListingEntry(f.Path, f.Mode, *f.UID, *f.GID))
		}
		switch {
		case f.SQLiteSnapshot:
			paths = append(paths, sqliteSnapshotListingMark+f.Path)
		case f.IsSymlink:
			paths = append(paths, symlinkListingMark+f.Path)
		case !idx.LinksMarked && f.IsDir:
			paths = append(paths, accessListingEntry(f.Path, f.Mode, -1, -1))
		case !idx.LinksMarked:
			paths = append(paths, metadataListingEntry(f.Path, f.Size, f.Mode, f.ModTime))
		}
	}
	if accessRecorded {
		paths = append(paths, accessRecordedListing)
	}
	return paths
}

// parentHolds reports whether the parent listing set prev holds rel as the
// kind of entry info describes, a directory, a link or a file, with the same mode and owner.
// A path that changed from one kind to the other is new to the chain, whatever
// its modification time says. For a database held as a SQLite snapshot the mode
// and owner are left to parentInListing, which asks for a new snapshot: the file
// itself must not be archived without its sidecars.
//
// A listing from before links were marked cannot tell the two apart. Its size,
// mode and time can: a file that replaced a link does not have the link's.
// Anything that differs is captured again, which at worst repeats a file whose
// mode was changed.
func parentHolds(prev map[string]struct{}, rel string, info os.FileInfo) bool {
	if _, held := prev[rel]; !held {
		return false
	}
	return parentHoldsEntry(prev, listingEntry(rel, info))
}

// parentHoldsEntry is parentHolds for a path that a listing describes.
func parentHoldsEntry(prev map[string]struct{}, e TarIndexEntry) bool {
	if _, held := prev[e.Path]; !held {
		return false
	}
	if _, wasDir := prev[dirListingMark+e.Path]; wasDir != e.IsDir {
		return false
	}
	if prevSnapshotted(prev, e.Path) {
		return !e.IsSymlink
	}
	if _, unmarked := prev[unmarkedLinksListing]; unmarked {
		_, same := prev[metadataListingEntry(e.Path, e.Size, e.Mode, e.ModTime)]
		return same
	}
	_, wasLink := prev[symlinkListingMark+e.Path]
	return wasLink == e.IsSymlink && !entryAccessChanged(prev, e)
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
// Returns nil when the setting is absent. A volume that is not in the result has
// no baseline and is archived in full (#1084). Both the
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

// MetaSpecialFiles is the BackupResult.Meta key of the sockets, pipes and
// devices that were left out, as a []string of host paths. No Destination can
// hold them, and programs make them again, so they do not make a run partial.
const MetaSpecialFiles = "special_files"

// recordSpecialFiles moves what the last archive walk left out to result. source
// is the folder it walked.
func recordSpecialFiles(ctx context.Context, result *BackupResult, source string) {
	p := itemProgressFrom(ctx)
	if p == nil || len(p.specials) == 0 {
		return
	}
	if result.Meta == nil {
		result.Meta = map[string]any{}
	}
	all, _ := result.Meta[MetaSpecialFiles].([]string)
	for _, rel := range p.specials {
		all = append(all, filepath.Join(source, rel))
	}
	result.Meta[MetaSpecialFiles] = all
	p.specials = nil
}

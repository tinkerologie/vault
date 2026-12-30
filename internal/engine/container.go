package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/bufpool"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// maxExtractSize is the maximum size for a single file extracted from a tar
// archive, used to prevent decompression bombs. 50 GiB accommodates container
// images and volume data.
const maxExtractSize = 50 << 30 // 50 GiB

// safeFileMode converts a tar header mode (int64) to os.FileMode, clamping to
// the valid permission‐bit range to prevent integer overflow (gosec G115).
func safeFileMode(mode int64) os.FileMode {
	if mode < 0 || mode > math.MaxUint32 {
		return 0o644
	}
	return os.FileMode(mode) & 0o7777
}

// skipPrefixes are Unraid paths that contain large shared data (media,
// downloads, ISOs, etc.) and must NOT be backed up as container volumes.
// Only appdata directories contain the actual container configuration.
var skipPrefixes = []string{
	"/mnt/user/media",
	"/mnt/user/downloads",
	"/mnt/user/data",
	"/mnt/user/isos",
	"/mnt/user/domains",
	"/mnt/user/backups",
	"/mnt/user/system",
	"/mnt/remotes",
}

// appdataPrefixes are paths that always contain container config data.
var appdataPrefixes = []string{
	"/mnt/cache/appdata",
	"/mnt/user/appdata",
}

// effectiveAppdataPrefixes returns the set of directory prefixes treated as
// container appdata. Built-in prefixes (/mnt/cache/appdata, /mnt/user/appdata)
// are always included. If a custom appdataPath is specified and valid, it and its
// complementary pool/user-share variant are added as well.
func effectiveAppdataPrefixes(customPath string) []string {
	if customPath == "" {
		return append([]string(nil), appdataPrefixes...)
	}
	clean := filepath.Clean(customPath)
	if clean == "/" || clean == "/mnt" || clean == "/mnt/user" || clean == "/mnt/cache" || clean == "." {
		return append([]string(nil), appdataPrefixes...)
	}
	if rest := strings.TrimPrefix(clean, "/mnt/disk"); rest != clean && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		return append([]string(nil), appdataPrefixes...)
	}
	for _, dev := range devicePrefixes {
		if clean == dev || strings.HasPrefix(clean, dev+"/") {
			return append([]string(nil), appdataPrefixes...)
		}
	}

	prefixes := []string{clean}
	addPrefix := func(p string) {
		if slices.Contains(prefixes, p) {
			return
		}
		prefixes = append(prefixes, p)
	}

	// Retain the built-in appdata prefixes (/mnt/cache/appdata, /mnt/user/appdata).
	for _, p := range appdataPrefixes {
		addPrefix(p)
	}

	// Unraid shares can often be accessed through /mnt/user/<share> or /mnt/cache/<share>
	// (or pool drives). If the custom path is under /mnt/user/, also add the /mnt/cache/ counterpart.
	if after, ok := strings.CutPrefix(clean, "/mnt/user/"); ok {
		cacheVariant := "/mnt/cache/" + after
		addPrefix(cacheVariant)
	} else if after, ok := strings.CutPrefix(clean, "/mnt/cache/"); ok {
		userVariant := "/mnt/user/" + after
		addPrefix(userVariant)
	}
	return prefixes
}

// VolumeManifestEntry describes a single bind mount for the volumes.json
// manifest. BackedUp is false for a mount left out on purpose, and in an
// incremental or differential backup for one that had not changed
// (SkipReasonUnchanged), whose data is in an earlier step of the Backup Chain.
type VolumeManifestEntry struct {
	Index       int    `json:"index"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	BackedUp    bool   `json:"backed_up"`
	SkipReason  string `json:"skip_reason,omitempty"`
	Archive     string `json:"archive,omitempty"`
	// ResolvedSource is Source with symlinks resolved — the path the walk,
	// the tar filter and the effective listing were actually keyed to. The
	// next differential compares it against its own resolution to prove the
	// parent listing still describes the same tree (issue #353).
	ResolvedSource string `json:"resolved_source,omitempty"`
	// IsFile marks a single-file bind mount: Destination is the file itself.
	IsFile        bool     `json:"is_file,omitempty"`
	ExcludedPaths []string `json:"excluded_paths,omitempty"`

	// Metadata of the mount's own root directory. A tar archive records
	// nothing about the directory it was made from — the walk starts at its
	// children — so restoring a volume into a directory that does not exist
	// yet would otherwise invent one, root-owned and 0750, and the container
	// could not read its own data. Zero means "not recorded" (a backup taken
	// before this existed), which leaves the pre-existing behaviour intact.
	RootMode uint32 `json:"root_mode,omitempty"`
	RootUID  int    `json:"root_uid,omitempty"`
	RootGID  int    `json:"root_gid,omitempty"`
	// RootModTime is zero in backups from before it was recorded. A volume that
	// was left out as unchanged has it too, because it can change alone.
	RootModTime time.Time `json:"root_mod_time,omitzero"`
}

// LeftOut reports whether the backup skipped the mount on purpose, rather than
// because nothing in it had changed. A restore then does not bring back an
// earlier step's data (#742).
func (me VolumeManifestEntry) LeftOut() bool {
	return !me.BackedUp && me.SkipReason != "" && me.SkipReason != SkipReasonUnchanged
}

// volumeStableKey returns the identity Vault correlates a container mount by
// across backup, chain merge and restore. The mount's source host path is
// stable across a container recreation; its position in inspect.Mounts is not.
// Naming archives by that position meant a recreate that reordered the mounts
// silently paired one volume's differential archive with a different volume's
// base full (issue #352).
func volumeStableKey(source string) string {
	return source
}

// volumeArchiveBase derives a per-volume archive filename from the stable key.
// The key is hashed rather than sanitised so the name is a fixed length and
// free of path separators whatever the source path looks like. Both affixes
// are load-bearing: MergeContainerChainStaging discovers volume archives by
// the "volume_" prefix, and findArchive appends the compression suffix to the
// ".tar" base.
func volumeArchiveBase(source string) string {
	sum := sha256.Sum256([]byte(volumeStableKey(source)))
	return fmt.Sprintf("volume_%x.tar", sum[:8])
}

// safeVolumeArchiveName reports whether a name read out of a backup's
// volumes.json may be joined onto the staging directory. The manifest travels
// with the backup and can come from remote storage, so it is untrusted input
// at the restore boundary: a name like "../../etc/shadow.tar" would otherwise
// be opened outside the staging directory. Only a bare volume_*.tar filename
// — the shape the engine itself writes — is accepted.
func safeVolumeArchiveName(name string) bool {
	if name == "" || name != filepath.Base(name) {
		return false
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return false
	}
	if !strings.HasPrefix(name, "volume_") {
		return false
	}
	return strings.Contains(name, ".tar")
}

// readStagedMeta reads one of the small JSON files of a staged backup. Its content
// comes from backup storage, so its size is limited.
func readStagedMeta(dir, name string) ([]byte, error) {
	f, err := os.Open(filepath.Join(dir, name)) // #nosec G304 — dir is a vault-controlled staging directory
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return nil, err
	} else if info.Size() > bounded.ManifestBytes {
		return nil, fmt.Errorf("%w of %d bytes", bounded.ErrTooLarge, bounded.ManifestBytes)
	}
	return bounded.ReadAll(f, bounded.ManifestBytes)
}

// readVolumeManifest reads a staged restore point's volumes.json, reporting
// separately whether the file was present at all.
//
// "Absent" and "present but unreadable" must stay distinct: the legacy index
// fallback in legacyVolumeIndex is only safe when we KNOW no manifest was
// written. Treating a corrupt manifest as absent would re-enable the
// loop-position fallback and hand mounts each other's archives (issue #352).
func readVolumeManifest(dir string) ([]VolumeManifestEntry, bool, error) {
	data, err := readStagedMeta(dir, volumesFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading volumes.json: %w", err)
	}
	var manifest []VolumeManifestEntry
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, true, fmt.Errorf("parsing volumes.json: %w", err)
	}
	return manifest, true, nil
}

// legacyVolumeIndex decides which index, if any, the legacy
// volume_<index>.tar name may be built from, returning a negative value to
// disable that fallback.
//
// The legacy name is only safe to try when we know which backup-time index it
// belongs to. A matched manifest entry carries it. A restore point with no
// manifest at all leaves the current loop position as the only available
// guess. A manifest that exists but does NOT list this mount means the mount
// is new or changed since the backup — probing an index there would hand it
// another volume's archive, which is the mis-pairing issue #352 is about.
func legacyVolumeIndex(entry VolumeManifestEntry, entryFound, manifestPresent bool, loopIndex int) int {
	switch {
	case entryFound:
		return entry.Index
	case !manifestPresent:
		return loopIndex
	default:
		return -1
	}
}

// VolumeArchiveCandidates returns the names, up to ".tar", that a restore looks
// for a volume's archive under: the one the manifest recorded, then the
// stable-key name, then the legacy index name, so restore points written before
// #352 keep restoring.
//
// legacyIndex is the index the legacy name is built from, or a negative value
// to disable that fallback entirely. It must be the index the BACKUP recorded,
// never the current loop position: falling back to the loop position would
// reintroduce the very mis-pairing #352 fixes, since that position is exactly
// what a container recreate can shift.
func VolumeArchiveCandidates(manifestArchive, source string, legacyIndex int) []string {
	bases := make([]string, 0, 3)
	if safeVolumeArchiveName(manifestArchive) {
		// Normalise away the compression suffix: a chain merge re-tars the
		// overlay under the plain base name, so the recorded ".tar.zst" may
		// no longer exist while ".tar" does.
		bases = append(bases, TarBaseName(manifestArchive))
	}
	if source != "" {
		bases = append(bases, volumeArchiveBase(source))
	}
	if legacyIndex >= 0 {
		bases = append(bases, fmt.Sprintf("volume_%d.tar", legacyIndex))
	}
	return bases
}

// resolveVolumeArchive locates a volume's archive on disk under the first of
// its VolumeArchiveCandidates that is there.
func resolveVolumeArchive(sourceDir, manifestArchive, source string, legacyIndex int) (string, error) {
	if manifestArchive != "" && !safeVolumeArchiveName(manifestArchive) {
		log.Printf("engine: restore: ignoring unsafe volume archive name in volumes.json")
	}
	bases := VolumeArchiveCandidates(manifestArchive, source, legacyIndex)
	if len(bases) == 0 {
		return "", fmt.Errorf("no archive name could be resolved for volume %s in %s", source, sourceDir)
	}

	var lastErr error
	seen := make(map[string]bool, len(bases))
	for _, base := range bases {
		if seen[base] {
			continue
		}
		seen[base] = true
		p, err := findArchive(sourceDir, base)
		if err == nil {
			return p, nil
		}
		lastErr = err
	}
	return "", lastErr
}

// SkipReasonUnchanged marks a differential's volume that was not archived
// because nothing in it changed: its data and listing live in an earlier step.
const SkipReasonUnchanged = "unchanged since reference"

// deliberatelySkipped reports whether the restore point recorded the mount at
// source -> destination as skipped on purpose — non-appdata, a protected
// path, an exclusion — rather than unchanged. Such a mount has no data in
// this point, so an archive an earlier chain step left behind for it must not
// be restored over live data (issue #742).
//
// The entry must match the destination as well as the source: one host
// source can be bound at two destinations with only one excluded, and the
// other must still restore. An entry that recorded no destination is never
// taken as proof of a skip.
func deliberatelySkipped(manifest []VolumeManifestEntry, source, destination string) bool {
	dest := filepath.Clean(destination)
	for _, me := range manifest {
		if me.Source == source && me.Destination != "" && filepath.Clean(me.Destination) == dest {
			return me.LeftOut()
		}
	}
	return false
}

// findVolumeManifestEntry resolves the manifest entry for a mount, preferring
// the stable key and falling back to the mount index so manifests written
// before #352 still resolve. One host folder can be mounted twice with only one
// of the mounts excluded, so an entry that was left out on purpose is returned
// only when the source has no other.
func findVolumeManifestEntry(manifest []VolumeManifestEntry, source string, index int) (VolumeManifestEntry, bool) {
	if source != "" {
		leftOut := -1
		for i, me := range manifest {
			switch {
			case me.Source != source:
			case !me.LeftOut():
				return me, true
			case leftOut < 0:
				leftOut = i
			}
		}
		if leftOut >= 0 {
			return manifest[leftOut], true
		}
	}
	// Fall back to the index only for entries that recorded no source at
	// all. When a source was recorded and did not match, the mount is new or
	// changed — returning some other volume's entry would be worse than
	// returning none.
	for _, me := range manifest {
		if me.Source == "" && me.Index == index {
			return me, true
		}
	}
	return VolumeManifestEntry{}, false
}

// devicePrefixes are virtual / system filesystem paths that must never be
// backed up — they contain device nodes and kernel interfaces, not data.
var devicePrefixes = []string{
	"/dev",
	"/proc",
	"/sys",
	"/run",
}

// isNamedVolumeMount reports whether a mount is a Docker named volume, whose
// data lives under /var/lib/docker and is backed up despite that protected
// tree: Docker reports it as a volume, or its source is a volume's _data
// directory. A bind of the volume tree itself or of a volume's parent
// directory is not (issue #746). norm must be cleaned.
func isNamedVolumeMount(norm, mountType string) bool {
	return mountType == string(mounttypes.TypeVolume) || safepath.IsDockerVolumeData(norm)
}

// resolvesIntoProtectedTree reports whether a mount that the classifier let
// through only reaches a protected system tree once its symlinks are resolved
// (an appdata symlink to /etc). A Docker-managed volume, and any mount that
// resolves into named volume data, is exempt as in shouldSkipVolumeFiltered
// (issues #742, #746); a bind whose source merely sits in a volume is judged
// by where it resolves.
func resolvesIntoProtectedTree(mnt container.MountPoint, resolved string) bool {
	if mnt.Type == mounttypes.TypeVolume || safepath.IsDockerVolumeData(resolved) {
		return false
	}
	return safepath.IsProtectedSystemPath(resolved)
}

// systemPathSkipReason is the skip reason for a bind mount whose host source
// lies in a protected system tree (see safepath.IsProtectedSystemPath).
const systemPathSkipReason = "protected host system path"

// shouldSkipVolumeFiltered returns (skip bool, reason string, overridable bool) for an
// Unraid bind mount or named volume. It skips known shared data paths and non-appdata volumes.
//
// Dangerous host mounts (/, /mnt, direct array disks /mnt/diskN, device nodes) are
// permanently non-overridable. Named volumes (/var/lib/docker/volumes/...) are recognized as
// container application data and included by default.
//
// When appdataOnly is true (the default for new container jobs and discovery),
// any volume not matching an appdata prefix (or /boot, or a named volume) is soft-skipped with
// reason "non-appdata path", overridable by the user.
// When appdataOnly is false (legacy jobs without appdata_only: true),
// non-appdata paths not in skipPrefixes remain included.
func shouldSkipVolumeFiltered(source string, mountType string, appdataOnly bool, prefixes []string) (bool, string, bool) {
	norm := filepath.Clean(source)

	// Skip host root (/) — dangerous to back up directly.
	if norm == "/" {
		return true, "root / mount", false
	}

	// Skip the Unraid root mount (/mnt) itself if mapped directly.
	if norm == "/mnt" {
		return true, "root /mnt mount", false
	}

	// Skip device and virtual filesystem paths.
	for _, prefix := range devicePrefixes {
		if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
			return true, fmt.Sprintf("device/virtual path (%s)", prefix), false
		}
	}

	// Skip direct array-disk access paths (/mnt/disk1, /mnt/disk2, etc.). A
	// digit must follow "/mnt/disk" so this does not also match "/mnt/disks/"
	// (the Unassigned Devices mount point), which holds legitimate appdata and
	// data that must be backed up.
	if rest := strings.TrimPrefix(norm, "/mnt/disk"); rest != norm && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		return true, "direct disk volume", false
	}

	// Named volumes are container application data by definition (Docker Compose stacks, etc.).
	if isNamedVolumeMount(norm, mountType) {
		return false, "", false
	}

	// Host system files a container bind-mounts (/etc/localtime, /etc/timezone,
	// /var/run/docker.sock, ...) lie in the protected trees no backup may read.
	// They are skipped outright, whatever appdataOnly or included_mounts say,
	// so the run never reaches the folder path policy that would otherwise fail
	// the whole container (issue #742). Pure path check: the decision is made
	// before anything touches the mount on disk.
	if safepath.IsProtectedSystemPath(norm) {
		return true, systemPathSkipReason, false
	}

	// Always back up appdata volumes matching effective prefixes.
	for _, prefix := range prefixes {
		if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
			return false, "", false
		}
	}

	// Always back up /boot paths (Unraid flash drive configs).
	if norm == "/boot" || strings.HasPrefix(norm, "/boot/") {
		return false, "", false
	}

	// Skip known shared data paths.
	for _, prefix := range skipPrefixes {
		if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
			return true, fmt.Sprintf("shared data volume (%s)", prefix), true
		}
	}

	// When appdataOnly is true (default for new jobs and UI discovery), any
	// other volume is treated as a soft-skip non-appdata path that the user
	// can optionally override (issue #317).
	if appdataOnly {
		return true, "non-appdata path", true
	}

	// Everything else (e.g. /tmp or custom paths in legacy jobs) — back up.
	return false, "", false
}

// backupableMount reports whether a Docker mount TYPE holds real on-disk data
// worth archiving: bind mounts and volumes (a volume's Source is a real host
// path, /var/lib/docker/volumes/<name>/_data); tmpfs, npipe, cluster and image
// mounts are skipped. This is a type-only check — callers additionally apply
// restorableVolume to exclude anonymous volumes, which can't be reattached on
// restore. Named-volume support closes the appdata.backup plugin's single
// most-reported gap (compose stacks were previously backed up as empty).
func backupableMount(mountType string) bool {
	return mountType == "bind" || mountType == "volume"
}

// resolveMountSource resolves symlinks in a mount's host path, best-effort.
//
// WriteEffectiveListing resolves before it walks, so a listing's relative
// paths are keyed to the RESOLVED path. Change detection and the tar filter
// must walk from the same root or their relative paths do not match the
// listing, the lookup misses, and the volume silently degrades to mtime-only
// filtering — re-introducing the issue #320 data-loss class for that volume
// (issue #353). An unresolvable path is returned unchanged so a mount that is
// merely unreadable here still reaches the stat below and fails there, with
// the error the operator needs.
func resolveMountSource(source string) string {
	if resolved, err := filepath.EvalSymlinks(source); err == nil {
		return resolved
	}
	return source
}

// reuseParentVolumeListing reports whether the parent restore point's
// effective listing for a volume still describes the same tree.
//
// A repointed symlink is the case that matters: the listing then describes a
// DIFFERENT tree, and a file in the new tree whose relative path happens to
// match one in the listing reads as "not new" and is filtered out on mtime —
// the issue #320 data-loss class again. Capturing that volume in full is the
// only safe answer.
//
// The proof is the parent's recorded resolution. A parent that recorded none
// was taken before issue #353, and for it the pre-existing behaviour is kept:
// reuse the listing. Forcing a full capture there would re-archive every
// volume of every container on the first differential after an upgrade, to
// guard against a mount that was probably never a symlink at all.
func reuseParentVolumeListing(source, resolvedSource string, prevResolved map[string]string) bool {
	recorded, ok := prevResolved[source]
	if !ok || recorded == "" {
		return true
	}
	return recorded == resolvedSource
}

// isHex64 reports whether s is a 64-character lowercase hex string — Docker's
// identifier format for an anonymous volume.
func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// restorableVolume reports whether a volume mount can be reliably restored.
// Only *named* volumes appear in the container's HostConfig.Binds (as
// "<name>:<dest>") and are reattached when the container is recreated;
// anonymous volumes (a 64-hex id, or no name) are not in Binds, so backing them
// up would orphan the data on restore. Such volumes are skipped to avoid a
// false sense of safety. Bind mounts are always restorable.
func restorableVolume(mountType, name string) bool {
	if mountType != "volume" {
		return true
	}
	return name != "" && !isHex64(name)
}

// sparseWarnMinBytes is the logical-size floor below which a sparse file isn't
// worth warning about — the read is fast regardless.
const sparseWarnMinBytes = 1 << 30 // 1 GiB

// sparseWarnRatio is the logical:physical ratio above which a large file is
// flagged as sparse.
const sparseWarnRatio = 10

// sparseInfo (defined per-platform in sparse_unix.go / sparse_other.go) reports
// whether a large regular file is sparse and returns its physical byte count.

// warnIfSparse logs a warning for a sparse file whose holes still force a full
// sequential read (the LMDB/Meilisearch multi-hour-stall class from the
// appdata.backup forum thread). It never errors; it only surfaces the risk so
// a slow backup isn't a silent mystery.
func warnIfSparse(path string, info os.FileInfo) {
	if sparse, physical := sparseInfo(info); sparse {
		log.Printf("engine: WARNING: %s is sparse (%s logical vs %s on disk); "+
			"the backup reads its full logical size and may be slow — consider excluding it",
			path, humanizeBytes(float64(info.Size())), humanizeBytes(float64(physical)))
	}
}

// networkDependency returns the container name/ID this container routes its
// network through (Docker's `network_mode: container:<x>`), or "" if none.
// Such a container (e.g. an app behind a Gluetun/VPN sidecar) must be started
// after its provider, so the runner warns when the job order would break that.
func networkDependency(inspect container.InspectResponse) string {
	if inspect.HostConfig == nil {
		return ""
	}
	mode := string(inspect.HostConfig.NetworkMode)
	if target, ok := strings.CutPrefix(mode, "container:"); ok {
		return target
	}
	return ""
}

// warnNetworkDependency logs a note when a container routes its network through
// another container (a Gluetun/VPN-sidecar setup). Vault backs up and restarts
// containers in the job's configured order, so the user must place the provider
// before its dependents or the dependent's network fails on restart.
func warnNetworkDependency(inspect container.InspectResponse, name string) {
	if dep := networkDependency(inspect); dep != "" {
		log.Printf("engine: NOTE: container %s routes its network through %q "+
			"(network_mode: container:%s) — make sure %q is in this job and ordered to "+
			"start first, or %s will lose its network when restarted after backup",
			name, dep, dep, dep, name)
	}
}

// isGlobPattern returns true if the pattern contains glob metacharacters.
func isGlobPattern(pattern string) bool {
	return strings.ContainsAny(pattern, "*?[")
}

// shouldExcludePath returns true if relPath should be excluded based on the
// given exclusion patterns. Patterns without glob characters use prefix
// matching; patterns with glob characters use filepath.Match against both
// the full relative path and the base filename, except those that start with
// anchoredGlob.
func shouldExcludePath(relPath string, exclusions []string) bool {
	if relPath == "" || relPath == "." {
		return false
	}
	// A Snapshot-and-Resume btrfs snapshot lives inside the share it
	// captures; it is never archived (ADR 0017).
	if snapresume.IsVaultSnapshotName(filepath.Base(relPath)) {
		return true
	}
	if len(exclusions) == 0 {
		return false
	}

	for _, pattern := range exclusions {
		pattern = strings.TrimPrefix(pattern, "/")
		pattern = strings.TrimSuffix(pattern, "/")
		if pattern == "" {
			continue
		}

		if isGlobPattern(pattern) {
			pattern, anchored := strings.CutPrefix(pattern, anchoredGlob)
			// Match against full relative path.
			if matched, _ := filepath.Match(pattern, relPath); matched {
				return true
			}
			// Match against just the filename (so *.log works at any depth).
			if matched, _ := filepath.Match(pattern, filepath.Base(relPath)); matched && !anchored {
				return true
			}
		} else {
			// Prefix match for directory exclusions.
			if relPath == pattern || strings.HasPrefix(relPath, pattern+"/") {
				return true
			}
		}
	}
	return false
}

// shouldExcludeMount reports whether a bind mount (directory or single file)
// should be excluded entirely based on user-provided exclusion patterns.
// Mirrors the matching logic of shouldExcludePath (used inside directory
// walks) so users get consistent semantics regardless of whether a bind
// mount is a directory or a single file. Supported pattern forms:
//
//   - Exact absolute path                  (e.g. /var/run/docker.sock, /rootfs)
//   - Parent directory (with or without /) (e.g. /var/run)
//   - Basename                             (e.g. docker.sock)
//   - Glob against full path or basename   (e.g. *docker.sock*, *.log)
//
// (issue #70)
func shouldExcludeMount(exclusions []string, mountDestination string) bool {
	if len(exclusions) == 0 || mountDestination == "" {
		return false
	}
	cleanDest := filepath.Clean(mountDestination)
	base := filepath.Base(cleanDest)

	for _, pattern := range exclusions {
		if pattern == "" {
			continue
		}
		pattern = literalBrackets(pattern)
		if isGlobPattern(pattern) && !isBracketPath(pattern) {
			if m, _ := filepath.Match(pattern, cleanDest); m {
				return true
			}
			if m, _ := filepath.Match(pattern, base); m {
				return true
			}
			continue
		}
		cleanPattern := filepath.Clean(pattern)
		if cleanPattern == cleanDest {
			return true
		}
		if strings.HasPrefix(cleanDest, cleanPattern+"/") {
			return true
		}
		if !strings.Contains(pattern, "/") && cleanPattern == base {
			return true
		}
	}
	return false
}

// mapExclusionsToVolume converts container-side exclusion paths into paths
// relative to a specific volume's mount destination. Glob patterns also pass
// through unchanged, since they apply to all volumes.
func mapExclusionsToVolume(exclusions []string, mountDestination string) []string {
	if len(exclusions) == 0 {
		return nil
	}

	mountDest := filepath.Clean(mountDestination)
	prefix := mountDest + "/"
	if mountDest == "/" {
		prefix = "/"
	}
	var mapped []string

	for _, excl := range exclusions {
		if isGlobPattern(excl) {
			// A full path is also passed on as it is: /*.log and /cache/* already
			// worked as patterns for every volume.
			mapped = append(mapped, excl)
			if rel, ok := globInMount(excl, mountDest); ok {
				if isGlobPattern(rel) {
					rel = anchoredGlob + rel
				}
				mapped = append(mapped, rel)
			}
			continue
		}

		cleanExcl := filepath.Clean(excl)
		if cleanExcl == mountDest {
			mapped = append(mapped, ".")
			continue
		}

		if after, ok := strings.CutPrefix(cleanExcl, prefix); ok {
			rel := after
			if rel != "" {
				mapped = append(mapped, rel)
			}
		}
	}

	return mapped
}

// literalBrackets makes each [ of a full-path glob a part of the name: there it is much
// more often a folder such as "Backup [1]" than a set of characters. A path without
// other wildcards stays as it is, see isBracketPath.
func literalBrackets(glob string) string {
	if !strings.HasPrefix(glob, "/") || strings.Contains(glob, `\`) || isBracketPath(glob) {
		return glob
	}
	return strings.ReplaceAll(glob, "[", "[[]")
}

// isBracketPath reports whether an exclusion is a plain full path with a [ in it.
func isBracketPath(excl string) bool {
	return strings.HasPrefix(excl, "/") && !strings.ContainsAny(excl, `*?\`)
}

// anchoredGlob starts a glob that matches the path from the top of the volume
// only. Without it, /data/*.log would become *.log and leave out the logs of every
// folder below /data.
const anchoredGlob = "./"

// globInMount returns what a full-path glob selects below a mount. ok is false
// when it selects nothing there (#1132).
func globInMount(glob, mountDest string) (rel string, ok bool) {
	if !strings.HasPrefix(glob, "/") {
		return "", false
	}
	if isBracketPath(glob) {
		glob = strings.ReplaceAll(glob, "[", "[[]")
	} else {
		glob = literalBrackets(glob)
	}
	split := func(p string) []string {
		return strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	}
	pattern, mount := split(filepath.Clean(glob)), split(mountDest)
	if len(pattern) <= len(mount) {
		return "", false
	}
	for i, name := range mount {
		if matched, _ := filepath.Match(pattern[i], name); !matched {
			return "", false
		}
	}
	return strings.Join(pattern[len(mount):], "/"), true
}

// checkSomethingIsLeft fails a backup that would look complete and have no volume data,
// because the exclusions leave out every mount, or everything in the mounts that the
// backup reads. read are those mounts.
func checkSomethingIsLeft(name string, mounts, read []container.MountPoint, exclusions []string) error {
	advice := fmt.Sprintf("check the job's exclusions, the global exclusion list, and any %s label on the container", VaultExcludeLabel)
	if eligible, excluded := countExcludedMounts(mounts, exclusions); eligible > 0 && excluded == eligible {
		return fmt.Errorf("every backup-eligible mount of container %s is excluded (%d of %d); %s", name, excluded, eligible, advice)
	}
	if len(read) == 0 {
		return nil
	}
	for _, m := range read {
		// A glob selects what is in a folder. It does not select a mounted file.
		info, err := os.Stat(m.Source)
		if err != nil || !info.IsDir() || !slices.ContainsFunc(exclusions, func(excl string) bool {
			rel, ok := globInMount(excl, filepath.Clean(m.Destination))
			return ok && strings.Trim(rel, "*") == ""
		}) {
			return nil
		}
	}
	return fmt.Errorf("the exclusions leave out everything in the volumes of container %s; %s", name, advice)
}

// ContainerHandler implements Handler for Docker containers.
//
// The cli field is held as the narrow dockerClient interface (not the
// concrete *client.Client) so unit tests can supply a mock without
// constructing the full moby client. The real moby *client.Client
// satisfies dockerClient via a compile-time assertion in
// docker_client.go.
type ContainerHandler struct {
	cli dockerClient
	// snapshots plans Snapshot-and-Resume snapshots; nil means
	// snapresume.Default. Tests substitute a fake.
	snapshots appdataSnapshotter
}

// NewContainerHandler creates a new ContainerHandler with a Docker client
// configured from environment variables.
func NewContainerHandler() (*ContainerHandler, error) {
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	return &ContainerHandler{cli: cli}, nil
}

// ListItems enumerates all Docker containers as BackupItems.
func (h *ContainerHandler) ListItems() ([]BackupItem, error) {
	ctx := context.Background()
	listResult, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	items := make([]BackupItem, 0, len(listResult.Items))
	for _, c := range listResult.Items {
		// A throwaway Restore Drill container is never a Backup Item: no
		// listing, inventory or auto-include Job may adopt, stop or back it
		// up (#794).
		if IsDrillContainer(c.Names, c.Labels) {
			continue
		}
		name := ShortID(c.ID)
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		settings := map[string]any{
			"id":    c.ID,
			"image": c.Image,
			"state": string(c.State),
		}
		if val, ok := c.Labels[VaultExcludeLabel]; ok {
			settings["labels"] = map[string]string{
				VaultExcludeLabel: val,
			}
		}
		// Advisory hint so the job wizard can offer a logical dump only where
		// one is plausible. Image-only: the container list carries no
		// environment, and inspecting every container to get it would put N API
		// calls behind this endpoint. The backup re-detects authoritatively.
		if kind := DetectDatabaseByImage(c.Image); kind != DatabaseNone {
			settings["database_kind"] = string(kind)
		}
		items = append(items, BackupItem{
			Name:     name,
			Type:     "container",
			Settings: settings,
		})
	}
	return items, nil
}

// DetectSocketMounts inspects the named container and returns a sorted list of
// in-container destination paths for any bind mount whose host source ends in
// ".sock" (e.g. /var/run/docker.sock, /var/run/docker-shim.sock). These paths
// are recommended exclusions because Go's archive/tar cannot serialize Unix
// socket inodes, and runtime sockets are never useful to back up.
//
// Returns an empty slice when the container has no socket mounts. Returns an
// error only when the inspect call itself fails (e.g. container not found).
func (h *ContainerHandler) DetectSocketMounts(ctx context.Context, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	inspectResult, err := h.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspecting container %q: %w", name, err)
	}
	seen := make(map[string]struct{})
	paths := make([]string, 0)
	for _, m := range inspectResult.Container.Mounts {
		if !strings.HasSuffix(m.Source, ".sock") {
			continue
		}
		dest := m.Destination
		if dest == "" {
			dest = m.Source
		}
		if _, ok := seen[dest]; ok {
			continue
		}
		seen[dest] = struct{}{}
		paths = append(paths, dest)
	}
	sort.Strings(paths)
	return paths, nil
}

// MountInfo describes a single container bind mount for the mounts API. It
// carries the auto-skip verdict from shouldSkipVolume so the UI can render
// heuristically-skipped mounts as disabled with an explanation.
type MountInfo struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Type        string `json:"type"`
	AutoSkip    bool   `json:"auto_skip"`
	SkipReason  string `json:"skip_reason,omitempty"`
	Overridable bool   `json:"overridable,omitempty"`
}

// ListMounts inspects the named container and returns its backup-eligible
// mounts (bind mounts and named volumes), each annotated with the auto-skip
// verdict from shouldSkipVolumeFiltered. Matches the engine's backup behaviour:
// tmpfs, device nodes, and anonymous volumes (which can't be reattached on restore)
// are excluded. Results are sorted by destination for stable UI ordering.
// labelExclusions controls whether the container's own vault.exclude label is
// evaluated. Passed in rather than read here because the engine holds no
// database handle — and discovery must agree with what the backup will
// actually do, or the wizard shows mounts as skipped that will in fact be
// backed up. An optional customAppdataPath can be passed to expand effective appdata prefixes.
func (h *ContainerHandler) ListMounts(ctx context.Context, name string, labelExclusions bool, customAppdataPath ...string) ([]MountInfo, error) {
	inspectResult, err := h.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspecting container %q: %w", name, err)
	}
	// Surface label-declared exclusions the same way as automatic skips, so the
	// wizard shows why a mount will not be backed up without the user having to
	// go and read the container's labels.
	var labelPatterns []string
	if labelExclusions {
		labelPatterns = parseLabelExclusions(containerLabels(inspectResult.Container))
	}

	appdataPath := ""
	if len(customAppdataPath) > 0 {
		appdataPath = customAppdataPath[0]
	}
	prefixes := effectiveAppdataPrefixes(appdataPath)

	mounts := make([]MountInfo, 0, len(inspectResult.Container.Mounts))
	for _, m := range inspectResult.Container.Mounts {
		if !backupableMount(string(m.Type)) || !restorableVolume(string(m.Type), m.Name) {
			continue
		}
		skip, reason, overridable := shouldSkipVolumeFiltered(m.Source, string(m.Type), true, prefixes)
		// The backup also skips a source that only resolves into a protected
		// tree; say so here rather than offer a mount it will refuse (#742).
		if (!skip || overridable) && resolvesIntoProtectedTree(m, resolveMountSource(m.Source)) {
			skip, reason, overridable = true, systemPathSkipReason, false
		}
		if len(labelPatterns) > 0 && shouldExcludeMount(labelPatterns, filepath.Clean(m.Destination)) {
			skip = true
			reason = "excluded by the container's " + VaultExcludeLabel + " label"
			overridable = false
		}
		mounts = append(mounts, MountInfo{
			Source:      m.Source,
			Destination: filepath.Clean(m.Destination),
			Type:        string(m.Type),
			AutoSkip:    skip,
			SkipReason:  reason,
			Overridable: overridable,
		})
	}
	sort.Slice(mounts, func(i, j int) bool {
		return mounts[i].Destination < mounts[j].Destination
	})
	return mounts, nil
}

// extractExcludedMounts parses the excluded_mounts setting — the list of
// container-side mount destinations the user unchecked in the job wizard.
// Stored separately from exclude_paths so the UI can round-trip toggle state.
func extractExcludedMounts(settings map[string]any) []string {
	raw, ok := settings["excluded_mounts"]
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

// extractIncludedMounts parses the included_mounts setting — the list of
// container-side mount destinations the user explicitly force-included even
// though the auto-skip heuristic would normally skip them (issue #307).
func extractIncludedMounts(settings map[string]any) []string {
	raw, ok := settings["included_mounts"]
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

func isMountForceIncluded(included []string, destination string) bool {
	dest := filepath.Clean(destination)
	for _, inc := range included {
		if filepath.Clean(inc) == dest {
			return true
		}
	}
	return false
}

// extractAppdataOnly parses the appdata_only setting for a container backup
// item. When true, non-appdata mounts are excluded unless explicitly
// force-included. It is true unless the item explicitly opts out with false,
// "false" or "0": the job wizard classifies every item as appdata-only, and
// items saved without the key (before #317, or through the API, MCP or an
// import) must be backed up the way the wizard shows them (issue #742).
func extractAppdataOnly(settings map[string]any) bool {
	switch v := settings["appdata_only"].(type) {
	case bool:
		return v
	case string:
		return !strings.EqualFold(v, "false") && v != "0"
	}
	return true
}

// extractAppdataPath parses the appdata_path setting injected into item.Settings
// by the runner, or provided directly.
func extractAppdataPath(settings map[string]any) string {
	if settings == nil {
		return ""
	}
	raw, ok := settings["appdata_path"]
	if !ok || raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return s
	}
	return ""
}

// containerLabels returns a container's labels, tolerating a nil Config —
// Docker omits it for some container states, and the rest of this file guards
// it the same way.
func containerLabels(inspect container.InspectResponse) map[string]string {
	if inspect.Config == nil {
		return nil
	}
	return inspect.Config.Labels
}

// VaultExcludeLabel is the Docker label a container uses to declare its own
// backup exclusions, e.g.
//
//	vault.exclude=/config/cache,/tmp
//
// Comma-separated so it reads the same as the free-text field in the job
// wizard, and the patterns are handed to the identical matcher — there is no
// second matching implementation to keep in sync.
//
// Declaring exclusions on the container means they travel with it: a compose
// file or template carries its own answer, and adding the container to a job
// needs no further configuration.
const VaultExcludeLabel = "vault.exclude"

// ContainerHasExcludeLabel reports whether a container's settings declare the
// vault.exclude label. Used by auto-include reconciliation to skip containers
// whose owners explicitly declared they should not be backed up or declared exclusions.
func ContainerHasExcludeLabel(settings map[string]any) bool {
	if settings == nil {
		return false
	}
	var raw string
	if labels, ok := settings["labels"].(map[string]string); ok {
		v, exists := labels[VaultExcludeLabel]
		if !exists {
			return false
		}
		raw = v
	} else if m, ok := settings["labels"].(map[string]any); ok {
		v, exists := m[VaultExcludeLabel]
		if !exists {
			return false
		}
		if s, ok := v.(string); ok {
			raw = s
		}
	} else {
		return false
	}
	raw = strings.TrimSpace(raw)
	if strings.EqualFold(raw, "false") || raw == "0" {
		return false
	}
	return true
}

// countExcludedMounts reports how many backup-eligible mounts exist and how
// many of them the exclusion list removes. Used to catch the case where a
// backup would succeed while containing no volume data at all.
func countExcludedMounts(mounts []container.MountPoint, exclusions []string) (eligible, excluded int) {
	for _, m := range mounts {
		if !backupableMount(string(m.Type)) || !restorableVolume(string(m.Type), m.Name) {
			continue
		}
		eligible++
		if shouldExcludeMount(exclusions, filepath.Clean(m.Destination)) {
			excluded++
		}
	}
	return eligible, excluded
}

// checkVolumeTargetCollisions rejects a custom-destination restore whose mounts
// would collide on a single directory.
//
// volumeRestoreTarget keys a custom target on the volume name or the BASE of the
// bind source, so two mounts with distinct sources but the same basename — say
// /mnt/user/app/config and /mnt/cache/other/config — both resolve to
// <dest>/config. Their trees would be merged, matching paths silently
// overwriting one another, and recreateAndStartContainer would then point both
// binds at that one directory. Failing before anything is written is the only
// safe answer: the alternative is a restore that reports success and hands back
// interleaved data.
//
// Only custom destinations are affected — with restoreDest empty every volume
// goes back to its own original source and collision is impossible.
func checkVolumeTargetCollisions(restoreDest string, mounts []mountInfo) error {
	if restoreDest == "" {
		return nil
	}
	seen := make(map[string]string, len(mounts))
	for _, m := range mounts {
		if !backupableMount(m.Type) || !restorableVolume(m.Type, m.Name) {
			continue
		}
		if m.Source == "" || m.Destination == "" || keepsHostBindSource(restoreDest, m.Type, m.Source) {
			continue
		}
		target, err := volumeRestoreTarget(restoreDest, m.Type, m.Name, m.Source)
		if err != nil {
			return err
		}
		target, err = safepath.ResolveExistingPrefix(target)
		if err != nil {
			return fmt.Errorf("resolving container volume target: %w", err)
		}
		if prev, dup := seen[target]; dup {
			return fmt.Errorf("cannot restore to %s: mounts %q and %q both resolve to %q; "+
				"restore to their original locations instead, or restore one at a time",
				restoreDest, prev, m.Source, target)
		}
		seen[target] = m.Source
	}
	return nil
}

// catchAllExclusions are patterns that would exclude every mount. Rejected
// from labels — see parseLabelExclusions.
var catchAllExclusions = map[string]struct{}{
	"*": {}, "**": {}, "/": {}, "/*": {}, "/**": {}, ".": {},
}

// parseLabelExclusions extracts the exclusion patterns from a container's
// labels. Entries are trimmed and blanks dropped, so a trailing comma or
// padded list is tolerated rather than producing an empty pattern that would
// match everything.
//
// Catch-all patterns are refused. Unlike the exclusions an operator types into
// the job wizard, a label is authored by whoever wrote the image or template —
// not by the person who owns the backup. A single `vault.exclude=*` would
// otherwise exclude every mount (shouldExcludeMount globs against the mount's
// base name), and the backup would still report success while containing
// nothing. Narrow the blast radius: an image can opt paths out, it cannot opt
// the whole container out.
func parseLabelExclusions(labels map[string]string) []string {
	raw, ok := labels[VaultExcludeLabel]
	if !ok {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if _, catchAll := catchAllExclusions[p]; catchAll {
			log.Printf("engine: ignoring catch-all %s pattern %q — a label may exclude paths, not the whole container",
				VaultExcludeLabel, p)
			continue
		}
		out = append(out, p)
	}
	return out
}

// labelExclusionsEnabled reports whether the vault.exclude label should be
// honoured. Absent means enabled, matching the catalog default, so a caller
// that does not thread the setting still gets the documented behaviour.
func labelExclusionsEnabled(settings map[string]any) bool {
	v, ok := settings["label_exclusions_enabled"]
	if !ok {
		return true
	}
	b, _ := v.(bool)
	return b
}

// containerExclusionsWithLabels is containerExclusions plus any patterns the
// container declares via its vault.exclude label.
//
// Merged into the same slice on purpose: everything downstream — whole-mount
// skipping, volume-relative rewriting, the chunked walk — then treats a
// label-declared path exactly like a typed one.
func containerExclusionsWithLabels(settings map[string]any, labels map[string]string) []string {
	exclusions := containerExclusions(settings)
	if !labelExclusionsEnabled(settings) {
		return exclusions
	}
	return append(exclusions, parseLabelExclusions(labels)...)
}

// containerExclusions merges free-text exclude_paths with the checkbox-driven
// excluded_mounts list. Both feed the same shouldExcludeMount matching, so an
// unchecked mount is excluded exactly as a typed path would be.
func containerExclusions(settings map[string]any) []string {
	paths := extractExcludePaths(settings)
	mounts := extractExcludedMounts(settings)
	if len(mounts) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths)+len(mounts))
	out = append(out, paths...)
	out = append(out, mounts...)
	return out
}

// Backup performs a full backup of a Docker container:
//  1. Inspects the container and saves its config as JSON.
//  2. Stops the container if running (unless no_stop is set).
//  3. Saves the container image as image.tar.
//  4. Tars each bind mount volume to volume_<key>.tar, where <key> is
//     derived from the mount source so the name survives a mount reorder.
//  5. Restarts the container if it was stopped.
func (h *ContainerHandler) Backup(ctx context.Context, item BackupItem, destDir string, progress ProgressFunc) (*BackupResult, error) {
	began := time.Now()
	result := &BackupResult{ItemName: item.Name}

	// Tracks whether this run captured anything that could actually differ
	// from the parent restore point. config.json (the inspect dump) is written
	// on every run and so is deliberately not counted — it is what made an
	// incremental run of an idle container look like a real backup in the
	// history (issue #326).
	var wroteChangedContent bool

	containerID, _ := item.Settings["id"].(string)
	if containerID == "" {
		return nil, fmt.Errorf("container id not found in settings")
	}

	if err := os.MkdirAll(destDir, 0750); err != nil {
		return nil, fmt.Errorf("creating dest dir: %w", err)
	}

	// Step 1: Inspect and save config.
	// Resolve the container by name first — container IDs change when
	// containers are recreated (updates, reboots, compose recreate).
	progress(item.Name, 10, "inspecting container")
	inspectResult, err := h.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		// Stored ID is stale — try resolving by container name instead.
		inspectResult, err = h.cli.ContainerInspect(ctx, item.Name, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspecting container: %w", err)
		}
		containerID = inspectResult.Container.ID
		log.Printf("[backup] container %q: resolved by name (ID changed from stored value to %s)", item.Name, ShortID(containerID))
	}
	inspect := inspectResult.Container
	warnNetworkDependency(inspect, item.Name)

	configPath := filepath.Join(destDir, "config.json")
	configData, err := json.MarshalIndent(savedInspect(inspect, item.Settings), "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshalling config: %w", err)
	}
	if err := os.WriteFile(configPath, configData, 0600); err != nil {
		return nil, fmt.Errorf("writing config: %w", err)
	}
	result.Files = append(result.Files, backupFileInfo(configPath))

	// Step 2: Stop container if running (unless no_stop setting).
	wasRunning := inspect.State.Running
	noStop := db.KeepRunning(item.Settings)
	changedSince, hasChangedSince := parseChangedSince(item.Settings)

	// Previous backup's per-volume effective listings (mount source host path ->
	// volume-relative path set), used to detect NEW files with stale mtimes in
	// differential/incremental runs (issue #320).
	//
	// A volume that is not in it has no baseline and is archived in full, never
	// filtered by modification time alone (#1084).
	prevBySource := prevVolumeListingSet(item.Settings)
	if prevBySource == nil {
		prevBySource = map[string]map[string]struct{}{}
	}

	// The symlink resolution each of those listings was keyed to, so a mount
	// whose symlink was repointed since the parent backup is captured in full
	// rather than filtered against a listing of a different tree (issue #353).
	prevResolvedBySource := prevVolumeResolvedSources(item.Settings)

	// Extract path exclusions from item settings: free-text exclude_paths plus
	// the checkbox-driven excluded_mounts from the job wizard, plus anything
	// the container declares for itself via the vault.exclude label.
	exclusions := containerExclusionsWithLabels(item.Settings, containerLabels(inspect))
	includedMounts := extractIncludedMounts(item.Settings)
	appdataOnly := extractAppdataOnly(item.Settings)
	appdataPath := extractAppdataPath(item.Settings)
	effectivePrefixes := effectiveAppdataPrefixes(appdataPath)

	// Differential runs: when no backupable volume changed since the parent
	// restore point, skip the stop/restart cycle entirely. The in-loop
	// per-volume pathChangedSince checks skip every volume anyway, so
	// stopping would be pure downtime with no consistency benefit. The image
	// save and template copy after the stop do NOT gate this decision
	// — docker save is daemon-side and the template is a file copy; both are
	// safe on a running container.
	needsStop := wasRunning && !noStop
	volLinks := newVolumeLinkCollector(item, exclusions)
	var volChanges map[string]bool
	// A container that copies data out while running (Database Dump) is
	// never skipped as unchanged: see liveCopyBeforeStop.
	if needsStop && hasChangedSince && !liveCopyBeforeStop(item.Settings) {
		// Accepted race: if a file changes between this pre-check and the
		// archiving loop, that volume is backed up live instead of
		// stopped. This matches pre-#253 behaviour but it's ultimately
		// an accepted risk due to how negligible it is.
		//
		// When the pre-check runs, per-volume results are cached so the
		// archiving loop reuses them instead of re-walking the same trees
		// via pathChangedSince.
		var anyChanged bool
		var err error
		volChanges, anyChanged, err = anyVolumeChangedSince(ctx, inspect.Mounts, exclusions, includedMounts, appdataOnly, effectivePrefixes, volumeSince(item.Settings, changedSince), prevBySource, prevResolvedBySource, volLinks)
		if err != nil {
			return nil, err
		}
		if !anyChanged {
			log.Printf("engine: container %s volumes unchanged since %s — skipping stop/restart",
				item.Name, changedSince.Format(time.RFC3339))
			needsStop = false
		}
	}

	// Step 2a: logical database dump, BEFORE the container is stopped.
	//
	// A dump talks to the live server, so it has to happen while the container
	// is still up. It is written in addition to the volume archives — a dump
	// that turns out to be misconfigured must not cost the file-level backup
	// that would otherwise have been taken, which is also why a running server
	// is required rather than started for the purpose.
	//
	// Fail-soft (#790): a dump that cannot be captured is recorded in the
	// item's DatabaseDumpReport and the volume files are archived regardless;
	// the runner then classifies the Backup Run as a Partial Backup. Failing
	// to write the dump into the Restore Point still fails the item.
	var dumpCaptured bool
	if databaseDumpEnabled(item.Settings) && inspect.Config != nil {
		files, rep, err := h.classicDatabaseDump(ctx, liveDumpRequest(containerID, item.Name, inspect, progress), destDir, item.Compression)
		if err != nil {
			return nil, err
		}
		if rep != nil {
			ReportDatabaseDump(ctx, result, *rep)
			dumpCaptured = rep.Captured
		}
		if len(files) > 0 {
			result.Files = append(result.Files, files...)
			// A dump is taken fresh on every run, so an item that dumps a
			// database always captured new content.
			wroteChangedContent = true
		}
	}

	// needsStop is final here. A dump is only worth reloading over the restored
	// volume when that volume was read from a still-running server and so may be
	// torn — see DatabaseReplayMarker.
	volumeSources := func() []string {
		return snapshotSources(inspect.Mounts, exclusions, includedMounts, appdataOnly, effectivePrefixes)
	}
	if dumpCaptured && wasRunning && !needsStop && !sharedViewCovers(ctx, needsStop, volumeSources) {
		if err := writeDatabaseReplayMarker(destDir); err != nil {
			return nil, fmt.Errorf("recording database replay marker for %s: %w", item.Name, err)
		}
		// Everything that reaches the destination is registered here — a file
		// merely written into destDir is never uploaded.
		result.Files = append(result.Files, backupFileInfo(filepath.Join(destDir, DatabaseReplayMarker)))
	}

	// Stop, then (Snapshot-and-Resume) snapshot and start again at once;
	// otherwise the container stays stopped until its volumes are archived.
	q, err := h.beginQuiesce(ctx, item, containerID, needsStop, volumeSources, progress)
	if err != nil {
		return nil, err
	}
	defer q.cleanup()
	q.reportReadStart(began, volChanges)

	// SQLite Online Backup (#791): on by default for live (no_stop)
	// containers. Snapshots stage in destDir, the run's staging directory.
	sq := containerSQLite(item, destDir)

	setMeta := func(k string, v any) {
		if result.Meta == nil {
			result.Meta = map[string]any{}
		}
		result.Meta[k] = v
	}

	runErr := func() error {
		// Step 3: Save image archive OR write image_ref.json descriptor when
		// opted into Digest-Only Container Backups (#665, ADR 0018).
		digestOnly, _ := item.Settings[SettingContainerImageDigestOnly].(bool)
		var capturedDigestOnly bool
		var imageTag string
		if inspect.Config != nil {
			imageTag = inspect.Config.Image
		}
		if digestOnly {
			digestRef, fallbackReason := resolveRunningImageDigest(ctx, h.cli, imageTag, inspect.Image)
			if digestRef != "" {
				progress(item.Name, 40, "recording image digest")
				refBytes, mErr := newContainerImageRef(imageTag, digestRef)
				if mErr != nil {
					return mErr
				}
				refPath := filepath.Join(destDir, ContainerImageRefFile)
				if wErr := os.WriteFile(refPath, refBytes, 0600); wErr != nil {
					return fmt.Errorf("writing %s: %w", ContainerImageRefFile, wErr)
				}
				result.Files = append(result.Files, backupFileInfo(refPath))
				setMeta(MetaContainerImageFormat, ImageFormatDigest)
				setMeta(MetaContainerImageDigest, digestRef)
				capturedDigestOnly = true

				// Mark changed whenever this is a full capture, the digest
				// changed relative to the parent step, or the container was
				// recreated since changedSince.
				prevDigest, _ := item.Settings[SettingPrevImageDigest].(string)
				if prevDigest != "" {
					if canonicalPrev, pErr := ParseCanonicalSHA256Digest(prevDigest); pErr == nil {
						prevDigest = canonicalPrev
					}
				}
				if !hasChangedSince || prevDigest == "" || prevDigest != digestRef {
					wroteChangedContent = true
				} else if createdAt, cErr := time.Parse(time.RFC3339Nano, inspect.Created); cErr == nil && createdAt.After(changedSince) {
					wroteChangedContent = true
				}
			} else {
				log.Printf("engine: container %s: digest-only capture falling back to image archive: %s", item.Name, fallbackReason)
				setMeta(MetaContainerImageFormat, ImageFormatArchive)
				setMeta(MetaContainerImageFallback, fallbackReason)
			}
		} else {
			setMeta(MetaContainerImageFormat, ImageFormatArchive)
			if refToo, _ := item.Settings[SettingContainerImageRefToo].(bool); refToo {
				if digestRef, _ := resolveRunningImageDigest(ctx, h.cli, imageTag, inspect.Image); digestRef != "" {
					refBytes, err := newContainerImageRef(imageTag, digestRef)
					if err != nil {
						return err
					}
					setMeta(MetaContainerImageRef, refBytes)
				}
			}
		}

		if !capturedDigestOnly {
			includeImage := true
			if hasChangedSince {
				if createdAt, err := time.Parse(time.RFC3339Nano, inspect.Created); err == nil && !createdAt.After(changedSince) {
					includeImage = false
				}
			}
			if wanted, _ := item.Settings[SettingImageMissing].(bool); wanted && !includeImage {
				_, noDigest := resolveRunningImageDigest(ctx, h.cli, imageTag, inspect.Image)
				includeImage = noDigest != ""
			}
			if includeImage {
				if inspect.Config == nil {
					return fmt.Errorf("saving image: container %s has no config metadata", item.Name)
				}
				progress(item.Name, 40, "saving image")
				imageName := inspect.Config.Image
				images, runs := []string{imageName}, imageName
				if tagged, err := h.cli.ImageInspect(ctx, imageName); err == nil && inspect.Image != "" && tagged.ID != inspect.Image {
					// A new build has the tag. Without the image that the container
					// runs, a restore would silently use the new build.
					images, runs = append(images, inspect.Image), inspect.Image
				}
				imgReader, err := h.cli.ImageSave(ctx, images)
				if err != nil {
					return fmt.Errorf("saving image: %w", err)
				}
				imagePath := filepath.Join(destDir, "image.tar"+archiveExt(item.Compression))
				imgFile, err := os.Create(imagePath) // #nosec G304 — destDir is vault-controlled temp directory
				if err != nil {
					_ = imgReader.Close()
					return fmt.Errorf("creating image file: %w", err)
				}
				cw, closeCompress, cwErr := compressedWriter(imgFile, item.Compression)
				if cwErr != nil {
					_ = imgFile.Close()
					_ = imgReader.Close()
					return cwErr
				}
				if _, err := io.Copy(cw, imgReader); err != nil {
					_ = closeCompress()
					_ = imgFile.Close()
					_ = imgReader.Close()
					return fmt.Errorf("writing image: %w", err)
				}
				if err := closeCompress(); err != nil {
					_ = imgFile.Close()
					_ = imgReader.Close()
					return fmt.Errorf("finalising image compression: %w", err)
				}
				_ = imgFile.Close()
				_ = imgReader.Close()
				result.Files = append(result.Files, backupFileInfo(imagePath))
				wroteChangedContent = true

				// Capture image RepoDigests so restore can repopulate Unraid's
				// docker update-status.json. `docker load` (used on restore) does
				// not preserve RepoDigests, so without this the Unraid Docker
				// Manager UI shows "not available" for the restored container and
				// "Check for Updates" cannot resolve a local digest.
				if metaPath := filepath.Join(destDir, "image_meta.json"); metaPath != "" {
					meta := buildImageMeta(ctx, h.cli, runs)
					meta.ImageTag = imageName
					if metaBytes, mErr := json.MarshalIndent(meta, "", "  "); mErr == nil {
						_ = os.WriteFile(metaPath, metaBytes, 0600) // #nosec G306 — metadata file, ok world-readable
						result.Files = append(result.Files, backupFileInfo(metaPath))
					}
				}
			}
		}

		// Step 4: Tar bind mounts and named volumes, skipping large shared data paths.
		progress(item.Name, 60, "backing up volumes")
		// One counter for every volume, under the container's name (#456).
		// The volumes' combined size is not known up front, so progress shows
		// live bytes and files without a percentage.
		ctx, _ = ensureItemProgress(ctx, item.Name, PhaseProcessing, nil)
		// A container whose every eligible mount is excluded would otherwise
		// produce a "successful" backup holding only config and image — the
		// same silent data-loss trap the VM handler guards against when a
		// domain has no file-backed disks. Reachable through a broad global
		// rule or a container's own label, neither of which the person running
		// the job necessarily wrote, so fail loudly instead.
		if err := checkSomethingIsLeft(item.Name, inspect.Mounts, mountsToRead(inspect.Mounts, exclusions, includedMounts, appdataOnly, effectivePrefixes), exclusions); err != nil {
			return err
		}
		var manifest []VolumeManifestEntry
		for i, mount := range inspect.Mounts {
			if !backupableMount(string(mount.Type)) {
				continue
			}
			if mount.Source == "" || mount.Destination == "" {
				continue
			}

			entry := VolumeManifestEntry{
				Index:       i,
				Source:      mount.Source,
				Destination: mount.Destination,
			}

			if !restorableVolume(string(mount.Type), mount.Name) {
				log.Printf("engine: skipping anonymous volume %q for %s (not restorable — no stable name)", mount.Destination, item.Name)
				entry.BackedUp = false
				entry.SkipReason = "anonymous volume (not restorable)"
				manifest = append(manifest, entry)
				continue
			}

			if skip, reason, overridable := shouldSkipVolumeFiltered(mount.Source, string(mount.Type), appdataOnly, effectivePrefixes); skip {
				if overridable && isMountForceIncluded(includedMounts, mount.Destination) {
					// Force-included by user: do not auto-skip unless an explicit exclusion applies.
				} else {
					log.Printf("engine: skipping volume %s for %s: %s", mount.Source, item.Name, reason)
					entry.BackedUp = false
					entry.SkipReason = reason
					manifest = append(manifest, entry)
					continue
				}
			}

			// Honour exclusion patterns at the volume level for BOTH directory
			// and file mounts. Historically this check only applied to
			// file-based mounts, which meant exclusions like `/rootfs` for
			// containers that bind-mount the host root (Telegraf, Netdata,
			// cAdvisor, Glances, node-exporter) were ignored — the engine
			// recursed into the entire host filesystem and hung. Applying the
			// check up-front matches the semantics users expect from the UI
			// hint ("absolute container paths"). (issue #70)
			//
			// CRITICAL: this check MUST run before any work that touches
			// mount.Source on disk. Previously MaybeDowngradeCompression was
			// called first; for a `/` → `/rootfs` mount that meant a
			// filepath.Walk of the entire host filesystem before the volume
			// was skipped, regressing the original #70 fix (a 37 s Test
			// Containers job degraded to 14 minutes). The differential
			// pathChangedSince pre-scan below is another such walk, so it
			// likewise runs only after the exclusion check.
			if shouldExcludeMount(exclusions, mount.Destination) {
				log.Printf("engine: skipping volume %s for %s: matches exclusion pattern", mount.Source, item.Name)
				entry.BackedUp = false
				entry.SkipReason = "matches exclusion pattern"
				manifest = append(manifest, entry)
				continue
			}

			// Everything from here on touches the mount on disk, so it
			// works from the resolved path — the same basis
			// WriteEffectiveListing uses (issue #353). The logical Docker
			// paths stay in charge of the exclusion, skip and naming
			// decisions above, and mount.Source remains the manifest's
			// cross-run correlation key.
			resolvedSource := resolveMountSource(mount.Source)
			entry.ResolvedSource = resolvedSource
			// A source that only resolves into a protected tree (an appdata
			// symlink to /etc) gets the same skip as one written that way
			// (issue #742).
			if resolvesIntoProtectedTree(mount, resolvedSource) {
				log.Printf("engine: skipping volume %s for %s: resolves to protected system path %s", mount.Source, item.Name, resolvedSource)
				entry.BackedUp = false
				entry.SkipReason = systemPathSkipReason
				manifest = append(manifest, entry)
				continue
			}
			// Read from the Snapshot-and-Resume snapshot when one was taken;
			// the manifest keeps the original host paths.
			readSource, rpErr := q.readPath(resolvedSource)
			if rpErr != nil {
				return rpErr
			}
			reuseListing := reuseParentVolumeListing(mount.Source, resolvedSource, prevResolvedBySource)
			if hasChangedSince && !reuseListing {
				log.Printf("engine: volume %s resolves to %s, which is not what the parent backup recorded — capturing it in full",
					mount.Source, resolvedSource)
			}
			prevPaths, hasBaseline := prevBySource[mount.Source]
			// Only a folder has a listing. A file that took the place of one
			// is new, whatever its modification time says.
			srcInfo, err := os.Lstat(readSource)
			if err != nil {
				return fmt.Errorf("stat volume %s: %w", mount.Source, err)
			}
			// A parent listing that is missing or cannot be trusted leaves
			// nothing to filter against, so the volume is captured in full
			// rather than filtered on mtime alone — which is what dropped
			// stale-mtime new files in the first place.
			filterVolume := hasChangedSince && filtersVolume(srcInfo, hasBaseline, reuseListing)

			// The volume's SQLite databases, once snapshotted (#791).
			// Released once the archive and its listing are written.
			var volCtx context.Context
			var releaseSQLite func()
			prepareSQLite := func() {
				if volCtx != nil {
					return
				}
				var volCS time.Time
				if filterVolume {
					volCS = volumeSince(item.Settings, sqliteReference(item.Settings))(mount.Source)
				}
				volCtx, releaseSQLite = sq.prepareMount(ctx, item.Name, mount, readSource, mapExclusionsToVolume(exclusions, mount.Destination), volCS, parentInListing(prevPaths), q.readsSnapshot())
			}

			if filterVolume {
				changed, cached := volChanges[mount.Source]
				if !cached {
					var err error
					changed, err = volLinks.pathChanged(ctx, mount.Destination, readSource, volumeSince(item.Settings, changedSince)(mount.Source), prevPaths)
					if err != nil {
						return fmt.Errorf("checking volume %s changes: %w", mount.Source, err)
					}
				}
				// A database written while the parent run was still going
				// is older than changed_since but newer than its earlier
				// sqlite_changed_since, so the SQLite check runs before the
				// volume is skipped as unchanged.
				if !changed && sq != nil {
					prepareSQLite()
					changed = sqliteVolumeSetFrom(volCtx).snapshotted()
					if !changed {
						releaseSQLite()
					}
				}
				if !changed {
					entry.BackedUp = false
					entry.SkipReason = SkipReasonUnchanged
					if srcInfo.IsDir() {
						entry.RootModTime = srcInfo.ModTime().UTC()
					}
					manifest = append(manifest, entry)
					volLinks.record(result, mount.Destination)
					continue
				}
			}

			// Auto-downgrade compression for media-heavy volumes (single-file
			// bind mounts are auto-handled too — the helper inspects whatever
			// path it's given). Saves CPU on Immich/Jellyfin/etc. appdata.
			effectiveCompression := MaybeDowngradeCompression(readSource, item.Compression)
			archiveName := volumeArchiveBase(mount.Source) + archiveExt(effectiveCompression)
			volDest := filepath.Join(destDir, archiveName)

			if srcInfo.IsDir() {
				entry.RootMode = recordedMode(srcInfo)
				entry.RootUID, entry.RootGID = fileOwner(srcInfo)
				entry.RootModTime = srcInfo.ModTime().UTC()
				volExclusions := mapExclusionsToVolume(exclusions, mount.Destination)

				// Replace the volume's SQLite databases with verified
				// snapshots (#791).
				prepareSQLite()

				// Files the archiver could not read intact are reported
				// rather than aborting the run (issue #393). The paths are
				// qualified by mount source, because a bare relative path is
				// ambiguous across a container's several volumes.
				var volSkipped []string
				var archiveErr error
				if filterVolume {
					volSkipped, archiveErr = tarDirectoryFilteredReporting(volCtx, readSource, volDest, volumeSince(item.Settings, changedSince)(mount.Source), volExclusions, effectiveCompression, prevPaths)
				} else {
					volSkipped, archiveErr = tarDirectoryReporting(volCtx, readSource, volDest, volExclusions, effectiveCompression)
				}
				if archiveErr != nil {
					releaseSQLite()
					return fmt.Errorf("archiving volume %s: %w", mount.Source, archiveErr)
				}
				rawVolSkipped := append([]string(nil), volSkipped...)
				for i := range volSkipped {
					volSkipped[i] = filepath.Join(mount.Source, volSkipped[i])
				}
				recordSkippedFiles(result, volSkipped)
				recordSpecialFiles(volCtx, result, mount.Source)

				if len(volExclusions) > 0 {
					entry.ExcludedPaths = volExclusions
				}

				// Authoritative point-in-time per-volume listing (full effective
				// file set after exclusions) — lets the NEXT differential detect
				// NEW files with stale mtimes (issue #320). Best-effort, mirroring
				// folder.go's WriteEffectiveListing usage.
				if err := writeEffectiveListing(readSource, volDest, volExclusions, listingSkips(volCtx, rawVolSkipped), listingSnapshots(volCtx)); err != nil {
					log.Printf("engine: warning: failed to write volume listing for %s: %v", mount.Source, err)
				} else {
					result.Files = append(result.Files, backupFileInfo(volDest+ListingSuffix))
				}
				releaseSQLite()
			} else { // a file-based bind mount (e.g. Tailscale hook files)
				// Auto-skip non-regular inodes (sockets, named pipes, devices,
				// irregular). archive/tar refuses to write headers for these
				// types and would fail the entire backup with errors like
				// "archive/tar: sockets not supported". Container bind mounts
				// to runtime sockets such as /var/run/docker.sock are never
				// useful to back up — skip them with a clear reason rather
				// than aborting the whole job (issue #70).
				if unsupportedInode(srcInfo) {
					reason := fmt.Sprintf("unsupported inode type (%s)", srcInfo.Mode().Type().String())
					log.Printf("engine: skipping volume %s for %s: %s", mount.Source, item.Name, reason)
					entry.BackedUp = false
					entry.SkipReason = reason
					manifest = append(manifest, entry)
					continue
				}

				// Honour exclusion patterns for file-based bind mounts is
				// already handled at the volume level above via
				// shouldExcludeMount (issue #70).

				if err := tarFile(ctx, readSource, volDest, effectiveCompression); err != nil {
					return fmt.Errorf("archiving volume file %s: %w", mount.Source, err)
				}
				entry.IsFile = true
			}

			result.Files = append(result.Files, backupFileInfo(volDest))
			entry.BackedUp = true
			wroteChangedContent = true
			entry.Archive = archiveName
			manifest = append(manifest, entry)

			// Best-effort tar index sidecar for partial restore. Written
			// for single-file bind mounts too: the index is the only
			// record of the file's size and mode, and without it the
			// restore-point browser has nothing to list the mount with,
			// so a file mount could never be picked (issue #275).
			if err := WriteTarIndex(volDest); err == nil {
				result.Files = append(result.Files, backupFileInfo(volDest+IndexSuffix))
			}
		}

		// Save volumes manifest so restore knows which mounts were backed up.
		if len(manifest) > 0 {
			manifestData, _ := json.MarshalIndent(manifest, "", "  ")
			manifestPath := filepath.Join(destDir, volumesFile)
			if err := os.WriteFile(manifestPath, manifestData, 0600); err != nil {
				log.Printf("engine: warning: failed to write volumes manifest: %v", err)
			}
		}

		// Step 5: Save Unraid template XML if it exists.
		// The template is used by the Unraid Docker Manager (Community Apps) to
		// recognize and manage the container. Path pattern:
		//   /boot/config/plugins/dockerMan/templates-user/my-<name>.xml
		templatePath := containerTemplatePath(item.Name)
		if data, err := os.ReadFile(templatePath); err == nil { // #nosec G304 G703 — templatePath is fixed base dir + item.Name from Docker inspect
			includeTemplate := true
			if hasChangedSince {
				changed, changeErr := pathChangedSince(ctx, templatePath, changedSince.Add(-flashClockStep))
				if changeErr != nil {
					return fmt.Errorf("checking template changes: %w", changeErr)
				}
				includeTemplate = changed
			}
			if includeTemplate {
				progress(item.Name, 85, "saving template")
				destTemplate := filepath.Join(destDir, "template.xml")
				if writeErr := os.WriteFile(destTemplate, data, 0600); writeErr != nil { // #nosec G703 — data from Docker template, destTemplate is destDir + fixed filename
					return fmt.Errorf("writing template xml: %w", writeErr)
				}
				result.Files = append(result.Files, backupFileInfo(destTemplate))
				wroteChangedContent = true
			}
		}

		return nil
	}()
	if err := q.finish(runErr); err != nil {
		return nil, err
	}
	ReportSnapshotResume(ctx, result, q.report)

	if err := finishClassicSQLite(ctx, sq, result, destDir); err != nil {
		return nil, err
	}

	progress(item.Name, 100, "backup complete")
	// A differential/incremental run that captured no changed content is a
	// successful backup of nothing: the container stays restorable through the
	// chain, but the history must not present it as freshly backed up
	// (issue #326).
	if hasChangedSince && !wroteChangedContent {
		if result.Meta == nil {
			result.Meta = map[string]any{}
		}
		result.Meta[MetaUnchanged] = true
	}
	result.Success = true
	return result, nil
}

// unsupportedInode reports whether info is a socket, named pipe, device or other
// kind of file that archive/tar refuses to store.
func unsupportedInode(info os.FileInfo) bool {
	return info.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice|os.ModeIrregular) != 0
}

// filtersVolume is the rule for which volumes an incremental archives only the
// changes of: a folder with a readable listing in the parent, of the same tree. All
// others are archived in full, so the decision to stop the container uses it too.
func filtersVolume(info os.FileInfo, hasBaseline, sameTree bool) bool {
	return info.IsDir() && hasBaseline && sameTree
}

// fileMountListing is the only entry in the baseline of a single-file mount. Only a
// Deduplicated Destination's parent gives one.
func fileMountListing(size int64, modTime string) string {
	return metadataListingEntry(".", size, "", modTime)
}

// holdsFileMount reports whether the baseline is of a single file as info has it.
func holdsFileMount(prevPaths map[string]struct{}, info os.FileInfo) bool {
	_, same := prevPaths[fileMountListing(info.Size(), info.ModTime().UTC().Format(time.RFC3339))]
	return same && !info.IsDir()
}

// anyVolumeChangedSince reports whether at least one backupable, restorable,
// non-skipped, non-excluded volume in mounts has been modified after its
// reference time, which since returns. It applies the same skip filters — in the same order — as
// the Backup and BackupChunked volume loops: exclusions are checked BEFORE
// pathChangedSince so an excluded host-root bind mount (/ → /rootfs —
// Telegraf, Netdata, Glances) is never walked (issues #70, #251).
//
// prevBySource maps a mount source host path to the paths recorded in the
// parent restore point's per-volume effective listing; a file absent from that
// listing is treated as NEW (and therefore changed) even when its mtime
// predates changedSince (issue #320). A volume that filtersVolume rejects is archived
// in full, so it counts as changed (#1084), unless it is of a kind that the backup
// loop skips, or a single file that the parent holds as it is. A nil map degrades
// to mtime-only.
//
// links, which can be nil, notes the symbolic links of the unchanged volumes.
//
// Callers use this to decide whether a differential run needs to stop the
// container at all: when no volume changed, the in-loop per-volume
// pathChangedSince checks skip every volume anyway, so the stop/restart
// cycle would be pure downtime with no consistency benefit.
func anyVolumeChangedSince(ctx context.Context, mounts []container.MountPoint, exclusions []string, includedMounts []string, appdataOnly bool, effectivePrefixes []string, since func(source string) time.Time, prevBySource map[string]map[string]struct{}, prevResolvedBySource map[string]string, links *volumeLinkCollector) (map[string]bool, bool, error) {
	changes := make(map[string]bool)
	anyChanged := false
	for _, mnt := range mounts {
		if !backupableMount(string(mnt.Type)) {
			continue
		}
		if mnt.Source == "" || mnt.Destination == "" {
			continue
		}
		if !restorableVolume(string(mnt.Type), mnt.Name) {
			continue
		}
		if skip, _, overridable := shouldSkipVolumeFiltered(mnt.Source, string(mnt.Type), appdataOnly, effectivePrefixes); skip {
			if !overridable || !isMountForceIncluded(includedMounts, mnt.Destination) {
				continue
			}
		}
		if shouldExcludeMount(exclusions, mnt.Destination) {
			continue
		}
		// Walk from the resolved path so the relative paths match the
		// listing's, and treat a source whose resolution no longer matches
		// the parent's as changed: it is captured in full anyway, and the
		// container must be stopped for that capture (issue #353).
		resolved := resolveMountSource(mnt.Source)
		if resolvesIntoProtectedTree(mnt, resolved) {
			// Skipped by the backup loop; never walked (issue #742).
			continue
		}
		info, err := os.Lstat(resolved)
		if err != nil {
			return nil, false, fmt.Errorf("stat volume %s: %w", mnt.Source, err)
		}
		if unsupportedInode(info) {
			continue
		}
		prevPaths, hasBaseline := prevBySource[mnt.Source]
		changed := !holdsFileMount(prevPaths, info)
		if prevBySource == nil || filtersVolume(info, hasBaseline, reuseParentVolumeListing(mnt.Source, resolved, prevResolvedBySource)) {
			changed, err = links.pathChanged(ctx, mnt.Destination, resolved, since(mnt.Source), prevPaths)
			if err != nil {
				return nil, false, fmt.Errorf("checking volume %s changes: %w", mnt.Source, err)
			}
		}
		changes[mnt.Source] = changed
		if changed {
			anyChanged = true
		}
	}
	return changes, anyChanged, nil
}

// chunkedPrevBySource derives the per-volume previous listing (mount source
// host path -> volume-relative path set) from the parent manifest's volume
// sub-manifests, mirroring the classic path's prev_volume_listing_paths. Used
// by the chunked (dedup) stop decision so a NEW stale-mtime file flips an
// otherwise-unchanged volume to changed (issue #320) — the same semantics the
// classic Backup path's prev-aware stop check already has. A nil parent or a
// nil repo omits every volume. A volume whose parent entry is missing, holds
// the skip sentinel, or whose sub-manifest is unreadable gets an EMPTY set:
// every pre-existing file then reports as absent-from-parent (changed), which
// forces the stop decision to keep needsStop set. Omitting the volume instead
// would let the pre-check report the volume unchanged (mtime-only) and skip
// the stop, while the archiving loop below later takes the full-chunk
// fallback on a still-running container — an inconsistent live backup.
func chunkedPrevBySource(parent *dedup.Manifest, mounts []container.MountPoint, repo *dedup.Repo) map[string]map[string]struct{} {
	if parent == nil || repo == nil {
		return nil
	}
	out := make(map[string]map[string]struct{})
	for _, mnt := range mounts {
		if !backupableMount(string(mnt.Type)) || mnt.Source == "" || mnt.Destination == "" {
			continue
		}
		if file, ok := parent.Files[containerVolFilePrefix+mnt.Destination]; ok {
			out[mnt.Source] = map[string]struct{}{fileMountListing(file.Size, file.ModTime): {}}
			continue
		}
		pe, ok := parent.Files[containerVolPrefix+mnt.Destination]
		if !ok || len(pe.Chunks) == 0 {
			out[mnt.Source] = map[string]struct{}{}
			continue
		}
		sub, err := repo.GetManifest(pe.Chunks[0])
		if err != nil {
			out[mnt.Source] = map[string]struct{}{}
			continue
		}
		set := make(map[string]struct{}, len(sub.Files)+len(sub.Links))
		for p, e := range sub.Files {
			set[p] = struct{}{}
			if e.IsDir {
				set[dirListingMark+p] = struct{}{}
			}
		}
		for p := range sub.Links {
			set[p] = struct{}{}
			set[symlinkListingMark+p] = struct{}{}
		}
		out[mnt.Source] = set
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// pinAndSettleDigestImage resolves and pins the container's backup-time image
// digest, calls ApprovalsSettled once image checks pass, and returns a rollback
// callback that restores the previous local tag if the caller subsequently
// returns a non-nil error. Shared by classic digest-only Restore and
// RestorePreparedChunked (#665).
func (h *ContainerHandler) pinAndSettleDigestImage(ctx context.Context, item BackupItem, image string, repoDigests []string, progress ProgressFunc, logPrefix string) (pinnedImage string, rollback func(error), err error) {
	var priorImageID string
	if _, digestErr := backupImageRef(image, repoDigests); digestErr == nil {
		if priorImageID, err = tagTarget(ctx, h.cli, image); err != nil {
			return "", nil, fmt.Errorf("container restore: %w; nothing was changed", err)
		}
	}
	pinnedImage, err = h.resolveChunkedImage(ctx, item, image, repoDigests, progress)
	if err != nil {
		return "", nil, err
	}
	ApprovalsSettled(ctx)
	if pinnedImage == "" {
		return "", func(error) {}, nil
	}
	var pinnedID string
	inspectCtx, cancelInspect := context.WithTimeout(context.WithoutCancel(ctx), imageTagRollbackTimeout)
	if pinned, pErr := h.cli.ImageInspect(inspectCtx, pinnedImage); pErr == nil {
		pinnedID = pinned.ID
	}
	cancelInspect()
	rollback = func(retErr error) {
		if retErr == nil {
			return
		}
		if pinnedID == "" {
			log.Printf("engine: %s: left %s as it is: the pinned image %s could not be inspected", logPrefix, image, pinnedImage)
			return
		}
		restoreImageTag(ctx, h.cli, image, priorImageID, pinnedID)
	}
	return pinnedImage, rollback, nil
}

// Restore restores a Docker container from a backup directory:
//  1. Loads the image from image.tar.
//  2. Reads the saved config (full docker inspect JSON).
//  3. Restores volume data from tar.gz archives.
//  4. Recreates the container from the saved configuration.
//  5. Restores the Unraid template XML (if present) so the Docker Manager
//     recognizes the container.
//  6. Starts the container if it was originally running.
//
// If item.Settings["restore_destination"] is set, volumes are extracted
// under that base directory instead of their original paths.
func (h *ContainerHandler) Restore(ctx context.Context, item BackupItem, sourceDir string, progress ProgressFunc) (retErr error) {
	if reviewed, ok := reviewedContainerFrom(ctx); ok {
		metadata, err := readStagedContainerMetadata(sourceDir)
		if err != nil {
			return err
		}
		destination, _ := item.Settings["restore_destination"].(string)
		clean, _ := item.Settings[SettingCleanDestination].(bool)
		fresh, err := h.ReviewClassicRestore(ctx, item, []ContainerBackupMetadata{metadata}, destination, clean)
		if err != nil {
			return err
		}
		if !reviewed.review.matches(fresh) {
			return ErrContainerReviewChanged
		}
	}

	// Determine the staged image source first: either a classic Digest-Only
	// Container Backup (image_ref.json, #665 / ADR 0018) or a legacy image
	// archive (image.tar*). Validate image_ref.json strictly offline even
	// during isolated drills, and keep Docker untouched until config and
	// approvals are authorised.
	imageRef, hasImageRef, imageRefErr := readContainerImageRef(sourceDir)
	if imageRefErr != nil {
		return fmt.Errorf("validating %s: %w", ContainerImageRefFile, imageRefErr)
	}
	var imagePath string
	if !hasImageRef {
		var err error
		imagePath, err = findArchive(sourceDir, "image.tar")
		if err != nil && !IsIsolatedDrill(ctx) {
			return fmt.Errorf("locating image archive: %w", err)
		}
	}

	// Step 1: Read and authorise the container config.
	progress(item.Name, 5, "reading config")
	configData, err := readStagedMeta(sourceDir, "config.json")
	if err != nil {
		return fmt.Errorf("reading config: %w", err)
	}

	// Decode using the shared partial-struct shape so both the classic
	// (tar-on-disk) restore and the dedup-chunked restore unmarshal the
	// same fields. See restoreInspect for the full shape.
	var inspect restoreInspect
	if err := json.Unmarshal(configData, &inspect); err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}
	inspect.restored = newRestoredMounts()
	if err := enforceRestorePrivileges(ctx, item, inspect); err != nil {
		return err
	}
	destination, _ := item.Settings["restore_destination"].(string)
	restoreDest, err := normalizeContainerRestoreDestination(destination)
	if err != nil {
		return err
	}
	isolatedDrill := IsIsolatedDrill(ctx)
	if isolatedDrill && restoreDest == "" {
		return fmt.Errorf("isolated restore drill requires an explicit isolated destination")
	}
	if isolatedDrill {
		if hasImageRef {
			if _, err := backupImageRef(inspect.Config.Image, []string{imageRef.Digest}); err != nil {
				return fmt.Errorf("validating %s against config.json: %w", ContainerImageRefFile, err)
			}
		} else if digestOnly, _ := item.Settings[SettingContainerImageDigestOnly].(bool); digestOnly {
			return fmt.Errorf("missing required %s for digest-only container", ContainerImageRefFile)
		}
	}
	if err := inspect.checkStructuredRestorePlan(ctx, item, restoreDest); err != nil {
		return err
	}
	if reviewed, ok := reviewedContainerFrom(ctx); ok {
		if err := validateReviewedContainerArchives(ctx, sourceDir, inspect, reviewed.review); err != nil {
			return err
		}
	}

	// Step 2: Resolve/load the container image (skipped during non-destructive
	// isolated drills so shared Docker image tags are never retargeted).
	//
	// For classic Digest-Only Container Backups (image_ref.json), pin or pull
	// the backup-time digest BEFORE ApprovalsSettled and BEFORE any container
	// or volume mutation so ErrRestoreNeedsApproval aborts cleanly (ADR 0009,
	// ADR 0018), mirroring RestorePreparedChunked.
	if hasImageRef && !isolatedDrill {
		var rollbackTag func(error)
		inspect.pinnedImage, rollbackTag, err = h.pinAndSettleDigestImage(ctx, item, inspect.Config.Image, []string{imageRef.Digest}, progress, "digest-only restore")
		if err != nil {
			return err
		}
		inspect.digestOnly = true
		defer func() { rollbackTag(retErr) }()
	} else {
		ApprovalsSettled(ctx)
		if !isolatedDrill {
			progress(item.Name, 15, "loading image")
			imgFile, err := os.Open(imagePath) // #nosec G304 — sourceDir is vault-controlled temp directory; findArchive only returns sourceDir-rooted paths
			if err != nil {
				return fmt.Errorf("opening image file: %w", err)
			}
			defer imgFile.Close()

			// Auto-detect compression so we can hand a plain-tar stream to docker.
			imgReader, closeImgDecompress, err := detectingReader(imgFile)
			if err != nil {
				return err
			}
			defer func() { _ = closeImgDecompress() }()

			resp, err := h.cli.ImageLoad(ctx, imgReader)
			if err != nil {
				return fmt.Errorf("loading image: %w", err)
			}
			// Drain the response to ensure the daemon completes the load.
			if _, reviewed := reviewedContainerFrom(ctx); reviewed {
				loadErr := checkContainerImageLoad(resp)
				_ = resp.Close()
				if loadErr != nil {
					return fmt.Errorf("loading the reviewed image: %w", loadErr)
				}
				if err := h.checkReviewedClassicImage(ctx, inspect); err != nil {
					return err
				}
			} else {
				_, _ = io.Copy(io.Discard, resp)
				_ = resp.Close()
			}
		}
	}

	if err := checkVolumeTargetCollisions(restoreDest, inspect.mountInfos()); err != nil {
		return err
	}

	// Step 3: Restore volumes.
	// Load the volumes manifest (if present) to know which were skipped.
	progress(item.Name, 30, "restoring volumes")
	savedManifest, manifestPresent, err := readVolumeManifest(sourceDir)
	if err != nil {
		return fmt.Errorf("volumes manifest for %s: %w", item.Name, err)
	}
	// The restore file picker's selection arrives as container-internal
	// absolute paths. Previously it was ignored here entirely and every volume
	// was extracted whole, whatever the user had picked (issue #275).
	selection := extractRestoreFilePaths(item.Settings)
	// Mounts nest, so routing a selected path to the right volume needs the
	// whole set, not just the mount under consideration.
	allDests := make([]string, 0, len(inspect.Mounts))
	for _, mount := range inspect.Mounts {
		if backupableMount(mount.Type) && mount.Destination != "" {
			allDests = append(allDests, mount.Destination)
		}
	}
	picked := NewVolumeSelection(selection, allDests)

	// Authorize every volume this restore will write before writing any. It
	// resolves archives the same way as the loop below, so a mount the manifest
	// omits cannot slip past on a source-hash archive.
	var liveSources []string
	if restoreDest == "" {
		var sources []string
		for i, mount := range inspect.Mounts {
			if !backupableMount(mount.Type) {
				continue
			}
			if _, wanted := picked.In(mount.Destination); !wanted {
				continue
			}
			entry, found := findVolumeManifestEntry(savedManifest, mount.Source, i)
			legacyIndex := legacyVolumeIndex(entry, found, manifestPresent, i)
			if _, archiveErr := resolveVolumeArchive(sourceDir, entry.Archive, mount.Source, legacyIndex); archiveErr == nil {
				sources = append(sources, mount.Source)
			}
		}
		liveSources = h.liveMountSources(ctx, item.Name)
		if err := authorizeVolumeSources(sources, liveSources); err != nil {
			return err
		}
	}

	if err := checkReviewedContainerPaths(ctx, inspect, restoreDest); err != nil {
		return err
	}
	if !isolatedDrill {
		if err := h.stopReviewedContainer(ctx); err != nil {
			return err
		}
	}

	ctx = withMountTargets(ctx, restoreDest, inspect.mountInfos())
	// One counter for every volume extracted (#456).
	ctx, _ = ensureItemProgress(ctx, item.Name, PhaseProcessing, nil)
	for i, mount := range inspect.Mounts {
		if !backupableMount(mount.Type) {
			continue
		}
		volIncludes, volWanted := picked.In(mount.Destination)
		if !volWanted {
			log.Printf("engine: restore: skipping volume %s — the selected files are all outside it", mount.Destination)
			continue
		}
		// Correlate by the mount's stable key rather than its position:
		// Docker can report the same mounts in a different order after a
		// container recreate, which paired one volume's archive with another
		// volume's target (issue #352). Restore points written before that
		// fix are still index-named, hence the fallbacks.
		savedEntry, entryFound := findVolumeManifestEntry(savedManifest, mount.Source, i)

		if deliberatelySkipped(savedManifest, mount.Source, mount.Destination) {
			log.Printf("engine: restore: skipping volume %s at %s — the backup left it out", mount.Source, mount.Destination)
			continue
		}

		legacyIndex := legacyVolumeIndex(savedEntry, entryFound, manifestPresent, i)

		volArchive, err := resolveVolumeArchive(sourceDir, savedEntry.Archive, mount.Source, legacyIndex)
		if err != nil {
			// Explain the absence when the manifest recorded a reason.
			if !savedEntry.BackedUp && savedEntry.SkipReason != "" {
				log.Printf("engine: restore: skipping volume %s (was excluded: %s)", mount.Source, savedEntry.SkipReason)
			} else {
				// Nothing recorded a reason: the mount exists in the config
				// but no archive could be resolved for it — a source path
				// that changed since the backup lands here. Say so, rather
				// than reporting a complete restore with a volume missing.
				log.Printf("engine: restore: skipping volume %s — no archive found: %v", mount.Source, err)
			}
			continue // skip if archive doesn't exist
		}

		if restoreDest == "" {
			if err := authorizeVolumeSources([]string{mount.Source}, liveSources); err != nil {
				return err
			}
		}

		// For named volumes the recreated container's bind is rewritten to
		// restoreDest/<volume-name> (see recreateAndStartContainer), so the
		// data must land there too — not restoreDest/_data.
		// Collisions are rejected up-front by checkVolumeTargetCollisions.
		targetPath, err := volumeRestoreTarget(restoreDest, mount.Type, mount.Name, mount.Source)
		if err != nil {
			return err
		}
		if !restorePathSafe(targetPath) || strings.Contains(targetPath, "../") || strings.Contains(targetPath, "..\\") {
			return fmt.Errorf("suspicious volume target path %q", targetPath)
		}
		normalizedTargetPath, err := normalizeRestorePath(targetPath)
		if err != nil {
			return err
		}
		if err := checkReviewedVolumeTarget(ctx, mount.Destination, normalizedTargetPath); err != nil {
			return err
		}
		targetPath = normalizedTargetPath

		// The manifest records what this mount was: a file-based bind mount
		// extracts differently, and a directory mount carries the metadata of
		// its own root, which no tar archive records. savedEntry was resolved
		// by stable key above.
		isFileMount := savedEntry.IsFile

		if isFileMount {
			if err := mkdirRestored(filepath.Dir(targetPath), 0750); err != nil {
				return fmt.Errorf("creating parent dir for %s: %w", targetPath, err)
			}
			if err := untarFile(ctx, volArchive, targetPath); err != nil {
				return fmt.Errorf("restoring volume file %s: %w", targetPath, err)
			}
			inspect.restored.add(mount.Destination)
		} else {
			if err := mkdirRestored(targetPath, 0750); err != nil {
				return fmt.Errorf("creating volume dir %s: %w", targetPath, err)
			}
			// Replace the volume rather than merging into it, when the
			// restore asked for that (issue #321). Per volume, so a
			// container's other mounts are untouched.
			if err := cleanRestoreDestination(item, targetPath, volIncludes); err != nil {
				return err
			}
			if err := untarDirectoryFiltered(ctx, volArchive, targetPath, volIncludes); err != nil {
				return fmt.Errorf("restoring volume %s: %w", targetPath, err)
			}
			applyVolumeRootMeta(targetPath, savedEntry.RootMode, savedEntry.RootUID, savedEntry.RootGID)
			applyModTimeFromTime(targetPath, savedEntry.RootModTime)
			if len(volIncludes) == 0 {
				inspect.restored.add(mount.Destination)
			}
		}
	}

	// Step 4-6: Recreate the container, restore the Unraid template XML,
	// repopulate update-status, and start the container if it was running.
	// Skipped during non-destructive isolated drills so production containers
	// and live Unraid templates are never stopped, removed, or reconfigured.
	if isolatedDrill {
		// A Restore Drill's selective extraction (#793) never preserves the
		// dump: the drill fetches it on its own, into its own staging and
		// within its size budget (#794).
		if dumpPath := findDatabaseDump(sourceDir); dumpPath != "" && RestoreSelection(ctx) == nil {
			saved, err := preserveDatabaseDump(ctx, dumpPath, restoreDest, inspect)
			if err != nil {
				return fmt.Errorf("preserving database dump for isolated drill: %w", err)
			}
			if saved != "" {
				progress(item.Name, 97, "database dump saved to "+saved)
			}
		}
		progress(item.Name, 100, "isolated drill restore complete")
		return nil
	}
	if err := enforceBindsAfterLinks(ctx, item, inspect); err != nil {
		return err
	}
	if hasImageRef {
		containerID, err := h.recreateAndStartContainerID(ctx, item, inspect, restoreDest, sourceDir, progress)
		if err != nil {
			return err
		}
		seedRestoredImageStatus(ctx, h.cli, inspect.Config.Image, containerID)
	} else {
		if err := h.recreateAndStartContainer(ctx, item, inspect, restoreDest, sourceDir, progress); err != nil {
			return err
		}
	}

	progress(item.Name, 100, "restore complete")
	return nil
}

// restoreInspect is the partial-struct shape used to decode the saved
// container inspect JSON. It carries only the fields we actually need to
// recreate the container; the rest are intentionally dropped so we stay
// resilient against Docker API version churn. Used by both the classic
// (tar-on-disk) and dedup-chunked restore paths so the two share one
// container-recreation pipeline.
type restoreInspect struct {
	ID      string `json:"Id"`
	ImageID string `json:"Image"`
	Name    string `json:"Name"`
	Config  struct {
		Hostname     string            `json:"Hostname"`
		Domainname   string            `json:"Domainname"`
		User         string            `json:"User"`
		Env          []string          `json:"Env"`
		Cmd          []string          `json:"Cmd"`
		Entrypoint   []string          `json:"Entrypoint"`
		Image        string            `json:"Image"`
		Labels       map[string]string `json:"Labels"`
		WorkingDir   string            `json:"WorkingDir"`
		ExposedPorts map[string]any    `json:"ExposedPorts"`
		MacAddress   string            `json:"MacAddress"` // legacy Docker inspect field
	} `json:"Config"`
	HostConfig struct {
		Binds        []string           `json:"Binds"`
		Mounts       []mounttypes.Mount `json:"Mounts"`
		NetworkMode  string             `json:"NetworkMode"`
		PortBindings map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"PortBindings"`
		RestartPolicy struct {
			Name              string `json:"Name"`
			MaximumRetryCount int    `json:"MaximumRetryCount"`
		} `json:"RestartPolicy"`
		Privileged bool     `json:"Privileged"`
		CapAdd     []string `json:"CapAdd"`
		CapDrop    []string `json:"CapDrop"`
		Dns        []string `json:"Dns"`
		DnsSearch  []string `json:"DnsSearch"`
		ExtraHosts []string `json:"ExtraHosts"`
		IpcMode    string   `json:"IpcMode"`
		PidMode    string   `json:"PidMode"`
		Devices    []struct {
			PathOnHost        string `json:"PathOnHost"`
			PathInContainer   string `json:"PathInContainer"`
			CgroupPermissions string `json:"CgroupPermissions"`
		} `json:"Devices"`
		Tmpfs      map[string]string `json:"Tmpfs"`
		ShmSize    int64             `json:"ShmSize"`
		CpusetCpus string            `json:"CpusetCpus"`
		Memory     int64             `json:"Memory"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]restoreNetworkEndpoint `json:"Networks"`
	} `json:"NetworkSettings"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`

	// pinnedImage is the backup-time digest the tag was pointed at, or "". It is
	// decided during the restore and never read from the backup.
	pinnedImage string
	// digestOnly marks a restore whose image was already loaded from a chunked
	// backup, or a classic Digest-Only Container Backup restore whose
	// image was already resolved by resolveChunkedImage (pinned digest or
	// approved unpinned pull), so recreateAndStartContainerID skips
	// populateRepoDigestsViaPull and image_meta.json seeding.
	digestOnly bool
	// restored lists the mounts this restore wrote whole; nil when unknown.
	// Shared by copies of the inspect, so the volume restore can fill it.
	restored *restoredMounts
}

// restoredMounts is the set of container mount destinations a restore wrote
// whole. A mount excluded at backup, outside the selected files or only
// partly selected is not in it, so nothing else is written there (#792).
type restoredMounts struct{ dests map[string]bool }

func newRestoredMounts() *restoredMounts { return &restoredMounts{dests: map[string]bool{}} }

func (r *restoredMounts) add(dest string) {
	if r != nil {
		r.dests[path.Clean(dest)] = true
	}
}

// has reports whether dest was written whole; false when r is nil.
func (r *restoredMounts) has(dest string) bool {
	return r != nil && r.dests[path.Clean(dest)]
}

// mountInfo carries the mount fields needed to route a chunked volume
// restore to the correct target directory. It mirrors the anonymous struct
// in restoreInspect.Mounts but as a named type so it can be passed in maps.
type mountInfo struct {
	Type        string
	Name        string
	Source      string
	Destination string
}

// mountInfos converts the anonymous mount structs into the named type, so both
// restore paths can share helpers that take a mount list.
func (ri restoreInspect) mountInfos() []mountInfo {
	out := make([]mountInfo, 0, len(ri.Mounts))
	for _, m := range ri.Mounts {
		out = append(out, mountInfo{Type: m.Type, Name: m.Name, Source: m.Source, Destination: m.Destination})
	}
	return out
}

func containerRestoreBinds(binds []string, restoreDest string) ([]string, []volumePathRewrite, error) {
	// If restoring to an alternate destination, rewrite bind source paths.
	// The pairs are kept so the Unraid template can be rewritten to the very
	// same paths — the binds are the single source of truth for the remap,
	// and the two drifting apart is what issue #336 reported.
	var templateRewrites []volumePathRewrite
	if restoreDest != "" {
		rewritten := make([]string, 0, len(binds))
		for _, bind := range binds {
			parts := strings.SplitN(bind, ":", 2)
			if len(parts) == 2 && keepsHostBindSource(restoreDest, "bind", parts[0]) {
				rewritten = append(rewritten, bind)
			} else if len(parts) == 2 {
				sourceName, err := normalizeRestoreComponent(filepath.Base(parts[0]))
				if err != nil {
					return nil, nil, err
				}
				newSource := filepath.Join(restoreDest, sourceName)
				rewritten = append(rewritten, newSource+":"+parts[1])
				templateRewrites = append(templateRewrites, volumePathRewrite{Old: parts[0], New: newSource})
			} else {
				rewritten = append(rewritten, bind)
			}
		}
		binds = rewritten
	}
	return binds, templateRewrites, nil
}

// recreateAndStartContainer is recreateAndStartContainerID for callers that
// do not need the new container's ID.
func (h *ContainerHandler) recreateAndStartContainer(ctx context.Context, item BackupItem, inspect restoreInspect, restoreDest, sourceDir string, progress ProgressFunc) error {
	_, err := h.recreateAndStartContainerID(ctx, item, inspect, restoreDest, sourceDir, progress)
	return err
}

// recreateAndStartContainerID is the shared post-volume-restore pipeline:
//
//  1. Remove any existing container with the same name.
//  2. Build typed Config / HostConfig / NetworkingConfig from the decoded
//     inspect struct (rewriting bind source paths when restoring to an
//     alternate destination).
//  3. Create the container.
//  4. Restore the Unraid template XML if the backup contains the sidecar.
//  5. Repopulate Unraid's docker update-status cache so the "Check for
//     Updates" UI badge works after restore.
//  6. Start the container if it was originally running.
//
// Hoisted from the classic Restore method so the dedup-chunked
// RestoreChunked path uses the same code, avoiding a 200-LOC copy.
func (h *ContainerHandler) recreateAndStartContainerID(ctx context.Context, item BackupItem, inspect restoreInspect, restoreDest, sourceDir string, progress ProgressFunc) (string, error) {
	progress(item.Name, 55, "recreating container")
	containerName := restoredContainerName(item, inspect)
	safeContainerName, err := normalizeRestoreComponent(containerName)
	if err != nil {
		return "", err
	}
	containerName = safeContainerName

	// Volumes may have taken hours, and an update could have moved the tag in
	// the meantime, so it is pointed back and checked again just before create.
	// It runs before the existing container is removed, so a failure leaves it in place.
	if inspect.pinnedImage != "" {
		if err := pinBackupImage(ctx, h.cli, inspect.Config.Image, inspect.pinnedImage); err != nil {
			return "", fmt.Errorf("re-checking backup-time image: %w", err)
		}
	}

	reviewed, operatorReviewed := reviewedContainerFrom(ctx)
	if operatorReviewed && inspect.pinnedImage == "" {
		if err := h.checkReviewedClassicImage(ctx, inspect); err != nil {
			return "", err
		}
	}
	mounts, mountRewrites, err := inspect.structuredRestoreBinds(restoreDest)
	if err != nil {
		return "", err
	}
	if err := enforceStructuredBindPrivileges(ctx, item, mounts); err != nil {
		return "", fmt.Errorf("%w: the resolved structured bind needs host access approval before replacement", ErrRestoreNeedsApproval)
	}
	for _, mount := range mounts {
		if err := checkStructuredBindSource(mount); err != nil {
			return "", err
		}
	}

	// Remove existing container with the same name if present.
	if operatorReviewed {
		if err := checkReviewedContainerPathPlan(ctx, inspect, restoreDest, mounts); err != nil {
			return "", err
		}
		if err := h.removeReviewedContainer(ctx, reviewed); err != nil {
			return "", err
		}
	} else if existResult, err := h.cli.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{}); err == nil {
		existing := existResult.Container
		if existing.State != nil && existing.State.Running {
			_, _ = h.cli.ContainerStop(ctx, existing.ID, client.ContainerStopOptions{})
		}
		_, _ = h.cli.ContainerRemove(ctx, existing.ID, client.ContainerRemoveOptions{Force: true})
	}

	// Build container config.
	// Convert the inspected ExposedPorts (raw `"<port>/<proto>": {}` JSON
	// from the original container) into the typed PortSet the Docker API
	// requires. Without this the restored container has no exposed ports,
	// which causes the Unraid Docker page to show blank "Container Port"
	// and "LAN IP:Port" columns until the user opens Edit → Done.
	exposedPorts := network.PortSet{}
	for portKey := range inspect.Config.ExposedPorts {
		p, err := network.ParsePort(portKey)
		if err != nil {
			log.Printf("engine: restore: skipping malformed exposed port %q for %s: %v", portKey, item.Name, err)
			continue
		}
		exposedPorts[p] = struct{}{}
	}

	containerConfig := &container.Config{
		Hostname:     inspect.Config.Hostname,
		Domainname:   inspect.Config.Domainname,
		User:         inspect.Config.User,
		Env:          inspect.Config.Env,
		Cmd:          inspect.Config.Cmd,
		Entrypoint:   inspect.Config.Entrypoint,
		Image:        inspect.Config.Image,
		Labels:       inspect.Config.Labels,
		WorkingDir:   inspect.Config.WorkingDir,
		ExposedPorts: exposedPorts,
	}
	// Docker reports a host name and the image's ports for a container that
	// shares another container's network, but refuses to create one with them.
	if container.NetworkMode(inspect.HostConfig.NetworkMode).IsContainer() {
		containerConfig.Hostname, containerConfig.Domainname, containerConfig.ExposedPorts = "", "", nil
	}

	// Build host config.
	binds, templateRewrites, err := containerRestoreBinds(inspect.HostConfig.Binds, restoreDest)
	if err != nil {
		return "", err
	}
	templateRewrites = append(templateRewrites, mountRewrites...)

	// Convert the inspected PortBindings (raw `"<port>/<proto>": [{HostIp, HostPort}]`
	// JSON from the original container) into the typed network.PortMap the
	// Docker API requires. This is what populates the "LAN IP:Port" column
	// on the Unraid Docker page — without it the restored container has no
	// host-port bindings and the column shows blank until the user opens
	// Edit → Done in the Unraid UI.
	portBindings := network.PortMap{}
	for portKey, bindings := range inspect.HostConfig.PortBindings {
		p, err := network.ParsePort(portKey)
		if err != nil {
			log.Printf("engine: restore: skipping malformed port binding %q for %s: %v", portKey, item.Name, err)
			continue
		}
		converted := make([]network.PortBinding, 0, len(bindings))
		for _, b := range bindings {
			pb := network.PortBinding{HostPort: b.HostPort}
			if b.HostIP != "" {
				if addr, parseErr := netip.ParseAddr(b.HostIP); parseErr == nil {
					pb.HostIP = addr
				}
				// Empty/invalid HostIP is left as the zero netip.Addr,
				// which Docker treats as "bind on all interfaces" —
				// matching docker's own default behaviour.
			}
			converted = append(converted, pb)
		}
		portBindings[p] = converted
	}

	hostConfig := &container.HostConfig{
		Binds:        binds,
		Mounts:       mounts,
		NetworkMode:  container.NetworkMode(inspect.HostConfig.NetworkMode),
		PortBindings: portBindings,
		RestartPolicy: container.RestartPolicy{
			Name:              container.RestartPolicyMode(inspect.HostConfig.RestartPolicy.Name),
			MaximumRetryCount: inspect.HostConfig.RestartPolicy.MaximumRetryCount,
		},
		Privileged: inspect.HostConfig.Privileged,
		CapAdd:     inspect.HostConfig.CapAdd,
		CapDrop:    inspect.HostConfig.CapDrop,
		DNS:        parseDNSAddrs(inspect.HostConfig.Dns),
		DNSSearch:  inspect.HostConfig.DnsSearch,
		ExtraHosts: inspect.HostConfig.ExtraHosts,
		IpcMode:    container.IpcMode(inspect.HostConfig.IpcMode),
		PidMode:    container.PidMode(inspect.HostConfig.PidMode),
		Tmpfs:      inspect.HostConfig.Tmpfs,
		ShmSize:    inspect.HostConfig.ShmSize,
		CpusetCpus: inspect.HostConfig.CpusetCpus,
		Memory:     inspect.HostConfig.Memory,
	}

	// Convert devices.
	for _, d := range inspect.HostConfig.Devices {
		hostConfig.Devices = append(hostConfig.Devices, container.DeviceMapping{
			PathOnHost:        d.PathOnHost,
			PathInContainer:   d.PathInContainer,
			CgroupPermissions: d.CgroupPermissions,
		})
	}

	// The DockerMan sidecar records an explicitly configured primary MAC.
	// Read it before Docker create, then reuse it when restoring the template.
	var template []byte
	if sourceDir != "" {
		if data, err := os.ReadFile(filepath.Join(sourceDir, containerTemplateFile)); err == nil { // #nosec G304 — sourceDir is vault-controlled
			template = data
		}
	}

	created, err := h.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           containerConfig,
		HostConfig:       hostConfig,
		NetworkingConfig: inspect.restoreNetworkingConfig(template),
		Name:             containerName,
	})
	if err != nil {
		return "", fmt.Errorf("creating container: %w", err)
	}

	// Step 5: Restore the Unraid template XML. Both formats reach this one
	// path: the classic backup writes the template into its source directory,
	// and the chunked restore materialises the template it captured into a
	// directory of the same shape (see writeChunkedRestoreSidecars).
	if template != nil {
		progress(item.Name, 80, "restoring template")
		// Keep the template in step with the binds the restore created.
		// With no custom destination, copy the template byte-for-byte (#336).
		if len(templateRewrites) > 0 {
			template = rewriteTemplateVolumePaths(template, templateRewrites)
			log.Printf("engine: restore: rewrote %d volume path(s) in the Unraid template for %s so Edit shows the same mappings as the running container", len(templateRewrites), containerName)
		}
		templateDest := containerTemplatePath(containerName) // #nosec G703 //nolint:gosec // path is constructed from trusted container name
		if mkErr := os.MkdirAll(filepath.Dir(templateDest), 0750); mkErr == nil {
			_ = os.WriteFile(templateDest, template, 0600) // #nosec G703 //nolint:gosec // best-effort restore of template
		}
	}

	// Step 5b: Repopulate Unraid's docker update-status so the "Check for
	// Updates" feature works for the restored container. `docker load`
	// doesn't preserve RepoDigests, so the Unraid Docker Manager would
	// otherwise be unable to compute a local digest and show "not available".
	//
	// Strategy: first try to refresh RepoDigests via a `docker pull` —
	// non-destructive when the layers we just loaded are already up to date
	// with the registry, and it lets Docker populate RepoDigests natively
	// (which is the only thing Unraid actually reads). If the pull succeeds
	// the JSON-meta seeding is still safe to run as a confirmation, but
	// when it fails (offline / private registry / etc.) we fall back to
	// seeding from `image_meta.json` captured at backup time.
	//
	// A pinned chunked or classic digest-only restore skips the pull: the
	// digest pull already set RepoDigests (and pulling the tag would move it
	// off the backup-time image), while an approved unpinned digest-only
	// restore already pulled the tag inside resolveChunkedImage.
	if _, reviewed := reviewedContainerFrom(ctx); !reviewed && inspect.pinnedImage == "" && !inspect.digestOnly {
		_ = populateRepoDigestsViaPull(ctx, h.cli, inspect.Config.Image)
	}
	if sourceDir != "" && !inspect.digestOnly {
		restoreUnraidUpdateStatus(sourceDir, inspect.Config.Image)
	}

	// Step 6: Start container if it was originally running.
	// A database dump the backup carried only ever exists inside sourceDir,
	// the temporary restore staging directory — it is a sidecar of the
	// backup, not part of any restored volume. Track it here so both the
	// running (reload) and the leave-in-place paths can act on it, and so it
	// is preserved somewhere durable before the staging dir is cleaned up.
	var pendingDump string
	var replay dumpReplay
	if sourceDir != "" {
		pendingDump = findDatabaseDump(sourceDir)
		replay = restoreDumpReplay(sourceDir, pendingDump, inspect)
	}
	// Reason the dump ends up preserved rather than replayed, for the
	// operator-facing log in Step 8. Defaults to the running-but-volume-newer
	// case; overridden below for the not-running and not-ready cases.
	dumpReason := "Vault loads it only when the volumes were backed up while the container ran"
	if !inspect.State.Running {
		dumpReason = "the container was not running"
		// Docker creates a container without checking its networks, and only
		// a start reports a missing one. Nothing starts this container here,
		// so say it now (#1004).
		h.warnMissingNetworks(ctx, containerName, inspect)
	}
	// A file-picker restore writes only the selected paths. Replaying the
	// dump would rewrite the whole database, including data the operator
	// chose not to restore, so the dump is preserved for manual replay.
	replayAllowed := databaseReplayRequested(sourceDir) && !partialFileRestore(item)
	if partialFileRestore(item) {
		dumpReason = "only selected files were restored"
	}

	// Redis/Valkey load dump.rdb at start-up, so their snapshot is placed
	// into the restored data directory before the container starts — and
	// only when no AOF files would make the server ignore it (#792).
	dataMissing := false // the restored data is missing, or may be damaged
	if pendingDump != "" && replay.beforeStart() && !partialFileRestore(item) {
		hostMounts := restoredHostMounts(mounts, inspect, restoreDest)
		layout, unknown := redisPlacementLayout(replay, binds, hostMounts)
		dataMount := redisDataMount(layout, inspect)
		dataMissing = dataMount == "" || !inspect.restored.has(dataMount)
		if dataMount == "" {
			progress(item.Name, 88, "placing database snapshot")
			if dumpReason = unknown; unknown == "" {
				dumpReason = h.copyDumpIntoContainer(ctx, created.ID, layout, pendingDump, inspect.HostConfig.Tmpfs)
			}
			if dumpReason == "" {
				log.Printf("engine: %s: %s snapshot copied into the container for the server to load at start-up", item.Name, replay.Kind)
				recordContainerCheck(ctx, ContainerDatabaseReplayed)
				pendingDump = ""
			}
		} else if replayAllowed {
			progress(item.Name, 88, "placing database snapshot")
			if placed, reason := placeDumpBeforeStart(ctx, item.Name, replay, pendingDump, binds, hostMounts, inspect.restored.has); placed {
				recordContainerCheck(ctx, ContainerDatabaseReplayed)
				pendingDump = ""
			} else {
				dumpReason = reason
			}
		}
	}

	if inspect.State.Running {
		progress(item.Name, 90, "starting container")
		if _, err := h.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			recordContainerCheck(ctx, ContainerStartFailed)
			return created.ID, fmt.Errorf("starting restored container: %w", err)
		}
		recordContainerCheck(ctx, ContainerStarted)

		// Step 7: reload a logical database dump, if the backup requested it.
		//
		// PostgreSQL undoes a failed reload, so the volume restore stands and that
		// is a warning. For the other servers a failure is NOT swallowed. The
		// reload replays into the server
		// restored from its volume, and the dump's own DROP/replace statements
		// mutate that state as soon as it starts — so once it has begun, the
		// file-level result is no longer an intact fallback. Reporting success
		// over a half-applied dump would hand back a database that looks
		// restored and is not.
		//
		// Failing to become ready is different: nothing has been replayed, the
		// volume restore stands on its own, so that is a warning and the dump
		// is preserved below rather than lost.
		if pendingDump != "" && replayAllowed && !replay.beforeStart() {
			progress(item.Name, 95, "reloading database dump")
			if err := h.waitForDumpReplay(ctx, created.ID, replay); err != nil {
				log.Printf("engine: %s: WARNING database did not become ready, dump not reloaded (the file-level restore stands): %v", item.Name, err)
				dumpReason = "the database did not become ready"
				recordContainerCheck(ctx, ContainerDatabaseNotReady)
			} else {
				recordContainerCheck(ctx, ContainerDatabaseReady)
				err := h.replayDatabaseDump(ctx, created.ID, item.Name, replay, pendingDump)
				_, undone := errors.AsType[*reloadUndoneError](err)
				if undone && ctx.Err() != nil {
					return created.ID, fmt.Errorf("the restore of %s stopped while it loaded the database dump, and the restored databases were put back: %w", item.Name, ctx.Err())
				}
				if undone {
					// The databases of the volume restore are back in place, so
					// they stand on their own and the dump is preserved below.
					log.Printf("engine: %s: WARNING the database dump was not loaded and the restored databases were put back: %v", item.Name, err)
					recordContainerCheck(ctx, ContainerDatabaseReplayFailed)
					dumpReason = "loading it failed, so the server keeps the databases it started with, which can be damaged if they were copied while it ran: " + err.Error()
					dataMissing = true
				} else if err != nil {
					// Fatal, per the invariant above. The reload has already
					// begun executing the dump's DROP/replace statements against
					// the volume-restored server, so the file-level result is no
					// longer an intact fallback to "stand on". A timeout, SQL
					// error, or full disk part-way through leaves tables dropped
					// and only partly recreated; returning nil here would report
					// that as a completed restore.
					recordContainerCheck(ctx, ContainerDatabaseReplayFailed)
					return created.ID, fmt.Errorf("reloading database dump for %s: %w (the database is partially reloaded — "+
						"its contents are not the restored state and should not be relied on)", item.Name, err)
				} else {
					recordContainerCheck(ctx, ContainerDatabaseReplayed)
					// Reloaded successfully; nothing left to preserve.
					pendingDump = ""
				}
			}
		}
	}

	// Step 8 (#289): a dump that was not reloaded — because the restored volume
	// is the newer, consistent copy, the container was not running, or the
	// server never became ready — would otherwise disappear with the staging
	// directory. Copy it somewhere durable and report the final path so the
	// operator can locate it (and replay it manually if they choose).
	if pendingDump != "" {
		warn := func(format string, args ...any) {
			// Leaving the database alone is what a restore of selected files is for.
			if !partialFileRestore(item) {
				RestoreWarningsFrom(ctx).Add(fmt.Sprintf(format, args...))
			}
		}
		if saved, err := preserveDatabaseDump(ctx, pendingDump, restoreDest, inspect); err != nil {
			log.Printf("engine: %s: WARNING could not preserve database dump %s: %v", item.Name, pendingDump, err)
			warn("The Database Dump of %s was not loaded (%s), and Vault could not save it: %v. It is still in the backup.", item.Name, dumpReason, err)
		} else if saved != "" {
			progress(item.Name, 97, "database dump saved to "+saved)
			log.Printf("engine: %s: database dump not reloaded (%s) — saved to %s for manual replay", item.Name, dumpReason, saved)
			if dataMissing {
				warn("The Database Dump of %s was not loaded (%s). It was saved to %s.", item.Name, dumpReason, saved)
			}
		} else {
			log.Printf("engine: %s: database dump not reloaded (%s) and no durable restore location was available; it remains only in the temporary staging directory", item.Name, dumpReason)
			warn("The Database Dump of %s was not loaded (%s), and there was no restored folder to save it in. It is still in the backup.", item.Name, dumpReason)
		}
	}
	return created.ID, nil
}

// preserveDatabaseDump copies a database dump that will not be auto-reloaded
// out of the temporary restore staging directory into a persistent, operator-
// discoverable location, returning the final path (or "" if there is nowhere
// durable to place it). The dump is a sidecar of the backup, not part of any
// restored volume, so without this it would vanish with the staging directory
// once the restore completes (#289).
func preserveDatabaseDump(ctx context.Context, dumpPath, restoreDest string, inspect restoreInspect) (string, error) {
	base := restoreDest
	if base == "" {
		// In-place restore: no custom destination was given, so land the dump
		// beside the container's first restored directory mount, which persists
		// on the host after the staging directory is cleaned up. File mounts
		// are skipped: their source is a single bind-mounted file, so dropping
		// the dump beside it would be surprising and could land it in an
		// unrelated directory.
		for _, m := range inspect.Mounts {
			if !backupableMount(m.Type) || m.Source == "" {
				continue
			}
			if info, err := os.Stat(m.Source); err != nil || !info.IsDir() {
				continue
			}
			// The mount list came from the backup, so the dump directory has
			// to pass the same test an in-place volume restore does. A named
			// volume's data directory passes for its own volume directory.
			if !dumpBesideAllowed(m.Source) {
				continue
			}
			base = filepath.Dir(m.Source)
			break
		}
	}
	if base == "" {
		return "", nil
	}
	// Prefix with the container name so restores that share a parent directory
	// (e.g. several appdata containers under /mnt/user/appdata) do not collide
	// on a bare "database.sql". base originates from a user-supplied restore
	// destination (or an inspected mount source), so confirm it resolves within
	// the approved restore roots before creating it; copyFile applies the same
	// guard to the file path itself.
	if !restorePathSafe(base) || strings.Contains(base, "../") || strings.Contains(base, "..\\") {
		return "", fmt.Errorf("suspicious dump destination %q", base)
	}
	safeBase, err := normalizeRestorePath(base)
	if err != nil {
		return "", fmt.Errorf("resolving dump destination: %w", err)
	}
	if err := mkdirRestored(safeBase, 0750); err != nil {
		return "", fmt.Errorf("creating dump destination %s: %w", safeBase, err)
	}
	dest := filepath.Join(base, restoreDumpName(inspect.Name, filepath.Base(dumpPath)))
	if err := copyFile(ctx, dumpPath, dest); err != nil {
		return "", fmt.Errorf("copying database dump to %s: %w", dest, err)
	}
	return dest, nil
}

// restoreDumpName builds a collision-resistant file name for a preserved dump,
// prefixing the container name (sanitised to a single path component) onto the
// dump's base name. Falls back to the bare dump name when the container name
// yields nothing usable.
func restoreDumpName(containerName, dumpBase string) string {
	clean := filepath.Base(strings.TrimPrefix(containerName, "/"))
	if clean == "" || clean == "." || clean == string(filepath.Separator) {
		return dumpBase
	}
	return clean + "-" + dumpBase
}

// findDatabaseDump locates the dump file a backup may carry, whatever
// compression it was written with.
func findDatabaseDump(sourceDir string) string {
	for _, artifact := range databaseDumpArtifacts {
		for _, ext := range []string{"", ".gz", ".zst"} {
			candidate := filepath.Join(sourceDir, artifact+ext)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

// Special manifest-key prefixes used by the dedup-chunked container backup
// format. The Manifest.Files map mixes these synthetic keys (always prefixed
// "__") with… nothing else: containers only ever store synthetic entries,
// never per-file entries (per-file chunking happens inside the nested
// FolderHandler manifests pointed to by the __vol__ entries). Document the
// shape here so future readers don't have to reverse-engineer it.
//
//	__inspect            → one-chunk entry holding json.Marshal(container.InspectResponse)
//	__image_meta         → one-chunk entry holding imageMeta JSON (best-effort)
//	__vol__<destination> → one-chunk entry whose single chunk ID is the
//	                       sub-manifest ID of a nested FolderHandler.BackupChunked
//	                       for that bind mount's source path. Skipped volumes are
//	                       represented with Size: -1 and an empty Chunks slice,
//	                       so the volume manifest is preserved for diagnostics
//	                       even when we didn't back it up.
//	__volfile__<destination> → a single-file bind mount (a Tailscale hook
//	                       file, a config file bound on its own), chunked
//	                       directly with its mode, mtime and owner — there
//	                       is no tree to delegate to FolderHandler
//	__template           → one-chunk entry holding the Unraid template XML
//	                       (best-effort; absent when the container has none)
//	__dbdump__           → chunked logical database dump, written only when the
//	                       item enables database_dump (see container_db.go)
//	__dbdump_replay__    → zero-value marker entry: present when the dump should
//	                       be replayed into the live server on restore
//
// dockerTemplatesDir is where Unraid's Docker Manager keeps the per-container
// templates. A var, not a const, only so tests can point it at a temporary
// directory instead of a real /boot; production never reassigns it. Mirrors
// pluginsDir in plugin.go.
var dockerTemplatesDir = "/boot/config/plugins/dockerMan/templates-user"

// containerTemplateFile is the template's name inside a classic backup's
// source directory, and inside the temporary directory the chunked restore
// materialises for the shared restore path.
const containerTemplateFile = "template.xml"

const (
	containerInspectKey   = "__inspect"
	containerImageMetaKey = "__image_meta"
	// containerTemplateKey holds the Unraid template XML as a one-chunk
	// entry, the same shape as __image_meta. The classic path captures the
	// template as a sidecar file; without this key a dedup restore recreated
	// the container but left the Docker page's Edit form pointing at whatever
	// template happened to still be on the flash drive (issue #379).
	containerTemplateKey = "__template"
	containerVolPrefix   = "__vol__"
	// containerVolFilePrefix holds a single-file bind mount's chunks
	// directly, rather than pointing at a nested folder sub-manifest the
	// way __vol__ does. The prefix deliberately does not start with
	// "__vol__", so the restore and GC walks tell the two apart with a
	// plain HasPrefix check (issue #380).
	containerVolFilePrefix = "__volfile__"
	// volumeSkippedSize is the sentinel size stored on a __vol__<dest> entry
	// when shouldSkipVolume returned true at backup time. Restore uses this
	// to skip the entry without trying to dereference a missing chunk ID.
	volumeSkippedSize int64 = -1
)

// containerTemplatePath is where Unraid keeps a container's template.
func containerTemplatePath(containerName string) string {
	return filepath.Join(dockerTemplatesDir, "my-"+containerName+".xml")
}

// ContainerTemplatePath is the template file a restore of containerName
// writes. Read-only callers use it to preview a restore's host paths.
func ContainerTemplatePath(containerName string) string {
	return containerTemplatePath(containerName)
}

// BackupChunked is the dedup-repo equivalent of Backup. Scope is
// volumes-only: each BIND mount's source tree is delegated to
// FolderHandler.BackupChunked (so chunk-level dedup is shared with the
// folder backup type), and the container's inspect JSON + image metadata
// are stored as single-chunk entries on the top-level manifest.
//
// Image bytes are NOT preserved when a registry digest is known — docker layer
// streams are already compressed and dedup poorly, while volumes (Unraid
// appdata) are where real dedup value lives. RestoreChunked then pulls the
// digest. An image without one is stored, see containerImageKey.
//
// Like FolderHandler.BackupChunked, repo.Flush is NOT called here — the
// runner flushes once per backup run after all items complete.
func (h *ContainerHandler) BackupChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.ID, error) {
	if repo == nil {
		return dedup.ID{}, fmt.Errorf("container: dedup repo is nil")
	}
	began := time.Now()

	// Resolve container ID first, then inspect (mirrors classic Backup's
	// fallback: stored ID may be stale, so re-resolve by name).
	containerID, _ := item.Settings["id"].(string)
	if containerID == "" {
		containerID = item.Name
	}
	if progress != nil {
		progress(item.Name, 10, "inspecting container")
	}
	inspectResult, err := h.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		inspectResult, err = h.cli.ContainerInspect(ctx, item.Name, client.ContainerInspectOptions{})
		if err != nil {
			return dedup.ID{}, fmt.Errorf("inspecting container: %w", err)
		}
		// Reassign containerID from the fresh inspect so that
		// ContainerStop/ContainerStart below target the current container,
		// not a stale ID from a previous run. Mirrors the classic Backup
		// path (see containerID reassignment after fallback inspect).
		containerID = inspectResult.Container.ID
		log.Printf("[backup-chunked] container %q: resolved by name (ID changed from stored value to %s)", item.Name, ShortID(containerID))
	}
	inspect := inspectResult.Container
	warnNetworkDependency(inspect, item.Name)

	m := dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    item.Name,
		Files:   map[string]dedup.ManifestEntry{},
	}

	// 1. Inspect JSON — used by RestoreChunked to recreate the container.
	inspectBody, err := json.Marshal(savedInspect(inspect, item.Settings))
	if err != nil {
		return dedup.ID{}, fmt.Errorf("marshal inspect: %w", err)
	}
	inspectChunkID, err := repo.Put(inspectBody)
	if err != nil {
		return dedup.ID{}, fmt.Errorf("put inspect: %w", err)
	}
	m.Files[containerInspectKey] = dedup.ManifestEntry{
		Size:   int64(len(inspectBody)),
		Chunks: []dedup.ID{inspectChunkID},
	}

	// 2. Image metadata (best-effort). Used by restoreUnraidUpdateStatus
	//    to repopulate Unraid's docker update-status.json after the post-
	//    restore `docker pull` runs. Failures here are logged inside
	//    buildImageMeta; if RepoDigests come back empty we still write the
	//    entry so the restore path knows the meta was captured.
	if inspect.Config != nil && inspect.Config.Image != "" {
		// Inspect the image the container runs, not its tag: a pulled update
		// moves the tag before the container is recreated.
		imageRef := inspect.Config.Image
		if inspect.Image != "" {
			imageRef = inspect.Image
		}
		meta := buildImageMeta(ctx, h.cli, imageRef)
		meta.ImageTag = inspect.Config.Image
		if metaBody, mErr := json.MarshalIndent(meta, "", "  "); mErr == nil {
			metaChunkID, mPutErr := repo.Put(metaBody)
			if mPutErr != nil {
				return dedup.ID{}, fmt.Errorf("put image_meta: %w", mPutErr)
			}
			m.Files[containerImageMetaKey] = dedup.ManifestEntry{
				Size:   int64(len(metaBody)),
				Chunks: []dedup.ID{metaChunkID},
			}
		}
		if err := h.chunkLocalImage(ctx, item.Name, inspect, meta.RepoDigests, repo, parent, &m, progress); err != nil {
			return dedup.ID{}, err
		}
	}

	// 3. Bind mounts and named volumes — each delegated to
	//    FolderHandler.BackupChunked. Non-data mounts (tmpfs, npipe, etc.) are
	//    skipped to match the classic Backup path. Skipped mounts (per
	//    shouldSkipVolume) are recorded with Size: volumeSkippedSize so
	//    RestoreChunked can keep the diagnostic entry but not dereference
	//    a missing sub-manifest.
	fh := &FolderHandler{}
	// User exclusion patterns from the job item, applied identically to the
	// classic tar Backup path: whole excluded mounts are skipped
	// (shouldExcludeMount) and surviving mounts get their patterns mapped to
	// volume-relative paths (mapExclusionsToVolume) for the chunked walk.
	exclusions := containerExclusionsWithLabels(item.Settings, containerLabels(inspect))
	includedMounts := extractIncludedMounts(item.Settings)
	appdataOnly := extractAppdataOnly(item.Settings)
	appdataPath := extractAppdataPath(item.Settings)
	effectivePrefixes := effectiveAppdataPrefixes(appdataPath)
	// Same all-mounts-excluded guard the classic path applies (see the
	// countExcludedMounts call in Backup). The chunked path records each excluded
	// mount as skipped and would otherwise commit a manifest holding no volume
	// data at all — a restore point that cannot reconstruct the container, which
	// retention may later keep in place of a complete one. Checked before the
	// stop so a doomed run never takes the container down.
	if err := checkSomethingIsLeft(item.Name, inspect.Mounts, mountsToRead(inspect.Mounts, exclusions, includedMounts, appdataOnly, effectivePrefixes), exclusions); err != nil {
		return dedup.ID{}, err
	}
	changedSince, hasChangedSince := parseChangedSince(item.Settings)
	// Stop container for consistent backup (mirrors classic Backup path).
	// Differential runs: when no backupable volume changed since the parent
	// restore point, skip the stop/restart cycle entirely — the in-loop
	// per-volume pathChangedSince checks skip every volume anyway. The
	// chunked path saves no image.tar (restore pulls the image), so only
	// volume changes gate the stop.
	wasRunning := inspect.State.Running
	noStop := db.KeepRunning(item.Settings)

	needsStop := wasRunning && !noStop
	var volChanges map[string]bool
	// A container that copies data out while running (Database Dump) is
	// never skipped as unchanged: see liveCopyBeforeStop.
	if needsStop && hasChangedSince && !liveCopyBeforeStop(item.Settings) {
		// Accepted race: if a file changes between this pre-check and the
		// archiving loop, that volume is backed up live instead of stopped.
		//
		// Per-volume results are cached so the archiving loop reuses them.
		var anyChanged bool
		var err error
		// Derive the per-volume previous listing from the parent manifest's
		// volume sub-manifests (the same resolution the archiving loop uses
		// for carry-forward) so a NEW stale-mtime file flips the volume to
		// changed (issue #320) — matching the classic Backup path's
		// prev-aware stop check. Without it, a running container whose only
		// change is such a file is not stopped and is backed up live.
		prevBySource := chunkedPrevBySource(parent, inspect.Mounts, repo)
		// The chunked parent records no symlink resolution, so there is
		// nothing to compare against and the listing is used as-is.
		volChanges, anyChanged, err = anyVolumeChangedSince(ctx, inspect.Mounts, exclusions, includedMounts, appdataOnly, effectivePrefixes, volumeSince(item.Settings, changedSince), prevBySource, nil, nil)
		if err != nil {
			return dedup.ID{}, err
		}
		if !anyChanged {
			log.Printf("engine: chunked: container %s volumes unchanged since %s — skipping stop/restart",
				item.Name, changedSince.Format(time.RFC3339))
			needsStop = false
		}
	}

	// Logical database dump BEFORE the stop, for the same reason as the classic
	// path: the dump talks to the live server. Chunked into the repo rather
	// than compressed to a file, so successive dumps deduplicate against each
	// other instead of each one landing as an entirely new blob.
	// Fail-soft like the classic path: a dump that cannot be captured is
	// reported, but a repository write error fails the item.
	var execDumpReport *DatabaseDumpReport
	if databaseDumpEnabled(item.Settings) && inspect.Config != nil {
		rep, err := h.chunkedDatabaseDump(ctx, liveDumpRequest(containerID, item.Name, inspect, progress), repo, &m)
		if err != nil {
			return dedup.ID{}, err
		}
		if rep != nil {
			ReportDatabaseDump(ctx, nil, *rep)
			execDumpReport = rep
		}
	}

	// The Unraid template, as a one-chunk entry. Captured unconditionally
	// rather than only when it changed, unlike the classic differential: a
	// dedup manifest has to stand on its own for a single-point restore, and
	// the chunk store makes an unchanged template free to repeat (issue #379).
	if entry, tErr := chunkFileIntoRepo(repo, containerTemplatePath(item.Name)); tErr == nil {
		m.Files[containerTemplateKey] = entry
	} else if !os.IsNotExist(tErr) {
		// Best-effort, like the classic path: a container installed outside
		// Community Apps simply has no template.
		log.Printf("engine: chunked: could not capture the Unraid template for %s: %v", item.Name, tErr)
	}

	// needsStop is final here — see the matching comment on the classic path.
	volumeSources := func() []string {
		return snapshotSources(inspect.Mounts, exclusions, includedMounts, appdataOnly, effectivePrefixes)
	}
	if _, hasDump := m.Files[ContainerDBDumpKey]; hasDump && wasRunning && !needsStop && !sharedViewCovers(ctx, needsStop, volumeSources) {
		m.Files[ContainerDBReplayKey] = dedup.ManifestEntry{}
	}
	q, err := h.beginQuiesce(ctx, item, containerID, needsStop, volumeSources, progress)
	if err != nil {
		return dedup.ID{}, err
	}
	defer q.cleanup()
	q.reportReadStart(began, nil) // it reads every volume after the stop
	if progress != nil {
		progress(item.Name, 60, "backing up volumes")
		// One counter for every volume, under the container's name (#456).
		// The volumes' combined size is not known up front, so progress shows
		// live bytes and files without a percentage.
		ctx, _ = ensureItemProgress(ctx, item.Name, PhaseProcessing, nil)
	}

	// SQLite Online Backup (#791), staged where the runner points Database
	// Dumps. Each volume's snapshots are released once it is chunked; the
	// deferred release covers an early return.
	stageRoot, _ := ctx.Value(dumpStageDirKey{}).(string)
	sq := containerSQLite(item, stageRoot)
	var sqliteReleases []func()
	defer func() {
		for _, release := range sqliteReleases {
			release()
		}
	}()

	runErr := func() error {
		for _, mnt := range inspect.Mounts {
			if !backupableMount(string(mnt.Type)) {
				continue
			}
			if mnt.Source == "" || mnt.Destination == "" {
				continue
			}
			key := containerVolPrefix + mnt.Destination
			if !restorableVolume(string(mnt.Type), mnt.Name) {
				log.Printf("engine: chunked: skipping anonymous volume %q for %s (not restorable)", mnt.Destination, item.Name)
				m.Files[key] = dedup.ManifestEntry{Size: volumeSkippedSize}
				continue
			}
			if skip, reason, overridable := shouldSkipVolumeFiltered(mnt.Source, string(mnt.Type), appdataOnly, effectivePrefixes); skip {
				if overridable && isMountForceIncluded(includedMounts, mnt.Destination) {
					// Force-included by user: do not auto-skip unless an explicit exclusion applies.
				} else {
					log.Printf("engine: chunked: skipping volume %s for %s: %s", mnt.Source, item.Name, reason)
					m.Files[key] = dedup.ManifestEntry{Size: volumeSkippedSize}
					continue
				}
			}
			// Honour exclusion patterns at the volume level — for a `/` → `/rootfs`
			// bind mount (Glances, Telegraf, Netdata) this prevents walking the
			// entire host filesystem. Recorded as skipped so RestoreChunked keeps
			// the diagnostic entry without dereferencing a missing sub-manifest.
			if shouldExcludeMount(exclusions, mnt.Destination) {
				log.Printf("engine: chunked: skipping volume %s for %s: matches exclusion pattern", mnt.Source, item.Name)
				m.Files[key] = dedup.ManifestEntry{Size: volumeSkippedSize}
				continue
			}
			// For differential backups, skip volumes whose entire tree is
			// unchanged since the reference time. Mirrors the classic Backup
			// path. Reuses cached pre-check results when available. With a
			// parent manifest, the unchanged volume's sub-manifest reference is
			// carried forward so the resulting manifest stays complete for
			// single-point restore (issue #320).
			// Resolve the parent's matching sub-manifest up front so the
			// unchanged-volume short-circuit below can route through it
			// (per-file carry-forward with the stale-mtime fall-through)
			// instead of copying the parent entry verbatim — the latter
			// silently drops a NEW file whose mtime predates changed_since
			// (e.g. cp -a), the literal issue #320 data-loss class. The
			// len(pe.Chunks) > 0 guard also rejects a pre-PR parent entry
			// that recorded the volume as the -1 skip sentinel, which must
			// be re-chunked rather than carried forward.
			// Every filesystem operation below works from the resolved
			// path, matching the classic path and the effective listing
			// (issue #353). mnt.Source stays the manifest's key.
			resolvedSource := resolveMountSource(mnt.Source)
			// A source that only resolves into a protected tree (an appdata
			// symlink to /etc) gets the same skip as one written that way
			// (issue #742).
			if resolvesIntoProtectedTree(mnt, resolvedSource) {
				log.Printf("engine: chunked: skipping volume %s for %s: resolves to protected system path %s", mnt.Source, item.Name, resolvedSource)
				m.Files[key] = dedup.ManifestEntry{Size: volumeSkippedSize}
				continue
			}
			// Read from the Snapshot-and-Resume snapshot when one was taken;
			// mnt.Source stays the manifest key.
			readSource, rpErr := q.readPath(resolvedSource)
			if rpErr != nil {
				return rpErr
			}

			// Classify the inode, the same way the classic path does with
			// os.Lstat — the chunked path assumed every mount was a directory
			// and handed it to FolderHandler regardless (issue #380).
			srcInfo, statErr := os.Lstat(readSource)
			if statErr != nil {
				return fmt.Errorf("stat volume %s: %w", mnt.Source, statErr)
			}
			if srcInfo.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice|os.ModeIrregular) != 0 {
				// A bind to /var/run/docker.sock and friends is never useful
				// to back up, and walking it produces nothing. Recorded with
				// the skip sentinel so the entry survives for diagnostics.
				log.Printf("engine: chunked: skipping volume %s for %s: unsupported inode type (%s)",
					mnt.Source, item.Name, srcInfo.Mode().Type().String())
				m.Files[key] = dedup.ManifestEntry{Size: volumeSkippedSize}
				continue
			}
			if !srcInfo.IsDir() {
				// A single file bound on its own — a Tailscale hook file, a
				// lone config file. There is no tree to delegate, so its
				// chunks hang off the manifest directly, under a key the
				// restore can tell apart from a volume pointer. Chunked on
				// every run rather than carried forward: one file is cheap,
				// and the chunk store collapses an unchanged one to nothing.
				entry, fErr := chunkFileIntoRepo(repo, readSource)
				if fErr != nil {
					return fmt.Errorf("chunking volume file %s: %w", mnt.Source, fErr)
				}
				fileCounter := itemProgressFrom(ctx)
				fileCounter.addBytes(srcInfo.Size())
				fileCounter.addFile()
				entry.Mode = recordedMode(srcInfo)
				entry.ModTime = srcInfo.ModTime().UTC().Format(time.RFC3339)
				if uid, gid := fileOwner(srcInfo); uid >= 0 && gid >= 0 {
					entry.UID, entry.GID = &uid, &gid
				}
				m.Files[containerVolFilePrefix+mnt.Destination] = entry
				continue
			}

			var volParent *dedup.Manifest
			if hasChangedSince && parent != nil {
				if pe, ok := parent.Files[key]; ok && len(pe.Chunks) > 0 {
					if sub, gErr := repo.GetManifest(pe.Chunks[0]); gErr == nil {
						volParent = &sub
					}
				}
			}

			// Replace the volume's SQLite databases with verified snapshots
			// (#791). Only a run that carries files forward from the parent
			// skips databases that did not change.
			var volCS time.Time
			if hasChangedSince && volParent != nil {
				volCS = volumeSince(item.Settings, sqliteReference(item.Settings))(mnt.Source)
			}
			// buildChunkedManifest walks readSource with its links resolved,
			// so the snapshots are keyed the same way.
			sqliteRoot := readSource
			if real, rErr := filepath.EvalSymlinks(readSource); rErr == nil {
				sqliteRoot = real
			}
			volCtx, releaseSQLite := sq.prepareMount(ctx, item.Name, mnt, sqliteRoot, mapExclusionsToVolume(exclusions, mnt.Destination), volCS, parentInManifest(volParent), q.readsSnapshot())
			sqliteReleases = append(sqliteReleases, releaseSQLite)

			if hasChangedSince {
				changed, cached := volChanges[mnt.Source]
				if !cached {
					var err error
					changed, err = pathChangedSince(ctx, readSource, volumeSince(item.Settings, changedSince)(mnt.Source))
					if err != nil {
						return fmt.Errorf("checking volume %s changes: %w", mnt.Source, err)
					}
				}
				if !changed && volParent == nil {
					// The volume looks unchanged AND there is no parent
					// sub-manifest to carry forward from (a full backup with a
					// changed_since set, a parent whose manifest is missing
					// this volume, or a pre-PR parent that recorded it as the
					// -1 skip sentinel). Chunk FULLY so the manifest stays
					// complete. changed_since is deliberately NOT propagated
					// here — with no parent entry there is nothing to carry
					// forward from, and the per-file filter would otherwise
					// drop every file (issue #320).
					log.Printf("engine: chunked: volume %s for %s unchanged since reference — no parent entry to carry forward, chunking fully", mnt.Source, item.Name)
					volItem := BackupItem{
						Name: mnt.Destination,
						Type: "folder",
						Settings: map[string]any{
							"path":          resolvedSource,
							"exclude_paths": mapExclusionsToVolume(exclusions, mnt.Destination),
						},
					}
					volManifestID, vErr := fh.backupMountChunked(volCtx, volItem, readSource, repo, nil, progress)
					releaseSQLite()
					if vErr != nil {
						return fmt.Errorf("backup unchanged volume %s: %w", mnt.Destination, vErr)
					}
					m.Files[key] = volumePointerEntry(mnt.Source, volManifestID)
					continue
				}
				// A volume that is unchanged by mtime but still has a parent
				// sub-manifest falls through: it is re-chunked with volParent
				// below, which carries forward unchanged files AND chunks any
				// new stale-mtime file (issue #320).
			}
			volItem := BackupItem{
				Name: mnt.Destination,
				Type: "folder",
				Settings: map[string]any{
					"path":          resolvedSource,
					"exclude_paths": mapExclusionsToVolume(exclusions, mnt.Destination),
				},
			}
			if volParent != nil {
				volItem.Settings["changed_since"] = volumeSince(item.Settings, changedSince)(mnt.Source).Format(time.RFC3339Nano)
			}
			volManifestID, vErr := fh.backupMountChunked(volCtx, volItem, readSource, repo, volParent, progress)
			releaseSQLite()
			if vErr != nil {
				return fmt.Errorf("backup volume %s: %w", mnt.Destination, vErr)
			}
			m.Files[key] = volumePointerEntry(mnt.Source, volManifestID)
		}
		return nil
	}()
	if err := q.finish(runErr); err != nil {
		return dedup.ID{}, err
	}
	ReportSnapshotResume(ctx, nil, q.report)
	if err := finishChunkedSQLite(ctx, sq, execDumpReport, repo, &m); err != nil {
		return dedup.ID{}, err
	}

	manifestID, err := repo.PutManifest(item.Name, m)
	if err != nil {
		return dedup.ID{}, err
	}
	if progress != nil {
		progress(item.Name, 100, fmt.Sprintf("manifest written (%d volumes)", len(m.Files)-1))
	}
	return manifestID, nil
}

// RestoreChunked is the dedup-repo equivalent of Restore. It decodes the
// stored inspect blob, pulls the recorded image digest or loads the stored
// image (see BackupChunked's docstring),
// seeds Unraid's update-status cache from the captured image_meta blob,
// restores each volume tree via FolderHandler.RestoreChunked, and finally
// recreates + starts the container via the shared
// recreateAndStartContainer helper.
//
// The destPath argument is the custom restore destination (empty for
// in-place restore). When set, volumes are extracted under
// destPath/<volume-name> rather than their original bind sources, matching
// the bind-mount rewrite recreateAndStartContainer applies.
func (h *ContainerHandler) RestoreChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, manifestID dedup.ID, destPath string, progress ProgressFunc) error {
	if repo == nil {
		return fmt.Errorf("container: dedup repo is nil")
	}
	return h.RestorePreparedChunked(ctx, item, repo, manifestID, destPath, progress)
}

func (h *ContainerHandler) RestorePreparedChunked(ctx context.Context, item BackupItem, repo ContainerRestoreRepository, manifestID dedup.ID, destPath string, progress ProgressFunc) (retErr error) {
	if repo == nil {
		return fmt.Errorf("container: dedup repo is nil")
	}
	m, err := repo.GetManifest(manifestID)
	if err != nil {
		return err
	}

	if reviewed, ok := reviewedContainerFrom(ctx); ok {
		destination := destPath
		if destination == "" {
			destination, _ = item.Settings["restore_destination"].(string)
		}
		clean, _ := item.Settings[SettingCleanDestination].(bool)
		fresh, err := h.ReviewChunkedRestore(ctx, item, m, repo, destination, clean)
		if err != nil {
			return err
		}
		if !reviewed.review.matches(fresh) {
			return ErrContainerReviewChanged
		}
	}

	// 1. Inspect blob — required.
	inspectEntry, ok := m.Files[containerInspectKey]
	if !ok || len(inspectEntry.Chunks) == 0 {
		return fmt.Errorf("container restore: manifest missing %s entry", containerInspectKey)
	}
	inspectBody, err := repo.Get(inspectEntry.Chunks[0])
	if err != nil {
		return fmt.Errorf("get inspect chunk: %w", err)
	}
	// Decode into the same partial-struct shape used by classic Restore —
	// both paths share recreateAndStartContainer below.
	var inspect restoreInspect
	if err := json.Unmarshal(inspectBody, &inspect); err != nil {
		return fmt.Errorf("parse inspect: %w", err)
	}
	inspect.restored = newRestoredMounts()

	if err := enforceRestorePrivileges(ctx, item, inspect); err != nil {
		return err
	}
	destination := destPath
	if destination == "" {
		destination, _ = item.Settings["restore_destination"].(string)
	}
	restoreDest, err := normalizeContainerRestoreDestination(destination)
	if err != nil {
		return err
	}
	isolatedDrill := IsIsolatedDrill(ctx)
	if isolatedDrill && restoreDest == "" {
		return fmt.Errorf("isolated restore drill requires an explicit isolated destination")
	}
	if err := inspect.checkStructuredRestorePlan(ctx, item, restoreDest); err != nil {
		return err
	}

	// 2. Get the image (skipped during non-destructive isolated drills so
	//    Docker tags are never pinned or retargeted).
	if !isolatedDrill {
		var meta imageMeta
		if metaEntry, ok := m.Files[containerImageMetaKey]; ok && len(metaEntry.Chunks) > 0 {
			if metaBody, mErr := repo.Get(metaEntry.Chunks[0]); mErr == nil {
				_ = json.Unmarshal(metaBody, &meta)
			}
		}
		var rollbackTag func(error)
		if hasChunkedImage(m) {
			rollbackTag, err = h.loadChunkedImage(ctx, item, repo, m, inspect, progress)
			// A pull could move the tag to an image of the same name in a registry.
			inspect.digestOnly = true
			if _, reviewed := reviewedContainerFrom(ctx); reviewed && err == nil {
				if err = h.checkReviewedClassicImage(ctx, inspect); err != nil {
					rollbackTag(err)
				}
			}
		} else {
			inspect.pinnedImage, rollbackTag, err = h.pinAndSettleDigestImage(ctx, item, inspect.Config.Image, meta.RepoDigests, progress, "chunked restore")
		}
		if err != nil {
			return err
		}
		defer func() { rollbackTag(retErr) }()
	} else {
		ApprovalsSettled(ctx)
	}

	if restoreDest == "" {
		if err := authorizeVolumeSources(chunkedVolumeSources(m, inspect, extractRestoreFilePaths(item.Settings)), h.liveMountSources(ctx, item.Name)); err != nil {
			return err
		}
	}

	if err := checkReviewedContainerPaths(ctx, inspect, restoreDest); err != nil {
		return err
	}
	if !isolatedDrill {
		if err := h.stopReviewedContainer(ctx); err != nil {
			return err
		}
	}

	// 4. Restore volumes. Each __vol__<dest> entry's single chunk ID is a
	//    sub-manifest ID — restoreChunkedVolumes routes each to the correct
	//    target (original source or custom dest).
	if progress != nil {
		progress(item.Name, 40, "restoring volumes")
	}
	cleanVolumes, _ := item.Settings[SettingCleanDestination].(bool)
	if err := restoreChunkedVolumes(ctx, m, repo, inspect, restoreDest, extractRestoreFilePaths(item.Settings), cleanVolumes, progress); err != nil {
		return err
	}

	if isolatedDrill && RestoreSelection(ctx) != nil {
		// A Restore Drill's selective extraction: the drill fetches the dump
		// on its own (#794), so nothing else is materialised.
		if progress != nil {
			progress(item.Name, 100, "isolated drill restore complete")
		}
		return nil
	}
	if !isolatedDrill {
		if err := enforceBindsAfterLinks(ctx, item, inspect); err != nil {
			return err
		}
	}
	if isolatedDrill {
		sidecarDir, cleanupSidecars, err := writeChunkedRestoreSidecars(RestoreScratch(ctx), repo, m)
		if err != nil {
			return fmt.Errorf("extracting database dump for isolated drill: %w", err)
		}
		if cleanupSidecars != nil {
			defer cleanupSidecars()
		}
		if sidecarDir != "" {
			if dumpPath := findDatabaseDump(sidecarDir); dumpPath != "" {
				saved, err := preserveDatabaseDump(ctx, dumpPath, restoreDest, inspect)
				if err != nil {
					return fmt.Errorf("preserving database dump for isolated drill: %w", err)
				}
				if saved != "" && progress != nil {
					progress(item.Name, 97, "database dump saved to "+saved)
				}
			}
		}
		if progress != nil {
			progress(item.Name, 100, "isolated drill restore complete")
		}
		return nil
	}

	// 5. Recreate + start container (shared helper with classic restore).
	//    The chunked format keeps its sidecars in the manifest rather than as
	//    files, so they are materialised into a directory shaped like a
	//    classic backup's — the logical database dump, so a dedup restore does
	//    not silently ignore a dump the backup went to the trouble of taking,
	//    and the Unraid template, so the Docker page's Edit form matches the
	//    container that was just recreated (issue #379).
	sidecarDir, cleanupSidecars, err := writeChunkedRestoreSidecars(RestoreScratch(ctx), repo, m)
	if err != nil {
		return err
	}
	if cleanupSidecars != nil {
		defer cleanupSidecars()
	}

	containerID, err := h.recreateAndStartContainerID(ctx, item, inspect, restoreDest, sidecarDir, progress)
	if err != nil {
		return err
	}
	// 6. Record in Unraid's update-status cache the digest of the image the
	//    container now runs, once the restore has succeeded. The ID from
	//    ContainerCreate, not the name, so a container recreated under the
	//    same name meanwhile cannot stand in for it.
	seedRestoredImageStatus(ctx, h.cli, inspect.Config.Image, containerID)
	if progress != nil {
		progress(item.Name, 100, "container restored")
	}
	return nil
}

// restoreChunkedVolumes restores each __vol__<dest> sub-manifest entry in m
// to its target directory: the original bind/volume source when restoreDest
// is empty, or restoreDest/<volume-name> when a custom destination is set
// (mirroring classic Restore and recreateAndStartContainer's bind rewrite).
// The function needs no Docker client — it delegates file extraction to
// FolderHandler.RestoreChunked — making it testable without a Docker mock.
//
// Mounts can nest, so the links of every volume are created only after the
// data of all volumes and file mounts is written: a link restored in one
// volume can then never redirect another one's data.
func restoreChunkedVolumes(ctx context.Context, m dedup.Manifest, repo ContainerRestoreRepository, inspect restoreInspect, restoreDest string, selection []string, clean bool, progress ProgressFunc) error {
	var restored restoredChunkedVolumes
	err := restoreChunkedVolumeContents(ctx, m, repo, inspect, restoreDest, selection, clean, progress, &restored)
	// Also after a failure, so the volumes that did come back are complete.
	return errors.Join(err, restored.finish(ctx))
}

// restoreChunkedVolumeContents writes the data of every volume and file mount
// and notes in restored what is left to finish.
func restoreChunkedVolumeContents(ctx context.Context, m dedup.Manifest, repo ContainerRestoreRepository, inspect restoreInspect, restoreDest string, selection []string, clean bool, progress ProgressFunc, restored *restoredChunkedVolumes) error {
	// One counter for every volume, under the container's name (#456).
	ctx, _ = ensureItemProgress(ctx, m.Item, PhaseProcessing, nil)
	if err := checkVolumeTargetCollisions(restoreDest, inspect.mountInfos()); err != nil {
		return err
	}
	ctx = withMountTargets(ctx, restoreDest, inspect.mountInfos())
	fh := &FolderHandler{}
	mountByDest := map[string]mountInfo{}
	for _, mnt := range inspect.Mounts {
		if backupableMount(mnt.Type) && mnt.Destination != "" {
			mountByDest[mnt.Destination] = mountInfo{
				Type:        mnt.Type,
				Name:        mnt.Name,
				Source:      mnt.Source,
				Destination: mnt.Destination,
			}
		}
	}
	// Mounts nest, so routing a selected path to the right volume needs every
	// restorable destination in the manifest, not just the one in hand.
	allDests := make([]string, 0, len(m.Files))
	for k, v := range m.Files {
		if dest, ok := ContainerVolumeDest(k); ok && !IsSkippedVolumeEntry(v) {
			allDests = append(allDests, dest)
		}
		// Single-file mounts are destinations too, and they nest: a container
		// that mounts both /config and /config/app.conf must route a pick of
		// app.conf to the file mount, not extract it from the /config volume
		// whose archive never held it (issue #380).
		if dest, ok := ContainerVolumeFileDest(k); ok {
			allDests = append(allDests, dest)
		}
	}
	picked := NewVolumeSelection(selection, allDests)
	for k, v := range m.Files {
		if !strings.HasPrefix(k, containerVolPrefix) {
			continue
		}
		if v.Size == volumeSkippedSize {
			log.Printf("engine: chunked restore: %s was skipped at backup time, nothing to restore", k)
			continue
		}
		if len(v.Chunks) == 0 {
			log.Printf("engine: chunked restore: %s has no chunks, skipping", k)
			continue
		}
		dest := strings.TrimPrefix(k, containerVolPrefix)
		// Honour the restore file picker: its selection is in container-internal
		// absolute paths, which map onto this volume's own relative paths
		// (issue #275). A volume the selection never names is skipped outright
		// rather than extracted whole.
		volIncludes, volWanted := picked.In(dest)
		if !volWanted {
			log.Printf("engine: chunked restore: skipping volume %s — the selected files are all outside it", dest)
			continue
		}
		mnt, ok := mountByDest[dest]
		if !ok || mnt.Source == "" {
			log.Printf("engine: chunked restore: no matching bind mount for %s in inspect — skipping", dest)
			continue
		}
		src, err := volumeRestoreTarget(restoreDest, mnt.Type, mnt.Name, mnt.Source)
		if err != nil {
			return fmt.Errorf("restore volume %s: %w", dest, err)
		}
		if !restorePathSafe(src) || strings.Contains(src, "../") || strings.Contains(src, "..\\") {
			return fmt.Errorf("suspicious volume path %q", src)
		}
		normalizedSrc, err := normalizeRestorePath(src)
		if err != nil {
			return fmt.Errorf("restore volume %s: %w", dest, err)
		}
		if err := checkReviewedVolumeTarget(ctx, dest, normalizedSrc); err != nil {
			return err
		}
		src = normalizedSrc
		if err := mkdirRestored(src, 0o750); err != nil {
			return fmt.Errorf("mkdir volume %s: %w", src, err)
		}
		proxy := BackupItem{Name: dest, Type: "folder", Settings: map[string]any{}}
		if len(volIncludes) > 0 {
			// FolderHandler.RestoreChunked already filters its manifest by this
			// setting, so the volume-relative paths go straight through.
			proxy.Settings["restore_file_paths"] = volIncludes
		}
		// RestoreChunked owns the clearing, and declines it for a partial
		// restore (issue #321).
		proxy.Settings[SettingCleanDestination] = clean
		tree, err := fh.restoreChunkedTreeContent(ctx, proxy, repo, v.Chunks[0], src, progress)
		if err != nil {
			return fmt.Errorf("restore volume %s: %w", dest, err)
		}
		restored.volumes = append(restored.volumes, restoredChunkedVolume{dest: dest, target: src, root: v, tree: tree})
		restored.targets = append(restored.targets, src)
		if len(volIncludes) == 0 {
			inspect.restored.add(dest)
		}
	}

	// Single-file bind mounts, whose chunks hang off the manifest directly
	// (issue #380). They are written here rather than through FolderHandler,
	// which restores trees into a directory and has no notion of a file
	// destination.
	for k, v := range m.Files {
		dest, isVolFile := ContainerVolumeFileDest(k)
		if !isVolFile {
			continue
		}
		if (v.Size > 0 && len(v.Chunks) == 0) || v.Size == volumeSkippedSize {
			log.Printf("engine: chunked restore: %s has no chunks (size %d), skipping", k, v.Size)
			continue
		}
		// The picker names the mount by its container-internal path, so a
		// selection that does not include this file skips it — the same rule
		// the volume loop applies (issue #275). It goes through the shared
		// helper rather than a membership test so that picking a parent
		// directory brings the file mounts nested under it along, which is
		// what the tree in the picker implies.
		if _, wanted := picked.In(dest); !wanted {
			log.Printf("engine: chunked restore: skipping file mount %s — it is not in the selection", dest)
			continue
		}
		mnt, ok := mountByDest[dest]
		if !ok || mnt.Source == "" {
			log.Printf("engine: chunked restore: no matching bind mount for file %s in inspect — skipping", dest)
			continue
		}
		target, err := volumeRestoreTarget(restoreDest, mnt.Type, mnt.Name, mnt.Source)
		if err != nil {
			return fmt.Errorf("restore volume file %s: %w", dest, err)
		}
		if _, reviewed := reviewedContainerFrom(ctx); reviewed {
			resolved, err := normalizeRestorePath(target)
			if err != nil {
				return err
			}
			if err := checkReviewedVolumeTarget(ctx, dest, resolved); err != nil {
				return err
			}
		}
		if err := restoreChunkedVolumeFile(ctx, repo, v, target); err != nil {
			return fmt.Errorf("restore volume file %s: %w", dest, err)
		}
		if resolved, err := normalizeRestorePath(target); err == nil {
			restored.targets = append(restored.targets, resolved)
		}
		inspect.restored.add(dest)
		fileCounter := itemProgressFrom(ctx)
		fileCounter.addBytes(v.Size)
		fileCounter.addFile()
		if progress != nil {
			progress(dest, -1, "restored file mount")
		}
	}
	return nil
}

// restoreChunkedVolumeFile writes one single-file bind mount's chunks to
// target, restoring the mode, mtime and owner the backup recorded.
//
// The parent directory is created first: a file mount's host path need not
// exist yet on a restore to a fresh system, and Docker would otherwise
// materialise a directory in its place when the container starts.
//
// The chunks usually come from a staged local cache, so cancelling storage
// does not interrupt the loop: ctx is checked before every chunk read and
// every write so an accepted stop ends a large file mount mid-file.
func restoreChunkedVolumeFile(ctx context.Context, repo ContainerRestoreRepository, entry dedup.ManifestEntry, target string) error {
	parentDir := filepath.Dir(target)
	if !restorePathSafe(parentDir) || strings.Contains(parentDir, "../") || strings.Contains(parentDir, "..\\") {
		return fmt.Errorf("suspicious file mount parent directory %q", parentDir)
	}
	normalized, err := normalizeRestorePath(parentDir)
	if err != nil {
		return err
	}
	if err := mkdirRestored(normalized, 0o750); err != nil {
		return fmt.Errorf("mkdir %s: %w", normalized, err)
	}
	component, err := safepath.NormalizeComponent(filepath.Base(target))
	if err != nil {
		return fmt.Errorf("invalid file mount name %q: %w", target, err)
	}
	path, err := safepath.JoinUnderBase(normalized, component, false)
	if err != nil {
		return fmt.Errorf("invalid file mount path %q: %w", target, err)
	}
	cleanNorm := filepath.Clean(normalized)
	normPrefix := cleanNorm + string(filepath.Separator)
	if (path != cleanNorm && !strings.HasPrefix(path, normPrefix)) || strings.Contains(path, "../") || !restorePathSafe(path) {
		return fmt.Errorf("refusing to restore file mount to suspicious path %q", path)
	}

	mode := os.FileMode(entry.Mode)
	if mode == 0 {
		mode = 0o644
	}
	// normalizeRestorePath validated the PARENT. The final component may still
	// be a symlink pointing anywhere on the host, so the open walks descriptors
	// and refuses to follow one (CWE-22/CWE-59).
	out, err := openRestoreDestination(path, path, mode)
	if err != nil {
		return err
	}
	sqliteGuard := newSQLiteRestoreGuard()
	hw := sqliteGuard.writer(out)
	for _, id := range entry.Chunks {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		chunk, gErr := repo.Get(id)
		if gErr != nil {
			_ = out.Close()
			return fmt.Errorf("reading chunk: %w", gErr)
		}
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		if _, wErr := hw.Write(chunk); wErr != nil {
			_ = out.Close()
			return wErr
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	// A database bind-mounted as a single file never brings its sidecars;
	// any beside the host file are stale (#791).
	sqliteGuard.note(filepath.Base(path), hw)
	if err := sqliteGuard.clear(filepath.Dir(path)); err != nil {
		return err
	}
	// O_CREATE only applies the mode when it creates the file, so a restore
	// over an existing one needs it set explicitly.
	applyMode(path, mode)
	uid, gid := entry.Owner()
	applyOwner(path, uid, gid)
	applyModTime(path, entry.ModTime)
	return nil
}

// writeChunkedRestoreSidecars materialises the manifest entries that the
// classic format carries as files — the logical database dump and the Unraid
// template — into one temporary directory shaped like a classic backup's
// source directory, so the shared restore path finds them with no
// special-casing. Returns an empty path when the manifest carries neither.
func writeChunkedRestoreSidecars(parent string, repo ContainerRestoreRepository, m dedup.Manifest) (string, func(), error) {
	dumpEntry, hasDump := m.Files[ContainerDBDumpKey]
	hasDump = hasDump && len(dumpEntry.Chunks) > 0
	templateEntry, hasTemplate := m.Files[containerTemplateKey]
	hasTemplate = hasTemplate && len(templateEntry.Chunks) > 0
	if !hasDump && !hasTemplate {
		return "", nil, nil
	}

	// parent is the restore's scratch directory (WithRestoreScratch); ""
	// means the system temp directory.
	dir, err := os.MkdirTemp(parent, "vault-chunked-restore-*")
	if err != nil {
		return "", nil, fmt.Errorf("creating restore sidecar directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	if hasDump {
		// Carry the replay marker across into the classic-shaped directory so
		// the shared restore path applies the same rule on both.
		if _, replay := m.Files[ContainerDBReplayKey]; replay {
			if err := writeDatabaseReplayMarker(dir); err != nil {
				cleanup()
				return "", nil, fmt.Errorf("writing database replay marker: %w", err)
			}
		}
		// Stored uncompressed by the chunked backup, so it is written back
		// under the bare name; findDatabaseDump accepts either form. The
		// name follows the engine recorded in the metadata (#792); a
		// manifest without metadata predates the binary engines.
		artifact := DatabaseDumpFile
		if meta, ok, err := DatabaseDumpMetaFromManifest(repo, m); err == nil && ok {
			artifact = DatabaseDumpArtifact(meta.Kind)
		}
		if err := writeChunkedEntryToFile(repo, dumpEntry, filepath.Join(dir, artifact)); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("writing database dump: %w", err)
		}
		// The companion metadata travels with the dump, so a chunked restore
		// directory reads exactly like a classic one (#790). Absent on
		// manifests written before the metadata existed.
		if metaEntry, ok := m.Files[ContainerDBDumpMetaKey]; ok && len(metaEntry.Chunks) > 0 {
			if err := writeChunkedEntryToFile(repo, metaEntry, filepath.Join(dir, DatabaseDumpMetaFile)); err != nil {
				cleanup()
				return "", nil, fmt.Errorf("writing database dump metadata: %w", err)
			}
		}
	}

	if hasTemplate {
		if err := writeChunkedEntryToFile(repo, templateEntry, filepath.Join(dir, containerTemplateFile)); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("writing template xml: %w", err)
		}
	}

	return dir, cleanup, nil
}

// writeChunkedEntryToFile reassembles one manifest entry's chunks into path.
func writeChunkedEntryToFile(repo ContainerRestoreRepository, entry dedup.ManifestEntry, path string) error {
	f, err := os.Create(path) // #nosec G304 — path is inside a vault-created temp directory
	if err != nil {
		return err
	}
	for _, id := range entry.Chunks {
		chunk, err := repo.Get(id)
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("reading chunk: %w", err)
		}
		if _, err := f.Write(chunk); err != nil {
			_ = f.Close()
			return err
		}
	}
	return f.Close()
}

// contextCopy copies from src to dst, checking for context cancellation
// periodically (every 32 KiB). This prevents a single large file from
// blocking cancellation indefinitely. The buffer comes from a pool because
// folder and volume archives call this once per file (issue #500).
func contextCopy(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	bp := bufpool.Copy32K.Get()
	defer bufpool.Copy32K.Put(bp)
	buf := *bp
	var written int64
	counter := itemProgressFrom(ctx) // archive/extract progress, if counting (#456)
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, readErr := src.Read(buf)
		if nr > 0 {
			nw, writeErr := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
				counter.addBytes(int64(nw))
			}
			if writeErr != nil {
				return written, writeErr
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return written, nil
			}
			return written, readErr
		}
	}
}

// tarFile creates a tar archive (optionally compressed via compression) at
// destPath containing a single file from srcPath. Used for file-based bind
// mounts (e.g. Tailscale container hook).
func tarFile(ctx context.Context, srcPath, destPath, compression string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}

	info, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("stat source file: %w", err)
	}

	outFile, err := os.Create(destPath) // #nosec G304 — destPath is destDir + fixed filename, caller-controlled
	if err != nil {
		return fmt.Errorf("creating archive file: %w", err)
	}
	// The three closes below are data-critical: they flush the tar footer,
	// the compression trailer, and the final bytes to disk. A failure in any
	// of them (ENOSPC, short-written final entry) means a truncated archive,
	// which MUST fail the backup instead of being reported as success (#166).
	// LIFO defer order closes tar → compressor → file.
	defer func() {
		if cerr := outFile.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing archive file: %w", cerr)
		}
	}()

	cw, closeCompress, err := compressedWriter(outFile, compression)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeCompress(); cerr != nil && err == nil {
			err = fmt.Errorf("finalising compression: %w", cerr)
		}
	}()

	tw := tar.NewWriter(cw)
	defer func() {
		if cerr := tw.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing tar writer: %w", cerr)
		}
	}()

	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("creating tar header: %w", err)
	}
	header.Name = filepath.Base(srcPath)

	if err := tw.WriteHeader(header); err != nil {
		return fmt.Errorf("writing tar header: %w", err)
	}

	f, err := os.Open(srcPath) // #nosec G304 — srcPath is bind-mount path from Docker inspect
	if err != nil {
		return fmt.Errorf("opening source file: %w", err)
	}
	defer f.Close()

	if _, err := contextCopy(ctx, tw, io.LimitReader(f, header.Size)); err != nil {
		return fmt.Errorf("writing file to tar: %w", err)
	}

	itemProgressFrom(ctx).addFile()
	return nil
}

// untarFile extracts the first regular file from a tar archive and writes it
// to destPath. The archive may be plain, gzip-compressed, or zstd-compressed —
// the compression layer is auto-detected from the leading magic bytes. Used
// for restoring file-based bind mounts.
func untarFile(ctx context.Context, srcPath, destPath string) error {
	cleanDest := filepath.Clean(destPath)
	if !restorePathSafe(cleanDest) || strings.Contains(cleanDest, "../") || strings.Contains(cleanDest, "..\\") {
		return fmt.Errorf("refusing to restore file to suspicious path %q", destPath)
	}

	inFile, err := os.Open(srcPath) // #nosec G304 — srcPath is sourceDir + fixed volume archive name
	if err != nil {
		return fmt.Errorf("opening archive: %w", err)
	}
	defer inFile.Close()

	dr, closeDecompress, err := detectingReader(inFile)
	if err != nil {
		return err
	}
	defer func() { _ = closeDecompress() }()

	tr := NewTarReader(dr)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		header, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("no regular file found in archive")
		}
		if err != nil {
			return fmt.Errorf("reading tar entry of %s: %w", filepath.Base(srcPath), err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size < 0 {
			return fmt.Errorf("invalid file size %d for %s", header.Size, header.Name)
		}
		if header.Size > maxExtractSize {
			return fmt.Errorf("file %s exceeds max extract size (%d > %d)", header.Name, header.Size, maxExtractSize)
		}

		f, err := openRestoreDestination(destPath, destPath, safeFileMode(header.Mode))
		if err != nil {
			return err
		}
		n, err := contextCopy(ctx, f, io.LimitReader(tr, header.Size))
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("writing file %s: %w", destPath, err)
		}
		if n != header.Size {
			_ = f.Close()
			return fmt.Errorf("writing file %s: expected %d bytes, wrote %d", destPath, header.Size, n)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("closing file %s: %w", destPath, err)
		}
		// Only the file is wanted, whatever comes after it.
		if _, err := tr.Next(); errors.Is(err, ErrArchiveCutOff) {
			return fmt.Errorf("reading tar entry of %s: %w", filepath.Base(srcPath), err)
		}
		// A file bind mount restored over an existing file keeps that file's
		// mode and owner unless they are set explicitly — and a container
		// whose hook script comes back root-owned cannot run it.
		applyMode(destPath, safeFileMode(header.Mode))
		applyOwner(destPath, header.Uid, header.Gid)
		applyModTimeFromTime(destPath, header.ModTime)
		itemProgressFrom(ctx).addFile()
		return nil
	}
}

// maxStagedFileSize bounds the in-memory staging buffer used to prove a regular
// file is fully readable before its tar header is committed. Files at or below
// it — the overwhelming majority of a flash or appdata tree — are read once
// into memory, so an unreadable one is skipped cleanly and never enters the
// archive at all (issue #393). Larger files stream straight into the tar
// writer: buffering those would cost a second full copy of the tree, which is
// too high a price to pay on every healthy backup.
const maxStagedFileSize = 32 << 20 // 32 MiB

// zeroBlock is the source for zeroPad. It is never written, so every caller
// can share it.
var zeroBlock [32 << 10]byte

// zeroPad writes n zero bytes to w. It completes a tar entry whose source went
// unreadable after the header was already committed: tar demands exactly
// header.Size content bytes, so without the padding every entry after it is
// unreadable too.
func zeroPad(w io.Writer, n int64) error {
	buf := zeroBlock[:]
	for n > 0 {
		chunk := min(n, int64(len(buf)))
		written, err := w.Write(buf[:chunk])
		n -= int64(written)
		if err != nil {
			return err
		}
	}
	return nil
}

// writeRegularFileToTar writes one regular file's header and content, and
// reports whether the file failed to make it into the archive intact.
//
// A read error partway through a file used to abort the entire backup, so a
// single bad block on the flash drive made every flash backup fail until the
// offending file was deleted (issue #393). Such a file is now skipped and
// reported instead of taking the whole run down with it.
//
// header.Size is authoritative for the tar stream, which is what dictates the
// ordering here. Below the threshold the content is read first and the header
// then written with the byte count actually obtained, so a file that goes
// unreadable leaves no trace in the archive — and one that shrank mid-walk is
// archived at its true size rather than tripping the #166 short-write check.
// Above the threshold the header must be committed before the read, so the
// only possible repair for a mid-read failure is to zero-fill the remainder:
// the entry stays in the archive with a tail of zeros and is reported as
// skipped, so nobody mistakes it for an intact copy.
//
// Context cancellation is never a skip — it is returned as an error so the run
// still aborts.
func writeRegularFileToTar(ctx context.Context, root *os.Root, tw *tar.Writer, rel string, header *tar.Header) (bool, error) {
	f, err := root.Open(rel)
	if err != nil {
		log.Printf("engine: skipping unopenable file %s: %v", rel, err)
		return true, nil
	}
	defer f.Close()
	return writeTarEntry(ctx, tw, rel, header, f)
}

// writeTarEntry is writeRegularFileToTar's core, split out from the file
// opening so a read failure can be exercised directly — the filesystem offers
// no portable way to make a read return EIO on demand.
func writeTarEntry(ctx context.Context, tw *tar.Writer, rel string, header *tar.Header, src io.Reader) (bool, error) {
	if header.Size <= maxStagedFileSize {
		staged := &bytes.Buffer{}
		if header.Size > 0 {
			staged.Grow(int(header.Size)) // bounded by maxStagedFileSize
		}
		// LimitReader guards against the file growing between stat and copy.
		n, copyErr := contextCopy(ctx, staged, io.LimitReader(src, header.Size))
		if copyErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			log.Printf("engine: skipping unreadable file %s: %v", rel, copyErr)
			return true, nil
		}
		header.Size = n
		if err := tw.WriteHeader(header); err != nil {
			return false, fmt.Errorf("writing tar header for %s: %w", rel, err)
		}
		if _, err := tw.Write(staged.Bytes()); err != nil {
			return false, fmt.Errorf("writing file %s to tar: %w", rel, err)
		}
		return false, nil
	}

	if err := tw.WriteHeader(header); err != nil {
		return false, fmt.Errorf("writing tar header for %s: %w", rel, err)
	}
	n, copyErr := contextCopy(ctx, tw, io.LimitReader(src, header.Size))
	if copyErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
	} else if n == header.Size {
		return false, nil
	}

	// Two ways to get here, and both leave the committed header promising
	// bytes that were never written: the read failed part-way, or the file
	// shrank between the stat and this copy (a rotated log, a compacted
	// database) so the copy ended early with no error at all. Either way the
	// entry has to be padded to the promised length, or tw.Close fails with
	// "missed writing N bytes" and takes the whole backup down (issue #166).
	// Short of rewriting the header — impossible once it is on the wire —
	// zero-filling is the only repair, so the file is reported as skipped.
	if padErr := zeroPad(tw, header.Size-n); padErr != nil {
		return false, fmt.Errorf("writing file %s to tar: %w", rel, padErr)
	}
	if copyErr != nil {
		log.Printf("engine: file %s became unreadable after %d of %d bytes — the remainder is zero-filled and the file is reported as skipped: %v", rel, n, header.Size, copyErr)
	} else {
		log.Printf("engine: file %s shrank from %d to %d bytes while it was being archived — the remainder is zero-filled and the file is reported as skipped", rel, header.Size, n)
	}
	return true, nil
}

// tarDirectory creates a tar archive of srcDir at destPath, discarding the
// list of files it had to skip. Callers that report skipped files to the
// operator use tarDirectoryReporting instead.
func tarDirectory(ctx context.Context, srcDir, destPath string, exclusions []string, compression string) error {
	_, err := tarDirectoryReporting(ctx, srcDir, destPath, exclusions, compression)
	return err
}

// tarDirectoryReporting creates a tar archive of srcDir at destPath. The
// compression argument selects the archive compression layer ("none", "gzip",
// or "zstd"). It returns the source-relative paths of the files that could not
// be archived intact (issue #393); the archive itself is still valid and the
// error is nil, so the caller decides how to surface them.
func tarDirectoryReporting(ctx context.Context, srcDir, destPath string, exclusions []string, compression string) (skipped []string, err error) {
	root, err := os.OpenRoot(srcDir)
	if err != nil {
		return nil, fmt.Errorf("opening source root: %w", err)
	}
	defer root.Close()

	outFile, err := os.Create(destPath) // #nosec G304 — destPath is destDir + fixed archive name, caller-controlled
	if err != nil {
		return nil, fmt.Errorf("creating archive file: %w", err)
	}
	// Data-critical closes: tar footer, compression trailer, final flush to
	// disk. Any failure means a truncated archive and MUST fail the backup
	// (#166) — tar.Writer.Close also surfaces "missed writing N bytes" when
	// the last file shrank between stat and copy. LIFO order: tar → compressor
	// → file.
	defer func() {
		if cerr := outFile.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing archive file: %w", cerr)
		}
	}()

	cw, closeCompress, err := compressedWriter(outFile, compression)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := closeCompress(); cerr != nil && err == nil {
			err = fmt.Errorf("finalising compression: %w", cerr)
		}
	}()

	tw := tar.NewWriter(cw)
	defer func() {
		if cerr := tw.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing tar writer: %w", cerr)
		}
	}()

	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		if err != nil {
			// Skip broken symlinks and inaccessible files instead of
			// aborting the entire backup.
			log.Printf("engine: skipping inaccessible path %s: %v", path, err)
			return nil
		}

		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		// Check exclusions before processing the entry. The sidecars of a
		// database archived as a SQLite snapshot are left out too (#791).
		if shouldExcludePath(rel, exclusions) || sqliteVolumeSetFrom(ctx).omitted(path) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Handle symlinks: read the link target and store as symlink entry.
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				log.Printf("engine: skipping unreadable symlink %s: %v", rel, err)
				return nil
			}
			// Uid/Gid are set explicitly: this header used to leave them at
			// zero, which makes restore Lchown every link to root:root.
			// (tar.FileInfoHeader would fill them in too, but only fails on a
			// nil FileInfo, leaving an unreachable error branch behind.)
			header := &tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     rel,
				Linkname: link,
				Mode:     int64(info.Mode().Perm()),
				ModTime:  info.ModTime(),
			}
			if uid, gid := fileOwner(info); uid >= 0 && gid >= 0 {
				header.Uid, header.Gid = uid, gid
			}
			return tw.WriteHeader(header)
		}

		// Skip special file types that tar cannot archive (sockets, devices, pipes).
		if info.Mode()&(os.ModeSocket|os.ModeCharDevice|os.ModeDevice|os.ModeNamedPipe) != 0 {
			log.Printf("engine: skipping special file %s (mode %s)", rel, info.Mode().String())
			itemProgressFrom(ctx).addSpecial(rel)
			return nil
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return fmt.Errorf("creating tar header for %s: %w", rel, err)
		}
		header.Name = rel

		if info.IsDir() {
			return tw.WriteHeader(header)
		}

		// Re-stat to get current size (file may have grown since Walk).
		currentInfo, err := os.Stat(path)
		if err != nil {
			log.Printf("engine: skipping vanished file %s: %v", rel, err)
			return nil
		}
		header.Size = currentInfo.Size()
		warnIfSparse(rel, currentInfo)

		fileSkipped, writeErr := writeArchivedFile(ctx, root, tw, path, rel, header)
		if writeErr != nil {
			return writeErr
		}
		if fileSkipped {
			skipped = append(skipped, rel)
		}
		itemProgressFrom(ctx).addFile()
		return nil
	})
	return skipped, err
}

// tarDirectoryFilteredReporting creates a tar archive of srcDir at destPath
// including only files whose modification time is after changedSince (directory
// entries are always included to preserve structure), plus a prevPaths set of
// item-relative paths recorded in the previous backup's effective listing. A
// regular file whose mtime predates changedSince is normally skipped as
// unchanged; when prevPaths is non-nil, a file ABSENT from the set (a NEW file
// copied in with a stale timestamp) is archived instead of dropped (issue #320).
// A nil prevPaths preserves the mtime-only behaviour.
func tarDirectoryFilteredReporting(ctx context.Context, srcDir, destPath string, changedSince time.Time, exclusions []string, compression string, prevPaths map[string]struct{}) (skipped []string, err error) {
	root, err := os.OpenRoot(srcDir)
	if err != nil {
		return nil, fmt.Errorf("opening source root: %w", err)
	}
	defer root.Close()

	outFile, err := os.Create(destPath) // #nosec G304 — destPath is destDir + fixed archive name, caller-controlled
	if err != nil {
		return nil, fmt.Errorf("creating archive file: %w", err)
	}
	// Data-critical closes — see tarDirectory (#166). LIFO order: tar →
	// compressor → file.
	defer func() {
		if cerr := outFile.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing archive file: %w", cerr)
		}
	}()

	cw, closeCompress, err := compressedWriter(outFile, compression)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := closeCompress(); cerr != nil && err == nil {
			err = fmt.Errorf("finalising compression: %w", cerr)
		}
	}()

	tw := tar.NewWriter(cw)
	defer func() {
		if cerr := tw.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing tar writer: %w", cerr)
		}
	}()

	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		if err != nil {
			log.Printf("engine: skipping inaccessible path %s: %v", path, err)
			return nil
		}

		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		// Check exclusions before processing the entry. The sidecars of a
		// database archived as a SQLite snapshot are left out too (#791).
		if shouldExcludePath(rel, exclusions) || sqliteVolumeSetFrom(ctx).omitted(path) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Handle symlinks.
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				log.Printf("engine: skipping unreadable symlink %s: %v", rel, err)
				return nil
			}
			// Uid/Gid are set explicitly: this header used to leave them at
			// zero, which makes restore Lchown every link to root:root.
			// (tar.FileInfoHeader would fill them in too, but only fails on a
			// nil FileInfo, leaving an unreachable error branch behind.)
			header := &tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     rel,
				Linkname: link,
				Mode:     int64(info.Mode().Perm()),
				ModTime:  info.ModTime(),
			}
			if uid, gid := fileOwner(info); uid >= 0 && gid >= 0 {
				header.Uid, header.Gid = uid, gid
			}
			return tw.WriteHeader(header)
		}

		// Skip special file types that tar cannot archive (sockets, devices, pipes).
		if info.Mode()&(os.ModeSocket|os.ModeCharDevice|os.ModeDevice|os.ModeNamedPipe) != 0 {
			log.Printf("engine: skipping special file %s (mode %s)", rel, info.Mode().String())
			itemProgressFrom(ctx).addSpecial(rel)
			return nil
		}

		// Always include directories; filter regular files by mod time. A file
		// whose mtime predates changedSince is unchanged — unless it is absent
		// from the previous backup's listing, in which case it is a NEW file
		// with a stale timestamp and must be archived (issue #320).
		// A database replaced by a fresh SQLite snapshot is always archived:
		// its new content may live only in the -wal, which is left out. So
		// is one the parent holds as a snapshot that this run does not keep,
		// so the chain never pairs that snapshot with a newer raw -wal (#791).
		sqliteSet := sqliteVolumeSetFrom(ctx)
		if !info.IsDir() {
			sqliteSet.recheckCarried(path, info.ModTime(), changedSince)
		}
		_, snapshotted := sqliteSet.substitute(path)
		mustArchive := snapshotted || (prevSnapshotted(prevPaths, rel) && !sqliteSet.carriedSnapshot(path))
		if !info.IsDir() && !mustArchive && !info.ModTime().After(changedSince) {
			if prevPaths == nil {
				return nil
			}
			if parentHolds(prevPaths, rel, info) {
				return nil
			}
			// Fall through and archive the new file, or the one that took
			// the place of a link.
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return fmt.Errorf("creating tar header for %s: %w", rel, err)
		}
		header.Name = rel

		if info.IsDir() {
			return tw.WriteHeader(header)
		}

		// Re-stat to get current size.
		currentInfo, err := os.Stat(path)
		if err != nil {
			log.Printf("engine: skipping vanished file %s: %v", rel, err)
			return nil
		}
		header.Size = currentInfo.Size()

		fileSkipped, writeErr := writeArchivedFile(ctx, root, tw, path, rel, header)
		if writeErr != nil {
			return writeErr
		}
		if fileSkipped {
			skipped = append(skipped, rel)
		}
		itemProgressFrom(ctx).addFile()
		return nil
	})
	return skipped, err
}

// dirRestoreMeta records a directory target path and the metadata its archive
// entry carried, so mode, ownership, and mtime can be applied in reverse
// insertion order once every child entry has been written. Deferring is what
// makes a read-only or root-only directory restorable: applying its mode up
// front would lock the extractor out of its own children.
type dirRestoreMeta struct {
	path    string
	mode    os.FileMode
	uid     int
	gid     int
	modTime time.Time
}

// untarDirectoryFiltered behaves like untarDirectory but only extracts the
// tar entries whose Name is present in the include set. Any entry whose path
// is the descendant of an included directory is also extracted. The empty
// set restores every entry (caller passes nil for "extract everything").
//
// This is the v1 partial-restore path: callers supply file paths chosen
// from the engine's tar index sidecar (see WriteTarIndex). Compatible with
// every archive — encrypted/compressed/plain — because filtering happens
// after the existing decryption + decompression pipeline that the runner
// has already staged.
func untarDirectoryFiltered(ctx context.Context, srcPath, destDir string, include []string) error {
	cleanDest := filepath.Clean(destDir)
	writes, _ := ctx.Value(restoreWritesKey{}).(map[string]os.FileInfo)
	destPrefix := cleanDest + string(filepath.Separator)
	if !restorePathSafe(cleanDest) || strings.Contains(cleanDest, "../") || strings.Contains(cleanDest, "..\\") {
		return fmt.Errorf("refusing to extract to suspicious directory %q", destDir)
	}

	includeSet := newIncludeSet(include)
	step, inChain := chainStepFrom(ctx)
	inFile, err := os.Open(srcPath) // #nosec G304 — srcPath is sourceDir + fixed archive name, caller-controlled
	if err != nil {
		return fmt.Errorf("opening archive: %w", err)
	}
	defer inFile.Close()

	dr, closeDecompress, err := detectingReader(inFile)
	if err != nil {
		return err
	}
	defer func() { _ = closeDecompress() }()

	var dirs []dirRestoreMeta
	sqliteGuard := newSQLiteRestoreGuard()
	tr := NewTarReader(dr)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tar entry of %s: %w", filepath.Base(srcPath), err)
		}

		// Directories on the way to a selected entry are restored too so
		// their recorded mode and owner apply rather than the parent
		// MkdirAll fallback (#442); their other contents stay filtered.
		if !includeSet.matches(header.Name) &&
			(header.Typeflag != tar.TypeDir || !includeSet.isAncestorOf(header.Name)) {
			continue
		}
		if step.stale(header.Name, header.Typeflag == tar.TypeDir) {
			continue
		}

		target, err := joinArchiveTarget(destDir, header.Name)
		if err != nil {
			return fmt.Errorf("illegal file path in archive: %s: %w", header.Name, err)
		}

		// Resolve previously-extracted symlinks to prevent path escape (CWE-22).
		if err := resolveWithinBase(destDir, target); err != nil {
			return fmt.Errorf("path escape in archive entry %s: %w", header.Name, err)
		}

		if (target != cleanDest && !strings.HasPrefix(target, destPrefix)) || strings.Contains(target, "../") || strings.Contains(target, "..\\") || !restorePathSafe(target) {
			return fmt.Errorf("refusing to extract suspicious archive entry %q", target)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			// Created writable-and-traversable by the daemon whatever the
			// archive says, because the entries beneath it still have to be
			// written; the recorded mode is applied in the deferred pass
			// below, once nothing more will be written inside.
			if err := mkdirOverLink(ctx, cleanDest, target, safeFileMode(header.Mode), len(include) > 0); err != nil {
				return fmt.Errorf("creating directory %s: %w", target, err)
			}
			RestoreWarningsFrom(ctx).pathRestored(target)
			dirs = append(dirs, dirRestoreMeta{
				path:    target,
				mode:    safeFileMode(header.Mode),
				uid:     header.Uid,
				gid:     header.Gid,
				modTime: header.ModTime,
			})
		case tar.TypeReg:
			if header.Size < 0 {
				return fmt.Errorf("invalid file size %d for %s", header.Size, header.Name)
			}
			if header.Size > maxExtractSize {
				return fmt.Errorf("file %s exceeds max extract size (%d > %d)", header.Name, header.Size, maxExtractSize)
			}
			if err := mkdirRestored(filepath.Dir(target), 0750); err != nil {
				return fmt.Errorf("creating parent dir for %s: %w", target, err)
			}
			// The file replaces a link an earlier chain step, or the existing
			// data, has at this path.
			err := writeOverLink(cleanDest, target, safeFileMode(header.Mode), func(f *os.File) error {
				hw := sqliteGuard.writer(f)
				n, err := contextCopy(ctx, hw, io.LimitReader(tr, header.Size))
				if err != nil {
					return fmt.Errorf("writing file %s: %w", target, err)
				}
				if n != header.Size {
					return fmt.Errorf("writing file %s: expected %d bytes, wrote %d", target, header.Size, n)
				}
				if writes != nil {
					// Read identity from the descriptor that received the data.
					writes[header.Name], _ = f.Stat()
				}
				if rel, relErr := filepath.Rel(cleanDest, target); relErr == nil {
					sqliteGuard.note(rel, hw)
				}
				return nil
			})
			if err != nil {
				return err
			}
			RestoreWarningsFrom(ctx).pathRestored(target)
			RestoreTallyFrom(ctx).Add(header.Size)
			itemProgressFrom(ctx).addFile()
			// OpenFile only applies its mode when it creates the file, and
			// even then the daemon's umask masks it, so a restore over an
			// existing tree would otherwise keep the old permissions.
			fileMode := safeFileMode(header.Mode)
			applyRestoredMeta(cleanDest, target, restoredMeta{mode: &fileMode, uid: header.Uid, gid: header.Gid, modTime: header.ModTime})
		case tar.TypeSymlink:
			created, err := restoreSymlink(ctx, cleanDest, target, header.Name, header.Linkname, header.Uid, header.Gid)
			if err != nil {
				return err
			}
			if created && writes != nil {
				writes[header.Name], _ = os.Lstat(target)
			}
		case tar.TypeLink:
			linkTarget, err := joinArchiveTarget(destDir, header.Linkname)
			if err != nil {
				return fmt.Errorf("illegal hard link target in archive: %s: %w", header.Linkname, err)
			}
			if err := resolveWithinBase(destDir, linkTarget); err != nil {
				return fmt.Errorf("path escape in hard link target %s: %w", header.Linkname, err)
			}
			if (linkTarget != cleanDest && !strings.HasPrefix(linkTarget, destPrefix)) || strings.Contains(linkTarget, "../") || strings.Contains(linkTarget, "..\\") || !restorePathSafe(linkTarget) {
				return fmt.Errorf("refusing to link to suspicious target %q", linkTarget)
			}
			if (target != cleanDest && !strings.HasPrefix(target, destPrefix)) || strings.Contains(target, "../") || strings.Contains(target, "..\\") || !restorePathSafe(target) {
				return fmt.Errorf("refusing to link from suspicious path %q", target)
			}
			if err := mkdirRestored(filepath.Dir(target), 0750); err != nil {
				return fmt.Errorf("creating parent dir for %s: %w", target, err)
			}
			if err := hardLinkOver(linkTarget, target); err != nil {
				return fmt.Errorf("creating hard link %s -> %s: %w", target, linkTarget, err)
			}
			RestoreWarningsFrom(ctx).pathRestored(target)
			if writes != nil {
				writes[header.Name], _ = os.Lstat(target)
			}
			applyRestoredMeta(cleanDest, target, restoredMeta{uid: -1, gid: -1, modTime: header.ModTime})
		default:
			continue
		}
	}
	// Drop sidecars that would be replayed over a restored database (#791),
	// while every directory is still writable.
	if err := sqliteGuard.clear(cleanDest); err != nil {
		return err
	}
	// Deepest first: a parent's mode is only safe to restore once nothing
	// more will be written beneath it.
	for _, d := range slices.Backward(dirs) {

		// MkdirAll leaves an existing directory's mode alone, so an in-place
		// restore needs the explicit chmod as much as a fresh one does.
		dirMode := d.mode
		applyRestoredMeta(cleanDest, d.path, restoredMeta{mode: &dirMode, uid: d.uid, gid: d.gid, modTime: d.modTime})
	}
	if inChain {
		// A step holds only what changed; CheckSelection covers the chain.
		return nil
	}
	return includeSet.missingError()
}

// StopContainers stops the given container IDs in order. It returns the IDs
// that were actually stopped (i.e. were running) so the caller can restart them.
func StopContainers(ids []string) ([]string, error) {
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	defer cli.Close()

	ctx := context.Background()
	var stopped []string
	for _, id := range ids {
		result, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return stopped, fmt.Errorf("inspecting container %s: %w", id, err)
		}
		if !result.Container.State.Running {
			continue
		}
		if _, err := cli.ContainerStop(ctx, id, client.ContainerStopOptions{}); err != nil {
			return stopped, fmt.Errorf("stopping container %s: %w", id, err)
		}
		stopped = append(stopped, id)
	}
	return stopped, nil
}

// StartContainers starts the given container IDs. Errors are logged but do not
// abort the remaining starts so that as many containers as possible are restored.
func StartContainers(ids []string) []error {
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return []error{fmt.Errorf("creating docker client: %w", err)}
	}
	defer cli.Close()

	ctx := context.Background()
	var errs []error
	for _, id := range ids {
		if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("starting container %s: %w", id, err))
		}
	}
	return errs
}

// HealthCheckResult describes the post-restart health of a container.
type HealthCheckResult struct {
	ContainerName string        `json:"container_name"`
	Status        string        `json:"status"` // "healthy", "running", "unhealthy", "failed"
	Duration      time.Duration `json:"duration_ms"`
	Message       string        `json:"message"`
}

// VerifyContainerHealth polls a container's state after restart to determine
// if it is healthy. It checks Docker HEALTHCHECK status, running state, and
// optionally exposed port connectivity. Timeout is per-container.
func VerifyContainerHealth(containerID, containerName string, timeout time.Duration) (*HealthCheckResult, error) {
	return VerifyContainerHealthContext(context.Background(), containerID, containerName, timeout)
}

// VerifyContainerHealthContext is VerifyContainerHealth bounded by parent: when
// parent is cancelled it stops polling and returns parent's error, so a
// cancelled Backup Run does not wait out the health-check timeout.
func VerifyContainerHealthContext(parent context.Context, containerID, containerName string, timeout time.Duration) (*HealthCheckResult, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	start := time.Now()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if err := parent.Err(); err != nil {
				return nil, err
			}
			return &HealthCheckResult{
				ContainerName: containerName,
				Status:        "failed",
				Duration:      time.Since(start),
				Message:       "Timed out waiting for healthy state",
			}, nil
		case <-ticker.C:
			result, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
			if err != nil {
				continue
			}

			state := result.Container.State
			if state == nil {
				continue
			}

			// Container not running at all — immediate failure.
			if !state.Running {
				if state.Restarting {
					continue // still restarting, keep polling
				}
				return &HealthCheckResult{
					ContainerName: containerName,
					Status:        "failed",
					Duration:      time.Since(start),
					Message:       fmt.Sprintf("Container is %s (exit code %d)", state.Status, state.ExitCode),
				}, nil
			}

			// If container defines a HEALTHCHECK, wait for it.
			if state.Health != nil {
				switch state.Health.Status {
				case "healthy":
					return &HealthCheckResult{
						ContainerName: containerName,
						Status:        "healthy",
						Duration:      time.Since(start),
						Message:       "Docker HEALTHCHECK passed",
					}, nil
				case "unhealthy":
					return &HealthCheckResult{
						ContainerName: containerName,
						Status:        "unhealthy",
						Duration:      time.Since(start),
						Message:       "Docker HEALTHCHECK reports unhealthy",
					}, nil
				default:
					continue // "starting" — keep polling
				}
			}

			// No HEALTHCHECK defined — "running" is good enough.
			return &HealthCheckResult{
				ContainerName: containerName,
				Status:        "running",
				Duration:      time.Since(start),
				Message:       "Container is running (no HEALTHCHECK defined)",
			}, nil
		}
	}
}

// ShortID returns the first 12 characters of a Docker container ID for log
// lines, or the input unchanged when it is shorter. Stored item IDs can be
// short or empty (imported jobs record no container ID), so an unguarded
// [:12] slice panicked the run (issue #170).
func ShortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	if id == "" {
		return "<none>"
	}
	return id
}

// backupFileInfo returns a BackupFile with name and size from the given path.
func backupFileInfo(path string) BackupFile {
	info, err := os.Stat(path)
	if err != nil {
		return BackupFile{Name: filepath.Base(path)}
	}
	return BackupFile{Name: filepath.Base(path), Size: info.Size()}
}

// parseDNSAddrs converts DNS server strings from a saved config to netip.Addr
// values expected by the Docker API. Invalid entries are silently skipped.
func parseDNSAddrs(servers []string) []netip.Addr {
	if len(servers) == 0 {
		return nil
	}
	addrs := make([]netip.Addr, 0, len(servers))
	for _, s := range servers {
		if addr, err := netip.ParseAddr(s); err == nil {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// ProbeActivity measures a container's CPU and network activity over a short
// interval (issue #240 adaptive backups). Two one-shot stats samples ~1s
// apart: CPU%% from the second sample's cpu/precpu delta, network rate from
// the cumulative counter difference. Any failure returns an unknown sample
// (fail-open — callers treat unknown as idle).
func (h *ContainerHandler) ProbeActivity(ctx context.Context, containerID string) ActivitySample {
	first, err := h.readStatsSample(ctx, containerID)
	if err != nil {
		return ActivitySample{}
	}
	select {
	case <-ctx.Done():
		return ActivitySample{}
	case <-time.After(1 * time.Second):
	}
	second, err := h.readStatsSample(ctx, containerID)
	if err != nil {
		return ActivitySample{}
	}

	sample := ActivitySample{Known: true}

	// Docker CPU%% formula computed across OUR two samples — one-shot
	// responses may carry empty precpu counters depending on daemon/client
	// version, so never trust PreCPUStats.
	cpuDelta := float64(second.CPUStats.CPUUsage.TotalUsage) - float64(first.CPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(second.CPUStats.SystemUsage) - float64(first.CPUStats.SystemUsage)
	onlineCPUs := float64(second.CPUStats.OnlineCPUs)
	if onlineCPUs == 0 {
		onlineCPUs = float64(len(second.CPUStats.CPUUsage.PercpuUsage))
	}
	if cpuDelta > 0 && sysDelta > 0 && onlineCPUs > 0 {
		sample.CPUPercent = cpuDelta / sysDelta * onlineCPUs * 100
	}

	sumNet := func(s *container.StatsResponse) (total uint64) {
		for _, n := range s.Networks {
			total += n.RxBytes + n.TxBytes
		}
		return total
	}
	interval := second.Read.Sub(first.Read).Seconds()
	if interval <= 0 {
		interval = 1
	}
	if n2, n1 := sumNet(second), sumNet(first); n2 >= n1 {
		sample.NetBytesPerSec = float64(n2-n1) / interval
	}
	return sample
}

func (h *ContainerHandler) readStatsSample(ctx context.Context, containerID string) (*container.StatsResponse, error) {
	res, err := h.cli.ContainerStats(ctx, containerID, client.ContainerStatsOptions{Stream: false})
	if err != nil {
		return nil, fmt.Errorf("container stats for %s: %w", containerID, err)
	}
	defer res.Body.Close()
	var s container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&s); err != nil {
		return nil, fmt.Errorf("decoding stats for %s: %w", containerID, err)
	}
	return &s, nil
}

// restoredContainerName is the name a restore gives the container: the one in
// its backed-up config, or the item's name when the config has none.
func restoredContainerName(item BackupItem, inspect restoreInspect) string {
	if name := strings.TrimPrefix(inspect.Name, "/"); name != "" {
		return name
	}
	return item.Name
}

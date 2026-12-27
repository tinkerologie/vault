package engine

import (
	"context"

	"github.com/tinkerologie/vault/internal/dedup"
)

type BackupItem struct {
	Name     string         `json:"name"`
	Type     string         `json:"type"` // "container", "vm", or "folder"
	Settings map[string]any `json:"settings"`
	// Compression controls the archive-level compression applied by the
	// engine when producing tar archives ("none", "gzip", or "zstd"). An
	// empty string is treated as "none". Engines that do not produce tar
	// archives (e.g. VM, ZFS) may ignore this field.
	Compression string `json:"compression,omitempty"`
}

type BackupResult struct {
	ItemName string         `json:"item_name"`
	Success  bool           `json:"success"`
	Error    string         `json:"error"`
	Files    []BackupFile   `json:"files"`
	Meta     map[string]any `json:"meta,omitempty"` // engine-specific metadata (e.g. vm_checkpoint)
	// VolumeLinks holds the current symbolic links, modes and owners of each
	// container volume left out of the capture as unchanged, keyed by its path
	// in the container. Only filled when SettingUnchangedVolumeLinks asks for
	// it.
	VolumeLinks map[string]UnchangedVolume `json:"-"`
}

// UnchangedVolume is what this run found in a container volume whose files did
// not change, keyed by path in the volume.
type UnchangedVolume struct {
	Links map[string]dedup.ManifestLink
	// Files has only the mode and owner of each file and directory, and those
	// of the volume's own root, or of a file mount, under ".".
	Files map[string]dedup.ManifestEntry
}

// SettingUnchangedVolumeLinks is the BackupItem.Settings key that makes a
// classic container capture fill BackupResult.VolumeLinks. The runner sets it
// when a Deduplicated Destination is delivered from the capture.
const SettingUnchangedVolumeLinks = "unchanged_volume_links"

// SettingStreamedCapture is the BackupItem.Settings key that tells ProbeContainer
// that the run writes straight into a Deduplicated Destination. A single file that
// the parent holds as it is then needs no stop.
const SettingStreamedCapture = "streamed_capture"

// MetaUnchanged is the BackupResult.Meta key an engine sets when a
// differential or incremental run captured no changed content for the item.
// The backup still succeeded and the item stays restorable through the chain;
// the flag exists so the run history can distinguish "backed up again" from
// "nothing had changed" (issue #326).
const MetaUnchanged = "unchanged"

// MetaSkippedFiles is the BackupResult.Meta key an engine sets when the classic
// tar path could not archive one or more files intact — a bad block on the
// flash drive, for instance, which used to abort the whole run (issue #393).
// The value is a []string of item-relative paths. The item still succeeded and
// stays restorable; the key exists so the runner can warn the operator and mark
// the run partial rather than reporting a clean backup that silently lost data.
const MetaSkippedFiles = "skipped_files"

type BackupFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type ProgressFunc func(item string, percent int, message string)

type Handler interface {
	Backup(ctx context.Context, item BackupItem, dest string, progress ProgressFunc) (*BackupResult, error)
	Restore(ctx context.Context, item BackupItem, source string, progress ProgressFunc) error
	ListItems() ([]BackupItem, error)
}

// ChunkedHandler is the optional sibling of Handler for handlers that can
// produce content-defined dedup output (folder, plugin, container — see
// the dedup design spec). Runner branches on dest.DedupEnabled at backup
// time and on restore_point.manifest_id at restore time; handlers that
// don't satisfy this interface continue to use the classic tar path on
// dedup destinations.
type ChunkedHandler interface {
	BackupChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, parent *dedup.Manifest, progress ProgressFunc) (dedup.ID, error)
	RestoreChunked(ctx context.Context, item BackupItem, repo *dedup.Repo, manifestID dedup.ID, destPath string, progress ProgressFunc) error
}

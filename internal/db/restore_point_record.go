package db

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// A Restore Point's facts are stored twice: as JSON in the metadata column, and
// in the manifest.json beside the backup, from which another Vault can import
// it. This file writes both and converts between them. The other
// restore_point_*.go files read them. No other package builds or decodes the
// metadata.
//
// Both formats only ever gain keys. Points and manifests written by every
// release since 2026.03.00 are in use, so a reader must accept the absence of
// any key, and must not take it for the absence of what the key describes.

// Versions of manifest.json. Only a run with a Digest-Only Container Backup
// uses 3, so that earlier releases can import all others (ADR 0018).
const (
	manifestVersionArchive    = 2
	manifestVersionDigestOnly = 3
	// ManifestVersionCurrent is the newest version this Vault can read.
	ManifestVersionCurrent = manifestVersionDigestOnly
)

// EncryptionKeyfile is the "encryption" of a Restore Point that the PBS keyfile of
// its Destination protects. The others are "none" and "age", the Backup
// Passphrase.
const EncryptionKeyfile = "keyfile"

// LegacySourceAppdataBackup marks what came from the AppData Backup plugin.
const LegacySourceAppdataBackup = "appdata.backup"

// FlashItem is the part of the boot drive that a Flash Drive Backup covers.
type FlashItem struct {
	Scope       string `json:"flash_scope"`
	IncludeLogs bool   `json:"include_logs"`
}

// RestorePointRecord is what a Backup Run knows about the Restore Point it made
// on one Destination. The maps are keyed by item name and hold the items that
// reached the Destination. Leave out what the run does not know.
type RestorePointRecord struct {
	BackupType  string
	Encrypted   bool
	Verified    bool
	SizeBytes   int64
	ItemsDone   int
	ItemsFailed int
	// ParentID and ParentStoragePath name the Restore Point this one builds on.
	ParentID          int64
	ParentStoragePath string

	ItemSizes map[string]int64
	// ItemTypes has an empty type for a name that two types share.
	ItemTypes        map[string]string
	FlashItems       map[string]FlashItem
	Checksums        map[string]map[string]string
	ItemManifests    map[string]string
	ItemImageFormats map[string]string
	ItemImageDigests map[string]string
	// ItemReadFrom has, for each item that incremental backups filter by
	// modification time, the time from which changes may be missing (RFC 3339).
	ItemReadFrom map[string]string
	// VolumesReadFrom has an earlier time for some volumes of a container, by item
	// name and mount source.
	VolumesReadFrom map[string]map[string]string
	VMCheckpoints   map[string]string
	ZFSSnapshots    map[string]string
	// PBS is the snapshot that holds the backup, on a PBS Destination only. Such
	// a Restore Point has no files: its storage path is empty.
	PBS *PBSSnapshot
}

// RestorePoint returns the row to store. The caller adds the IDs of the run,
// the Job and the Destination, and the storage path.
func (r RestorePointRecord) RestorePoint(jobName string) RestorePoint {
	meta := map[string]any{
		"items":        r.ItemsDone,
		"items_failed": r.ItemsFailed,
		"job_name":     jobName,
		"backup_type":  r.BackupType,
		"encryption":   "none",
	}
	switch {
	case r.PBS != nil && r.PBS.KeyFingerprint != "":
		meta["encryption"] = EncryptionKeyfile
	case r.Encrypted && r.PBS == nil: // the Backup Passphrase is not used on PBS
		meta["encryption"] = "age"
	}
	if r.Verified {
		meta["verified"] = true
		// Only a Job that verifies its backups has checksums in the row: a
		// restore checks every file against them. manifest.json always has them.
		setMap(meta, "checksums", r.Checksums)
	}
	if r.ParentID > 0 {
		meta["parent_restore_point_id"] = r.ParentID
	}
	r.addItemFacts(meta)
	return RestorePoint{
		BackupType:           r.BackupType,
		Metadata:             encodeObject(meta),
		SizeBytes:            r.SizeBytes,
		ParentRestorePointID: r.ParentID,
		ManifestID:           rowManifestID(r.ItemManifests),
	}
}

// addItemFacts sets the keys that the metadata and manifest.json share.
func (r RestorePointRecord) addItemFacts(m map[string]any) {
	setMap(m, "item_sizes", r.ItemSizes)
	setMap(m, "item_types", r.ItemTypes)
	setMap(m, "flash_items", r.FlashItems)
	setMap(m, "item_manifests", r.ItemManifests)
	setMap(m, "item_image_formats", r.ItemImageFormats)
	setMap(m, "item_image_digests", r.ItemImageDigests)
	setMap(m, "item_read_from", r.ItemReadFrom)
	setMap(m, "volumes_read_from", r.VolumesReadFrom)
	setMap(m, "vm_checkpoints", r.VMCheckpoints)
	setMap(m, "zfs_snapshots", r.ZFSSnapshots)
	if r.PBS != nil {
		m[pbsKey] = r.PBS
	}
}

func setMap[V any](m map[string]any, key string, values map[string]V) {
	if len(values) > 0 {
		m[key] = values
	}
}

// Manifest returns the manifest.json of the run that made the Restore Point.
// items are the Job Items it lists: an import recreates the Job from them.
func (r RestorePointRecord) Manifest(job Job, items []JobItem, runID int64, timestamp string) ([]byte, error) {
	list := make([]any, 0, len(items))
	for _, it := range items {
		entry := map[string]any{"name": it.ItemName, "type": it.ItemType, "id": it.ItemID}
		if it.Settings != "" {
			entry["settings"] = json.RawMessage(it.Settings)
		}
		list = append(list, entry)
	}
	version := manifestVersionArchive
	if slices.Contains(slices.Collect(maps.Values(r.ItemImageFormats)), ImageFormatDigest) {
		version = manifestVersionDigestOnly
	}
	manifest := map[string]any{
		"version":                     version,
		"job_name":                    job.Name,
		"job_id":                      job.ID,
		"run_id":                      runID,
		"backup_type":                 r.BackupType,
		"backup_type_chain":           job.BackupTypeChain,
		"encryption":                  job.Encryption,
		"compression":                 job.Compression,
		"retention_count":             job.RetentionCount,
		"retention_days":              job.RetentionDays,
		"container_mode":              job.ContainerMode,
		"container_image_digest_only": job.ContainerImageDigestOnly,
		"vm_mode":                     job.VMMode,
		"notify_on":                   job.NotifyOn,
		"verify_backup":               job.VerifyBackup,
		"items":                       list,
		"items_done":                  r.ItemsDone,
		"items_failed":                r.ItemsFailed,
		"size_bytes":                  r.SizeBytes,
		"verified":                    job.VerifyBackup && r.PBS == nil, // PBS checks its own data
		"timestamp":                   timestamp,
		"created_at":                  time.Now().UTC().Format(time.RFC3339),
	}
	r.addItemFacts(manifest)
	setMap(manifest, "checksums", r.Checksums)
	if r.BackupType != "full" && r.ParentStoragePath != "" && hasClassicItem(list, nil, r.ItemManifests) {
		manifest["parent_storage_path"] = r.ParentStoragePath
	}
	return json.MarshalIndent(manifest, "", "  ")
}

// ManifestVersionTooNew reports whether a decoded manifest.json has a version
// that this Vault cannot read, and which. One without a version is from the
// first releases.
func ManifestVersionTooNew(manifest map[string]any) (int, bool) {
	v, ok := manifest["version"].(float64)
	return int(v), ok && int(v) > ManifestVersionCurrent
}

// ManifestHasClassicItems reports whether a run holds an item that is not
// deduplicated. Only those build on an earlier backup.
func ManifestHasClassicItems(manifest map[string]any) bool {
	items, _ := manifest["items"].([]any)
	sizes, _ := manifest["item_sizes"].(map[string]any)
	return hasClassicItem(items, sizes, importedItemManifests(manifest))
}

func hasClassicItem[M ~map[string]V, V any](items []any, sizes map[string]any, itemManifests M) bool {
	if len(itemManifests) == 0 {
		return true
	}
	classic := func(name string) bool {
		id, listed := itemManifests[name]
		return name != "" && (!listed || any(id) == any(""))
	}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if name, _ := item["name"].(string); classic(name) {
			return true
		}
	}
	for name := range sizes {
		if classic(name) {
			return true
		}
	}
	return false
}

// importedItemManifests returns the item_manifests entries of a manifest.json
// that name data: all but empty placeholders. An entry that is no text is kept,
// so that readers of the imported point refuse it as they refuse the manifest.
func importedItemManifests(manifest map[string]any) map[string]any {
	entries, _ := manifest["item_manifests"].(map[string]any)
	out := make(map[string]any, len(entries))
	for name, value := range entries {
		if value != "" {
			out[name] = value
		}
	}
	return out
}

// ImportedRun is what an import decides about a run, beyond its manifest.json.
type ImportedRun struct {
	JobName     string
	BackupType  string
	SizeBytes   int64
	ItemsTotal  int
	ItemsFailed int
	// ParentID is the parent when it is already imported. ParentStoragePath
	// names it in any case, for a later import (#1014).
	ParentID          int64
	ParentStoragePath string
	// CreatedJob is true when an import created the Job.
	CreatedJob bool
	// PBS is the snapshot as the import checked it, on a PBS Destination only. What
	// the manifest says about the snapshot and its encryption is then left out.
	PBS *PBSSnapshot
}

// ImportedRestorePoint returns the row for a run found on storage. It has every
// fact of the manifest.json, which for an earlier release are fewer. The caller
// adds the same fields as for RestorePointRecord.RestorePoint.
func ImportedRestorePoint(manifest map[string]any, run ImportedRun) RestorePoint {
	meta := map[string]any{
		"items":       run.ItemsTotal,
		"job_name":    run.JobName,
		"backup_type": run.BackupType,
		"imported":    true,
	}
	if run.ItemsFailed > 0 {
		meta["items_failed"] = run.ItemsFailed
	}
	if run.ParentID > 0 {
		meta["parent_restore_point_id"] = run.ParentID
	}
	if run.ParentStoragePath != "" {
		meta["parent_storage_path"] = run.ParentStoragePath
	}
	if run.CreatedJob {
		meta["import_created_job"] = true
	}
	if v, _ := manifest["encryption"].(string); v != "" {
		meta["encryption"] = v
	}
	if v, ok := manifest["verified"].(bool); ok {
		meta["verified"] = v
	}
	if items, ok := manifest["items"].([]any); ok {
		// "items" is a count in the metadata.
		meta["manifest_items"] = items
	}
	for _, key := range []string{"item_sizes", "checksums"} {
		if v, _ := manifest[key].(map[string]any); len(v) > 0 {
			meta[key] = v
		}
	}
	// An empty type says that two items share the name.
	setMap(meta, "item_types", textEntries(manifest["item_types"], true))
	for _, key := range []string{"item_image_formats", "item_image_digests", "item_read_from", "vm_checkpoints", "zfs_snapshots"} {
		setMap(meta, key, textEntries(manifest[key], false))
	}
	var flash map[string]FlashItem
	if raw, err := json.Marshal(manifest["flash_items"]); err == nil && json.Unmarshal(raw, &flash) == nil {
		setMap(meta, "flash_items", flash)
	}
	var volumes map[string]map[string]string
	if raw, err := json.Marshal(manifest["volumes_read_from"]); err == nil && json.Unmarshal(raw, &volumes) == nil {
		setMap(meta, "volumes_read_from", volumes)
	}
	itemManifests := importedItemManifests(manifest)
	setMap(meta, "item_manifests", itemManifests)
	if v := manifest["item_manifests"]; v != nil {
		if _, ok := v.(map[string]any); !ok {
			meta["item_manifests"] = v // refused by every reader
		}
	}
	if run.PBS != nil {
		meta[pbsKey] = run.PBS
		meta["encryption"] = "none"
		if run.PBS.KeyFingerprint != "" {
			meta["encryption"] = EncryptionKeyfile
		}
	}
	return RestorePoint{
		BackupType:           run.BackupType,
		Metadata:             encodeObject(meta),
		SizeBytes:            run.SizeBytes,
		ParentRestorePointID: run.ParentID,
		ManifestID:           rowManifestID(textEntries(itemManifests, false)),
	}
}

// textEntries returns the entries of a decoded JSON object that are text.
func textEntries(object any, keepEmpty bool) map[string]string {
	entries, _ := object.(map[string]any)
	out := make(map[string]string, len(entries))
	for name, value := range entries {
		if text, ok := value.(string); ok && name != "" && (text != "" || keepEmpty) {
			out[name] = text
		}
	}
	return out
}

// ManifestImageFormatError is ValidateImageFormats, for every item of a decoded
// manifest.json.
func ManifestImageFormatError(manifest map[string]any) (badItem, badFormat string, err error) {
	return RestorePoint{Metadata: encodeObject(map[string]any{"item_image_formats": manifest["item_image_formats"]})}.ValidateImageFormats("")
}

// LegacySetRecord is the metadata of a Restore Point that stands for one backup
// set of the AppData Backup plugin. W is the type of its warnings.
type LegacySetRecord[W any] struct {
	Source               string                    `json:"source"`
	MigrationSessionID   int64                     `json:"migration_session_id"`
	ScheduleKey          string                    `json:"schedule_key"`
	SetID                int64                     `json:"set_id"`
	SetName              string                    `json:"set_name"`
	SetState             string                    `json:"set_state"`
	FlashOnly            bool                      `json:"flash_only"`
	Imported             bool                      `json:"imported"`
	LegacyHistory        bool                      `json:"legacy_history"`
	ValidArtifactCount   int                       `json:"valid_artifact_count"`
	WarningArtifactCount int                       `json:"warning_artifact_count"`
	Warnings             []W                       `json:"warnings"`
	Artifacts            []LegacyArtifactRecord[W] `json:"artifacts"`
}

// LegacyArtifactRecord describes one file of a LegacySetRecord.
type LegacyArtifactRecord[W any] struct {
	ArtifactID      int64  `json:"artifact_id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	ContainerName   string `json:"container_name,omitempty"`
	Compression     string `json:"compression,omitempty"`
	SizeBytes       int64  `json:"size_bytes"`
	IntegrityStatus string `json:"integrity_status"`
	IntegrityError  string `json:"integrity_error,omitempty"`
	Available       bool   `json:"available"`
	Supported       bool   `json:"supported"`
	Valid           bool   `json:"valid"`
	Warnings        []W    `json:"warnings"`
}

// Metadata returns the record as it is stored.
func (r LegacySetRecord[W]) Metadata() (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("encode legacy restore point metadata: %w", err)
	}
	return string(raw), nil
}

// ReplicaMetadata returns the metadata for a local copy of a peer's Restore
// Point: the peer's own, keys that this version does not know included, plus
// where it came from. When the peer's cannot be read, the result has only the
// origin and the error says why.
func ReplicaMetadata(original, sourceName string) (string, error) {
	meta := map[string]any{}
	var readErr error
	if strings.TrimSpace(original) != "" {
		if readErr = checkWholeMetadata(original); readErr == nil {
			// Numbers stay as written: a float64 rounds large ones.
			decoder := json.NewDecoder(strings.NewReader(original))
			decoder.UseNumber()
			readErr = decoder.Decode(&meta)
		}
	}
	meta["replicated_from"] = sourceName
	return encodeObject(meta), readErr
}

// IsReplicaMetadata reports whether stored is what this or an earlier release
// made of a peer's metadata when it copied the Restore Point. It is false when
// the peer's metadata says nothing.
func IsReplicaMetadata(stored, original, sourceName string) bool {
	var peer, local, want map[string]any
	if json.Unmarshal([]byte(original), &peer) != nil || len(peer) == 0 || json.Unmarshal([]byte(stored), &local) != nil {
		return false
	}
	expected, _ := ReplicaMetadata(original, sourceName)
	return json.Unmarshal([]byte(expected), &want) == nil && reflect.DeepEqual(local, want)
}

// encodeObject encodes values that came from JSON or from the types above. That
// cannot fail. Keys are sorted.
func encodeObject(object map[string]any) string {
	raw, _ := json.Marshal(object)
	return string(raw)
}

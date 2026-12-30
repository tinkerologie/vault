package db

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Classic container image formats recorded in RestorePoint.Metadata under
// "item_image_formats" (#665, ADR 0018).
const (
	ImageFormatArchive = "archive"
	ImageFormatDigest  = "digest"
)

// IsSupportedImageFormat reports whether a recorded container image format
// value is understood by this version of Vault. Empty means legacy/untagged
// (archive behavior).
func IsSupportedImageFormat(format string) bool {
	return format == "" || format == ImageFormatArchive || format == ImageFormatDigest
}

// decodeMetadata reads the metadata keys that v names. Like json.Unmarshal, it
// fills in what it can when it fails.
func (rp RestorePoint) decodeMetadata(v any) error {
	return json.Unmarshal([]byte(rp.Metadata), v)
}

// BackedUpItems returns the names of the items that a Restore Point is known to
// contain, from its item_sizes and item_manifests.
//
// complete is false when it may contain others, or its metadata cannot be read.
// An item that is not listed is then not certain to be absent: ask Lacks. Points
// made before
// 2026.03.00 record no items. Before 2027.1, a manifest.json did not say which
// classic items were backed up, so a point imported from one lists only the
// deduplicated items.
func (rp RestorePoint) BackedUpItems() (items map[string]struct{}, complete bool) {
	var meta struct {
		ItemSizes     map[string]json.RawMessage `json:"item_sizes"`
		ItemManifests map[string]json.RawMessage `json:"item_manifests"`
		ManifestItems json.RawMessage            `json:"manifest_items"`
	}
	if rp.decodeMetadata(&meta) != nil || (len(meta.ItemSizes) == 0 && len(meta.ItemManifests) == 0) {
		return nil, false
	}
	items = make(map[string]struct{}, len(meta.ItemSizes)+len(meta.ItemManifests))
	for name := range meta.ItemSizes {
		items[name] = struct{}{}
	}
	for name := range meta.ItemManifests {
		items[name] = struct{}{}
	}
	if len(meta.ItemSizes) == 0 && meta.ManifestItems != nil {
		var listed []struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(meta.ManifestItems, &listed)
		for _, item := range listed {
			if _, member := items[item.Name]; item.Name != "" && !member {
				return items, false
			}
		}
	}
	return items, true
}

// UnconfirmedItems returns, sorted, the names that an imported point's
// manifest_items has and BackedUpItems does not know: the Backup Run could have
// captured them, and no more is recorded.
func (rp RestorePoint) UnconfirmedItems() []string {
	known, complete := rp.BackedUpItems()
	if complete {
		return nil
	}
	var meta struct {
		ManifestItems []struct {
			Name string `json:"name"`
		} `json:"manifest_items"`
	}
	_ = rp.decodeMetadata(&meta)
	var names []string
	for _, item := range meta.ManifestItems {
		if _, member := known[item.Name]; item.Name != "" && !member {
			names = append(names, item.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Lacks returns a function that reports whether an item is certain not to be in
// the Restore Point. Callers must be permissive about any other item, for
// example by using the whole archive.
//
// Where BackedUpItems is not complete, the manifest_items of an imported point
// still name every item that its Backup Run could have captured. An item that is
// in neither was added to the Job later.
func (rp RestorePoint) Lacks() func(itemName string) bool {
	possible, complete := rp.BackedUpItems()
	if !complete {
		var meta struct {
			ManifestItems []struct {
				Name string `json:"name"`
			} `json:"manifest_items"`
		}
		if rp.decodeMetadata(&meta) != nil || len(meta.ManifestItems) == 0 {
			return func(string) bool { return false }
		}
		if possible == nil {
			possible = make(map[string]struct{}, len(meta.ManifestItems))
		}
		for _, item := range meta.ManifestItems {
			if item.Name == "" { // a list that cannot be read in full proves nothing
				return func(string) bool { return false }
			}
			possible[item.Name] = struct{}{}
		}
	}
	return func(itemName string) bool {
		_, found := possible[itemName]
		return !found
	}
}

// ItemSizes returns the per-item byte sizes recorded when the backup ran, and
// whether any were found.
//
// Both classic and dedup backups record item_sizes: the chunked path reports a
// synthetic result whose size is the item's logical byte total, which the
// shared completion path writes here alongside item_manifests. Sizes are
// therefore absent only for restore points written before this metadata
// existed, and for items whose backup result reported no size at all. A zero
// is recorded explicitly, so an item that backed up nothing restores as 0
// rather than falling back to the whole restore point's size.
//
// Callers must treat a missing entry as "unknown" rather than as zero — a
// restore reporting 0 bytes would be as wrong as one reporting the whole
// backup's size (issue #334).
func (rp RestorePoint) ItemSizes() (map[string]int64, bool) {
	if rp.Metadata == "" {
		return nil, false
	}
	var meta struct {
		ItemSizes map[string]int64 `json:"item_sizes"`
	}
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		return nil, false
	}
	if len(meta.ItemSizes) == 0 {
		return nil, false
	}
	return meta.ItemSizes, true
}

// ArchivesEncrypted reports whether the classic archives of this Restore Point
// are encrypted: from the setting it recorded, or from the file names in its
// checksums for a point written before that. known is false when it recorded
// neither.
func (rp RestorePoint) ArchivesEncrypted() (encrypted, known bool) {
	var meta struct {
		Encryption string                    `json:"encryption"`
		Checksums  map[string]map[string]any `json:"checksums"`
	}
	if rp.Metadata == "" || json.Unmarshal([]byte(rp.Metadata), &meta) != nil {
		return false, false
	}
	if meta.Encryption != "" {
		return meta.Encryption == "age", true
	}
	for _, files := range meta.Checksums {
		for name := range files {
			known = true
			if strings.HasSuffix(name, ".age") {
				return true, true
			}
		}
	}
	return false, known
}

// RecordedItemTypes returns the type of each item this Restore Point records,
// so an item that has since left its job can still be browsed and restored
// (#669). item_types is authoritative; VM checkpoints and manifest items fill
// gaps for older points. Names recorded with no single type are left out.
func (rp RestorePoint) RecordedItemTypes() map[string]string {
	types := map[string]string{}
	if rp.Metadata == "" {
		return types
	}
	var meta struct {
		ItemTypes     map[string]string `json:"item_types"`
		VMCheckpoints map[string]string `json:"vm_checkpoints"`
		ManifestItems []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"manifest_items"`
	}
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		return types
	}
	conflicting := map[string]bool{}
	for _, entry := range meta.ManifestItems {
		if entry.Name == "" || entry.Type == "" || conflicting[entry.Name] {
			continue
		}
		if prev, seen := types[entry.Name]; seen && prev != entry.Type {
			delete(types, entry.Name)
			conflicting[entry.Name] = true
			continue
		}
		types[entry.Name] = entry.Type
	}
	for name, checkpoint := range meta.VMCheckpoints {
		if checkpoint != "" && !conflicting[name] {
			types[name] = "vm"
		}
	}
	for name, kind := range meta.ItemTypes {
		if kind != "" {
			types[name] = kind
		} else {
			delete(types, name)
		}
	}
	return types
}

// RecordsItemType reports whether an item was backed up as the given type.
// known is false when the Restore Point does not say. Unlike RecordedItemTypes,
// it matches any of the types that an imported manifest gives the name.
func (rp RestorePoint) RecordsItemType(itemName, itemType string) (matches, known bool) {
	var meta struct {
		ItemTypes     map[string]string `json:"item_types"`
		VMCheckpoints map[string]string `json:"vm_checkpoints"`
		ManifestItems []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"manifest_items"`
	}
	if rp.decodeMetadata(&meta) != nil {
		return false, false
	}
	if recorded := meta.ItemTypes[itemName]; recorded != "" {
		return recorded == itemType, true
	}
	if meta.VMCheckpoints[itemName] != "" {
		return itemType == "vm", true
	}
	for _, item := range meta.ManifestItems {
		if item.Name == itemName && item.Type != "" {
			matches, known = matches || item.Type == itemType, true
		}
	}
	return matches, known
}

// ItemImageFormats returns the per-item classic container image format
// recorded in rp.Metadata["item_image_formats"] ("archive", "digest", or any
// unrecognized/non-string value so compatibility gates can reject it).
func (rp RestorePoint) ItemImageFormats() map[string]string {
	if rp.Metadata == "" {
		return nil
	}
	var meta struct {
		ItemImageFormats map[string]json.RawMessage `json:"item_image_formats"`
	}
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil || len(meta.ItemImageFormats) == 0 {
		return nil
	}
	formats := make(map[string]string, len(meta.ItemImageFormats))
	for name, raw := range meta.ItemImageFormats {
		if name == "" {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if s != "" {
				formats[name] = s
			}
			continue
		}
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
			formats[name] = trimmed
		}
	}
	if len(formats) == 0 {
		return nil
	}
	return formats
}

// ItemImageDigests returns the per-item canonical immutable container image
// digests recorded in rp.Metadata["item_image_digests"].
func (rp RestorePoint) ItemImageDigests() map[string]string {
	if rp.Metadata == "" {
		return nil
	}
	var meta struct {
		ItemImageDigests map[string]string `json:"item_image_digests"`
	}
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil || len(meta.ItemImageDigests) == 0 {
		return nil
	}
	digests := make(map[string]string, len(meta.ItemImageDigests))
	for name, digest := range meta.ItemImageDigests {
		if name != "" && digest != "" {
			digests[name] = digest
		}
	}
	if len(digests) == 0 {
		return nil
	}
	return digests
}

// UnsupportedImageFormats returns any entries from rp.ItemImageFormats() whose
// format is non-empty and not supported by this version of Vault.
func (rp RestorePoint) UnsupportedImageFormats() map[string]string {
	formats := rp.ItemImageFormats()
	if len(formats) == 0 {
		return nil
	}
	var unsupported map[string]string
	for name, format := range formats {
		if format != "" && !IsSupportedImageFormat(format) {
			if unsupported == nil {
				unsupported = make(map[string]string)
			}
			unsupported[name] = format
		}
	}
	return unsupported
}

// ValidateImageFormats checks rp.Metadata["item_image_formats"] for malformed
// structure (non-object JSON such as an array, string, or number, or non-string
// entry values) and unsupported container image format strings (#665).
//
// When itemName is non-empty, structural malformation of item_image_formats or
// a malformed/unsupported entry for itemName fails validation while unrelated
// items are ignored. When itemName is empty, every entry is checked in
// deterministic sorted order.
//
// Returns (badItem, badFormat, err) where badItem is "" for top-level
// structural malformation of item_image_formats, or the offending item name.
func (rp RestorePoint) ValidateImageFormats(itemName string) (badItem, badFormat string, err error) {
	trimmed := strings.TrimSpace(rp.Metadata)
	if trimmed == "" {
		return "", "", nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &top); err != nil {
		return "", "", nil
	}
	raw, present := top["item_image_formats"]
	if !present {
		return "", "", nil
	}
	rawTrimmed := strings.TrimSpace(string(raw))
	if rawTrimmed == "" || rawTrimmed == "null" {
		return "", "", nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return "", rawTrimmed, fmt.Errorf("malformed item_image_formats metadata")
	}
	validateEntry := func(name string, val json.RawMessage) (string, string, error) {
		valTrimmed := strings.TrimSpace(string(val))
		if valTrimmed == "" || valTrimmed == "null" {
			return "", "", nil
		}
		var format string
		if err := json.Unmarshal(val, &format); err != nil {
			return name, valTrimmed, fmt.Errorf("item %q declares malformed container image format %s", name, valTrimmed)
		}
		if !IsSupportedImageFormat(format) {
			return name, format, fmt.Errorf("item %q declares unsupported container image format %q", name, format)
		}
		return "", "", nil
	}
	if itemName != "" {
		val, ok := entries[itemName]
		if !ok {
			return "", "", nil
		}
		return validateEntry(itemName, val)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if bi, bf, vErr := validateEntry(name, entries[name]); vErr != nil {
			return bi, bf, vErr
		}
	}
	return "", "", nil
}

// Checksums returns the SHA-256 of each stored file, by item and file name. It
// is an error when any of them cannot be read.
func (rp RestorePoint) Checksums() (map[string]map[string]string, error) {
	if rp.Metadata == "" {
		return nil, nil
	}
	var meta struct {
		Checksums map[string]map[string]string `json:"checksums"`
	}
	if err := rp.decodeMetadata(&meta); err != nil {
		return nil, err
	}
	return meta.Checksums, nil
}

// ItemChecksums returns the SHA-256 of each stored file of one item, by file
// name, or nil when none are recorded. It leaves out those it cannot read.
func (rp RestorePoint) ItemChecksums(itemName string) map[string]string {
	var meta struct {
		Checksums map[string]any `json:"checksums"`
	}
	if rp.decodeMetadata(&meta) != nil {
		return nil
	}
	if _, ok := meta.Checksums[itemName].(map[string]any); !ok {
		return nil
	}
	return textEntries(meta.Checksums[itemName], true)
}

// FlashItem returns what a Flash Drive Backup covers. found is false when the
// Restore Point does not record it, as for one made before flash scopes.
func (rp RestorePoint) FlashItem(itemName string) (item FlashItem, found bool, err error) {
	if rp.Metadata == "" {
		return FlashItem{}, false, nil
	}
	var meta struct {
		Items map[string]FlashItem `json:"flash_items"`
	}
	if err := rp.decodeMetadata(&meta); err != nil {
		return FlashItem{}, false, err
	}
	item, found = meta.Items[itemName]
	return item, found, nil
}

// LocalVMCheckpoints returns the libvirt checkpoint of each VM. It is empty for
// a point that another server made, or may have made: checkpoints are named
// after the run, so this server can have another one of the same name.
func (rp RestorePoint) LocalVMCheckpoints() map[string]string {
	return rp.localNames("vm_checkpoints")
}

// LocalZFSSnapshots returns the snapshot of each ZFS item. It is empty for a
// point that another server made, or may have made.
func (rp RestorePoint) LocalZFSSnapshots() map[string]string {
	return rp.localNames("zfs_snapshots")
}

func (rp RestorePoint) localNames(key string) map[string]string {
	var meta map[string]any
	if rp.decodeMetadata(&meta) != nil || rp.SourceID != 0 || meta["imported"] == true || meta["replicated_from"] != nil {
		return nil
	}
	return textEntries(meta[key], false)
}

// Imported reports whether the Restore Point was imported from storage. known
// is false when its metadata cannot be read.
func (rp RestorePoint) Imported() (imported, known bool) {
	var meta struct {
		Imported bool `json:"imported"`
	}
	err := rp.decodeMetadata(&meta)
	return err == nil && meta.Imported, err == nil
}

// MadeElsewhere reports whether the Restore Point came from an import or from a
// Replication Source. What it and its Job say, such as the path of a folder, is
// then a claim of the backup.
func (rp RestorePoint) MadeElsewhere() bool {
	imported, _ := rp.Imported()
	return imported || rp.SourceID != 0
}

// ImportNote is what an import noted on a Restore Point for later imports of
// the same Job, which may complete it (#1014).
type ImportNote struct {
	Imported bool `json:"imported"`
	// ParentPath is the storage path of the parent the Restore Point needs.
	ParentPath string `json:"parent_storage_path"`
	// CreatedJob is true when an import created the Job.
	CreatedJob bool `json:"import_created_job"`
	// ManifestItems and ItemSizes are as in the manifest.json.
	ManifestItems []any          `json:"manifest_items"`
	ItemSizes     map[string]any `json:"item_sizes"`
}

// ImportNote returns the zero value for a Restore Point that was not imported.
func (rp RestorePoint) ImportNote() ImportNote {
	var note ImportNote
	if rp.decodeMetadata(&note) != nil || !note.Imported {
		return ImportNote{}
	}
	return note
}

// VerifiedDuringBackup returns whether the backup passed the check that a Job
// can make after it, or nil when that is not recorded.
func (rp RestorePoint) VerifiedDuringBackup() *bool {
	var meta struct {
		Verified *bool `json:"verified"`
	}
	if rp.decodeMetadata(&meta) != nil {
		return nil
	}
	return meta.Verified
}

// ItemCounts returns how many items were backed up and how many failed. A count
// that is not recorded, or not as a number, is 0.
func (rp RestorePoint) ItemCounts() (done, failed int) {
	var meta struct {
		Items       int `json:"items"`
		ItemsFailed int `json:"items_failed"`
	}
	_ = rp.decodeMetadata(&meta)
	return max(meta.Items, 0), max(meta.ItemsFailed, 0)
}

// FromAppdataBackup reports whether the metadata names the AppData Backup
// plugin as the source. Early imports recorded it nowhere else.
func (rp RestorePoint) FromAppdataBackup() bool {
	var meta map[string]any
	_ = rp.decodeMetadata(&meta)
	source, _ := meta["source"].(string)
	return strings.EqualFold(strings.TrimSpace(source), LegacySourceAppdataBackup)
}

// ItemReadFrom returns the time from which changes to an item may be missing in
// this Restore Point (#1131), and the earlier times of some of its volumes, by mount
// source. It is false for a Restore Point that does not say.
func (rp RestorePoint) ItemReadFrom(name string) (from time.Time, volumes map[string]string, ok bool) {
	var meta struct {
		Items   map[string]string            `json:"item_read_from"`
		Volumes map[string]map[string]string `json:"volumes_read_from"`
	}
	if json.Unmarshal([]byte(rp.Metadata), &meta) != nil {
		return time.Time{}, nil, false
	}
	from, err := time.Parse(time.RFC3339, meta.Items[name])
	return from, meta.Volumes[name], err == nil
}

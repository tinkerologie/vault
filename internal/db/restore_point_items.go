package db

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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

// BackedUpItems reports which item names a restore point actually contains,
// derived from the per-item membership recorded in its metadata when the
// backup ran (item_sizes for classic backups, item_manifests for dedup).
//
// The second return value reports whether membership is *known*: legacy
// restore points produced before this metadata existed (and malformed or
// empty metadata) return (nil, false). Callers should treat unknown
// membership permissively — e.g. fall back to whole-archive behaviour —
// rather than assuming the restore point is empty.
func (rp RestorePoint) BackedUpItems() (map[string]struct{}, bool) {
	if rp.Metadata == "" {
		return nil, false
	}
	var meta struct {
		ItemSizes     map[string]json.RawMessage `json:"item_sizes"`
		ItemManifests map[string]json.RawMessage `json:"item_manifests"`
	}
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		return nil, false
	}
	if len(meta.ItemSizes) == 0 && len(meta.ItemManifests) == 0 {
		return nil, false
	}
	items := make(map[string]struct{}, len(meta.ItemSizes)+len(meta.ItemManifests))
	for name := range meta.ItemSizes {
		items[name] = struct{}{}
	}
	for name := range meta.ItemManifests {
		items[name] = struct{}{}
	}
	return items, true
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

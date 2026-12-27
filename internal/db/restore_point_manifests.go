package db

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Every reader of a Restore Point's manifest IDs goes through this file, for
// the stored row as well as for the manifest.json of a run on storage.
//
// Each item's ID is recorded under "item_manifests". A point with one
// deduplicated item has it on the row too, and older points have it only
// there. An item with no entry, or an empty one, is a classic item. Any other
// value that is not 64 hex digits is an invalid ID.

// ManifestID has the underlying type of dedup.ID, which this package cannot
// import. A [32]byte assigns to either.
type ManifestID = [32]byte

// ErrInvalidItemManifest says that an item may be deduplicated, but that its
// manifest ID cannot be read.
var ErrInvalidItemManifest = errors.New("invalid deduplicated manifest metadata for the selected item")

// ManifestIDs are the manifest IDs that could be read.
type ManifestIDs struct {
	// Items has the ID of each deduplicated item.
	Items map[string]ManifestID
	// Row is the ID on the row, or nil. It names no item.
	Row *ManifestID
}

// All returns every distinct ID, sorted.
func (m ManifestIDs) All() []ManifestID {
	all := slices.Collect(maps.Values(m.Items))
	if m.Row != nil {
		all = append(all, *m.Row)
	}
	slices.SortFunc(all, func(a, b ManifestID) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(all)
}

// ManifestIDsError says that some manifest IDs could not be read.
type ManifestIDsError struct {
	// Items are the items whose own ID is invalid, sorted. When it is empty the
	// fault is not in one item's entry, and any item may be affected.
	Items []string
	// Unreadable is true when the metadata as a whole cannot be read. Such a
	// point may be a classic one.
	Unreadable bool
	reason     string
}

func (e *ManifestIDsError) Error() string { return e.reason }

// ManifestIDs returns every manifest ID the Restore Point records. The error is
// a *ManifestIDsError when one could not be read, and the result then holds
// the others. A caller that must not miss one, such as Garbage Collection, has
// to stop on the error.
func (rp RestorePoint) ManifestIDs() (ManifestIDs, error) {
	entries, _, err := storedItemManifests(rp.Metadata)
	if err == nil && rp.Metadata != "" {
		err = checkWholeMetadata(rp.Metadata)
	}
	ids, itemErr := readItemManifests(entries)
	if err == nil {
		err = itemErr
	}
	switch len(rp.ManifestID) {
	case 0:
	case len(ManifestID{}):
		row := ManifestID(rp.ManifestID)
		ids.Row = &row
	default:
		err = &ManifestIDsError{reason: fmt.Sprintf("manifest_id has %d bytes", len(rp.ManifestID))}
	}
	return ids, err
}

// SidecarManifestIDs is ManifestIDs for the decoded manifest.json of a run on
// storage, which has no row.
func SidecarManifestIDs(manifest map[string]any) (ManifestIDs, error) {
	value := manifest["item_manifests"]
	if value == nil {
		return ManifestIDs{}, nil // a classic run
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return ManifestIDs{}, fmt.Errorf("encode item_manifests: %w", err)
	}
	entries, err := decodeItemManifests(raw)
	if err != nil {
		return ManifestIDs{}, err
	}
	return readItemManifests(entries)
}

// ItemManifest returns the manifest ID that a restore of one item reads. found
// is false for a classic item. The error is ErrInvalidItemManifest when the
// item may be deduplicated but its ID cannot be read.
//
// The per-item entries win whenever they are present. The row's ID is also
// stored when a mixed point has one deduplicated item, so it cannot stand for
// an item they omit.
func (rp RestorePoint) ItemManifest(itemName string) (id ManifestID, found bool, err error) {
	entries, present, err := storedItemManifests(rp.Metadata)
	if err != nil {
		var fault *ManifestIDsError
		if errors.As(err, &fault) && fault.Unreadable && len(rp.ManifestID) == 0 {
			return ManifestID{}, false, nil // restored as a classic point
		}
		return ManifestID{}, false, ErrInvalidItemManifest
	}
	if present {
		raw, exists := entries[itemName]
		if !exists {
			return ManifestID{}, false, nil
		}
		id, found, ok := decodeManifestID(raw)
		if !ok {
			return ManifestID{}, false, ErrInvalidItemManifest
		}
		return id, found, nil
	}
	if len(rp.ManifestID) == 0 {
		return ManifestID{}, false, nil
	}
	if len(rp.ManifestID) != len(ManifestID{}) {
		return ManifestID{}, false, ErrInvalidItemManifest
	}
	// Older points may have only the row's ID. When the point also records its
	// members, the ID must belong to exactly this item.
	if items, known := rp.BackedUpItems(); known {
		if _, contains := items[itemName]; len(items) != 1 || !contains {
			return ManifestID{}, false, ErrInvalidItemManifest
		}
	}
	return ManifestID(rp.ManifestID), true, nil
}

// SidecarItemManifests returns the item_manifests of a decoded manifest.json as
// text, unchecked, to be stored in the metadata of an imported Restore Point.
// Empty placeholders and values that are not text are left out.
func SidecarItemManifests(manifest map[string]any) map[string]string {
	out := map[string]string{}
	entries, _ := manifest["item_manifests"].(map[string]any)
	for name, value := range entries {
		if text, ok := value.(string); ok && text != "" {
			out[name] = text
		}
	}
	return out
}

// RowManifestID returns the ID to store on the row of a Restore Point with
// these item_manifests: that of its only item, or nil.
func RowManifestID(itemManifests map[string]string) []byte {
	if len(itemManifests) != 1 {
		return nil
	}
	for _, text := range itemManifests {
		if id, ok := parseManifestID(text); ok {
			return id[:]
		}
	}
	return nil
}

// storedItemManifests returns the undecoded item_manifests entries, and whether
// the metadata has that key.
func storedItemManifests(metadata string) (entries map[string]json.RawMessage, present bool, err error) {
	if metadata == "" {
		return nil, false, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(metadata), &top); err != nil {
		return nil, false, unreadableMetadata(err)
	}
	raw, present := top["item_manifests"]
	if !present {
		return nil, false, nil
	}
	entries, err = decodeItemManifests(raw)
	return entries, true, err
}

func decodeItemManifests(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, &ManifestIDsError{reason: "item_manifests is not an object"}
	}
	return entries, nil
}

// checkWholeMetadata refuses metadata that is JSON but may still hide IDs: null,
// which no writer emits, and values that do not fit in Go's types.
func checkWholeMetadata(metadata string) error {
	var whole map[string]any
	if err := json.Unmarshal([]byte(metadata), &whole); err != nil {
		return unreadableMetadata(err)
	}
	if whole == nil {
		return unreadableMetadata(errors.New("it is null"))
	}
	return nil
}

func unreadableMetadata(err error) error {
	return &ManifestIDsError{Unreadable: true, reason: "unreadable metadata: " + err.Error()}
}

func readItemManifests(entries map[string]json.RawMessage) (ManifestIDs, error) {
	ids := ManifestIDs{Items: make(map[string]ManifestID, len(entries))}
	var invalid []string
	for name, raw := range entries {
		id, found, ok := decodeManifestID(raw)
		switch {
		case !ok:
			invalid = append(invalid, name)
		case found:
			ids.Items[name] = id
		}
	}
	if len(invalid) == 0 {
		return ids, nil
	}
	slices.Sort(invalid)
	return ids, &ManifestIDsError{Items: invalid, reason: "invalid manifest ID for item " + QuoteItemNames(invalid)}
}

// decodeManifestID reads one entry. ok is false for an invalid ID, and found is
// false for an empty placeholder.
func decodeManifestID(raw json.RawMessage) (id ManifestID, found, ok bool) {
	var text *string
	if json.Unmarshal(raw, &text) != nil || text == nil {
		return ManifestID{}, false, false
	}
	if *text == "" {
		return ManifestID{}, false, true
	}
	id, ok = parseManifestID(*text)
	return id, ok, ok
}

func parseManifestID(text string) (ManifestID, bool) {
	decoded, err := hex.DecodeString(text)
	if err != nil || len(decoded) != len(ManifestID{}) {
		return ManifestID{}, false
	}
	return ManifestID(decoded), true
}

// QuoteItemNames joins item names for a message.
func QuoteItemNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	return strings.Join(quoted, ", ")
}

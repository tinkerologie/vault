package runner

import (
	"errors"
	"fmt"
	"sort"

	"github.com/tinkerologie/vault/internal/db"
)

// ErrUnsupportedImageFormat is returned when a Backup Run manifest or
// catalogued Restore Point declares a container image format that this Vault
// binary does not understand (#665, #876).
var ErrUnsupportedImageFormat = errors.New("unsupported container image format")

// manifestImageMeta carries classic container image-format and digest metadata
// into writeManifest so conditional manifest versioning (v2 vs v3) and
// out-of-band import preserve each item's effective image format (#665, #876).
type manifestImageMeta struct {
	formats           map[string]string
	digests           map[string]string
	parentStoragePath string
}

// manifestVersionForRun selects manifest.json schema version 3 when a classic
// Backup Run includes at least one Digest-Only Container Backup, keeping
// archive-only and deduplicated runs at version 2 for downgrade compatibility.
func manifestVersionForRun(destDedup bool, formats map[string]string) int {
	if destDedup {
		return manifestVersionArchive
	}
	for _, format := range formats {
		if format == db.ImageFormatDigest {
			return manifestVersionDigestOnly
		}
	}
	return manifestVersionArchive
}

// manifestUnsupportedImageFormat validates item_image_formats in a decoded
// manifest.json map. Missing or null item_image_formats is accepted (legacy
// archive behavior). Any unrecognized format value or malformed structure
// returns an error wrapping ErrUnsupportedImageFormat with an upgrade hint.
func manifestUnsupportedImageFormat(m map[string]any) error {
	raw, exists := m["item_image_formats"]
	if !exists || raw == nil {
		return nil
	}
	entries, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%w: malformed item_image_formats metadata — upgrade Vault to import this backup", ErrUnsupportedImageFormat)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		val := entries[name]
		if val == nil {
			continue
		}
		format, ok := val.(string)
		if !ok {
			return fmt.Errorf("%w: item %q declares malformed image format %v — upgrade Vault to import this backup", ErrUnsupportedImageFormat, name, val)
		}
		if !db.IsSupportedImageFormat(format) {
			return fmt.Errorf("%w: item %q declares %q — upgrade Vault to import this backup", ErrUnsupportedImageFormat, name, format)
		}
	}
	return nil
}

// extractManifestStringMap copies a non-empty string map from a decoded
// manifest.json object, ignoring empty keys or values.
func extractManifestStringMap(m map[string]any, key string) map[string]string {
	raw, exists := m[key]
	if !exists || raw == nil {
		return nil
	}
	entries, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	var out map[string]string
	for k, v := range entries {
		s, ok := v.(string)
		if !ok || k == "" || s == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(entries))
		}
		out[k] = s
	}
	return out
}

// checkRestorePointImageFormatSupported verifies that rp.Metadata does not
// declare a malformed or unsupported container image format for itemName (or
// for any item when itemName is empty). Callers invoke this before any storage
// download, staging, Docker API call, or filesystem write (#665, #876).
func checkRestorePointImageFormatSupported(rp db.RestorePoint, itemName string) error {
	badItem, badFormat, err := rp.ValidateImageFormats(itemName)
	if err == nil {
		return nil
	}
	if badItem == "" {
		return fmt.Errorf("%w: restore point %d has malformed item_image_formats metadata — upgrade Vault to restore this backup", ErrUnsupportedImageFormat, rp.ID)
	}
	return fmt.Errorf("%w: cannot restore %q from restore point %d: container image format %q is not supported by this daemon — upgrade Vault to restore this backup", ErrUnsupportedImageFormat, badItem, rp.ID, badFormat)
}

// checkChainImageFormatSupported validates every step in a Backup Chain before
// any step is downloaded or staged.
func checkChainImageFormatSupported(chain []db.RestorePoint, itemName string) error {
	for _, step := range chain {
		if err := checkRestorePointImageFormatSupported(step, itemName); err != nil {
			return err
		}
	}
	return nil
}

// manifestHasClassicItems reports whether a Backup Run captured at least one
// non-deduplicated (classic) item whose incremental/differential chain depends
// on parent links (for example classic containers, folders, or VMs on a
// deduplicated Destination).
func manifestHasClassicItems(items []db.JobItem, itemManifests map[string]string) bool {
	if len(itemManifests) == 0 {
		return true
	}
	for _, it := range items {
		if it.ItemName != "" && itemManifests[it.ItemName] == "" {
			return true
		}
	}
	return false
}

// importedManifestHasClassicItems reports whether an imported manifest.json
// includes at least one classic (non-deduplicated) item that requires parent
// chain links on import. Purely deduplicated snapshots (every item covered by
// item_manifests) are self-contained and remain parentless on import (#665).
func importedManifestHasClassicItems(b map[string]any, itemManifests map[string]string) bool {
	if len(itemManifests) == 0 {
		return true
	}
	if rawItems, ok := b["items"].([]any); ok {
		for _, raw := range rawItems {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if name, _ := m["name"].(string); name != "" && itemManifests[name] == "" {
				return true
			}
		}
	}
	if sizes, ok := b["item_sizes"].(map[string]any); ok {
		for name := range sizes {
			if name != "" && itemManifests[name] == "" {
				return true
			}
		}
	}
	return false
}

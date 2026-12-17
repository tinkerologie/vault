package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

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
	formats map[string]string
	digests map[string]string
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
	trimmed := strings.TrimSpace(rp.Metadata)
	if trimmed == "" {
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &top); err == nil {
		if raw, present := top["item_image_formats"]; present {
			rawTrimmed := strings.TrimSpace(string(raw))
			if rawTrimmed != "" && rawTrimmed != "null" {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
					return fmt.Errorf("%w: restore point %d has malformed item_image_formats metadata — upgrade Vault to restore this backup", ErrUnsupportedImageFormat, rp.ID)
				}
			}
		}
	}
	unsupported := rp.UnsupportedImageFormats()
	if len(unsupported) == 0 {
		return nil
	}
	if itemName != "" {
		if format, bad := unsupported[itemName]; bad {
			return fmt.Errorf("%w: cannot restore %q from restore point %d: container image format %q is not supported by this daemon — upgrade Vault to restore this backup", ErrUnsupportedImageFormat, itemName, rp.ID, format)
		}
		return nil
	}
	names := make([]string, 0, len(unsupported))
	for name := range unsupported {
		names = append(names, name)
	}
	sort.Strings(names)
	first := names[0]
	return fmt.Errorf("%w: cannot restore %q from restore point %d: container image format %q is not supported by this daemon — upgrade Vault to restore this backup", ErrUnsupportedImageFormat, first, rp.ID, unsupported[first])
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

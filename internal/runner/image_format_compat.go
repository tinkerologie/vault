package runner

import (
	"errors"
	"fmt"

	"github.com/tinkerologie/vault/internal/db"
)

// ErrUnsupportedImageFormat is returned when a Backup Run manifest or
// catalogued Restore Point declares a container image format that this Vault
// binary does not understand (#665, #876).
var ErrUnsupportedImageFormat = errors.New("unsupported container image format")

// manifestUnsupportedImageFormat checks the container image formats of a decoded
// manifest.json. One that this Vault does not know, or cannot read, gives an
// error wrapping ErrUnsupportedImageFormat with an upgrade hint.
func manifestUnsupportedImageFormat(m map[string]any) error {
	badItem, badFormat, err := db.ManifestImageFormatError(m)
	if err == nil {
		return nil
	}
	if badItem == "" {
		return fmt.Errorf("%w: malformed item_image_formats metadata — upgrade Vault to import this backup", ErrUnsupportedImageFormat)
	}
	return fmt.Errorf("%w: item %q declares %q — upgrade Vault to import this backup", ErrUnsupportedImageFormat, badItem, badFormat)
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

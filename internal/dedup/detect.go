package dedup

import (
	"context"
	"fmt"

	"github.com/tinkerologie/vault/internal/storage"
)

// DetectRepository reports whether the storage behind a holds a deduplicated
// repository. It checks for _vault/repo.json, the header InitRepo writes before
// any pack or index and never overwrites, so its presence alone marks
// deduplicated storage; database snapshots and classic backups never create
// it. The check is a single Stat, so it writes nothing.
//
// A missing header means classic or empty storage and returns false. Any other
// failure, such as a permission or network error, returns an error: the
// caller must not guess.
func DetectRepository(ctx context.Context, a storage.Adapter) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	info, err := a.Stat(repoConfigPath)
	if storage.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("dedup: check for %s: %w", repoConfigPath, err)
	}
	return !info.IsDir, nil
}

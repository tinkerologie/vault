package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tinkerologie/vault/internal/snapresume"
)

var (
	_ = parseChangedSince
	_ = pathChangedSince
	_ = filterChangedDomainDisks
)

var errPathChanged = errors.New("path changed since reference")

// flashClockStep is how far a file time on the flash drive (FAT) can be behind the
// moment of the write.
const flashClockStep = 2 * time.Second

func parseChangedSince(settings map[string]any) (time.Time, bool) {
	if settings == nil {
		return time.Time{}, false
	}

	value, ok := settings["changed_since"].(string)
	if !ok || value == "" {
		return time.Time{}, false
	}

	changedSince, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}

	return changedSince, true
}

// SettingVolumesChangedSince is the BackupItem.Settings key with an earlier
// reference time (RFC 3339) for some volumes of a container, by mount source: those
// that the parent run checked before it stopped the container (#1131).
const SettingVolumesChangedSince = "volumes_changed_since"

// volumeSince returns the reference time of each volume, by mount source: since, or
// an earlier one from SettingVolumesChangedSince.
func volumeSince(settings map[string]any, since time.Time) func(source string) time.Time {
	earlier, _ := settings[SettingVolumesChangedSince].(map[string]string)
	return func(source string) time.Time {
		if t, err := time.Parse(time.RFC3339, earlier[source]); err == nil && t.Before(since) {
			return t
		}
		return since
	}
}

func pathChangedSince(ctx context.Context, path string, changedSince time.Time) (bool, error) {
	return pathChangedSinceWithPrev(ctx, path, changedSince, nil)
}

// pathChangedSinceWithPrev is pathChangedSince plus a prevPaths set of paths
// recorded in the parent restore point's effective listing for this tree. A
// regular file whose mtime predates changedSince but is ABSENT from prevPaths
// is a NEW file copied in with a stale timestamp, so the path is reported
// changed instead of skipped (issue #320). So is a file that replaced a link,
// or a link that replaced a file (see parentHolds), and anything whose mode or
// owner changed (see accessChanged). A nil prevPaths preserves the
// mtime-only behaviour of pathChangedSince. Non-directory roots and symlinks
// keep their existing mtime-only handling; prevPaths only affects the
// directory walk.
func pathChangedSinceWithPrev(ctx context.Context, path string, changedSince time.Time, prevPaths map[string]struct{}) (bool, error) {
	return walkChangedSince(ctx, path, changedSince, prevPaths, func(string, os.FileInfo) {})
}

// walkChangedSince is pathChangedSinceWithPrev that also shows visit every
// entry below a directory, by its relative path. It stops at the first change,
// so visit has seen the whole tree only when the path is unchanged.
func walkChangedSince(ctx context.Context, path string, changedSince time.Time, prevPaths map[string]struct{}, visit func(rel string, info os.FileInfo)) (bool, error) {
	if changedSince.IsZero() {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	info, err := os.Lstat(path)
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}

	if !info.IsDir() {
		return info.ModTime().After(changedSince), nil
	}

	if info.ModTime().After(changedSince) {
		return true, nil
	}

	err = filepath.Walk(path, func(current string, walkInfo os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Honour cancellation between files so a large unchanged tree does
		// not block backup cancellation (issue #251).
		if err := ctx.Err(); err != nil {
			return err
		}
		// A leftover Snapshot-and-Resume btrfs snapshot is not data.
		if walkInfo.IsDir() && current != path && snapresume.IsVaultSnapshotName(walkInfo.Name()) {
			return filepath.SkipDir
		}
		if walkInfo.ModTime().After(changedSince) {
			return errPathChanged
		}
		// A file that predates changedSince is normally unchanged — unless it
		// is absent from the parent's listing, in which case it is NEW with a
		// stale timestamp (issue #320). Directories keep their mtime as the
		// signal, matching pathChangedSince.
		rel, relErr := filepath.Rel(path, current)
		if relErr != nil {
			return nil
		}
		if accessChanged(prevPaths, rel, walkInfo) {
			return errPathChanged
		}
		if rel == "." {
			return nil
		}
		if !walkInfo.IsDir() && prevPaths != nil && !parentHolds(prevPaths, rel, walkInfo) {
			return errPathChanged
		}
		visit(rel, walkInfo)
		return nil
	})
	if errors.Is(err, errPathChanged) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("walk %s: %w", path, err)
	}

	return false, nil
}

func filterChangedDomainDisks(ctx context.Context, disks []domainDisk, changedSince time.Time) ([]domainDisk, error) {
	if changedSince.IsZero() {
		copied := make([]domainDisk, len(disks))
		copy(copied, disks)
		return copied, nil
	}

	changed := make([]domainDisk, 0, len(disks))
	for _, disk := range disks {
		diskChanged, err := pathChangedSince(ctx, disk.Path, changedSince)
		if err != nil {
			return nil, fmt.Errorf("checking disk %s changes: %w", disk.Path, err)
		}
		if diskChanged {
			changed = append(changed, disk)
		}
	}

	return changed, nil
}

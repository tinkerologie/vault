package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/safepath"
)

var _ = normalizeVMRestorePlan

type pathFromOtherServerKey struct{}

// WithPathFromOtherServer marks the restore of a backup that this server did not
// make (db.RestorePoint.MadeElsewhere). The folder path of its Job is a claim of
// the backup, so it gets the policy of CheckOtherServerFolderTarget.
func WithPathFromOtherServer(ctx context.Context) context.Context {
	return context.WithValue(ctx, pathFromOtherServerKey{}, true)
}

// importedOnBootDriveError keeps the code of the error that it wraps, whose text is
// about Flash Drive Backups.
type importedOnBootDriveError struct{ error }

func (importedOnBootDriveError) Error() string {
	return "a folder of an imported or replicated backup is never restored to the boot drive (/boot): restore it to a folder under /mnt and copy the files from there"
}

func (e importedOnBootDriveError) Unwrap() error { return e.error }

// CheckOtherServerFolderTarget allows only what a typed destination may be, and
// never the boot drive, which holds files that run as root at the next start.
func CheckOtherServerFolderTarget(target string) error {
	if err := flash.CheckRestoreTarget(target); errors.Is(err, flash.ErrUnresolvedTarget) {
		return fmt.Errorf("a folder of an imported or replicated backup: %w", err)
	} else if err != nil {
		return importedOnBootDriveError{err}
	}
	if _, err := safepath.CheckCustomRestoreDestination(target); err != nil {
		return fmt.Errorf("a folder of an imported or replicated backup: %w", err)
	}
	return nil
}

// ResolveFolderRestoreTarget checks the folder restore policy and resolves
// the current location without creating any filesystem entries.
func ResolveFolderRestoreTarget(target string, original bool) (string, error) {
	if !restorePathSafe(target) {
		return "", fmt.Errorf("suspicious restore destination %q", target)
	}
	check := safepath.CheckCustomRestoreDestination
	if original {
		check = safepath.CheckFolderLocation
	}
	if _, err := check(target); err != nil {
		return "", err
	}
	return normalizeRestorePath(target)
}

func normalizeRestorePath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("invalid restore path %q: path is required", path)
	}
	if slices.Contains(strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return "", fmt.Errorf("invalid restore path %q: path traversal components not allowed", path)
	}

	normalizedPath, err := safepath.NormalizeAbsoluteUnderRoots(trimmed, safepath.RestoreAllowedRoots())
	if err != nil {
		// If path was already resolved (e.g. /var -> /private/var on macOS),
		// it may not match the un-evaluated roots in restoreAllowedRoots.
		// Check if resolving its path puts it within approved roots.
		cleanPath := filepath.Clean(trimmed)
		if filepath.IsAbs(cleanPath) {
			if resolved, rErr := resolveRestorePath(cleanPath); rErr == nil {
				allowed, aErr := restorePathWithinAllowedRoots(resolved)
				if aErr != nil {
					return "", fmt.Errorf("invalid restore path %q: %w", path, aErr)
				}
				if allowed {
					return resolved, nil
				}
			}
		}
		return "", fmt.Errorf("invalid restore path %q: %w", path, err)
	}

	resolvedPath, err := resolveRestorePath(normalizedPath)
	if err != nil {
		return "", fmt.Errorf("invalid restore path %q: %w", path, err)
	}

	allowed, err := restorePathWithinAllowedRoots(resolvedPath)
	if err != nil {
		return "", fmt.Errorf("invalid restore path %q: %w", path, err)
	}
	if !allowed {
		return "", fmt.Errorf("invalid restore path %q: path must stay within approved roots", path)
	}

	return resolvedPath, nil
}

func normalizeContainerRestoreDestination(destination string) (string, error) {
	if destination == "" {
		return "", nil
	}
	resolved, err := normalizeRestorePath(destination)
	if err != nil {
		return "", err
	}
	if _, err := safepath.CheckCustomRestoreDestination(destination); err != nil {
		return "", err
	}
	return resolved, nil
}

func normalizeRestoreComponent(name string) (string, error) {
	normalizedName, err := safepath.NormalizeComponent(name)
	if err != nil {
		return "", fmt.Errorf("invalid restore name %q: %w", name, err)
	}
	return normalizedName, nil
}

// volumeRestoreTarget resolves where a restored volume's data must land.
// With no custom destination the data goes back to the original source.
// With one, it goes to restoreDest/<component> where component is the named
// volume's name or the base of the bind source — matching the bind rewrite
// recreateAndStartContainer applies, so data and recreated container agree.
// keepsHostBindSource reports whether a restore to a custom destination keeps
// a bind mount's original host source in the recreated container. Protected
// host system paths (/etc/localtime, /var/run/docker.sock, /, ...) are never
// backed up (#742), so moving them under the destination would hand the
// container an empty copy, and a source such as / has no name to move (#754).
// Docker named-volume data (/var/lib/docker/volumes/<name>/_data) is backed
// up even through a bind, so it still moves. Only the container's
// configuration keeps the source; restored data is still written under the
// destination by volumeRestoreTarget.
func keepsHostBindSource(restoreDest, mountType, source string) bool {
	return restoreDest != "" && mountType == "bind" && filepath.IsAbs(source) && filepath.Clean(source) == source &&
		safepath.IsProtectedSystemPath(source) && !safepath.IsDockerVolumeData(source)
}

func volumeRestoreTarget(restoreDest, mountType, name, source string) (string, error) {
	if restoreDest == "" {
		return source, nil
	}
	component := filepath.Base(source)
	if mountType == "volume" && name != "" {
		component = name
	}
	volumeName, err := normalizeRestoreComponent(component)
	if err != nil {
		return "", err
	}
	return filepath.Join(restoreDest, volumeName), nil
}

func joinArchiveTarget(destDir, entryName string) (string, error) {
	targetPath, err := safepath.JoinEntry(destDir, filepath.FromSlash(entryName), false)
	if err != nil {
		return "", fmt.Errorf("invalid archive entry %q: %w", entryName, err)
	}
	return targetPath, nil
}

// resolveWithinBase resolves symlinks in the parent directory of target and
// verifies the resulting path stays within destDir. This prevents
// previously-extracted symlinks from redirecting later entries outside the
// extraction root (CWE-22 / go/unsafe-unzip-symlink).
func resolveWithinBase(destDir, target string) error {
	// Resolve the base directory itself to handle platform symlinks (e.g.
	// /var -> /private/var on macOS).
	resolvedDest, err := evalExistingPrefix(destDir)
	if err != nil {
		return fmt.Errorf("resolving dest dir: %w", err)
	}
	cleanDest := filepath.Clean(resolvedDest)

	// Resolve symlinks in the parent directory (which should already exist
	// or be about to be created). Walk up to find the deepest existing
	// ancestor so EvalSymlinks succeeds.
	parent := filepath.Dir(target)
	resolvedParent, err := evalExistingPrefix(parent)
	if err != nil {
		return fmt.Errorf("resolving parent of %s: %w", target, err)
	}

	// Reattach any trailing components that didn't exist yet.
	suffix, err := filepath.Rel(parent, target)
	if err != nil {
		return fmt.Errorf("computing relative suffix: %w", err)
	}
	resolved := filepath.Join(resolvedParent, suffix)

	if !strings.HasPrefix(resolved, cleanDest+string(filepath.Separator)) && resolved != cleanDest {
		return fmt.Errorf("path %s resolves to %s which is outside %s", target, resolved, cleanDest)
	}
	return nil
}

// resolveSymlinkTarget validates that a symlink's effective destination stays
// within destDir after resolving any previously-extracted symlinks.
//
// Absolute link targets are recreated verbatim rather than rejected. A volume
// archive is a snapshot of a container's filesystem, so an absolute target is
// resolved against the CONTAINER's root, not the host's — /var/lib/mysql/x
// inside a volume mounted at /var/lib/mysql points back into that same volume
// once the container runs again. Rewriting or dropping such a link corrupts
// the restore, and rejecting it aborts the whole extraction: that is why a
// full classic restore of images like mysql used to fail outright.
//
// Creating the link is safe because nothing is ever written THROUGH it: every
// archive entry is passed to resolveWithinBase first, which resolves the real
// parent chain on disk, so a later entry addressed via an absolute link lands
// outside destDir and is rejected there. The link itself is inert on the host.
func resolveSymlinkTarget(destDir, symlinkPath, linkTarget string) error {
	if !dedup.UsableLinkTarget(linkTarget) {
		return fmt.Errorf("symlink %s has no usable target", symlinkPath)
	}
	resolvedDest, err := evalExistingPrefix(destDir)
	if err != nil {
		return fmt.Errorf("resolving dest dir: %w", err)
	}
	cleanDest := filepath.Clean(resolvedDest)

	if filepath.IsAbs(linkTarget) {
		return nil
	}

	// Resolve the symlink's parent directory (which must exist on disk)
	// and then walk linkTarget component-by-component so that ".." is
	// applied after resolving intermediate symlinks, not before.
	resolvedParent, err := evalExistingPrefix(filepath.Dir(symlinkPath))
	if err != nil {
		return fmt.Errorf("resolving symlink parent of %s: %w", symlinkPath, err)
	}

	resolved, err := walkPathComponents(resolvedParent, linkTarget)
	if err != nil {
		return fmt.Errorf("resolving symlink target of %s: %w", symlinkPath, err)
	}

	if !strings.HasPrefix(resolved, cleanDest+string(filepath.Separator)) && resolved != cleanDest {
		return fmt.Errorf("symlink %s target %q resolves to %s which escapes %s", symlinkPath, linkTarget, resolved, cleanDest)
	}
	return nil
}

// walkPathComponents resolves a relative path against a base directory
// component by component. Unlike filepath.Join (which calls Clean and
// collapses ".." syntactically), this function resolves symlinks at each
// step before handling ".." so that the real filesystem structure is followed.
func walkPathComponents(base, relPath string) (string, error) {
	current := base
	parts := strings.SplitSeq(filepath.ToSlash(relPath), "/")
	for part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			// Resolve symlinks in current before going to parent, so
			// that symlink → ".." chains are handled correctly.
			resolved, err := evalExistingPrefix(current)
			if err != nil {
				return "", err
			}
			current = filepath.Dir(resolved)
		default:
			current = filepath.Join(current, part)
			// If the component exists and is a symlink, resolve it.
			resolved, err := evalExistingPrefix(current)
			if err != nil {
				return "", err
			}
			current = resolved
		}
	}
	return filepath.Clean(current), nil
}

// evalExistingPrefix resolves symlinks for the longest existing prefix of a
// path and appends any remaining non-existent components.
func evalExistingPrefix(path string) (string, error) {
	clean := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(clean)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	parent := filepath.Dir(clean)
	if parent == clean {
		return "", err
	}

	resolvedParent, err := evalExistingPrefix(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(clean)), nil
}

func normalizeVMRestorePlan(plan *vmRestorePlan) error {
	for i := range plan.Disks {
		backupFile, err := normalizeRestoreComponent(plan.Disks[i].BackupFile)
		if err != nil {
			return err
		}
		plan.Disks[i].BackupFile = backupFile

		targetPath, err := normalizeVMDiskTarget(plan.Disks[i].TargetPath)
		if err != nil {
			return err
		}
		plan.Disks[i].TargetPath = targetPath
	}

	if plan.NVRAMBackupFile != "" {
		backupFile, err := normalizeRestoreComponent(plan.NVRAMBackupFile)
		if err != nil {
			return err
		}
		plan.NVRAMBackupFile = backupFile
	}
	if plan.NVRAMTargetPath != "" {
		targetPath, err := normalizeVMNVRAMTarget(plan.NVRAMTargetPath)
		if err != nil {
			return err
		}
		plan.NVRAMTargetPath = targetPath
	}

	return nil
}

// normalizeVMDiskTarget applies the VM disk policy, then the general restore
// normalization. Used when the plan is validated and again before each write.
func normalizeVMDiskTarget(path string) (string, error) {
	if _, err := safepath.CheckVMDiskTarget(path); err != nil {
		return "", err
	}
	return normalizeRestorePath(path)
}

// normalizeVMNVRAMTarget is normalizeVMDiskTarget for the NVRAM file.
func normalizeVMNVRAMTarget(path string) (string, error) {
	if _, err := safepath.CheckVMNVRAMTarget(path); err != nil {
		return "", err
	}
	return normalizeRestorePath(path)
}

func resolveRestorePath(path string) (string, error) {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("resolving absolute path: %w", err)
	}

	resolvedPath, err := evalRestoreSymlinks(absPath)
	if err != nil {
		return "", fmt.Errorf("resolving symlinks: %w", err)
	}

	return filepath.Clean(resolvedPath), nil
}

func evalRestoreSymlinks(path string) (string, error) {
	cleanPath := filepath.Clean(path)
	resolvedPath, err := filepath.EvalSymlinks(cleanPath)
	if err == nil {
		return resolvedPath, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	parent := filepath.Dir(cleanPath)
	if parent == cleanPath {
		return "", err
	}

	resolvedParent, err := evalRestoreSymlinks(parent)
	if err != nil {
		return "", err
	}

	return filepath.Join(resolvedParent, filepath.Base(cleanPath)), nil
}

func restorePathWithinAllowedRoots(path string) (bool, error) {
	cleanPath := filepath.Clean(path)
	for _, root := range safepath.RestoreAllowedRoots() {
		resolvedRoot, err := resolveRestorePath(filepath.Clean(root))
		if err != nil {
			return false, fmt.Errorf("resolving restore root %q: %w", root, err)
		}

		if cleanPath == resolvedRoot || strings.HasPrefix(cleanPath, resolvedRoot+string(filepath.Separator)) {
			return true, nil
		}
	}

	return false, nil
}

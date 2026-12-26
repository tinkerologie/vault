package safepath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

var restoreAllowedRoots = []string{"/mnt", "/boot", "/tmp", "/etc", "/opt", "/usr/local", "/var", "/home", "/private/var", "/private/tmp"}

// RestoreAllowedRoots returns a defensive copy of the authorized top-level root directories for restore operations.
func RestoreAllowedRoots() []string {
	return append([]string(nil), restoreAllowedRoots...)
}

// NormalizeRelative cleans an untrusted relative path and rejects paths that
// escape their eventual base directory.
func NormalizeRelative(path string, allowRoot bool) (string, error) {
	return NormalizeEntry(strings.TrimSpace(path), allowRoot)
}

// NormalizeEntry is NormalizeRelative for the name of an existing file, such
// as an entry of a backup. Spaces at its start or end are part of the name, so
// they are kept (#1033). Configured paths use NormalizeRelative.
func NormalizeEntry(path string, allowRoot bool) (string, error) {
	if path == "" {
		if allowRoot {
			return ".", nil
		}
		return "", fmt.Errorf("path is required")
	}

	if !filepath.IsLocal(path) {
		return "", fmt.Errorf("path must stay within the configured base directory")
	}

	rel := filepath.Clean(path)
	if rel == "." {
		if allowRoot {
			return rel, nil
		}
		return "", fmt.Errorf("path must not point to the root")
	}
	return rel, nil
}

// JoinUnderBase joins an untrusted relative path to a trusted base directory.
func JoinUnderBase(basePath, path string, allowRoot bool) (string, error) {
	rel, err := NormalizeRelative(path, allowRoot)
	if err != nil {
		return "", err
	}
	if rel == "." {
		return filepath.Clean(basePath), nil
	}
	return filepath.Join(filepath.Clean(basePath), rel), nil
}

// JoinEntry is JoinUnderBase for the name of an existing file (see
// NormalizeEntry).
func JoinEntry(basePath, name string, allowRoot bool) (string, error) {
	rel, err := NormalizeEntry(name, allowRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Clean(basePath), rel), nil
}

// JoinRemote is JoinUnderBase for a POSIX path on a remote server (SFTP).
// It always joins with '/', so a client running on Windows still sends the
// server Unix paths (issue #313). As with JoinUnderBase, a backslash is a
// separator only on Windows, where Vault's own paths may contain one; on
// other platforms it stays a literal filename character. On Unix the result
// is identical to JoinUnderBase.
func JoinRemote(basePath, p string, allowRoot bool) (string, error) {
	base := path.Clean(filepath.ToSlash(basePath))
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		if allowRoot {
			return base, nil
		}
		return "", fmt.Errorf("path is required")
	}
	rel := path.Clean(filepath.ToSlash(trimmed))
	if path.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("path must stay within the configured base directory")
	}
	if rel == "." {
		if allowRoot {
			return base, nil
		}
		return "", fmt.Errorf("path must not point to the root")
	}
	return path.Join(base, rel), nil
}

// NormalizeAbsoluteUnderRoots validates an absolute path against a fixed set of
// trusted root directories and returns the normalized path anchored to one of
// those roots.
func NormalizeAbsoluteUnderRoots(path string, roots []string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("path is required")
	}

	cleaned := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("path must be absolute")
	}

	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		rel, err := filepath.Rel(cleanRoot, cleaned)
		if err != nil {
			continue
		}
		if rel == "." {
			return cleanRoot, nil
		}
		if filepath.IsLocal(rel) {
			return filepath.Join(cleanRoot, rel), nil
		}
	}

	return "", fmt.Errorf("path must stay within approved roots")
}

// NormalizeComponent validates a single filename component.
func NormalizeComponent(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("name is required")
	}
	if strings.ContainsAny(trimmed, `/\`) {
		return "", fmt.Errorf("name must not contain path separators")
	}
	if trimmed == "." || trimmed != filepath.Base(trimmed) || !filepath.IsLocal(trimmed) {
		return "", fmt.Errorf("name must be a single local path component")
	}
	return trimmed, nil
}

// protectedStorageTrees are host directories that must never hold, or sit
// beneath, a local storage destination: the destination and everything
// below it would be exposed to Vault's recursive cleanup. Issue #514: a
// destination that resolved to /usr/local/emhttp let "Delete Storage &
// Files" erase the Unraid WebGUI.
var protectedStorageTrees = []string{
	"/bin",
	"/boot",
	"/dev",
	"/etc",
	"/lib",
	"/lib32",
	"/lib64",
	"/libx32",
	"/proc",
	"/root",
	"/run",
	"/sbin",
	"/sys",
	"/usr",
	"/var/cache",
	"/var/lib",
	"/var/local",
	"/var/log",
	"/var/run",
	"/var/spool",
}

// sharedStorageParents are directories that may contain a destination but
// must not be one: each holds unrelated user data or other mounts side by
// side, so it is rejected only as the destination itself.
var sharedStorageParents = []string{
	"/home",
	"/media",
	"/mnt",
	"/mnt/addons",
	"/mnt/disks",
	"/mnt/remotes",
	"/mnt/rootshare",
	"/mnt/user",
	"/mnt/user0",
	"/opt",
	"/private",
	"/private/tmp",
	"/private/var",
	"/srv",
	"/tmp",
}

// ValidateLocalStorageRoot checks that path is a safe root for a local
// storage destination and returns it cleaned. It rejects empty and relative
// paths (they resolve against the daemon's working directory), protected
// system trees and their ancestors (including "/"), and shared parents such
// as /mnt/user. The check runs on the path as written and again on its
// symlink-resolved form, so a symlink cannot smuggle a protected target in.
func ValidateLocalStorageRoot(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", fmt.Errorf("storage path is required")
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("storage path %q must be an absolute path", trimmed)
	}
	cleaned := filepath.Clean(trimmed)
	if err := checkStorageRoot(p, cleaned); err != nil {
		return "", err
	}
	resolved, err := FollowLinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("storage path %q cannot be resolved: %w", cleaned, err)
	}
	if resolved != cleaned {
		if err := checkStorageRoot(p, resolved); err != nil {
			return "", err
		}
	}
	return cleaned, nil
}

// checkStorageRoot applies the protected-tree and shared-parent rules to one
// clean absolute path. original is the caller's input, quoted in errors.
func checkStorageRoot(original, p string) error {
	p = canonicalAlias(p)
	for _, tree := range protectedStorageTrees {
		if p == tree || isStrictDescendantPath(tree, p) || isStrictDescendantPath(p, tree) {
			return fmt.Errorf("storage path %q is a protected system location; choose a dedicated backup directory such as /mnt/user/backups/vault", strings.TrimSpace(original))
		}
	}
	for _, parent := range sharedStorageParents {
		if p == parent {
			return fmt.Errorf("storage path %q is a shared parent directory; choose a dedicated subdirectory such as %s", strings.TrimSpace(original), filepath.Join(parent, "vault-backups"))
		}
	}
	return nil
}

// isStrictDescendantPath reports whether child lies strictly below parent.
// Both must be clean absolute paths.
func isStrictDescendantPath(parent, child string) bool {
	if parent == string(filepath.Separator) {
		return child != parent && strings.HasPrefix(child, parent)
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// maxLinks bounds the symlinks FollowLinks resolves, like the kernel's ELOOP
// limit, so a loop fails closed.
const maxLinks = 40

// ResolveExistingPrefix resolves every symlink in p (including dangling links),
// keeps the part that does not exist yet, and maps macOS /private aliases to
// their short form. Any error other than "does not exist" fails closed.
func ResolveExistingPrefix(p string) (string, error) {
	resolved, err := FollowLinks(p)
	if err != nil {
		return "", err
	}
	return canonicalAlias(resolved), nil
}

// FollowLinks resolves every symlink in p, component by component, and keeps
// the part that does not exist yet. Unlike filepath.EvalSymlinks it also
// follows dangling links and applies ".." after link resolution rather than
// lexically beforehand. Any error other than "does not exist" fails closed,
// and chains longer than maxLinks return an error.
func FollowLinks(p string) (string, error) {
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = wd + string(filepath.Separator) + p
	}
	vol := filepath.VolumeName(p)
	rootDir := vol + string(filepath.Separator)
	rootFS, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = rootFS.Close() }()

	resolved := rootDir
	rest := splitPath(p[len(vol):])
	links := 0
	missingDepth := 0
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		if part == ".." {
			resolved = filepath.Dir(resolved)
			if missingDepth > 0 {
				missingDepth--
			}
			continue
		}
		next := filepath.Join(resolved, part)
		if missingDepth > 0 {
			resolved = next
			missingDepth++
			continue
		}
		relNext, relErr := filepath.Rel(rootDir, next)
		if relErr != nil || !filepath.IsLocal(relNext) {
			return "", fmt.Errorf("path component %q escapes volume root", part)
		}
		info, err := rootFS.Lstat(relNext)
		if errors.Is(err, fs.ErrNotExist) {
			resolved = next
			missingDepth = 1
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("more than %d symbolic links in %q", maxLinks, p)
		}
		target, err := rootFS.Readlink(relNext)
		if err != nil {
			return "", err
		}
		// Apply ".." components after preceding links rather than cleaning
		// lexically. A relative target continues from the link's already-
		// resolved parent directory.
		if filepath.IsAbs(target) {
			targetVol := filepath.VolumeName(target)
			if newRoot := targetVol + string(filepath.Separator); newRoot != rootDir {
				_ = rootFS.Close()
				rootFS, err = os.OpenRoot(newRoot)
				if err != nil {
					return "", err
				}
				rootDir = newRoot
			}
			resolved = rootDir
			rest = append(splitPath(target[len(targetVol):]), rest...)
		} else {
			rest = append(splitPath(target), rest...)
		}
	}
	return resolved, nil
}

// splitPath returns the non-empty, non-"." path components of p, keeping ".."
// for FollowLinks to apply after resolving preceding symlinks.
func splitPath(p string) []string {
	var parts []string
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return parts
}

// NormalizeRestorePointPath validates a restore point's storage path: a
// relative, slash-separated path of at least two components
// (<job name>/<run folder>). It rejects the destination root, absolute
// paths, traversal, and single top-level directories, so a recorded or
// imported row can never authorise a recursive delete of the whole
// destination or of a directory Vault did not create.
func NormalizeRestorePointPath(p string) (string, error) {
	trimmed := strings.TrimSpace(filepath.ToSlash(p))
	if trimmed == "" {
		return "", fmt.Errorf("restore point path is required")
	}
	if path.IsAbs(trimmed) {
		return "", fmt.Errorf("restore point path %q must be relative", trimmed)
	}
	// The S3 adapter turns a backslash into a separator, so a path holding one
	// names something other than what every check here would see.
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("restore point path %q must not contain a backslash", trimmed)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("restore point path %q must stay within the destination", trimmed)
	}
	if !strings.Contains(cleaned, "/") {
		return "", fmt.Errorf("restore point path %q must be <job>/<run>", trimmed)
	}
	// _vault holds the dedup repository and database backups, never a run.
	if first, _, _ := strings.Cut(cleaned, "/"); isReservedVaultSegment(first) {
		return "", fmt.Errorf("restore point path %q is inside Vault's reserved directory", trimmed)
	}
	return cleaned, nil
}

// isReservedVaultSegment reports whether seg is _vault, or becomes it on S3,
// which stores each rune outside [A-Za-z0-9._~-] as an underscore ("$vault").
func isReservedVaultSegment(seg string) bool {
	rest, ok := strings.CutSuffix(seg, "vault")
	if !ok || utf8.RuneCountInString(rest) != 1 {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	isKept := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '~'
	return !isKept
}

// IsStrictDescendant reports whether child is a slash-separated path strictly
// below parent. Both are cleaned first; absolute or escaping children never
// qualify. Used to confine a peer-supplied listing to the requested prefix.
func IsStrictDescendant(parent, child string) bool {
	parent = path.Clean(filepath.ToSlash(strings.TrimSpace(parent)))
	child = path.Clean(filepath.ToSlash(strings.TrimSpace(child)))
	if path.IsAbs(child) || child == "." || child == ".." || strings.HasPrefix(child, "../") {
		return false
	}
	if parent == "." {
		return true
	}
	return strings.HasPrefix(child, parent+"/")
}

package flash

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ErrBootOverwrite refuses restoring a Flash Drive Backup onto the live USB
// boot drive. Overwriting /boot on a running server can leave it unbootable
// or start the array with stale disk assignments, so every restore entry
// point refuses it and offers the ZIP export or a staging folder instead.
var ErrBootOverwrite = errors.New("a Flash Drive Backup cannot be restored onto the live boot drive (/boot); download the bootable ZIP or extract to a staging folder under /mnt or /tmp instead")

// ErrUnresolvedTarget marks a refusal because the restore location's
// existing ancestors could not be resolved (a symlink loop, a file in the
// path, no permission). It always comes wrapped with ErrBootOverwrite: the
// check fails closed.
var ErrUnresolvedTarget = errors.New("cannot resolve restore location")

// bootRoot is Root, and a fixture directory in tests.
var bootRoot = Root

// DiskCfg is the boot-drive-relative path of Unraid's array settings file.
const DiskCfg = configDir + "/disk.cfg"

// maxDiskCfgSize bounds the disk.cfg read for the startArray rewrite. A real
// one is a few KiB.
const maxDiskCfgSize = 1 << 20

// CheckRestoreTarget refuses a restore target that is, or lies on, the live
// boot drive: the path as written (after cleaning, so /boot/, //boot and
// /mnt/../boot are caught), its symlink-resolved form (dangling links too), and, when /boot is a
// separate mount, any path on the same device (a bind mount or another alias
// of the boot drive). A target that is blank, relative or cannot be resolved
// is refused too: it fails closed.
func CheckRestoreTarget(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return fmt.Errorf("%w: restore location %q is not an absolute path", ErrBootOverwrite, target)
	}
	cleaned := filepath.Clean(trimmed)
	boot := filepath.Clean(bootRoot)
	if onBoot(boot, cleaned) {
		return ErrBootOverwrite
	}
	resolvedBoot := boot
	if rb, err := followLinks(boot); err == nil {
		resolvedBoot = rb
	}
	// Both readings count: the kernel's, which applies ".." after the links
	// before it (from the path as written), and the cleaned one a restore
	// that cleans the path first would use.
	for _, p := range []string{trimmed, cleaned} {
		resolved, err := followLinks(p)
		if err != nil {
			return fmt.Errorf("%w: %w %q: %v", ErrBootOverwrite, ErrUnresolvedTarget, cleaned, err)
		}
		if onBoot(boot, resolved) || onBoot(resolvedBoot, resolved) || sameDeviceAsBootMount(resolvedBoot, resolved) {
			return ErrBootOverwrite
		}
	}
	return nil
}

// maxLinks bounds the symlinks followLinks resolves, like the kernel's
// ELOOP limit, so a loop fails closed.
const maxLinks = 40

// followLinks resolves every symlink in p, component by component, and keeps
// the part that does not exist yet. Unlike filepath.EvalSymlinks it also
// follows a dangling link, so dest -> /boot/new (not created yet) still
// resolves onto the boot drive. Any error but "does not exist" is returned.
func followLinks(p string) (string, error) {
	resolved := string(filepath.Separator)
	rest := splitPath(p)
	links := 0
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			// Nothing below a missing component exists, so no more links.
			return filepath.Join(append([]string{next}, rest...)...), nil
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
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		// A relative target continues from the link's (resolved) folder.
		// Its ".." components are applied one at a time, never cleaned
		// lexically, because a component before them may be a link too.
		more := splitPath(target)
		if !filepath.IsAbs(target) {
			more = append(splitPath(resolved), more...)
		}
		rest = append(more, rest...)
		resolved = string(filepath.Separator)
	}
	return resolved, nil
}

// splitPath returns the components of an absolute path, without empty or
// "." ones; ".." is kept for followLinks to apply after resolving links.
func splitPath(p string) []string {
	var parts []string
	for _, part := range strings.Split(p, string(filepath.Separator)) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return parts
}

func onBoot(boot, p string) bool {
	return p == boot || isUnder(boot, p)
}

// isUnder reports whether p is strictly beneath parent. Both are cleaned.
func isUnder(parent, p string) bool {
	if parent == "/" {
		return p != "/"
	}
	return strings.HasPrefix(p, parent+"/")
}

// sameDeviceAsBootMount reports whether target's deepest existing ancestor is
// on the boot drive's device. It applies only when /boot is a mount point
// (its device differs from its parent's); otherwise every path would match.
func sameDeviceAsBootMount(boot, target string) bool {
	bootDev, ok := deviceOf(boot)
	if !ok {
		return false
	}
	parentDev, ok := deviceOf(filepath.Dir(boot))
	if !ok || parentDev == bootDev {
		return false
	}
	existing := target
	for existing != filepath.Dir(existing) {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		existing = filepath.Dir(existing)
	}
	dev, ok := deviceOf(existing)
	return ok && dev == bootDev
}

// ExtractionDir is where a Flash Drive Backup of this scope lands when it is
// restored into dir: the boot-drive layout is kept, so a config-scope backup
// (stored relative to /boot/config) goes under dir/config.
func (o Options) ExtractionDir(dir string) string {
	if p := o.ArchivePrefix(); p != "" {
		return filepath.Join(dir, strings.TrimSuffix(p, "/"))
	}
	return dir
}

// WritesDiskCfg reports whether restoring filePaths (archive-relative, as the
// file picker sends them; empty means everything) writes config/disk.cfg.
func (o Options) WritesDiskCfg(filePaths []string) bool {
	if len(filePaths) == 0 {
		return true
	}
	rel := strings.TrimPrefix(DiskCfg, o.ArchivePrefix())
	for _, p := range filePaths {
		c := path.Clean(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "/"))
		if c == "." || c == rel || strings.HasPrefix(rel, c+"/") {
			return true
		}
	}
	return false
}

var startArrayYes = regexp.MustCompile(`(?m)^([ \t]*startArray[ \t]*=[ \t]*)"yes"`)

// DisableArrayAutostart rewrites startArray="yes" to startArray="no" in the
// contents of a disk.cfg and leaves every other byte as it was.
func DisableArrayAutostart(diskCfg []byte) []byte {
	return startArrayYes.ReplaceAll(diskCfg, []byte(`${1}"no"`))
}

// DisableArrayAutostartIn applies DisableArrayAutostart to config/disk.cfg
// under dir, a restored tree in boot-drive layout. A missing disk.cfg is a
// clean no-op. It works through a handle confined to dir and refuses a
// disk.cfg that is not a regular file, so a symlink in restored data can
// never redirect the write. It reports whether the file changed.
func DisableArrayAutostartIn(dir string) (bool, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, fmt.Errorf("opening restored tree: %w", err)
	}
	defer root.Close()
	info, err := root.Lstat(DiskCfg)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspecting %s: %w", DiskCfg, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", DiskCfg)
	}
	if info.Size() > maxDiskCfgSize {
		return false, fmt.Errorf("%s is larger than %d bytes", DiskCfg, maxDiskCfgSize)
	}
	data, err := root.ReadFile(DiskCfg)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", DiskCfg, err)
	}
	out := DisableArrayAutostart(data)
	if bytes.Equal(out, data) {
		return false, nil
	}
	if err := root.WriteFile(DiskCfg, out, info.Mode().Perm()); err != nil {
		return false, fmt.Errorf("rewriting %s: %w", DiskCfg, err)
	}
	_ = root.Chtimes(DiskCfg, info.ModTime(), info.ModTime())
	return true, nil
}

// ExportFileName names a Flash Drive ZIP export the way Unraid names its own
// boot backups: <hostname>-boot-backup-<YYYYMMDD-HHMM>.zip for a full-drive
// backup, <hostname>-flash-config-<YYYYMMDD-HHMM>.zip for a config-only one.
// The host name is lower-cased with spaces as underscores, like Unraid's, and
// stripped to [a-z0-9._-]; "tower", Unraid's default, stands in for an empty
// one.
func ExportFileName(host string, o Options, at time.Time) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.ReplaceAll(host, " ", "_")) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	name := strings.TrimLeft(b.String(), ".")
	if len(name) > 63 {
		name = name[:63]
	}
	if name == "" {
		name = "tower"
	}
	kind := "boot-backup"
	if o.Scope == ScopeConfig {
		kind = "flash-config"
	}
	return fmt.Sprintf("%s-%s-%s.zip", name, kind, at.Format("20060102-1504"))
}

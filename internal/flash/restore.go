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

// ErrBootDriveRoot refuses any restore whose target is the boot drive itself,
// its config folder, or a folder that contains the boot drive (such as /),
// whatever the item: such a restore would replace the running server's boot
// files. Plugin folders under /boot/config/plugins stay allowed.
var ErrBootDriveRoot = errors.New("a restore cannot write over the boot drive (/boot), its config folder (/boot/config) or a folder that contains them; choose a staging folder under /mnt or /tmp, or a plugin folder under /boot/config/plugins")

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
	// The kernel's own view of the path as written: a magic link such as
	// /proc/<pid>/root reads as "/" but leads into another mount namespace,
	// where the boot drive may be bind-mounted.
	if sameDeviceAsBootMount(resolvedBoot, trimmed) {
		return ErrBootOverwrite
	}
	return nil
}

// CheckBootRootTarget applies ErrBootDriveRoot to a folder restore target of
// any item, Flash Drive or not. A target equal to /boot or /boot/config, or
// an ancestor of /boot, is refused, as written, after cleaning and after
// resolving links (dangling ones too), and so is another name for the same
// folder (a bind mount). A blank target (the item's original location, which
// callers resolve first) or a relative one (a ZFS dataset) is not a path and
// passes. Deeper folders such as /boot/config/plugins/<name> pass.
func CheckBootRootTarget(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return nil
	}
	cleaned := filepath.Clean(trimmed)
	boot := filepath.Clean(bootRoot)
	bootReadings := []string{boot}
	if rb, err := followLinks(boot); err == nil && rb != boot {
		bootReadings = append(bootReadings, rb)
	}
	readings := []string{cleaned}
	for _, p := range []string{trimmed, cleaned} {
		// An unresolvable path cannot be written either; the lexical
		// reading above still applies.
		if resolved, err := followLinks(p); err == nil {
			readings = append(readings, resolved)
		}
	}
	for _, r := range readings {
		for _, b := range bootReadings {
			if r == b || r == filepath.Join(b, configDir) || isUnder(r, b) {
				return ErrBootDriveRoot
			}
		}
		if sameFileAsBoot(boot, r) {
			return ErrBootDriveRoot
		}
	}
	return nil
}

// sameFileAsBoot reports whether target is the boot drive's root or config
// folder under another name, such as a bind mount.
func sameFileAsBoot(boot, target string) bool {
	info, err := os.Stat(target)
	if err != nil {
		return false
	}
	for _, b := range []string{boot, filepath.Join(boot, configDir)} {
		if bi, err := os.Stat(b); err == nil && os.SameFile(info, bi) {
			return true
		}
	}
	return false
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

// startArrayLine matches a startArray setting in any form Unraid's ini parser
// reads: double-quoted, single-quoted or bare, with any spacing.
var startArrayLine = regexp.MustCompile(`(?m)^([ \t]*startArray[ \t]*=[ \t]*)(["']?)([^"'\r\n]*?)(["']?)([ \t]*\r?)$`)

// AutostartResult says what the Array Start Safeguard did to a disk.cfg.
type AutostartResult struct {
	// Changed is true when a startArray "yes" was rewritten to "no".
	Changed bool
	// Before is the value that was rewritten, as written (case kept).
	Before string
	// Unrecognised holds a startArray value that is neither yes nor no, as
	// written with its quotes. It is left alone and callers warn about it.
	Unrecognised string
}

// DisableArrayAutostart rewrites a startArray "yes" (any case, quoted or not)
// to "no" in the contents of a disk.cfg, keeping the quotes and every other
// byte, and reports what it found.
func DisableArrayAutostart(diskCfg []byte) ([]byte, AutostartResult) {
	var res AutostartResult
	out := startArrayLine.ReplaceAllFunc(diskCfg, func(line []byte) []byte {
		m := startArrayLine.FindSubmatch(line)
		value := string(m[3])
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "yes":
			res.Changed = true
			res.Before = value
			return []byte(string(m[1]) + string(m[2]) + "no" + string(m[4]) + string(m[5]))
		case "no":
		default:
			res.Unrecognised = string(m[2]) + value + string(m[4])
		}
		return line
	})
	return out, res
}

// DisableArrayAutostartIn applies DisableArrayAutostart to config/disk.cfg
// under dir. Restores pin their destination with PinRestoreRoot and use
// DisableArrayAutostartInRoot instead.
func DisableArrayAutostartIn(dir string) (AutostartResult, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return AutostartResult{}, fmt.Errorf("opening restored tree: %w", err)
	}
	defer root.Close()
	return DisableArrayAutostartInRoot(root)
}

// DisableArrayAutostartInRoot applies DisableArrayAutostart to
// config/disk.cfg in root, a restored tree in boot-drive layout. A missing
// disk.cfg is a clean no-op. Every access goes through the handle, so a path
// swapped after the restore cannot redirect the write, and a disk.cfg that
// is not a regular file is refused.
func DisableArrayAutostartInRoot(root *os.Root) (AutostartResult, error) {
	info, err := root.Lstat(DiskCfg)
	if errors.Is(err, os.ErrNotExist) {
		return AutostartResult{}, nil
	}
	if err != nil {
		return AutostartResult{}, fmt.Errorf("inspecting %s: %w", DiskCfg, err)
	}
	if !info.Mode().IsRegular() {
		return AutostartResult{}, fmt.Errorf("%s is not a regular file", DiskCfg)
	}
	if info.Size() > maxDiskCfgSize {
		return AutostartResult{}, fmt.Errorf("%s is larger than %d bytes", DiskCfg, maxDiskCfgSize)
	}
	data, err := root.ReadFile(DiskCfg)
	if err != nil {
		return AutostartResult{}, fmt.Errorf("reading %s: %w", DiskCfg, err)
	}
	out, res := DisableArrayAutostart(data)
	if bytes.Equal(out, data) {
		return res, nil
	}
	if err := root.WriteFile(DiskCfg, out, info.Mode().Perm()); err != nil {
		return AutostartResult{}, fmt.Errorf("rewriting %s: %w", DiskCfg, err)
	}
	_ = root.Chtimes(DiskCfg, info.ModTime(), info.ModTime())
	return res, nil
}

// PinRestoreRoot creates dir if needed and opens it as a handle for the
// Array Start Safeguard, after checking it is not on the boot drive. The
// handle keeps pointing at this folder even if its path is swapped for a
// link later, so the rewrite after the restore cannot reach /boot.
func PinRestoreRoot(dir string) (*os.Root, error) {
	if err := CheckRestoreTarget(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("creating restore location: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening restore location: %w", err)
	}
	pinned, err := root.Stat(".")
	if err == nil {
		// Re-check now that the folder is open: the path must still be
		// allowed and still name the folder the handle holds.
		if err = CheckRestoreTarget(dir); err == nil {
			var info os.FileInfo
			if info, err = os.Stat(dir); err == nil && !os.SameFile(info, pinned) {
				err = fmt.Errorf("restore location %q changed while it was opened", dir)
			}
		}
	}
	if err == nil && sameFileAsBoot(filepath.Clean(bootRoot), dir) {
		err = ErrBootOverwrite
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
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

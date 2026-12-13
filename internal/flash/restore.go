package flash

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/safepath"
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
// /mnt/../boot are caught), its symlink-resolved form, and, when /boot is a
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
	resolved, err := safepath.ResolveExistingPrefix(cleaned)
	if err != nil {
		return fmt.Errorf("%w: %w %q: %v", ErrBootOverwrite, ErrUnresolvedTarget, cleaned, err)
	}
	resolvedBoot := boot
	if rb, err := safepath.ResolveExistingPrefix(boot); err == nil {
		resolvedBoot = rb
	}
	if onBoot(boot, resolved) || onBoot(resolvedBoot, resolved) {
		return ErrBootOverwrite
	}
	if sameDeviceAsBootMount(resolvedBoot, resolved) {
		return ErrBootOverwrite
	}
	return nil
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
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return false
		}
		existing = parent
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
	f, err := root.Open(DiskCfg)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", DiskCfg, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxDiskCfgSize+1))
	_ = f.Close()
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", DiskCfg, err)
	}
	out := DisableArrayAutostart(data)
	if bytes.Equal(out, data) {
		return false, nil
	}
	w, err := root.OpenFile(DiskCfg, os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return false, fmt.Errorf("rewriting %s: %w", DiskCfg, err)
	}
	if _, err := w.Write(out); err != nil {
		_ = w.Close()
		return false, fmt.Errorf("rewriting %s: %w", DiskCfg, err)
	}
	if err := w.Close(); err != nil {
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

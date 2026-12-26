package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// readSourceLink reads a link's target through the source's rooted handle. A
// variable so a test can make one link unreadable.
var readSourceLink = (*os.Root).Readlink

// newManifestLink records a symbolic link for Manifest.Links. A negative id
// means the owner is unknown and is left out.
func newManifestLink(target string, modTime time.Time, uid, gid int) dedup.ManifestLink {
	link := dedup.ManifestLink{Target: target, ModTime: modTime.UTC().Format(time.RFC3339)}
	if uid >= 0 && gid >= 0 {
		link.UID, link.GID = &uid, &gid
	}
	return link
}

// restoreSymlink recreates one symbolic link at target, for classic and
// deduplicated restores alike. The caller has already checked with
// resolveWithinBase that target stays inside base. name is the path in the
// backup, for messages.
//
// Relative link targets must resolve within base after following existing
// symlinks; absolute ones are container-internal and are recreated as-is (see
// resolveSymlinkTarget).
//
// A link that fails the check is skipped, not fatal. Refusing to create it is
// the whole of the safety property — nothing is written outside base either
// way — whereas aborting throws away the entire restore over one entry: a
// relative link that resolves through a (legitimate) absolute one lands
// outside and would otherwise kill the run. created is false for such a link,
// and the item's restore warnings name it.
func restoreSymlink(ctx context.Context, base, target, name, linkname string, uid, gid int) (created bool, err error) {
	if err := resolveSymlinkTarget(base, target, linkname); err != nil {
		log.Printf("engine: restore: skipping unsafe symlink %q -> %q: %v", name, linkname, err)
		RestoreWarningsFrom(ctx).linkSkipped(target, name)
		return false, nil
	}
	if !restorePathSafe(target) || strings.Contains(target, "../") || strings.Contains(target, "..\\") {
		log.Printf("engine: restore: skipping symlink with suspicious target %q", target)
		RestoreWarningsFrom(ctx).linkSkipped(target, name)
		return false, nil
	}
	if err := mkdirRestored(filepath.Dir(target), 0o750); err != nil {
		return false, fmt.Errorf("creating parent dir for %s: %w", target, err)
	}
	if err := symlinkPinned(base, linkname, target); err != nil {
		return false, fmt.Errorf("creating symlink %s -> %s: %w", target, linkname, err)
	}
	// Lchown, so the link itself is chowned and not whatever it points at —
	// which may be outside the restore entirely.
	applyRestoredMeta(base, target, restoredMeta{uid: uid, gid: gid})
	RestoreWarningsFrom(ctx).pathRestored(target)
	return true, nil
}

// symlinkPinned creates a symlink at target through a handle pinned to its
// parent, after checking the parent still resolves inside base. An existing
// file or link there is replaced (#175), and stays when the new link cannot be
// made. A directory is never removed.
func symlinkPinned(base, linkname, target string) error {
	root, name, err := pinRestoredParent(base, target)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		return root.Symlink(linkname, name)
	}
	if info.IsDir() {
		return fmt.Errorf("a directory is in its place: %w", fs.ErrExist)
	}
	temp := restoreTempName()
	if err := root.Symlink(linkname, temp); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		_ = root.Remove(temp)
		return err
	}
	return nil
}

// restoreTempName names an entry that exists only while a link is replaced.
func restoreTempName() string { return ".vault-restore-" + rand.Text() }

// setLinkAside renames the symbolic link at target, through a handle pinned to
// its parent inside base, and returns its new name for settleLink. It returns
// "" when there is no link or it cannot be moved. That is not an error: a link
// that stays is refused, not followed, by the write that comes next.
func setLinkAside(base, target string) string {
	if !restorePathSafe(target) || strings.Contains(target, "../") || strings.Contains(target, "..\\") {
		return ""
	}
	if info, err := os.Lstat(target); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	root, name, err := pinRestoredParent(base, target)
	if err != nil {
		return ""
	}
	defer root.Close()
	if info, err := root.Lstat(name); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	aside := restoreTempName()
	if root.Rename(name, aside) != nil {
		return ""
	}
	return aside
}

// settleLink ends a replacement: it deletes the link that setLinkAside moved
// away from target. The link goes back instead when the replacement failed, in
// place of any part of it that was written, or when nothing is at target.
func settleLink(base, target, aside string, failed bool) {
	if aside == "" {
		return
	}
	root, name, err := pinRestoredParent(base, target)
	if err == nil {
		defer root.Close()
		if _, statErr := root.Lstat(name); failed || errors.Is(statErr, fs.ErrNotExist) {
			err = root.Rename(aside, name)
		} else {
			err = root.Remove(aside)
		}
	}
	if err != nil {
		log.Printf("engine: restore: the old symlink %q is now named %q: %v", target, aside, err)
	}
}

// replaceLink runs create, which makes a file or directory at target, with a
// link that is there out of the way.
func replaceLink(base, target string, create func() error) error {
	aside := setLinkAside(base, target)
	err := create()
	settleLink(base, target, aside, err != nil)
	return err
}

// writeOverLink restores a file inside base: it opens target and runs write. A
// link at target is replaced, never written through, and comes back when the
// file cannot be written in full.
func writeOverLink(base, target string, mode os.FileMode, write func(out *os.File) error) error {
	return replaceLink(base, target, func() error {
		out, err := openRestoreDestination(target, target, mode)
		if err != nil {
			return err
		}
		if err := write(out); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("closing file %s: %w", target, err)
		}
		return nil
	})
}

// hardLinkOver makes target a hard link to source. A file or link at target is
// replaced (#175), and stays when the new link cannot be made. A directory is
// never removed. The caller has checked that both paths stay inside the restore.
func hardLinkOver(source, target string) error {
	for _, p := range []string{source, target} {
		if !restorePathSafe(p) || strings.Contains(p, "../") || strings.Contains(p, "..\\") {
			return fmt.Errorf("refusing suspicious path %q", p)
		}
	}
	info, err := os.Lstat(target)
	if err != nil {
		return os.Link(source, target)
	}
	if info.IsDir() {
		return fmt.Errorf("a directory is in its place: %w", fs.ErrExist)
	}
	temp := filepath.Join(filepath.Dir(target), restoreTempName())
	if err := os.Link(source, temp); err != nil {
		return err
	}
	err = os.Rename(temp, target)
	// Also after a rename: it does nothing when both already are the same file.
	_ = os.Remove(temp)
	return err
}

// mkdirOverLink is mkdirRestored for a directory entry of a backup restored to
// base. In a full restore the directory replaces a link at its path; what the
// link leads to is not touched. A partial restore refuses, and so does a
// container restore in which another mount's data goes through the link.
func mkdirOverLink(ctx context.Context, base, target string, mode os.FileMode, partial bool) error {
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink == 0 || target == base {
		return mkdirRestored(target, mode)
	}
	if partial {
		return fmt.Errorf("refusing to replace the symbolic link at %s with a directory: this is a partial restore, so the rest of the directory would be missing. Restore the whole item, or remove the link first", target)
	}
	if mount, ok := mountThroughLink(ctx, target); ok {
		return fmt.Errorf("refusing to replace the symbolic link at %s with a directory: another mount of the container, %s, is reached through it. Remove the link first", target, mount)
	}
	return replaceLink(base, target, func() error { return mkdirRestored(target, mode) })
}

type mountTargetsKey struct{}

// withMountTargets tells the restore of one volume where the mounts of its
// container are restored, as configured and with links not resolved.
func withMountTargets(ctx context.Context, restoreDest string, mounts []mountInfo) context.Context {
	var targets []string
	for _, m := range mounts {
		if target, err := volumeRestoreTarget(restoreDest, m.Type, m.Name, m.Source); err == nil && filepath.IsAbs(target) {
			targets = append(targets, filepath.Clean(target))
		}
	}
	return context.WithValue(ctx, mountTargetsKey{}, targets)
}

// mountThroughLink returns a mount target whose path leads through link.
func mountThroughLink(ctx context.Context, link string) (string, bool) {
	at := func(p string) string {
		dir, err := evalExistingPrefix(filepath.Dir(p))
		if err != nil {
			return ""
		}
		return filepath.Join(dir, filepath.Base(p))
	}
	where := at(link)
	targets, _ := ctx.Value(mountTargetsKey{}).([]string)
	for _, target := range targets {
		for p := target; p != filepath.Dir(p); p = filepath.Dir(p) {
			if at(p) == where {
				return target, true
			}
		}
	}
	return "", false
}

type chunkedDirMeta struct {
	full string
	mode os.FileMode
	uid  int
	gid  int
}

// chunkedTree is a deduplicated tree whose files and directories are back and
// whose links and directory metadata are not. Links wait until no more data
// is written, so none of it can go through one.
type chunkedTree struct {
	base     string
	manifest dedup.Manifest
	links    []string // selected paths in manifest.Links
	dirs     []chunkedDirMeta
	root     restoredRoot // set for a folder item only
}

func (t *chunkedTree) finish(ctx context.Context) error {
	err := t.restoreLinks(ctx, nil)
	t.applyDirMeta()
	return err
}

// restoreLinks creates the tree's links under the classic extractor's rules.
// mounts are the places where other volumes and file mounts of the same
// container were restored: a link is not put over one of those, because the
// data there was backed up through the link and would be lost.
//
// One link that cannot be created does not stop the others, but the restore
// is not complete without it, so the error is returned in the end.
func (t *chunkedTree) restoreLinks(ctx context.Context, mounts []string) error {
	type pending struct{ name, full string }
	links := make([]pending, 0, len(t.links))
	for _, p := range t.links {
		// ValidateLinks has accepted p as a clean path inside the item.
		full := filepath.Join(t.base, p)
		if slices.ContainsFunc(mounts, func(mount string) bool { return pathWithin(full, mount) }) {
			log.Printf("engine: restore: skipping symlink %q: another mount of the container was restored there", p)
			continue
		}
		links = append(links, pending{p, full})
	}
	slices.SortFunc(links, func(a, b pending) int {
		return dedup.CompareLinkPaths(a.name, b.name)
	})
	// Old links move away first, so that they have no part in that decision.
	// One whose replacement is refused, fails or is cancelled comes back.
	aside := make([]string, len(links))
	defer func() {
		for i, l := range links {
			settleLink(t.base, l.full, aside[i], false)
		}
	}()
	for i, l := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		aside[i] = setLinkAside(t.base, l.full)
	}
	var first error
	failed := 0
	for _, l := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		link := t.manifest.Links[l.name]
		uid, gid := link.Owner()
		err := resolveWithinBase(t.base, l.full)
		if err == nil {
			_, err = restoreSymlink(ctx, t.base, l.full, l.name, link.Target, uid, gid)
		}
		if err != nil {
			log.Printf("engine: restore: symlink %q not restored: %v", l.name, err)
			if failed++; first == nil {
				first = err
			}
		}
	}
	if first != nil {
		return fmt.Errorf("%d symbolic link(s) not restored: %w", failed, first)
	}
	return nil
}

func (t *chunkedTree) applyDirMeta() {
	// Deepest first, so a parent is only finalised once its children are done.
	for _, d := range slices.Backward(t.dirs) {
		// MkdirAll leaves an existing directory's mode untouched, which an
		// in-place restore over a previous one relies on this to correct.
		applyRestoredMeta(t.base, d.full, restoredMeta{mode: &d.mode, uid: d.uid, gid: d.gid})
	}
}

// restoredChunkedVolumes is what restoreChunkedVolumes has written so far.
type restoredChunkedVolumes struct {
	volumes []restoredChunkedVolume
	targets []string // where each volume and file mount was restored
}

type restoredChunkedVolume struct {
	dest   string // the mount's path in the container
	target string
	root   dedup.ManifestEntry
	tree   *chunkedTree
}

// finish creates the links of every volume, then applies directory metadata,
// which can make a directory read-only.
func (r *restoredChunkedVolumes) finish(ctx context.Context) error {
	var errs []error
	for _, v := range r.volumes {
		if err := v.tree.restoreLinks(ctx, r.targets); err != nil {
			errs = append(errs, fmt.Errorf("restore volume %s: %w", v.dest, err))
		}
	}
	for _, v := range r.volumes {
		v.tree.applyDirMeta()
		uid, gid := v.root.Owner()
		applyVolumeRootMeta(v.target, v.root.Mode, uid, gid)
	}
	return errors.Join(errs...)
}

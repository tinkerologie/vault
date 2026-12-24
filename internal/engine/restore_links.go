package engine

import (
	"context"
	"errors"
	"fmt"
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
// outside and would otherwise kill the run.
func restoreSymlink(base, target, name, linkname string, uid, gid int) error {
	if err := resolveSymlinkTarget(base, target, linkname); err != nil {
		log.Printf("engine: restore: skipping unsafe symlink %q -> %q: %v", name, linkname, err)
		return nil
	}
	if !restorePathSafe(target) || strings.Contains(target, "../") || strings.Contains(target, "..\\") {
		log.Printf("engine: restore: skipping symlink with suspicious target %q", target)
		return nil
	}
	if err := mkdirRestored(filepath.Dir(target), 0o750); err != nil {
		return fmt.Errorf("creating parent dir for %s: %w", target, err)
	}
	if err := symlinkPinned(base, linkname, target); err != nil {
		return fmt.Errorf("creating symlink %s -> %s: %w", target, linkname, err)
	}
	// Lchown, so the link itself is chowned and not whatever it points at —
	// which may be outside the restore entirely.
	applyRestoredMeta(base, target, restoredMeta{uid: uid, gid: gid})
	return nil
}

// symlinkPinned creates a symlink at target through a handle pinned to its
// parent, after checking the parent still resolves inside base. An existing
// file or link there is replaced (#175). A directory is never removed: the
// create call then reports the conflict.
func symlinkPinned(base, linkname, target string) error {
	root, name, err := pinRestoredParent(base, target)
	if err != nil {
		return err
	}
	defer root.Close()
	if info, err := root.Lstat(name); err == nil && !info.IsDir() {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	return root.Symlink(linkname, name)
}

// removeExistingLink unlinks target when it is a symbolic link, through a
// handle pinned to its parent inside base. It is best-effort: a link that
// stays is refused, not followed, by the write that comes next.
func removeExistingLink(base, target string) {
	if !restorePathSafe(target) || strings.Contains(target, "../") || strings.Contains(target, "..\\") {
		return
	}
	if info, err := os.Lstat(target); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return
	}
	root, name, err := pinRestoredParent(base, target)
	if err != nil {
		return
	}
	defer root.Close()
	if info, err := root.Lstat(name); err == nil && info.Mode()&os.ModeSymlink != 0 {
		_ = root.Remove(name)
	}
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
	// The order a walk of the source gives, as in a classic archive: whether a
	// relative link is safe depends on the links created before it.
	slices.SortFunc(links, func(a, b pending) int {
		return slices.Compare(strings.Split(a.name, string(filepath.Separator)), strings.Split(b.name, string(filepath.Separator)))
	})
	// Old links go first, so that they have no part in that decision.
	for _, l := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		removeExistingLink(t.base, l.full)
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
			err = restoreSymlink(t.base, l.full, l.name, link.Target, uid, gid)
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

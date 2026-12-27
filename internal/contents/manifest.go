package contents

import (
	"fmt"
	"iter"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
)

// Manifests fetches manifests from an open deduplicated repository.
type Manifests func(dedup.ID) (dedup.Manifest, error)

// Tree is one file tree of a deduplicated item: a whole folder or plugin, or
// one volume of a container.
type Tree struct {
	// Destination is where the container mounts the volume. Empty for an item
	// that is not a container.
	Destination string
	// IsFile marks a single-file bind mount: Destination is the file itself,
	// and Files holds only it.
	IsFile bool
	// Root is the container's own entry for the volume, with the mode of its
	// root directory.
	Root dedup.ManifestEntry
	// Files and Links are relative to Destination.
	Files map[string]dedup.ManifestEntry
	Links map[string]dedup.ManifestLink
	// Err says why the volume could not be read. Files is then empty.
	Err error
}

// Trees visits the file trees of a deduplicated item in the order of their
// keys, reading each volume's own manifest when it is reached. A container's
// metadata records and the volumes its backup left out are not visited: only a
// container has them, so a folder's file with such a name is a file. Keys that
// this version does not know come last, as files of a tree without a destination.
//
// An error means that the item's own manifest has an invalid link record.
func Trees(itemType string, m dedup.Manifest, get Manifests) (iter.Seq[Tree], error) {
	if err := m.ValidateLinks(); err != nil {
		return nil, fmt.Errorf("reading the item's manifest: %w", err)
	}
	if itemType != "container" {
		return func(yield func(Tree) bool) { yield(Tree{Files: m.Files, Links: m.Links}) }, nil
	}
	return func(yield func(Tree) bool) {
		unknown := map[string]dedup.ManifestEntry{}
		for _, key := range slices.Sorted(maps.Keys(m.Files)) {
			if engine.IsSyntheticContainerKey(key) {
				continue
			}
			e := m.Files[key]
			var tree Tree
			if dest, ok := engine.ContainerVolumeFileDest(key); ok {
				tree = Tree{Destination: dest, IsFile: true, Root: e, Files: map[string]dedup.ManifestEntry{path.Base(dest): e}}
			} else if dest, ok := engine.ContainerVolumeDest(key); ok {
				if engine.IsSkippedVolumeEntry(e) {
					continue
				}
				tree = volumeTree(dest, e, get)
			} else {
				unknown[key] = e
				continue
			}
			if !yield(tree) {
				return
			}
		}
		if len(unknown) > 0 {
			yield(Tree{Files: unknown})
		}
	}, nil
}

// TreeMounts returns the destinations of the volumes in a container's manifest.
func TreeMounts(m dedup.Manifest) []string {
	var out []string
	for key, e := range m.Files {
		if dest, ok := engine.ContainerVolumeFileDest(key); ok {
			out = append(out, dest)
		} else if dest, ok := engine.ContainerVolumeDest(key); ok && !engine.IsSkippedVolumeEntry(e) {
			out = append(out, dest)
		}
	}
	return out
}

func volumeTree(dest string, root dedup.ManifestEntry, get Manifests) Tree {
	tree := Tree{Destination: dest, Root: root}
	sub, err := get(root.Chunks[0])
	if err == nil {
		err = sub.ValidateLinks()
	}
	if err != nil {
		tree.Err = fmt.Errorf("read volume %s: %w", dest, err)
		return tree
	}
	tree.Files, tree.Links = sub.Files, sub.Links
	return tree
}

// entries lists the tree the way a classic archive's index does. A link's
// target is untrusted and is left out.
func (tr Tree) entries() []engine.TarIndexEntry {
	out := make([]engine.TarIndexEntry, 0, len(tr.Files)+len(tr.Links))
	for p, e := range tr.Files {
		out = append(out, engine.TarIndexEntry{
			Path: p, Size: e.Size, Mode: fmt.Sprintf("%04o", e.Mode&0o7777), ModTime: e.ModTime,
			IsDir: e.IsDir, IsSymlink: isLinkMode(e.Mode), SQLiteSnapshot: e.SQLiteSnapshot,
		})
	}
	for p, l := range tr.Links {
		out = append(out, engine.TarIndexEntry{Path: p, Mode: "0777", ModTime: l.ModTime, IsSymlink: true})
	}
	slices.SortFunc(out, func(a, b engine.TarIndexEntry) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// isLinkMode reports whether a file entry's mode, as Go or as Linux writes it,
// is that of a link. No Vault backup has one, but a Restore Drill must not take
// it for a database.
func isLinkMode(mode uint32) bool {
	const goLink, unixType, unixLink = 1 << 27, 0o170000, 0o120000
	return mode&goLink != 0 || mode&unixType == unixLink
}

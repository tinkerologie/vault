package engine

import (
	"path"
	"slices"
	"strings"
)

// The restore file picker presents a container's contents as container-internal
// absolute paths — `/config/settings.yml` for the file `settings.yml` inside
// the volume mounted at `/config` (internal/contents lists them so). Extraction,
// however, happens one volume at a time against paths relative to that volume's root. These helpers
// are the translation between the two, so classic and chunked restore agree on
// what a selection means (issue #275).

// ContainerVolumePath renders a volume-relative path the way the picker shows
// it: joined onto the volume's container-internal mount destination. The API's
// restore-point browsing uses it so the listing and the extraction filter below
// cannot drift into different spellings of the same file.
func ContainerVolumePath(destination, rel string) string {
	return path.Join("/", destination, rel)
}

// VolumeSelection maps a picker selection onto the volumes of a container.
//
// In returns the volume-relative paths to extract and whether the volume is
// wanted at all. Three outcomes:
//
//   - (nil, true) — restore the whole volume. The selection is empty (no picker
//     filter: restore everything, the pre-#275 behaviour), or the user picked
//     the mount point itself, or they picked a directory this mount nests
//     inside.
//   - (paths, true) — restore only these paths within the volume.
//   - (nil, false) — the selection names nothing in this volume, so it must be
//     skipped entirely. Extracting it anyway is the bug in issue #275.
//
// Selecting a directory selects its contents: the returned paths are fed to
// the same tarIncludeSet / manifest filter the folder handler uses, which
// already treats a picked directory as covering its descendants.
//
// allDests carries every mount destination in the backup because mounts nest:
// a container can mount both /config and /config/cache, and the picker shows
// them as one tree. Without the full set, /config/cache/f.yml would be routed
// into /config as well — a mount whose archive never held it — so a selected
// path belongs only to the DEEPEST destination that contains it. Conversely a
// selected directory covers the mounts nested beneath it, which is why picking
// /config restores /config/cache too.
//
// Prepare it once for all volumes, because a volumes.json can name very many.
type VolumeSelection struct {
	all   bool
	picks []pickedPath
}

// pickedPath is a selected path and the deepest mount that contains it, or "".
type pickedPath struct{ path, owner string }

// NewVolumeSelection prepares a picker selection for a backup with these mounts.
func NewVolumeSelection(selection, allDests []string) VolumeSelection {
	s := VolumeSelection{all: len(selection) == 0}
	if s.all {
		return s
	}
	mounts := NewContainerMounts(allDests)
	for _, sel := range selection {
		if p := normaliseContainerPath(sel); p != "" {
			s.picks = append(s.picks, pickedPath{p, mounts.owner(p)})
		}
	}
	return s
}

// In returns what the selection takes from the volume mounted at destination.
func (s VolumeSelection) In(destination string) (paths []string, wanted bool) {
	if s.all {
		return nil, true
	}
	dest := normaliseContainerPath(destination)
	if dest == "" {
		return nil, false
	}
	for _, pick := range s.picks {
		p := pick.path
		if p == dest || containsPath(dest, p) {
			// The mount point itself, or a directory this mount nests inside:
			// the whole volume, however deep the rest of the selection goes.
			return nil, true
		}
		if !containsPath(p, dest) {
			continue
		}
		if pick.owner != "" && pick.owner != dest {
			// A deeper mount owns this path; that volume will extract it.
			continue
		}
		paths = append(paths, strings.TrimPrefix(strings.TrimPrefix(p, dest), "/"))
	}
	return paths, len(paths) > 0
}

// Any reports whether the selection takes something from a volume at one of the
// destinations.
func (s VolumeSelection) Any(destinations []string) bool {
	return slices.ContainsFunc(destinations, func(d string) bool {
		_, wanted := s.In(d)
		return wanted
	})
}

// ContainerMounts answers which mount of a container owns a path. It gives the
// same answer as VolumeSelection, for many volumes and paths.
type ContainerMounts struct {
	dests map[string]bool
	above map[string]bool // directories with a mount somewhere below them
}

// NewContainerMounts takes the destination of every mount in the backup.
func NewContainerMounts(destinations []string) ContainerMounts {
	m := ContainerMounts{dests: make(map[string]bool, len(destinations)), above: map[string]bool{}}
	for _, d := range destinations {
		dest := normaliseContainerPath(d)
		if dest == "" {
			continue
		}
		m.dests[dest] = true
		for dir := dest; dir != "/"; {
			dir = path.Dir(dir)
			if m.above[dir] {
				break
			}
			m.above[dir] = true
		}
	}
	return m
}

// owner returns the deepest mount that is or contains the normalised path p, or "".
func (m ContainerMounts) owner(p string) string {
	for ; !m.dests[p]; p = path.Dir(p) {
		if p == "/" {
			return ""
		}
	}
	return p
}

// Below returns a function that reports whether a mount below destination owns
// the container path p, so that picking p restores nothing from the volume at
// destination. A directory where another volume is mounted belongs to the volume
// around it. Below returns nil when no mount is below destination.
func (m ContainerMounts) Below(destination string) func(p string, isDir bool) bool {
	dest := normaliseContainerPath(destination)
	if !m.above[dest] {
		return nil
	}
	return func(p string, isDir bool) bool {
		at := normaliseContainerPath(p)
		if isDir {
			at = path.Dir(at)
		}
		for ; len(at) > len(dest); at = path.Dir(at) {
			if m.dests[at] {
				return true
			}
		}
		return false
	}
}

// containsPath reports whether the normalised directory path parent contains
// child, comparing whole path segments so /configuration never counts as being
// inside /config.
func containsPath(child, parent string) bool {
	if parent == "/" {
		return child != "/"
	}
	return strings.HasPrefix(child, parent+"/")
}

// normaliseContainerPath puts a container-internal path into the single form
// the comparisons above rely on: cleaned, slash-separated, and rooted. An empty
// input stays empty so callers can drop it rather than read it as the root,
// which would select every volume.
func normaliseContainerPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	return path.Clean("/" + p)
}

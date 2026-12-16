package drill

import (
	"path"
	"strings"
)

// TotalBytes returns the stored size of every drill-eligible file in s (base
// metadata plus all mapped volume archives, excluding image.tar and sidecars).
func (s StepDownload) TotalBytes() int64 {
	total := max(s.BaseBytes, 0)
	for _, v := range s.Volumes {
		total += max(v.Size, 0)
	}
	return total
}

// DownloadBytesFor returns the archived bytes a drill will download to extract
// paths (#858). When DownloadSteps is populated (classic container items), only
// each step's base files and the volume archives selected by paths are counted;
// otherwise it falls back to DownloadBytes.
func (l Listing) DownloadBytesFor(paths []string) int64 {
	if len(l.DownloadSteps) == 0 {
		return max(l.DownloadBytes, 0)
	}
	var total int64
	for _, step := range l.DownloadSteps {
		total += max(step.BaseBytes, 0)
		for _, v := range step.Volumes {
			if v.Size > 0 && VolumeSelected(paths, v.Destination, step.AllDestinations) {
				total += v.Size
			}
		}
	}
	return total
}

// VolumeSelected reports whether a container volume mounted at destination
// holds any path in selection, using the same nested-mount routing as
// engine's selective container restore and chain merge:
//
//   - empty selection selects every volume;
//   - picking the mount point itself or an ancestor directory selects the volume;
//   - picking a descendant path selects only the deepest mount in allDests
//     that contains it.
func VolumeSelected(selection []string, destination string, allDests []string) bool {
	if len(selection) == 0 {
		return true
	}
	dest := normaliseContainerPath(destination)
	if dest == "" {
		return false
	}
	for _, sel := range selection {
		p := normaliseContainerPath(sel)
		if p == "" {
			continue
		}
		if p == dest || containsContainerPath(dest, p) {
			return true
		}
		if !containsContainerPath(p, dest) {
			continue
		}
		if deepestContainerDest(p, allDests, dest) != dest {
			continue
		}
		if dest == "/" {
			return true
		}
		if rel, ok := strings.CutPrefix(p, dest+"/"); ok && rel != "" {
			return true
		}
	}
	return false
}

func containsContainerPath(child, parent string) bool {
	if parent == "/" {
		return child != "/"
	}
	return strings.HasPrefix(child, parent+"/")
}

func deepestContainerDest(p string, dests []string, fallback string) string {
	best := ""
	for _, d := range dests {
		nd := normaliseContainerPath(d)
		if nd == "" || (nd != p && !containsContainerPath(p, nd)) {
			continue
		}
		if len(nd) > len(best) {
			best = nd
		}
	}
	if best == "" {
		return fallback
	}
	return best
}

func normaliseContainerPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	return path.Clean("/" + p)
}

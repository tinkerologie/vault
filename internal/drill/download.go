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
	selectAll := len(paths) == 0
	var normPaths []string
	if !selectAll {
		normPaths = normaliseContainerPaths(paths)
	}
	var total int64
	for _, step := range l.DownloadSteps {
		total += max(step.BaseBytes, 0)
		var normDests []string
		if !selectAll && len(normPaths) > 0 {
			normDests = normaliseContainerPaths(step.AllDestinations)
		}
		for _, v := range step.Volumes {
			if v.Size <= 0 {
				continue
			}
			if selectAll {
				total += v.Size
				continue
			}
			if dest := normaliseContainerPath(v.Destination); dest != "" && volumeSelectedNormalised(normPaths, dest, normDests) {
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
	normSel := normaliseContainerPaths(selection)
	if len(normSel) == 0 {
		return false
	}
	return volumeSelectedNormalised(normSel, dest, normaliseContainerPaths(allDests))
}

func volumeSelectedNormalised(normSelection []string, dest string, normAllDests []string) bool {
	for _, p := range normSelection {
		if p == dest || containsContainerPath(dest, p) {
			return true
		}
		if !containsContainerPath(p, dest) {
			continue
		}
		if deepestContainerDest(p, normAllDests, dest) != dest {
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

func deepestContainerDest(p string, normDests []string, fallback string) string {
	best := ""
	for _, nd := range normDests {
		if nd != p && !containsContainerPath(p, nd) {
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

func normaliseContainerPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if np := normaliseContainerPath(p); np != "" {
			out = append(out, np)
		}
	}
	return out
}

func normaliseContainerPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	return path.Clean("/" + p)
}

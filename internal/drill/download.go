package drill

import (
	"path"
	"slices"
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
			if slices.ContainsFunc(normaliseContainerPaths(v.Destinations), func(dest string) bool { return volumeSelectedNormalised(normPaths, dest, normDests) }) {
				total += v.Size
			}
		}
	}
	return total
}

// ChainMergeBytesFor returns the extra temporary bytes stageContainerChainMerged
// writes under staging/merged alongside the downloaded chain step archives and
// the final extracted drill files (#858). Single-step classic restores
// (len(DownloadSteps) <= 1) and deduplicated restores do not run the chain
// merge and need 0 extra bytes.
//
// For multi-step classic container chains (len(DownloadSteps) > 1),
// MergeContainerChainStagingSelected keeps all downloaded step directories on
// disk while writing:
//   - uncompressed merged tar archives for the selected files (bounded by
//     selectedBytes; unselected volumes and image.tar are never merged, and
//     the per-volume work tree is removed before final extraction into data/,
//     so peak extra usage beyond download + data is one copy of selectedBytes);
//   - copied metadata sidecars (config.json, template.xml, volumes.json) and
//     any unmapped volume archives (counted in each step's MergeBytes; Database
//     Dump files are NOT copied by selective merge and are excluded here).
func (l Listing) ChainMergeBytesFor(paths []string, selectedBytes int64) int64 {
	if len(l.DownloadSteps) <= 1 {
		return 0
	}
	if len(paths) == 0 {
		return l.DownloadBytesFor(nil)
	}
	var mergeBytes int64
	for _, step := range l.DownloadSteps {
		mergeBytes += max(step.MergeBytes, 0)
	}
	return max(selectedBytes, 0) + mergeBytes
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

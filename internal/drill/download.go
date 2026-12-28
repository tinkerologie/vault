package drill

import "github.com/tinkerologie/vault/internal/engine"

// TotalBytes returns the stored size of every drill-eligible file in s (base
// metadata, all mapped volume archives and the listings fetched with them,
// excluding image.tar and other sidecars).
func (s StepDownload) TotalBytes() int64 {
	total := max(s.BaseBytes, 0)
	for _, v := range s.Volumes {
		total += max(v.Size, 0)
	}
	return total
}

// DownloadBytesFor returns the archived bytes a drill will download to extract
// paths (#858). When DownloadSteps is populated (classic container items), only
// each step's base files and the volume archives selected by paths, with their
// listings, are counted; otherwise it falls back to DownloadBytes.
func (l Listing) DownloadBytesFor(paths []string) int64 {
	if len(l.DownloadSteps) == 0 {
		return max(l.DownloadBytes, 0)
	}
	selectAll := len(paths) == 0
	var total int64
	for _, step := range l.DownloadSteps {
		total += max(step.BaseBytes, 0)
		picked := engine.NewVolumeSelection(paths, step.AllDestinations)
		for _, v := range step.Volumes {
			if v.Size <= 0 {
				continue
			}
			if selectAll || picked.Any(v.Destinations) {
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

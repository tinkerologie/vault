package runner

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// drillContainerKey marks a restore context as an isolated Restore Drill of a
// classic container item so stageRestorePointItemFrom fetches only the files
// the drill needs (#858).
type drillContainerKey struct{}

func withDrillContainer(ctx context.Context) context.Context {
	return context.WithValue(ctx, drillContainerKey{}, true)
}

func isDrillContainer(ctx context.Context) bool {
	v, _ := ctx.Value(drillContainerKey{}).(bool)
	return v
}

// looksLikeContainerRestoreFiles detects a classic container item when
// stageRestorePointItem is called directly under engine.WithIsolatedDrill
// without going through ExtractForDrill or stageContainerChainMerged.
func looksLikeContainerRestoreFiles(files []storage.FileInfo) bool {
	for _, fi := range files {
		switch localRestoreName(path.Base(fi.Path)) {
		case "config.json", "volumes.json":
			return true
		}
	}
	return false
}

type drillFileKind int

const (
	drillFileSkip drillFileKind = iota
	drillFileBase
	drillFileVolume
)

// classifyContainerDrillFile classifies one stored file of a classic container
// Restore Point for an isolated Restore Drill (#858):
//
//   - image.tar* and per-volume listing/index sidecars are skipped;
//   - volume_*.tar* archives return drillFileVolume with their ".tar" base
//     name (matching engine.TarBaseName and volumes.json);
//   - everything else (config.json, volumes.json, template.xml,
//     image_meta.json, image_ref.json, database.* metadata/dumps) returns
//     drillFileBase.
func classifyContainerDrillFile(base string) (drillFileKind, string) {
	plain := strings.TrimSuffix(base, ".age")
	if strings.HasSuffix(plain, engine.ListingSuffix) || strings.HasSuffix(plain, engine.IndexSuffix) {
		return drillFileSkip, ""
	}
	tarBase := engine.TarBaseName(plain)
	if tarBase == "image.tar" {
		return drillFileSkip, ""
	}
	if strings.HasPrefix(tarBase, "volume_") && strings.HasSuffix(tarBase, ".tar") {
		return drillFileVolume, tarBase
	}
	return drillFileBase, ""
}

// classicVolumeEntry mirrors the fields of a classic container's volumes.json
// needed for drill listing and selective staging.
type classicVolumeEntry struct {
	Destination string `json:"destination"`
	BackedUp    bool   `json:"backed_up"`
	Archive     string `json:"archive,omitempty"`
	IsFile      bool   `json:"is_file,omitempty"`
}

func mapVolumeDestinations(vols []classicVolumeEntry) (map[string]string, []string) {
	byArchive := make(map[string]string, len(vols))
	allDests := make([]string, 0, len(vols))
	for _, v := range vols {
		if v.Destination == "" {
			continue
		}
		allDests = append(allDests, v.Destination)
		if v.Archive != "" {
			byArchive[engine.TarBaseName(v.Archive)] = v.Destination
		}
	}
	return byArchive, allDests
}

func readClassicVolumesJSON(adapter storage.Adapter, byName map[string]string, pass string) ([]classicVolumeEntry, bool, error) {
	p := byName["volumes.json"]
	if p == "" {
		p = byName["volumes.json.age"]
	}
	if p == "" {
		return nil, false, nil
	}
	rc, err := openDrillSidecar(adapter, p, pass)
	if err != nil {
		return nil, true, fmt.Errorf("reading volumes.json: %w", err)
	}
	var volumes []classicVolumeEntry
	err = bounded.DecodeJSON(rc, bounded.ManifestBytes, &volumes)
	_ = rc.Close()
	if err != nil {
		return nil, true, fmt.Errorf("reading volumes.json: %w", err)
	}
	return volumes, true, nil
}

// isChainMergeSidecar reports whether base is one of the plain metadata
// sidecars copied by engine.MergeContainerChainStagingSelected during a
// selective merge. Database Dump files (database.sql*, database.archive*,
// database.rdb*, database.meta.json, .dbdump_replay) are skipped by selective
// merge and return false.
func isChainMergeSidecar(base string) bool {
	switch strings.TrimSuffix(base, ".age") {
	case "config.json", "template.xml", "volumes.json", engine.ContainerImageRefFile:
		return true
	default:
		return false
	}
}

// buildContainerStepDownload computes the drill download breakdown for one
// classic container chain step (#858), matching stageContainerDrillFilter's
// exact selection rules so the staging budget reflects what will be fetched.
func buildContainerStepDownload(entries []storage.FileInfo, expected map[string]string, vols []classicVolumeEntry) drill.StepDownload {
	restoreFiles, _, err := selectRestoreObjects(entries, expected)
	if err != nil {
		restoreFiles = make([]storage.FileInfo, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir {
				restoreFiles = append(restoreFiles, e)
			}
		}
	}
	byArchive, allDests := mapVolumeDestinations(vols)
	sd := drill.StepDownload{AllDestinations: allDests}
	for _, fi := range restoreFiles {
		if fi.Size <= 0 {
			continue
		}
		base := path.Base(fi.Path)
		kind, tarBase := classifyContainerDrillFile(base)
		switch kind {
		case drillFileSkip:
			continue
		case drillFileVolume:
			if dest, ok := byArchive[tarBase]; ok {
				sd.Volumes = append(sd.Volumes, drill.VolumeDownload{Destination: dest, Size: fi.Size})
				continue
			}
			// Unmapped volume archive: conservatively always fetched and overlaid
			// whole by engine.MergeContainerChainStagingSelected.
			sd.BaseBytes += fi.Size
			sd.MergeBytes += fi.Size
		case drillFileBase:
			sd.BaseBytes += fi.Size
			if isChainMergeSidecar(base) {
				sd.MergeBytes += fi.Size
			}
		}
	}
	return sd
}

func readStagedVolumesJSON(manifestPath string, limit int64) ([]classicVolumeEntry, error) {
	f, err := os.Open(manifestPath) // #nosec G304 -- manifestPath is vault-controlled staging
	if err != nil {
		return nil, fmt.Errorf("reading volumes.json: %w", err)
	}
	var vols []classicVolumeEntry
	err = bounded.DecodeJSON(f, limit, &vols)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("reading volumes.json: %w", err)
	}
	return vols, nil
}

// stageContainerDrillFilter narrows restoreFiles for an isolated classic
// container Restore Drill (#858):
//
//   - image.tar* and listing/index sidecars are never downloaded;
//   - volumes.json (when present) is downloaded and checksum-verified first
//     into tmpDir so only volume archives matching engine.RestoreSelection are
//     downloaded (unmapped volume archives are kept conservatively);
//   - config/metadata and Database Dump artefacts stay in the download set and
//     receive normal checksum verification.
func (r *Runner) stageContainerDrillFilter(
	ctx context.Context,
	adapter storage.Adapter,
	restoreFiles []storage.FileInfo,
	tmpDir, passphrase, compression string,
	expected map[string]string,
	requireImageRef bool,
	concurrency int,
) ([]storage.FileInfo, int, error) {
	selection := engine.RestoreSelection(ctx)
	var byArchive map[string]string
	var allDests []string
	volManifestIdx := -1
	for i, fi := range restoreFiles {
		if localRestoreName(path.Base(fi.Path)) == "volumes.json" {
			volManifestIdx = i
			break
		}
	}
	alreadyDone := 0
	if volManifestIdx >= 0 {
		vfi := restoreFiles[volManifestIdx]
		if err := r.downloadRestoreFile(ctx, adapter, vfi, tmpDir, passphrase, compression, expected, nil, storage.RestorePartSize, concurrency); err != nil {
			return nil, 0, err
		}
		alreadyDone = 1
		vols, err := readStagedVolumesJSON(filepath.Join(tmpDir, "volumes.json"), bounded.ManifestBytes)
		if err != nil {
			return nil, 0, err
		}
		byArchive, allDests = mapVolumeDestinations(vols)
	}

	if requireImageRef {
		foundImageRef := false
		for _, fi := range restoreFiles {
			if localRestoreName(path.Base(fi.Path)) == engine.ContainerImageRefFile {
				foundImageRef = true
				break
			}
		}
		if !foundImageRef {
			return nil, 0, fmt.Errorf("missing required %s in restore point", engine.ContainerImageRefFile)
		}
	}
	for name := range expected {
		if localRestoreName(name) != engine.ContainerImageRefFile {
			continue
		}
		found := false
		for _, fi := range restoreFiles {
			if path.Base(fi.Path) == name {
				found = true
				break
			}
		}
		if !found {
			return nil, 0, fmt.Errorf("missing required %s in restore point", name)
		}
	}

	filtered := make([]storage.FileInfo, 0, len(restoreFiles))
	for i, fi := range restoreFiles {
		if i == volManifestIdx {
			continue // already downloaded and verified into tmpDir
		}
		kind, tarBase := classifyContainerDrillFile(path.Base(fi.Path))
		switch kind {
		case drillFileSkip:
			continue
		case drillFileVolume:
			if len(selection) > 0 {
				if dest, ok := byArchive[tarBase]; ok && !drill.VolumeSelected(selection, dest, allDests) {
					continue
				}
			}
			filtered = append(filtered, fi)
		case drillFileBase:
			filtered = append(filtered, fi)
		}
	}
	return filtered, alreadyDone, nil
}

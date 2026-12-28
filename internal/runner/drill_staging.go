package runner

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/vault/internal/contents"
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
	drillFileListing
)

// classifyContainerDrillFile classifies one stored file of a classic container
// Restore Point for an isolated Restore Drill (#858):
//
//   - image.tar* and per-volume index sidecars are skipped;
//   - listing sidecars return drillFileListing with the ".tar" base name of
//     their archive;
//   - volume_*.tar* archives return drillFileVolume with their ".tar" base
//     name (matching engine.TarBaseName and volumes.json);
//   - everything else (config.json, volumes.json, template.xml,
//     image_meta.json, image_ref.json, database.* metadata/dumps) returns
//     drillFileBase.
func classifyContainerDrillFile(base string) (drillFileKind, string) {
	plain := strings.TrimSuffix(base, ".age")
	if archive, ok := strings.CutSuffix(plain, engine.ListingSuffix); ok {
		return drillFileListing, engine.TarBaseName(archive)
	}
	if strings.HasSuffix(plain, engine.IndexSuffix) {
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

func volumeStep(vols []contents.Volume) *engine.VolumeStep {
	s := &engine.VolumeStep{Volumes: make([]engine.VolumeManifestEntry, len(vols))}
	for i, v := range vols {
		s.Volumes[i] = engine.VolumeManifestEntry(v)
	}
	return s
}

// drillArchives returns which volumes of the chain's last step a restore reads from
// each archive that a step's volumes.json names, and the paths of all volumes of the
// last step. That step finds a volume by its source, because the path in the
// container can have changed (#1088). newest is nil when nothing is known of it.
func drillArchives(vols []contents.Volume, newest *engine.VolumeStep) (map[string][]string, []string) {
	step := volumeStep(vols)
	if newest == nil {
		newest = step
	}
	return step.Readers(newest), newest.Destinations()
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
// deciding names the archives whose listing the merge needs.
func buildContainerStepDownload(entries []storage.FileInfo, expected map[string]string, vols []contents.Volume, newest *engine.VolumeStep, deciding map[string]bool) drill.StepDownload {
	restoreFiles, _, err := selectRestoreObjects(entries, expected)
	if err != nil {
		restoreFiles = make([]storage.FileInfo, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir {
				restoreFiles = append(restoreFiles, e)
			}
		}
	}
	byArchive, allDests := drillArchives(vols, newest)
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
		case drillFileListing:
			if !deciding[tarBase] {
				continue
			}
			if dests, ok := byArchive[tarBase]; ok {
				sd.Volumes = append(sd.Volumes, drill.VolumeDownload{Destinations: dests, Size: fi.Size})
				continue
			}
			sd.BaseBytes += fi.Size // the merge reads it, and does not copy it
		case drillFileVolume:
			if dests, ok := byArchive[tarBase]; ok {
				sd.Volumes = append(sd.Volumes, drill.VolumeDownload{Destinations: dests, Size: fi.Size})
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

func readStagedVolumesJSON(manifestPath string) ([]contents.Volume, error) {
	f, err := os.Open(manifestPath) // #nosec G304 -- manifestPath is vault-controlled staging
	if err != nil {
		return nil, fmt.Errorf("reading volumes.json: %w", err)
	}
	defer f.Close()
	return contents.DecodeVolumes(f)
}

// stageContainerDrillFilter narrows restoreFiles for an isolated classic
// container Restore Drill (#858):
//
//   - image.tar* and index sidecars are never downloaded, and of the listings
//     only those that say what the merge keeps of older steps (#1090);
//   - volumes.json (when present) is downloaded and checksum-verified first
//     into tmpDir so only volume archives matching engine.RestoreSelection are
//     downloaded (unmapped volume archives are kept conservatively);
//   - config/metadata and Database Dump artefacts stay in the download set and
//     receive normal checksum verification.
func (r *Runner) stageContainerDrillFilter(
	ctx context.Context,
	adapter storage.Adapter,
	pointID int64,
	restoreFiles []storage.FileInfo,
	tmpDir, passphrase, compression string,
	expected map[string]string,
	requireImageRef bool,
	concurrency int,
) ([]storage.FileInfo, int, error) {
	selection := engine.RestoreSelection(ctx)
	deciding := storedFilesFrom(ctx).deciding[pointID]
	var byArchive map[string][]string
	var picked engine.VolumeSelection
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
		vols, err := readStagedVolumesJSON(filepath.Join(tmpDir, "volumes.json"))
		if err != nil {
			return nil, 0, err
		}
		var allDests []string
		byArchive, allDests = drillArchives(vols, storedFilesFrom(ctx).newest)
		picked = engine.NewVolumeSelection(selection, allDests)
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
		case drillFileListing, drillFileVolume:
			if kind == drillFileListing && !deciding[tarBase] {
				continue
			}
			if len(selection) > 0 {
				if dests, ok := byArchive[tarBase]; ok && !picked.Any(dests) {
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

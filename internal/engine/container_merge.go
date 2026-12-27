package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// MergeContainerChainStaging merges per-chain-step staging directories for a
// classic container restore into a single directory that
// ContainerHandler.Restore can consume. Sidecar files (config.json,
// template.xml, volumes.json) are taken from the newest step that has them;
// the newest step containing either image_ref.json (digest-only) or image.tar*
// (archive, located via findArchive along with image_meta.json if present)
// supplies the image source without pairing a digest-only step with an older
// archive. Each volume_*.tar is the overlay of every step's archive, oldest
// first, so unchanged files from the base full backup survive a later partial
// differential/incremental archive (issue #320). Of a single-file mount only the
// newest archive is used (#1084). stepDirs MUST be ordered
// oldest first.
func MergeContainerChainStaging(ctx context.Context, stepDirs []string, outDir string) error {
	return MergeContainerChainStagingSelected(ctx, stepDirs, outDir, nil)
}

// MergeContainerChainStagingSelected is MergeContainerChainStaging that
// overlays only the selected container-internal paths (as a selective
// restore names them) from each step's volume archives, and skips a volume
// the selection names nothing in. A Restore Drill restores a few databases
// from a large container chain this way without unpacking every volume of
// every step (#793). An archive whose mount the step's volumes.json does not
// describe is overlaid whole, and the saved image is left out (a drill
// never loads it). A nil selection merges everything.
func MergeContainerChainStagingSelected(ctx context.Context, stepDirs []string, outDir string, selection []string) error {
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return fmt.Errorf("creating merge dir: %w", err)
	}

	// Plain sidecars: newest step wins.
	for _, name := range []string{"config.json", "template.xml", "volumes.json"} {
		for _, stepDir := range slices.Backward(stepDirs) {
			src := filepath.Join(stepDir, name)
			if _, err := os.Stat(src); err == nil {
				if err := mergeCopyFile(src, filepath.Join(outDir, name)); err != nil {
					return fmt.Errorf("merge sidecar %s: %w", name, err)
				}
				break
			}
		}
	}
	if err := mergeVolumeRoots(stepDirs, outDir); err != nil {
		return err
	}

	if err := checkMergeArchives(ctx, stepDirs, outDir, selection); err != nil {
		return err
	}

	// Image source: inspect the newest step first.
	// - If the newest step holds image_ref.json, copy it and stop (never pair
	//   a digest-only step with an older image.tar*).
	// - If the newest step holds image.tar*, copy it (on non-selective merges)
	//   plus image_meta.json if present and stop.
	// - Otherwise walk older steps newest-first: if an older step holds
	//   image_ref.json, refuse the damaged digest-only chain instead of
	//   silently pinning an older digest with newer volume data (#665); legacy
	//   archive-only chains still inherit image.tar* (and image_meta.json).
	if len(stepDirs) > 0 {
		newestDir := stepDirs[len(stepDirs)-1]
		newestRef := filepath.Join(newestDir, ContainerImageRefFile)
		if _, err := os.Stat(newestRef); err == nil {
			if err := mergeCopyFile(newestRef, filepath.Join(outDir, ContainerImageRefFile)); err != nil {
				return fmt.Errorf("merge image descriptor: %w", err)
			}
		} else if src, err := findArchive(newestDir, "image.tar"); err == nil {
			if selection == nil {
				if err := copyMergedImageArchive(newestDir, src, outDir); err != nil {
					return err
				}
			}
		} else {
			for _, stepDir := range slices.Backward(stepDirs[:len(stepDirs)-1]) {
				refSrc := filepath.Join(stepDir, ContainerImageRefFile)
				if _, err := os.Stat(refSrc); err == nil {
					return fmt.Errorf("digest-only container chain is missing %s in latest step", ContainerImageRefFile)
				}
				src, err := findArchive(stepDir, "image.tar")
				if err != nil {
					continue
				}
				if selection == nil {
					if err := copyMergedImageArchive(stepDir, src, outDir); err != nil {
						return err
					}
				}
				break
			}
		}
	}

	// Database Dump: the newest step's dump, its metadata and its replay
	// marker travel together. A dump is always a full copy, so an older
	// step's is never paired with newer volumes. A Restore Drill reads dumps
	// on its own path, so a selective merge leaves them out too.
	if selection == nil {
		if err := mergeNewestDatabaseDump(stepDirs[len(stepDirs)-1], outDir); err != nil {
			return err
		}
	}

	// Group each step's volume archives by the VOLUME they hold rather than by
	// the filename they happen to carry. A chain can span the #352 naming
	// change: the base full may be index-named (volume_0.tar) while a later
	// differential is stable-key named (volume_<hash>.tar). Grouping by raw
	// filename would leave those two as separate archives, so restore would
	// pick the differential alone and drop every unchanged file the base
	// full held — the issue #320 data-loss class, reintroduced across an
	// upgrade. Each step's volumes.json maps its archive names to mount
	// sources, which is the identity both naming schemes share.
	// When any step has such a map, the others have to agree with it.
	_, err := os.Stat(filepath.Join(outDir, "volumes.json"))
	chainMapped := err == nil
	perStep := make([]map[string]string, len(stepDirs))   // canonical base -> archive base in that step
	stepDests := make([]map[string]string, len(stepDirs)) // archive base -> mount destination
	stepAllDests := make([][]string, len(stepDirs))
	canonical := map[string]struct{}{}
	for i, dir := range stepDirs {
		if selection != nil {
			stepDests[i], stepAllDests[i] = stepVolumeDestinations(dir)
		}
		byCanonical, err := canonicalVolumeArchives(dir, chainMapped)
		if err != nil {
			return fmt.Errorf("step %d of the backup chain: %w", i+1, err)
		}
		perStep[i] = byCanonical
		for base := range byCanonical {
			canonical[base] = struct{}{}
		}
	}

	sorted := make([]string, 0, len(canonical))
	for b := range canonical {
		sorted = append(sorted, b)
	}
	sort.Strings(sorted)

	for _, base := range sorted {
		work := filepath.Join(outDir, base+".merge")
		if err := os.MkdirAll(work, 0o750); err != nil {
			return fmt.Errorf("creating work dir for %s: %w", base, err)
		}
		// Overlay each step's archive, oldest first. A step that did not
		// archive this volume (unchanged) simply has no matching archive.
		// Of a single file only the newest archive counts. An older one can hold
		// a folder that was at the same source, or a file with another name.
		var newest string
		var singleFile bool
		for i, dir := range slices.Backward(stepDirs) {
			if stepBase, ok := perStep[i][base]; ok {
				if newest = mergeSource(ctx, dir, stepBase); newest != "" {
					singleFile = holdsSingleFile(dir, stepBase)
					break
				}
			}
		}
		listing, listed := readStagedListing(newest)
		replay := NewChainReplay(nil)
		if listed {
			replay = NewChainReplay(&listing)
		}
		for i, dir := range stepDirs {
			stepBase, ok := perStep[i][base]
			if !ok {
				continue
			}
			archive, err := findArchive(dir, stepBase)
			if err != nil || singleFile && archive != newest {
				continue
			}
			var include []string
			if dest, known := stepDests[i][stepBase]; known {
				rels, selected := containerVolumeIncludes(selection, dest, stepAllDests[i])
				if !selected {
					continue
				}
				include = rels
			}
			if err := untarDirectoryFiltered(WithChainStep(ctx, replay, archive == newest), archive, work, include); err != nil {
				return fmt.Errorf("extracting %s from %s: %w", stepBase, dir, err)
			}
		}
		if listed {
			RestoreWarningsFrom(ctx).KeepListedLinks(work, listing)
		}
		// Re-tar the merged tree as a plain archive; findArchive checks the
		// plain name first and untarDirectory auto-detects compression.
		if err := tarDirectory(ctx, work, filepath.Join(outDir, base), nil, CompressionNone); err != nil {
			return fmt.Errorf("creating merged %s: %w", base, err)
		}
		if err := os.RemoveAll(work); err != nil {
			return fmt.Errorf("removing work dir for %s: %w", base, err)
		}
	}
	return nil
}

// ErrVolumeArchiveMissing reports a chain step whose volumes.json names an archive
// that is not there.
var ErrVolumeArchiveMissing = errors.New("a recorded volume archive is missing")

type unneededArchivesKey struct{}

// WithUnneededArchives names volume archives, by step directory and name up to
// ".tar", that a chain merge may find missing because the restore takes nothing
// from them.
func WithUnneededArchives(ctx context.Context, archives map[string]bool) context.Context {
	return context.WithValue(ctx, unneededArchivesKey{}, archives)
}

func unneededArchive(ctx context.Context, stepDir, base string) bool {
	archives, _ := ctx.Value(unneededArchivesKey{}).(map[string]bool)
	return archives[filepath.Join(stepDir, base)]
}

// mergeSource returns the path of a step's volume archive, or "" when the step
// has none. An unneeded archive that is gone still counts when its listing is
// there, because the listing says which files the volume held last.
func mergeSource(ctx context.Context, stepDir, base string) string {
	archive, err := findArchive(stepDir, base)
	if err == nil {
		return archive
	}
	if unneededArchive(ctx, stepDir, base) {
		for _, ext := range []string{"", ".gz", ".zst"} {
			archive := filepath.Join(stepDir, base+ext)
			if _, err := os.Stat(archive + ListingSuffix); err == nil {
				return archive
			}
		}
	}
	return ""
}

// checkMergeArchives fails when a step's volumes.json says that the step stored a
// volume whose archive is not there, unless the restore takes nothing from it.
// Merging without it would leave files out, or at an older version (#1085).
// volumes.json in outDir is the newest step's.
func checkMergeArchives(ctx context.Context, stepDirs []string, outDir string, selection []string) error {
	newest, mapped, err := readVolumeManifest(outDir)
	if err != nil || !mapped {
		return err
	}
	_, dests := stepVolumeDestinations(outDir)
	wanted := func(source string) bool {
		return slices.ContainsFunc(newest, func(e VolumeManifestEntry) bool {
			if e.Source != source || e.LeftOut() {
				return false
			}
			_, selected := containerVolumeIncludes(selection, e.Destination, dests)
			return selected
		})
	}
	// Of a single file only the newest archive counts, and what takes the place of
	// one is stored in full (#1084).
	stored, replaced := map[string]bool{}, map[string]bool{}
	for i, dir := range slices.Backward(stepDirs) {
		manifest, _, err := readVolumeManifest(dir)
		if err != nil {
			return fmt.Errorf("chain step %s: %w", dir, err)
		}
		for _, e := range manifest {
			if !e.BackedUp || e.Archive == "" || e.Source == "" || replaced[e.Source] || e.IsFile && stored[e.Source] || !wanted(e.Source) {
				continue
			}
			if _, err := resolveVolumeArchive(dir, e.Archive, e.Source, e.Index); err != nil && !unneededArchive(ctx, dir, TarBaseName(e.Archive)) {
				return fmt.Errorf("%w: %s of volume %s, in step %d of the backup chain", ErrVolumeArchiveMissing, filepath.Base(e.Archive), e.Destination, i+1)
			}
			stored[e.Source], replaced[e.Source] = true, e.IsFile
		}
	}
	return nil
}

// holdsSingleFile reports whether a chain step's volumes.json says that the
// archive holds a single-file mount.
func holdsSingleFile(stepDir, archiveBase string) bool {
	manifest, _, err := readVolumeManifest(stepDir)
	return err == nil && slices.ContainsFunc(manifest, func(me VolumeManifestEntry) bool {
		return me.IsFile && me.Archive != "" && TarBaseName(me.Archive) == archiveBase
	})
}

// readStagedListing reads the effective listing next to a staged archive. ok is false
// when there is none, or it cannot be read.
func readStagedListing(archive string) (listing TarIndex, ok bool) {
	f, err := os.Open(archive + ListingSuffix) // #nosec G304 — archive is in a vault-controlled staging directory
	if err != nil {
		return TarIndex{}, false
	}
	defer f.Close()
	listing, err = ReadTarIndex(f)
	return listing, err == nil
}

// stepVolumeDestinations maps each backed-up volume archive of a chain step
// to its container mount destination, from the step's volumes.json, and
// lists every destination. A step without a readable manifest maps nothing.
func stepVolumeDestinations(stepDir string) (map[string]string, []string) {
	out := map[string]string{}
	data, err := os.ReadFile(filepath.Join(stepDir, "volumes.json")) // #nosec G304 — stepDir is a vault-controlled staging directory
	if err != nil {
		return out, nil
	}
	var manifest []VolumeManifestEntry
	if json.Unmarshal(data, &manifest) != nil {
		return out, nil
	}
	var all []string
	for _, me := range manifest {
		if me.Destination == "" {
			continue
		}
		all = append(all, me.Destination)
		if me.Archive != "" {
			out[TarBaseName(me.Archive)] = me.Destination
		}
	}
	return out, all
}

// canonicalVolumeArchives maps each volume archive present in a chain step to
// the canonical name for the volume it holds, keyed canonical -> as-found.
//
// The canonical name is derived from the mount source recorded in the step's
// volumes.json, so an index-named archive and a stable-key-named archive for
// the same volume land on the same key and get overlaid. A step with no
// manifest (or an archive the manifest does not describe) keeps its own name,
// which preserves the previous filename-only behaviour for that archive. An
// unreadable step yields no archives, matching the merge's long-standing
// skip-the-step contract.
//
// chainMapped says that another step has a manifest. An archive that is named by
// position in a step without one is then identified by the step's config.json, or
// the merge fails: its files and those of the other steps would end up in two
// archives, of which a restore reads one (#1086).
func canonicalVolumeArchives(stepDir string, chainMapped bool) (map[string]string, error) {
	sourceByArchive := map[string]string{}
	unmapped := false
	if data, err := os.ReadFile(filepath.Join(stepDir, "volumes.json")); err == nil { // #nosec G304 — stepDir is a vault-controlled staging directory
		// A manifest that exists but will not parse must stop the merge.
		// Falling back to filename-only grouping here is what silently drops
		// a base full's data when the chain spans the #352 naming change.
		var manifest []VolumeManifestEntry
		if err := json.Unmarshal(data, &manifest); err != nil {
			return nil, fmt.Errorf("parsing volumes.json in chain step %s: %w", stepDir, err)
		}
		for _, me := range manifest {
			if me.Archive == "" || me.Source == "" {
				continue
			}
			sourceByArchive[TarBaseName(me.Archive)] = me.Source
		}
	} else if chainMapped && os.IsNotExist(err) {
		unmapped = true
		sourceByArchive = positionalVolumeSources(stepDir)
	}

	entries, err := os.ReadDir(stepDir)
	if err != nil {
		// Preserve the long-standing contract that an unreadable step is
		// skipped rather than failing the whole merge; the readable steps
		// still merge.
		return map[string]string{}, nil
	}

	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "volume_") {
			continue
		}
		base := TarBaseName(e.Name())
		canonicalBase := base
		if source, ok := sourceByArchive[base]; ok {
			canonicalBase = volumeArchiveBase(source)
		} else if unmapped && positionalArchive.MatchString(base) {
			return nil, fmt.Errorf("%w: %s, because the step has no volumes.json and its config.json does not say either", ErrVolumeUnknown, e.Name())
		}
		out[canonicalBase] = base
	}
	return out, nil
}

// ErrVolumeUnknown reports a volume archive that cannot be matched to a volume.
var ErrVolumeUnknown = errors.New("the backup does not say which volume an archive holds")

// positionalArchive matches the name an archive had before #352.
var positionalArchive = regexp.MustCompile(`^volume_[0-9]{1,9}\.tar$`)

// positionalVolumeSources maps the archive names that a step without volumes.json
// can have to their volumes' sources. The position in a name is that of the mount
// in the config.json of the same backup: every release that used such names wrote
// both from one inspection of the container.
func positionalVolumeSources(stepDir string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(filepath.Join(stepDir, "config.json")) // #nosec G304 — stepDir is a vault-controlled staging directory
	if err != nil {
		return out
	}
	var inspect struct {
		Mounts []struct{ Source string }
	}
	if json.Unmarshal(data, &inspect) != nil {
		return out
	}
	for i, mount := range inspect.Mounts {
		if mount.Source != "" {
			out[fmt.Sprintf("volume_%d.tar", i)] = mount.Source
		}
	}
	return out
}

// mergeVolumeRoots completes the merged volumes.json from the chain's steps.
func mergeVolumeRoots(stepDirs []string, outDir string) error {
	path := filepath.Join(outDir, "volumes.json")
	merged, err := os.ReadFile(path) // #nosec G304 — outDir is a vault-controlled staging directory
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading merged volumes.json: %w", err)
	}
	var steps [][]byte
	for _, stepDir := range stepDirs {
		if data, err := os.ReadFile(filepath.Join(stepDir, "volumes.json")); err == nil { // #nosec G304 — stepDir is a vault-controlled staging directory
			steps = append(steps, data)
		}
	}
	completed, err := completeVolumeRoots(merged, steps)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, completed, 0o600); err != nil {
		return fmt.Errorf("writing merged volumes.json: %w", err)
	}
	return nil
}

// completeVolumeRoots returns volumes, the newest volumes.json of a chain, with
// the owner and mode of each volume root it lacks, and whether the volume is a
// single file. A step that skipped a volume as unchanged did not record them, so
// they come from the step that last stored it. Without them a restore into a
// missing folder leaves it 0750 and owned by root, and a file is unpacked as if
// it were a folder (#1082). steps are oldest first. With nothing to add, volumes
// comes back as it is. A reviewed restore compares a digest of the result, so the
// review and the merge both call this.
func completeVolumeRoots(volumes []byte, steps [][]byte) ([]byte, error) {
	var manifest []VolumeManifestEntry
	if err := json.Unmarshal(volumes, &manifest); err != nil {
		return nil, fmt.Errorf("parsing volumes.json: %w", err)
	}
	completed := false
	for i := range manifest {
		entry := &manifest[i]
		if entry.SkipReason != SkipReasonUnchanged || entry.RootMode != 0 || entry.Source == "" {
			continue
		}
		for _, data := range slices.Backward(steps) {
			var step []VolumeManifestEntry
			if err := json.Unmarshal(data, &step); err != nil {
				return nil, fmt.Errorf("parsing volumes.json of an earlier chain step: %w", err)
			}
			stored := slices.IndexFunc(step, func(e VolumeManifestEntry) bool { return e.BackedUp && e.Source == entry.Source })
			if stored >= 0 {
				entry.RootMode, entry.RootUID, entry.RootGID = step[stored].RootMode, step[stored].RootUID, step[stored].RootGID
				entry.IsFile = step[stored].IsFile
				completed = completed || entry.RootMode != 0 || entry.IsFile
				break
			}
		}
	}
	if !completed {
		return volumes, nil
	}
	return json.Marshal(manifest)
}

// mergeNewestDatabaseDump copies the newest chain step's Database Dump
// artefacts into the merged staging directory.
func mergeNewestDatabaseDump(stepDir, outDir string) error {
	names := []string{DatabaseDumpMetaFile, DatabaseReplayMarker}
	if dump := findDatabaseDump(stepDir); dump != "" {
		names = append(names, filepath.Base(dump))
	}
	for _, name := range names {
		src := filepath.Join(stepDir, name)
		if info, err := os.Stat(src); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := mergeCopyFile(src, filepath.Join(outDir, name)); err != nil {
			return fmt.Errorf("merge database dump %s: %w", name, err)
		}
	}
	return nil
}

// TarBaseName strips any compression suffix, leaving the ".tar" base that
// findArchive probes.
func TarBaseName(name string) string {
	if before, _, ok := strings.Cut(name, ".tar"); ok {
		return before + ".tar"
	}
	return name
}

func copyMergedImageArchive(stepDir, archiveSrc, outDir string) error {
	if err := mergeCopyFile(archiveSrc, filepath.Join(outDir, filepath.Base(archiveSrc))); err != nil {
		return fmt.Errorf("merge image archive: %w", err)
	}
	metaSrc := filepath.Join(stepDir, "image_meta.json")
	if info, mErr := os.Stat(metaSrc); mErr == nil && info.Mode().IsRegular() {
		if err := mergeCopyFile(metaSrc, filepath.Join(outDir, "image_meta.json")); err != nil {
			return fmt.Errorf("merge image metadata: %w", err)
		}
	}
	return nil
}

func mergeCopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// Preserve the source's permission bits (e.g. config.json at 0600) instead
	// of os.Create's 0666&umask default.
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

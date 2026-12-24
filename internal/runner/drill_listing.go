package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// errDrillListingIncomplete reports a file list that would under-report the
// item: a Restore Drill must never pass an item because a database was left
// out of the list it checks against.
var errDrillListingIncomplete = errors.New("part of the backup's file list is missing or unreadable")

// ListForDrill returns what the backup recorded for one Backup Item of rp,
// in the paths a selective restore of the item takes: container-internal
// absolute paths for a container, item-relative paths for a folder.
//
//   - A deduplicated point lists its manifest; every volume sub-manifest must
//     be readable. Verified SQLite snapshots carry their mark.
//   - A classic point lists its effective listing (the item's state at this
//     point, whole chain included, with SQLite marks); every volume's listing
//     must be readable.
//   - A classic point without one (made before listings) lists the tar index
//     of every chain step that holds the item, merged. Every step must be
//     readable.
//
// DownloadBytes is the archived size of the item in every chain step a
// classic restore downloads. A backup with no list at all is
// drill.ErrNoListing.
func (r *Runner) ListForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType string) (drill.Listing, error) {
	listing, err := r.listFilesForDrill(ctx, rp, itemName, itemType)
	if itemType != "container" || (err != nil && !errors.Is(err, drill.ErrNoListing)) {
		return listing, err
	}
	// A container's Database Dump artefact is not one of its files: it is
	// read from the point's own records (#794), so a backup made before
	// file lists can still have its dump drilled.
	dump, derr := r.drillDumpRecord(ctx, rp, itemName)
	if derr != nil {
		return drill.Listing{}, derr
	}
	if err != nil {
		if dump == nil {
			return listing, err
		}
		return drill.Listing{Dump: dump}, nil
	}
	listing.Dump = dump
	return listing, nil
}

func (r *Runner) listFilesForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType string) (drill.Listing, error) {
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return drill.Listing{}, fmt.Errorf("getting job: %w", err)
	}
	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		return drill.Listing{}, fmt.Errorf("getting destination: %w", err)
	}
	if mID, isDedup := resolveManifestID(rp, itemName); isDedup {
		getManifest, closeRepo, err := r.OpenDedupManifestsContext(withReadOnlyDestination(ctx), dest)
		if err != nil {
			return drill.Listing{}, err
		}
		defer closeRepo()
		m, err := getManifest(mID)
		if err != nil {
			return drill.Listing{}, fmt.Errorf("reading the item's manifest: %w", err)
		}
		files, err := drillManifestFiles(itemType, m, getManifest)
		return drill.Listing{Files: files}, err
	}

	chain := []db.RestorePoint{rp}
	if rp.BackupType == "incremental" || rp.BackupType == "differential" {
		chain, err = r.BuildRestoreChain(rp)
		if err != nil || len(chain) < 2 {
			return drill.Listing{}, fmt.Errorf("the restore chain is incomplete: %w", errors.Join(err, errDrillListingIncomplete))
		}
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return drill.Listing{}, fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)
	pass := r.ResolvePassphrase()

	var listing drill.Listing
	var steps []db.RestorePoint
	for _, step := range chain {
		if members, known := step.BackedUpItems(); known {
			if _, ok := members[itemName]; !ok {
				continue
			}
		}
		steps = append(steps, step)
		if itemType != "container" {
			if sizes, ok := step.ItemSizes(); ok {
				listing.DownloadBytes += max(sizes[itemName], 0)
			}
		}
	}
	if len(steps) == 0 {
		return drill.Listing{}, drill.ErrNoListing
	}
	newest := chain[len(chain)-1]
	catalogs := make(map[int64]stepCatalog, len(steps))

	// The newest point's effective listing is the item as this point
	// restores it. A backup made before listings has none for any volume.
	eff, err := r.drillSidecarFiles(ctx, adapter, newest, itemName, itemType, engine.ListingSuffix, pass)
	if err != nil {
		return drill.Listing{}, err
	}
	catalogs[newest.ID] = stepCatalog{entries: eff.entries, vols: eff.vols}
	switch {
	case eff.found && len(eff.missing) == 0:
		listing.Files = eff.files
		if itemType == "container" {
			if err := r.populateContainerDownloadSteps(ctx, adapter, steps, itemName, pass, catalogs, &listing); err != nil {
				return drill.Listing{}, err
			}
		}
		return listing, nil
	case eff.found && len(eff.present) > 0:
		return drill.Listing{}, fmt.Errorf("volume %s: %w", eff.missing[0], errDrillListingIncomplete)
	}

	// No listing: merge every step's tar index. A volume may be archived
	// in an earlier step only, but each must be in at least one.
	merged := map[string]engine.TarIndexEntry{}
	newestStep := map[string]int{}
	covered := map[string]bool{}
	var missing []string
	for i, step := range steps {
		idx, err := r.drillSidecarFiles(ctx, adapter, step, itemName, itemType, engine.IndexSuffix, pass)
		if err != nil {
			return drill.Listing{}, err
		}
		catalogs[step.ID] = stepCatalog{entries: idx.entries, vols: idx.vols}
		if !idx.found {
			if len(steps) == 1 {
				return drill.Listing{}, drill.ErrNoListing
			}
			return drill.Listing{}, fmt.Errorf("chain step %d: %w", step.ID, errDrillListingIncomplete)
		}
		for _, v := range idx.present {
			covered[v] = true
		}
		missing = append(missing, idx.missing...)
		for _, f := range idx.files {
			merged[f.Path] = f
			newestStep[f.Path] = i
		}
	}
	// A sidecar archived in an older step than its database belongs to the
	// older database; restoring it beside the newer one replays a stale WAL.
	for p := range merged {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if base, ok := strings.CutSuffix(p, suffix); ok {
				if dbStep, listed := newestStep[base]; listed && newestStep[p] < dbStep {
					delete(merged, p)
				}
			}
		}
	}
	for _, v := range missing {
		if !covered[v] {
			return drill.Listing{}, fmt.Errorf("volume %s: %w", v, errDrillListingIncomplete)
		}
	}
	for _, f := range merged {
		listing.Files = append(listing.Files, f)
	}
	sort.Slice(listing.Files, func(i, j int) bool { return listing.Files[i].Path < listing.Files[j].Path })
	if itemType == "container" {
		if err := r.populateContainerDownloadSteps(ctx, adapter, steps, itemName, pass, catalogs, &listing); err != nil {
			return drill.Listing{}, err
		}
	}
	return listing, nil
}

// drillManifestFiles lists a deduplicated item's manifest. For a container,
// synthetic keys and skipped volumes are left out and every backed-up volume
// is expanded from its sub-manifest, which must be readable. Links are marked,
// so a drill never takes one for a database.
func drillManifestFiles(itemType string, m dedup.Manifest, getManifest func(dedup.ID) (dedup.Manifest, error)) ([]engine.TarIndexEntry, error) {
	entry := func(p string, e dedup.ManifestEntry) engine.TarIndexEntry {
		return engine.TarIndexEntry{Path: p, Size: e.Size, IsDir: e.IsDir, IsSymlink: os.FileMode(e.Mode)&os.ModeSymlink != 0 || e.Mode&0o170000 == 0o120000, SQLiteSnapshot: e.SQLiteSnapshot}
	}
	if err := m.ValidateLinks(); err != nil {
		return nil, fmt.Errorf("reading the item's manifest: %w", err)
	}
	var out []engine.TarIndexEntry
	if itemType != "container" { // a container's links are in its volumes
		for p := range m.Links {
			out = append(out, engine.TarIndexEntry{Path: p, IsSymlink: true})
		}
	}
	for p, e := range m.Files {
		if itemType != "container" {
			out = append(out, entry(p, e))
			continue
		}
		if engine.IsSyntheticContainerKey(p) {
			continue
		}
		if dest, ok := engine.ContainerVolumeFileDest(p); ok {
			out = append(out, entry(dest, e))
			continue
		}
		dest, ok := engine.ContainerVolumeDest(p)
		if !ok || engine.IsSkippedVolumeEntry(e) {
			continue
		}
		sub, err := getManifest(e.Chunks[0])
		if err != nil {
			return nil, fmt.Errorf("volume %s: %w: %w", dest, errDrillListingIncomplete, err)
		}
		if err := sub.ValidateLinks(); err != nil {
			return nil, fmt.Errorf("volume %s: %w", dest, err)
		}
		for sp := range sub.Links {
			out = append(out, engine.TarIndexEntry{Path: path.Join(dest, sp), IsSymlink: true})
		}
		for sp, se := range sub.Files {
			out = append(out, entry(path.Join(dest, sp), se))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// drillSidecarFiles reads one point's sidecar (suffix: listing or index) for
// an item. A container is read across every backed-up volume, each volume's
// paths prefixed with its container-internal destination; any one missing or
// unreadable is an error. found=false means the point has no such sidecar.
func (r *Runner) drillSidecarFiles(ctx context.Context, adapter storage.Adapter, rp db.RestorePoint, itemName, itemType, suffix, pass string) (sidecarFiles, error) {
	if err := ctx.Err(); err != nil {
		return sidecarFiles{}, err
	}
	itemPrefix := path.Join(rp.StoragePath, itemName)
	entries, err := adapter.List(itemPrefix)
	if err != nil {
		return sidecarFiles{}, fmt.Errorf("listing the item's files: %w", err)
	}
	byName := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.IsDir {
			byName[path.Base(e.Path)] = e.Path
		}
	}
	read := func(name string) (engine.TarIndex, bool, error) {
		p, ok := byName[name]
		if !ok {
			if p, ok = byName[name+".age"]; !ok {
				return engine.TarIndex{}, false, nil
			}
		}
		rc, err := openDrillSidecar(adapter, p, pass)
		if err != nil {
			return engine.TarIndex{}, true, err
		}
		defer rc.Close()
		idx, err := engine.ReadTarIndex(rc)
		return idx, true, err
	}

	if itemType == "container" {
		if _, ok := byName["volumes.json"]; ok || byName["volumes.json.age"] != "" {
			sf, err := drillVolumeFiles(adapter, byName, suffix, pass, read)
			sf.entries = entries
			return sf, err
		}
	}
	var names []string
	for base := range byName {
		if isSidecarBase(base, suffix) {
			names = append(names, strings.TrimSuffix(base, ".age"))
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return sidecarFiles{entries: entries}, nil
	}
	if len(names) > 1 {
		// A folder has one archive. Two lists cannot both be the item.
		return sidecarFiles{}, fmt.Errorf("%d %s sidecars for one item: %w", len(names), suffix, errDrillListingIncomplete)
	}
	idx, _, err := read(names[0])
	if err != nil {
		return sidecarFiles{}, fmt.Errorf("reading %s: %w: %w", names[0], errDrillListingIncomplete, err)
	}
	return sidecarFiles{files: idx.Files, found: true, entries: entries}, nil
}

type stepCatalog struct {
	entries []storage.FileInfo
	vols    []classicVolumeEntry
}

func (r *Runner) populateContainerDownloadSteps(
	ctx context.Context,
	adapter storage.Adapter,
	steps []db.RestorePoint,
	itemName, pass string,
	catalogs map[int64]stepCatalog,
	listing *drill.Listing,
) error {
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		cat, ok := catalogs[step.ID]
		if !ok {
			entries, err := adapter.List(path.Join(step.StoragePath, itemName))
			if err != nil {
				if storage.IsNotExist(err) {
					continue
				}
				return fmt.Errorf("listing step %d files: %w", step.ID, err)
			}
			byName := make(map[string]string, len(entries))
			for _, e := range entries {
				if !e.IsDir {
					byName[path.Base(e.Path)] = e.Path
				}
			}
			vols, _, _ := readClassicVolumesJSON(adapter, byName, pass)
			cat = stepCatalog{entries: entries, vols: vols}
		}
		sd := buildContainerStepDownload(cat.entries, parseItemChecksums(step.Metadata, itemName), cat.vols)
		listing.DownloadSteps = append(listing.DownloadSteps, sd)
		listing.DownloadBytes += sd.TotalBytes()
	}
	return nil
}

// sidecarFiles is one point's sidecar for an item. For a container, missing
// names the backed-up volumes whose sidecar this point does not hold and
// present those it does.
type sidecarFiles struct {
	files            []engine.TarIndexEntry
	found            bool
	missing, present []string
	entries          []storage.FileInfo
	vols             []classicVolumeEntry
}

// drillVolumeFiles merges a container's per-volume sidecars. A volume whose
// sidecar cannot be read is an error; one this point does not hold is
// reported in missing for the caller to judge.
func drillVolumeFiles(adapter storage.Adapter, byName map[string]string, suffix, pass string, read func(string) (engine.TarIndex, bool, error)) (sidecarFiles, error) {
	volumes, _, err := readClassicVolumesJSON(adapter, byName, pass)
	if err != nil {
		return sidecarFiles{}, fmt.Errorf("%w: %w", errDrillListingIncomplete, err)
	}
	out := sidecarFiles{found: true, vols: volumes}
	for _, v := range volumes {
		if !v.BackedUp || v.Archive == "" || v.Destination == "" {
			continue
		}
		idx, found, err := read(v.Archive + suffix)
		if err != nil {
			return sidecarFiles{}, fmt.Errorf("volume %s: %w: %w", v.Destination, errDrillListingIncomplete, err)
		}
		if !found {
			out.missing = append(out.missing, v.Destination)
			continue
		}
		out.present = append(out.present, v.Destination)
		for _, f := range idx.Files {
			if v.IsFile {
				f.Path = engine.ContainerVolumePath(v.Destination, "")
			} else {
				f.Path = engine.ContainerVolumePath(v.Destination, f.Path)
			}
			out.files = append(out.files, f)
		}
	}
	return out, nil
}

// openDrillSidecar opens a stored sidecar, decrypting an .age one.
func openDrillSidecar(adapter storage.Adapter, p, pass string) (io.ReadCloser, error) {
	rc, err := adapter.Read(p)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(p, ".age") {
		return rc, nil
	}
	if pass == "" {
		_ = rc.Close()
		return nil, errors.New("the file list is encrypted and no passphrase is configured")
	}
	dec, err := crypto.DecryptReader(pass, rc)
	if err != nil {
		_ = rc.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{dec, closeBoth{dec, rc}}, nil
}

type closeBoth [2]io.Closer

func (c closeBoth) Close() error { return errors.Join(c[0].Close(), c[1].Close()) }

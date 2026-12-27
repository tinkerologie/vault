package runner

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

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
	_, isDedup, err := rp.ItemManifest(itemName)
	if err != nil {
		return drill.Listing{}, err
	}
	chain := []db.RestorePoint{rp}
	if !isDedup && (rp.BackupType == "incremental" || rp.BackupType == "differential") {
		chain, err = r.BuildRestoreChain(rp)
		if err != nil || len(chain) < 2 {
			return drill.Listing{}, fmt.Errorf("the restore chain is incomplete: %w", errors.Join(err, contents.ErrIncomplete))
		}
	}
	listed, err := r.ItemContents(withReadOnlyDestination(ctx), dest, chain, contents.Query{Name: itemName, Type: itemType})
	if errors.Is(err, contents.ErrNoListing) {
		return drill.Listing{}, drill.ErrNoListing
	}
	if err != nil {
		return drill.Listing{}, err
	}
	if err := listed.Incomplete(); err != nil {
		return drill.Listing{}, err
	}
	// Beside a newer database, SQLite would replay a stale sidecar file.
	listing := drill.Listing{Files: slices.DeleteFunc(listed.Files, func(f engine.TarIndexEntry) bool { return listed.Stale[f.Path] })}
	if isDedup {
		return listing, nil
	}
	return listing, r.addDrillDownload(ctx, dest, chain, itemName, itemType, &listing)
}

// addDrillDownload records what a classic restore of the item downloads from
// each step of the chain that holds it.
func (r *Runner) addDrillDownload(ctx context.Context, dest db.StorageDestination, chain []db.RestorePoint, itemName, itemType string, listing *drill.Listing) error {
	var steps []db.RestorePoint
	for _, step := range chain {
		if !rpContainsItem(step, itemName) {
			continue
		}
		steps = append(steps, step)
		if itemType != "container" {
			if sizes, ok := step.ItemSizes(); ok {
				listing.DownloadBytes += max(sizes[itemName], 0)
			}
		}
	}
	if itemType != "container" {
		return nil
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)
	pass := r.ResolvePassphrase()
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		stored, err := contents.OpenItem(adapter, path.Join(step.StoragePath, itemName), pass)
		if storage.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("listing step %d files: %w", step.ID, err)
		}
		vols, _ := stored.Volumes() // without them every archive counts
		sd := buildContainerStepDownload(stored.Files(), parseItemChecksums(step.Metadata, itemName), vols)
		listing.DownloadSteps = append(listing.DownloadSteps, sd)
		listing.DownloadBytes += sd.TotalBytes()
	}
	return nil
}

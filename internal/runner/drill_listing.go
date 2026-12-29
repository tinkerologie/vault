package runner

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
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
	d, ctx, err := r.openForDrill(ctx, rp)
	if err != nil {
		return drill.Listing{}, err
	}
	defer d.close()
	listing, err := d.listFilesForDrill(ctx, rp, itemName, itemType)
	if itemType != "container" || (err != nil && !errors.Is(err, drill.ErrNoListing)) {
		return listing, err
	}
	// A container's Database Dump artefact is not one of its files: it is
	// read from the point's own records (#794), so a backup made before
	// file lists can still have its dump drilled.
	dump, derr := d.drillDumpRecord(ctx, rp, itemName)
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

// openForDrill returns a reader of the Destination that holds rp, and a context
// under which nothing writes to it.
func (r *Runner) openForDrill(ctx context.Context, rp db.RestorePoint) (*itemReader, context.Context, error) {
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return nil, nil, fmt.Errorf("getting job: %w", err)
	}
	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		return nil, nil, fmt.Errorf("getting destination: %w", err)
	}
	if err := dest.Check(destsupport.RestoreDrills); err != nil {
		return nil, nil, err
	}
	ctx = withReadOnlyDestination(ctx)
	return r.newItemReader(ctx, dest), ctx, nil
}

func (d *itemReader) listFilesForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType string) (drill.Listing, error) {
	_, isDedup, err := rp.ItemManifest(itemName)
	if err != nil {
		return drill.Listing{}, err
	}
	chain := []db.RestorePoint{rp}
	if !isDedup && (rp.BackupType == "incremental" || rp.BackupType == "differential") {
		chain, err = d.r.BuildRestoreChain(rp)
		if err != nil || len(chain) < 2 {
			return drill.Listing{}, fmt.Errorf("the restore chain is incomplete: %w", errors.Join(err, contents.ErrIncomplete))
		}
	}
	q := itemSteps(chain, contents.Query{Name: itemName, Type: itemType})
	listed, err := d.list(ctx, q)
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
	if itemType == "container" {
		if err := d.checkArchives(ctx, chain, q); err != nil {
			return drill.Listing{}, err
		}
	}
	return listing, d.addDrillDownload(ctx, chain, q, &listing)
}

// checkArchives fails when an archive that a restore of the container needs is
// not stored. The lists do not show that, and a restore passes over it.
func (d *itemReader) checkArchives(ctx context.Context, chain []db.RestorePoint, q contents.Query) error {
	volumes, err := d.Volumes(ctx, q)
	if errors.Is(err, contents.ErrMissing) {
		return nil // a backup without a volume map
	}
	if err != nil {
		return err
	}
	gaps := slices.DeleteFunc(volumes.Gaps, func(g contents.Gap) bool {
		if g.Volume != "" {
			return false
		}
		// An old Restore Point does not record its items. If it stores nothing
		// of this one, the container was added to the Job later.
		sizes, _ := chain[g.Step].ItemSizes()
		_, recorded := sizes[q.Name]
		stored, err := d.Open(q.Chain[g.Step].Dir)
		return !recorded && (storage.IsNotExist(err) || err == nil && len(stored.Files()) == 0)
	})
	return contents.Listing{Gaps: gaps}.Incomplete()
}

// addDrillDownload records what a classic restore of the item downloads from
// each step of the chain that holds it.
func (d *itemReader) addDrillDownload(ctx context.Context, chain []db.RestorePoint, q contents.Query, listing *drill.Listing) error {
	itemName, itemType := q.Name, q.Type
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
	var newest *engine.VolumeStep
	if len(steps) > 0 {
		if last, err := d.Open(path.Join(steps[len(steps)-1].StoragePath, itemName)); err == nil {
			if vols, err := last.Volumes(); err == nil {
				newest = volumeStep(vols)
			}
		}
	}
	deciding, err := decidingListings(ctx, &d.Reader, q, chain)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		stored, err := d.Open(path.Join(step.StoragePath, itemName))
		if storage.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("listing step %d files: %w", step.ID, err)
		}
		vols, _ := stored.Volumes() // without them every archive counts
		sd := buildContainerStepDownload(stored.Files(), step.ItemChecksums(itemName), vols, newest, deciding[step.ID])
		listing.DownloadSteps = append(listing.DownloadSteps, sd)
		listing.DownloadBytes += sd.TotalBytes()
	}
	return nil
}

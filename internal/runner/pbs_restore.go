package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/storage"
)

// Restore from a PBS Destination. The archive of an item becomes the staged
// files that the backup had, and the engine restores those with the same checks
// as for every other Destination.

// openPBSSnapshot opens the snapshot of a Restore Point. The caller closes both.
func openPBSSnapshot(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint) (*pbsdest.Destination, *pbs.Snapshot, db.PBSSnapshot, error) {
	record, found, err := rp.PBSSnapshot()
	if err == nil && !found {
		err = fmt.Errorf("restore point %d does not name a snapshot on Proxmox Backup Server", rp.ID)
	}
	if err != nil {
		return nil, nil, record, err
	}
	server, err := openPBS(dest, destsupport.Restore)
	if err != nil {
		return nil, nil, record, err
	}
	ref := pbsRef(record)
	snapshot, err := server.OpenSnapshot(ctx, ref, record.KeyFingerprint)
	if err != nil {
		_ = server.Close()
		return nil, nil, record, fmt.Errorf("opening the snapshot %s: %w", ref, err)
	}
	return server, snapshot, record, nil
}

// stagePBSItem fills tmpDir with the staged files of one item of any type, or
// with what withPBSSelection asks for. reviewed is what an operator approved:
// anything else in the snapshot is an error. It is nil for a direct restore.
func (r *Runner) stagePBSItem(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, itemName, tmpDir string, phaseStart, phaseEnd int, reporter restoreProgressReporter, reviewed []storage.FileInfo) error {
	item, err := openPBSItem(ctx, dest, rp, itemName, reporter.ItemType)
	if err != nil {
		return err
	}
	defer item.close()
	if reviewed != nil {
		if stored, err := item.objects(); err != nil || !slices.Equal(stored, reviewed) {
			return errors.Join(ErrReviewedRestoreChanged, err)
		}
	}
	archive, err := item.open(ctx)
	if err != nil {
		return err
	}
	pick, size, err := item.pickFiles(ctx, archive)
	if err != nil {
		return item.explain("reading", err)
	}

	r.reportRestoreProgress(reporter, phaseStart, "Preparing restore data")
	r.runLog(reporter.RunID, runLogLevelInfo,
		fmt.Sprintf("Downloading %s: archive=%s, size=%s", itemName, item.Archive, format.Bytes(float64(size))),
		map[string]any{"item_name": itemName, "archive": item.Archive, "size_bytes": size})
	var done int64
	due := everySecond()
	err = stageArchive(ctx, archive, tmpDir, pick, item.Size, func(n int64) {
		done += n
		engine.ReportDetail(ctx, itemName, engine.ProgressDetail{Phase: engine.PhaseTransferring, BytesDone: min(done, size), BytesTotal: size})
		if due() {
			r.reportRestoreProgress(reporter, scaleRestorePhaseProgress(phaseStart, phaseEnd, done, size), "Downloading")
		}
	})
	storage.DiagStatsFrom(ctx).AddBytesRead(done)
	if err != nil {
		return item.explain("downloading", err)
	}
	if reporter.ItemType == "container" && rp.ItemImageFormats()[itemName] == db.ImageFormatDigest {
		if _, err := os.Stat(filepath.Join(tmpDir, engine.ContainerImageRefFile)); err != nil {
			return fmt.Errorf("the archive of %q has no %s, which names its image: %w", itemName, engine.ContainerImageRefFile, err)
		}
	}
	r.reportRestoreProgress(reporter, phaseEnd, "Restore data ready")
	return nil
}

// checkPBSPoint is checkStoredPoint for a PBS Destination.
func (r *Runner) checkPBSPoint(ctx context.Context, dest db.StorageDestination, _ db.Job, rp db.RestorePoint, opts PreflightRestoreOptions) (checks []PreflightCheck, reachable bool) {
	reach := PreflightCheck{ID: "reachable", Label: "Storage reachable", Status: "ok", Detail: dest.Name}
	present := PreflightCheck{ID: "present", Label: "Backup present on storage", Status: "fail"}
	decrypt := PreflightCheck{ID: "decryptable", Label: "Decryptable", Status: "skip", Detail: "backup is not encrypted"}
	server, snapshot, record, err := openPBSSnapshot(ctx, dest, rp)
	_, recorded, recordErr := rp.PBSSnapshot()
	switch {
	case err == nil:
		defer func() { _ = server.Close() }()
		defer snapshot.Close()
	case errors.Is(err, pbs.ErrEncrypted), errors.Is(err, pbs.ErrWrongKey), errors.Is(err, pbs.ErrTampered):
		decrypt.Status, decrypt.Detail = "fail", redactStorageError(err.Error())
		return []PreflightCheck{decrypt}, true
	case recorded && recordErr == nil && !errors.Is(err, pbs.ErrSnapshotMissing) && !errors.Is(err, pbs.ErrOwner):
		reach.Status, reach.Detail = "fail", redactStorageError(err.Error())
		return []PreflightCheck{reach}, false
	default:
		present.Detail = redactStorageError(err.Error())
		return []PreflightCheck{reach, present}, true
	}

	names := opts.Items
	if len(names) == 0 {
		for _, item := range record.Items {
			names = append(names, item.Name)
		}
	}
	stored := snapshot.Archives()
	for _, name := range names {
		item, found := record.Item(name, opts.ItemTypes[name])
		if !found || !slices.Contains(stored, item.Archive) {
			present.Detail = fmt.Sprintf("the snapshot does not hold %q", name)
			return []PreflightCheck{reach, present}, true
		}
		if err := (&pbsItem{item, server, snapshot}).checkContent(); err != nil {
			present.Detail = redactStorageError(err.Error())
			return []PreflightCheck{reach, present}, true
		}
	}
	present.Status, present.Detail = "ok", fmt.Sprintf("snapshot with %d archive%s", len(stored), plural(len(stored)))
	if record.KeyFingerprint != "" {
		decrypt.Status, decrypt.Detail = "ok", "opened with the PBS keyfile of the Destination"
	}
	return []PreflightCheck{reach, present, decrypt}, true
}

// openSavedPBSContainers is openSavedContainers for a PBS Destination.
func openSavedPBSContainers(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint) (savedContainers, error) {
	server, snapshot, record, err := openPBSSnapshot(ctx, dest, rp)
	if err != nil {
		return savedContainers{}, err
	}
	return savedContainers{
		needs: func(ctx context.Context, name string) (engine.ContainerNetworkNeeds, error) {
			item, found := record.Item(name, "container")
			if !found {
				return engine.ContainerNetworkNeeds{}, fmt.Errorf("the snapshot does not hold %q", name)
			}
			it := &pbsItem{item, server, snapshot}
			if err := it.checkContent(); err != nil {
				return engine.ContainerNetworkNeeds{}, err
			}
			archive, err := it.open(ctx)
			if err != nil {
				return engine.ContainerNetworkNeeds{}, err
			}
			files, err := readPBSRootFiles(ctx, archive, map[string]int64{"config.json": engine.ContainerReviewMetadataLimit})
			if err != nil {
				return engine.ContainerNetworkNeeds{}, server.Explain(err)
			}
			return engine.SavedContainerNetworkNeeds(files.content["config.json"])
		},
		close: func() {
			snapshot.Close()
			_ = server.Close()
		},
	}, nil
}

// reviewPBSContainer reads what the review of a container restore needs, from
// exactly the content that objects names.
func reviewPBSContainer(ctx context.Context, dest db.StorageDestination, step ApprovedRestoreStep, name string) (engine.ContainerBackupMetadata, error) {
	var none engine.ContainerBackupMetadata
	fail := func(err error) error {
		if pbsGone(err) {
			return ErrReviewedRestoreChanged
		}
		log.Printf("runner: reviewing container %q on Proxmox Backup Server: %s", name, redactStorageError(err.Error()))
		return ErrApprovedStorageUnavailable
	}
	item, err := openPBSItem(ctx, dest, step.Point, name, "container")
	if err != nil {
		return none, fail(err)
	}
	defer item.close()
	stored, err := item.objects()
	if err != nil {
		return none, fail(err)
	}
	if !slices.Equal(stored, step.Objects) {
		return none, ErrReviewedRestoreChanged
	}
	archive, err := item.open(ctx)
	if err != nil {
		return none, fail(err)
	}
	const limit = engine.ContainerReviewMetadataLimit
	files, err := readPBSRootFiles(ctx, archive, map[string]int64{
		"config.json": limit, "volumes.json": limit, "template.xml": limit, engine.ContainerImageRefFile: engine.MaxContainerImageRefBytes,
	})
	if errors.Is(err, bounded.ErrTooLarge) {
		return none, err
	}
	if err != nil {
		return none, fail(item.explain("reading", err))
	}
	return engine.ContainerBackupMetadata{
		Files: files.names, Inspect: files.content["config.json"], Volumes: files.content["volumes.json"],
		Template: files.content["template.xml"], ImageRef: files.content[engine.ContainerImageRefFile],
	}, nil
}

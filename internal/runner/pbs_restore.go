package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"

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
	ref := pbs.Ref{Group: pbs.Group{Namespace: record.Namespace, Type: record.BackupType, ID: record.BackupID}, Time: record.BackupTime}
	snapshot, err := server.OpenSnapshot(ctx, ref, record.KeyFingerprint)
	if err != nil {
		_ = server.Close()
		return nil, nil, record, fmt.Errorf("opening the snapshot %s: %w", ref, err)
	}
	return server, snapshot, record, nil
}

// stagePBSItem fills tmpDir with the staged files of one item of any type.
func (r *Runner) stagePBSItem(ctx context.Context, dest db.StorageDestination, rp db.RestorePoint, itemName, tmpDir string, phaseStart, phaseEnd int, reporter restoreProgressReporter) error {
	server, snapshot, record, err := openPBSSnapshot(ctx, dest, rp)
	if err != nil {
		return err
	}
	defer func() { _ = server.Close() }()
	defer snapshot.Close()
	item, found := record.Item(itemName, reporter.ItemType)
	if !found {
		return fmt.Errorf("the snapshot of restore point %d does not hold %q", rp.ID, itemName)
	}
	archive, err := snapshot.OpenArchive(ctx, item.Archive)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the snapshot no longer holds the archive %s of %q", item.Archive, itemName)
	}
	if err != nil {
		return fmt.Errorf("opening the archive of %q: %w", itemName, server.Explain(err))
	}

	r.reportRestoreProgress(reporter, phaseStart, "Preparing restore data")
	r.runLog(reporter.RunID, runLogLevelInfo,
		fmt.Sprintf("Downloading %s: archive=%s, size=%s", itemName, item.Archive, format.Bytes(float64(item.Size))),
		map[string]any{"item_name": itemName, "archive": item.Archive, "size_bytes": item.Size})
	var done int64
	due := everySecond()
	err = stageArchive(ctx, archive, tmpDir, func(n int64) {
		done += n
		engine.ReportDetail(ctx, itemName, engine.ProgressDetail{Phase: engine.PhaseTransferring, BytesDone: min(done, item.Size), BytesTotal: item.Size})
		if due() {
			r.reportRestoreProgress(reporter, scaleRestorePhaseProgress(phaseStart, phaseEnd, done, item.Size), "Downloading")
		}
	})
	storage.DiagStatsFrom(ctx).AddBytesRead(done)
	if err != nil {
		return fmt.Errorf("downloading %q: %w", itemName, server.Explain(err))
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
	}
	present.Status, present.Detail = "ok", fmt.Sprintf("snapshot with %d archive%s", len(stored), plural(len(stored)))
	if record.KeyFingerprint != "" {
		decrypt.Status, decrypt.Detail = "ok", "opened with the PBS keyfile of the Destination"
	}
	return []PreflightCheck{reach, present, decrypt}, true
}

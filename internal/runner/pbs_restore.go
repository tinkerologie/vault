package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	snapshot, err := server.Client.OpenSnapshot(ctx, ref)
	if err != nil {
		_ = server.Close()
		return nil, nil, record, fmt.Errorf("opening the snapshot %s: %w", ref, server.Explain(err))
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
	server, snapshot, record, err := openPBSSnapshot(ctx, dest, rp)
	_, recorded, recordErr := rp.PBSSnapshot()
	switch {
	case err == nil:
		defer func() { _ = server.Close() }()
		defer snapshot.Close()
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
	return []PreflightCheck{reach, present, {ID: "decryptable", Label: "Decryptable", Status: "skip", Detail: "backup is not encrypted"}}, true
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
			config, err := readPBSRootFile(ctx, snapshot, item.Archive, "config.json", engine.ContainerReviewMetadataLimit)
			if err != nil {
				return engine.ContainerNetworkNeeds{}, server.Explain(err)
			}
			return engine.SavedContainerNetworkNeeds(config)
		},
		close: func() {
			snapshot.Close()
			_ = server.Close()
		},
	}, nil
}

// readPBSRootFile reads a small file in the root of an archive.
func readPBSRootFile(ctx context.Context, snapshot *pbs.Snapshot, archiveName, name string, limit int64) ([]byte, error) {
	archive, err := snapshot.OpenArchive(ctx, archiveName)
	if err != nil {
		return nil, err
	}
	var data []byte
	stop := errors.New("found")
	err = archive.Walk(ctx, func(e pbs.Entry, content io.Reader) error {
		if e.Path != name || content == nil {
			return nil
		}
		if e.Size > limit {
			return fmt.Errorf("%s in the archive %s is too large", name, archiveName)
		}
		var err error
		if data, err = io.ReadAll(io.LimitReader(content, limit)); err != nil {
			return err
		}
		return stop
	})
	if errors.Is(err, stop) {
		return data, nil
	}
	if err == nil {
		err = fmt.Errorf("the archive %s has no %s", archiveName, name)
	}
	return nil, err
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
)

// maxRunFolderDirs bounds the walk of a run folder that has no Restore
// Point: a bigger tree is kept rather than walked.
const maxRunFolderDirs = 1000

// runFolderCleanupTimeout bounds the cleanup, which runs while the run still
// holds its Destination locks.
const runFolderCleanupTimeout = 2 * time.Minute

// removeUndeliveredRunFolder removes Destination t's run folder when the run
// ended there without a Restore Point, so a cancelled or failed run does not
// leave an empty folder behind that retention never sees (#969). It is best
// effort: the run outcome never depends on it. The run still holds t's
// Destination lock (ADR 0006), so the cleanup is bounded by
// runFolderCleanupTimeout and abandoned when it overruns.
func (r *Runner) removeUndeliveredRunFolder(job db.Job, runID int64, t *fanoutTarget) {
	if t.restorePointID != 0 || t.basePath == "" {
		return
	}
	dest, base := t.dest, t.basePath
	r.runFinalizationStep(fmt.Sprintf("run-folder-cleanup-dest-%d", dest.ID), job.ID, runID, runFolderCleanupTimeout, func(ctx context.Context) {
		adapter, err := newRunAdapter(ctx, dest, destsupport.FileStorage)
		if err != nil {
			r.runLog(runID, runLogLevelWarn,
				fmt.Sprintf("Could not check run folder %q on %q for removal: %s", base, dest.Name, redactStorageError(err.Error())),
				map[string]any{"storage_dest_id": dest.ID, "path": base})
			return
		}
		defer storage.CloseAdapter(adapter)
		ctx, cancel := context.WithTimeout(ctx, runFolderCleanupTimeout)
		defer cancel()
		r.removeEmptyRunFolder(ctx, adapter, job, runID, dest, base)
	})
}

// removeEmptyRunFolder removes the run folder base on dest through adapter
// when it holds no files at all: no manifest and no item data. A folder with
// content, one outside job's own folder, or one a Restore Point of any Job
// covers is kept. Only a provider that removes a folder solely when it is
// empty is asked to remove anything; on the others (WebDAV, whose listing
// hides chunk folders and whose delete is recursive) the folder is left.
// It writes at most one run-log line.
func (r *Runner) removeEmptyRunFolder(ctx context.Context, adapter storage.Adapter, job db.Job, runID int64, dest db.StorageDestination, base string) {
	logData := map[string]any{"storage_dest_id": dest.ID, "destination": dest.Name, "path": base}
	warn := func(format string, args ...any) {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf(format, args...), logData)
	}
	cleaned, err := safepath.NormalizeRestorePointPath(base)
	if err != nil || path.Dir(cleaned) != path.Clean(job.Name) {
		warn("Kept run folder %q on %q: it is not a run folder of Job %q", base, dest.Name, job.Name)
		return
	}
	// Zero excludes no Job: a Restore Point of any Job, this one included,
	// keeps the folder.
	if err := r.refuseIfHeldByOtherJob(dest.ID, 0, cleaned); err != nil {
		warn("Kept run folder %q on %q: a Restore Point uses it", cleaned, dest.Name)
		return
	}

	dirs, files, err := walkRunFolder(ctx, adapter, cleaned)
	switch {
	case err != nil && storage.IsNotExist(err):
		return // nothing was written there
	case err != nil:
		warn("Could not check run folder %q on %q for removal: %s", cleaned, dest.Name, redactStorageError(err.Error()))
		return
	case files > 0:
		warn("Kept run folder %q on %q: no Restore Point was recorded, but it holds files", cleaned, dest.Name)
		return
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if ctxErr := ctx.Err(); ctxErr != nil {
			warn("Could not remove empty run folder %q on %q: %s", cleaned, dest.Name, ctxErr)
			return
		}
		err := removeEmptyDir(adapter, dirs[i])
		if errors.Is(err, storage.ErrDirRemovalUnsupported) {
			// An object store has no empty folders: with no files, the
			// prefix is already gone and there is nothing to report.
			if fi, statErr := adapter.Stat(cleaned); len(dirs) > 1 || (statErr == nil && fi.IsDir) {
				r.runLog(runID, runLogLevelInfo,
					fmt.Sprintf("Left empty run folder %q on %q: this Destination cannot remove only empty folders", cleaned, dest.Name), logData)
			}
			return
		}
		if err != nil && !storage.IsNotExist(err) {
			warn("Could not remove empty run folder %q on %q: %s", cleaned, dest.Name, redactStorageError(err.Error()))
			return
		}
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Removed empty run folder %q on %q: no Restore Point was recorded there", cleaned, dest.Name), logData)
}

// walkRunFolder lists the directories under base, base first and parents
// before children, and counts the files it meets. It stops at the first
// file, or when the tree has more than maxRunFolderDirs directories (counted
// as a file, so the folder is kept). ctx bounds every listing.
func walkRunFolder(ctx context.Context, adapter storage.Adapter, base string) (dirs []string, files int, err error) {
	dirs = []string{base}
	for i := 0; i < len(dirs); i++ {
		entries, listErr := storage.ListContext(ctx, adapter, dirs[i])
		if listErr != nil {
			if i > 0 && storage.IsNotExist(listErr) {
				continue
			}
			return nil, 0, listErr
		}
		for _, e := range entries {
			if !e.IsDir || !safepath.IsStrictDescendant(base, e.Path) {
				return dirs, 1, nil
			}
			if len(dirs) >= maxRunFolderDirs {
				return dirs, 1, nil
			}
			dirs = append(dirs, e.Path)
		}
	}
	return dirs, 0, nil
}

// removeEmptyDir removes dir only if it is empty, and reports
// storage.ErrDirRemovalUnsupported for a provider that cannot promise that.
func removeEmptyDir(adapter storage.Adapter, dir string) error {
	dr, ok := adapter.(interface{ RemoveEmptyDir(string) error })
	if !ok {
		return storage.ErrDirRemovalUnsupported
	}
	return dr.RemoveEmptyDir(dir)
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// ErrNotFlashBackup refuses a Flash Drive export of an item that is not a
// Flash Drive Backup.
var ErrNotFlashBackup = errors.New("this Backup Item is not a Flash Drive Backup")

// FlashExport is a Flash Drive Backup restored into private staging in
// boot-drive layout, ready to stream as a ZIP or a single file. Cleanup
// removes the staging and must always be called.
type FlashExport struct {
	Dir     string
	Options flash.Options
	Cleanup func()
}

// StageFlashExport restores itemName from rp into a private staging folder
// for a download, through the same restore path (chains, deduplicated and
// encrypted points) as any restore, so the export is exactly what a restore
// would write. filePaths limits it to the chosen entries (archive-relative,
// as the file picker sends them). Unless keepAutostart is set the staged
// config/disk.cfg gets startArray="no"; the stored Restore Point is never
// changed. Like every untracked restore it refuses with ErrRunnerBusy while
// another task holds the runner, and holds the runner only while staging.
func (r *Runner) StageFlashExport(ctx context.Context, rp db.RestorePoint, itemName, passphrase string, filePaths []string, keepAutostart bool) (FlashExport, error) {
	opts, ok, err := r.FlashRestorePoint(rp, itemName, "folder")
	if err != nil {
		return FlashExport{}, err
	}
	if !ok {
		return FlashExport{}, ErrNotFlashBackup
	}
	release, err := r.acquireUntrackedRestore()
	if err != nil {
		return FlashExport{}, err
	}
	defer release()

	stageOverride, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	stage, cleanup, err := tempdir.CreateRestoreDir(tempdir.StorageConfig{}, stageOverride)
	if err != nil {
		return FlashExport{}, fmt.Errorf("creating export staging: %w", err)
	}
	dir := filepath.Join(stage, "boot")
	ctx = withFlashKeepAutostart(ctx, keepAutostart)
	if err := r.restoreItemChain(ctx, rp, itemName, "folder", dir, passphrase, filePaths, false, restoreProgressReporter{}); err != nil {
		cleanup()
		if _, onPBS, _ := rp.PBSSnapshot(); onPBS && ctx.Err() == nil && !errors.Is(err, engine.ErrEntriesMissing) {
			err = &ContentsError{Gone: pbsGone(err), err: err}
		}
		return FlashExport{}, err
	}
	return FlashExport{Dir: dir, Options: opts, Cleanup: cleanup}, nil
}

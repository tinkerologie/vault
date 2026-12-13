package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
)

// errFlashInPlace is ErrBootOverwrite for a restore with no destination: the
// original location of a Flash Drive Backup is always the live boot drive.
var errFlashInPlace = fmt.Errorf("%w (its original location is the running server's boot drive)", flash.ErrBootOverwrite)

// FlashRestorePoint reports whether itemName in rp is a Flash Drive Backup,
// including legacy points recognised through the Job's flash-preset item.
func (r *Runner) FlashRestorePoint(rp db.RestorePoint, itemName, itemType string) (flash.Options, bool, error) {
	if itemType != "" && itemType != "folder" {
		return flash.Options{}, false, nil
	}
	items, err := r.db.GetJobItems(rp.JobID)
	if err != nil {
		return flash.Options{}, false, fmt.Errorf("loading Job items to check for a Flash Drive Backup: %w", err)
	}
	opts, ok := flash.FromRestorePoint(rp, itemName, items)
	return opts, ok, nil
}

// CheckFlashRestoreTarget is the boot-drive trust boundary every restore
// entry point shares: a Flash Drive Backup may never be restored in place
// (blank destination) or onto any path that is, or reaches, the live boot
// drive. Other items pass.
func (r *Runner) CheckFlashRestoreTarget(rp db.RestorePoint, itemName, itemType, destination string) error {
	_, ok, err := r.FlashRestorePoint(rp, itemName, itemType)
	if err != nil || !ok {
		return err
	}
	return checkFlashDestination(destination)
}

func checkFlashDestination(destination string) error {
	if strings.TrimSpace(destination) == "" {
		return errFlashInPlace
	}
	return flash.CheckRestoreTarget(destination)
}

type flashKeepAutostartKey struct{}

// withFlashKeepAutostart turns off the startArray safeguard for a restore
// whose operator asked to keep disk.cfg exactly as backed up.
func withFlashKeepAutostart(ctx context.Context, keep bool) context.Context {
	if !keep {
		return ctx
	}
	return context.WithValue(ctx, flashKeepAutostartKey{}, true)
}

func flashKeepAutostart(ctx context.Context) bool {
	keep, _ := ctx.Value(flashKeepAutostartKey{}).(bool)
	return keep
}

// restoreFlashItem wraps a Flash Drive item restore: it refuses the live
// boot drive, extracts into the destination in boot-drive layout (a
// config-scope backup lands under <destination>/config), and then, unless the
// operator opted out, sets startArray="no" in the extracted config/disk.cfg.
// The stored Restore Point is never touched.
func (r *Runner) restoreFlashItem(ctx context.Context, opts flash.Options, destination string, filePaths []string, runID int64, restore func(dest string) error) error {
	if err := checkFlashDestination(destination); err != nil {
		return err
	}
	extractTo := opts.ExtractionDir(destination)
	if err := checkFlashDestination(extractTo); err != nil {
		return err
	}
	if err := restore(extractTo); err != nil {
		return err
	}
	if flashKeepAutostart(ctx) || !opts.WritesDiskCfg(filePaths) {
		return nil
	}
	changed, err := flash.DisableArrayAutostartIn(destination)
	if err != nil {
		return fmt.Errorf("applying the startArray safeguard: %w", err)
	}
	if changed {
		r.runLog(runID, runLogLevelInfo, `Set startArray="no" in the restored config/disk.cfg so the array does not start on its own`, nil)
	}
	return nil
}

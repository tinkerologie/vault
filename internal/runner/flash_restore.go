package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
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
// entry point shares. A Flash Drive Backup may never be restored in place
// (blank destination) or onto any path that is, or reaches, the live boot
// drive. Any other item may not be restored over /boot, /boot/config or a
// folder that contains them (flash.ErrBootDriveRoot): that also covers an
// older Flash Drive Restore Point whose Job item has since lost the preset.
func (r *Runner) CheckFlashRestoreTarget(ctx context.Context, rp db.RestorePoint, itemName, itemType, destination string) error {
	_, ok, err := r.FlashRestorePoint(rp, itemName, itemType)
	if err != nil {
		return err
	}
	if ok {
		return checkFlashDestination(destination)
	}
	return r.checkBootDriveRoot(ctx, rp, itemName, itemType, destination)
}

// checkBootDriveRoot applies flash.CheckBootRootTarget to where a restore
// writes: destination when set, otherwise a folder item's original path. A
// folder with a backup step that this server did not make also gets
// engine.CheckOtherServerFolderTarget.
func (r *Runner) checkBootDriveRoot(ctx context.Context, rp db.RestorePoint, itemName, itemType, destination string) error {
	target := destination
	if strings.TrimSpace(target) == "" {
		if itemType != "" && itemType != "folder" {
			return nil
		}
		target = r.folderOriginalPath(rp.JobID, itemName)
	}
	if err := flash.CheckBootRootTarget(target); err != nil {
		return err
	}
	if target != "" && (itemType == "folder" || destination == "") && r.itemMadeElsewhere(ctx, rp, itemName) {
		return engine.CheckOtherServerFolderTarget(target)
	}
	return nil
}

// folderOriginalPath is the configured path of the Job's folder item named
// itemName, or "" when there is none.
func (r *Runner) folderOriginalPath(jobID int64, itemName string) string {
	items, err := r.db.GetJobItems(jobID)
	if err != nil {
		return ""
	}
	for _, it := range items {
		if it.ItemName != itemName || it.ItemType != "folder" {
			continue
		}
		var s struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(it.Settings), &s) == nil {
			return s.Path
		}
	}
	return ""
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
	safeguard := !flashKeepAutostart(ctx) && opts.WritesDiskCfg(filePaths)
	var root *os.Root
	if safeguard {
		// Pinned before the restore, so the rewrite afterwards goes to
		// this folder even if its path is swapped for a link meanwhile.
		pinned, err := flash.PinRestoreRoot(destination)
		if err != nil {
			return err
		}
		root = pinned
		defer root.Close()
	}
	if err := restore(extractTo); err != nil {
		return err
	}
	if !safeguard {
		return nil
	}
	res, err := flash.DisableArrayAutostartInRoot(root)
	if err != nil {
		return fmt.Errorf("applying the startArray safeguard: %w", err)
	}
	r.logArrayStartSafeguard(runID, res)
	return nil
}

// logArrayStartSafeguard records what the Array Start Safeguard changed, and
// warns about a startArray value it does not recognise and left alone.
func (r *Runner) logArrayStartSafeguard(runID int64, res flash.AutostartResult) {
	if res.Changed {
		r.runLog(runID, runLogLevelInfo, fmt.Sprintf(`Changed startArray from %s to "no" in the restored config/disk.cfg so the array does not start on its own`, res.Before), nil)
	}
	if res.Unrecognised != "" {
		msg := fmt.Sprintf(`The restored config/disk.cfg has startArray=%s, which Vault does not recognise and left as it is. Set it to "no" before the first boot so the array does not start on its own`, res.Unrecognised)
		r.runLog(runID, runLogLevelWarn, msg, nil)
		if runID == 0 {
			log.Printf("runner: %s", msg)
		}
	}
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/maintlock"
)

// This file is the Runner's side of Restore Drills (#793, ADR 0016). The
// drill package decides what to drill and records it; the Runner restores one
// Backup Item into the drill's staging through the ordinary restore path.

// errDrillRepositoryMissing refuses to create a deduplicated repository while
// drilling: a drill only reads from the Destination.
var errDrillRepositoryMissing = errors.New("the Destination has no deduplicated repository; a Restore Drill never creates one")

type readOnlyDestinationKey struct{}

// withReadOnlyDestination marks ctx as work that must never write to the
// Destination.
func withReadOnlyDestination(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyDestinationKey{}, true)
}

func destinationReadOnly(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyDestinationKey{}).(bool)
	return v
}

// AdmitDrill reserves Runner admission for a Restore Drill without taking the
// run slot, as verification does, so a drill never blocks a Backup Run. The
// returned context is cancelled when the daemon starts draining, and shutdown
// waits until done is called.
func (r *Runner) AdmitDrill() (context.Context, func(), error) {
	if !r.tryMarkStart() {
		return nil, nil, ErrRunnerDraining
	}
	ctx, cancel := r.verifyContext()
	return ctx, func() {
		cancel()
		r.markFinish()
	}, nil
}

// ExtractForDrill restores only paths of one container or folder Backup Item
// of rp into dir, a Vault-owned Restore Drill staging directory. It is the
// ordinary selective restore (chains, deduplicated and encrypted points) in
// isolated drill mode: container volumes land under dir and no image is
// loaded, and no container is stopped, created or started. Every scratch file
// the restore makes (downloaded archives, sidecars) goes under scratch. It
// reads from the Destination only, holding the Destination's shared
// maintenance lock so deduplicated garbage collection and orphan deletion
// cannot remove what it reads; waiting for that lock ends with ctx.
func (r *Runner) ExtractForDrill(ctx context.Context, rp db.RestorePoint, itemName, itemType string, paths []string, dir, scratch string) error {
	if itemType != "container" && itemType != "folder" {
		return fmt.Errorf("%s Backup Items cannot be drilled", itemType)
	}
	if dir == "" || !filepath.IsAbs(dir) || scratch == "" || !filepath.IsAbs(scratch) {
		return errors.New("drill staging must be an absolute path")
	}
	if len(paths) == 0 {
		// An empty selection means the whole item to the restore path.
		return errors.New("a Restore Drill restores only the files it checks")
	}
	if _, isFlash, err := r.FlashRestorePoint(rp, itemName, itemType); err != nil {
		return err
	} else if isFlash {
		return errors.New("flash drive backups are not drilled")
	}
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return fmt.Errorf("getting job: %w", err)
	}
	release, err := maintlock.HoldDestinationContext(ctx, r.db, job.StorageDestID)
	if err != nil {
		return fmt.Errorf("waiting for Destination maintenance to finish: %w", err)
	}
	defer release()
	ctx = withReadOnlyDestination(engine.WithRestoreScratch(engine.WithIsolatedDrill(ctx), scratch))
	restore := r.restoreItemChain
	if r.drillRestoreFn != nil {
		restore = r.drillRestoreFn
	}
	return restore(ctx, rp, itemName, itemType, dir, r.resolvePassphrase(), paths, false, restoreProgressReporter{})
}

// LogActivity records an Activity Log entry and tells the UI.
func (r *Runner) LogActivity(level, category, message string, details map[string]any) {
	r.logActivity(level, category, message, structuredDetails(details))
}

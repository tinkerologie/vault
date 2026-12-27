package destinations

import (
	"errors"
	"fmt"
	"log"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/runner"
)

// DeleteOptions says how far a delete may go.
type DeleteOptions struct {
	// Force deletes a Destination that is still in use: its Primary Jobs are
	// disabled and its Restore Points can no longer be restored.
	Force bool
	// Files also deletes the backup files Vault manages on the Destination.
	Files bool
}

// Deleted reports what a delete did besides removing the Destination.
type Deleted struct {
	// DisabledJobs had it as their Primary Destination.
	DisabledJobs int
	// DetachedJobs had it as a Secondary Destination, and stay enabled.
	DetachedJobs int
	// OrphanedRestorePoints were stored on it.
	OrphanedRestorePoints int
	// CleanupErr says which backup files could not be deleted.
	CleanupErr error
}

// Delete removes the Destination at id and runs the effects. It holds the
// exclusive claim (ADR 0006) throughout, file cleanup included, so no Backup
// Run, import or sync can use the Destination while it goes away (#857).
//
// It refuses with ErrReadOnlyLegacyDelete, ErrBusy or, without Force, an
// *InUseError. With Files it also refuses, before it deletes anything, when the
// cleanup cannot run: ErrNotFound, ErrNoRunner or runner.ErrCleanupUnavailable.
// A cleanup that only partly worked still deletes the Destination.
func (i *Intake) Delete(id int64, opts DeleteOptions) (Deleted, error) {
	dest, err := i.db.GetStorageDestination(id)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return Deleted{}, fmt.Errorf("read storage destination %d: %w", id, err)
	}
	if dest.IsReadOnlyLegacy() {
		return Deleted{}, ErrReadOnlyLegacyDelete
	}

	// Count under the claim: a Backup Run that ended just before it may have
	// recorded a Restore Point, whose files the cleanup would delete.
	release, claimed := maintlock.TryExclusiveDestination(i.db, id)
	if claimed {
		defer release()
	}
	use, err := i.use(id)
	if err != nil {
		return Deleted{}, err
	}
	if opts.Files && !opts.Force && (use.PrimaryJobs > 0 || use.RestorePoints > 0) {
		return Deleted{}, use
	}
	if !claimed {
		return Deleted{}, ErrBusy
	}

	out := Deleted{DetachedJobs: use.SecondaryJobs, OrphanedRestorePoints: use.RestorePoints}
	if opts.Files {
		dest, err := i.beginCleanup(id)
		if err != nil {
			return Deleted{}, err
		}
		defer i.endCleanup(id)
		if i.runner == nil {
			return Deleted{}, ErrNoRunner
		}
		if out.CleanupErr = i.runner.CleanupStorageDestinationHeld(dest); out.CleanupErr != nil {
			if errors.Is(out.CleanupErr, runner.ErrCleanupUnavailable) {
				return Deleted{}, out.CleanupErr
			}
			log.Printf("Warning: failed to clean up files for storage %d: %v", id, out.CleanupErr)
		}
	}
	err = i.locked(func() error { return i.deleteRecord(id, opts.Force, use, &out) })
	if out.DisabledJobs > 0 && i.reload != nil {
		// Also when the delete then failed, because the Jobs stay disabled.
		if reloadErr := i.reload(); reloadErr != nil {
			log.Printf("Warning: scheduler reload failed: %v", reloadErr)
		}
	}
	if err != nil {
		return Deleted{}, err
	}
	if out.DisabledJobs > 0 || out.DetachedJobs > 0 {
		log.Printf("storage: deleted destination %d, disabled %d dependent job(s) and detached %d secondary job reference(s)", id, out.DisabledJobs, out.DetachedJobs)
	}
	i.applyEffects(
		map[string]any{"type": "config_changed", "entity": "jobs"},
		anomaly.ScopeDeletedEvent("destination_id", id),
	)
	return out, nil
}

// use counts what still depends on the Destination.
func (i *Intake) use(id int64) (*InUseError, error) {
	var use InUseError
	for _, c := range []struct {
		into  *int
		count func(int64) (int, error)
	}{
		{&use.PrimaryJobs, i.db.CountJobsByStorageDestID},
		{&use.SecondaryJobs, i.db.CountSecondaryJobsByStorageDestID},
		{&use.RestorePoints, i.db.CountRestorePointsByStorageDestID},
	} {
		n, err := c.count(id)
		if err != nil {
			return nil, fmt.Errorf("count what uses storage destination %d: %w", id, err)
		}
		*c.into = n
	}
	return &use, nil
}

// deleteRecord deletes the record and detaches the Jobs that name it.
func (i *Intake) deleteRecord(id int64, force bool, use *InUseError, out *Deleted) error {
	if !force {
		// This counts again inside the delete's own transaction.
		err := i.db.DeleteStorageDestinationUnlessInUse(id)
		if inUse, ok := errors.AsType[*db.StorageDestinationInUseError](err); ok {
			return &InUseError{PrimaryJobs: inUse.PrimaryJobs, SecondaryJobs: use.SecondaryJobs, RestorePoints: inUse.RestorePoints}
		}
		return err
	}
	// A Job left enabled would keep starting runs that have nowhere to write.
	if use.PrimaryJobs > 0 {
		var err error
		if out.DisabledJobs, err = i.db.DisableJobsByStorageDestID(id); err != nil {
			return err
		}
	}
	return i.db.DeleteStorageDestination(id)
}

// beginCleanup marks the Destination's location as being emptied and returns
// the Destination. The cleanup itself refuses a location another Destination
// uses; until endCleanup, checkLocation keeps new ones out, because the cleanup
// would delete their backups too. This needs no lock while files are deleted.
func (i *Intake) beginCleanup(id int64) (dest db.StorageDestination, err error) {
	err = i.locked(func() error {
		dest, err = i.db.GetStorageDestination(id)
		if errors.Is(err, db.ErrNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("read storage destination %d: %w", id, err)
		}
		i.emptying[id] = dest
		return nil
	})
	return dest, err
}

func (i *Intake) endCleanup(id int64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.emptying, id)
}

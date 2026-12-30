package destinations

import (
	"errors"
	"fmt"
	"log"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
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
	if err == nil && opts.Files {
		if err := dest.Check(destsupport.DeleteAllFiles); err != nil {
			return Deleted{}, fmt.Errorf("%w: %w", runner.ErrCleanupUnavailable, err)
		}
	}

	release, claimed := maintlock.TryExclusiveDestination(i.db, id)
	if claimed {
		defer release()
	}
	if claimed && opts.Files {
		// Before the count, so that no Job can start to use it after that.
		if dest, err = i.beginCleanup(id); err != nil {
			return Deleted{}, err
		}
		defer i.endCleanup(id)
	}
	// Count under the claim: a Backup Run that ended just before it may have
	// recorded a Restore Point, whose files the cleanup would delete.
	counted, err := i.db.CountStorageDestinationUse(id)
	if err != nil {
		return Deleted{}, err
	}
	use := InUseError(counted)
	if opts.Files && !opts.Force && (use.PrimaryJobs > 0 || use.RestorePoints > 0) {
		return Deleted{}, &use
	}
	if !claimed {
		return Deleted{}, ErrBusy
	}

	out := Deleted{DetachedJobs: use.SecondaryJobs, OrphanedRestorePoints: use.RestorePoints}
	if opts.Files {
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
	err = i.locked(func(*probes) error {
		out.DisabledJobs, err = i.deleteRecord(id, opts.Force, use.SecondaryJobs)
		return err
	})
	if err != nil {
		return Deleted{}, err
	}
	if out.DisabledJobs > 0 && i.reload != nil {
		if err := i.reload(); err != nil {
			log.Printf("Warning: scheduler reload failed: %v", err)
		}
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

// deleteRecord deletes the record, detaches the Jobs that name it and returns
// how many it disabled. That happens in one transaction, so it also covers a Job
// that was saved after the count.
func (i *Intake) deleteRecord(id int64, force bool, secondaryJobs int) (disabledJobs int, err error) {
	if force {
		return i.db.DeleteStorageDestination(id)
	}
	// This counts again inside the delete's own transaction.
	err = i.db.DeleteStorageDestinationUnlessInUse(id)
	if inUse, ok := errors.AsType[*db.StorageDestinationInUseError](err); ok {
		return 0, &InUseError{PrimaryJobs: inUse.PrimaryJobs, SecondaryJobs: secondaryJobs, RestorePoints: inUse.RestorePoints}
	}
	return 0, err
}

// EmptyingFiles reports whether the backup files of a Destination are being
// deleted together with it. Job Intake then refuses to use it. It never waits
// for the database, so it can be asked from inside a transaction.
func (i *Intake) EmptyingFiles(destID int64) bool {
	i.emptyingMu.Lock()
	defer i.emptyingMu.Unlock()
	_, emptying := i.emptying[destID]
	return emptying
}

// beginCleanup marks the Destination and its location as being emptied and
// returns the Destination. The cleanup itself refuses a location another
// Destination uses; until endCleanup, checkLocation keeps new ones out, because
// the cleanup would delete their backups too, and Job Intake keeps Jobs out.
// This needs no lock while files are deleted.
func (i *Intake) beginCleanup(id int64) (dest db.StorageDestination, err error) {
	err = i.locked(func(p *probes) error {
		dest, err = i.db.GetStorageDestination(id)
		if errors.Is(err, db.ErrNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("read storage destination %d: %w", id, err)
		}
		at := p.location(dest)
		if p.waiting() {
			return errProbe
		}
		i.emptyingMu.Lock()
		defer i.emptyingMu.Unlock()
		i.emptying[id] = at
		return nil
	})
	return dest, err
}

func (i *Intake) endCleanup(id int64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.emptyingMu.Lock()
	defer i.emptyingMu.Unlock()
	delete(i.emptying, id)
}

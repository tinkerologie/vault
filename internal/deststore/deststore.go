// Package deststore is the one way to open a Destination as file storage. The
// caller names what it opens the Destination for, so that no action can reach
// the storage of a Destination type that does not support it (ADR 0023).
// TestEveryStorageOpeningIsChecked fails when other code opens storage itself.
package deststore

import (
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/storage"
)

// Open opens dest for action. It returns a *destsupport.UnsupportedError, and
// opens nothing, when dest does not support action or does not store files.
// The caller closes the adapter with storage.CloseAdapter.
func Open(dest db.StorageDestination, action destsupport.Action) (storage.Adapter, error) {
	return OpenWith(dest, action, storage.Options{})
}

// OpenWith is Open with storage options.
func OpenWith(dest db.StorageDestination, action destsupport.Action, opts storage.Options) (storage.Adapter, error) {
	for _, needed := range []destsupport.Action{action, destsupport.FileStorage} {
		if err := dest.Check(needed); err != nil {
			return nil, err
		}
	}
	return storage.NewAdapterWithOptions(dest.Type, dest.Config, opts)
}

// CheckTarget returns a *destsupport.UnsupportedError when a Job cannot store
// its backups on dest, in the role of a Secondary or the Primary Destination.
// Job Intake asks it when a Job is saved, and the Runner before each run.
func CheckTarget(dest db.StorageDestination, secondary bool, job db.Job, items []db.JobItem) error {
	needs := []destsupport.Action{destsupport.Primary}
	if secondary {
		needs[0] = destsupport.Secondary
	}
	if job.Encryption == "age" {
		needs = append(needs, destsupport.Encryption)
	}
	if job.AutoIncludeContainers {
		needs = append(needs, destsupport.BackupContainers)
	}
	for _, item := range items {
		if item.IsCoordinateOnly() {
			continue // stopped and started, but not stored
		}
		if action, known := destsupport.BackupAction(item.ItemType, flash.IsJobItem(item)); known {
			needs = append(needs, action)
		}
	}
	for _, action := range needs {
		if err := dest.Check(action); err != nil {
			return err
		}
	}
	return nil
}

// CheckOptions returns a *destsupport.UnsupportedError when a Job uses an option
// that none of its Destinations supports. One that supports it is enough: the
// others get full backups, and their Restore Points are not verified or drilled.
func CheckOptions(job db.Job, dests []db.StorageDestination) error {
	if len(dests) == 0 {
		return nil
	}
	for _, option := range []struct {
		used   bool
		action destsupport.Action
	}{
		{job.BackupTypeChain == "incremental" || job.BackupTypeChain == "differential", destsupport.IncrementalBackups},
		{job.VerifySchedule != "", destsupport.Verification},
		{job.DrillSchedule != "", destsupport.RestoreDrills},
	} {
		if option.used && !anySupports(dests, option.action) {
			return dests[0].Check(option.action)
		}
	}
	return nil
}

func anySupports(dests []db.StorageDestination, action destsupport.Action) bool {
	for _, dest := range dests {
		if dest.Supports(action) {
			return true
		}
	}
	return false
}

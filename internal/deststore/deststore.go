// Package deststore is the one way to open a Destination. Connect opens any type
// to test it and to read its space. Open and OpenWith open it as file storage. The
// caller names what it opens the Destination for, so that no action can reach
// the storage of a Destination type that does not support it (ADR 0023).
// TestEveryStorageOpeningIsChecked fails when other code opens storage itself.
package deststore

import (
	"context"
	"fmt"
	"io"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/pbsdest"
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

// Connection is what Vault can ask of a Destination of any type.
type Connection interface {
	// TestConnection reports why the Destination cannot be used, or nil.
	TestConnection() error
	GetCapacity(ctx context.Context) (storage.Capacity, error)
}

// Connect opens dest to test it or to read its space. Opening it does not send
// anything. The caller closes the Connection with Close.
func Connect(dest db.StorageDestination) (Connection, error) {
	if dest.Type == pbsdest.Type {
		d, err := pbsdest.Open(dest.Config)
		if err != nil {
			return nil, err // not a nil *Destination in a Connection
		}
		return d, nil
	}
	adapter, err := Open(dest, destsupport.FileStorage)
	if err != nil {
		return nil, err
	}
	return adapter, nil
}

// Close releases what a Connection holds. A storage.Adapter is one too.
func Close(c Connection) {
	if closer, ok := c.(io.Closer); ok {
		_ = closer.Close()
	}
}

// CheckConfig checks the config of dest as Connect would, without connecting, and
// returns the config to store. saved is the stored config that an edit started
// from, or empty. Secrets that this server's vault.key cannot open are accepted.
func CheckConfig(dest db.StorageDestination, saved string) (string, error) {
	if dest.Type == pbsdest.Type {
		return pbsdest.CheckConfig(dest.Config, saved)
	}
	return dest.Config, storage.ValidateConfig(dest.Type, dest.Config)
}

// AppliesRetention reports whether Vault deletes backups on dest by the
// Retention Policy of each Job. Where it is false but dest supports
// destsupport.DeleteBackups, an operator can still delete one.
func AppliesRetention(dest db.StorageDestination) bool {
	return dest.Supports(destsupport.DeleteBackups) && (dest.Type != pbsdest.Type || pbsdest.VaultManaged(dest.Config))
}

// ServerManagesRetention reports whether the server of dest deletes old backups,
// so that Vault only does what an operator asks for one backup.
func ServerManagesRetention(dest db.StorageDestination) bool {
	return dest.Supports(destsupport.DeleteBackups) && !AppliesRetention(dest)
}

// HasKeyfile reports whether dest encrypts everything it gets with its own
// keyfile, whatever the Job says.
func HasKeyfile(dest db.StorageDestination) bool {
	return dest.Supports(destsupport.KeyfileEncryption) && pbsdest.HasKeyfile(dest.Config)
}

// KeyFingerprint returns the fingerprint of dest's keyfile, or "" without one.
func KeyFingerprint(dest db.StorageDestination) string {
	if !HasKeyfile(dest) {
		return ""
	}
	return pbsdest.KeyFingerprint(dest.Config)
}

// OwnerChange reports whether after has a login that cannot use what the login of
// before stored: Proxmox Backup Server gives each backup group an owner.
func OwnerChange(before, after db.StorageDestination) (from, to string, moved bool) {
	if before.Type != pbsdest.Type || after.Type != pbsdest.Type {
		return "", "", false
	}
	return pbsdest.OwnerChange(before.Config, after.Config)
}

// KeyfileMissingError refuses an encrypted Job on a Destination that could
// encrypt it, but has no keyfile: the backup would be readable there.
type KeyfileMissingError struct{ Destination db.StorageDestination }

func (e *KeyfileMissingError) Error() string {
	return fmt.Sprintf("The Destination %q has no PBS keyfile, so the backups of this encrypted Job would be readable on it. Import a keyfile in the Destination, or turn off encryption for this Job", e.Destination.Name)
}

// Unwrap makes it a refusal like the others, which no retry can change.
func (e *KeyfileMissingError) Unwrap() error {
	return &destsupport.UnsupportedError{Type: e.Destination.Type, Deduplicated: e.Destination.DedupEnabled, Action: destsupport.Encryption}
}

// CheckEncryption reports whether dest can protect what job stores on it: with
// the Backup Passphrase, or with a keyfile of its own.
func CheckEncryption(dest db.StorageDestination, job db.Job) error {
	switch {
	case job.Encryption != "age", dest.Supports(destsupport.Encryption), HasKeyfile(dest):
		return nil
	case dest.Supports(destsupport.KeyfileEncryption):
		return &KeyfileMissingError{Destination: dest}
	}
	return dest.Check(destsupport.Encryption)
}

// CheckTarget returns an error that is a *destsupport.UnsupportedError when a Job
// cannot store its backups on dest, in the role of a Secondary or the Primary Destination.
// Job Intake asks it when a Job is saved, and the Runner before each run.
func CheckTarget(dest db.StorageDestination, secondary bool, job db.Job, items []db.JobItem) error {
	for _, action := range targetNeeds(secondary, job, items) {
		if err := dest.Check(action); err != nil {
			return err
		}
	}
	return CheckEncryption(dest, job)
}

// SameGroupError refuses two Destinations of one Job that are the same place on a
// Proxmox Backup Server. Both would write to one Backup Group, which PBS allows
// only one backup at a time, so the second one would fail in every run.
type SameGroupError struct{ First, Second db.StorageDestination }

func (e *SameGroupError) Error() string {
	return fmt.Sprintf("The Destinations %q and %q are the same datastore and namespace on one Proxmox Backup Server, so a Job can use only one of them. Remove one, or give it another namespace or datastore", e.First.Name, e.Second.Name)
}

// Unwrap makes it a refusal like the others, which no retry can change.
func (e *SameGroupError) Unwrap() error {
	return &destsupport.UnsupportedError{Type: e.Second.Type, Deduplicated: e.Second.DedupEnabled, Action: destsupport.Secondary}
}

// CheckTogether returns a *SameGroupError when a Job that uses the Destinations
// before cannot use dest too.
func CheckTogether(before []db.StorageDestination, dest db.StorageDestination) error {
	for _, other := range before {
		if other.ID != dest.ID && other.Type == pbsdest.Type && dest.Type == pbsdest.Type && pbsdest.SameGroups(other.Config, dest.Config) {
			return &SameGroupError{First: other, Second: dest}
		}
	}
	return nil
}

// targetNeeds lists what a Job needs from each of its Destinations, besides
// encryption.
func targetNeeds(secondary bool, job db.Job, items []db.JobItem) []destsupport.Action {
	needs := []destsupport.Action{destsupport.Primary}
	if secondary {
		needs[0] = destsupport.Secondary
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
	return needs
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

package runner

import (
	"errors"
	"path"
	"path/filepath"

	"github.com/tinkerologie/vault/internal/dedup"
)

// ImportStatus says what an import did with one submitted backup.
type ImportStatus string

const (
	ImportStatusImported        ImportStatus = "imported"
	ImportStatusAlreadyImported ImportStatus = "already_imported"
	ImportStatusNotImported     ImportStatus = "not_imported"
)

// ImportReason is the stable code for why a backup was not imported.
type ImportReason string

const (
	// ImportReasonLocked: no passphrase, or one that does not open the backup.
	ImportReasonLocked ImportReason = "locked"
	// ImportReasonUnsupportedFormat: made by a newer Vault, or in a format
	// this one does not know.
	ImportReasonUnsupportedFormat ImportReason = "unsupported_format"
	// ImportReasonNotVaultBackup: the path holds no valid Vault backup.
	ImportReasonNotVaultBackup ImportReason = "not_vault_backup"
	// ImportReasonJobConflict: a Job with that name uses another Destination.
	ImportReasonJobConflict ImportReason = "job_conflict"
	// ImportReasonStorageUnreadable: the Destination could not be read.
	ImportReasonStorageUnreadable ImportReason = "storage_unreadable"
	// ImportReasonChanged: the manifest does not match the snapshot that holds
	// it, on Proxmox Backup Server only.
	ImportReasonChanged ImportReason = "changed"
	// ImportReasonFuture: the time of the backup is in the future, on Proxmox
	// Backup Server only.
	ImportReasonFuture ImportReason = "future_time"
	// ImportReasonNotReached: the time ran out before this backup.
	ImportReasonNotReached ImportReason = "not_reached"
	// ImportReasonInternal: Vault failed to save the backup's records.
	ImportReasonInternal ImportReason = "internal_error"
)

// ImportOutcome is what happened to one submitted backup. StoragePath is the
// path as submitted. JobName is empty when it is not known. Reason and Message
// are set only when the backup was not imported; Message is written for people
// and never carries an underlying error, which goes to the log.
type ImportOutcome struct {
	StoragePath string       `json:"storage_path"`
	JobName     string       `json:"job_name"`
	Status      ImportStatus `json:"-"`
	Reason      ImportReason `json:"reason"`
	Message     string       `json:"message"`
}

// ImportResult holds one outcome per submitted backup, in submission order.
type ImportResult struct {
	Outcomes []ImportOutcome
}

// newImportResult starts every backup as an internal failure, so a path through
// the importer that sets no outcome is still reported and never lost.
func newImportResult(backups []map[string]any) ImportResult {
	outcomes := make([]ImportOutcome, len(backups))
	for i, b := range backups {
		o := &outcomes[i]
		o.StoragePath, _ = b["storage_path"].(string)
		o.JobName, _ = b["job_name"].(string)
		o.failInternal()
	}
	return ImportResult{Outcomes: outcomes}
}

// Count returns how many backups ended with status.
func (r ImportResult) Count(status ImportStatus) int {
	n := 0
	for _, o := range r.Outcomes {
		if o.Status == status {
			n++
		}
	}
	return n
}

// NotImported returns the backups that were not imported; never nil.
func (r ImportResult) NotImported() []ImportOutcome {
	out := []ImportOutcome{}
	for _, o := range r.Outcomes {
		if o.Status == ImportStatusNotImported {
			out = append(out, o)
		}
	}
	return out
}

func (o *ImportOutcome) succeed(status ImportStatus) {
	o.Status, o.Reason, o.Message = status, "", ""
}

func (o *ImportOutcome) fail(reason ImportReason, message string) {
	o.Status, o.Reason, o.Message = ImportStatusNotImported, reason, message
}

func (o *ImportOutcome) failInternal() {
	o.fail(ImportReasonInternal, "Vault could not save this backup's records. See the Vault log for details.")
}

// failManifest sets the outcome for a manifest that could not be verified (an
// error from readRunManifest). passphraseGiven tells a wrong passphrase from a
// missing one.
func (o *ImportOutcome) failManifest(err error, passphraseGiven bool) {
	switch {
	case errors.Is(err, dedup.ErrNoPassphraseEscrow):
		o.fail(ImportReasonLocked, "This backup is locked, and its Destination has no recovery copy of the key. Only the original vault.key can open it.")
	case errors.Is(err, errManifestLocked) && passphraseGiven:
		o.fail(ImportReasonLocked, "The Backup Passphrase does not open this backup. Enter the one it was made with.")
	case errors.Is(err, errManifestLocked):
		o.fail(ImportReasonLocked, "This backup is locked. Enter the Backup Passphrase it was made with.")
	case errors.Is(err, errManifestUnsupported):
		o.failUnsupported()
	case errors.Is(err, errManifestUnreadable):
		o.fail(ImportReasonStorageUnreadable, "Vault could not read this backup from the Destination. Check that the storage is available, then try again.")
	default:
		o.fail(ImportReasonNotVaultBackup, "There is no valid Vault backup at this path.")
	}
}

func (o *ImportOutcome) failUnsupported() {
	o.fail(ImportReasonUnsupportedFormat, "This backup uses a format this version of Vault does not support. Upgrade Vault, then import it again.")
}

// ManifestScan is what a storage scan found: the manifests of the backups it
// can offer, and the backups it had to leave out, each with a reason (#1015).
type ManifestScan struct {
	Manifests []map[string]any
	Skipped   []ImportOutcome
	// AlreadyImported counts the backups that Vault has already, which are not in
	// Manifests. Notice explains the result to the operator. Both are for Proxmox
	// Backup Server only.
	AlreadyImported int
	Notice          string
	// Next is where another scan can go on when this one did not look at every
	// backup, see ScanPBSAfter. Otherwise it is empty.
	Next string
}

// skip records a backup the scan cannot offer. cause is one of the
// errManifest* values, so the scan and the import give the same reason. An
// empty jobName means the manifest could not tell, and the directory names it.
func (s *ManifestScan) skip(storagePath, jobName string, cause error) {
	storagePath = filepath.ToSlash(storagePath)
	if jobName == "" {
		jobName = path.Base(path.Dir(storagePath))
	}
	o := ImportOutcome{StoragePath: storagePath, JobName: jobName}
	o.failManifest(cause, false)
	s.Skipped = append(s.Skipped, o)
}

// skipJobDir records a directory that could not be listed: every backup in it
// is hidden, and Vault cannot tell whether it holds any.
func (s *ManifestScan) skipJobDir(dir string) {
	dir = filepath.ToSlash(dir)
	o := ImportOutcome{StoragePath: dir, JobName: path.Base(dir)}
	o.fail(ImportReasonStorageUnreadable, "Vault could not open this folder on the Destination, so any backups in it are not listed. Check that the storage is available, then scan again.")
	s.Skipped = append(s.Skipped, o)
}

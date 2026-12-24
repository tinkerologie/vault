package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"sync"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
)

// Destructive cleanup is scoped to data Vault can prove it owns (issue #514).
// A destination root may hold unrelated files, and before #514 a
// destination that resolved to /usr/local/emhttp let "Delete Storage &
// Files" recursively erase the Unraid WebGUI. Every recursive delete now
// targets one of:
//   - a restore point path recorded in the database, which must be a
//     relative <job>/<run> path (never the root or a single top-level dir);
//   - a run directory found by layout whose manifest.json is verified to be
//     Vault's and to belong to that directory (hasManifest);
//   - the dedup repository's own subpaths.
//
// Anything else is left in place, where the orphan scan can show it.

// ErrCleanupRefused marks a delete that was refused because the target is
// not a Vault-managed restore point path.
var ErrCleanupRefused = errors.New("refusing to delete a path outside Vault's managed backup layout")

// ErrCleanupUnavailable marks a destination cleanup that could not start at
// all (for example the adapter could not be built), so nothing was deleted.
var ErrCleanupUnavailable = errors.New("destination cleanup could not run")

// deleteJobRestorePointDir is deleteRestorePointDir for a restore point of one
// job among others on a destination. A path another job's restore point also
// covers is left alone: it holds that job's data too, and rows written by older
// versions may overlap. Uncertainty refuses the delete.
func (r *Runner) deleteJobRestorePointDir(adapter storage.Adapter, destID, jobID int64, storagePath string) error {
	if dest, err := r.db.GetStorageDestination(destID); err == nil && dest.IsReadOnlyLegacy() {
		err := fmt.Errorf("%w: %q is on read-only legacy destination %q", ErrCleanupRefused, storagePath, dest.Name)
		log.Printf("runner: refusing to delete restore point path %q: %v", storagePath, err)
		return err
	}
	if job, err := r.db.GetJob(jobID); err == nil && job.IsLegacyHistory() {
		err := fmt.Errorf("%w: %q belongs to legacy history job %q", ErrCleanupRefused, storagePath, job.Name)
		log.Printf("runner: refusing to delete restore point path %q: %v", storagePath, err)
		return err
	}
	if err := r.refuseIfHeldByOtherJob(destID, jobID, storagePath); err != nil {
		log.Printf("runner: refusing to delete restore point path %q: %v", storagePath, err)
		return err
	}
	return r.deleteRestorePointDir(adapter, storagePath)
}

// refuseIfHeldByOtherJob returns an ErrCleanupRefused error when another job
// has a restore point at, above or below p on this destination.
func (r *Runner) refuseIfHeldByOtherJob(destID, jobID int64, p string) error {
	owners, err := r.db.ListRestorePointOwners(destID, jobID)
	if err != nil {
		return fmt.Errorf("%w: %q: checking other jobs' restore points: %w", ErrCleanupRefused, p, err)
	}
	for _, o := range owners {
		if storage.PathsOverlap(p, o.StoragePath) {
			return fmt.Errorf("%w: %q overlaps a restore point of job %d", ErrCleanupRefused, p, o.JobID)
		}
	}
	return nil
}

// deleteRestorePointDir recursively deletes one restore point's directory
// after checking that storagePath has the managed <job>/<run> shape.
func (r *Runner) deleteRestorePointDir(adapter storage.Adapter, storagePath string) error {
	if _, err := safepath.NormalizeRestorePointPath(storagePath); err != nil {
		log.Printf("runner: refusing to delete restore point path %q: %v", storagePath, err)
		return fmt.Errorf("%w: %q: %w", ErrCleanupRefused, storagePath, err)
	}
	// An imported AppData Backup restore point is the archive file itself,
	// which a recursive directory delete cannot remove. Delete it directly,
	// but only when it has the same shape the import accepted.
	if isAppdataArchivePath(storagePath) {
		if fi, err := adapter.Stat(storagePath); err == nil && !fi.IsDir {
			if err := adapter.Delete(storagePath); err != nil && !storage.IsNotExist(err) {
				return fmt.Errorf("delete %s: %w", storagePath, err)
			}
			return nil
		}
	}
	return r.DeleteStorageDir(adapter, storagePath)
}

// isAppdataArchivePath reports whether p names an AppData Backup archive:
// a .tar.gz, .tar.zst, .tar, or .zip file directly inside an ab_* folder.
func isAppdataArchivePath(p string) bool {
	cleaned := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	name := strings.ToLower(path.Base(cleaned))
	isArchive := strings.HasSuffix(name, ".tar.gz") ||
		strings.HasSuffix(name, ".tar.zst") ||
		strings.HasSuffix(name, ".tar") ||
		strings.HasSuffix(name, ".zip")
	return isArchive && strings.HasPrefix(path.Base(path.Dir(cleaned)), "ab_")
}

// errDestinationAdopting reports a destructive operation refused because files
// on the destination are still becoming restore points.
var errDestinationAdopting = errors.New("an import or replication sync is running on this destination; try again when it finishes")

// Why a run directory's manifest could not be verified (readRunManifest). They
// are wrapped around the underlying error, which stays in the chain.
var (
	errManifestInvalid     = errors.New("not a valid Vault manifest")
	errManifestUnreadable  = errors.New("the manifest could not be read from the destination")
	errManifestLocked      = errors.New("the encrypted manifest is locked")
	errManifestUnsupported = errors.New("the manifest format is not supported")
)

// manifestUnsealer decrypts an encrypted manifest envelope, authenticating it.
type manifestUnsealer func(manifestEnvelope) ([]byte, error)

// unsealManifest decrypts an envelope with the destination's dedup repository
// or the backup passphrase, whichever its key scheme names.
func unsealManifest(env manifestEnvelope, openDedup func() (*dedup.Repo, error), passphrase string) ([]byte, error) {
	cipherBytes, err := decodeManifestEnvelope(env)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errManifestInvalid, err)
	}
	switch env.Key {
	case "dedup":
		repo, err := openDedup()
		if err != nil {
			// A key mismatch with a passphrase that was tried but is neither
			// wrong nor without an escrow means the escrow could not be read.
			if errors.Is(err, dedup.ErrPassphraseMismatch) || errors.Is(err, dedup.ErrNoPassphraseEscrow) ||
				(passphrase == "" && errors.Is(err, dedup.ErrServerKeyMismatch)) {
				return nil, fmt.Errorf("%w: %w", errManifestLocked, err)
			}
			return nil, fmt.Errorf("%w: %w", errManifestUnreadable, err)
		}
		plain, err := repo.DecryptManifest(cipherBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errManifestInvalid, err)
		}
		return plain, nil
	case "age":
		if passphrase == "" {
			return nil, fmt.Errorf("%w: no Backup Passphrase available", errManifestLocked)
		}
		rd, err := crypto.DecryptReader(passphrase, bytes.NewReader(cipherBytes))
		if err != nil {
			if crypto.IsWrongPassphrase(err) {
				return nil, fmt.Errorf("%w: %w", errManifestLocked, err)
			}
			return nil, fmt.Errorf("%w: %w", errManifestInvalid, err)
		}
		defer func() { _ = rd.Close() }()
		plain, err := bounded.ReadAll(rd, bounded.ManifestBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errManifestInvalid, err)
		}
		return plain, nil
	default:
		return nil, fmt.Errorf("%w: unknown manifest key scheme %q", errManifestUnsupported, env.Key)
	}
}

// destManifestUnsealer unseals manifests with this server's own keys. The dedup
// repository is opened at most once, on first use.
func (r *Runner) destManifestUnsealer(adapter storage.Adapter, dest db.StorageDestination) manifestUnsealer {
	openDedup := sync.OnceValues(func() (*dedup.Repo, error) {
		return r.openExistingDedupRepo(adapter, dest)
	})
	return func(env manifestEnvelope) ([]byte, error) {
		return unsealManifest(env, openDedup, r.resolvePassphrase())
	}
}

// hasManifest reports whether dir holds a Vault manifest.json that
// readRunManifest can verify.
func hasManifest(adapter storage.Adapter, dir string, unseal manifestUnsealer) bool {
	_, sealed, err := readRunManifest(adapter, dir, unseal)
	if err != nil && sealed {
		log.Printf("runner: not treating %s as a Vault backup: its encrypted manifest could not be verified: %v", dir, err)
	}
	return err == nil
}

// readRunManifest reads and verifies the Vault manifest.json in dir. sealed
// reports whether it is an encrypted envelope. A file with that name alone is
// not enough evidence (web apps and browser extensions use it too), so the
// content must be a JSON object with the key set every Vault manifest has
// (isVaultManifest) whose job_name is the run's parent directory
// (jobNameMatchesDir). An encrypted envelope must decrypt to the same: its
// vault_manifest_enc marker is one unauthenticated JSON field, so a manifest
// this server cannot decrypt proves nothing and the directory is kept.
// The whole file is read, because a truncated read would misclassify a real
// backup, up to bounded.ManifestBytes. A larger file counts as not a manifest,
// which only ever keeps data. Every error wraps one of the errManifest values.
func readRunManifest(adapter storage.Adapter, dir string, unseal manifestUnsealer) (m map[string]any, sealed bool, err error) {
	p := path.Join(dir, "manifest.json")
	fi, err := adapter.Stat(p)
	if err != nil {
		return nil, false, manifestReadError(err)
	}
	if fi.IsDir || fi.Size > bounded.ManifestBytes {
		return nil, false, fmt.Errorf("%w: %s is a directory or too large", errManifestInvalid, p)
	}
	rc, err := adapter.Read(p)
	if err != nil {
		return nil, false, manifestReadError(err)
	}
	data, err := bounded.ReadAll(rc, bounded.ManifestBytes)
	_ = rc.Close()
	if err != nil {
		return nil, false, manifestReadError(err)
	}
	sealed, env := detectManifestEnvelope(data)
	if sealed {
		if data, err = unseal(env); err != nil {
			return nil, true, err
		}
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, sealed, fmt.Errorf("%w: %w", errManifestInvalid, err)
	}
	if v, ok := m["vault_manifest_enc"].(float64); ok && v > 1 {
		return nil, sealed, fmt.Errorf("%w: encrypted envelope version %v", errManifestUnsupported, v)
	}
	jobName, _ := m["job_name"].(string)
	if jobName == "" || !jobNameMatchesDir(jobName, path.Dir(path.Clean(dir))) {
		return nil, sealed, fmt.Errorf("%w: job_name does not match the directory", errManifestInvalid)
	}
	if !isVaultManifest(m) {
		if v, tooNew := manifestVersionTooNew(m); tooNew {
			return nil, sealed, fmt.Errorf("%w: manifest version %d", errManifestUnsupported, v)
		}
		return nil, sealed, fmt.Errorf("%w: required fields are missing", errManifestInvalid)
	}
	return m, sealed, nil
}

// manifestReadError classifies a failure to read manifest.json: a missing or
// oversized file is no backup, anything else is a storage problem.
func manifestReadError(err error) error {
	if storage.IsNotExist(err) || errors.Is(err, bounded.ErrTooLarge) {
		return fmt.Errorf("%w: %w", errManifestInvalid, err)
	}
	return fmt.Errorf("%w: %w", errManifestUnreadable, err)
}

// jobNameMatchesDir reports whether a manifest's job_name is the directory
// its run sits in. Vault always writes <job name>/<run>/manifest.json, so a
// manifest under any other parent is not Vault's. S3 destinations store the
// name with sanitised segments ("My Job" as "My_Job"), which also matches.
func jobNameMatchesDir(jobName, parent string) bool {
	if jobName == parent {
		return true
	}
	js := strings.Split(jobName, "/")
	ps := strings.Split(parent, "/")
	if len(js) != len(ps) {
		return false
	}
	for i := range js {
		if storage.SanitizeKeySegment(js[i]) != ps[i] {
			return false
		}
	}
	return true
}

// isVaultManifest reports whether a decoded plaintext manifest has the keys
// every Vault manifest writer has emitted since the first release: job_name
// and backup_type strings plus numeric run_id and items_done. A single
// common key such as job_name is not enough evidence on its own, because
// other software can write it (#514).
func isVaultManifest(m map[string]any) bool {
	_, jobName := m["job_name"].(string)
	_, backupType := m["backup_type"].(string)
	_, runID := m["run_id"].(float64)
	_, itemsDone := m["items_done"].(float64)
	return jobName && backupType && runID && itemsDone
}

// sweepManagedRunDirs deletes every child directory of dir that contains a
// Vault manifest.json. Files and directories without one survive. dir itself
// is removed only when a deleted run left it empty (DeleteStorageDir sweeps
// the parents it emptied), so an empty folder a user created is kept. dir
// must be a relative, non-root path; a missing dir is already clean.
//
// A non-zero jobID sweeps on behalf of that job, keeping anything another job
// has a restore point for. Zero means every job on dest is being removed.
func (r *Runner) sweepManagedRunDirs(adapter storage.Adapter, dest db.StorageDestination, jobID int64, dir string) error {
	if _, err := safepath.NormalizeRelative(dir, false); err != nil {
		return fmt.Errorf("%w: %q: %w", ErrCleanupRefused, dir, err)
	}
	entries, err := adapter.List(dir)
	if err != nil {
		if storage.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("list %s: %w", dir, err)
	}
	// A run directory found by layout may be one a sync is still downloading.
	// Sweeping for all jobs, the caller already holds the destination.
	if jobID != 0 {
		release, claimed := maintlock.TryExclusiveDestination(r.db, dest.ID)
		if !claimed {
			return fmt.Errorf("sweep of %s left for later: %w", dir, errDestinationAdopting)
		}
		defer release()
	}
	unseal := r.destManifestUnsealer(adapter, dest)
	var errs []error
	for _, e := range entries {
		if !e.IsDir || !hasManifest(adapter, e.Path, unseal) {
			continue
		}
		del := r.deleteRestorePointDir
		if jobID != 0 {
			del = func(a storage.Adapter, p string) error {
				return r.deleteJobRestorePointDir(a, dest.ID, jobID, p)
			}
		}
		if err := del(adapter, e.Path); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeDedupRepoFiles deletes the dedup repository's own subpaths and its
// header backups. It never removes the _vault root, which also holds the
// daemon's database backups (issue #183).
func (r *Runner) removeDedupRepoFiles(adapter storage.Adapter) []error {
	var errs []error
	for _, sub := range dedup.RepoSubpaths() {
		var e error
		if fi, statErr := adapter.Stat(sub); statErr == nil && !fi.IsDir {
			e = adapter.Delete(sub) // plain file (repo.json)
		} else {
			e = r.DeleteStorageDir(adapter, sub) // directory (packs/, index/); no-op when absent
		}
		if e != nil && !storage.IsNotExist(e) {
			errs = append(errs, fmt.Errorf("remove dedup repo path %s: %w", sub, e))
		}
	}
	// Header copies kept by a key rewrap (#451) hold a sealed master key too.
	backups, err := dedup.HeaderBackups(adapter)
	if err != nil {
		errs = append(errs, fmt.Errorf("list dedup header backups: %w", err))
	}
	for _, b := range backups {
		if e := adapter.Delete(b); e != nil && !storage.IsNotExist(e) {
			errs = append(errs, fmt.Errorf("remove dedup header backup %s: %w", b, e))
		}
	}
	return errs
}

// checkImportPathOwned verifies that an import entry's storage path holds
// Vault-recognised backup data on the destination before a restore point
// row is created for it, and returns the verified manifest and whether it is
// encrypted. A Vault backup must be a run directory with a manifest.json.
// AppData Backup archives are refused here (#765) and must use the guided
// AppData Backup migration workflow.
func checkImportPathOwned(adapter storage.Adapter, entry map[string]any, storagePath string, unseal manifestUnsealer) (manifest map[string]any, sealed bool, err error) {
	if source, _ := entry["source"].(string); strings.EqualFold(strings.TrimSpace(source), "appdata.backup") || isAppdataArchivePath(storagePath) {
		return nil, false, ErrAppdataMigrationRequired
	}
	return readRunManifest(adapter, storagePath, unseal)
}

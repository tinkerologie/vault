package dedup

// Passphrase escrow for the repository master key (issue #451).
//
// The master key in repo.json is sealed with the server's vault.key, which
// lives only on the server. Losing that file used to make every dedup
// destination unreadable. The escrow is a second copy of the same master key,
// sealed with the backup passphrase using age's scrypt mode, so the backup
// password alone can unlock a destination.
//
// It lives in its own file, not in repo.json. Routine backups create and
// refresh it, and they must never rewrite the one file whose loss would make
// the destination unreadable — storage adapters cannot rename atomically.
// repo.json is rewritten only by RewrapMaster, an explicit recovery step. Its
// rollback copy exists only until the new header has been verified.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

// escrowPath holds the passphrase-sealed copy of the master key.
const escrowPath = RepoRoot + "/master.escrow.age"

// escrowVersion is the payload format inside the age envelope.
const escrowVersion = 1

// KeyMismatchHint is the user-facing explanation for ErrServerKeyMismatch.
const KeyMismatchHint = "This dedup destination was sealed with a different vault.key. Restore the original vault.key, or restore the database from the Disaster Recovery wizard with your Backup Passphrase."

var (
	// ErrServerKeyMismatch means the supplied server key cannot unseal the
	// repository's master key: the destination was created with another
	// vault.key (or its header is damaged).
	ErrServerKeyMismatch = errors.New("dedup: server key does not match this repository")
	// ErrNoPassphraseEscrow means the repository has no passphrase escrow,
	// because no backup has run with a backup passphrase configured.
	ErrNoPassphraseEscrow = errors.New("dedup: repository has no backup-passphrase escrow")
	// ErrPassphraseMismatch means the passphrase does not open the escrow.
	ErrPassphraseMismatch = errors.New("dedup: backup passphrase does not open this repository's escrow")
	// ErrPassphraseRequired means the repository has an escrow, but no
	// passphrase was given to open it with.
	ErrPassphraseRequired = errors.New("dedup: a backup passphrase is required to open this repository's escrow")
)

// UnlockHint explains to a person why neither the server key nor a backup
// passphrase opened a repository, and what to do. It returns "" when err is
// about something else.
func UnlockHint(err error) string {
	const sealed = "This dedup destination was sealed with a different vault.key"
	switch {
	case !errors.Is(err, ErrServerKeyMismatch):
		return ""
	case errors.Is(err, ErrPassphraseRequired):
		return sealed + ". Enter the Backup Passphrase that was set when its backups ran, or restore the original vault.key."
	case errors.Is(err, ErrPassphraseMismatch):
		return sealed + ", and the Backup Passphrase is wrong. Enter the one that was set when its backups ran, or restore the original vault.key."
	case errors.Is(err, ErrNoPassphraseEscrow):
		return sealed + " and has no recovery copy of its key, so a Backup Passphrase cannot open it. Restore the original vault.key."
	default:
		return KeyMismatchHint
	}
}

// escrowPayload is what the age envelope protects. The repository UUID binds
// an escrow to its own repository: age authenticates the payload, so a copy
// moved from another destination is rejected rather than trusted.
type escrowPayload struct {
	Version  int    `json:"version"`
	RepoUUID string `json:"repo_uuid"`
	Master   []byte `json:"master"`
}

// readEscrow returns the master key held in the escrow. It fails with
// ErrNoPassphraseEscrow when there is none, ErrPassphraseRequired when
// passphrase is empty and ErrPassphraseMismatch when passphrase does not open
// it (or it belongs to another repository).
func readEscrow(a storage.Adapter, repoUUID, passphrase string) ([]byte, error) {
	return readEscrowContext(context.Background(), a, repoUUID, passphrase)
}

func readEscrowContext(ctx context.Context, a storage.Adapter, repoUUID, passphrase string) ([]byte, error) {
	sealed, err := fetchEscrow(ctx, a)
	if err != nil {
		return nil, err
	}
	return openEscrow(sealed, repoUUID, passphrase)
}

// maxEscrowBytes bounds how much of an escrow is read. A real one is well
// under 1 KiB.
const maxEscrowBytes = 64 << 10

// fetchEscrow reads the sealed escrow, so several passphrases can be tried on
// one storage read.
func fetchEscrow(ctx context.Context, a storage.Adapter) ([]byte, error) {
	rc, err := storage.ReadContext(ctx, a, escrowPath)
	if err != nil {
		if storage.IsNotExist(err) {
			return nil, ErrNoPassphraseEscrow
		}
		return nil, fmt.Errorf("dedup: read escrow: %w", err)
	}
	defer rc.Close()
	sealed, err := io.ReadAll(io.LimitReader(rc, maxEscrowBytes+1))
	if err != nil {
		return nil, fmt.Errorf("dedup: read escrow: %w", err)
	}
	if len(sealed) > maxEscrowBytes {
		return nil, errors.New("dedup: read escrow: file is too large")
	}
	return sealed, nil
}

func openEscrow(sealed []byte, repoUUID, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, ErrPassphraseRequired
	}
	plain, err := crypto.DecryptReader(passphrase, bytes.NewReader(sealed))
	if err != nil {
		if crypto.IsWrongPassphrase(err) {
			return nil, ErrPassphraseMismatch
		}
		return nil, fmt.Errorf("dedup: open escrow: %w", err)
	}
	defer plain.Close()
	var p escrowPayload
	if err := json.NewDecoder(plain).Decode(&p); err != nil {
		return nil, fmt.Errorf("dedup: decode escrow: %w", err)
	}
	if p.Version != escrowVersion || p.RepoUUID != repoUUID || len(p.Master) != SecretSize {
		return nil, fmt.Errorf("%w: escrow belongs to another repository", ErrPassphraseMismatch)
	}
	return p.Master, nil
}

// EnsurePassphraseEscrow makes sure the repository's escrow opens with
// passphrase, writing a fresh one when it is missing, sealed with another
// passphrase, or stale. It reports whether it wrote. One check costs one
// scrypt derivation (about a second), so callers should not repeat it for
// a passphrase they have already confirmed.
func (r *Repo) EnsurePassphraseEscrow(passphrase string) (bool, error) {
	if passphrase == "" {
		return false, errors.New("dedup: escrow needs a non-empty passphrase")
	}
	if master, err := readEscrow(r.adapter, r.uuid, passphrase); err == nil && subtle.ConstantTimeCompare(master, r.master) == 1 {
		return false, nil
	} else if err != nil && !errors.Is(err, ErrNoPassphraseEscrow) && !errors.Is(err, ErrPassphraseMismatch) {
		return false, err
	}
	body, err := json.Marshal(escrowPayload{Version: escrowVersion, RepoUUID: r.uuid, Master: r.master})
	if err != nil {
		return false, err
	}
	enc, err := crypto.EncryptReader(passphrase, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	sealed, err := io.ReadAll(enc)
	_ = enc.Close()
	if err != nil {
		return false, fmt.Errorf("dedup: seal escrow: %w", err)
	}
	if err := r.adapter.Write(escrowPath, bytes.NewReader(sealed)); err != nil {
		return false, fmt.Errorf("dedup: write escrow: %w", err)
	}
	return true, nil
}

// OpenRepoFromEscrow opens a repository through its passphrase escrow
// instead of the server key. Nothing is written: use it to read when
// vault.key is gone, and RewrapMaster to fix the repository for good.
func OpenRepoFromEscrow(d *db.DB, a storage.Adapter, storageID int64, passphrase string) (*Repo, error) {
	return OpenRepoFromEscrowContext(context.Background(), d, a, storageID, passphrase)
}

// OpenRepoFromEscrowContext opens a repository through its passphrase escrow
// honoring ctx cancellation during automatic index rebuilds.
func OpenRepoFromEscrowContext(ctx context.Context, d *db.DB, a storage.Adapter, storageID int64, passphrase string) (*Repo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, _, err := readRepoConfigContext(ctx, a)
	if err != nil {
		return nil, err
	}
	master, err := readEscrowContext(ctx, a, cfg.UUID, passphrase)
	if err != nil {
		return nil, err
	}
	r := buildRepo(d, a, storageID, master, cfg.UUID)
	r.viaEscrow = true
	if err := ensureIndexPopulated(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// UnlockedByPassphrase reports whether the repository was opened through the
// passphrase escrow, meaning the server key in use does not match it. The
// data is fully usable, but the destination stays mis-keyed until the
// original vault.key is restored or RewrapMaster runs.
func (r *Repo) UnlockedByPassphrase() bool { return r.viaEscrow }

// headerLocks serializes rewrite and cleanup of one repository's repo.json
// copies, so one rewrap's sweep cannot delete the rollback copy of another still
// in progress. The lock is per repository UUID because it is held across storage
// calls, and an unresponsive server must not stall other destinations' backups.
var headerLocks sync.Map // repo UUID -> *sync.Mutex

func lockHeaders(repoUUID string) (unlock func()) {
	v, _ := headerLocks.LoadOrStore(repoUUID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// RewrapMaster re-seals the repository's master key with serverKey after
// recovering it through the passphrase escrow — the step that makes a
// restored server, which has a new vault.key, able to open the repository
// on its own again. The current header is first copied verbatim to
// _vault/repo.json.<time>.bak; the new header is read back and must open
// with serverKey. Only then are the header copies removed, because each still
// opens with the retired key (a failed removal is retried by
// RemoveRetiredHeaders). On failure the copy stays for rollback. Data, packs
// and the escrow are untouched.
func RewrapMaster(a storage.Adapter, serverKey []byte, passphrase string, now time.Time) error {
	current, _, err := readRepoConfig(a)
	if err != nil {
		return err
	}
	defer lockHeaders(current.UUID)()
	// Read again under the lock: a rewrap that just finished changed the header.
	cfg, original, err := readRepoConfig(a)
	if err != nil {
		return err
	}
	if cfg.UUID != current.UUID {
		return errors.New("dedup: repository was replaced during the rewrap; run it again")
	}
	master, err := readEscrow(a, cfg.UUID, passphrase)
	if err != nil {
		return err
	}
	sealed, err := SealMaster(serverKey, master)
	if err != nil {
		return err
	}
	backup := fmt.Sprintf("%s.%s.bak", repoConfigPath, now.UTC().Format("20060102T150405Z"))
	if err := a.Write(backup, bytes.NewReader(original)); err != nil {
		return fmt.Errorf("dedup: back up repo.json before rewrap: %w", err)
	}
	cfg.SealedMaster = sealed
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := a.Write(repoConfigPath, bytes.NewReader(body)); err != nil {
		return fmt.Errorf("dedup: write rewrapped repo.json (original kept at %s): %w", backup, err)
	}
	check, _, err := readRepoConfig(a)
	if err == nil {
		var got []byte
		if got, err = UnsealMaster(serverKey, check.SealedMaster); err == nil && subtle.ConstantTimeCompare(got, master) != 1 {
			err = errors.New("unsealed a different key")
		}
	}
	if err != nil {
		return fmt.Errorf("dedup: rewrapped repo.json did not verify (original kept at %s): %w", backup, err)
	}
	if err := removeHeaderBackups(a); err != nil {
		log.Printf("dedup: could not remove the retired repo.json copies, will retry after the next backup: %v", err)
	}
	return nil
}

// RemoveRetiredHeaders deletes header copies left by an earlier rewrap, which
// still open with the key that rewrap retired. It does nothing for a repository
// unlocked through its escrow: there, the current header may still need them.
// The header is checked under the lock, because a rewrap this call waited for
// may have damaged it, and then a copy is the only good one left.
func (r *Repo) RemoveRetiredHeaders(serverKey []byte) error {
	if r.viaEscrow {
		return nil
	}
	defer lockHeaders(r.uuid)()
	cfg, _, err := readRepoConfig(r.adapter)
	if err != nil {
		return fmt.Errorf("dedup: keeping header copies: %w", err)
	}
	master, err := UnsealMaster(serverKey, cfg.SealedMaster)
	if err != nil {
		return fmt.Errorf("dedup: keeping header copies, current header does not open: %w", err)
	}
	if subtle.ConstantTimeCompare(master, r.master) != 1 {
		return errors.New("dedup: keeping header copies, current header holds a different key")
	}
	return removeHeaderBackups(r.adapter)
}

func removeHeaderBackups(a storage.Adapter) error {
	backups, err := HeaderBackups(a)
	if err != nil {
		return fmt.Errorf("dedup: list header copies: %w", err)
	}
	var errs []error
	for _, b := range backups {
		if err := a.Delete(b); err != nil && !storage.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("dedup: remove header copy %s: %w", b, err))
		}
	}
	return errors.Join(errs...)
}

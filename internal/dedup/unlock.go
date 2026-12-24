package dedup

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

// unlocked is a repository's master key, with how it was obtained.
type unlocked struct {
	uuid      string
	master    []byte
	viaEscrow bool
}

// unlock obtains the master key with serverKey and, when that key does not
// match, through the passphrase escrow with each non-empty passphrase in turn.
// It reads the header once and the escrow at most once, writes nothing and
// does not touch the chunk index. Each distinct passphrase tried costs one
// scrypt derivation (about a second).
func unlock(ctx context.Context, a storage.Adapter, serverKey []byte, passphrases []string) (unlocked, error) {
	if err := ctx.Err(); err != nil {
		return unlocked{}, err
	}
	cfg, _, err := readRepoConfigContext(ctx, a)
	if err != nil {
		return unlocked{}, err
	}
	master, err := UnsealMaster(serverKey, cfg.SealedMaster)
	if err == nil {
		return unlocked{uuid: cfg.UUID, master: master}, nil
	}
	mismatch := fmt.Errorf("dedup: unseal master (wrong serverKey?): %w: %w", ErrServerKeyMismatch, err)

	sealed, escrowErr := fetchEscrow(ctx, a)
	if err := ctx.Err(); err != nil {
		return unlocked{}, err
	}
	if errors.Is(escrowErr, ErrEscrowUnreadable) {
		return unlocked{}, escrowErr
	}
	if escrowErr == nil {
		escrowErr = ErrPassphraseRequired
		var tried []string
		for _, p := range passphrases {
			if p == "" || slices.Contains(tried, p) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return unlocked{}, err
			}
			tried = append(tried, p)
			if master, escrowErr = openEscrow(sealed, cfg.UUID, p); escrowErr == nil {
				return unlocked{uuid: cfg.UUID, master: master, viaEscrow: true}, nil
			}
			if !errors.Is(escrowErr, ErrPassphraseMismatch) {
				break // another passphrase cannot help
			}
		}
	}
	return unlocked{}, fmt.Errorf("%w; backup-passphrase escrow: %w", mismatch, escrowErr)
}

// OpenRepoWithFallbackContext opens an existing repository with serverKey, or
// through its passphrase escrow, and fills an empty chunk index from storage.
// It never writes to storage. When no key opens it, the error matches
// ErrServerKeyMismatch and exactly one of ErrPassphraseRequired,
// ErrPassphraseMismatch and ErrNoPassphraseEscrow, or none of the three when
// the escrow is damaged. Storage that fails is not a mismatch: the error then
// matches ErrEscrowUnreadable, or is the cause of the failed index rebuild.
func OpenRepoWithFallbackContext(ctx context.Context, d *db.DB, a storage.Adapter, storageID int64, serverKey []byte, passphrases ...string) (*Repo, error) {
	u, err := unlock(ctx, a, serverKey, passphrases)
	if err != nil {
		return nil, err
	}
	r := buildRepo(d, a, storageID, u.master, u.uuid)
	r.viaEscrow = u.viaEscrow
	if err := ensureIndexPopulated(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// CheckUnlock reports whether OpenRepoWithFallbackContext could unlock the
// repository, with the same errors, and whether that takes a passphrase
// because serverKey does not match. Unlike opening, it never rebuilds the
// chunk index, so it stays quick on a new server.
func CheckUnlock(ctx context.Context, a storage.Adapter, serverKey []byte, passphrases ...string) (byPassphrase bool, err error) {
	u, err := unlock(ctx, a, serverKey, passphrases)
	return u.viaEscrow, err
}

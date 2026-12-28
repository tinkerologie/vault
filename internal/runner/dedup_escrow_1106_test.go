package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
)

// A repository that replaces a removed one on the same destination has a new
// master key, so it needs its own recovery copy (#1106).
func TestNewRepositoryGetsItsOwnRecoveryCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(t *testing.T, r *Runner, dest db.StorageDestination)
	}{
		{"after the last job was deleted", func(t *testing.T, r *Runner, dest db.StorageDestination) {
			var errs []error
			r.reclaimDedupAfterJobDelete(adapterFor(t, dest), 1, dest, &errs)
			if len(errs) != 0 {
				t.Fatal(errs)
			}
			key := db.DedupEscrowConfirmedPrefix + strconv.FormatInt(dest.ID, 10)
			if got, _ := r.db.GetSetting(key, ""); got != "" {
				t.Fatalf("the removed repository still counts as protected: %q", got)
			}
		}},
		{"after the folder was emptied by hand", func(t *testing.T, r *Runner, dest db.StorageDestination) {
			if err := os.RemoveAll(filepath.Join(storageDirOf(t, dest), "_vault")); err != nil {
				t.Fatal(err)
			}
			if err := r.db.DeleteDedupState(dest.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { database.Close() })
			for k, v := range map[string]string{"encryption_passphrase": "pw", "encryption_passphrase_hash": "hash"} {
				if err := database.SetSetting(k, v); err != nil {
					t.Fatal(err)
				}
			}
			dest := namedDedupDest(t, database, "again")
			r := runnerWithKey(database, testServerKey())
			backup := func() {
				t.Helper()
				repo, err := dedup.InitRepo(database, adapterFor(t, dest), dest.ID, testServerKey())
				if err != nil {
					t.Fatal(err)
				}
				r.ensureDedupEscrow(repo, dest)
				if _, err := dedup.CheckUnlock(t.Context(), adapterFor(t, dest), otherServerKey(), "pw"); err != nil {
					t.Fatalf("the passphrase does not open the repository: %v", err)
				}
			}
			backup()
			tc.remove(t, r, dest)
			backup()
		})
	}
}

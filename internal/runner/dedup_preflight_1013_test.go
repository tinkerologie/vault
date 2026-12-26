package runner

import (
	"bytes"
	"encoding/json"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
)

// Pre-flight says whether a Deduplicated Destination can be opened (#1013).

func (f recovered1012) preflight(t *testing.T, passphrase string, items ...string) PreflightResult {
	t.Helper()
	job, err := f.db.GetJob(f.rp.JobID)
	if err != nil {
		t.Fatal(err)
	}
	return f.r.PreflightRestore(t.Context(), job, f.rp, PreflightRestoreOptions{Passphrase: passphrase, Items: items})
}

// emptyIndex1013 empties the local chunk index, as on a new server.
func emptyIndex1013(t *testing.T, f recovered1012) {
	t.Helper()
	if err := f.db.DropDedupState(f.rp.StorageDestID); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightDeduplicatedDestination(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	servers := map[string]recovered1012{
		"same key":  newRecovered1012(t, testServerKey()),
		"other key": newRecovered1012(t, otherServerKey()),
	}
	for _, tc := range []struct {
		name       string
		server     string
		passphrase string
		saved      string
		hashed     string // passphrase whose hash is saved, when not empty
		encryption string
		noEscrow   bool
		status     string
		code       string
		detail     string
	}{
		{name: "matching Server Key", server: "same key", status: "ok"},
		{name: "matching Server Key, encrypted Job, no passphrase", server: "same key", encryption: "age", status: "ok"},
		{name: "supplied passphrase", server: "other key", passphrase: suppliedPassphrase1012, status: "ok"},
		{name: "supplied passphrase, another one hashed", server: "other key", passphrase: suppliedPassphrase1012, hashed: "new-server-1013", encryption: "age", status: "ok"},
		{name: "saved passphrase", server: "other key", saved: suppliedPassphrase1012, status: "ok"},
		{name: "wrong supplied, correct saved", server: "other key", passphrase: wrongPassphrase1012, saved: suppliedPassphrase1012, status: "ok"},
		{name: "wrong passphrase", server: "other key", passphrase: wrongPassphrase1012, status: "fail", code: "passphrase_wrong", detail: "Backup Passphrase is wrong"},
		{name: "wrong passphrase that matches the hash", server: "other key", passphrase: wrongPassphrase1012, hashed: wrongPassphrase1012, encryption: "age", status: "fail", code: "passphrase_wrong", detail: "Backup Passphrase is wrong"},
		{name: "wrong saved passphrase", server: "other key", saved: wrongPassphrase1012, status: "fail", code: "passphrase_wrong", detail: "Backup Passphrase is wrong"},
		{name: "no passphrase", server: "other key", status: "fail", code: "passphrase_required", detail: "Enter the Backup Passphrase"},
		{name: "no recovery copy", server: "other key", noEscrow: true, status: "fail", code: "no_recovery_copy", detail: "has no recovery copy"},
		{name: "no recovery copy, passphrase supplied", server: "other key", noEscrow: true, passphrase: suppliedPassphrase1012, status: "fail", code: "no_recovery_copy", detail: "has no recovery copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := servers[tc.server]
			if tc.noEscrow {
				escrow := filepath.Join(f.storageDir, "_vault", "master.escrow.age")
				aside := filepath.Join(t.TempDir(), "escrow")
				if err := os.Rename(escrow, aside); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Rename(aside, escrow) })
			}
			if err := f.db.SetSetting("encryption_passphrase", tc.saved); err != nil {
				t.Fatal(err)
			}
			hash := ""
			if tc.hashed != "" {
				var err error
				if hash, err = crypto.HashPassphrase(tc.hashed); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.db.SetSetting("encryption_passphrase_hash", hash); err != nil {
				t.Fatal(err)
			}
			job, err := f.db.GetJob(f.rp.JobID)
			if err != nil {
				t.Fatal(err)
			}
			job.Encryption = tc.encryption
			emptyIndex1013(t, f)
			before := tree1012(t, f.storageDir)

			for _, items := range [][]string{nil, {"one", "two"}} {
				res := f.r.PreflightRestore(t.Context(), job, f.rp, PreflightRestoreOptions{Passphrase: tc.passphrase, Items: items})
				c := checkByID(res, "decryptable")
				if c.Status != tc.status || c.Code != tc.code || !strings.Contains(c.Detail, tc.detail) {
					t.Errorf("items %v: decryptable = %+v, want %s %q %q", items, c, tc.status, tc.code, tc.detail)
				}
				if res.OK != (tc.status == "ok") {
					t.Errorf("items %v: ok = %v with decryptable %s", items, res.OK, tc.status)
				}
			}
			if has, err := f.db.HasDedupPacks(t.Context(), f.rp.StorageDestID); err != nil || has {
				t.Errorf("pre-flight rebuilt the chunk index (%v, %v)", has, err)
			}
			if !maps.Equal(tree1012(t, f.storageDir), before) {
				t.Error("pre-flight changed the Destination")
			}
		})
	}
}

// Classic items of a mixed Restore Point keep their own passphrase check, and
// a selection without deduplicated items does not need the repository.
func TestPreflightMixedRestorePoint(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	f := newRecovered1012(t, otherServerKey())
	var meta map[string]any
	if err := json.Unmarshal([]byte(f.rp.Metadata), &meta); err != nil {
		t.Fatal(err)
	}
	delete(meta["item_manifests"].(map[string]any), "two")
	meta["item_sizes"] = map[string]int{"one": 14, "two": 14}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	f.rp.Metadata, f.rp.ManifestID = string(raw), nil
	hash, err := crypto.HashPassphrase("classic-1013")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetSetting("encryption_passphrase_hash", hash); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, encryption, passphrase string
		items                        []string
		status, code                 string
	}{
		{"classic item, not encrypted", "none", "", []string{"two"}, "skip", ""},
		{"classic item, encrypted", "age", "", []string{"two"}, "fail", "passphrase_required"},
		{"deduplicated item, Destination locked", "none", "", []string{"one"}, "fail", "passphrase_required"},
		{"deduplicated item, unlocked", "age", suppliedPassphrase1012, []string{"one"}, "ok", ""},
		{"both, classic not encrypted", "none", suppliedPassphrase1012, []string{"one", "two"}, "ok", ""},
		{"both, classic passphrase wrong", "age", suppliedPassphrase1012, []string{"one", "two"}, "fail", "passphrase_wrong"},
		{"whole Restore Point, classic passphrase wrong", "age", suppliedPassphrase1012, nil, "fail", "passphrase_wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, err := f.db.GetJob(f.rp.JobID)
			if err != nil {
				t.Fatal(err)
			}
			// The stored file decides, whatever the Job says now.
			classic := filepath.Join(f.storageDir, f.rp.StoragePath, "two")
			if err := os.RemoveAll(classic); err != nil {
				t.Fatal(err)
			}
			if tc.encryption == "age" {
				encryptedFile(t, filepath.Join(classic, "data.tar.age"), "classic-1013", "x")
			} else {
				mustWrite(t, filepath.Join(classic, "data.tar"), "x")
				job.Encryption = "age"
			}
			c := checkByID(f.r.PreflightRestore(t.Context(), job, f.rp, PreflightRestoreOptions{Passphrase: tc.passphrase, Items: tc.items}), "decryptable")
			if c.Status != tc.status || c.Code != tc.code {
				t.Errorf("decryptable = %+v, want %s %q", c, tc.status, tc.code)
			}
		})
	}
}

func TestPreflightDamagedRepository(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	for name, damage := range map[string]func(string) error{
		"unreadable header": func(d string) error { return os.WriteFile(filepath.Join(d, "repo.json"), []byte("{"), 0o600) },
		"unreadable recovery copy": func(d string) error {
			return os.WriteFile(filepath.Join(d, "master.escrow.age"), []byte("junk"), 0o600)
		},
		"no repository": func(d string) error { return os.Remove(filepath.Join(d, "repo.json")) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecovered1012(t, otherServerKey())
			if err := damage(filepath.Join(f.storageDir, "_vault")); err != nil {
				t.Fatal(err)
			}
			res := f.preflight(t, suppliedPassphrase1012, "one")
			c := checkByID(res, "decryptable")
			if res.OK || c.Status != "fail" || c.Code != "" || c.Detail == "" {
				t.Errorf("ok = %v, decryptable = %+v; want a failure without a passphrase code", res.OK, c)
			}
		})
	}
}

func TestPreflightDoesNotShowPassphrase(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	f := newRecovered1012(t, otherServerKey())
	if err := f.db.SetSetting("encryption_passphrase", "saved-but-wrong-1013"); err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })

	var out bytes.Buffer
	for _, pass := range []string{suppliedPassphrase1012, wrongPassphrase1012} {
		if err := json.NewEncoder(&out).Encode(f.preflight(t, pass, "one")); err != nil {
			t.Fatal(err)
		}
	}
	for _, pass := range []string{suppliedPassphrase1012, wrongPassphrase1012, "saved-but-wrong-1013"} {
		if strings.Contains(out.String()+logs.String(), pass) {
			t.Errorf("a response or the log contains the passphrase %q", pass)
		}
	}
}

// Older Restore Points hold one row-level manifest and no list of items.
func TestPreflightOlderDeduplicatedRestorePoint(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	f := newRecovered1012(t, otherServerKey())
	f.rp.Metadata, f.rp.ManifestID = "", bytes.Repeat([]byte{0xab}, 32)
	if c := checkByID(f.preflight(t, ""), "decryptable"); c.Status != "fail" || c.Code != "passphrase_required" {
		t.Errorf("decryptable = %+v, want passphrase_required", c)
	}
}

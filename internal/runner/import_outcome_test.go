package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// importOne imports one backup and returns its outcome.
func importOne(t *testing.T, r *Runner, destID int64, backup map[string]any, passphrase ...string) ImportOutcome {
	t.Helper()
	res, err := r.ImportBackups(destID, []map[string]any{backup}, passphrase...)
	if err != nil {
		t.Fatalf("ImportBackups: %v", err)
	}
	if len(res.Outcomes) != 1 {
		t.Fatalf("outcomes = %+v, want one", res.Outcomes)
	}
	return res.Outcomes[0]
}

// Every submitted backup gets exactly one outcome, in the order submitted,
// with a reason the person can act on (#1014).
func TestImportBackupsReportsEveryOutcome(t *testing.T) {
	t.Parallel()
	r, database, root := setupTestRunner(t)
	dest := createNamedLocalDest(t, database, "here", root)
	elsewhere := createNamedLocalDest(t, database, "there", t.TempDir())
	if _, err := database.CreateJob(db.Job{Name: "taken", BackupTypeChain: "full", StorageDestID: elsewhere.ID}); err != nil {
		t.Fatal(err)
	}
	const pass = "pass-phrase-under-test"
	valid := func(job, extra string) string {
		return `{"job_name":"` + job + `","run_id":1,"backup_type":"full","items_done":1` + extra + `}`
	}
	write514(t, root, "good/run/manifest.json", valid("good", ""))
	write514(t, root, "taken/run/manifest.json", valid("taken", ""))
	write514(t, root, "future/run/manifest.json", valid("future", `,"version":99`))
	write514(t, root, "reshaped/run/manifest.json", `{"version":99,"job_name":"reshaped"}`)
	write514(t, root, "envelope2/run/manifest.json", `{"vault_manifest_enc":2,"key":"new"}`)
	write514(t, root, "scheme/run/manifest.json", `{"vault_manifest_enc":1,"key":"other","payload":"AAAA"}`)
	write514(t, root, "image/run/manifest.json", valid("image", `,"item_image_formats":{"web":"oci-v2"}`))
	write514(t, root, "webapp/run/manifest.json", `{"name":"web app"}`)
	write514(t, root, "broken/run/manifest.json", `not json`)
	write514(t, root, "badb64/run/manifest.json", `{"vault_manifest_enc":1,"key":"age","payload":"!"}`)
	write514(t, root, "norepo/run/manifest.json", `{"vault_manifest_enc":1,"key":"dedup","payload":"AAAA"}`)
	for job, manifest := range map[string]string{"sealed": valid("sealed", ""), "sealedfuture": valid("sealedfuture", `,"version":99`)} {
		tmp := filepath.Join(t.TempDir(), "sealed")
		writeEncryptedStorageFile(t, b458LocalAdapter(t, filepath.Dir(tmp)), "sealed", manifest, pass)
		raw, err := os.ReadFile(tmp)
		if err != nil {
			t.Fatal(err)
		}
		env, err := encodeManifestEnvelope("age", "age", raw)
		if err != nil {
			t.Fatal(err)
		}
		write514(t, root, job+"/run/manifest.json", string(env))
	}

	cases := []struct {
		entry   map[string]any
		status  ImportStatus
		reason  ImportReason
		jobName string
	}{
		{map[string]any{"job_name": "webapp", "storage_path": "webapp/run"}, ImportStatusNotImported, ImportReasonNotVaultBackup, "webapp"},
		{map[string]any{"job_name": "good", "storage_path": "good/run"}, ImportStatusImported, "", "good"},
		{map[string]any{"job_name": "good", "storage_path": "good/run"}, ImportStatusAlreadyImported, "", "good"},
		{map[string]any{"storage_path": "sealed/run", "encrypted": true}, ImportStatusImported, "", "sealed"},
		{map[string]any{"storage_path": "sealedfuture/run", "encrypted": true}, ImportStatusNotImported, ImportReasonUnsupportedFormat, "sealedfuture"},
		{map[string]any{"job_name": "future", "storage_path": "future/run", "version": 99.0}, ImportStatusNotImported, ImportReasonUnsupportedFormat, "future"},
		{map[string]any{"job_name": "reshaped", "storage_path": "reshaped/run"}, ImportStatusNotImported, ImportReasonUnsupportedFormat, "reshaped"},
		{map[string]any{"job_name": "envelope2", "storage_path": "envelope2/run"}, ImportStatusNotImported, ImportReasonUnsupportedFormat, "envelope2"},
		{map[string]any{"job_name": "scheme", "storage_path": "scheme/run", "encrypted": true}, ImportStatusNotImported, ImportReasonUnsupportedFormat, "scheme"},
		{map[string]any{"job_name": "image", "storage_path": "image/run", "item_image_formats": map[string]any{"web": "oci-v2"}}, ImportStatusNotImported, ImportReasonUnsupportedFormat, "image"},
		{map[string]any{"job_name": "broken", "storage_path": "broken/run"}, ImportStatusNotImported, ImportReasonNotVaultBackup, "broken"},
		{map[string]any{"job_name": "badb64", "storage_path": "badb64/run", "encrypted": true}, ImportStatusNotImported, ImportReasonNotVaultBackup, "badb64"},
		{map[string]any{"job_name": "missing", "storage_path": "missing/run"}, ImportStatusNotImported, ImportReasonNotVaultBackup, "missing"},
		{map[string]any{"job_name": "escape", "storage_path": "../escape/run"}, ImportStatusNotImported, ImportReasonNotVaultBackup, "escape"},
		{map[string]any{"job_name": "nopath"}, ImportStatusNotImported, ImportReasonNotVaultBackup, "nopath"},
		{map[string]any{"storage_path": "good/run"}, ImportStatusNotImported, ImportReasonNotVaultBackup, ""},
		{map[string]any{"job_name": "renamed", "storage_path": "good/run"}, ImportStatusNotImported, ImportReasonNotVaultBackup, "renamed"},
		{map[string]any{"job_name": "taken", "storage_path": "taken/run"}, ImportStatusNotImported, ImportReasonJobConflict, "taken"},
		{map[string]any{"job_name": "norepo", "storage_path": "norepo/run", "encrypted": true}, ImportStatusNotImported, ImportReasonStorageUnreadable, "norepo"},
	}
	backups := make([]map[string]any, len(cases))
	for i, c := range cases {
		backups[i] = c.entry
	}
	res, err := r.ImportBackups(dest.ID, backups, pass)
	if err != nil {
		t.Fatalf("ImportBackups: %v", err)
	}
	if len(res.Outcomes) != len(cases) {
		t.Fatalf("%d outcomes for %d backups", len(res.Outcomes), len(cases))
	}
	for i, c := range cases {
		got := res.Outcomes[i]
		path, _ := c.entry["storage_path"].(string)
		if got.Status != c.status || got.Reason != c.reason || got.StoragePath != path || got.JobName != c.jobName {
			t.Errorf("backup %d (%v) = %+v, want %s %s job %q", i, c.entry, got, c.status, c.reason, c.jobName)
		}
		if (got.Message != "") != (c.status == ImportStatusNotImported) {
			t.Errorf("backup %d message = %q", i, got.Message)
		}
		if strings.Contains(got.Message, pass) || strings.Contains(got.Message, root) {
			t.Errorf("backup %d message leaks a secret or a server path: %q", i, got.Message)
		}
	}
	if imported, already, not := res.Count(ImportStatusImported), res.Count(ImportStatusAlreadyImported), len(res.NotImported()); imported != 2 || already != 1 || imported+already+not != len(cases) {
		t.Errorf("counts = %d imported, %d already, %d not; want 2, 1 and a total of %d", imported, already, not, len(cases))
	}
}

// Deduplicated backups say whether a passphrase can help, and the same
// submitted backups import once the right one is given.
func TestImportBackupsReportsLockedDedupBackups(t *testing.T) {
	open := func(t *testing.T) *db.DB {
		t.Helper()
		d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		return d
	}
	for _, escrowed := range []bool{true, false} {
		source, storageDir := open(t), t.TempDir()
		if escrowed {
			_ = source.SetSetting("encryption_passphrase", "right")
		}
		dedupBackup(t, runnerWithKey(source, testServerKey()), source, storageDir)

		fresh := open(t)
		dest := makeDedupDest(t, fresh, storageDir)
		r := runnerWithKey(fresh, otherServerKey())
		found, err := r.ScanStorageManifests(dest)
		if err != nil || len(found) != 1 {
			t.Fatalf("scan = %v, %v; want one locked backup", found, err)
		}
		none, wrong := importOne(t, r, dest.ID, found[0]), importOne(t, r, dest.ID, found[0], "wrong")
		for name, got := range map[string]ImportOutcome{"no passphrase": none, "wrong passphrase": wrong} {
			if got.Status != ImportStatusNotImported || got.Reason != ImportReasonLocked || got.JobName != "escrow" {
				t.Errorf("escrowed=%v %s: %+v, want locked", escrowed, name, got)
			}
		}
		if !escrowed {
			for _, got := range []ImportOutcome{none, wrong} {
				if !strings.Contains(got.Message, "vault.key") {
					t.Errorf("no recovery copy: message %q does not name the original vault.key", got.Message)
				}
			}
			continue
		}
		if none.Message == wrong.Message {
			t.Errorf("a missing and a wrong passphrase give the same message %q", none.Message)
		}
		if got := importOne(t, r, dest.ID, found[0], "right"); got.Status != ImportStatusImported {
			t.Errorf("right passphrase: %+v, want imported", got)
		}

		// An escrow that cannot be parsed is not a wrong passphrase.
		escrows, _ := filepath.Glob(filepath.Join(storageDir, "_vault", "*escrow*"))
		if len(escrows) != 1 {
			t.Fatalf("escrow files = %v, want one", escrows)
		}
		if err := os.WriteFile(escrows[0], []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := importOne(t, r, dest.ID, found[0], "right"); got.Reason != ImportReasonStorageUnreadable {
			t.Errorf("damaged escrow: %+v, want storage_unreadable", got)
		}
	}
}

// A dedup manifest that the opened repository cannot authenticate is damaged
// or forged, not locked.
func TestImportBackupsReportsForgedDedupManifest(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	root := t.TempDir()
	r := runnerWithKey(database, testServerKey())
	dest, _ := dedupBackup(t, r, database, root)
	write514(t, root, "forged/run/manifest.json", `{"vault_manifest_enc":1,"key":"dedup","payload":"AAAA"}`)
	if got := importOne(t, r, dest.ID, map[string]any{"job_name": "forged", "storage_path": "forged/run", "encrypted": true}); got.Reason != ImportReasonNotVaultBackup {
		t.Errorf("forged dedup manifest: %+v, want not_vault_backup", got)
	}
}

func TestImportBackupsReportsUnavailableStorage(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	id, err := database.CreateStorageDestination(db.StorageDestination{Name: "bad", Type: "bogus-type", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if got := importOne(t, r, id, map[string]any{"job_name": "a", "storage_path": "a/run"}); got.Reason != ImportReasonStorageUnreadable {
		t.Errorf("unavailable destination: %+v, want storage_unreadable", got)
	}
}

// When the Restore Points Vault already has cannot be listed, the backup is
// reported as failed, not imported a second time.
func TestImportBackupsDoesNotDuplicateWhenListingFails(t *testing.T) {
	t.Parallel()
	r, database, root := setupTestRunner(t)
	dest := createLocalDest(t, database, root)
	backup := map[string]any{"job_name": "photos", "storage_path": "photos/run"}
	seedImportManifests(t, root, []map[string]any{backup})
	if got := importOne(t, r, dest.ID, backup); got.Status != ImportStatusImported {
		t.Fatalf("first import: %+v", got)
	}
	// A row the daemon cannot read back.
	if _, err := database.Exec(`UPDATE restore_points SET size_bytes = 'junk'`); err != nil {
		t.Fatal(err)
	}
	if got := importOne(t, r, dest.ID, backup); got.Reason != ImportReasonInternal || got.Message == "" {
		t.Errorf("second import: %+v, want internal_error", got)
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM restore_points`).Scan(&n); err != nil || n != 1 {
		t.Errorf("restore points = %d, %v; want 1", n, err)
	}
}

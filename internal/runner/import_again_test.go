package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
)

const importAgainPassphrase = "correct horse"

// importAgainFixture is a Classic Destination with one Backup Chain: a full
// that is locked with a passphrase and holds a and b, and an incremental that
// is not locked and holds only a.
func importAgainFixture(t *testing.T) (r *Runner, d *db.DB, destID int64, scanned []map[string]any) {
	t.Helper()
	r, d, dir := setupTestRunner(t)
	dest := createLocalDest(t, d, dir)
	item := func(name string) map[string]any {
		return map[string]any{"name": name, "type": "folder", "id": name, "settings": map[string]any{"path": "/mnt/user/" + name}}
	}
	for path, manifest := range map[string]map[string]any{
		"j/1_2026-04-01_020000": {"version": 3, "run_id": 1, "job_name": "j", "backup_type": "full", "backup_type_chain": "incremental",
			"created_at": "2026-04-01T02:00:00Z", "items_done": 2, "items": []any{item("a"), item("b")}},
		"j/2_2026-04-02_020000": {"version": 3, "run_id": 1, "job_name": "j", "backup_type": "incremental", "backup_type_chain": "incremental",
			"created_at": "2026-04-02T02:00:00Z", "items_done": 1, "items": []any{item("a")}, "parent_storage_path": "j/1_2026-04-01_020000"},
	} {
		body, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if manifest["backup_type"] == "full" {
			sealed, err := crypto.EncryptReader(importAgainPassphrase, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			cipher, err := io.ReadAll(sealed)
			if err != nil {
				t.Fatal(err)
			}
			if body, err = encodeManifestEnvelope("age", "age", cipher); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(dir, path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path, "manifest.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scanned, err := r.ScanStorageManifests(dest)
	if err != nil || len(scanned) != 2 {
		t.Fatalf("scan = %v, %v", scanned, err)
	}
	return r, d, dest.ID, scanned
}

func importAgainState(t *testing.T, d *db.DB) (job db.Job, items []string, full, inc AnnotatedRestorePoint) {
	t.Helper()
	job, err := d.GetJobByName("j")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.GetJobItems(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		items = append(items, row.ItemName)
	}
	slices.Sort(items)
	points, err := d.ListRestorePoints(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range AnnotateRestorePoints(job, points) {
		if p.BackupType == "full" {
			full = p
		} else {
			inc = p
		}
	}
	return job, items, full, inc
}

// The Import dialog sends everything first, then again only what was not
// imported, with the corrected passphrase (#1014). The result must be the same
// as when the passphrase was right the first time.
func TestImportAgainCompletesChainAndJob(t *testing.T) {
	r, d, destID, scanned := importAgainFixture(t)
	if n, err := importCount(r, destID, scanned); err != nil || n != 1 {
		t.Fatalf("first import = %d, %v; want the incremental only", n, err)
	}
	if n, err := importCount(r, destID, scanned, importAgainPassphrase); err != nil || n != 1 {
		t.Fatalf("second import = %d, %v; want the full", n, err)
	}
	_, items, full, inc := importAgainState(t, d)
	if !slices.Equal(items, []string{"a", "b"}) {
		t.Errorf("Job Items = %v, want a and b", items)
	}
	if full.ID == 0 || inc.ParentRestorePointID != full.ID || inc.ChainStatus != "healthy" {
		t.Errorf("incremental: parent = %d, chain = %q; want parent %d, healthy", inc.ParentRestorePointID, inc.ChainStatus, full.ID)
	}
}

// Releases before this one did not note the parent of an incremental that
// came in alone. Importing it once more repairs the chain.
func TestImportAgainRepairsOlderImport(t *testing.T) {
	r, d, destID, scanned := importAgainFixture(t)
	if _, err := importCount(r, destID, scanned); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE restore_points SET metadata = '{"imported":true}'`); err != nil {
		t.Fatal(err)
	}
	if _, err := importCount(r, destID, scanned, importAgainPassphrase); err != nil {
		t.Fatal(err)
	}
	if _, _, full, inc := importAgainState(t, d); inc.ParentRestorePointID != full.ID {
		t.Errorf("parent = %d, want %d", inc.ParentRestorePointID, full.ID)
	}
}

// Without the passphrase a backup that Vault already has is still not missing.
func TestImportAgainLockedBackupIsAlreadyImported(t *testing.T) {
	r, _, destID, scanned := importAgainFixture(t)
	if n, err := importCount(r, destID, scanned, importAgainPassphrase); err != nil || n != 2 {
		t.Fatalf("first import = %d, %v", n, err)
	}
	for _, pass := range []string{"", "wrong"} {
		result, err := r.ImportBackups(destID, scanned, pass)
		if err != nil {
			t.Fatal(err)
		}
		if got := result.Count(ImportStatusAlreadyImported); got != 2 {
			t.Errorf("passphrase %q: already imported = %d, want 2; not imported: %+v", pass, got, result.NotImported())
		}
	}
}

func TestImportAgainKeepsChangesToTheJob(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, d *db.DB, job db.Job)
		all    bool // everything is imported before the change
		want   []string
	}{
		"job saved": {want: []string{"a"}, change: func(t *testing.T, d *db.DB, job db.Job) {
			// Usually within the second in which the import created it.
			job.Enabled = true
			if err := d.UpdateJob(job); err != nil {
				t.Fatal(err)
			}
		}},
		"item removed": {all: true, want: []string{"a"}, change: func(t *testing.T, d *db.DB, job db.Job) {
			if _, err := d.Exec(`DELETE FROM job_items WHERE job_id = ? AND item_name = 'b'`, job.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Exec(`DELETE FROM restore_points WHERE backup_type = 'incremental'`); err != nil {
				t.Fatal(err)
			}
		}},
		"item edited": {want: []string{"a", "b"}, change: func(t *testing.T, d *db.DB, job db.Job) {
			if _, err := d.Exec(`UPDATE job_items SET settings = '{"path":"/mnt/user/mine"}' WHERE job_id = ?`, job.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, d, destID, scanned := importAgainFixture(t)
			var first []string
			if tc.all {
				first = append(first, importAgainPassphrase)
			}
			if _, err := importCount(r, destID, scanned, first...); err != nil {
				t.Fatal(err)
			}
			job, _, _, _ := importAgainState(t, d)
			tc.change(t, d, job)
			if _, err := importCount(r, destID, scanned, importAgainPassphrase); err != nil {
				t.Fatal(err)
			}
			_, items, full, inc := importAgainState(t, d)
			if !slices.Equal(items, tc.want) {
				t.Errorf("Job Items = %v, want %v", items, tc.want)
			}
			if inc.ParentRestorePointID != full.ID {
				t.Errorf("parent = %d, want %d", inc.ParentRestorePointID, full.ID)
			}
			if name == "item edited" {
				rows, err := d.GetJobItems(job.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.ItemName == "a" && row.Settings != `{"path":"/mnt/user/mine"}` {
						t.Errorf("settings of a = %s, want the person's own", row.Settings)
					}
				}
			}
		})
	}
}

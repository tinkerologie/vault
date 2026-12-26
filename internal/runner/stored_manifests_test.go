package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func keptFixture(t *testing.T) (r *Runner, d *db.DB, dest db.StorageDestination, storageDir, src string, jobID int64) {
	t.Helper()
	r, d, storageDir = setupTestRunner(t)
	r.serverKey = testServerKey()
	dest = makeDedupDest(t, d, storageDir)
	src = t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte(strings.Repeat("kept ", 5000)), 0o600); err != nil {
		t.Fatal(err)
	}
	return r, d, dest, storageDir, src, keptJob(t, r, d, dest.ID, "kept", src)
}

func keptJob(t *testing.T, r *Runner, d *db.DB, destID int64, name, src string) int64 {
	t.Helper()
	jobID, err := d.CreateJob(db.Job{Name: name, StorageDestID: destID, BackupTypeChain: "full", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": src})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)
	return jobID
}

// requireImportRestores imports what is on dest and restores its first point.
func requireImportRestores(t *testing.T, r *Runner, d *db.DB, dest db.StorageDestination) {
	t.Helper()
	manifests, err := r.ScanStorageManifests(dest)
	if err != nil || len(manifests) != 1 {
		t.Fatalf("scan found %d backups, %v", len(manifests), err)
	}
	if _, err := r.ImportBackups(dest.ID, manifests, ""); err != nil {
		t.Fatal(err)
	}
	jobs, err := d.ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		points, err := d.ListRestorePoints(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range points {
			out := t.TempDir()
			if err := r.restoreItemWithReporter(t.Context(), p, "src", "folder", out, "", nil, false, restoreProgressReporter{}); err != nil {
				t.Fatalf("restore after the cleanup: %v", err)
			}
			if _, err := os.Stat(filepath.Join(out, "a.txt")); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("nothing was imported")
}

// "Keep backup files" keeps them through a cleanup (#1044).
func TestDedupGCKeepsBackupsOfADeletedJob(t *testing.T) {
	r, d, dest, _, _, jobID := keptFixture(t)
	if err := d.DeleteJob(jobID); err != nil {
		t.Fatal(err)
	}
	r.RunDedupGC(dest, "test")
	requireImportRestores(t, r, d, dest)
}

// Deleting the last Job with its files must not take the repository away from
// the backups that were kept (#1044).
func TestLastJobDeleteKeepsRepositoryOfKeptBackups(t *testing.T) {
	r, d, dest, storageDir, _, jobID := keptFixture(t)
	if err := d.DeleteJob(jobID); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "b.txt"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	last := keptJob(t, r, d, dest.ID, "last", other)
	if err := os.RemoveAll(filepath.Join(storageDir, "last")); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteJob(last); err != nil {
		t.Fatal(err)
	}
	adapter := adapterFor(t, dest)
	var errs []error
	r.reclaimDedupAfterJobDelete(adapter, last, dest, &errs)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "still use it") {
		t.Fatalf("errs = %v", errs)
	}
	requireImportRestores(t, r, d, dest)

	// With nothing kept, the repository goes.
	if err := os.RemoveAll(filepath.Join(storageDir, "kept")); err != nil {
		t.Fatal(err)
	}
	if err := r.dedupRepoUnused(adapter, dest); err != nil {
		t.Fatalf("an unused repository is kept: %v", err)
	}
}

// A run that may refer to data but cannot be read stops the cleanup. A folder
// that is no Vault backup does not.
func TestStoredManifestsFailClosed(t *testing.T) {
	r, _, dest, storageDir, _, _ := keptFixture(t)
	adapter := adapterFor(t, dest)
	repo, err := r.openExistingDedupRepo(adapter, dest)
	if err != nil {
		t.Fatal(err)
	}
	write := func(p, body string) {
		t.Helper()
		full := filepath.Join(storageDir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("site/run/manifest.json", `{"name":"a web app"}`)
	write("site/no-manifest/x", "x")
	write("site/file", "x")
	write("classic/run/manifest.json", `{"job_name":"classic","run_id":1,"backup_type":"full","items_done":1}`)
	write("sealed/run/manifest.json", `{"vault_manifest_enc":1,"key":"age","algo":"age","payload":"AAAA"}`)
	ids, err := storedManifestIDs(adapter, "local", nil, repoUnsealer(repo))
	if err != nil || len(ids) != 1 {
		t.Fatalf("ids = %x, %v; want the one of the kept run", ids, err)
	}

	// Only S3 stores "Job A" as "Job_A"; elsewhere that is another Job's.
	write("Job_A/run/manifest.json", `{"job_name":"Job_A","run_id":1,"backup_type":"full","items_done":1,"item_manifests":{"a":"`+strings.Repeat("ab", 32)+`"}}`)
	for destType, want := range map[string]int{"local": 2, "s3": 1} {
		if ids, err := storedManifestIDs(adapter, destType, []string{"Job A/run"}, repoUnsealer(repo)); err != nil || len(ids) != want {
			t.Errorf("%s: ids = %x, %v; want %d", destType, ids, err, want)
		}
	}

	for name, body := range map[string]string{
		"newer format": `{"vault_manifest_enc":1,"key":"unknown","algo":"x","payload":"AAAA"}`,
		"bad ID":       `{"job_name":"later","run_id":1,"backup_type":"full","items_done":1,"item_manifests":{"a":"zz"}}`,
	} {
		write("later/run/manifest.json", body)
		if _, err := storedManifestIDs(adapter, "local", nil, repoUnsealer(repo)); err == nil || !strings.Contains(err.Error(), "later/run") {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := storedManifestIDs(adapter, "local", []string{"later/run"}, repoUnsealer(repo)); err != nil {
			t.Errorf("%s: a run that the database knows was read: %v", name, err)
		}
	}
}

// Two Destinations for one folder must not delete each other's backups (#1044).
func TestSharedLocationIsNotCleaned(t *testing.T) {
	r, d, dest, storageDir, _, jobID := keptFixture(t)
	config, _ := json.Marshal(map[string]string{"path": storageDir + "/"})
	secondID, err := d.CreateStorageDestination(db.StorageDestination{Name: "second", Type: "local", Config: string(config), DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.GetStorageDestination(secondID)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckDedupLocation(d, second); !errors.Is(err, ErrDedupLocationShared) || !strings.Contains(err.Error(), dest.Name) {
		t.Fatalf("shared location: %v", err)
	}
	if err := r.CleanupStorageDestination(second); !errors.Is(err, ErrCleanupUnavailable) {
		t.Fatalf("cleanup of a shared location: %v", err)
	}
	r.RunDedupGC(second, "test")
	points, err := d.ListRestorePoints(jobID)
	if err != nil || len(points) != 1 {
		t.Fatalf("points = %v, %v", points, err)
	}
	if err := r.restoreItemWithReporter(t.Context(), points[0], "src", "folder", t.TempDir(), "", nil, false, restoreProgressReporter{}); err != nil {
		t.Fatal(err)
	}
}

func TestOrphanScanSparesASecondDestinationOfTheSameFolder(t *testing.T) {
	r, d, dest, _, _, _ := keptFixture(t)
	secondID, err := d.CreateStorageDestination(db.StorageDestination{Name: "second", Type: "local", Config: dest.Config})
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.GetStorageDestination(secondID)
	if err != nil {
		t.Fatal(err)
	}
	orphans, _, err := r.ScanStorageOrphans(second)
	if err != nil || len(orphans) != 0 {
		t.Fatalf("the other Destination's backups are listed as orphans: %v, %v", orphans, err)
	}
}

func TestSameStorageLocation(t *testing.T) {
	for _, tt := range []struct {
		typeA, a, typeB, b string
		want               bool
	}{
		{"sftp", `{"host":"NAS","base_path":"/b/"}`, "sftp", `{"host":"nas","path":"/b","user":"x"}`, true},
		{"sftp", `{"host":"nas","port":22,"base_path":"/b"}`, "sftp", `{"host":"nas","port":2222,"base_path":"/b"}`, false},
		{"sftp", `{"host":"nas","base_path":"/b"}`, "sftp", `{"host":"nas","port":22,"base_path":"/b"}`, true},
		{"smb", `{"host":"h","share":"s","port":445}`, "smb", `{"host":"h","share":"s"}`, true},
		{"smb", `{"host":"h","share":"s","port":1445}`, "smb", `{"host":"h","share":"s"}`, false},
		{"s3", `{"bucket":"b","base_path":"one"}`, "s3", `{"bucket":"b","base_path":"two"}`, false},
		{"smb", `{"host":"h","share":"S"}`, "smb", `{"host":"h","share":"s"}`, true},
		{"smb", `{"host":"h","share":"s"}`, "nfs", `{"host":"h","share":"s"}`, false},
		{"local", `{"path":""}`, "local", `{"path":""}`, false},
		{"nfs", `{`, "nfs", `{`, false},
	} {
		if got := SameStorageLocation(db.StorageDestination{Type: tt.typeA, Config: tt.a}, db.StorageDestination{Type: tt.typeB, Config: tt.b}); got != tt.want {
			t.Errorf("%s %s and %s %s: %v", tt.typeA, tt.a, tt.typeB, tt.b, got)
		}
	}
}

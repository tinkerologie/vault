package health

import (
	"slices"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// The time of an imported backup is a claim of another server. It never shows
// that a Job of this server still runs, or that a copy is offsite (#1129).
func TestImportedPBSPointIsNoSignOfLife(t *testing.T) {
	f := newCheckInFixture(t)
	dest, err := f.d.CreateStorageDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	f.dest = dest
	jobID := f.job("Documents", nil)
	if _, err := f.d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "docs", Settings: "{}"}); err != nil {
		t.Fatal(err)
	}
	const snapshot = `{"imported":true,"item_types":{"docs":"folder"},"pbs":{"version":1,"server_id":"a","server_name":"a","backup_type":"host","backup_id":"a-job-1","backup_time":1,"items":[{"name":"docs","type":"folder","archive":"folder-docs","size":1}]}}`
	point := db.RestorePoint{JobID: jobID, StorageDestID: dest, BackupType: "full", Metadata: snapshot}
	if !point.ImportedFromPBS() {
		t.Fatal("the point is not an imported one")
	}
	if _, _, err := f.d.CreateImportedPBSPoint(t.Context(), db.ImportedPBSBackup{
		Job: db.Job{ID: jobID}, Run: db.JobRun{Status: db.JobRunStatusImported, BackupType: "full"}, Point: point, At: checkInNow, SeenOn: "pbs",
	}); err != nil {
		t.Fatal(err)
	}
	f.run(jobID, "completed", 60*24*time.Hour, nil)

	if got := f.eval(CheckInOptions{}).StaleJobs; !slices.Equal(got, []string{"Documents"}) {
		t.Errorf("the check-in calls %v stale", got)
	}
	summary, err := BuildSummary(t.Context(), f.d, checkInNow)
	if err != nil {
		t.Fatal(err)
	}
	if stale := summary["stale_jobs"].([]staleJob); len(stale) != 1 {
		t.Errorf("stale jobs = %+v", stale)
	}
	if summary["up_to_date_items"] != 0 || summary["protected_items"] != 1 {
		t.Errorf("%v items up to date, %v protected", summary["up_to_date_items"], summary["protected_items"])
	}
	if counts, err := f.d.CountRetainedRestorePointsByDestination(t.Context()); err != nil || counts[dest] != 0 {
		t.Errorf("points that count for offsite = %v, %v", counts, err)
	}
	if hasOwnRestorePoint([]db.RestorePoint{point}) {
		t.Error("the imported point counts as a first backup")
	}
}

package drkit

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// After a Job moves its Primary (#857), the kit names the Destination of the
// newest Restore Point and every Destination still holding the Job's points,
// so a recovery looks for old points where they really are.
func TestKitNamesRestorePointDestinations(t *testing.T) {
	d := openTestDB(t)
	oldID, err := d.CreateStorageDestination(db.StorageDestination{Name: "Old NAS", Type: "local", Config: `{"path":"/mnt/user/old"}`})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := d.CreateStorageDestination(db.StorageDestination{Name: "New NAS", Type: "local", Config: `{"path":"/mnt/user/new"}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "Moved", Enabled: true, StorageDestID: oldID})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE jobs SET storage_dest_id = ? WHERE id = ?`, newID, jobID); err != nil {
		t.Fatal(err)
	}
	newRun, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: newRun, JobID: jobID, BackupType: "full", StoragePath: "/new"}); err != nil {
		t.Fatal(err)
	}
	// The newest point is on New NAS whichever way the clock rounds.
	if _, err := d.Exec(`UPDATE restore_points SET created_at = datetime('now', '-1 day') WHERE storage_path = '/old'`); err != nil {
		t.Fatal(err)
	}

	kit, err := Collect(context.Background(), d, testOptions(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(kit.Jobs) != 1 {
		t.Fatalf("jobs = %+v", kit.Jobs)
	}
	job := kit.Jobs[0]
	if job.LatestRestorePoint == nil || job.LatestRestorePoint.Destination != "New NAS" {
		t.Fatalf("latest restore point = %+v", job.LatestRestorePoint)
	}
	if !slices.Equal(job.RestorePointDestinations, []string{"New NAS", "Old NAS"}) {
		t.Fatalf("restore point destinations = %v", job.RestorePointDestinations)
	}

	var buf bytes.Buffer
	if err := Write(&buf, kit, nil); err != nil {
		t.Fatal(err)
	}
	files := readZip(t, buf.Bytes())
	readme := string(files[ReadmeFile])
	if !strings.Contains(readme, "on New NAS") || !strings.Contains(readme, "Restore Points stored on: New NAS, Old NAS") {
		t.Errorf("README:\n%s", readme)
	}
	guide := string(files[GuideFile])
	if !strings.Contains(guide, "on New NAS") || !strings.Contains(guide, "New NAS, Old NAS") {
		t.Errorf("guide does not name the Restore Point Destinations")
	}
	if !strings.Contains(string(files[ManifestFile]), `"restore_point_destinations"`) {
		t.Errorf("manifest does not list restore_point_destinations")
	}
}

// A Restore Point whose Destination was deleted names no Destination.
func TestKitRestorePointOnDeletedDestination(t *testing.T) {
	d := openTestDB(t)
	jobID, err := d.CreateJob(db.Job{Name: "Orphaned", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: 9999, BackupType: "full", StoragePath: "/gone"}); err != nil {
		t.Fatal(err)
	}
	kit, err := Collect(context.Background(), d, testOptions(nil))
	if err != nil {
		t.Fatal(err)
	}
	job := kit.Jobs[0]
	if job.LatestRestorePoint == nil || job.LatestRestorePoint.Destination != "" || len(job.RestorePointDestinations) != 0 {
		t.Fatalf("job = %+v (latest %+v)", job, job.LatestRestorePoint)
	}
	var buf bytes.Buffer
	if err := Write(&buf, kit, nil); err != nil {
		t.Fatal(err)
	}
	readme := string(readZip(t, buf.Bytes())[ReadmeFile])
	if strings.Contains(readme, "Restore Points stored on") || strings.Contains(readme, " on \n") {
		t.Errorf("README:\n%s", readme)
	}
}

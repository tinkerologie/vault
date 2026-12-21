package db

import (
	"testing"
	"time"
)

// TestListAnomalySampleRuns_979 keeps only finished backups that recorded a
// Restore Point and backed up every item, newest first: cancelled, failed,
// running and restore runs, runs with a failed item and runs whose
// Destinations recorded no Restore Point are left out.
func TestListAnomalySampleRuns_979(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d", Type: "local", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(Job{Name: "j", StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	add := func(runType, status string, finished bool, itemsFailed int, restorePoint int64) int64 {
		t.Helper()
		id, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: runType})
		if err != nil {
			t.Fatal(err)
		}
		if finished {
			if err := d.UpdateJobRun(JobRun{ID: id, Status: status, ItemsDone: 1, ItemsFailed: itemsFailed, SizeBytes: 10}); err != nil {
				t.Fatal(err)
			}
		}
		start = start.Add(time.Hour)
		if _, err := d.Exec(`UPDATE job_runs SET started_at = ? WHERE id = ?`, start.Format("2006-01-02 15:04:05"), id); err != nil {
			t.Fatal(err)
		}
		if restorePoint >= 0 {
			if _, err := d.UpsertJobRunDestination(JobRunDestination{
				JobRunID: id, StorageDestID: destID, Role: JobRunDestRolePrimary, Status: status, RestorePointID: restorePoint,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	legacy := add("backup", "success", true, 0, -1)
	add("backup", "cancelled", true, 0, 4)
	add("backup", "failed", true, 1, 0)
	add("backup", "running", false, 0, -1)
	add("restore", "completed", true, 0, -1)
	add("backup", "partial", true, 1, 5)
	add("backup", "completed", true, 0, 0)
	partial := add("backup", "partial", true, 0, 6)
	completed := add("backup", "completed", true, 0, 7)

	runs, err := d.ListAnomalySampleRuns(jobID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, r := range runs {
		got = append(got, r.ID)
	}
	want := []int64{completed, partial, legacy}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("sample runs = %v, want %v", got, want)
	}
	for _, id := range want {
		if ok, err := d.IsAnomalySampleRun(id); err != nil || !ok {
			t.Errorf("IsAnomalySampleRun(%d) = %v, %v; want true", id, ok, err)
		}
	}
	if ok, err := d.IsAnomalySampleRun(9999); err != nil || ok {
		t.Errorf("IsAnomalySampleRun(missing) = %v, %v; want false", ok, err)
	}
	if n, err := d.ResolveAnomaliesFromNonSampleRuns(jobID, nil, time.Now()); err != nil || n != 0 {
		t.Errorf("ResolveAnomaliesFromNonSampleRuns(no detectors) = %d, %v; want 0, nil", n, err)
	}
}

// TestAnomalySampleRunQueriesSurfaceErrors_979: every query reports a failed
// database instead of treating it as "no sample".
func TestAnomalySampleRunQueriesSurfaceErrors_979(t *testing.T) {
	d := closedTestDB(t)
	if _, err := d.ListAnomalySampleRuns(1, 10); err == nil {
		t.Error("ListAnomalySampleRuns on a closed DB: want error")
	}
	if _, err := d.IsAnomalySampleRun(1); err == nil {
		t.Error("IsAnomalySampleRun on a closed DB: want error")
	}
	if _, err := d.ListDBDumpSampleHistory(1, "db", 2, 10); err == nil {
		t.Error("ListDBDumpSampleHistory on a closed DB: want error")
	}
	if _, err := d.ResolveAnomaliesFromNonSampleRuns(1, []string{"size_drift"}, time.Now()); err == nil {
		t.Error("ResolveAnomaliesFromNonSampleRuns on a closed DB: want error")
	}
}

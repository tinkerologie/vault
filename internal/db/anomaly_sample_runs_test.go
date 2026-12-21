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
	before, err := d.ListAnomalySampleRunsBefore(completed, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 || before[0].ID != partial || before[1].ID != legacy {
		t.Errorf("sample runs before %d = %+v, want %d then %d", completed, before, partial, legacy)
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
	if _, err := d.ListAnomalySampleRunsBefore(1, 10); err == nil {
		t.Error("ListAnomalySampleRunsBefore on a closed DB: want error")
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

// TestDBDumpSampleHistoryOutlivesRunPurge_979: Database Dump history outlives
// run history, so a dump recorded by a cancelled or failed run stays out of
// the history after that run's row is purged; a completed run's dump stays in.
func TestDBDumpSampleHistoryOutlivesRunPurge_979(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d", Type: "local", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(Job{Name: "j", StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	run := func(status string, itemsFailed int, dump int64) int64 {
		t.Helper()
		id, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.UpdateJobRun(JobRun{ID: id, Status: status, ItemsDone: 1, ItemsFailed: itemsFailed}); err != nil {
			t.Fatal(err)
		}
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: jobID, RunID: id, ItemName: "db", Kind: "postgres", UncompressedBytes: dump}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	completed := run("completed", 0, 100)
	cancelled := run("cancelled", 0, 1<<20)
	failed := run("failed", 1, 2<<20)
	current := run("running", 0, 50)

	if _, err := d.Exec(`DELETE FROM job_runs WHERE id IN (?, ?, ?)`, completed, cancelled, failed); err != nil {
		t.Fatal(err)
	}

	history, err := d.ListDBDumpSampleHistory(jobID, "db", current, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].RunID != completed {
		t.Fatalf("history after purge = %+v, want only the completed run %d's dump", history, completed)
	}
}

// TestDBDumpSampleHistorySurvivesNonSampleRuns_979: the per-item bound keeps
// the newest 30 dumps for the staging estimate, and also the newest 30 from
// sample runs, so 30 cancelled runs in a row do not erase the anomaly
// history.
func TestDBDumpSampleHistorySurvivesNonSampleRuns_979(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d", Type: "local", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(Job{Name: "j", StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	run := func(status string) int64 {
		t.Helper()
		id, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: jobID, RunID: id, ItemName: "db", Kind: "postgres", UncompressedBytes: 100}); err != nil {
			t.Fatal(err)
		}
		if err := d.UpdateJobRun(JobRun{ID: id, Status: status, ItemsDone: 1}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	completed := run("completed")
	for range 30 {
		run("cancelled")
	}
	current := run("running")

	history, err := d.ListDBDumpSampleHistory(jobID, "db", current, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].RunID != completed {
		t.Fatalf("history = %+v, want the completed run %d's dump", history, completed)
	}
	latest, err := d.ListDBDumpSamplesBefore(jobID, "db", current, 1)
	if err != nil || len(latest) != 1 || latest[0].RunID != current-1 {
		t.Errorf("latest dump for the staging estimate = %+v, %v; want run %d", latest, err, current-1)
	}
}

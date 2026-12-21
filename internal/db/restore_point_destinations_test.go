package db

import (
	"context"
	"testing"
	"time"
)

// seedPointsOn records n Restore Points for jobID stored on destID.
func seedPointsOn(t *testing.T, d *DB, jobID, destID int64, n int) {
	t.Helper()
	runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := d.CreateRestorePoint(RestorePoint{JobID: jobID, JobRunID: runID, StorageDestID: destID, BackupType: "full", StoragePath: "/x"}); err != nil {
			t.Fatal(err)
		}
	}
}

// A Destination still holding Restore Points is not free to delete (#857),
// whichever Job they belong to and whether or not a Job still targets it.
func TestCountRestorePointsByStorageDestID(t *testing.T) {
	d := setupTestDB(t)
	a, _ := d.CreateStorageDestination(StorageDestination{Name: "A", Type: "local", Config: "{}"})
	b, _ := d.CreateStorageDestination(StorageDestination{Name: "B", Type: "local", Config: "{}"})
	jobID, _ := d.CreateJob(Job{Name: "j", StorageDestID: a})
	seedPointsOn(t, d, jobID, a, 2)
	// The Job moves to B; its two points stay on A.
	if _, err := d.Exec(`UPDATE jobs SET storage_dest_id = ? WHERE id = ?`, b, jobID); err != nil {
		t.Fatal(err)
	}
	seedPointsOn(t, d, jobID, b, 1)

	for dest, want := range map[int64]int{a: 2, b: 1, 999: 0} {
		if got, err := d.CountRestorePointsByStorageDestID(dest); err != nil || got != want {
			t.Errorf("CountRestorePointsByStorageDestID(%d) = %d, %v; want %d", dest, got, err, want)
		}
	}
}

func TestCountRestorePointsByStorageDestIDReportsQueryErrors(t *testing.T) {
	d := setupTestDB(t)
	if _, err := d.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CountRestorePointsByStorageDestID(1); err == nil {
		t.Fatal("expected an error when restore points cannot be read")
	}
}

// The Job Editor warns from the per-Destination counts of a Job's Restore
// Points (#857): each point counts on the Destination it is stored on.
func TestCountJobRestorePointsByDestination(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()
	a, _ := d.CreateStorageDestination(StorageDestination{Name: "A", Type: "local", Config: "{}"})
	b, _ := d.CreateStorageDestination(StorageDestination{Name: "B", Type: "s3", Config: "{}"})
	jobID, _ := d.CreateJob(Job{Name: "j", StorageDestID: a})
	other, _ := d.CreateJob(Job{Name: "other", StorageDestID: b})
	seedPointsOn(t, d, jobID, a, 2)
	seedPointsOn(t, d, jobID, b, 1)
	seedPointsOn(t, d, other, b, 5)

	got, err := d.CountJobRestorePointsByDestination(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[a] != 2 || got[b] != 1 {
		t.Fatalf("counts = %v, want {%d:2, %d:1}", got, a, b)
	}
	if got, err := d.CountJobRestorePointsByDestination(ctx, 999); err != nil || len(got) != 0 {
		t.Fatalf("unknown job = %v, %v; want empty", got, err)
	}
	if _, err := d.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CountJobRestorePointsByDestination(ctx, jobID); err == nil {
		t.Fatal("expected an error when restore points cannot be read")
	}
}

// Imported AppData Backup history records the Destination it was imported
// from at once (#857), rather than waiting for the backfill on next open.
func TestLegacyImportsRecordTheirDestination(t *testing.T) {
	ctx := context.Background()
	d := openMigrationTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "legacy-src", Type: "local", Config: `{"path":"/tmp/legacy-dest"}`, ReadOnly: true, MigrationSource: "appdata.backup"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(Job{Name: "Legacy", StorageDestID: destID, JobKind: JobKindLegacyHistory})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := d.UpsertMigrationSession(ctx, MigrationSession{SourceIdentity: "appdata.backup:/tmp/legacy-dest", Status: "discovered"})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := d.UpsertMigrationSet(ctx, MigrationSet{SessionID: sess.ID, ScheduleKey: "main", SetName: "ab_1", SetPath: "/tmp/legacy-dest/ab_1", Available: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 4, 1, 3, 0, 0, 0, time.UTC)
	_, atomicID, _, err := d.ImportLegacySetAtomic(ctx, ms.ID, JobRun{JobID: jobID, Status: JobRunStatusImported, BackupType: "full"},
		RestorePoint{JobID: jobID, StoragePath: "ab_1", LegacySource: "appdata.backup", LegacySetID: ms.ID, LegacyAvailable: true}, ts)
	if err != nil {
		t.Fatal(err)
	}
	_, legacyID, err := d.CreateLegacyRestorePoint(ctx, JobRun{JobID: jobID, Status: JobRunStatusImported, BackupType: "full"},
		RestorePoint{JobID: jobID, StoragePath: "ab_2", LegacySource: "appdata.backup", LegacySetID: 4242, LegacyAvailable: true}, ts)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{atomicID, legacyID} {
		var got int64
		if err := d.QueryRow(`SELECT storage_dest_id FROM restore_points WHERE id = ?`, id).Scan(&got); err != nil || got != destID {
			t.Errorf("restore point %d storage_dest_id = %d, %v; want %d", id, got, err, destID)
		}
	}
}

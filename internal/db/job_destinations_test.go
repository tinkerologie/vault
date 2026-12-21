package db

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestMultiDestMigrationAndBackfillIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "primary", Type: "local", Config: `{"path":"/tmp/p"}`})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	jobID, err := d.CreateJob(Job{Name: "job-backfill", StorageDestID: destID})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	// Simulate a pre-#803 restore_points row with storage_dest_id = 0.
	res, err := d.Exec(`INSERT INTO restore_points (job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata, size_bytes) VALUES (?, ?, 0, 'full', 'job/run1', '{}', 123)`, runID, jobID)
	if err != nil {
		t.Fatalf("insert legacy rp: %v", err)
	}
	rpID, _ := res.LastInsertId()

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open triggers idempotent migrations + backfill.
	d2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen 1: %v", err)
	}
	var rawDestID int64
	if err := d2.QueryRow(`SELECT storage_dest_id FROM restore_points WHERE id = ?`, rpID).Scan(&rawDestID); err != nil {
		t.Fatalf("query raw storage_dest_id: %v", err)
	}
	if rawDestID != destID {
		t.Fatalf("backfilled storage_dest_id = %d, want %d", rawDestID, destID)
	}
	rp, err := d2.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}
	if rp.StorageDestID != destID || rp.StorageDestName != "primary" {
		t.Fatalf("rp dest = (%d, %q), want (%d, primary)", rp.StorageDestID, rp.StorageDestName, destID)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}

	// Re-open a second time to verify full idempotency.
	d3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen 2: %v", err)
	}
	defer d3.Close()
	rp2, err := d3.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint after 2nd reopen: %v", err)
	}
	if rp2.StorageDestID != destID {
		t.Fatalf("after 2nd reopen storage_dest_id = %d, want %d", rp2.StorageDestID, destID)
	}
}

func TestJobDestinationJSONDefaultInheritRetention(t *testing.T) {
	var jd JobDestination
	if err := json.Unmarshal([]byte(`{"storage_dest_id": 7}`), &jd); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !jd.InheritRetention {
		t.Fatalf("omitted inherit_retention = false, want true")
	}
	if jd.StorageDestID != 7 {
		t.Fatalf("storage_dest_id = %d, want 7", jd.StorageDestID)
	}

	var jdFalse JobDestination
	if err := json.Unmarshal([]byte(`{"storage_dest_id": 8, "inherit_retention": false, "retention_count": 3}`), &jdFalse); err != nil {
		t.Fatalf("Unmarshal explicit false: %v", err)
	}
	if jdFalse.InheritRetention || jdFalse.RetentionCount != 3 {
		t.Fatalf("got inherit=%v count=%d, want false, 3", jdFalse.InheritRetention, jdFalse.RetentionCount)
	}
}

func TestJobDestinationsAggregateAndQueries(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	ctx := context.Background()
	pID, _ := d.CreateStorageDestination(StorageDestination{Name: "primary-local", Type: "local", Config: `{"path":"/tmp/p"}`})
	s1ID, _ := d.CreateStorageDestination(StorageDestination{Name: "secondary-s3", Type: "s3", Config: `{}`})
	s2ID, _ := d.CreateStorageDestination(StorageDestination{Name: "secondary-dedup", Type: "local", Config: `{"path":"/tmp/d"}`, DedupEnabled: true})

	// Single-dest job omits secondary_destinations in JSON.
	singleJob, _, err := d.CreateJobWithItems(ctx, Job{Name: "single", StorageDestID: pID}, nil, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems single: %v", err)
	}
	rawSingle, _ := json.Marshal(singleJob)
	if json.Valid(rawSingle) {
		var m map[string]any
		_ = json.Unmarshal(rawSingle, &m)
		if _, exists := m["secondary_destinations"]; exists {
			t.Fatalf("expected secondary_destinations omitted for single-dest job, got %s", rawSingle)
		}
	}

	// Multi-dest job persists both secondary destinations atomically.
	multi, _, err := d.CreateJobWithItems(ctx, Job{
		Name:          "multi",
		Enabled:       true,
		StorageDestID: pID,
		SecondaryDestinations: []JobDestination{
			{StorageDestID: s1ID, InheritRetention: true, RetentionCount: 99}, // normalized to 0 when inheriting
			{StorageDestID: s2ID, InheritRetention: false, RetentionCount: 2, KeepDaily: 5},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems multi: %v", err)
	}
	if len(multi.SecondaryDestinations) != 2 {
		t.Fatalf("len(SecondaryDestinations) = %d, want 2", len(multi.SecondaryDestinations))
	}
	if multi.SecondaryDestinations[0].RetentionCount != 0 || !multi.SecondaryDestinations[0].InheritRetention {
		t.Fatalf("inheriting secondary should normalize retention_count to 0, got %+v", multi.SecondaryDestinations[0])
	}
	if multi.SecondaryDestinations[1].InheritRetention || multi.SecondaryDestinations[1].RetentionCount != 2 || multi.SecondaryDestinations[1].KeepDaily != 5 {
		t.Fatalf("override secondary mismatch: %+v", multi.SecondaryDestinations[1])
	}
	if !multi.UsesStorageDestination(pID) || !multi.UsesStorageDestination(s1ID) || !multi.UsesStorageDestination(s2ID) || multi.UsesStorageDestination(9999) {
		t.Fatalf("UsesStorageDestination mismatch for %+v", multi.AllStorageDestIDs())
	}

	// ListJobs and GetJobByName also hydrate SecondaryDestinations.
	listed, err := d.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	foundMulti := false
	for _, j := range listed {
		if j.ID == multi.ID && len(j.SecondaryDestinations) == 2 {
			foundMulti = true
		}
	}
	if !foundMulti {
		t.Fatalf("ListJobs did not hydrate SecondaryDestinations")
	}
	byName, err := d.GetJobByName("multi")
	if err != nil || len(byName.SecondaryDestinations) != 2 {
		t.Fatalf("GetJobByName: err=%v len=%d", err, len(byName.SecondaryDestinations))
	}

	// Update with nil SecondaryDestinations preserves them.
	keepJob := multi
	keepJob.SecondaryDestinations = nil
	keepJob.Description = "updated"
	updatedKeep, _, err := d.UpdateJobWithItems(ctx, multi.ID, keepJob, nil, nil)
	if err != nil {
		t.Fatalf("UpdateJobWithItems keep: %v", err)
	}
	if len(updatedKeep.SecondaryDestinations) != 2 {
		t.Fatalf("omitted SecondaryDestinations should preserve 2, got %d", len(updatedKeep.SecondaryDestinations))
	}

	// Create Restore Points on Primary, Secondary S3 (offsite), and Secondary Dedup.
	runID, err := d.CreateJobRun(JobRun{JobID: multi.ID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	// Running backup counts on primary AND secondary destinations.
	for _, did := range []int64{pID, s1ID, s2ID} {
		cnt, err := d.CountRunningBackupsOnDestination(did)
		if err != nil || cnt != 1 {
			t.Fatalf("CountRunningBackupsOnDestination(%d) = %d, %v; want 1", did, cnt, err)
		}
		active, err := d.CountActiveRunsOnDestination(ctx, did)
		if err != nil || active != 1 {
			t.Fatalf("CountActiveRunsOnDestination(%d) = %d, %v; want 1", did, active, err)
		}
	}

	rpPrim, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: multi.ID, StorageDestID: pID, BackupType: "full", StoragePath: "multi/r1", SizeBytes: 100})
	if err != nil {
		t.Fatalf("CreateRestorePoint prim: %v", err)
	}
	rpSec1, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: multi.ID, StorageDestID: s1ID, BackupType: "full", StoragePath: "multi/r1", SizeBytes: 100})
	if err != nil {
		t.Fatalf("CreateRestorePoint sec1: %v", err)
	}
	rpSec2, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: multi.ID, StorageDestID: s2ID, BackupType: "full", StoragePath: "multi/r1", SizeBytes: 250})
	if err != nil {
		t.Fatalf("CreateRestorePoint sec2: %v", err)
	}

	// Offsite counting includes Secondary S3 Restore Point!
	offsiteCounts, err := d.CountRetainedRestorePointsByDestination(ctx)
	if err != nil {
		t.Fatalf("CountRetainedRestorePointsByDestination: %v", err)
	}
	if offsiteCounts[pID] != 1 || offsiteCounts[s1ID] != 1 || offsiteCounts[s2ID] != 1 {
		t.Fatalf("offsite counts = %v, want 1 each for %d, %d, %d", offsiteCounts, pID, s1ID, s2ID)
	}

	// DedupAggregates on Secondary Dedup counts ONLY its own 250 bytes, not Primary's 100!
	agg, err := d.DedupAggregates(s2ID)
	if err != nil {
		t.Fatalf("DedupAggregates: %v", err)
	}
	if agg.LogicalBytes != 250 {
		t.Fatalf("DedupAggregates(s2ID).LogicalBytes = %d, want 250", agg.LogicalBytes)
	}

	// GetLastRestorePointPreferPrimary returns Primary ahead of Secondary for same timestamp.
	pref, err := d.GetLastRestorePointPreferPrimary(multi.ID)
	if err != nil {
		t.Fatalf("GetLastRestorePointPreferPrimary: %v", err)
	}
	if pref.ID != rpPrim {
		t.Fatalf("GetLastRestorePointPreferPrimary = %d, want primary %d", pref.ID, rpPrim)
	}
	// Destination-scoped queries return exact per-dest Restore Points.
	lastSec2, err := d.GetLastRestorePointForDest(multi.ID, s2ID)
	if err != nil || lastSec2.ID != rpSec2 {
		t.Fatalf("GetLastRestorePointForDest(s2) = %d, %v; want %d", lastSec2.ID, err, rpSec2)
	}

	// Record JobRunDestinations and verify hydration on GetJobRun / GetJobRuns / ListJobRuns / ListRecentRuns.
	now := time.Now().UTC()
	_, _ = d.UpsertJobRunDestination(JobRunDestination{
		JobRunID: runID, StorageDestID: s1ID, StorageDestName: "secondary-s3",
		Role: JobRunDestRoleSecondary, Status: "completed", RestorePointID: rpSec1, SizeBytes: 100, StartedAt: &now, CompletedAt: &now,
	})
	_, _ = d.UpsertJobRunDestination(JobRunDestination{
		JobRunID: runID, StorageDestID: pID, StorageDestName: "primary-local",
		Role: JobRunDestRolePrimary, Status: "completed", RestorePointID: rpPrim, SizeBytes: 100, StartedAt: &now, CompletedAt: &now,
	})
	gotRun, err := d.GetJobRun(runID)
	if err != nil {
		t.Fatalf("GetJobRun: %v", err)
	}
	if len(gotRun.Destinations) != 2 || gotRun.Destinations[0].Role != JobRunDestRolePrimary {
		t.Fatalf("GetJobRun.Destinations = %+v, want primary first", gotRun.Destinations)
	}
	if runs, err := d.GetJobRuns(multi.ID, 10); err != nil || len(runs) != 1 || len(runs[0].Destinations) != 2 {
		t.Fatalf("GetJobRuns hydration failed: err=%v runs=%+v", err, runs)
	}
	if runs, err := d.ListJobRuns(ctx, 10); err != nil || len(runs) != 1 || len(runs[0].Destinations) != 2 {
		t.Fatalf("ListJobRuns hydration failed: err=%v", err)
	}
	if runs, err := d.ListRecentRuns(10); err != nil || len(runs) != 1 || len(runs[0].Destinations) != 2 {
		t.Fatalf("ListRecentRuns hydration failed: err=%v", err)
	}

	// Secondary job counts & deletion of Secondary-only destination detaches without disabling Job!
	secCnt, err := d.CountSecondaryJobsByStorageDestID(s1ID)
	if err != nil || secCnt != 1 {
		t.Fatalf("CountSecondaryJobsByStorageDestID(s1) = %d, %v", secCnt, err)
	}
	secRefs, err := d.ListSecondaryJobsByStorageDestID(s1ID)
	if err != nil || len(secRefs) != 1 || secRefs[0].ID != multi.ID {
		t.Fatalf("ListSecondaryJobsByStorageDestID(s1) = %+v, %v", secRefs, err)
	}
	if err := d.DeleteStorageDestination(s1ID); err != nil {
		t.Fatalf("DeleteStorageDestination(s1): %v", err)
	}
	afterDel, err := d.GetJob(multi.ID)
	if err != nil {
		t.Fatalf("GetJob after deleting secondary dest: %v", err)
	}
	if !afterDel.Enabled {
		t.Fatalf("deleting secondary-only destination must NOT disable job")
	}
	if len(afterDel.SecondaryDestinations) != 1 || afterDel.SecondaryDestinations[0].StorageDestID != s2ID {
		t.Fatalf("remaining SecondaryDestinations = %+v, want only s2ID=%d", afterDel.SecondaryDestinations, s2ID)
	}
	// Preserved Restore Point on deleted Secondary still exists with its storage_dest_id!
	if preservedRP, err := d.GetRestorePoint(rpSec1); err != nil || preservedRP.StorageDestID != s1ID {
		t.Fatalf("preserved RP on deleted secondary = %+v, %v", preservedRP, err)
	}
	// Run destination keeps snapshot name even after destination row is deleted!
	afterRun, err := d.GetJobRun(runID)
	if err != nil || len(afterRun.Destinations) != 2 || afterRun.Destinations[1].StorageDestName != "secondary-s3" {
		t.Fatalf("deleted dest snapshot name lost: %+v, %v", afterRun.Destinations, err)
	}

	// Cover direct helper methods on job_destinations.go.
	listDests, err := d.ListJobDestinations(multi.ID)
	if err != nil || len(listDests) != 1 || listDests[0].StorageDestID != s2ID {
		t.Fatalf("ListJobDestinations = %+v, %v", listDests, err)
	}
	if cntAll, err := d.CountAllJobsByStorageDestID(s2ID); err != nil || cntAll != 1 {
		t.Fatalf("CountAllJobsByStorageDestID(s2) = %d, %v", cntAll, err)
	}
	if cntRP, err := d.CountRestorePointsByStorageDestID(s2ID); err != nil || cntRP != 1 {
		t.Fatalf("CountRestorePointsByStorageDestID(s2) = %d, %v", cntRP, err)
	}
	if rpsForS2, err := d.ListRestorePointsForDest(ctx, multi.ID, s2ID); err != nil || len(rpsForS2) != 1 || rpsForS2[0].ID != rpSec2 {
		t.Fatalf("ListRestorePointsForDest(s2) = %+v, %v", rpsForS2, err)
	}
	if lastFullS2, err := d.GetLastRestorePointByTypeForDest(multi.ID, s2ID, "full"); err != nil || lastFullS2.ID != rpSec2 {
		t.Fatalf("GetLastRestorePointByTypeForDest(s2, full) = %+v, %v", lastFullS2, err)
	}
	if err := d.SetJobDestinations(ctx, multi.ID, []JobDestination{{StorageDestID: s2ID, InheritRetention: false, RetentionCount: 9}}); err != nil {
		t.Fatalf("SetJobDestinations: %v", err)
	}
	if updatedDests, err := d.ListJobDestinationsContext(ctx, multi.ID); err != nil || len(updatedDests) != 1 || updatedDests[0].RetentionCount != 9 {
		t.Fatalf("ListJobDestinationsContext after SetJobDestinations = %+v, %v", updatedDests, err)
	}
	// GetLastRestorePointPreferPrimary falls back to Secondary when Primary has no RP.
	if err := d.DeleteRestorePoint(rpPrim); err != nil {
		t.Fatalf("DeleteRestorePoint(rpPrim): %v", err)
	}
	fallbackRP, err := d.GetLastRestorePointPreferPrimary(multi.ID)
	if err != nil || fallbackRP.ID == 0 || fallbackRP.StorageDestID == pID {
		t.Fatalf("GetLastRestorePointPreferPrimary fallback = %+v, %v", fallbackRP, err)
	}

	// Model helper methods: AllStorageDestIDs, HasSecondaryDestinations, EffectiveStorageDestID.
	jModel := Job{
		StorageDestID: pID,
		SecondaryDestinations: []JobDestination{
			{StorageDestID: s2ID},
			{StorageDestID: 0}, // ignored
		},
	}
	allIDs := jModel.AllStorageDestIDs()
	if len(allIDs) != 2 || allIDs[0] != pID || allIDs[1] != s2ID {
		t.Fatalf("AllStorageDestIDs = %v, want [%d %d]", allIDs, pID, s2ID)
	}
	if !jModel.UsesStorageDestination(pID) || !jModel.UsesStorageDestination(s2ID) || jModel.UsesStorageDestination(0) || jModel.UsesStorageDestination(99999) {
		t.Fatalf("UsesStorageDestination returned unexpected result")
	}
	if got := EffectiveStorageDestID(RestorePoint{StorageDestID: s2ID}, jModel); got != s2ID {
		t.Fatalf("EffectiveStorageDestID explicit = %d, want %d", got, s2ID)
	}
	if got := EffectiveStorageDestID(RestorePoint{StorageDestID: 0}, jModel); got != pID {
		t.Fatalf("EffectiveStorageDestID fallback = %d, want %d", got, pID)
	}
	// ListJobs exercises allJobDestinations LEFT JOIN storage_destinations.
	allJobs, err := d.ListJobs()
	if err != nil || len(allJobs) == 0 {
		t.Fatalf("ListJobs = %+v, %v", allJobs, err)
	}
	if len(allJobs[0].SecondaryDestinations) != 1 || allJobs[0].SecondaryDestinations[0].StorageDestName != "secondary-dedup" {
		t.Fatalf("ListJobs LEFT JOIN name = %+v", allJobs[0].SecondaryDestinations)
	}

	// Closed-DB error paths for job_destinations.go queries.
	closedDB, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = closedDB.Close()
	if _, err := closedDB.ListJobDestinations(1); err == nil {
		t.Errorf("expected error from ListJobDestinations on closed DB")
	}
	if _, err := closedDB.allJobDestinations(ctx); err == nil {
		t.Errorf("expected error from allJobDestinations on closed DB")
	}
	if err := closedDB.SetJobDestinations(ctx, 1, []JobDestination{{StorageDestID: 2}}); err == nil {
		t.Errorf("expected error from SetJobDestinations on closed DB")
	}
	if _, err := closedDB.UpsertJobRunDestination(JobRunDestination{JobRunID: 1, StorageDestID: 2}); err == nil {
		t.Errorf("expected error from UpsertJobRunDestination on closed DB")
	}
	if _, err := closedDB.ListJobRunDestinations(1); err == nil {
		t.Errorf("expected error from ListJobRunDestinations on closed DB")
	}
	if err := closedDB.attachRunDestinations(ctx, []JobRun{{ID: 1}}); err == nil {
		t.Errorf("expected error from attachRunDestinations on closed DB")
	}
	if _, err := closedDB.ListSecondaryJobsByStorageDestID(1); err == nil {
		t.Errorf("expected error from ListSecondaryJobsByStorageDestID on closed DB")
	}
	if _, err := closedDB.ListRestorePointsForDest(ctx, 1, 2); err == nil {
		t.Errorf("expected error from ListRestorePointsForDest on closed DB")
	}
}

// TestListRestorePointDestIDsForJob covers #857: the distinct Destinations
// that hold a Job's Restore Points, including a former Primary and an
// unbackfilled row that falls back to the Job's current Primary.
func TestListRestorePointDestIDsForJob(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx := t.Context()

	newDest := func(name string) int64 {
		t.Helper()
		id, err := d.CreateStorageDestination(StorageDestination{Name: name, Type: "local", Config: `{"path":"/tmp/` + name + `"}`})
		if err != nil {
			t.Fatalf("CreateStorageDestination(%s): %v", name, err)
		}
		return id
	}
	destA, destB, destC := newDest("a"), newDest("b"), newDest("c")
	jobID, err := d.CreateJob(Job{Name: "job-dests", StorageDestID: destB})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	otherJob, err := d.CreateJob(Job{Name: "other", StorageDestID: destC})
	if err != nil {
		t.Fatalf("CreateJob(other): %v", err)
	}

	if got, err := d.ListRestorePointDestIDsForJob(ctx, jobID); err != nil || len(got) != 0 {
		t.Fatalf("no points: got %v, %v; want empty", got, err)
	}

	addRP := func(job, dest int64, path string) {
		t.Helper()
		runID, err := d.CreateJobRun(JobRun{JobID: job, Status: "completed", BackupType: "full"})
		if err != nil {
			t.Fatalf("CreateJobRun: %v", err)
		}
		if _, err := d.Exec(`INSERT INTO restore_points (job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata) VALUES (?, ?, ?, 'full', ?, '{}')`,
			runID, job, dest, path); err != nil {
			t.Fatalf("insert rp: %v", err)
		}
	}
	addRP(jobID, destA, "job-dests/1")
	addRP(jobID, destA, "job-dests/2")
	addRP(jobID, 0, "job-dests/3") // unbackfilled: falls back to the Job's Primary (B)
	addRP(otherJob, destC, "other/1")

	got, err := d.ListRestorePointDestIDsForJob(ctx, jobID)
	if err != nil {
		t.Fatalf("ListRestorePointDestIDsForJob: %v", err)
	}
	want := []int64{destA, destB}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ListRestorePointDestIDsForJob = %v, want %v", got, want)
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := d.ListRestorePointDestIDsForJob(ctx, jobID); err == nil {
		t.Fatal("ListRestorePointDestIDsForJob on a closed database: want an error")
	}
}

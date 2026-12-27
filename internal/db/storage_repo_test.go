package db

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func setupTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestCreateAndGetStorageDestination(t *testing.T) {
	d := setupTestDB(t)
	dest := StorageDestination{Name: "local-backup", Type: "local", Config: `{"path":"/mnt/user/backups"}`}
	id, err := d.CreateStorageDestination(dest)
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}
	got, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	if got.Name != "local-backup" {
		t.Errorf("Name = %q, want %q", got.Name, "local-backup")
	}
}

func TestStorageDestinationAnomalySensitivityRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{Name: "anomaly-dest", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}

	// Defaults to "" on create (DB column DEFAULT '').
	got, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	if got.AnomalySensitivity != "" {
		t.Errorf("AnomalySensitivity after create = %q, want \"\"", got.AnomalySensitivity)
	}

	// Set via UpdateStorageDestination and confirm it round-trips.
	got.AnomalySensitivity = "permissive"
	if err := d.UpdateStorageDestination(got); err != nil {
		t.Fatalf("Update error = %v", err)
	}
	got2, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("GetStorageDestination after update error = %v", err)
	}
	if got2.AnomalySensitivity != "permissive" {
		t.Errorf("AnomalySensitivity after update = %q, want \"permissive\"", got2.AnomalySensitivity)
	}

	// A subsequent unrelated update (rename) must preserve the value.
	got2.Name = "anomaly-dest-renamed"
	if err := d.UpdateStorageDestination(got2); err != nil {
		t.Fatalf("Update (rename) error = %v", err)
	}
	got3, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("GetStorageDestination after rename error = %v", err)
	}
	if got3.AnomalySensitivity != "permissive" {
		t.Errorf("AnomalySensitivity after unrelated update = %q, want \"permissive\" (clobbered)", got3.AnomalySensitivity)
	}
}

func TestStorageDestinationStageBesideDestinationRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{Name: "stage-beside-dest", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatalf("Create error = %v", err)
	}

	// Defaults to false on create.
	got, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	if got.StageBesideDestination {
		t.Errorf("StageBesideDestination after create = %v, want false", got.StageBesideDestination)
	}

	// Set via UpdateStorageDestination and confirm it round-trips.
	got.StageBesideDestination = true
	if err := d.UpdateStorageDestination(got); err != nil {
		t.Fatalf("Update error = %v", err)
	}
	got2, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatalf("GetStorageDestination after update error = %v", err)
	}
	if !got2.StageBesideDestination {
		t.Errorf("StageBesideDestination after update = %v, want true", got2.StageBesideDestination)
	}

	// Also verify ListStorageDestinations loads it.
	dests, err := d.ListStorageDestinations()
	if err != nil {
		t.Fatalf("List error = %v", err)
	}
	found := false
	for _, dest := range dests {
		if dest.ID == id {
			found = true
			if !dest.StageBesideDestination {
				t.Errorf("ListStorageDestinations StageBesideDestination = %v, want true", dest.StageBesideDestination)
			}
		}
	}
	if !found {
		t.Fatalf("destination id %d not found in ListStorageDestinations", id)
	}

	// Create a new destination with StageBesideDestination = true directly.
	id2, err := d.CreateStorageDestination(StorageDestination{
		Name:                   "stage-beside-dest-direct",
		Type:                   "local",
		Config:                 "{}",
		StageBesideDestination: true,
	})
	if err != nil {
		t.Fatalf("Create direct error = %v", err)
	}
	gotDirect, err := d.GetStorageDestination(id2)
	if err != nil {
		t.Fatalf("Get direct error = %v", err)
	}
	if !gotDirect.StageBesideDestination {
		t.Errorf("StageBesideDestination created direct = %v, want true", gotDirect.StageBesideDestination)
	}
}

func TestListStorageDestinations(t *testing.T) {
	d := setupTestDB(t)
	d.CreateStorageDestination(StorageDestination{Name: "a", Type: "local", Config: "{}"})
	d.CreateStorageDestination(StorageDestination{Name: "b", Type: "smb", Config: "{}"})
	dests, err := d.ListStorageDestinations()
	if err != nil {
		t.Fatalf("List error = %v", err)
	}
	if len(dests) != 2 {
		t.Errorf("got %d destinations, want 2", len(dests))
	}
}

func TestDeleteStorageDestination(t *testing.T) {
	d := setupTestDB(t)
	id, _ := d.CreateStorageDestination(StorageDestination{Name: "del", Type: "local", Config: "{}"})
	if _, err := d.DeleteStorageDestination(id); err != nil {
		t.Fatalf("Delete error = %v", err)
	}
	_, err := d.GetStorageDestination(id)
	if err == nil {
		t.Error("Get after Delete should fail")
	}
}

// TestDeleteStorageDestinationOrphansDependents reproduces issue #113: a
// storage destination that still has dependent jobs (or replication sources)
// could not be deleted because jobs.storage_dest_id has a FK with no ON DELETE
// rule, so a bare DELETE raised a constraint violation -> "internal error" in
// the UI. The force-delete path must orphan the dependents (null their
// reference) and still delete the destination, matching the UI warning that
// "those jobs will no longer have a storage destination and will fail to run".
func TestDeleteStorageDestinationOrphansDependents(t *testing.T) {
	d := setupTestDB(t)
	destID, _ := d.CreateStorageDestination(StorageDestination{Name: "webdav", Type: "webdav", Config: "{}"})
	jobID, err := d.CreateJob(Job{Name: "nextcloud-backup", Enabled: true, StorageDestID: destID, BackupTypeChain: "full"})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	rsID, err := d.CreateReplicationSource(ReplicationSource{Name: "peer", Type: "vault", URL: "http://x", StorageDestID: destID})
	if err != nil {
		t.Fatalf("CreateReplicationSource error = %v", err)
	}

	// This is the operation that failed in #113.
	if disabled, err := d.DeleteStorageDestination(destID); err != nil || disabled != 1 {
		t.Fatalf("DeleteStorageDestination with dependents = %d disabled jobs, error %v; want 1", disabled, err)
	}

	if _, err := d.GetStorageDestination(destID); err == nil {
		t.Error("destination should be gone after delete")
	}

	// The dependent job must survive but be orphaned (storage_dest_id == 0).
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob after delete error = %v (orphaned job must remain readable)", err)
	}
	if job.Enabled {
		t.Error("orphaned job is still enabled, with nowhere to write")
	}
	if job.StorageDestID != 0 {
		t.Errorf("orphaned job StorageDestID = %d, want 0", job.StorageDestID)
	}

	// The replication source must also survive but be orphaned (StorageDestID == 0).
	src, err := d.GetReplicationSource(rsID)
	if err != nil {
		t.Fatalf("GetReplicationSource after delete: %v", err)
	}
	if src.StorageDestID != 0 {
		t.Errorf("replication source StorageDestID = %d, want 0 (orphaned)", src.StorageDestID)
	}

	// An orphaned job must still survive a round-trip update without
	// re-introducing the FK violation (0 must be written back as NULL).
	job.Description = "re-saved while orphaned"
	if err := d.UpdateJob(job); err != nil {
		t.Fatalf("UpdateJob on orphaned job error = %v", err)
	}
}

func TestCountStorageDestinationUsePrimaryJobs(t *testing.T) {
	d := setupTestDB(t)
	destID, _ := d.CreateStorageDestination(StorageDestination{Name: "test", Type: "local", Config: "{}"})
	otherID, _ := d.CreateStorageDestination(StorageDestination{Name: "other", Type: "local", Config: "{}"})

	tests := []struct {
		name      string
		setup     func()
		storageID int64
		want      int
	}{
		{
			name:      "no jobs",
			setup:     func() {},
			storageID: destID,
			want:      0,
		},
		{
			name: "two jobs on target, one on other",
			setup: func() {
				d.CreateJob(Job{Name: "job-a", StorageDestID: destID, BackupTypeChain: "full"})
				d.CreateJob(Job{Name: "job-b", StorageDestID: destID, BackupTypeChain: "full"})
				d.CreateJob(Job{Name: "job-c", StorageDestID: otherID, BackupTypeChain: "full"})
			},
			storageID: destID,
			want:      2,
		},
		{
			name:      "non-existent storage returns zero",
			setup:     func() {},
			storageID: 9999,
			want:      0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setup()
			use, err := d.CountStorageDestinationUse(tt.storageID)
			if err != nil {
				t.Fatalf("CountStorageDestinationUse() error = %v", err)
			}
			if got := use.PrimaryJobs; got != tt.want {
				t.Errorf("CountStorageDestinationUse(%d) = %d primary jobs, want %d", tt.storageID, got, tt.want)
			}
		})
	}
}

func TestRepointDedupChunksUpdatesPackOffsetLength(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "old", StorageID: destID, Path: "old.pack", SizeBytes: 100, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "new", StorageID: destID, Path: "new.pack", SizeBytes: 100, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	cid := []byte{0xcc, 0x01, 0x02, 0x03}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: cid, StorageID: destID, PackID: "old", Offset: 0, Length: 50}); err != nil {
		t.Fatal(err)
	}

	if err := d.RepointDedupChunks(destID, []DedupChunk{
		{ChunkID: cid, StorageID: destID, PackID: "new", Offset: 4096, Length: 60},
	}); err != nil {
		t.Fatal(err)
	}

	path, off, length, err := d.LocateDedupChunk(destID, cid)
	if err != nil {
		t.Fatal(err)
	}
	if path != "new.pack" || off != 4096 || length != 60 {
		t.Fatalf("re-point mismatch: got (%q, %d, %d)", path, off, length)
	}
}

func TestRepointDedupChunksEmptyIsNoop(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.RepointDedupChunks(destID, nil); err != nil {
		t.Fatal(err)
	}
	if err := d.RepointDedupChunks(destID, []DedupChunk{}); err != nil {
		t.Fatal(err)
	}
}

// TestRepointDedupChunksFailsOnMissingChunk guards a dangerous silent
// failure mode: if a caller passes a stale or wrong chunkID, the UPDATE
// matches zero rows. The previous behaviour would commit nothing and
// return nil — and the compaction caller would then delete the old pack,
// losing the chunk forever. We require a hard error and a rolled-back
// transaction instead.
func TestRepointDedupChunksFailsOnMissingChunk(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "new", StorageID: destID, Path: "new.pack", SizeBytes: 100, ChunkCount: 0}); err != nil {
		t.Fatal(err)
	}
	missing := []byte{0xff, 0xee}
	err = d.RepointDedupChunks(destID, []DedupChunk{
		{ChunkID: missing, StorageID: destID, PackID: "new", Offset: 1, Length: 1},
	})
	if err == nil {
		t.Fatal("RepointDedupChunks must error on missing chunk row, got nil")
	}
	// And the transaction must have rolled back — no row was inserted by accident.
	has, hasErr := d.HasDedupChunk(destID, missing)
	if hasErr != nil {
		t.Fatal(hasErr)
	}
	if has {
		t.Fatal("missing chunk row should not have been created by RepointDedupChunks")
	}
}

func TestUpdateStorageDestinationCapacityRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{
		Name: "cap-roundtrip", Type: "local", Config: `{"base_path":"/tmp/x"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	cap := CapacityRecord{
		TotalBytes: 1 << 40, // 1 TiB
		UsedBytes:  1 << 30, // 1 GiB
		FreeBytes:  (1 << 40) - (1 << 30),
		ProbedAt:   now,
		Source:     "statfs",
	}
	if err := d.UpdateStorageDestinationCapacity(id, cap, ""); err != nil {
		t.Fatal(err)
	}

	got, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.CapacityTotalBytes == nil || *got.CapacityTotalBytes != cap.TotalBytes {
		t.Errorf("total = %v, want %d", got.CapacityTotalBytes, cap.TotalBytes)
	}
	if got.CapacitySource != "statfs" {
		t.Errorf("source = %q, want statfs", got.CapacitySource)
	}
	if got.CapacityError != "" {
		t.Errorf("error = %q, want empty", got.CapacityError)
	}
}

// TestDedupAggregatesLogicalBytesIncludesMultiItem is a regression test:
// multi-item dedup restore points have a NULL manifest_id (their per-item
// manifest IDs live in metadata.item_manifests), so a logical-bytes query
// that filtered on `manifest_id IS NOT NULL` reported 0 for container dedup
// jobs and the Storage card showed a bogus 0x dedup ratio. LogicalBytes must
// sum size_bytes across ALL of the destination's restore points.
func TestDedupAggregatesLogicalBytesIncludesMultiItem(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{
		Name: "dedup", Type: "local", Config: `{"path":"/x"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(Job{Name: "j", StorageDestID: destID, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	// Multi-item style: manifest_id stays NULL, manifests in metadata.
	if _, err := d.CreateRestorePoint(RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "p/multi", SizeBytes: 1000,
		Metadata: `{"item_manifests":{"a":"00","b":"11"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	// Single-item style: manifest_id populated.
	singleID, err := d.CreateRestorePoint(RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "p/single", SizeBytes: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetRestorePointManifestID(singleID, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}

	agg, err := d.DedupAggregates(destID)
	if err != nil {
		t.Fatalf("DedupAggregates: %v", err)
	}
	if agg.LogicalBytes != 3000 {
		t.Errorf("LogicalBytes = %d, want 3000 (multi-item NULL-manifest RP must be counted)", agg.LogicalBytes)
	}
}

func TestMarkHealthRecoveredByBackup(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{
		Name: "recover-dest", Type: "local", Config: `{"path":"/tmp/recover"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Seed a failed health check in the past; a run starting later clears it.
	if err := d.UpdateStorageDestinationHealth(id, "failed", "disk offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(
		`UPDATE storage_destinations SET last_health_check_at = datetime('now', '-5 minutes') WHERE id = ?`, id,
	); err != nil {
		t.Fatal(err)
	}

	recovered, err := d.MarkHealthRecoveredByBackup(id, time.Now().UTC())
	if err != nil {
		t.Fatalf("MarkHealthRecoveredByBackup: %v", err)
	}
	if !recovered {
		t.Fatal("expected recovered=true for stale failed destination")
	}
	got, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHealthCheckStatus != "ok" {
		t.Errorf("status = %q, want ok", got.LastHealthCheckStatus)
	}
	if got.LastHealthCheckError != "" {
		t.Errorf("error = %q, want empty", got.LastHealthCheckError)
	}
	if got.LastHealthCheckAt == nil {
		t.Error("expected last_health_check_at to be populated")
	}

	// 2. Repeated call on an already-ok destination is idempotent and returns false.
	recoveredAgain, err := d.MarkHealthRecoveredByBackup(id, time.Now().UTC().Add(time.Minute))
	if err != nil {
		t.Fatalf("second MarkHealthRecoveredByBackup: %v", err)
	}
	if recoveredAgain {
		t.Error("expected recovered=false when destination is already ok")
	}

	// 3. A failed health check newer than runStartedAt must be preserved.
	if err := d.UpdateStorageDestinationHealth(id, "failed", "new check failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(
		`UPDATE storage_destinations SET last_health_check_at = datetime('now', '+5 minutes') WHERE id = ?`, id,
	); err != nil {
		t.Fatal(err)
	}
	recoveredNewer, err := d.MarkHealthRecoveredByBackup(id, time.Now().UTC())
	if err != nil {
		t.Fatalf("MarkHealthRecoveredByBackup with newer check: %v", err)
	}
	if recoveredNewer {
		t.Error("expected recovered=false when a newer failed check exists")
	}
	got, err = d.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHealthCheckStatus != "failed" || got.LastHealthCheckError != "new check failed" {
		t.Errorf("got status=%q err=%q, want failed/'new check failed'", got.LastHealthCheckStatus, got.LastHealthCheckError)
	}

	// 3b. A failed health check recorded in the exact same second as runStartedAt must be preserved.
	runStart := time.Now().UTC().Truncate(time.Second)
	sameSecond := runStart.Format("2006-01-02 15:04:05")
	if _, err := d.Exec(
		`UPDATE storage_destinations SET last_health_check_status = 'failed', last_health_check_error = 'same-second check', last_health_check_at = ? WHERE id = ?`,
		sameSecond, id,
	); err != nil {
		t.Fatal(err)
	}
	recoveredSameSecond, err := d.MarkHealthRecoveredByBackup(id, runStart.Add(500*time.Millisecond))
	if err != nil {
		t.Fatalf("MarkHealthRecoveredByBackup same-second: %v", err)
	}
	if recoveredSameSecond {
		t.Error("expected recovered=false when failed check occurred within the same second as runStartedAt")
	}
	got, err = d.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHealthCheckStatus != "failed" || got.LastHealthCheckError != "same-second check" {
		t.Errorf("got status=%q err=%q, want failed/'same-second check'", got.LastHealthCheckStatus, got.LastHealthCheckError)
	}

	// 4. Null last_health_check_at with failed status also recovers.
	if _, err := d.Exec(
		`UPDATE storage_destinations SET last_health_check_at = NULL, last_health_check_status = 'failed', last_health_check_error = 'stale' WHERE id = ?`, id,
	); err != nil {
		t.Fatal(err)
	}
	recoveredNull, err := d.MarkHealthRecoveredByBackup(id, time.Now().UTC())
	if err != nil {
		t.Fatalf("MarkHealthRecoveredByBackup with null timestamp: %v", err)
	}
	if !recoveredNull {
		t.Error("expected recovered=true when last_health_check_at is NULL")
	}

	// 5. Missing destination ID returns false, nil.
	recoveredMissing, err := d.MarkHealthRecoveredByBackup(999999, time.Now().UTC())
	if err != nil {
		t.Fatalf("MarkHealthRecoveredByBackup missing id: %v", err)
	}
	if recoveredMissing {
		t.Error("expected recovered=false for missing destination id")
	}
}

func TestLocateDedupChunksContext(t *testing.T) {
	d := setupTestDB(t)
	destID, err := d.CreateStorageDestination(StorageDestination{Name: "batch-locate", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// Empty input returns nil without querying.
	empty, err := d.LocateDedupChunksContext(context.Background(), destID, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty LocateDedupChunksContext = (%v, %v), want (nil, nil)", empty, err)
	}

	// Create 2 packs and >500 chunks to exercise multi-batch IN clauses.
	for _, p := range []DedupPack{
		{ID: "pack-a", StorageID: destID, Path: "_vault/packs/aa/pack-a", SizeBytes: 1000, ChunkCount: 300},
		{ID: "pack-b", StorageID: destID, Path: "_vault/packs/bb/pack-b", SizeBytes: 1000, ChunkCount: 300},
	} {
		if err := d.UpsertDedupPack(p); err != nil {
			t.Fatal(err)
		}
	}

	const total = 550
	queryIDs := make([][]byte, 0, total+1)
	for i := 0; i < total; i++ {
		cid := []byte(fmt.Sprintf("chunk-%04d-padding-to-32-bytes!!", i))
		packID := "pack-a"
		if i%2 == 1 {
			packID = "pack-b"
		}
		if err := d.UpsertDedupChunk(DedupChunk{
			ChunkID: cid, StorageID: destID, PackID: packID,
			Offset: int64(i * 100), Length: 90,
		}); err != nil {
			t.Fatal(err)
		}
		queryIDs = append(queryIDs, cid)
	}
	// Include one missing chunk ID; it should be omitted without failing.
	queryIDs = append(queryIDs, []byte("missing-chunk-id-000000000000000"))

	locs, err := d.LocateDedupChunksContext(context.Background(), destID, queryIDs)
	if err != nil {
		t.Fatalf("LocateDedupChunksContext: %v", err)
	}
	if len(locs) != total {
		t.Fatalf("located %d chunks, want %d", len(locs), total)
	}

	// Cancelled context aborts immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.LocateDedupChunksContext(ctx, destID, queryIDs[:5]); err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

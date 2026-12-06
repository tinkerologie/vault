package db

import (
	"context"
	"testing"
	"time"
)

func TestUpsertMigrationArtifact_InvalidatesVerificationOnSourceChange(t *testing.T) {
	ctx := context.Background()
	d := openMigrationTestDB(t)

	sess, err := d.UpsertMigrationSession(ctx, MigrationSession{
		SourceIdentity: "appdata.backup:/tmp/change-test",
		Status:         "discovered",
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession: %v", err)
	}
	ms, err := d.UpsertMigrationSet(ctx, MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     "ab_20260401_030000",
		SetPath:     "/tmp/ab_20260401_030000",
		Available:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSet: %v", err)
	}

	verifiedAt := time.Date(2026, 4, 1, 4, 0, 0, 0, time.UTC)
	art, err := d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:           ms.ID,
		SessionID:       sess.ID,
		ArtifactName:    "plex.tar.gz",
		ArtifactType:    "container_archive",
		SizeBytes:       1024,
		SHA256Expected:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		IntegrityStatus: "verified",
		IntegrityError:  "",
		Available:       true,
		Supported:       true,
		VerifiedAt:      &verifiedAt,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact(initial): %v", err)
	}
	if art.IntegrityStatus != "verified" || art.VerifiedAt == nil {
		t.Fatalf("expected initial verified artifact, got %+v", art)
	}

	// Refresh with identical size & checksum must preserve verified status.
	unchanged, err := d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:          ms.ID,
		SessionID:      sess.ID,
		ArtifactName:   "plex.tar.gz",
		ArtifactType:   "container_archive",
		SizeBytes:      1024,
		SHA256Expected: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Available:      true,
		Supported:      true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact(unchanged): %v", err)
	}
	if unchanged.IntegrityStatus != "verified" || unchanged.VerifiedAt == nil {
		t.Fatalf("expected unchanged refresh to keep verified status, got %+v", unchanged)
	}

	// Refresh with modified size must reset integrity_status='unchecked', integrity_error='', verified_at=NULL.
	sizeChanged, err := d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:          ms.ID,
		SessionID:      sess.ID,
		ArtifactName:   "plex.tar.gz",
		ArtifactType:   "container_archive",
		SizeBytes:      2048,
		SHA256Expected: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Available:      true,
		Supported:      true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact(sizeChanged): %v", err)
	}
	if sizeChanged.IntegrityStatus != "unchecked" || sizeChanged.IntegrityError != "" || sizeChanged.VerifiedAt != nil {
		t.Fatalf("expected size change to invalidate verification, got status=%q err=%q verifiedAt=%v",
			sizeChanged.IntegrityStatus, sizeChanged.IntegrityError, sizeChanged.VerifiedAt)
	}

	// Re-verify, then change sha256_expected -> must also invalidate.
	_, err = d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:           ms.ID,
		SessionID:       sess.ID,
		ArtifactName:    "plex.tar.gz",
		ArtifactType:    "container_archive",
		SizeBytes:       2048,
		SHA256Expected:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		IntegrityStatus: "verified",
		Available:       true,
		Supported:       true,
		VerifiedAt:      &verifiedAt,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact(reverify): %v", err)
	}

	hashChanged, err := d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:          ms.ID,
		SessionID:      sess.ID,
		ArtifactName:   "plex.tar.gz",
		ArtifactType:   "container_archive",
		SizeBytes:      2048,
		SHA256Expected: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Available:      true,
		Supported:      true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact(hashChanged): %v", err)
	}
	if hashChanged.IntegrityStatus != "unchecked" || hashChanged.VerifiedAt != nil {
		t.Fatalf("expected sha256 change to invalidate verification, got status=%q verifiedAt=%v",
			hashChanged.IntegrityStatus, hashChanged.VerifiedAt)
	}
}

func TestUpsertMigrationSession_PreservesCompletedStatus(t *testing.T) {
	ctx := context.Background()
	d := openMigrationTestDB(t)

	now := time.Date(2026, 4, 15, 10, 30, 0, 0, time.UTC)
	sess, err := d.UpsertMigrationSession(ctx, MigrationSession{
		SourceIdentity:     "appdata.backup:/tmp/completed-test",
		Status:             "completed",
		CutoverConfirmedAt: &now,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession(completed): %v", err)
	}
	if sess.Status != "completed" || sess.CutoverConfirmedAt == nil {
		t.Fatalf("expected completed session, got %+v", sess)
	}

	// Rediscovery upserts with status="discovered" and nil cutover_confirmed_at:
	// completed state and timestamp MUST be preserved.
	refreshed, err := d.UpsertMigrationSession(ctx, MigrationSession{
		SourceIdentity: "appdata.backup:/tmp/completed-test",
		Status:         "discovered",
		NeedsAttention: false,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession(refresh): %v", err)
	}
	if refreshed.Status != "completed" {
		t.Fatalf("expected completed status preserved on upsert, got %q", refreshed.Status)
	}
	if refreshed.CutoverConfirmedAt == nil {
		t.Fatal("expected cutover_confirmed_at preserved on upsert")
	}
}

func TestImportLegacySetAtomic_NoDuplicatesAndUniqueIndex(t *testing.T) {
	ctx := context.Background()
	d := openMigrationTestDB(t)

	destID, err := d.CreateStorageDestination(StorageDestination{
		Name:            "legacy-src",
		Type:            "local",
		Config:          `{"path":"/tmp/legacy-atomic"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	jobID, err := d.CreateJob(Job{
		Name:          "Legacy Job",
		StorageDestID: destID,
		JobKind:       JobKindLegacyHistory,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	sess, err := d.UpsertMigrationSession(ctx, MigrationSession{
		SourceIdentity: "appdata.backup:/tmp/atomic-test",
		Status:         "discovered",
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession: %v", err)
	}
	ms, err := d.UpsertMigrationSet(ctx, MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     "ab_20260401_030000",
		SetPath:     "/tmp/legacy-atomic/ab_20260401_030000",
		Available:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSet: %v", err)
	}

	ts := time.Date(2026, 4, 1, 3, 0, 0, 0, time.UTC)
	runID1, rpID1, reused1, err := d.ImportLegacySetAtomic(ctx, ms.ID, JobRun{
		JobID:      jobID,
		Status:     JobRunStatusImported,
		BackupType: "full",
		SizeBytes:  512,
	}, RestorePoint{
		JobID:           jobID,
		StoragePath:     ms.SetName,
		Metadata:        `{"v":1}`,
		SizeBytes:       512,
		LegacySource:    "appdata.backup",
		LegacySetID:     ms.ID,
		LegacyAvailable: true,
	}, ts)
	if err != nil {
		t.Fatalf("ImportLegacySetAtomic(1): %v", err)
	}
	if reused1 || runID1 == 0 || rpID1 == 0 {
		t.Fatalf("expected fresh import, got runID=%d rpID=%d reused=%v", runID1, rpID1, reused1)
	}

	// Verify migration_sets.imported_restore_point_id was linked atomically.
	gotSet, err := d.GetMigrationSet(ctx, ms.ID)
	if err != nil {
		t.Fatalf("GetMigrationSet: %v", err)
	}
	if gotSet.ImportedRestorePointID != rpID1 {
		t.Fatalf("expected imported_restore_point_id=%d, got %d", rpID1, gotSet.ImportedRestorePointID)
	}

	// Simulate an interrupted state where imported_restore_point_id was cleared to 0:
	// calling ImportLegacySetAtomic again MUST reuse the existing restore point and re-link it.
	if err := d.UpdateMigrationSetImportedRestorePoint(ctx, ms.ID, 0); err != nil {
		t.Fatalf("clear imported_restore_point_id: %v", err)
	}
	runID2, rpID2, reused2, err := d.ImportLegacySetAtomic(ctx, ms.ID, JobRun{
		JobID: jobID,
	}, RestorePoint{
		JobID:           jobID,
		StoragePath:     ms.SetName,
		Metadata:        `{"v":2}`,
		SizeBytes:       1024,
		LegacySource:    "appdata.backup",
		LegacySetID:     ms.ID,
		LegacyAvailable: true,
	}, ts)
	if err != nil {
		t.Fatalf("ImportLegacySetAtomic(2): %v", err)
	}
	if !reused2 || rpID2 != rpID1 || runID2 != runID1 {
		t.Fatalf("expected atomic reuse of rpID=%d runID=%d, got rpID=%d runID=%d reused=%v",
			rpID1, runID1, rpID2, runID2, reused2)
	}

	// Direct duplicate insert for the same legacy_set_id > 0 must be blocked by the unique partial index.
	if _, _, dupErr := d.CreateLegacyRestorePoint(ctx, JobRun{JobID: jobID}, RestorePoint{
		JobID:        jobID,
		StoragePath:  ms.SetName,
		LegacySource: "appdata.backup",
		LegacySetID:  ms.ID,
	}, ts); dupErr == nil {
		t.Fatal("expected unique partial index to reject duplicate legacy_set_id restore point")
	}

	rps, err := d.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("ListRestorePoints: %v", err)
	}
	if len(rps) != 1 {
		t.Fatalf("expected exactly 1 restore point, got %d", len(rps))
	}
	if rps[0].Metadata != `{"v":2}` || rps[0].SizeBytes != 1024 {
		t.Fatalf("expected reused restore point metadata updated, got %+v", rps[0])
	}
}

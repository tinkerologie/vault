package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openMigrationTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestMigrationRepoCRUDAndDefaults(t *testing.T) {
	ctx := context.Background()
	d := openMigrationTestDB(t)

	// 1. Existing models preserve defaults.
	destID, err := d.CreateStorageDestination(StorageDestination{
		Name:            "legacy-ro",
		Type:            "local",
		Config:          `{"path":"/tmp/legacy"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	dest, err := d.GetStorageDestination(destID)
	if err != nil {
		t.Fatalf("GetStorageDestination: %v", err)
	}
	if !dest.ReadOnly || dest.MigrationSource != "appdata.backup" {
		t.Fatalf("unexpected dest migration fields: %+v", dest)
	}

	jobID, err := d.CreateJob(Job{
		Name:          "ordinary-job",
		StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.JobKind != JobKindStandard || job.MigrationSessionID != 0 || job.ScheduleLocked {
		t.Fatalf("unexpected default job migration fields: %+v", job)
	}

	runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	rpID, err := d.CreateRestorePoint(RestorePoint{
		JobRunID:    runID,
		JobID:       jobID,
		BackupType:  "full",
		StoragePath: "ordinary/1",
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}
	if !rp.LegacyAvailable || rp.LegacySource != "" || rp.LegacySetID != 0 {
		t.Fatalf("unexpected default rp migration fields: %+v", rp)
	}

	// 2. Sessions upsert & update.
	sess, err := d.UpsertMigrationSession(ctx, MigrationSession{
		SourceIdentity: "sha256:abc123",
		ConfigPath:     "/boot/config/plugins/appdata.backup/config.json",
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession: %v", err)
	}
	if sess.ID == 0 || sess.SourceKind != "appdata.backup" || sess.Status != "discovered" {
		t.Fatalf("unexpected session: %+v", sess)
	}

	// Idempotent upsert preserves ID.
	sess2, err := d.UpsertMigrationSession(ctx, MigrationSession{
		SourceIdentity: "sha256:abc123",
		ConfigPath:     "/boot/config/plugins/appdata.backup/config.json",
		Status:         "inventory_ready",
		NeedsAttention: true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession 2: %v", err)
	}
	if sess2.ID != sess.ID || !sess2.NeedsAttention || sess2.Status != "inventory_ready" {
		t.Fatalf("expected same session updated, got %+v", sess2)
	}

	gotSess, err := d.GetMigrationSession(ctx, sess.ID)
	if err != nil || gotSess.ID != sess.ID {
		t.Fatalf("GetMigrationSession: %v", err)
	}
	if _, err := d.GetMigrationSession(ctx, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	sess2.Status = "refreshed"
	if err := d.UpdateMigrationSession(ctx, sess2); err != nil {
		t.Fatalf("UpdateMigrationSession: %v", err)
	}
	sessions, err := d.ListMigrationSessions(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].Status != "refreshed" {
		t.Fatalf("ListMigrationSessions: %v %+v", err, sessions)
	}

	// 3. Schedules.
	sched, err := d.UpsertMigrationSchedule(ctx, MigrationSchedule{
		SessionID:             sess.ID,
		ScheduleKey:           "main",
		SourceRoot:            "/mnt/user/appdatabackups",
		Label:                 "Main schedule",
		ProposedLegacyJobName: "AppData Backup (Legacy)",
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSchedule: %v", err)
	}
	scheds, err := d.ListMigrationSchedules(ctx, sess.ID)
	if err != nil || len(scheds) != 1 || scheds[0].ID != sched.ID {
		t.Fatalf("ListMigrationSchedules: %v %+v", err, scheds)
	}

	// 4. Sets & availability marking.
	ts := time.Date(2026, 12, 6, 15, 30, 52, 0, time.UTC)
	set1, err := d.UpsertMigrationSet(ctx, MigrationSet{
		SessionID:         sess.ID,
		ScheduleKey:       "main",
		SetName:           "ab_20261206_153052",
		SetPath:           "/mnt/user/appdatabackups/ab_20261206_153052",
		OriginalTimestamp: &ts,
		SetState:          "ok",
		Available:         true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSet 1: %v", err)
	}
	set2, err := d.UpsertMigrationSet(ctx, MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     "ab_20261205_010000-failed",
		SetPath:     "/mnt/user/appdatabackups/ab_20261205_010000-failed",
		SetState:    "failed",
		Available:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSet 2: %v", err)
	}
	if err := d.MarkMigrationSetsUnavailable(ctx, sess.ID, "main", []int64{set1.ID}); err != nil {
		t.Fatalf("MarkMigrationSetsUnavailable: %v", err)
	}
	gotSet2, err := d.GetMigrationSet(ctx, set2.ID)
	if err != nil || gotSet2.Available {
		t.Fatalf("expected set2 unavailable: %v %+v", err, gotSet2)
	}
	if err := d.MarkMigrationSetsUnavailable(ctx, sess.ID, "main", nil); err != nil {
		t.Fatalf("MarkMigrationSetsUnavailable empty: %v", err)
	}
	sets, err := d.ListMigrationSets(ctx, sess.ID)
	if err != nil || len(sets) != 2 || sets[0].Available || sets[1].Available {
		t.Fatalf("ListMigrationSets: %v %+v", err, sets)
	}

	// 5. Artifacts & availability marking.
	art1, err := d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:         set1.ID,
		SessionID:     sess.ID,
		ArtifactName:  "mosquitto.tar.gz",
		ArtifactType:  "container_archive",
		ContainerName: "mosquitto",
		Compression:   "gzip",
		SizeBytes:     1234,
		Available:     true,
		Supported:     true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact 1: %v", err)
	}
	art2, err := d.UpsertMigrationArtifact(ctx, MigrationArtifact{
		SetID:        set1.ID,
		SessionID:    sess.ID,
		ArtifactName: "vm_meta.tgz",
		ArtifactType: "vm_metadata",
		Available:    true,
		Supported:    true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationArtifact 2: %v", err)
	}
	if err := d.MarkMigrationArtifactsUnavailable(ctx, set1.ID, []int64{art1.ID}); err != nil {
		t.Fatalf("MarkMigrationArtifactsUnavailable: %v", err)
	}
	gotArt2, err := d.GetMigrationArtifact(ctx, art2.ID)
	if err != nil || gotArt2.Available {
		t.Fatalf("expected art2 unavailable: %v %+v", err, gotArt2)
	}
	if err := d.MarkMigrationArtifactsUnavailable(ctx, set1.ID, nil); err != nil {
		t.Fatalf("MarkMigrationArtifactsUnavailable empty: %v", err)
	}
	artsBySess, err := d.ListMigrationArtifactsBySession(ctx, sess.ID)
	if err != nil || len(artsBySess) != 2 {
		t.Fatalf("ListMigrationArtifactsBySession: %v %d", err, len(artsBySess))
	}
	artsBySet, err := d.ListMigrationArtifactsBySet(ctx, set1.ID)
	if err != nil || len(artsBySet) != 2 {
		t.Fatalf("ListMigrationArtifactsBySet: %v %d", err, len(artsBySet))
	}

	// 6. Reviews, validations, in-place approvals.
	rev, err := d.UpsertMigrationReview(ctx, MigrationReview{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		ReviewKey:   "hook:preRunScript",
		Category:    "hook_script",
		Title:       "Custom pre-run hook script",
		Description: "AppData Backup had a pre-run hook script configured.",
	})
	if err != nil {
		t.Fatalf("UpsertMigrationReview: %v", err)
	}
	now := time.Now().UTC()
	if err := d.UpdateMigrationReviewResolution(ctx, rev.ID, "acknowledged", &now); err != nil {
		t.Fatalf("UpdateMigrationReviewResolution: %v", err)
	}
	revs, err := d.ListMigrationReviews(ctx, sess.ID)
	if err != nil || len(revs) != 1 || revs[0].Resolution != "acknowledged" {
		t.Fatalf("ListMigrationReviews: %v %+v", err, revs)
	}

	val, err := d.CreateMigrationValidation(ctx, MigrationValidation{
		SessionID:       sess.ID,
		ScheduleKey:     "main",
		ProductionJobID: jobID,
	})
	if err != nil {
		t.Fatalf("CreateMigrationValidation: %v", err)
	}
	val.Status = "passed"
	val.AppHealthConfirmedAt = &now
	if err := d.UpdateMigrationValidation(ctx, val); err != nil {
		t.Fatalf("UpdateMigrationValidation: %v", err)
	}
	vals, err := d.ListMigrationValidations(ctx, sess.ID)
	if err != nil || len(vals) != 1 || vals[0].Status != "passed" {
		t.Fatalf("ListMigrationValidations: %v %+v", err, vals)
	}

	appr, err := d.CreateMigrationInPlaceApproval(ctx, MigrationInPlaceApproval{
		SessionID:  sess.ID,
		ArtifactID: art1.ID,
		PlanHash:   "deadbeef",
		ApprovedBy: "local-operator",
		ApprovedAt: &now,
	})
	if err != nil {
		t.Fatalf("CreateMigrationInPlaceApproval: %v", err)
	}
	if err := d.ConsumeMigrationInPlaceApproval(ctx, appr.ID, now); err != nil {
		t.Fatalf("ConsumeMigrationInPlaceApproval: %v", err)
	}
	if err := d.ConsumeMigrationInPlaceApproval(ctx, appr.ID, now); err != ErrNotFound {
		t.Fatalf("expected second ConsumeMigrationInPlaceApproval to return ErrNotFound, got %v", err)
	}
	apprs, err := d.ListMigrationInPlaceApprovals(ctx, sess.ID)
	if err != nil || len(apprs) != 1 || apprs[0].ConsumedAt == nil {
		t.Fatalf("ListMigrationInPlaceApprovals: %v %+v", err, apprs)
	}
}

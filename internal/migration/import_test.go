package migration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func buildImportTestFixture(t *testing.T) (configPath, mainRoot, extraRoot string) {
	t.Helper()
	root := t.TempDir()
	mainRoot = filepath.Join(root, "main-backups")
	extraRoot = filepath.Join(root, "extra-backups")

	// Set 1 (main): healthy OK set with container archive, template, and flash backup.
	set1 := filepath.Join(mainRoot, "ab_20260115_030000")
	if err := os.MkdirAll(set1, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(set1, "plex.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/plex/config.xml": "<plex/>",
	})
	if err := os.WriteFile(filepath.Join(set1, "my-plex.xml"), []byte("<Container/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeZipFixture(t, filepath.Join(set1, "tower-flash-backup-20260115.zip"), map[string]string{
		"config/ident.cfg": "NAME=Tower\n",
	})
	if err := os.WriteFile(filepath.Join(set1, "backup.log"), []byte("Backup finished\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set 2 (main): failed set with one valid container archive and one unknown/unsupported file.
	set2 := filepath.Join(mainRoot, "ab_20260116_030000-failed")
	if err := os.MkdirAll(set2, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(set2, "sonarr.tar.zst"), "zstd", map[string]string{
		"/mnt/user/appdata/sonarr/config.xml": "<sonarr/>",
	})
	if err := os.WriteFile(filepath.Join(set2, "mystery.bin"), []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set 3 (extra schedule): flash-only set.
	set3 := filepath.Join(extraRoot, "ab_20260117_040000")
	if err := os.MkdirAll(set3, 0o755); err != nil {
		t.Fatal(err)
	}
	writeZipFixture(t, filepath.Join(set3, "tower-flash-backup-20260117.zip"), map[string]string{
		"config/go": "#!/bin/bash\n",
	})
	if err := os.WriteFile(filepath.Join(set3, ".flash-only"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(set3, "backup.log"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := map[string]any{
		"settingsVersion":  3,
		"destination":      mainRoot,
		"compression":      "yes",
		"extraSchedule":    "yes",
		"extraDestination": extraRoot,
		"extraCompression": "yes",
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	configPath = filepath.Join(root, "config.json")
	if err := os.WriteFile(configPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return configPath, mainRoot, extraRoot
}

func TestImportSets_MultiScheduleAndMetadata(t *testing.T) {
	database := openTestDB(t)
	cfgPath, mainRoot, extraRoot := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(sess.Sets) != 3 {
		t.Fatalf("expected 3 discovered sets, got %d", len(sess.Sets))
	}

	setIDs := make([]int64, 0, len(sess.Sets))
	for _, s := range sess.Sets {
		setIDs = append(setIDs, s.ID)
	}

	res, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: setIDs})
	if err != nil {
		t.Fatalf("ImportSets: %v", err)
	}

	if res.ImportedSets != 3 || res.ReusedSets != 0 {
		t.Fatalf("expected 3 imported / 0 reused sets, got %d / %d", res.ImportedSets, res.ReusedSets)
	}
	if res.CreatedJobs != 2 || res.CreatedDestinations != 2 {
		t.Fatalf("expected 2 created jobs & 2 created destinations, got %d / %d", res.CreatedJobs, res.CreatedDestinations)
	}
	if res.Session.Summary.ImportedSetCount != 3 {
		t.Fatalf("expected session summary imported_set_count=3, got %d", res.Session.Summary.ImportedSetCount)
	}

	// Verify durable Legacy History Jobs and read-only Storage Destinations per schedule.
	schedByKey := make(map[string]ScheduleView)
	for _, sc := range res.Session.Schedules {
		schedByKey[sc.ScheduleKey] = sc
		if sc.LegacyJobID == 0 {
			t.Fatalf("schedule %q missing legacy_job_id", sc.ScheduleKey)
		}
		job, err := database.GetJob(sc.LegacyJobID)
		if err != nil {
			t.Fatalf("GetJob(%d): %v", sc.LegacyJobID, err)
		}
		if !job.IsLegacyHistory() || job.MigrationSessionID != sess.ID {
			t.Fatalf("expected legacy_history job for session %d, got kind=%q session=%d", sess.ID, job.JobKind, job.MigrationSessionID)
		}
		if job.Enabled || job.Schedule != "" || job.VerifySchedule != "" || job.FullBackupSchedule != "" {
			t.Fatalf("legacy job must be disabled and unscheduled, got enabled=%v schedule=%q", job.Enabled, job.Schedule)
		}
		// Must NOT create native container JobItems.
		items, err := database.GetJobItems(job.ID)
		if err != nil {
			t.Fatalf("GetJobItems: %v", err)
		}
		if len(items) != 0 {
			t.Fatalf("expected 0 native job_items on legacy job, got %d", len(items))
		}
		dest, err := database.GetStorageDestination(job.StorageDestID)
		if err != nil {
			t.Fatalf("GetStorageDestination: %v", err)
		}
		if !dest.ReadOnly || dest.MigrationSource != SourceKindAppdataBackup || !dest.IsReadOnlyLegacy() {
			t.Fatalf("expected read-only appdata.backup destination, got %+v", dest)
		}
		var cfg map[string]string
		if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
			t.Fatalf("unmarshal dest config: %v", err)
		}
		expectedRoot := mainRoot
		if sc.ScheduleKey == "extra" {
			expectedRoot = extraRoot
		}
		if cfg["path"] != expectedRoot {
			t.Fatalf("schedule %q dest path = %q, want %q", sc.ScheduleKey, cfg["path"], expectedRoot)
		}
	}

	// Verify each imported RestorePoint has explicit legacy metadata, timestamp, and imported JobRun.
	for _, info := range res.ImportedRestorePoints {
		rp, err := database.GetRestorePoint(info.RestorePointID)
		if err != nil {
			t.Fatalf("GetRestorePoint(%d): %v", info.RestorePointID, err)
		}
		if !rp.IsLegacy() || rp.LegacySource != SourceKindAppdataBackup || rp.LegacySetID != info.SetID || !rp.LegacyAvailable {
			t.Fatalf("unexpected legacy RP fields: %+v", rp)
		}
		if rp.StoragePath != info.SetName {
			t.Fatalf("expected storage_path=%q, got %q", info.SetName, rp.StoragePath)
		}
		var meta LegacyRestorePointMetadata
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
			t.Fatalf("unmarshal RP metadata: %v", err)
		}
		if meta.Source != SourceKindAppdataBackup || !meta.LegacyHistory || !meta.Imported || meta.SetName != info.SetName {
			t.Fatalf("unexpected legacy RP metadata: %+v", meta)
		}
		if len(meta.Artifacts) == 0 {
			t.Fatalf("expected typed artifacts in RP metadata for %s", info.SetName)
		}
		// Failed set must import valid artifact independently and retain warnings for unknown artifact & failed state.
		if info.SetName == "ab_20260116_030000-failed" {
			if info.ValidArtifacts < 1 || info.WarningArtifacts < 1 || len(info.Warnings) == 0 {
				t.Fatalf("expected valid + warning artifacts on failed set, got %+v", info)
			}
			if meta.SetState != SetStateFailed {
				t.Fatalf("expected set_state=failed in metadata, got %q", meta.SetState)
			}
		}
		if info.SetName == "ab_20260117_040000" && !meta.FlashOnly {
			t.Fatalf("expected flash_only=true for flash-only set")
		}
		// Check backing JobRun status is 'imported'.
		runs, err := database.GetJobRuns(rp.JobID, 20)
		if err != nil {
			t.Fatalf("GetJobRuns: %v", err)
		}
		foundRun := false
		for _, run := range runs {
			if run.ID == rp.JobRunID {
				foundRun = true
				if run.Status != db.JobRunStatusImported {
					t.Fatalf("expected run status=imported, got %q", run.Status)
				}
			}
		}
		if !foundRun {
			t.Fatalf("backing job_run %d not found", rp.JobRunID)
		}
	}
}

func TestImportSets_IdempotentRepeatedAndResumed(t *testing.T) {
	database := openTestDB(t)
	cfgPath, _, _ := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	var mainSets []SetView
	for _, s := range sess.Sets {
		if s.ScheduleKey == "main" {
			mainSets = append(mainSets, s)
		}
	}
	if len(mainSets) < 2 {
		t.Fatalf("expected >= 2 main sets, got %d", len(mainSets))
	}

	// First import: only set 0 (with duplicate ID in request).
	first, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs: []int64{mainSets[0].ID, mainSets[0].ID},
	})
	if err != nil {
		t.Fatalf("first ImportSets: %v", err)
	}
	if first.ImportedSets != 1 || first.CreatedJobs != 1 || first.CreatedDestinations != 1 {
		t.Fatalf("unexpected first import counts: %+v", first)
	}
	firstRPID := first.ImportedRestorePoints[0].RestorePointID
	firstJobID := first.ImportedRestorePoints[0].LegacyJobID

	// Second import (resume): set 0 + set 1 -> set 0 reused, set 1 created, job & dest reused.
	second, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs: []int64{mainSets[0].ID, mainSets[1].ID},
	})
	if err != nil {
		t.Fatalf("second ImportSets: %v", err)
	}
	if second.ImportedSets != 1 || second.ReusedSets != 1 || second.CreatedJobs != 0 || second.ReusedJobs != 1 || second.CreatedDestinations != 0 || second.ReusedDestinations != 1 {
		t.Fatalf("unexpected resumed import counts: %+v", second)
	}

	// Verify no duplicate jobs, destinations, runs, or restore points.
	jobs, _ := database.ListJobs()
	if len(jobs) != 1 || jobs[0].ID != firstJobID {
		t.Fatalf("expected 1 job (%d), got %d", firstJobID, len(jobs))
	}
	dests, _ := database.ListStorageDestinations()
	if len(dests) != 1 {
		t.Fatalf("expected 1 destination, got %d", len(dests))
	}
	rps, _ := database.ListRestorePoints(firstJobID)
	if len(rps) != 2 {
		t.Fatalf("expected 2 restore points, got %d", len(rps))
	}
	runs, _ := database.GetJobRuns(firstJobID, 20)
	if len(runs) != 2 {
		t.Fatalf("expected 2 job runs, got %d", len(runs))
	}
	if second.ImportedRestorePoints[0].RestorePointID != firstRPID || !second.ImportedRestorePoints[0].Reused {
		t.Fatalf("expected first RP %d to be reused, got %+v", firstRPID, second.ImportedRestorePoints[0])
	}
}

func TestImportSets_NameConflictsRequireConfirmationOrOverride(t *testing.T) {
	database := openTestDB(t)
	cfgPath, _, _ := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Pre-create an existing Vault Destination and Job with the exact proposed names.
	existingDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "AppData Backup (Imported) Source",
		Type:   "local",
		Config: `{"path":"/mnt/user/existing"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	existingJobID, err := database.CreateJob(db.Job{
		Name:            "AppData Backup (Imported)",
		Description:     "User production job",
		Enabled:         true,
		Schedule:        "0 2 * * *",
		BackupTypeChain: "full",
		StorageDestID:   existingDestID,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	var mainSetID int64
	for _, s := range sess.Sets {
		if s.ScheduleKey == "main" {
			mainSetID = s.ID
			break
		}
	}

	// 1. Without confirmation or overrides -> ErrImportConflict, zero mutations!
	conflictRes, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs: []int64{mainSetID},
	})
	if !errors.Is(err, ErrImportConflict) {
		t.Fatalf("expected ErrImportConflict, got %v", err)
	}
	if len(conflictRes.Conflicts) != 2 {
		t.Fatalf("expected 2 conflicts (job + storage_destination), got %+v", conflictRes.Conflicts)
	}

	// Verify existing Job and Destination were NOT modified and no new rows created.
	existingJob, _ := database.GetJob(existingJobID)
	if existingJob.Name != "AppData Backup (Imported)" || !existingJob.Enabled || existingJob.IsLegacyHistory() {
		t.Fatalf("existing job was modified: %+v", existingJob)
	}
	existingDest, _ := database.GetStorageDestination(existingDestID)
	if existingDest.Name != "AppData Backup (Imported) Source" || existingDest.ReadOnly {
		t.Fatalf("existing destination was modified: %+v", existingDest)
	}
	if jobs, _ := database.ListJobs(); len(jobs) != 1 {
		t.Fatalf("expected no new jobs created on conflict, got %d", len(jobs))
	}

	// 2. Confirm conflicts -> creates disambiguated names without touching existing resources.
	confirmedRes, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs:           []int64{mainSetID},
		ConfirmConflicts: true,
	})
	if err != nil {
		t.Fatalf("ImportSets with confirm_conflicts: %v", err)
	}
	if confirmedRes.CreatedJobs != 1 || confirmedRes.CreatedDestinations != 1 || confirmedRes.ImportedSets != 1 {
		t.Fatalf("unexpected confirmed import result: %+v", confirmedRes)
	}
	newJobID := confirmedRes.ImportedRestorePoints[0].LegacyJobID
	if newJobID == existingJobID {
		t.Fatalf("legacy job must not reuse existing non-session job %d", existingJobID)
	}
	newJob, _ := database.GetJob(newJobID)
	if newJob.Name == existingJob.Name || !newJob.IsLegacyHistory() {
		t.Fatalf("expected disambiguated legacy job, got %+v", newJob)
	}
}

func TestImportSets_ScheduleOverrides(t *testing.T) {
	database := openTestDB(t)
	cfgPath, _, _ := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	var mainSetID int64
	for _, s := range sess.Sets {
		if s.ScheduleKey == "main" {
			mainSetID = s.ID
			break
		}
	}

	res, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs: []int64{mainSetID},
		ScheduleOverrides: map[string]ImportScheduleOverride{
			"main": {
				LegacyJobName: "Custom Legacy History",
				StorageName:   "Custom Legacy Source",
			},
		},
	})
	if err != nil {
		t.Fatalf("ImportSets with overrides: %v", err)
	}
	job, err := database.GetJob(res.ImportedRestorePoints[0].LegacyJobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Name != "Custom Legacy History" {
		t.Fatalf("expected custom job name, got %q", job.Name)
	}
	dest, err := database.GetStorageDestination(job.StorageDestID)
	if err != nil {
		t.Fatalf("GetStorageDestination: %v", err)
	}
	if dest.Name != "Custom Legacy Source" {
		t.Fatalf("expected custom storage name, got %q", dest.Name)
	}
}

func TestImportSets_SourceLossAndReconnectionPreservesEvidence(t *testing.T) {
	database := openTestDB(t)
	cfgPath, mainRoot, _ := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	var targetSet SetView
	for _, s := range sess.Sets {
		if s.SetName == "ab_20260115_030000" {
			targetSet = s
			break
		}
	}

	// Simulate prior integrity verification evidence on an artifact.
	verifiedAt := time.Now().UTC().Truncate(time.Second)
	for _, a := range targetSet.Artifacts {
		if a.ArtifactName == "plex.tar.gz" {
			_, err := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
				SetID:           targetSet.ID,
				SessionID:       sess.ID,
				ArtifactName:    a.ArtifactName,
				ArtifactType:    a.ArtifactType,
				ContainerName:   a.ContainerName,
				Compression:     a.Compression,
				SizeBytes:       a.SizeBytes,
				IntegrityStatus: "verified",
				Available:       true,
				Supported:       true,
				VerifiedAt:      &verifiedAt,
			})
			if err != nil {
				t.Fatalf("UpsertMigrationArtifact: %v", err)
			}
		}
	}

	// Import the set.
	imp, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{targetSet.ID}})
	if err != nil {
		t.Fatalf("ImportSets: %v", err)
	}
	rpID := imp.ImportedRestorePoints[0].RestorePointID

	// Simulate source loss by moving mainRoot aside and refreshing.
	parked := mainRoot + ".offline"
	if err := os.Rename(mainRoot, parked); err != nil {
		t.Fatalf("rename offline: %v", err)
	}

	lostView, err := svc.RefreshSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RefreshSession (source loss): %v", err)
	}

	// Verify set is marked unavailable, RestorePoint is marked legacy_available=false,
	// and neither records nor prior integrity evidence were deleted.
	rpLost, err := database.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint after source loss: %v", err)
	}
	if rpLost.LegacyAvailable {
		t.Fatalf("expected restore_points.legacy_available=false during source loss")
	}

	var foundLostSet *SetView
	for i := range lostView.Sets {
		if lostView.Sets[i].ID == targetSet.ID {
			foundLostSet = &lostView.Sets[i]
			break
		}
	}
	if foundLostSet == nil || foundLostSet.Available {
		t.Fatalf("expected set %d to remain persisted with available=false, got %+v", targetSet.ID, foundLostSet)
	}
	for _, a := range foundLostSet.Artifacts {
		if a.ArtifactName == "plex.tar.gz" {
			if a.IntegrityStatus != "verified" || a.VerifiedAt == nil {
				t.Fatalf("prior integrity evidence was lost during source outage: %+v", a)
			}
		}
	}

	// Trying to import an un-imported unavailable set skips it with a warning.
	var unimportedLostID int64
	for _, s := range lostView.Sets {
		if s.ScheduleKey == "main" && s.ImportedRestorePointID == 0 {
			unimportedLostID = s.ID
			break
		}
	}
	skipRes, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{unimportedLostID}})
	if err != nil {
		t.Fatalf("ImportSets on unavailable set: %v", err)
	}
	if skipRes.SkippedUnavailable != 1 || len(skipRes.Warnings) == 0 {
		t.Fatalf("expected 1 skipped unavailable set with warning, got %+v", skipRes)
	}

	// Reconnect source and refresh -> availability restored!
	if err := os.Rename(parked, mainRoot); err != nil {
		t.Fatalf("rename online: %v", err)
	}
	reconnected, err := svc.RefreshSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RefreshSession (reconnected): %v", err)
	}
	rpBack, err := database.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint after reconnection: %v", err)
	}
	if !rpBack.LegacyAvailable {
		t.Fatalf("expected restore_points.legacy_available=true after reconnection")
	}
	for _, s := range reconnected.Sets {
		if s.ID == targetSet.ID && !s.Available {
			t.Fatalf("expected set %d available=true after reconnection", targetSet.ID)
		}
	}
}

func TestImportSets_ValidationErrors(t *testing.T) {
	database := openTestDB(t)
	cfgPath, _, _ := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	if _, err := svc.ImportSets(ctx, sess.ID, ImportRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty set_ids, got %v", err)
	}
	if _, err := svc.ImportSets(ctx, 99999, ImportRequest{SetIDs: []int64{1}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown session, got %v", err)
	}
	if _, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{99999}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unknown set_id, got %v", err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ImportSets(cancelledCtx, sess.ID, ImportRequest{SetIDs: []int64{sess.Sets[0].ID}}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}
}

func TestImportSets_PartialWarningsAndEdgePaths(t *testing.T) {
	database := openTestDB(t)
	cfgPath, _, _ := buildImportTestFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Pick the first main set and enrich it with an incomplete state, a corrupt artifact,
	// and an unavailable artifact so valid artifacts import independently with warnings.
	var target SetView
	for _, s := range sess.Sets {
		if s.SetName == "ab_20260115_030000" {
			target = s
			break
		}
	}
	if _, err := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID:         sess.ID,
		ScheduleKey:       target.ScheduleKey,
		SetName:           target.SetName,
		SetPath:           target.SetPath,
		OriginalTimestamp: target.OriginalTimestamp,
		SetState:          SetStateIncomplete,
		SizeBytes:         target.SizeBytes,
		Available:         true,
		WarningsJSON:      `[{"code":"set_incomplete","severity":"warning","message":"existing incomplete warning"}]`,
	}); err != nil {
		t.Fatalf("UpsertMigrationSet: %v", err)
	}
	if _, err := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID:           target.ID,
		SessionID:       sess.ID,
		ArtifactName:    "corrupt.tar.gz",
		ArtifactType:    ArtifactTypeContainerArchive,
		ContainerName:   "corrupt",
		Compression:     "gzip",
		IntegrityStatus: "corrupt",
		IntegrityError:  "unexpected EOF",
		Available:       true,
		Supported:       true,
	}); err != nil {
		t.Fatalf("UpsertMigrationArtifact corrupt: %v", err)
	}
	if _, err := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
		SetID:           target.ID,
		SessionID:       sess.ID,
		ArtifactName:    "vanished.tar.gz",
		ArtifactType:    ArtifactTypeContainerArchive,
		ContainerName:   "vanished",
		Compression:     "gzip",
		IntegrityStatus: IntegrityStatusMissing,
		Available:       false,
		Supported:       true,
	}); err != nil {
		t.Fatalf("UpsertMigrationArtifact vanished: %v", err)
	}

	// Test intra-request collision when two schedules request the exact same override names.
	var extraSet SetView
	for _, s := range sess.Sets {
		if s.ScheduleKey == "extra" {
			extraSet = s
			break
		}
	}
	conflictRes, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs: []int64{target.ID, extraSet.ID},
		ScheduleOverrides: map[string]ImportScheduleOverride{
			"main":  {LegacyJobName: "Same Legacy Name", StorageName: "Same Source Name"},
			"extra": {LegacyJobName: "Same Legacy Name", StorageName: "Same Source Name"},
		},
	})
	if !errors.Is(err, ErrImportConflict) || len(conflictRes.Conflicts) != 2 {
		t.Fatalf("expected 2 intra-request conflicts, got err=%v conflicts=%+v", err, conflictRes.Conflicts)
	}

	// Confirm conflicts -> both import cleanly with disambiguated names; partial warnings preserved.
	res, err := svc.ImportSets(ctx, sess.ID, ImportRequest{
		SetIDs: []int64{target.ID, extraSet.ID},
		ScheduleOverrides: map[string]ImportScheduleOverride{
			"main":  {LegacyJobName: "Same Legacy Name", StorageName: "Same Source Name"},
			"extra": {LegacyJobName: "Same Legacy Name", StorageName: "Same Source Name"},
		},
		ConfirmConflicts: true,
	})
	if err != nil {
		t.Fatalf("ImportSets confirmed intra-request: %v", err)
	}
	if res.ImportedSets != 2 || res.CreatedJobs != 2 || res.CreatedDestinations != 2 {
		t.Fatalf("unexpected import counts: %+v", res)
	}

	var foundTarget *ImportedSetInfo
	for i := range res.ImportedRestorePoints {
		if res.ImportedRestorePoints[i].SetID == target.ID {
			foundTarget = &res.ImportedRestorePoints[i]
			break
		}
	}
	if foundTarget == nil || foundTarget.ValidArtifacts < 1 || foundTarget.WarningArtifacts < 2 {
		t.Fatalf("expected valid + >=2 warning artifacts on partial set, got %+v", foundTarget)
	}
}

func TestRemoveImportedHistory_ValidationAndErrors(t *testing.T) {
	database := openTestDB(t)
	svc := NewService(database)
	ctx := context.Background()

	if _, err := svc.RemoveImportedHistory(ctx, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("jobID=0: got %v, want ErrInvalidInput", err)
	}
	if _, err := svc.RemoveImportedHistory(ctx, -5); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("jobID=-5: got %v, want ErrInvalidInput", err)
	}
	if _, err := svc.RemoveImportedHistory(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing job: got %v, want ErrNotFound", err)
	}

	stdID, err := database.CreateJob(db.Job{
		Name:            "Standard Job",
		BackupTypeChain: "full",
		JobKind:         db.JobKindStandard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RemoveImportedHistory(ctx, stdID); !errors.Is(err, ErrConflict) {
		t.Fatalf("standard job: got %v, want ErrConflict", err)
	}

	// Closed DB propagates unexpected DB errors cleanly.
	_ = database.Close()
	if _, err := svc.RemoveImportedHistory(ctx, stdID); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		t.Fatalf("closed DB: expected wrapped DB error, got %v", err)
	}
}

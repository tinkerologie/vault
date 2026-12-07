package migration_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/migration"
)

func boolPtr(v bool) *bool { return &v }

func TestReconstructProductionJobs_SkipAndInvalidMode(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	}
	database, svc, sess, _ := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-plex", State: "running"}},
	})

	// Invalid mode must be rejected with ErrInvalidInput.
	_, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: "unknown_mode"},
		},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unknown mode, got %v", err)
	}

	// Skip mode must not create any Job or Destination.
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeSkip},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(skip): %v", err)
	}
	if len(res.Schedules) != 1 || res.Schedules[0].Mode != migration.ReconstructModeSkip {
		t.Fatalf("expected skip schedule result, got %+v", res.Schedules)
	}
	if res.Schedules[0].ProductionJobID != 0 {
		t.Fatalf("expected no job created on skip, got ProductionJobID=%d", res.Schedules[0].ProductionJobID)
	}
	jobs, err := database.ListJobsContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected 0 jobs after skip, got %d", len(jobs))
	}
	dests, err := database.ListStorageDestinations()
	if err != nil {
		t.Fatal(err)
	}
	if len(dests) != 0 {
		t.Fatalf("expected 0 destinations after skip, got %d", len(dests))
	}
}

func TestReconstructProductionJobs_CreateNew_IncludeMissingContainersToggle(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":       3,
		"backupFrequency":       "daily",
		"backupFrequencyHour":   4,
		"backupFrequencyMinute": 0,
		"containerOrder":        []string{"plex", "stale-app"},
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-plex", State: "running"}},
	})

	// Explicit include_missing_containers=false excludes stale-app from created JobItems.
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:              "main",
				Mode:                     migration.ReconstructModeCreateNew,
				ProductionJobName:        "AppData Fresh",
				DestinationName:          "Vault Dest Fresh",
				DestinationPath:          filepath.Join(root, "vault-fresh"),
				IncludeMissingContainers: boolPtr(false),
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(create_new, exclude missing): %v", err)
	}
	if len(res.Schedules) != 1 || res.Schedules[0].Mode != migration.ReconstructModeCreateNew {
		t.Fatalf("unexpected schedule result: %+v", res.Schedules)
	}
	jobID := res.Schedules[0].ProductionJobID
	job, err := database.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Enabled || job.ScheduleLocked {
		t.Fatalf("expected newly created job disabled and unlocked, got Enabled=%v ScheduleLocked=%v", job.Enabled, job.ScheduleLocked)
	}
	items, err := database.GetJobItemsContext(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ItemName != "plex" {
		t.Fatalf("expected only live container plex when include_missing_containers=false, got %+v", items)
	}
	if len(res.Schedules[0].StaleItems) != 0 {
		t.Fatalf("expected no stale items when excluded, got %+v", res.Schedules[0].StaleItems)
	}

	// Re-running with include_missing_containers=true includes stale-app with MissingSince stamped.
	res2, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:              "main",
				Mode:                     migration.ReconstructModeCreateNew,
				ProductionJobName:        "AppData Fresh",
				DestinationName:          "Vault Dest Fresh",
				DestinationPath:          filepath.Join(root, "vault-fresh"),
				IncludeMissingContainers: boolPtr(true),
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(create_new, include missing): %v", err)
	}
	items2, err := database.GetJobItemsContext(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items2) != 2 {
		t.Fatalf("expected 2 items when include_missing_containers=true, got %+v", items2)
	}
	var foundStale bool
	for _, it := range items2 {
		if it.ItemName == "stale-app" {
			foundStale = true
			if it.MissingSince == nil || *it.MissingSince == "" {
				t.Fatalf("expected MissingSince stamped on stale-app, got %+v", it)
			}
		}
	}
	if !foundStale || len(res2.Schedules[0].StaleItems) != 1 {
		t.Fatalf("expected stale-app marked stale, items=%+v stale=%+v", items2, res2.Schedules[0].StaleItems)
	}
}

func TestReconstructProductionJobs_AppendExisting_DeduplicatesAndPreservesTargetJob(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":       3,
		"backupFrequency":       "weekly",
		"backupFrequencyHour":   2,
		"backupFrequencyMinute": 0,
		"compression":           "no",
		"containerOrder":        []string{"plex", "sonarr", "radarr", "stale-app"},
		"preRunScript":          "/boot/scripts/pre.sh",
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "plex", ID: "cid-plex", Image: "plex", State: "running"},
			{Name: "sonarr", ID: "cid-sonarr", Image: "sonarr", State: "running"},
			{Name: "radarr", ID: "cid-radarr", Image: "radarr", State: "running"},
		},
	})

	// Create an existing writable Vault Destination and Job with plex + an existing stale item.
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Existing Vault Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "existing-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	origJob, origItems, err := database.CreateJobWithItems(context.Background(), db.Job{
		Name:            "Nightly Vault",
		Description:     "My carefully tuned job",
		Enabled:         true,
		Schedule:        "0 5 * * *",
		BackupTypeChain: "incremental",
		RetentionCount:  14,
		RetentionDays:   30,
		Compression:     "zstd",
		ContainerMode:   "stop_all",
		NotifyOn:        "always",
		VerifyBackup:    true,
		StorageDestID:   destID,
		JobKind:         db.JobKindStandard,
	}, []db.JobItem{
		{ItemType: "container", ItemName: "plex", ItemID: "cid-plex", Settings: `{"appdata_only":true}`, SortOrder: 0},
		{ItemType: "container", ItemName: "old-missing", ItemID: "", Settings: `{}`, SortOrder: 1},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	origMissingTime := "2026-01-01T00:00:00Z"
	if err := database.MarkJobItemsMissing([]int64{origItems[1].ID}, origMissingTime); err != nil {
		t.Fatal(err)
	}

	// Append discovered items (default include_missing_containers=false -> skips stale-app, skips duplicate plex, appends sonarr & radarr).
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey: "main",
				Mode:        migration.ReconstructModeAppendExisting,
				TargetJobID: origJob.ID,
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(append_existing): %v", err)
	}
	if len(res.Schedules) != 1 {
		t.Fatalf("expected 1 schedule result, got %d", len(res.Schedules))
	}
	sr := res.Schedules[0]
	if sr.Mode != migration.ReconstructModeAppendExisting {
		t.Fatalf("expected mode=append_existing, got %q", sr.Mode)
	}
	if sr.ProductionJobID != origJob.ID || sr.ProductionDestID != destID {
		t.Fatalf("expected schedule linked to target job %d / dest %d, got job=%d dest=%d", origJob.ID, destID, sr.ProductionJobID, sr.ProductionDestID)
	}
	if sr.AddedItemCount != 2 || sr.SkippedDuplicateCount != 1 {
		t.Fatalf("expected added=2 skipped_dup=1, got added=%d skipped_dup=%d", sr.AddedItemCount, sr.SkippedDuplicateCount)
	}
	if len(sr.Notes) == 0 {
		t.Fatalf("expected non-blocking translation notes surfaced on schedule result")
	}

	// Verify target Job's Destination, schedule, retention, compression, enabled, and options are completely untouched.
	afterJob, err := database.GetJob(origJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterJob.Name != origJob.Name ||
		afterJob.Description != origJob.Description ||
		afterJob.Enabled != origJob.Enabled ||
		afterJob.Schedule != origJob.Schedule ||
		afterJob.BackupTypeChain != origJob.BackupTypeChain ||
		afterJob.RetentionCount != origJob.RetentionCount ||
		afterJob.RetentionDays != origJob.RetentionDays ||
		afterJob.Compression != origJob.Compression ||
		afterJob.ContainerMode != origJob.ContainerMode ||
		afterJob.NotifyOn != origJob.NotifyOn ||
		afterJob.StorageDestID != origJob.StorageDestID {
		t.Fatalf("target job metadata was mutated!\nbefore=%+v\nafter =%+v", origJob, afterJob)
	}

	// Verify items: plex (preserved), old-missing (MissingSince preserved), sonarr, radarr (no stale-app).
	afterItems, err := database.GetJobItemsContext(context.Background(), origJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterItems) != 4 {
		t.Fatalf("expected 4 items (plex, old-missing, sonarr, radarr), got %+v", afterItems)
	}
	byName := make(map[string]db.JobItem, len(afterItems))
	for _, it := range afterItems {
		byName[it.ItemName] = it
	}
	if _, ok := byName["stale-app"]; ok {
		t.Fatalf("did not expect stale-app when include_missing_containers is omitted/false")
	}
	if byName["old-missing"].MissingSince == nil || *byName["old-missing"].MissingSince != origMissingTime {
		t.Fatalf("expected existing item's MissingSince preserved as %q, got %v", origMissingTime, byName["old-missing"].MissingSince)
	}
	if _, ok := byName["sonarr"]; !ok {
		t.Fatalf("expected sonarr appended")
	}
	if _, ok := byName["radarr"]; !ok {
		t.Fatalf("expected radarr appended")
	}

	// Verify session schedule links to target Job ID so Step 4 (Finish) can summarize it.
	if res.Session.Schedules[0].ProductionJobID != origJob.ID {
		t.Fatalf("expected session schedule ProductionJobID=%d, got %d", origJob.ID, res.Session.Schedules[0].ProductionJobID)
	}

	// Re-run with include_missing_containers=true -> appends only stale-app and stamps MissingSince.
	res2, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:              "main",
				Mode:                     migration.ReconstructModeAppendExisting,
				TargetJobID:              origJob.ID,
				IncludeMissingContainers: boolPtr(true),
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(append_existing + include missing): %v", err)
	}
	if res2.Schedules[0].AddedItemCount != 1 || res2.Schedules[0].SkippedDuplicateCount != 3 {
		t.Fatalf("expected added=1 (stale-app) skipped_dup=3, got added=%d skipped_dup=%d", res2.Schedules[0].AddedItemCount, res2.Schedules[0].SkippedDuplicateCount)
	}
	afterItems2, err := database.GetJobItemsContext(context.Background(), origJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterItems2) != 5 {
		t.Fatalf("expected 5 items after appending stale-app, got %d", len(afterItems2))
	}
	var staleItem *db.JobItem
	for i := range afterItems2 {
		if afterItems2[i].ItemName == "stale-app" {
			staleItem = &afterItems2[i]
		}
	}
	if staleItem == nil || staleItem.MissingSince == nil || *staleItem.MissingSince == "" {
		t.Fatalf("expected stale-app appended with MissingSince, got %+v", staleItem)
	}
}

func TestReconstructProductionJobs_AppendExisting_RejectsInvalidTargets(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-plex", State: "running"}},
	})

	// 1. Missing target_job_id (0) -> ErrInvalidInput
	_, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeAppendExisting, TargetJobID: 0},
		},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for target_job_id=0, got %v", err)
	}

	// 2. Non-existent target_job_id -> ErrNotFound
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeAppendExisting, TargetJobID: 99999},
		},
	})
	if !errors.Is(err, migration.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing target job, got %v", err)
	}

	// 3. Imported History (legacy_history) job -> ErrInvalidInput
	roDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "ReadOnly Dest",
		Type:            "local",
		Config:          `{"path":"` + filepath.Join(root, "ro-dest") + `"}`,
		ReadOnly:        true,
		MigrationSource: migration.SourceKindAppdataBackup,
	})
	if err != nil {
		t.Fatal(err)
	}
	histJobID, err := database.CreateJob(db.Job{
		Name:          "Imported History",
		StorageDestID: roDestID,
		JobKind:       db.JobKindLegacyHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeAppendExisting, TargetJobID: histJobID},
		},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for legacy_history job, got %v", err)
	}

	// 4. Replicated job (SourceID != 0) -> ErrInvalidInput
	rwDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Writable Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "rw-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	srcID, err := database.CreateReplicationSource(db.ReplicationSource{
		Name:          "remote-peer",
		Type:          "remote_vault",
		URL:           "http://peer.local:24085",
		StorageDestID: rwDestID,
	})
	if err != nil {
		t.Fatal(err)
	}
	repJobID, err := database.CreateJob(db.Job{
		Name:          "Replicated Job",
		StorageDestID: rwDestID,
		JobKind:       db.JobKindStandard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE jobs SET source_id = ? WHERE id = ?`, srcID, repJobID); err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeAppendExisting, TargetJobID: repJobID},
		},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for replicated job, got %v", err)
	}

	// 5. Job pointing to read-only destination -> ErrInvalidInput
	badDestJobID, err := database.CreateJob(db.Job{
		Name:          "Bad Dest Job",
		StorageDestID: roDestID,
		JobKind:       db.JobKindStandard,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeAppendExisting, TargetJobID: badDestJobID},
		},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for job with read-only destination, got %v", err)
	}
}

func TestGetSession_SurfacesNonBlockingTranslationNotesAndMissingContainers(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":       3,
		"backupFrequency":       "custom",
		"backupFrequencyCustom": "0 3 * * * # dcron",
		"preRunScript":          "/boot/scripts/pre.sh",
		"notification":          "errorsOnly",
		"containerOrder":        []string{"plex", "gone-container"},
	}
	_, svc, sess, _ := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-plex", State: "running"}},
	})

	view, err := svc.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(view.Schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(view.Schedules))
	}
	sc := view.Schedules[0]
	if len(sc.MissingContainers) != 1 || sc.MissingContainers[0] != "gone-container" {
		t.Fatalf("expected missing_containers=[gone-container], got %+v", sc.MissingContainers)
	}
	keys := make(map[string]bool)
	for _, n := range sc.Notes {
		keys[n.Key] = true
	}
	for _, want := range []string{"custom_schedule", "hook_scripts", "notifications"} {
		if !keys[want] {
			t.Errorf("expected translation note %q in %+v", want, sc.Notes)
		}
	}
}

func TestReconstructProductionJobs_AppendExisting_PreservesExistingItemIDsAndConcurrentJobEdits(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex", "sonarr"},
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "plex", ID: "cid-plex", State: "running"},
			{Name: "sonarr", ID: "cid-sonarr", State: "running"},
		},
	})

	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Atomic Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "atomic-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	origJob, origItems, err := database.CreateJobWithItems(context.Background(), db.Job{
		Name:          "Concurrent Target",
		Description:   "Original desc",
		Enabled:       true,
		Schedule:      "0 4 * * *",
		StorageDestID: destID,
		JobKind:       db.JobKindStandard,
	}, []db.JobItem{
		{ItemType: "container", ItemName: "plex", ItemID: "cid-plex", Settings: `{}`, SortOrder: 0},
		{ItemType: "container", ItemName: "retired", ItemID: "", Settings: `{}`, SortOrder: 1},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	origMissing := "2025-12-31T23:59:59Z"
	if err := database.MarkJobItemsMissing([]int64{origItems[1].ID}, origMissing); err != nil {
		t.Fatal(err)
	}

	// Simulate a concurrent edit to the target Job's schedule & description right before append.
	edited := origJob
	edited.Schedule = "30 6 * * *"
	edited.Description = "Concurrently edited description"
	if err := database.UpdateJob(edited); err != nil {
		t.Fatal(err)
	}

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey: "main",
				Mode:        migration.ReconstructModeAppendExisting,
				TargetJobID: origJob.ID,
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(append_existing): %v", err)
	}
	if res.Schedules[0].AddedItemCount != 1 || res.Schedules[0].SkippedDuplicateCount != 1 {
		t.Fatalf("expected added=1 skipped_dup=1, got %+v", res.Schedules[0])
	}

	afterJob, err := database.GetJob(origJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterJob.Schedule != "30 6 * * *" || afterJob.Description != "Concurrently edited description" {
		t.Fatalf("concurrent job edits were overwritten: got schedule=%q desc=%q", afterJob.Schedule, afterJob.Description)
	}

	afterItems, err := database.GetJobItemsContext(context.Background(), origJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterItems) != 3 {
		t.Fatalf("expected 3 items, got %+v", afterItems)
	}
	// Existing rows must keep their original primary keys and MissingSince untouched (never deleted/re-inserted).
	if afterItems[0].ID != origItems[0].ID || afterItems[1].ID != origItems[1].ID {
		t.Fatalf("existing job_items rows were replaced! orig IDs=[%d,%d], after IDs=[%d,%d]",
			origItems[0].ID, origItems[1].ID, afterItems[0].ID, afterItems[1].ID)
	}
	if afterItems[1].MissingSince == nil || *afterItems[1].MissingSince != origMissing {
		t.Fatalf("existing MissingSince was lost: got %v", afterItems[1].MissingSince)
	}
	if afterItems[2].ItemName != "sonarr" {
		t.Fatalf("expected appended item sonarr, got %+v", afterItems[2])
	}
}

func TestGetSession_PreviewContainersMatchesTranslationSelectionRules(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex", "sonarr", "radarr"},
		"defaults":        map[string]any{"skip": "yes"},
		"containerSettings": map[string]any{
			"plex":   map[string]any{"skip": "no"},
			"sonarr": map[string]any{"skip": "yes"},
		},
	}
	_, svc, sess, _ := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "plex", ID: "cid-plex", State: "running"},
			{Name: "sonarr", ID: "cid-sonarr", State: "running"},
			{Name: "radarr", ID: "cid-radarr", State: "running"},
		},
	})

	view, err := svc.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(view.Schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(view.Schedules))
	}
	got := view.Schedules[0].PreviewContainers
	if len(got) != 1 || got[0] != "plex" {
		t.Fatalf("expected preview_containers=[plex] under default_skip=true, got %+v", got)
	}
}

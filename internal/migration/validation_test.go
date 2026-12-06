package migration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/migration"
)

type validationContainerLister struct {
	containers []migration.ContainerInfo
}

func (l validationContainerLister) ListContainers(_ context.Context) ([]migration.ContainerInfo, error) {
	return l.containers, nil
}

type stubValidationRunner struct {
	backupFn  func(ctx context.Context, jobID int64) (int64, error)
	restoreFn func(ctx context.Context, jobID int64, rpID int64, destPath string) (int64, error)
}

func (r stubValidationRunner) TriggerBackupRun(ctx context.Context, jobID int64) (int64, error) {
	return r.backupFn(ctx, jobID)
}

func (r stubValidationRunner) TriggerIsolatedRestore(ctx context.Context, jobID int64, rpID int64, destPath string) (int64, error) {
	return r.restoreFn(ctx, jobID, rpID, destPath)
}

func setupReconstructedValidationSession(
	t *testing.T,
	resolveReviews bool,
	extraOpts ...migration.Option,
) (*db.DB, *migration.Service, migration.SessionView, int64, string) {
	t.Helper()
	root := t.TempDir()
	database, err := db.Open(filepath.Join(root, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	legacyDir := filepath.Join(root, "legacy-backups")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"settingsVersion":       3,
		"destination":           legacyDir,
		"backupFrequency":       "daily",
		"backupFrequencyHour":   3,
		"backupFrequencyMinute": 0,
		"compression":           "yesMulticore",
		"snapshotMode":          "yes",
		"containerOrder":        []string{"mosquitto", "plex", "stale-app"},
	}
	cfgBytes, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	opts := []migration.Option{
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(validationContainerLister{
			containers: []migration.ContainerInfo{
				{Name: "mosquitto", ID: "cid-1", Image: "mosquitto", State: "running"},
				{Name: "plex", ID: "cid-2", Image: "plex", State: "running"},
			},
		}),
	}
	opts = append(opts, extraOpts...)
	svc := migration.NewService(database, opts...)

	ctx := context.Background()
	sess, err := svc.Discover(ctx, migration.DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	recon, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Production",
				DestinationName:   "Vault Production Dest",
				DestinationPath:   filepath.Join(root, "vault-prod"),
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	sess = recon.Session
	prodJobID := recon.Schedules[0].ProductionJobID

	if resolveReviews {
		for _, rev := range sess.Reviews {
			sess, err = svc.ResolveReview(ctx, sess.ID, rev.ID, migration.ResolveReviewRequest{
				Resolution: migration.ReviewResolutionAccepted,
			})
			if err != nil {
				t.Fatalf("ResolveReview %d: %v", rev.ID, err)
			}
		}
	}

	return database, svc, sess, prodJobID, root
}

func createBackupRunWithRP(
	t *testing.T,
	database *db.DB,
	jobID int64,
	status string,
	itemsFailed int,
	startedAt time.Time,
	items map[string]int64,
	inlineVerified bool,
) (int64, int64) {
	t.Helper()
	completed := startedAt.Add(2 * time.Second)
	runID, err := database.CreateJobRun(db.JobRun{
		JobID:       jobID,
		Status:      status,
		BackupType:  "full",
		RunType:     "backup",
		StartedAt:   startedAt,
		CompletedAt: &completed,
		ItemsTotal:  len(items),
		ItemsDone:   len(items),
		ItemsFailed: itemsFailed,
	})
	if err != nil {
		t.Fatalf("CreateJobRun(backup): %v", err)
	}
	if _, err := database.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ? WHERE id = ?`, startedAt, completed, runID); err != nil {
		t.Fatalf("update backup run timestamps: %v", err)
	}

	if items == nil {
		return runID, 0
	}
	metaMap := map[string]any{
		"item_sizes": items,
	}
	if inlineVerified {
		metaMap["verified"] = true
	}
	metaBytes, _ := json.Marshal(metaMap)
	rpID, err := database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       jobID,
		BackupType:  "full",
		StoragePath: "AppData_Production/2026-12-06_03-00-00",
		Metadata:    string(metaBytes),
		SizeBytes:   2048,
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	return runID, rpID
}

func createRestoreRun(
	t *testing.T,
	database *db.DB,
	jobID int64,
	status string,
	itemsFailed int,
	startedAt time.Time,
	dest ...string,
) int64 {
	t.Helper()
	completed := startedAt.Add(2 * time.Second)
	itemResults := []map[string]any{
		{"name": "mosquitto", "type": "container", "status": "ok"},
		{"name": "plex", "type": "container", "status": "ok"},
	}
	logBytes, _ := json.Marshal(itemResults)
	runID, err := database.CreateJobRun(db.JobRun{
		JobID:       jobID,
		Status:      status,
		BackupType:  "full",
		RunType:     "restore",
		StartedAt:   startedAt,
		CompletedAt: &completed,
		ItemsTotal:  2,
		ItemsDone:   2,
		ItemsFailed: itemsFailed,
		Log:         string(logBytes),
	})
	if err != nil {
		t.Fatalf("CreateJobRun(restore): %v", err)
	}
	if _, err := database.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ?, log = ? WHERE id = ?`, startedAt, completed, string(logBytes), runID); err != nil {
		t.Fatalf("update restore run timestamps: %v", err)
	}
	restoreDest := "/mnt/user/restore-drill/test"
	if len(dest) > 0 && dest[0] != "" {
		restoreDest = dest[0]
	}
	// Attach run_logs pointing at the latest restore point for jobID (mirrors Runner).
	if rps, err := database.ListRestorePointsContext(context.Background(), jobID); err == nil && len(rps) > 0 {
		details, _ := json.Marshal(map[string]any{
			"restore_point_id":    rps[0].ID,
			"restore_destination": restoreDest,
			"isolated_drill":      true,
			"items_list":          []string{"mosquitto", "plex"},
		})
		_, _ = database.AppendRunLog(context.Background(), db.RunLogEntry{
			RunID:   runID,
			Level:   "info",
			Message: "Run details",
			Data:    string(details),
		})
	}
	return runID
}

func allCheckedHealthList() []migration.AppHealthCheckItem {
	list := migration.DefaultAppHealthChecklist()
	for i := range list {
		list[i].Checked = true
	}
	return list
}

func ptrInt64(v int64) *int64 { return &v }
func ptrBool(v bool) *bool    { return &v }

func TestValidationAndUnlock_AllEvidenceCombinations(t *testing.T) {
	reloaded := 0
	database, svc, sess, prodJobID, root := setupReconstructedValidationSession(
		t,
		true,
		migration.WithScheduleReloader(func() error {
			reloaded++
			return nil
		}),
	)
	ctx := context.Background()
	drillDest := filepath.Join(root, "restore-drill")

	// 0. Initially: reviews resolved, no backup or drill yet -> ready_for_backup, unlock refused.
	if sess.Schedules[0].ReadinessStatus != migration.ReadinessReadyForBackup {
		t.Fatalf("expected readiness=%q, got %q", migration.ReadinessReadyForBackup, sess.Schedules[0].ReadinessStatus)
	}
	if _, err := svc.UnlockSchedule(ctx, sess.ID, "main", migration.UnlockScheduleRequest{EnableSchedule: true}); err == nil {
		t.Fatal("expected unlock to fail without validation evidence")
	} else {
		var blocked *migration.UnlockBlockedError
		if !errors.As(err, &blocked) || !errors.Is(err, migration.ErrValidationIncomplete) {
			t.Fatalf("expected UnlockBlockedError, got %T %v", err, err)
		}
		if len(blocked.UnmetGates) != 3 {
			t.Fatalf("expected 3 unmet gates (backup, drill, health), got %+v", blocked.UnmetGates)
		}
	}

	now := time.Now().UTC().Add(5 * time.Second)

	// 1. Stale backup run (predates job creation) -> ArchiveVerificationStale, validation_required.
	staleRunID, _ := createBackupRunWithRP(t, database, prodJobID, "success", 0, time.Now().UTC().Add(-2*time.Hour), map[string]int64{
		"mosquitto": 100,
		"plex":      200,
	}, true)
	valRes, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(staleRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(stale): %v", err)
	}
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationStale {
		t.Fatalf("expected archive_verification=stale, got %q", valRes.Validation.ArchiveVerificationStatus)
	}
	if valRes.Validation.ReadinessStatus != migration.ReadinessValidationRequired {
		t.Fatalf("expected readiness=validation_required, got %q", valRes.Validation.ReadinessStatus)
	}

	// 2. Failed / partial backup run -> ArchiveVerificationFailed.
	partialRunID, _ := createBackupRunWithRP(t, database, prodJobID, "partial", 1, now, map[string]int64{"mosquitto": 100}, true)
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(partialRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(partial): %v", err)
	}
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationFailed {
		t.Fatalf("expected archive_verification=failed, got %q", valRes.Validation.ArchiveVerificationStatus)
	}

	// 3. Fresh backup missing one selected current container ("plex") -> ArchiveVerificationIncomplete.
	incompleteRunID, _ := createBackupRunWithRP(t, database, prodJobID, "success", 0, now, map[string]int64{"mosquitto": 100}, true)
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(incompleteRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(incomplete): %v", err)
	}
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationIncomplete {
		t.Fatalf("expected archive_verification=incomplete, got %q", valRes.Validation.ArchiveVerificationStatus)
	}
	if len(valRes.Validation.MissingContainers) != 1 || valRes.Validation.MissingContainers[0] != "plex" {
		t.Fatalf("expected missing=[plex] (stale-app ignored), got %+v", valRes.Validation.MissingContainers)
	}

	// 4. Fresh backup covering all current containers, but unverified -> ArchiveVerificationPending.
	freshRunID, freshRPID := createBackupRunWithRP(t, database, prodJobID, "completed", 0, now, map[string]int64{
		"mosquitto": 100,
		"plex":      200,
	}, false)
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(freshRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(unverified): %v", err)
	}
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationPending {
		t.Fatalf("expected archive_verification=pending when unverified, got %q", valRes.Validation.ArchiveVerificationStatus)
	}

	// 5. Failed verify_run -> ArchiveVerificationFailed.
	failVerifyID, err := database.CreateVerifyRun(freshRPID, "deep")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.FinishVerifyRun(failVerifyID, "failed", "checksum mismatch"); err != nil {
		t.Fatal(err)
	}
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(freshRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(failed verify): %v", err)
	}
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationFailed {
		t.Fatalf("expected archive_verification=failed, got %q", valRes.Validation.ArchiveVerificationStatus)
	}

	// 6. Passed verify_run -> ArchiveVerificationVerified, but RestoreDrill still pending and Readiness still validation_required!
	passVerifyID, err := database.CreateVerifyRun(freshRPID, "deep")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.FinishVerifyRun(passVerifyID, "passed", ""); err != nil {
		t.Fatal(err)
	}
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(freshRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(passed verify): %v", err)
	}
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationVerified {
		t.Fatalf("expected archive_verification=verified, got %q", valRes.Validation.ArchiveVerificationStatus)
	}
	if valRes.Validation.RestoreDrillStatus != migration.RestoreDrillPending {
		t.Fatalf("expected separate restore_drill=pending, got %q", valRes.Validation.RestoreDrillStatus)
	}
	if valRes.Validation.ReadinessStatus != migration.ReadinessValidationRequired {
		t.Fatalf("expected separate readiness=validation_required, got %q", valRes.Validation.ReadinessStatus)
	}

	// 7. Isolated restore drill with incomplete automated checks -> RestoreDrillChecksFailed.
	drillRunID := createRestoreRun(t, database, prodJobID, "success", 0, now.Add(5*time.Second), drillDest)
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID: ptrInt64(drillRunID),
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: drillDest,
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      false, // missing!
			ContainerStarted:    false,
		},
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(incomplete checks): %v", err)
	}
	if valRes.Validation.RestoreDrillStatus != migration.RestoreDrillChecksFailed {
		t.Fatalf("expected restore_drill=checks_failed, got %q", valRes.Validation.RestoreDrillStatus)
	}

	// 8. Complete automated checks (using container_start_skipped + reason), but app health not yet confirmed -> awaiting_health_check.
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination:   drillDest,
			ArchiveReadable:       true,
			PathsVerified:         true,
			FilesExtracted:        true,
			ContainerStartSkipped: true,
			ContainerStartReason:  "Verified DB and config files offline in isolated staging dir",
		},
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(awaiting health): %v", err)
	}
	if valRes.Validation.RestoreDrillStatus != migration.RestoreDrillAwaitingHealthCheck {
		t.Fatalf("expected restore_drill=awaiting_health_check, got %q", valRes.Validation.RestoreDrillStatus)
	}
	if valRes.Validation.CanUnlock {
		t.Fatal("must NOT allow unlock before explicit app-health confirmation")
	}

	// Attempting to confirm with unchecked items fails with ErrInvalidInput.
	if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		ConfirmAppHealth: ptrBool(true),
	}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when confirming unchecked checklist, got %v", err)
	}

	// 9. Confirm application-health checklist -> RestoreDrillPassed & ReadinessReadyForCutover!
	valRes, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		AppHealthChecklist: allCheckedHealthList(),
		ConfirmAppHealth:   ptrBool(true),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(confirm health): %v", err)
	}
	if valRes.Validation.RestoreDrillStatus != migration.RestoreDrillPassed {
		t.Fatalf("expected restore_drill=passed, got %q", valRes.Validation.RestoreDrillStatus)
	}
	if valRes.Validation.ReadinessStatus != migration.ReadinessReadyForCutover {
		t.Fatalf("expected readiness=ready_for_cutover, got %q", valRes.Validation.ReadinessStatus)
	}
	if !valRes.Validation.CanUnlock {
		t.Fatalf("expected CanUnlock=true, unmet=%+v", valRes.Validation.UnmetGates)
	}

	// 10. UnlockSchedule succeeds, clears schedule_locked, enables job, reloads scheduler!
	reloadedBefore := reloaded
	unlockRes, err := svc.UnlockSchedule(ctx, sess.ID, "main", migration.UnlockScheduleRequest{
		EnableSchedule: true,
	})
	if err != nil {
		t.Fatalf("UnlockSchedule: %v", err)
	}
	if unlockRes.ScheduleLocked {
		t.Fatal("expected schedule_locked=false after unlock")
	}
	if !unlockRes.ScheduleEnabled {
		t.Fatal("expected schedule_enabled=true after unlock with enable_schedule=true")
	}
	if reloaded != reloadedBefore+1 {
		t.Fatalf("expected schedReload called once on unlock, before=%d after=%d", reloadedBefore, reloaded)
	}
	if unlockRes.Session.Status != migration.SessionStatusReadyForCutover {
		t.Fatalf("expected session status ready_for_cutover, got %q", unlockRes.Session.Status)
	}

	// 11. Resume session preserves unlocked + verified + passed state.
	resumed, err := svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession(resume): %v", err)
	}
	if resumed.Schedules[0].ScheduleLocked || !resumed.Schedules[0].ScheduleEnabled {
		t.Fatalf("expected resumed schedule unlocked & enabled, got %+v", resumed.Schedules[0])
	}
	if resumed.Schedules[0].ArchiveVerificationStatus != migration.ArchiveVerificationVerified ||
		resumed.Schedules[0].RestoreDrillStatus != migration.RestoreDrillPassed ||
		resumed.Schedules[0].ReadinessStatus != migration.ReadinessReadyForCutover {
		t.Fatalf("unexpected resumed states: %+v", resumed.Schedules[0])
	}
}

func TestValidationAndUnlock_UnresolvedReviewsBlockUnlock(t *testing.T) {
	database, svc, sess, prodJobID, root := setupReconstructedValidationSession(t, false)
	ctx := context.Background()
	now := time.Now().UTC().Add(5 * time.Second)

	backupID, _ := createBackupRunWithRP(t, database, prodJobID, "success", 0, now, map[string]int64{
		"mosquitto": 100,
		"plex":      200,
	}, true)
	restoreID := createRestoreRun(t, database, prodJobID, "success", 0, now.Add(5*time.Second), filepath.Join(root, "drill"))

	valRes, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID:  ptrInt64(backupID),
		RestoreRunID: ptrInt64(restoreID),
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: filepath.Join(root, "drill"),
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		AppHealthChecklist: allCheckedHealthList(),
		ConfirmAppHealth:   ptrBool(true),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule: %v", err)
	}
	// Separate states: archive is verified and drill passed, yet readiness is still needs_review!
	if valRes.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationVerified {
		t.Fatalf("expected verified, got %q", valRes.Validation.ArchiveVerificationStatus)
	}
	if valRes.Validation.RestoreDrillStatus != migration.RestoreDrillPassed {
		t.Fatalf("expected passed, got %q", valRes.Validation.RestoreDrillStatus)
	}
	if valRes.Validation.ReadinessStatus != migration.ReadinessNeedsReview {
		t.Fatalf("expected needs_review while reviews pending, got %q", valRes.Validation.ReadinessStatus)
	}

	_, err = svc.UnlockSchedule(ctx, sess.ID, "main", migration.UnlockScheduleRequest{})
	var blocked *migration.UnlockBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("expected UnlockBlockedError when reviews unresolved, got %v", err)
	}
	if len(blocked.UnmetGates) != 1 || blocked.UnmetGates[0].Key != "settings_review" {
		t.Fatalf("expected only settings_review unmet, got %+v", blocked.UnmetGates)
	}
}

func TestValidation_RunnerHooksAndErrorGuards(t *testing.T) {
	var triggeredBackupJob, triggeredRestoreJob, triggeredRP int64
	var triggeredDest string

	var database *db.DB
	runner := stubValidationRunner{
		backupFn: func(_ context.Context, jobID int64) (int64, error) {
			triggeredBackupJob = jobID
			runID, _ := createBackupRunWithRP(t, database, jobID, "success", 0, time.Now().UTC().Add(5*time.Second), map[string]int64{
				"mosquitto": 100,
				"plex":      200,
			}, true)
			return runID, nil
		},
		restoreFn: func(_ context.Context, jobID int64, rpID int64, destPath string) (int64, error) {
			triggeredRestoreJob = jobID
			triggeredRP = rpID
			triggeredDest = destPath
			return createRestoreRun(t, database, jobID, "success", 0, time.Now().UTC().Add(10*time.Second), destPath), nil
		},
	}

	var svc *migration.Service
	var sess migration.SessionView
	var prodJobID int64
	var root string
	database, svc, sess, prodJobID, root = setupReconstructedValidationSession(t, true, migration.WithValidationRunner(runner))
	ctx := context.Background()

	// Trigger live backup + isolated restore drill via runner hook.
	drillDir := filepath.Join(root, "isolated-drill")
	res, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		TriggerBackup:       true,
		TriggerRestoreDrill: true,
		IsolatedDestination: drillDir,
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: drillDir,
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		AppHealthChecklist: allCheckedHealthList(),
		ConfirmAppHealth:   ptrBool(true),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule with runner hooks: %v", err)
	}
	wantDest := drillDir
	if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
		wantDest = filepath.Join(resolvedRoot, "isolated-drill")
	}
	if triggeredBackupJob != prodJobID || triggeredRestoreJob != prodJobID || triggeredRP == 0 || triggeredDest != wantDest {
		t.Fatalf("unexpected runner hook calls: backupJob=%d restoreJob=%d rp=%d dest=%q (want %q)", triggeredBackupJob, triggeredRestoreJob, triggeredRP, triggeredDest, wantDest)
	}
	if !res.Validation.CanUnlock {
		t.Fatalf("expected CanUnlock=true, unmet=%+v", res.Validation.UnmetGates)
	}

	// Safety guards: reject live appdata path, protected path, control chars, wrong run type, cancelled ctx.
	for _, badDest := range []string{"/mnt/user/appdata", "/mnt/user/appdata/plex", "/etc/evil", "/tmp/bad\x00path"} {
		if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
			IsolatedDestination: badDest,
		}); !errors.Is(err, migration.ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput for isolated_destination=%q, got %v", badDest, err)
		}
	}

	// Wrong run type (passing restore run as backup_run_id and vice versa).
	if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(res.Validation.RestoreRunID),
	}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for restore run as backup_run_id, got %v", err)
	}
	if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID: ptrInt64(res.Validation.BackupRunID),
	}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for backup run as restore_run_id, got %v", err)
	}

	// Linking a new restore run clears prior AppHealthConfirmedAt.
	secondDrill := createRestoreRun(t, database, prodJobID, "success", 0, time.Now().UTC().Add(15*time.Second))
	res2, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID: ptrInt64(secondDrill),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(new drill): %v", err)
	}
	if res2.Validation.AppHealthConfirmedAt != nil {
		t.Fatal("expected AppHealthConfirmedAt to reset when linking a new restore drill run")
	}

	// Cancelled context returns ErrOperationCancelled.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ValidateSchedule(cancelledCtx, sess.ID, "main", migration.ValidateScheduleRequest{}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled for ValidateSchedule, got %v", err)
	}
	if _, err := svc.UnlockSchedule(cancelledCtx, sess.ID, "main", migration.UnlockScheduleRequest{}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled for UnlockSchedule, got %v", err)
	}

	// Not found errors.
	if _, err := svc.ValidateSchedule(ctx, 99999, "main", migration.ValidateScheduleRequest{}); !errors.Is(err, migration.ErrNotFound) {
		t.Errorf("expected ErrNotFound for missing session, got %v", err)
	}
	if _, err := svc.ValidateSchedule(ctx, sess.ID, "nonexistent", migration.ValidateScheduleRequest{}); !errors.Is(err, migration.ErrNotFound) {
		t.Errorf("expected ErrNotFound for missing schedule, got %v", err)
	}
	if _, err := svc.UnlockSchedule(ctx, 99999, "main", migration.UnlockScheduleRequest{}); !errors.Is(err, migration.ErrNotFound) {
		t.Errorf("expected ErrNotFound for missing session on unlock, got %v", err)
	}
	if _, err := svc.UnlockSchedule(ctx, sess.ID, "nonexistent", migration.UnlockScheduleRequest{}); !errors.Is(err, migration.ErrNotFound) {
		t.Errorf("expected ErrNotFound for missing schedule on unlock, got %v", err)
	}
}

func TestValidation_EdgeCasesAndErrorPaths(t *testing.T) {
	// UnlockBlockedError.Error() formatting.
	emptyBlocked := &migration.UnlockBlockedError{ScheduleKey: "main"}
	if emptyBlocked.Error() == "" {
		t.Fatal("expected non-empty UnlockBlockedError.Error()")
	}
	withGateBlocked := &migration.UnlockBlockedError{
		ScheduleKey: "main",
		UnmetGates:  []migration.ValidationGate{{Key: "fresh_verified_backup", Reason: "missing backup"}},
	}
	if withGateBlocked.Error() == emptyBlocked.Error() {
		t.Fatalf("expected unmet gate reason in error string, got %q", withGateBlocked.Error())
	}

	// Session with no reconstructed Production Job yet.
	root := t.TempDir()
	dbOnly, err := db.Open(filepath.Join(root, "unreconstructed.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbOnly.Close() })
	legacyDir := filepath.Join(root, "legacy")
	_ = os.MkdirAll(legacyDir, 0o755)
	cfgBytes, _ := json.Marshal(map[string]any{"settingsVersion": 3, "destination": legacyDir})
	cfgPath := filepath.Join(root, "config.json")
	_ = os.WriteFile(cfgPath, cfgBytes, 0o644)
	svcNoRecon := migration.NewService(dbOnly, migration.WithPluginCandidates([]migration.PluginCandidate{
		{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))
	ctx := context.Background()
	sessNoRecon, err := svcNoRecon.Discover(ctx, migration.DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcNoRecon.ValidateSchedule(ctx, sessNoRecon.ID, "", migration.ValidateScheduleRequest{}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for empty scheduleKey, got %v", err)
	}
	if _, err := svcNoRecon.UnlockSchedule(ctx, sessNoRecon.ID, "", migration.UnlockScheduleRequest{}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for empty scheduleKey on unlock, got %v", err)
	}
	if _, err := svcNoRecon.ValidateSchedule(ctx, sessNoRecon.ID, "main", migration.ValidateScheduleRequest{}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput when Production Job not reconstructed, got %v", err)
	}
	if _, err := svcNoRecon.UnlockSchedule(ctx, sessNoRecon.ID, "main", migration.UnlockScheduleRequest{}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput on unlock when Production Job not reconstructed, got %v", err)
	}

	// Reconstructed session without runner hooks.
	reloadErr := errors.New("scheduler reload boom")
	shouldFailReload := false
	database, svc, sess, prodJobID, root2 := setupReconstructedValidationSession(
		t,
		true,
		migration.WithScheduleReloader(func() error {
			if shouldFailReload {
				return reloadErr
			}
			return nil
		}),
	)

	// TriggerBackup / TriggerRestoreDrill without runner hook -> ErrInvalidInput.
	if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{TriggerBackup: true}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for TriggerBackup without runner, got %v", err)
	}
	if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{TriggerRestoreDrill: true}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for TriggerRestoreDrill without runner, got %v", err)
	}

	// Invalid / missing / foreign BackupRunID and RestoreRunID.
	otherDestID, _ := database.CreateStorageDestination(db.StorageDestination{
		Name: "Other Dest", Type: "local", Config: `{"path":"` + filepath.Join(root2, "other") + `"}`,
	})
	otherJobID, _ := database.CreateJob(db.Job{Name: "Other Job", StorageDestID: otherDestID})
	otherBackupID, _ := createBackupRunWithRP(t, database, otherJobID, "success", 0, time.Now().UTC(), map[string]int64{"a": 1}, true)
	otherRestoreID := createRestoreRun(t, database, otherJobID, "success", 0, time.Now().UTC())

	for _, tc := range []struct {
		name string
		req  migration.ValidateScheduleRequest
		want error
	}{
		{"zero backup_run_id", migration.ValidateScheduleRequest{BackupRunID: ptrInt64(0)}, migration.ErrInvalidInput},
		{"missing backup_run_id", migration.ValidateScheduleRequest{BackupRunID: ptrInt64(999999)}, migration.ErrNotFound},
		{"foreign backup_run_id", migration.ValidateScheduleRequest{BackupRunID: ptrInt64(otherBackupID)}, migration.ErrInvalidInput},
		{"zero restore_run_id", migration.ValidateScheduleRequest{RestoreRunID: ptrInt64(0)}, migration.ErrInvalidInput},
		{"missing restore_run_id", migration.ValidateScheduleRequest{RestoreRunID: ptrInt64(999999)}, migration.ErrNotFound},
		{"foreign restore_run_id", migration.ValidateScheduleRequest{RestoreRunID: ptrInt64(otherRestoreID)}, migration.ErrInvalidInput},
	} {
		if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}

	// Backup run with no RestorePoint -> ArchiveVerificationIncomplete.
	now := time.Now().UTC().Add(5 * time.Second)
	noRPRunID, _ := createBackupRunWithRP(t, database, prodJobID, "success", 0, now, nil, false)
	resNoRP, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID: ptrInt64(noRPRunID),
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(no RP): %v", err)
	}
	if resNoRP.Validation.ArchiveVerificationStatus != migration.ArchiveVerificationIncomplete {
		t.Fatalf("expected incomplete when backup run has no RP, got %q", resNoRP.Validation.ArchiveVerificationStatus)
	}

	// Failed restore drill, stale restore drill, and drill predating latest backup.
	goodBackupID, _ := createBackupRunWithRP(t, database, prodJobID, "success", 0, now.Add(10*time.Second), map[string]int64{
		"mosquitto": 100,
		"plex":      200,
	}, true)
	failedDrillID := createRestoreRun(t, database, prodJobID, "failed", 1, now.Add(12*time.Second))
	resFailedDrill, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		BackupRunID:  ptrInt64(goodBackupID),
		RestoreRunID: ptrInt64(failedDrillID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resFailedDrill.Validation.RestoreDrillStatus != migration.RestoreDrillChecksFailed {
		t.Fatalf("expected checks_failed for failed restore drill, got %q", resFailedDrill.Validation.RestoreDrillStatus)
	}

	staleDrillID := createRestoreRun(t, database, prodJobID, "success", 0, time.Now().UTC().Add(-2*time.Hour))
	resStaleDrill, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID: ptrInt64(staleDrillID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resStaleDrill.Validation.RestoreDrillStatus != migration.RestoreDrillPending {
		t.Fatalf("expected pending for stale restore drill, got %q", resStaleDrill.Validation.RestoreDrillStatus)
	}

	olderThanBackupDrillID := createRestoreRun(t, database, prodJobID, "success", 0, now.Add(2*time.Second))
	resOlderDrill, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID: ptrInt64(olderThanBackupDrillID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resOlderDrill.Validation.RestoreDrillStatus != migration.RestoreDrillPending {
		t.Fatalf("expected pending for drill predating backup, got %q", resOlderDrill.Validation.RestoreDrillStatus)
	}

	// Missing all automated checks + ConfirmAppHealth=false + custom checklist item + unchecking clears confirmation.
	goodDrillID := createRestoreRun(t, database, prodJobID, "success", 0, now.Add(15*time.Second), filepath.Join(root2, "drill-ok"))
	resMissingChecks, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID:    ptrInt64(goodDrillID),
		AutomatedChecks: &migration.AutomatedDrillChecks{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resMissingChecks.Validation.RestoreDrillStatus != migration.RestoreDrillChecksFailed {
		t.Fatalf("expected checks_failed when all automated checks missing, got %q", resMissingChecks.Validation.RestoreDrillStatus)
	}

	customList := append(allCheckedHealthList(), migration.AppHealthCheckItem{
		Key: "custom_note", Label: "Checked logs", Required: false, Checked: true, Notes: "looks clean",
	})
	resConfirmed, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: filepath.Join(root2, "drill-ok"),
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		AppHealthChecklist: customList,
		ConfirmAppHealth:   ptrBool(true),
	})
	if err != nil || !resConfirmed.Validation.CanUnlock {
		t.Fatalf("expected CanUnlock=true, err=%v val=%+v", err, resConfirmed.Validation)
	}

	// ConfirmAppHealth=false clears AppHealthConfirmedAt.
	resCleared, err := svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		ConfirmAppHealth: ptrBool(false),
	})
	if err != nil || resCleared.Validation.AppHealthConfirmedAt != nil {
		t.Fatalf("expected AppHealthConfirmedAt cleared, err=%v", err)
	}

	// Re-confirm, then test schedReload error propagation during UnlockSchedule.
	_, err = svc.ValidateSchedule(ctx, sess.ID, "main", migration.ValidateScheduleRequest{
		ConfirmAppHealth: ptrBool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	shouldFailReload = true
	if _, err := svc.UnlockSchedule(ctx, sess.ID, "main", migration.UnlockScheduleRequest{EnableSchedule: true}); !errors.Is(err, reloadErr) {
		t.Fatalf("expected reload error, got %v", err)
	}

	// Runner hook cancellation and error paths.
	cancelRunner := stubValidationRunner{
		backupFn:  func(context.Context, int64) (int64, error) { return 0, context.Canceled },
		restoreFn: func(context.Context, int64, int64, string) (int64, error) { return 0, context.Canceled },
	}
	_, svcCancel, sessCancel, _, root3 := setupReconstructedValidationSession(t, true, migration.WithValidationRunner(cancelRunner))
	if _, err := svcCancel.ValidateSchedule(ctx, sessCancel.ID, "main", migration.ValidateScheduleRequest{TriggerBackup: true}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled on backup trigger cancel, got %v", err)
	}
	if _, err := svcCancel.ValidateSchedule(ctx, sessCancel.ID, "main", migration.ValidateScheduleRequest{TriggerRestoreDrill: true}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput when TriggerRestoreDrill lacks isolated_destination, got %v", err)
	}
	if _, err := svcCancel.ValidateSchedule(ctx, sessCancel.ID, "main", migration.ValidateScheduleRequest{
		TriggerRestoreDrill: true,
		IsolatedDestination: filepath.Join(root3, "drill"),
	}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput when TriggerRestoreDrill has no restore point yet, got %v", err)
	}

	// db.UnlockJobSchedule returns ErrNotFound for nonexistent job.
	if err := database.UnlockJobSchedule(ctx, 999999, true); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected db.ErrNotFound for missing job in UnlockJobSchedule, got %v", err)
	}

	// Auto-discover latest backup run when BackupRunID is not explicitly linked,
	// plus verify run with status="passed" and files_failed > 0, plus deleted restore run,
	// plus empty ValidateSchedule keeping ready_for_backup, plus runner error/cancel paths.
	dbAuto, svcAuto, sessAuto, autoJobID, autoRoot := setupReconstructedValidationSession(t, true)
	// Empty ValidateSchedule when no runs exist -> status pending / readiness ready_for_backup.
	emptyRes, err := svcAuto.ValidateSchedule(ctx, sessAuto.ID, "main", migration.ValidateScheduleRequest{})
	if err != nil {
		t.Fatalf("empty ValidateSchedule: %v", err)
	}
	if emptyRes.Validation.ReadinessStatus != migration.ReadinessReadyForBackup {
		t.Fatalf("expected ready_for_backup, got %q", emptyRes.Validation.ReadinessStatus)
	}
	// Create a backup run directly (simulating a user running the Job from the Jobs page)
	// and verify GetSession auto-discovers it.
	autoNow := time.Now().UTC().Add(5 * time.Second)
	autoBackupID, autoRPID := createBackupRunWithRP(t, dbAuto, autoJobID, "success", 0, autoNow, map[string]int64{
		"mosquitto": 100,
		"plex":      200,
	}, false)
	// Verify run with passed status but files_failed > 0 -> ArchiveVerificationFailed.
	badPassVerifyID, _ := dbAuto.CreateVerifyRun(autoRPID, "deep")
	_ = dbAuto.UpdateVerifyRunProgress(badPassVerifyID, 2, 1, 512)
	_ = dbAuto.FinishVerifyRun(badPassVerifyID, "passed", "")

	resumedAuto, err := svcAuto.GetSession(ctx, sessAuto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumedAuto.Schedules[0].Validation.BackupRunID != autoBackupID {
		t.Fatalf("expected auto-discovered backup run %d, got %d", autoBackupID, resumedAuto.Schedules[0].Validation.BackupRunID)
	}
	if resumedAuto.Schedules[0].ArchiveVerificationStatus != migration.ArchiveVerificationFailed {
		t.Fatalf("expected ArchiveVerificationFailed for passed verify with files_failed>0, got %q", resumedAuto.Schedules[0].ArchiveVerificationStatus)
	}

	// Unchecking a required checklist item clears AppHealthConfirmedAt, and a deleted restore run resets drill status.
	autoDrillID := createRestoreRun(t, dbAuto, autoJobID, "success", 0, autoNow.Add(5*time.Second))
	_, err = svcAuto.ValidateSchedule(ctx, sessAuto.ID, "main", migration.ValidateScheduleRequest{
		RestoreRunID: ptrInt64(autoDrillID),
		AutomatedChecks: &migration.AutomatedDrillChecks{
			IsolatedDestination: filepath.Join(autoRoot, "drill"),
			ArchiveReadable:     true,
			PathsVerified:       true,
			FilesExtracted:      true,
			ContainerStarted:    true,
		},
		AppHealthChecklist: allCheckedHealthList(),
		ConfirmAppHealth:   ptrBool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	unchecked := allCheckedHealthList()
	unchecked[0].Checked = false
	resUnchecked, err := svcAuto.ValidateSchedule(ctx, sessAuto.ID, "main", migration.ValidateScheduleRequest{
		AppHealthChecklist: unchecked,
	})
	if err != nil || resUnchecked.Validation.AppHealthConfirmedAt != nil {
		t.Fatalf("expected unchecking required item to clear confirmation, err=%v", err)
	}
	// Delete the linked restore run from DB and re-evaluate.
	_, _ = dbAuto.Exec(`DELETE FROM job_runs WHERE id = ?`, autoDrillID)
	resDeletedDrill, err := svcAuto.GetSession(ctx, sessAuto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resDeletedDrill.Schedules[0].RestoreDrillStatus != migration.RestoreDrillPending {
		t.Fatalf("expected pending when linked restore run deleted, got %q", resDeletedDrill.Schedules[0].RestoreDrillStatus)
	}

	// TriggerRestoreDrill fallback to latest RP + cancellation/error propagation.
	var restoreHookErr error = context.Canceled
	var backupHookErr error = errors.New("backup trigger failed")
	errRunner := stubValidationRunner{
		backupFn:  func(context.Context, int64) (int64, error) { return 0, backupHookErr },
		restoreFn: func(context.Context, int64, int64, string) (int64, error) { return 0, restoreHookErr },
	}
	dbErr, svcErr, sessErr, errJobID, errRoot := setupReconstructedValidationSession(t, true, migration.WithValidationRunner(errRunner))
	if _, err := svcErr.ValidateSchedule(ctx, sessErr.ID, "main", migration.ValidateScheduleRequest{TriggerBackup: true}); err == nil {
		t.Error("expected error from TriggerBackup")
	}
	// Create a restore point so TriggerRestoreDrill resolves rps[0].ID when BackupRunID == 0.
	createBackupRunWithRP(t, dbErr, errJobID, "success", 0, time.Now().UTC().Add(5*time.Second), map[string]int64{
		"mosquitto": 100,
		"plex":      200,
	}, true)
	if _, err := svcErr.ValidateSchedule(ctx, sessErr.ID, "main", migration.ValidateScheduleRequest{
		TriggerRestoreDrill: true,
		IsolatedDestination: filepath.Join(errRoot, "drill"),
	}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled from TriggerRestoreDrill cancel, got %v", err)
	}
	restoreHookErr = errors.New("restore trigger failed")
	if _, err := svcErr.ValidateSchedule(ctx, sessErr.ID, "main", migration.ValidateScheduleRequest{
		TriggerRestoreDrill: true,
		IsolatedDestination: filepath.Join(errRoot, "drill"),
	}); err == nil {
		t.Error("expected error from TriggerRestoreDrill")
	}
}

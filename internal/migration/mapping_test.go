package migration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/safepath"
)

type fakeContainerLister struct {
	containers []migration.ContainerInfo
	err        error
}

func (f fakeContainerLister) ListContainers(_ context.Context) ([]migration.ContainerInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.containers, nil
}

func setupSessionFromConfig(t *testing.T, cfg map[string]any, lister migration.ContainerLister) (*db.DB, *migration.Service, migration.SessionView, string) {
	t.Helper()
	root := t.TempDir()
	mainBackup := filepath.Join(root, "legacy-main")
	if err := os.MkdirAll(mainBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg["destination"]; !ok {
		cfg["destination"] = mainBackup
	}
	if cfg["extraSchedule"] == "yes" {
		if _, ok := cfg["extraDestination"]; !ok {
			extraBackup := filepath.Join(root, "legacy-extra")
			if err := os.MkdirAll(extraBackup, 0o755); err != nil {
				t.Fatal(err)
			}
			cfg["extraDestination"] = extraBackup
		}
	}

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(filepath.Join(root, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	opts := []migration.Option{
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
	}
	if lister != nil {
		opts = append(opts, migration.WithContainerLister(lister))
	}
	svc := migration.NewService(database, opts...)

	sess, err := svc.Discover(context.Background(), migration.DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	return database, svc, sess, root
}

func TestReconstructProductionJobs_ExactMappingsAndExtraSchedule(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":        3,
		"backupMethod":           "stopAll",
		"compression":            "yesMulticore",
		"backupFrequency":        "weekly",
		"backupFrequencyWeekday": "0",
		"backupFrequencyHour":    "3",
		"backupFrequencyMinute":  "15",
		"retentionMode":          "gfs",
		"keepDaily":              7,
		"keepWeekly":             4,
		"keepMonthly":            6,
		"keepYearly":             1,
		"globalExclusions":       "/mnt/user/appdata/*/cache\n/tmp/*.log",
		"containerOrder":         []string{"__grp__Core", "mosquitto", "mariadb", "retired-app"},
		"defaults": map[string]any{
			"skip":             "no",
			"dontStop":         "no",
			"verifyBackup":     "yes",
			"backupExtVolumes": "no",
		},
		"containerSettings": map[string]any{
			"mosquitto": map[string]any{
				"dontStop":         "yes",
				"backupExtVolumes": "yes",
				"exclude":          []string{"/config/logs"},
			},
			"skipped-app": map[string]any{
				"skip": "yes",
			},
		},
		// Extra schedule
		"extraSchedule":               "yes",
		"extraBackupMethod":           "oneAfterTheOther",
		"extraCompression":            "yes",
		"extraFrequency":              "daily",
		"extraFrequencyHour":          "2",
		"extraFrequencyMinute":        "30",
		"extraRetentionMode":          "age",
		"extraDeleteBackupsOlderThan": "14",
		"extraKeepMinBackups":         "0",
		"extraContainers":             []string{"mariadb"},
	}

	lister := fakeContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "mosquitto", ID: "cid-mosq", Image: "eclipse-mosquitto:2", State: "running"},
			{Name: "mariadb", ID: "cid-mdb", Image: "mariadb:11", State: "running"},
			{Name: "skipped-app", ID: "cid-skip", Image: "alpine", State: "running"},
		},
	}

	database, svc, sess, root := setupSessionFromConfig(t, cfg, lister)

	mainProdDir := filepath.Join(root, "vault-prod-main")
	extraProdDir := filepath.Join(root, "vault-prod-extra")

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "Vault Prod Main",
				DestinationName:   "Vault Prod Main Dest",
				DestinationPath:   mainProdDir,
			},
			{
				ScheduleKey:       "extra",
				ProductionJobName: "Vault Prod Extra",
				DestinationName:   "Vault Prod Extra Dest",
				DestinationPath:   extraProdDir,
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	if len(res.Schedules) != 2 {
		t.Fatalf("expected 2 reconstructed schedules, got %d", len(res.Schedules))
	}

	// Verify Main Production Job.
	mainRes := res.Schedules[0]
	if mainRes.ScheduleKey != "main" || mainRes.ScheduleCron != "15 3 * * 0" || mainRes.Compression != "zstd" || mainRes.ContainerMode != "stop_all" || !mainRes.VerifyBackup || mainRes.ScheduleLocked {
		t.Fatalf("unexpected main schedule translation: %+v", mainRes)
	}
	mainJob, err := database.GetJob(mainRes.ProductionJobID)
	if err != nil {
		t.Fatalf("GetJob(main): %v", err)
	}
	if mainJob.Enabled || mainJob.ScheduleLocked || mainJob.IsProductionLocked() {
		t.Fatalf("main production job must start disabled and unlocked: %+v", mainJob)
	}
	if mainJob.JobKind != db.JobKindStandard || mainJob.MigrationSessionID != sess.ID {
		t.Fatalf("unexpected main job kind/session: kind=%q sess=%d", mainJob.JobKind, mainJob.MigrationSessionID)
	}
	if mainJob.KeepDaily != 7 || mainJob.KeepWeekly != 4 || mainJob.KeepMonthly != 6 || mainJob.KeepYearly != 1 {
		t.Fatalf("unexpected GFS retention: %+v", mainJob)
	}

	// Verify items order, exclusions, no_stop, appdata_only, and Stale Item preservation.
	items, err := database.GetJobItems(mainJob.ID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items (mosquitto, mariadb, retired-app), got %d: %+v", len(items), items)
	}
	if items[0].ItemName != "mosquitto" || items[1].ItemName != "mariadb" || items[2].ItemName != "retired-app" {
		t.Fatalf("unexpected item order: %+v", items)
	}
	if items[0].MissingSince != nil || items[1].MissingSince != nil {
		t.Fatalf("live containers should not be stale")
	}
	if items[2].MissingSince == nil || *items[2].MissingSince == "" {
		t.Fatalf("missing container retired-app must be preserved with MissingSince set")
	}

	mosqSettings, err := items[0].ParsedSettings()
	if err != nil {
		t.Fatalf("ParsedSettings: %v", err)
	}
	if mosqSettings["no_stop"] != true {
		t.Fatalf("expected mosquitto no_stop=true, got %+v", mosqSettings)
	}
	if mosqSettings["appdata_only"] != false {
		t.Fatalf("expected mosquitto appdata_only=false (backupExtVolumes=yes), got %+v", mosqSettings)
	}
	exclRaw, _ := mosqSettings["exclude_paths"].([]any)
	if len(exclRaw) != 3 {
		t.Fatalf("expected 3 merged exclusions for mosquitto, got %+v", exclRaw)
	}

	// Verify Extra Production Job.
	extraRes := res.Schedules[1]
	if extraRes.ScheduleKey != "extra" || extraRes.ScheduleCron != "30 2 * * *" || extraRes.Compression != "gzip" || extraRes.ContainerMode != "one_by_one" {
		t.Fatalf("unexpected extra schedule translation: %+v", extraRes)
	}
	extraJob, err := database.GetJob(extraRes.ProductionJobID)
	if err != nil {
		t.Fatalf("GetJob(extra): %v", err)
	}
	if extraJob.RetentionDays != 14 || extraJob.RetentionCount != 0 {
		t.Fatalf("unexpected extra age retention: days=%d count=%d", extraJob.RetentionDays, extraJob.RetentionCount)
	}
	extraItems, err := database.GetJobItems(extraJob.ID)
	if err != nil {
		t.Fatalf("GetJobItems(extra): %v", err)
	}
	if len(extraItems) != 1 || extraItems[0].ItemName != "mariadb" {
		t.Fatalf("expected extra schedule to contain only mariadb, got %+v", extraItems)
	}

	// Verify Production Destinations are writable and distinct from legacy sources.
	mainDest, err := database.GetStorageDestination(mainJob.StorageDestID)
	if err != nil || mainDest.ReadOnly || mainDest.MigrationSource != "" {
		t.Fatalf("expected writable Vault-owned production destination, got %+v err=%v", mainDest, err)
	}

	// Session should be needs_review because retired-app produced a stale_items review.
	if res.Session.Status != migration.SessionStatusNeedsReview {
		t.Fatalf("expected session status needs_review, got %q", res.Session.Status)
	}
}

func TestReconstructProductionJobs_MandatoryReviewsAndScriptRedaction(t *testing.T) {
	secretScriptPath := "/boot/config/super-secret-token-12345.sh"
	cfg := map[string]any{
		"settingsVersion":        3,
		"backupMethod":           "flashOnly",
		"snapshotMode":           "yes",
		"compression":            "no",
		"backupFrequency":        "custom",
		"backupFrequencyCustom":  "0 4 * * * ID=ab_main FREQ=1d",
		"retentionMode":          "age",
		"deleteBackupsOlderThan": 14,
		"keepMinBackups":         3,
		"notification":           "warning",
		"successLogWanted":       "yes",
		"updateLogWanted":        "yes",
		"flashBackup":            "yes",
		"flashBackupCopy":        "/mnt/user/flash-copy",
		"backupVMMeta":           "yes",
		"includeFiles":           []string{"/mnt/user/extra"},
		"ignoreExclusionCase":    "yes",
		"preRunScript":           secretScriptPath,
		"postBackupScript":       "/boot/config/another-secret.sh",
		"defaults": map[string]any{
			"updateContainer":    "yes",
			"skipBackup":         "yes",
			"ignoreBackupErrors": "yes",
		},
	}

	_, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{})

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", DestinationPath: filepath.Join(root, "vault-out")},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}

	// dcron custom cron must be left blank!
	if res.Schedules[0].ScheduleCron != "" {
		t.Fatalf("expected blank schedule for dcron syntax, got %q", res.Schedules[0].ScheduleCron)
	}
	if res.Schedules[0].Compression != "none" {
		t.Fatalf("expected compression none, got %q", res.Schedules[0].Compression)
	}

	categories := make(map[string]migration.ReviewView)
	for _, r := range res.Session.Reviews {
		categories[r.Category] = r
		// Security invariant: script path / secrets must NEVER appear in any review!
		if strings.Contains(r.Title, secretScriptPath) || strings.Contains(r.Description, secretScriptPath) || strings.Contains(r.Description, "another-secret") {
			t.Fatalf("SECURITY VIOLATION: script path leaked into review: %+v", r)
		}
	}

	wantCategories := []string{
		"schedule",
		"retention",
		"backup_method",
		"snapshots",
		"update_after_backup",
		"scripts",
		"notifications",
		"flash_backup_copy",
		"skip_backup",
		"ignore_errors",
		"exclusions",
		"extra_targets",
	}
	for _, cat := range wantCategories {
		if _, ok := categories[cat]; !ok {
			t.Errorf("expected mandatory review category %q, got categories: %v", cat, categories)
		}
	}
	if !strings.Contains(categories["scripts"].Description, "preRunScript") || !strings.Contains(categories["scripts"].Description, "postBackupScript") {
		t.Fatalf("expected scripts review to list hook slot names only, got: %s", categories["scripts"].Description)
	}
}

func TestReconstructProductionJobs_ConflictsAndUntouchedExistingRecords(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":           3,
		"backupFrequency":           "monthly",
		"backupFrequencyDayOfMonth": 15,
		"backupFrequencyHour":       4,
		"backupFrequencyMinute":     0,
		"compression":               "yes",
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{})

	// Pre-create an existing Vault Job, an existing writable Destination, and a read-only legacy Destination.
	existingDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Vault AppData Backups",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "existing-dest") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Legacy ReadOnly",
		Type:            "local",
		Config:          `{"path":"` + filepath.Join(root, "legacy-main") + `"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}
	existingJobID, err := database.CreateJob(db.Job{
		Name:          "AppData Backup",
		Description:   "Original user job",
		Enabled:       true,
		Schedule:      "0 1 * * *",
		StorageDestID: existingDestID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A Destination that cannot store containers is refused before any change.
	bareID, err := database.CreateStorageDestination(db.StorageDestination{Name: "Bare", Type: "nothing", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{ScheduleKey: "main", ProductionJobName: "Bare job", DestinationID: bareID}},
	})
	if !errors.Is(err, migration.ErrInvalidInput) || !strings.Contains(err.Error(), "do not support being the Primary Destination") {
		t.Fatalf("unsupported destination: %v", err)
	}

	// 1. Colliding Job name + Destination name must fail with ConflictError and leave existing records untouched.
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:     "main",
				DestinationPath: filepath.Join(root, "vault-prod"),
			},
		},
	})
	var conflictErr *migration.ConflictError
	if !errors.As(err, &conflictErr) || !errors.Is(err, migration.ErrConflict) {
		t.Fatalf("expected ConflictError, got %v", err)
	}
	if len(conflictErr.Conflicts) < 2 {
		t.Fatalf("expected job + dest conflicts, got %+v", conflictErr.Conflicts)
	}

	// Confirm existing Job was not modified.
	origJob, _ := database.GetJob(existingJobID)
	if origJob.Description != "Original user job" || !origJob.Enabled {
		t.Fatalf("existing job was modified: %+v", origJob)
	}

	// 2. Pointing Production Job at read-only legacy destination must be rejected.
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Backup Migrated",
				DestinationID:     legacyDestID,
			},
		},
	})
	if !errors.Is(err, migration.ErrConflict) {
		t.Fatalf("expected ErrConflict for read-only legacy dest, got %v", err)
	}

	// 3. Pointing Production Job at a path overlapping legacy source_root must be rejected.
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Backup Migrated",
				DestinationName:   "Vault New Dest",
				DestinationPath:   filepath.Join(root, "legacy-main", "sub"),
			},
		},
	})
	if !errors.Is(err, migration.ErrConflict) {
		t.Fatalf("expected ErrConflict for overlapping legacy path, got %v", err)
	}

	// 4. Resolving conflicts by renaming Job and reusing existing writable Destination succeeds.
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				ProductionJobName: "AppData Backup Migrated",
				DestinationID:     existingDestID,
			},
		},
	})
	if err != nil {
		t.Fatalf("expected conflict-free reconstruction to succeed, got %v", err)
	}
	if res.Schedules[0].ScheduleCron != "0 4 15 * *" {
		t.Fatalf("expected monthly cron '0 4 15 * *', got %q", res.Schedules[0].ScheduleCron)
	}
}

func TestResolveReview_TransitionsAndIdempotentRerun(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"snapshotMode":    "yes",
		"notification":    "error",
		"preRunScript":    "/boot/config/hook.sh",
	}
	_, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{})

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", DestinationPath: filepath.Join(root, "vault-prod")},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	if len(res.Session.Reviews) != 3 {
		t.Fatalf("expected 3 reviews, got %d", len(res.Session.Reviews))
	}
	if res.Session.Status != migration.SessionStatusNeedsReview {
		t.Fatalf("expected needs_review, got %q", res.Session.Status)
	}

	// Invalid resolution rejected.
	if _, err := svc.ResolveReview(context.Background(), sess.ID, res.Session.Reviews[0].ID, migration.ResolveReviewRequest{Resolution: "ignore"}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for bad resolution, got %v", err)
	}
	// Unknown review rejected.
	if _, err := svc.ResolveReview(context.Background(), sess.ID, 99999, migration.ResolveReviewRequest{Resolution: "accepted"}); !errors.Is(err, migration.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown review, got %v", err)
	}

	// Resolve first review as accepted.
	v1, err := svc.ResolveReview(context.Background(), sess.ID, res.Session.Reviews[0].ID, migration.ResolveReviewRequest{Resolution: "accepted"})
	if err != nil {
		t.Fatalf("ResolveReview[0]: %v", err)
	}
	if v1.Status != migration.SessionStatusNeedsReview || v1.Schedules[0].ReviewStatus != migration.ReviewStatusPending {
		t.Fatalf("expected still pending after 1/3 reviews, got status=%q sched=%q", v1.Status, v1.Schedules[0].ReviewStatus)
	}

	// Idempotent re-run must reuse the same Production Job & Destination and preserve the accepted resolution.
	res2, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{})
	if err != nil {
		t.Fatalf("idempotent ReconstructProductionJobs: %v", err)
	}
	if res2.Schedules[0].ProductionJobID != res.Schedules[0].ProductionJobID || res2.Schedules[0].ProductionDestID != res.Schedules[0].ProductionDestID {
		t.Fatalf("idempotent re-run created duplicates: before=%+v after=%+v", res.Schedules[0], res2.Schedules[0])
	}
	if res2.Session.Reviews[0].Resolution != migration.ReviewResolutionAccepted {
		t.Fatalf("idempotent re-run lost review decision: %+v", res2.Session.Reviews[0])
	}

	// Resolve remaining two reviews with replaced & removed -> transitions to ready_for_backup.
	if _, err := svc.ResolveReview(context.Background(), sess.ID, res.Session.Reviews[1].ID, migration.ResolveReviewRequest{Resolution: "replaced"}); err != nil {
		t.Fatalf("ResolveReview[1]: %v", err)
	}
	vFinal, err := svc.ResolveReview(context.Background(), sess.ID, res.Session.Reviews[2].ID, migration.ResolveReviewRequest{Resolution: "removed"})
	if err != nil {
		t.Fatalf("ResolveReview[2]: %v", err)
	}
	if vFinal.Schedules[0].ReviewStatus != migration.ReviewStatusCompleted {
		t.Fatalf("expected schedule review_status=completed, got %q", vFinal.Schedules[0].ReviewStatus)
	}
	if vFinal.Status != migration.SessionStatusReadyForBackup {
		t.Fatalf("expected session status=ready_for_backup, got %q", vFinal.Status)
	}
}

func TestScheduleLockEnforcedByJobIntake(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":       3,
		"backupFrequency":       "daily",
		"backupFrequencyHour":   2,
		"backupFrequencyMinute": 0,
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{})

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", DestinationPath: filepath.Join(root, "vault-prod")},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}

	prodJob, err := database.GetJob(res.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatal(err)
	}
	intake := jobintake.New(database, nil, nil, nil, nil)

	// 1. Newly migrated Production Job starts disabled and unlocked and can be
	// enabled directly via Job Intake without ErrScheduleLocked (#807).
	if prodJob.Enabled || prodJob.ScheduleLocked || prodJob.IsProductionLocked() {
		t.Fatalf("newly migrated job must start disabled and unlocked: %+v", prodJob)
	}
	prodJob.Enabled = true
	saved, _, err := intake.Update(prodJob.ID, prodJob, nil)
	if err != nil {
		t.Fatalf("expected enabling unlocked migrated job to succeed, got %v", err)
	}
	if !saved.Enabled || saved.ScheduleLocked || saved.JobKind != db.JobKindStandard {
		t.Fatalf("ordinary edit must preserve unlocked state and job_kind: %+v", saved)
	}

	// 2. Disabling again also succeeds cleanly.
	saved.Enabled = false
	saved.Description = "Updated while disabled"
	disabled, _, err := intake.Update(saved.ID, saved, nil)
	if err != nil {
		t.Fatalf("disabled edit should succeed: %v", err)
	}
	if disabled.Enabled || disabled.ScheduleLocked || disabled.JobKind != db.JobKindStandard {
		t.Fatalf("unexpected disabled job state: %+v", disabled)
	}
}

func TestReconstructProductionJobs_ContainerListerErrorAndValidCustomCron(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":       3,
		"backupFrequency":       "custom",
		"backupFrequencyCustom": "30 4 * * 1-5",
		"containerOrder":        []string{"plex"},
	}
	_, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{err: errors.New("docker unavailable")})

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", DestinationPath: filepath.Join(root, "vault-prod")},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	if res.Schedules[0].ScheduleCron != "30 4 * * 1-5" {
		t.Fatalf("expected valid standard 5-field custom cron preserved, got %q", res.Schedules[0].ScheduleCron)
	}
	foundDiscoveryReview := false
	for _, r := range res.Session.Reviews {
		if r.ReviewKey == "container_discovery_unavailable" {
			foundDiscoveryReview = true
		}
	}
	if !foundDiscoveryReview {
		t.Fatalf("expected container_discovery_unavailable review when lister fails, got %+v", res.Session.Reviews)
	}
}

func TestReconstructProductionJobs_EdgeCasesAndValidation(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion":      3,
		"backupFrequency":      "hourly-unsupported",
		"retentionMode":        "custom-unsupported",
		"compression":          "lz4-unsupported",
		"backupMethod":         "weird-unsupported",
		"extraSchedule":        "yes",
		"extraFrequency":       "daily",
		"extraFrequencyHour":   99,
		"extraFrequencyMinute": -5,
		"containerSettings": map[string]any{
			"app1": map[string]any{
				"updateContainer": "yes",
			},
		},
	}
	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "app1", ID: "id1"}},
	})

	// Cancelled context on Reconstruct and ResolveReview.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.ReconstructProductionJobs(cancelCtx, sess.ID, migration.ReconstructRequest{}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}
	if _, err := svc.ResolveReview(cancelCtx, sess.ID, 1, migration.ResolveReviewRequest{Resolution: "accepted"}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}

	// Unknown session ID.
	if _, err := svc.ReconstructProductionJobs(context.Background(), 99999, migration.ReconstructRequest{}); !errors.Is(err, migration.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := svc.ResolveReview(context.Background(), 99999, 1, migration.ResolveReviewRequest{Resolution: "accepted"}); !errors.Is(err, migration.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Existing writable destination that overlaps legacy root must be rejected via DestinationID.
	overlapDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Overlap Writable",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "legacy-main") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", ProductionJobName: "Same Name", DestinationID: overlapDestID},
			{ScheduleKey: "extra", ProductionJobName: "Same Name", DestinationID: 88888},
		},
	})
	var ce *migration.ConflictError
	if !errors.As(err, &ce) || ce.Error() == "" {
		t.Fatalf("expected ConflictError with message, got %v", err)
	}
	if (&migration.ConflictError{}).Error() != migration.ErrConflict.Error() {
		t.Fatalf("expected empty ConflictError to fall back to ErrConflict message")
	}

	// Non-local destination missing config + invalid relative path + same dest name with different paths.
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", ProductionJobName: "Job A", DestinationName: "SharedName", DestinationType: "s3"},
			{ScheduleKey: "extra", ProductionJobName: "Job B", DestinationName: "SharedName", DestinationPath: "relative/../bad"},
		},
	})
	if !errors.Is(err, migration.ErrConflict) {
		t.Fatalf("expected ErrConflict for invalid dest configs, got %v", err)
	}

	// Omitting destination selection must be rejected with ErrInvalidInput.
	if _, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when destination omitted, got %v", err)
	}

	// Explicit destination paths succeed cleanly for both main and extra.
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", DestinationPath: filepath.Join(root, "vault-main-out")},
			{ScheduleKey: "extra", DestinationPath: filepath.Join(root, "vault-extra-out")},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs with explicit paths failed: %v", err)
	}
	if len(res.Schedules) != 2 {
		t.Fatalf("expected 2 schedules, got %d", len(res.Schedules))
	}
	// Extra schedule clamped hour=99->23, min=-5->0 -> "0 23 * * *"
	if res.Schedules[1].ScheduleCron != "0 23 * * *" {
		t.Fatalf("expected clamped daily cron '0 23 * * *', got %q", res.Schedules[1].ScheduleCron)
	}
}

func TestReconstructProductionJobs_PreservesCustomDestinationWhenPathOmittedAndProtectsSharedDest(t *testing.T) {
	root := t.TempDir()
	database, err := db.Open(filepath.Join(root, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	legacyDst := filepath.Join(root, "legacy-backups")
	customProdDst := filepath.Join(root, "custom-vault-prod")
	newProdDst := filepath.Join(root, "other-vault-prod")
	if err := os.MkdirAll(legacyDst, 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"settingsVersion": 3,
		"destination":     legacyDst,
		"backupMethod":    "oneAfterTheOther",
		"backupFrequency": "daily",
		"containerOrder":  []string{"plex"},
	})
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	reloads := 0
	svc := migration.NewService(database,
		migration.WithPluginCandidates([]migration.PluginCandidate{
			{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
		}),
		migration.WithContainerLister(fakeContainerLister{containers: []migration.ContainerInfo{{ID: "c1", Name: "plex", State: "running"}}}),
		migration.WithScheduleReloader(func() error {
			reloads++
			return nil
		}),
	)

	ctx := context.Background()
	sess, err := svc.Discover(ctx, migration.DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// 1. Initial reconstruction with a custom destination path.
	res1, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "AppData Prod",
			DestinationName:   "Custom Vault Dest",
			DestinationPath:   customProdDst,
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(1): %v", err)
	}
	destID := res1.Schedules[0].ProductionDestID
	jobID := res1.Schedules[0].ProductionJobID

	// 2. Reopen settings and click "Update Production Jobs": sends existing destination_name
	// with blank destination_path. Must preserve customProdDst verbatim!
	res2, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "AppData Prod",
			DestinationName:   "Custom Vault Dest",
			DestinationPath:   "",
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(2): %v", err)
	}
	if res2.Schedules[0].ProductionDestID != destID {
		t.Fatalf("expected reused destID %d, got %d", destID, res2.Schedules[0].ProductionDestID)
	}
	dest, err := database.GetStorageDestination(destID)
	if err != nil {
		t.Fatalf("GetStorageDestination: %v", err)
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		t.Fatalf("unmarshal dest config: %v", err)
	}
	if cfg["path"] != customProdDst {
		t.Fatalf("expected custom destination path %q to be preserved, got %q", customProdDst, cfg["path"])
	}

	// 3. Another Vault Job shares the same destination -> attempting to mutate its path must conflict.
	if _, err := database.CreateJob(db.Job{
		Name:          "Unrelated Shared Dest Job",
		Enabled:       true,
		Schedule:      "0 2 * * *",
		StorageDestID: destID,
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	_, err = svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "AppData Prod",
			DestinationName:   "Custom Vault Dest",
			DestinationPath:   newProdDst,
		}},
	})
	if !errors.Is(err, migration.ErrConflict) {
		t.Fatalf("expected ErrConflict when mutating shared destination, got %v", err)
	}
	destAfter, err := database.GetStorageDestination(destID)
	if err != nil {
		t.Fatalf("GetStorageDestination after conflict: %v", err)
	}
	if destAfter.Config != dest.Config {
		t.Fatalf("shared destination config was mutated despite conflict: got %q, want %q", destAfter.Config, dest.Config)
	}

	// 4. Re-running ReconstructProductionJobs with empty {} disables the job,
	// keeps it unlocked, and reloads the scheduler.
	job, err := database.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	job.Enabled = true
	if err := database.UpdateJob(job); err != nil {
		t.Fatalf("UpdateJob enable: %v", err)
	}

	reloadsBefore := reloads
	if _, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{}); err != nil {
		t.Fatalf("ReconstructProductionJobs({}): %v", err)
	}
	if reloads != reloadsBefore+1 {
		t.Fatalf("expected schedReload called on empty ReconstructRequest, before=%d after=%d", reloadsBefore, reloads)
	}
	reconstructed, err := database.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob after reconstruct: %v", err)
	}
	if reconstructed.ScheduleLocked || reconstructed.Enabled {
		t.Fatalf("expected job disabled and unlocked, got ScheduleLocked=%v Enabled=%v", reconstructed.ScheduleLocked, reconstructed.Enabled)
	}
}

func TestReconstructProductionJobs_IncludeFilesEdgeCasesAndInvalidSelectionKeys(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"frequencyHour":   3,
		"frequencyMinute": 0,
		"flashBackup":     "yes",
		"includeFiles": []string{
			"",
			"relative/not-abs",
			"/boot/config",
			"/mnt/user/alpha/configs",
			"/mnt/user/beta/configs",
			"/mnt/user/gamma/beta/configs",
		},
		"containerOrder": []string{"plex"},
		"containerSettings": map[string]any{
			"plex": map[string]any{"skip": "no"},
		},
	}

	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "c-plex"}},
	})

	// Unknown selected_item_keys must return ErrInvalidInput.
	unknownKeys := []string{"container:does-not-exist"}
	_, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:      "main",
			DestinationPath:  filepath.Join(root, "vault-out"),
			SelectedItemKeys: &unknownKeys,
		}},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unknown selected_item_keys, got %v", err)
	}

	// Default reconstruct includes Flash Drive + all 3 disambiguated folder names + plex.
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:     "main",
			DestinationPath: filepath.Join(root, "vault-out"),
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}

	items, err := database.GetJobItems(res.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	names := make([]string, 0, len(items))
	for _, it := range items {
		names = append(names, it.ItemType+":"+it.ItemName)
	}
	wantNames := []string{
		"container:plex",
		"folder:Flash Drive",
		"folder:configs",
		"folder:beta-configs",
		"folder:configs-2",
	}
	if len(names) != len(wantNames) {
		t.Fatalf("items = %v, want %v", names, wantNames)
	}
	for i := range wantNames {
		if names[i] != wantNames[i] {
			t.Fatalf("item[%d] = %q, want %q (all=%v)", i, names[i], wantNames[i], names)
		}
	}
}

func TestReconstructProductionJobs_FolderOverlappingTargetDestinationIsSkippedWithNote(t *testing.T) {
	root := t.TempDir()
	vaultDest := filepath.Join(root, "vault-dest")
	overlapChild := filepath.Join(vaultDest, "nested")
	safeFolder := filepath.Join(root, "safe-data")
	for _, d := range []string{vaultDest, overlapChild, safeFolder} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"frequencyHour":   3,
		"frequencyMinute": 0,
		"includeFiles": []string{
			vaultDest,
			overlapChild,
			safeFolder,
		},
		"containerOrder": []string{"plex"},
		"containerSettings": map[string]any{
			"plex": map[string]any{"skip": "no"},
		},
	}

	database, svc, sess, _ := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "c-plex"}},
	})

	// Test with an existing writable local Destination chosen by DestinationID.
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Existing Local Vault Dest",
		Type:   "local",
		Config: `{"path":"` + vaultDest + `"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}

	// Reject when the only selected item overlaps the chosen local Destination.
	onlyOverlap := []string{"folder:" + overlapChild}
	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "Overlap Only Job",
			DestinationID:     destID,
			SelectedItemKeys:  &onlyOverlap,
		}},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when only selected folder overlaps target destination, got %v", err)
	}

	// Create Job with mixed items: overlapping folders are skipped with advisory note, safe items kept.
	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "Safe Converted Job",
			DestinationID:     destID,
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}

	items, err := database.GetJobItems(res.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	for _, it := range items {
		if it.ItemType == "folder" && (it.ItemID == vaultDest || it.ItemID == overlapChild) {
			t.Fatalf("overlapping folder %q must not be added to Job", it.ItemID)
		}
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items (plex + safe-data), got %d: %+v", len(items), items)
	}

	foundNote := false
	for _, note := range res.Schedules[0].Notes {
		if note.Key == "skipped_include_paths" && strings.Contains(note.Description, vaultDest) {
			foundNote = true
			break
		}
	}
	if !foundNote {
		t.Fatalf("expected skipped_include_paths advisory note mentioning %q, got %+v", vaultDest, res.Schedules[0].Notes)
	}

	// Also verify append_existing skips folders overlapping the target Job's local Destination.
	appendJob, _, err := database.CreateJobWithItems(context.Background(), db.Job{
		Name:          "Append Target Local Dest",
		StorageDestID: destID,
		JobKind:       db.JobKindStandard,
	}, []db.JobItem{{ItemType: "container", ItemName: "existing-app", ItemID: "c-exist"}}, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems: %v", err)
	}
	appendRes, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey: "main",
			Mode:        migration.ReconstructModeAppendExisting,
			TargetJobID: appendJob.ID,
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(append_existing): %v", err)
	}
	appendedItems, err := database.GetJobItems(appendJob.ID)
	if err != nil {
		t.Fatalf("GetJobItems(appendJob): %v", err)
	}
	for _, it := range appendedItems {
		if it.ItemType == "folder" && (it.ItemID == vaultDest || it.ItemID == overlapChild) {
			t.Fatalf("append_existing must not add overlapping folder %q", it.ItemID)
		}
	}
	foundAppendNote := false
	for _, note := range appendRes.Schedules[0].Notes {
		if note.Key == "skipped_include_paths" && strings.Contains(note.Description, vaultDest) {
			foundAppendNote = true
			break
		}
	}
	if !foundAppendNote {
		t.Fatalf("expected skipped_include_paths advisory note on append_existing, got %+v", appendRes.Schedules[0].Notes)
	}
}

func TestReconstructProductionJobs_UniqueItemNamesAcrossTypesAndSeparatorSafe(t *testing.T) {
	cfg := map[string]any{
		"settingsVersion": 3,
		"backupFrequency": "daily",
		"frequencyHour":   3,
		"frequencyMinute": 0,
		"includeFiles": []string{
			"/mnt/user/plex",
			"/mnt/user/alpha/configs",
			"/mnt/user/beta/configs",
			"/mnt/user/gamma/beta/configs",
		},
		"containerOrder": []string{"plex"},
		"containerSettings": map[string]any{
			"plex": map[string]any{"skip": "no"},
		},
	}

	database, svc, sess, root := setupSessionFromConfig(t, cfg, fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "c-plex"}},
	})

	res, err := svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "Unique Names Job",
			DestinationPath:   filepath.Join(root, "vault-out"),
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}

	items, err := database.GetJobItems(res.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatalf("GetJobItems: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("expected 5 items (1 container + 4 folders), got %d: %+v", len(items), items)
	}

	seenLower := make(map[string]db.JobItem, len(items))
	for _, it := range items {
		lower := strings.ToLower(it.ItemName)
		if prev, dup := seenLower[lower]; dup {
			t.Fatalf("duplicate ItemName %q across items %+v and %+v", it.ItemName, prev, it)
		}
		seenLower[lower] = it
		if it.ItemType == "folder" {
			if strings.ContainsAny(it.ItemName, `/\`) {
				t.Fatalf("folder ItemName %q must not contain path separators", it.ItemName)
			}
			if _, err := safepath.NormalizeComponent(it.ItemName); err != nil {
				t.Fatalf("folder ItemName %q failed safepath.NormalizeComponent: %v", it.ItemName, err)
			}
		}
	}

	// Verify append_existing also avoids ItemName collisions with existing Job items of any type.
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Append Unique Dest",
		Type:   "local",
		Config: `{"path":"` + filepath.Join(root, "vault-append-out") + `"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	existingJob, _, err := database.CreateJobWithItems(context.Background(), db.Job{
		Name:          "Existing With Configs Container",
		StorageDestID: destID,
		JobKind:       db.JobKindStandard,
	}, []db.JobItem{
		{ItemType: "container", ItemName: "configs", ItemID: "c-configs"},
	}, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems: %v", err)
	}

	_, err = svc.ReconstructProductionJobs(context.Background(), sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{{
			ScheduleKey: "main",
			Mode:        migration.ReconstructModeAppendExisting,
			TargetJobID: existingJob.ID,
		}},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs(append_existing): %v", err)
	}
	appendedItems, err := database.GetJobItems(existingJob.ID)
	if err != nil {
		t.Fatalf("GetJobItems(existingJob): %v", err)
	}
	seenAppend := make(map[string]db.JobItem, len(appendedItems))
	for _, it := range appendedItems {
		lower := strings.ToLower(it.ItemName)
		if prev, dup := seenAppend[lower]; dup {
			t.Fatalf("duplicate ItemName %q after append across %+v and %+v", it.ItemName, prev, it)
		}
		seenAppend[lower] = it
		if it.ItemType == "folder" {
			if _, err := safepath.NormalizeComponent(it.ItemName); err != nil {
				t.Fatalf("appended folder ItemName %q failed safepath.NormalizeComponent: %v", it.ItemName, err)
			}
		}
	}
}

func TestGetSession_FolderOnlyBlankSettingsSummaryHydratesFallbackAndInfersContainers(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	database, err := db.Open(filepath.Join(root, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// Simulate an older DB row for a folder-only session with blank SettingsSummaryJSON.
	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "folder-only-legacy-row",
		SourceKind:     migration.SourceKindManual,
		ConfigPath:     "",
		Status:         migration.SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSession: %v", err)
	}
	sourceRoot := filepath.Join(root, "appdata-backups")
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           sess.ID,
		ScheduleKey:         "main",
		SourceRoot:          sourceRoot,
		Label:               "Manual backup source",
		SettingsSummaryJSON: "",
	}); err != nil {
		t.Fatalf("UpsertMigrationSchedule: %v", err)
	}
	set, err := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     "ab_20260401_030000",
		SetPath:     filepath.Join(sourceRoot, "ab_20260401_030000"),
		SetState:    migration.SetStateOK,
		Available:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMigrationSet: %v", err)
	}
	for _, cname := range []string{"plex", "old-app"} {
		if _, err := database.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
			SetID:         set.ID,
			SessionID:     sess.ID,
			ArtifactName:  cname + ".tar.zst",
			ArtifactType:  migration.ArtifactTypeContainerArchive,
			ContainerName: cname,
			Compression:   "zstd",
			Available:     true,
			Supported:     true,
		}); err != nil {
			t.Fatalf("UpsertMigrationArtifact(%s): %v", cname, err)
		}
	}

	svc := migration.NewService(database, migration.WithContainerLister(fakeContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "plex", ID: "cid-plex", Image: "plexinc/pms-docker", State: "running"},
		},
	}))

	view, err := svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(view.Schedules) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(view.Schedules))
	}
	sc := view.Schedules[0]
	if sc.SettingsSummary == nil || sc.SettingsSummary.ScheduleKey != "main" || sc.SettingsSummary.Destination != sourceRoot {
		t.Fatalf("expected synthesized fallback SettingsSummary, got %+v", sc.SettingsSummary)
	}
	if len(sc.PreviewItems) != 2 {
		t.Fatalf("expected 2 inferred preview_items even with blank SettingsSummaryJSON, got %+v", sc.PreviewItems)
	}
	if len(sc.MissingContainers) != 1 || sc.MissingContainers[0] != "old-app" {
		t.Fatalf("expected missing container old-app, got %v", sc.MissingContainers)
	}
}

func newTestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestIncludeFilesRegularFileSkippedWithAdvisoryNote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := newTestDB(t)

	root := t.TempDir()
	sourceRoot := filepath.Join(root, "ab-source")
	destDir := filepath.Join(root, "vault-dest")
	validFolder := filepath.Join(root, "extra-dir")
	regularFile := filepath.Join(root, "custom.conf")
	for _, dir := range []string{sourceRoot, destDir, validFolder} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(regularFile, []byte("key=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(root, "config.json")
	cfgJSON := fmt.Sprintf(`{
		"settingsVersion": 3,
		"destination": %q,
		"includeFiles": [%q, %q],
		"containerOrder": ["plex"]
	}`, sourceRoot, validFolder, regularFile)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Writable Dest",
		Type:   "local",
		Config: fmt.Sprintf(`{"path":%q}`, destDir),
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(database, migration.WithContainerLister(fakeContainerLister{
		containers: []migration.ContainerInfo{{Name: "plex", ID: "cid-plex", State: "running"}},
	}))
	sess, err := svc.Discover(ctx, migration.DiscoverRequest{Mode: "manual", ConfigPath: cfgPath})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// PreviewItems must include validFolder and exclude regularFile.
	sc := sess.Schedules[0]
	for _, pi := range sc.PreviewItems {
		if pi.Path == regularFile {
			t.Fatalf("regular file %q must not appear in PreviewItems: %+v", regularFile, sc.PreviewItems)
		}
	}
	foundDir := false
	for _, pi := range sc.PreviewItems {
		if pi.Path == validFolder {
			foundDir = true
		}
	}
	if !foundDir {
		t.Fatalf("expected directory %q in PreviewItems, got %+v", validFolder, sc.PreviewItems)
	}

	// Advisory note must explain that regular files cannot be backed up as folders.
	foundNote := false
	for _, note := range sc.Notes {
		if note.Key == "skipped_include_paths" && strings.Contains(note.Description, "regular files cannot be backed up as folders") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("expected skipped_include_paths advisory note for regular file, got %+v", sc.Notes)
	}

	// Reconstruct must also skip regularFile and only create validFolder.
	res, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{ScheduleKey: "main", Mode: migration.ReconstructModeCreateNew, DestinationID: destID},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	items, err := database.GetJobItemsContext(ctx, res.Schedules[0].ProductionJobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if strings.Contains(it.Settings, regularFile) {
			t.Fatalf("regular file %q must not be persisted as a folder JobItem: %+v", regularFile, it)
		}
	}
}

func TestReconstructPreValidatesAllSchedulesAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := newTestDB(t)

	root := t.TempDir()
	mainSource := filepath.Join(root, "main-src")
	extraSource := filepath.Join(root, "extra-src")
	destDir := filepath.Join(root, "vault-dest")
	for _, dir := range []string{mainSource, extraSource, destDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "test:two-schedule-atomic",
		SourceKind:     migration.SourceKindAppdataBackup,
		ConfigPath:     filepath.Join(root, "config.json"),
		Status:         migration.SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainSummary, _ := json.Marshal(migration.ScheduleSettingsSummary{
		SettingsVersion: 3,
		ScheduleKey:     "main",
		Label:           "Main Schedule",
		Destination:     mainSource,
		ContainerOrder:  []string{"plex"},
	})
	extraSummary, _ := json.Marshal(migration.ScheduleSettingsSummary{
		SettingsVersion: 3,
		ScheduleKey:     "extra",
		Label:           "Extra Schedule",
		Destination:     extraSource,
		ExtraContainers: []string{"sonarr"},
	})
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           sess.ID,
		ScheduleKey:         "main",
		Label:               "Main Schedule",
		SourceRoot:          mainSource,
		SettingsSummaryJSON: string(mainSummary),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           sess.ID,
		ScheduleKey:         "extra",
		Label:               "Extra Schedule",
		SourceRoot:          extraSource,
		SettingsSummaryJSON: string(extraSummary),
	}); err != nil {
		t.Fatal(err)
	}

	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Writable Dest",
		Type:   "local",
		Config: fmt.Sprintf(`{"path":%q}`, destDir),
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(database, migration.WithContainerLister(fakeContainerLister{
		containers: []migration.ContainerInfo{
			{Name: "plex", ID: "cid-plex", State: "running"},
			{Name: "sonarr", ID: "cid-sonarr", State: "running"},
		},
	}))

	validKeys := []string{"container:plex"}
	emptyKeys := []string{}
	_, err = svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey:       "main",
				Mode:              migration.ReconstructModeCreateNew,
				ProductionJobName: "Main Converted Job",
				DestinationID:     destID,
				SelectedItemKeys:  &validKeys,
			},
			{
				ScheduleKey:       "extra",
				Mode:              migration.ReconstructModeCreateNew,
				ProductionJobName: "Extra Converted Job",
				DestinationID:     destID,
				SelectedItemKeys:  &emptyKeys, // fails validation
			},
		},
	})
	if !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when schedule 2 fails validation, got %v", err)
	}

	jobs, err := database.ListJobsContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected 0 jobs created when schedule 2 fails validation, got %d: %+v", len(jobs), jobs)
	}
}

func TestAppendExistingFlashDriveMatchesPresetOrPathNotLabel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := newTestDB(t)

	root := t.TempDir()
	sourceRoot := filepath.Join(root, "ab-source")
	destDir := filepath.Join(root, "vault-dest")
	for _, dir := range []string{sourceRoot, destDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Writable Dest",
		Type:   "local",
		Config: fmt.Sprintf(`{"path":%q}`, destDir),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Existing Job has a normal folder named "Flash Drive" pointing to /mnt/user/Flash Drive (NOT /boot or preset=flash).
	existingJob, _, err := database.CreateJobWithItems(ctx, db.Job{
		Name:            "Existing Job",
		Enabled:         true,
		BackupTypeChain: "full",
		StorageDestID:   destID,
		JobKind:         db.JobKindStandard,
	}, []db.JobItem{
		{
			ItemType: "folder",
			ItemName: "Flash Drive",
			ItemID:   "/mnt/user/Flash Drive",
			Settings: `{"path":"/mnt/user/Flash Drive","preset":""}`,
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "test:flash-label-collision",
		SourceKind:     migration.SourceKindAppdataBackup,
		ConfigPath:     filepath.Join(root, "config.json"),
		Status:         migration.SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	summaryJSON, _ := json.Marshal(migration.ScheduleSettingsSummary{
		SettingsVersion: 3,
		ScheduleKey:     "main",
		Label:           "Main Schedule",
		Destination:     sourceRoot,
		FlashBackup:     true,
		DefaultSkip:     true,
	})
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           sess.ID,
		ScheduleKey:         "main",
		Label:               "Main Schedule",
		SourceRoot:          sourceRoot,
		SettingsSummaryJSON: string(summaryJSON),
	}); err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(database)
	res, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey: "main",
				Mode:        migration.ReconstructModeAppendExisting,
				TargetJobID: existingJob.ID,
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	if res.Schedules[0].AddedItemCount != 1 {
		t.Fatalf("AddedItemCount = %d, want 1 (Flash Drive Backup should be disambiguated and appended, not deduped against /mnt/user/Flash Drive)", res.Schedules[0].AddedItemCount)
	}
	items, err := database.GetJobItemsContext(ctx, existingJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 folder items (normal /mnt/user/Flash Drive + disambiguated /boot flash backup), got %d: %+v", len(items), items)
	}
	if items[1].ItemName == "Flash Drive" {
		t.Errorf("expected disambiguated flash item name, got %q", items[1].ItemName)
	}
}

func TestScheduleViewPreviewItemsMarshalsAsExplicitEmptyArray(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := newTestDB(t)

	root := t.TempDir()
	sourceRoot := filepath.Join(root, "ab-empty")
	if err := os.MkdirAll(sourceRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "test:empty-preview-items",
		SourceKind:     migration.SourceKindManual,
		ConfigPath:     "",
		Status:         migration.SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		Label:       "Main Schedule",
		SourceRoot:  sourceRoot,
	}); err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(database)
	view, err := svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	raw, err := json.Marshal(view.Schedules[0])
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"preview_items":[]`) {
		t.Fatalf("expected explicit empty JSON array \"preview_items\":[], got %s", string(raw))
	}
}

func TestAppendExistingTwoSchedulesSameTargetJobDisambiguatesCollidingFolderNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	database := newTestDB(t)

	root := t.TempDir()
	destPath := filepath.Join(root, "vault-dest")
	src1 := filepath.Join(root, "ab-main")
	src2 := filepath.Join(root, "ab-extra")
	alphaConfigs := filepath.Join(root, "alpha", "configs")
	betaConfigs := filepath.Join(root, "beta", "configs")
	for _, dir := range []string{destPath, src1, src2, alphaConfigs, betaConfigs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	destCfg, _ := json.Marshal(map[string]string{"path": destPath})
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Local Vault",
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	targetJobID, err := database.CreateJob(db.Job{
		Name:            "Shared Target Job",
		StorageDestID:   destID,
		BackupTypeChain: "full",
		Compression:     "zstd",
		Encryption:      "none",
		ContainerMode:   "one_by_one",
		VMMode:          "snapshot",
		NotifyOn:        "failure",
		JobKind:         db.JobKindStandard,
	})
	if err != nil {
		t.Fatal(err)
	}

	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "test:two-append-same-target",
		SourceKind:     migration.SourceKindManual,
		ConfigPath:     filepath.Join(root, "config.json"),
		Status:         migration.SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}

	s1JSON, _ := json.Marshal(migration.ScheduleSettingsSummary{
		ScheduleKey:  "main",
		Label:        "Main Schedule",
		Destination:  src1,
		IncludeFiles: []string{alphaConfigs},
	})
	s2JSON, _ := json.Marshal(migration.ScheduleSettingsSummary{
		ScheduleKey:  "extra",
		Label:        "Extra Schedule",
		Destination:  src2,
		IncludeFiles: []string{betaConfigs},
	})
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           sess.ID,
		ScheduleKey:         "main",
		Label:               "Main Schedule",
		SourceRoot:          src1,
		SettingsSummaryJSON: string(s1JSON),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           sess.ID,
		ScheduleKey:         "extra",
		Label:               "Extra Schedule",
		SourceRoot:          src2,
		SettingsSummaryJSON: string(s2JSON),
	}); err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(database)
	res, err := svc.ReconstructProductionJobs(ctx, sess.ID, migration.ReconstructRequest{
		Schedules: []migration.ReconstructScheduleInput{
			{
				ScheduleKey: "main",
				Mode:        migration.ReconstructModeAppendExisting,
				TargetJobID: targetJobID,
			},
			{
				ScheduleKey: "extra",
				Mode:        migration.ReconstructModeAppendExisting,
				TargetJobID: targetJobID,
			},
		},
	})
	if err != nil {
		t.Fatalf("ReconstructProductionJobs: %v", err)
	}
	if len(res.Schedules) != 2 {
		t.Fatalf("expected 2 schedule results, got %d", len(res.Schedules))
	}
	if res.Schedules[0].AddedItemCount != 1 || res.Schedules[1].AddedItemCount != 1 {
		t.Fatalf("expected AddedItemCount 1 and 1, got %d and %d", res.Schedules[0].AddedItemCount, res.Schedules[1].AddedItemCount)
	}

	items, err := database.GetJobItemsContext(ctx, targetJobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("expected both folders appended (2 items), got %d: %+v", len(items), items)
	}
	if items[0].ItemName == items[1].ItemName {
		t.Fatalf("expected distinct disambiguated folder item names, both got %q", items[0].ItemName)
	}
	if items[0].ItemName != "configs" || items[1].ItemName != "beta-configs" {
		t.Errorf("expected names [configs, beta-configs], got [%q, %q]", items[0].ItemName, items[1].ItemName)
	}
}

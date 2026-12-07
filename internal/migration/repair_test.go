package migration_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/scheduler"
)

func openRepairTestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func writeTestTarGz(t *testing.T, archivePath string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create %s: %v", archivePath, err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gw.Close: %v", err)
	}
}

// seedOldAppdataImport creates DB rows matching what Vault's retired
// ScanAppdataBackups + ImportBackups path persisted.
func seedOldAppdataImport(t *testing.T, database *db.DB, destID int64, jobName, storagePath string, withSourceMeta bool) (jobID, rpID int64) {
	t.Helper()
	job, err := database.GetJobByName(jobName)
	if err != nil {
		jobID, err = database.CreateJob(db.Job{
			Name:            jobName,
			Enabled:         false,
			BackupTypeChain: "full",
			StorageDestID:   destID,
			JobKind:         db.JobKindStandard,
		})
		if err != nil {
			t.Fatalf("CreateJob(%s): %v", jobName, err)
		}
	} else {
		jobID = job.ID
	}

	runID, err := database.CreateImportedJobRun(db.JobRun{
		JobID:      jobID,
		Status:     db.JobRunStatusImported,
		BackupType: "full",
		ItemsTotal: 1,
		ItemsDone:  1,
		SizeBytes:  1024,
	}, time.Date(2026, 3, 4, 4, 0, 1, 0, time.UTC))
	if err != nil {
		t.Fatalf("CreateImportedJobRun: %v", err)
	}

	meta := map[string]any{
		"items":       1,
		"job_name":    jobName,
		"backup_type": "full",
		"imported":    true,
	}
	if withSourceMeta {
		meta["source"] = "appdata.backup"
	}
	metaBytes, _ := json.Marshal(meta)

	rpID, err = database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       jobID,
		BackupType:  "full",
		StoragePath: storagePath,
		Metadata:    string(metaBytes),
		SizeBytes:   1024,
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	return jobID, rpID
}

func TestRepair_EligibleOldImportsAndIdempotency(t *testing.T) {
	ctx := context.Background()
	database := openRepairTestDB(t)
	tmp := t.TempDir()
	backupRoot := filepath.Join(tmp, "ab-backups")
	setName := "ab_20260304_040001"
	setDir := filepath.Join(backupRoot, setName)

	writeTestTarGz(t, filepath.Join(setDir, "plex.tar.gz"), map[string]string{
		"/mnt/user/appdata/plex/Preferences.xml": "<Preferences/>",
	})
	writeTestTarGz(t, filepath.Join(setDir, "sonarr.tar.gz"), map[string]string{
		"/mnt/user/appdata/sonarr/config.xml": "<Config/>",
	})
	if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20260304.zip"), []byte("PK\x03\x04dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("Backup finished\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgBytes, _ := json.Marshal(map[string]any{
		"settingsVersion": 3,
		"destination":     backupRoot,
		"compression":     "yes",
	})
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	destCfg, _ := json.Marshal(map[string]string{"path": backupRoot})
	oldDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Old Unraid Backups",
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}

	// Simulate old importer creating 3 separate jobs and 3 separate restore points for one ab_* set.
	plexJobID, plexRPID := seedOldAppdataImport(t, database, oldDestID, "plex", setName+"/plex.tar.gz", false)
	sonarrJobID, sonarrRPID := seedOldAppdataImport(t, database, oldDestID, "sonarr", setName+"/sonarr.tar.gz", true)
	flashJobID, flashRPID := seedOldAppdataImport(t, database, oldDestID, "flash-backup", setName+"/tower-flash-backup-20260304.zip", false)

	svc := migration.NewService(database, migration.WithPluginCandidates([]migration.PluginCandidate{
		{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	// 1. Read-only scan classifies all 3 old records as eligible with stable identities.
	scan1, err := svc.ScanPreviousImports(ctx)
	if err != nil {
		t.Fatalf("ScanPreviousImports: %v", err)
	}
	if scan1.EligibleCount != 3 || scan1.AlreadyRepairedCount != 0 || scan1.AmbiguousCount != 0 {
		t.Fatalf("unexpected scan counts: %+v", scan1)
	}
	for _, rec := range scan1.Records {
		if rec.Status != migration.RepairStatusEligible {
			t.Errorf("record %d status = %q, want eligible", rec.RestorePointID, rec.Status)
		}
		if rec.SourceRoot != backupRoot || rec.SetName != setName || rec.SourceIdentity == "" {
			t.Errorf("incomplete mapping for record %d: %+v", rec.RestorePointID, rec)
		}
		if rec.ProposedLegacyJobName == "" || rec.ProposedProductionJobName == "" {
			t.Errorf("missing proposed job identities for record %d: %+v", rec.RestorePointID, rec)
		}
	}

	// 2. Apply repair: upgrades first RP in place and consolidates the 2 sibling RPs into 1 set-level Legacy RP.
	apply1, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{})
	if err != nil {
		t.Fatalf("ApplyPreviousImportRepair: %v", err)
	}
	if apply1.RepairedSets != 1 || apply1.RepairedRecords != 3 || apply1.SkippedAmbiguous != 0 {
		t.Fatalf("unexpected apply1 result: %+v", apply1)
	}
	if len(apply1.Outcomes) != 1 {
		t.Fatalf("outcomes = %d, want 1", len(apply1.Outcomes))
	}
	out := apply1.Outcomes[0]
	if out.RestorePointID != plexRPID {
		t.Errorf("canonical RestorePointID = %d, want upgraded %d", out.RestorePointID, plexRPID)
	}
	if out.ConsolidatedCount != 2 {
		t.Errorf("ConsolidatedCount = %d, want 2", out.ConsolidatedCount)
	}
	if out.ArtifactCount != 4 {
		t.Errorf("ArtifactCount = %d, want 4", out.ArtifactCount)
	}
	if len(apply1.RetiredOldJobIDs) != 3 {
		t.Errorf("RetiredOldJobIDs = %v, want all 3 old jobs (%d, %d, %d)", apply1.RetiredOldJobIDs, plexJobID, sonarrJobID, flashJobID)
	}

	// Verify canonical RP is now a proper ADR 0011 Legacy Restore Point on a read-only Legacy History Job.
	rp, err := database.GetRestorePointContext(ctx, out.RestorePointID)
	if err != nil {
		t.Fatalf("GetRestorePointContext: %v", err)
	}
	if !rp.IsLegacy() || rp.LegacySource != migration.SourceKindAppdataBackup || rp.LegacySetID != out.SetID {
		t.Fatalf("repaired RP missing legacy fields: %+v", rp)
	}
	if rp.StoragePath != setName || rp.JobID != out.LegacyJobID {
		t.Fatalf("repaired RP path/job = (%q, %d), want (%q, %d)", rp.StoragePath, rp.JobID, setName, out.LegacyJobID)
	}
	var meta migration.LegacyRestorePointMetadata
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		t.Fatalf("unmarshal repaired RP metadata: %v", err)
	}
	if !meta.LegacyHistory || meta.SetName != setName || len(meta.Artifacts) != 4 {
		t.Fatalf("unexpected repaired RP metadata: %+v", meta)
	}

	// Verify sibling per-file RPs were consolidated (no duplicates) and files on disk are untouched.
	if _, err := database.GetRestorePointContext(ctx, sonarrRPID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected sibling RP %d to be consolidated, err = %v", sonarrRPID, err)
	}
	if _, err := database.GetRestorePointContext(ctx, flashRPID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected sibling RP %d to be consolidated, err = %v", flashRPID, err)
	}
	if _, err := os.Stat(filepath.Join(setDir, "sonarr.tar.gz")); err != nil {
		t.Fatalf("legacy archive on disk must never be deleted: %v", err)
	}

	// Verify old jobs were preserved with retired note (not deleted).
	oldPlexJob, err := database.GetJob(plexJobID)
	if err != nil {
		t.Fatalf("old plex job should still exist: %v", err)
	}
	if !strings.Contains(oldPlexJob.Description, "Retired previous AppData Backup import job") {
		t.Errorf("expected retired note on old job description, got %q", oldPlexJob.Description)
	}

	// Verify Legacy History Job and its read-only destination.
	legacyJob, err := database.GetJob(out.LegacyJobID)
	if err != nil {
		t.Fatalf("GetJob(legacy): %v", err)
	}
	if !legacyJob.IsLegacyHistory() || legacyJob.Enabled || !legacyJob.ScheduleLocked {
		t.Fatalf("unexpected legacy job flags: %+v", legacyJob)
	}
	legacyDest, err := database.GetStorageDestination(legacyJob.StorageDestID)
	if err != nil {
		t.Fatalf("GetStorageDestination(legacy): %v", err)
	}
	if !legacyDest.IsReadOnlyLegacy() {
		t.Fatalf("expected read-only legacy destination, got %+v", legacyDest)
	}

	// 3. Repeated scan & repair MUST be strictly idempotent (zero duplicates).
	jobsBefore, _ := database.ListJobs()
	sessionsBefore, _ := database.ListMigrationSessions(ctx)

	scan2, err := svc.ScanPreviousImports(ctx)
	if err != nil {
		t.Fatalf("ScanPreviousImports (2nd): %v", err)
	}
	if scan2.EligibleCount != 0 || scan2.AlreadyRepairedCount != 1 || scan2.AmbiguousCount != 0 {
		t.Fatalf("expected 1 already_repaired after repair, got %+v", scan2)
	}

	apply2, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{})
	if err != nil {
		t.Fatalf("ApplyPreviousImportRepair (2nd): %v", err)
	}
	if apply2.RepairedSets != 0 || apply2.RepairedRecords != 0 || apply2.AlreadyRepaired != 1 {
		t.Fatalf("2nd repair should be a no-op, got %+v", apply2)
	}

	jobsAfter, _ := database.ListJobs()
	sessionsAfter, _ := database.ListMigrationSessions(ctx)
	if len(jobsAfter) != len(jobsBefore) || len(sessionsAfter) != len(sessionsBefore) {
		t.Fatalf("idempotency violated: jobs %d->%d, sessions %d->%d", len(jobsBefore), len(jobsAfter), len(sessionsBefore), len(sessionsAfter))
	}

	// 4. Verify ADR 0011 guards + dedicated legacy restore dispatch on repaired RP.
	// 4a. Scheduler skips Legacy History Job.
	sched := scheduler.New(database, func(int64) {})
	if err := sched.Start(); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	defer sched.Stop()
	if _, ok := sched.NextRun(legacyJob.ID); ok {
		t.Fatal("scheduler must skip repaired Legacy History Job")
	}

	// 4b. Protection summary excludes repaired Legacy History Job.
	summary, err := health.BuildSummary(ctx, database, time.Now())
	if err != nil {
		t.Fatalf("health.BuildSummary: %v", err)
	}
	if protected, ok := summary["protected_items"].(int); ok && protected != 0 {
		t.Errorf("protected_items = %d, want 0 (legacy history must not count as current protection)", protected)
	}

	// 4c. Native runner restore refuses repaired Legacy Restore Point.
	r := runner.New(database, nil, nil)
	if err := r.RestoreItem(rp, "plex", "container", t.TempDir(), ""); !errors.Is(err, runner.ErrLegacyRestoreUnsupported) {
		t.Errorf("native runner.RestoreItem err = %v, want ErrLegacyRestoreUnsupported", err)
	}

	// 4d. Dedicated legacy restore works on the repaired set's container archive!
	sessView, err := svc.GetSession(ctx, out.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	var plexArtID int64
	for _, st := range sessView.Sets {
		for _, a := range st.Artifacts {
			if a.ArtifactName == "plex.tar.gz" {
				plexArtID = a.ID
			}
		}
	}
	if plexArtID == 0 {
		t.Fatal("plex.tar.gz artifact not found in repaired session")
	}
	altTarget := filepath.Join(t.TempDir(), "restored-plex")
	restoreRes, err := svc.RestoreArtifact(ctx, out.SessionID, plexArtID, migration.RestoreArtifactRequest{
		DestinationPath: altTarget,
	})
	if err != nil {
		t.Fatalf("RestoreArtifact on repaired RP: %v", err)
	}
	if restoreRes.FilesRestored < 1 {
		t.Errorf("expected FilesRestored > 0, got %+v", restoreRes)
	}
	if _, err := os.Stat(filepath.Join(altTarget, "mnt", "user", "appdata", "plex", "Preferences.xml")); err != nil {
		t.Errorf("restored file missing: %v", err)
	}
}

func TestRepair_PartialPriorImportReusesCanonicalRP(t *testing.T) {
	ctx := context.Background()
	database := openRepairTestDB(t)
	tmp := t.TempDir()
	backupRoot := filepath.Join(tmp, "ab-backups")

	set1 := "ab_20260301_040001"
	set2 := "ab_20260302_040001"
	writeTestTarGz(t, filepath.Join(backupRoot, set1, "plex.tar.gz"), map[string]string{"a.txt": "1"})
	writeTestTarGz(t, filepath.Join(backupRoot, set2, "plex.tar.gz"), map[string]string{"a.txt": "2"})

	svc := migration.NewService(database, migration.WithPluginCandidates(nil))

	// User already discovered and imported set1 via the new guided migration.
	sess, err := svc.Discover(ctx, migration.DiscoverRequest{Mode: "manual", SourcePath: backupRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	var set1ID int64
	for _, st := range sess.Sets {
		if st.SetName == set1 {
			set1ID = st.ID
		}
	}
	imp, err := svc.ImportSets(ctx, sess.ID, migration.ImportRequest{SetIDs: []int64{set1ID}})
	if err != nil {
		t.Fatalf("ImportSets: %v", err)
	}
	canonicalSet1RPID := imp.ImportedRestorePoints[0].RestorePointID
	legacyJobID := imp.ImportedRestorePoints[0].LegacyJobID

	// Also seed old-importer records for BOTH set1 (duplicate of already imported) and set2 (not yet imported).
	destCfg, _ := json.Marshal(map[string]string{"path": backupRoot})
	oldDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Old Dest",
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, oldSet1RPID := seedOldAppdataImport(t, database, oldDestID, "plex", set1+"/plex.tar.gz", false)
	_, oldSet2RPID := seedOldAppdataImport(t, database, oldDestID, "plex", set2+"/plex.tar.gz", false)

	res, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{})
	if err != nil {
		t.Fatalf("ApplyPreviousImportRepair: %v", err)
	}
	if res.RepairedSets != 2 || res.AlreadyRepaired != 1 {
		t.Fatalf("unexpected partial repair result: %+v", res)
	}

	// Set1 should have reused canonicalSet1RPID and consolidated oldSet1RPID.
	if _, err := database.GetRestorePointContext(ctx, oldSet1RPID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected duplicate oldSet1RPID %d to be removed, err = %v", oldSet1RPID, err)
	}
	// Set2 should have upgraded oldSet2RPID into the SAME Legacy History Job.
	rp2, err := database.GetRestorePointContext(ctx, oldSet2RPID)
	if err != nil {
		t.Fatalf("GetRestorePointContext(oldSet2RPID): %v", err)
	}
	if rp2.JobID != legacyJobID || rp2.StoragePath != set2 || !rp2.IsLegacy() {
		t.Fatalf("unexpected upgraded set2 RP: %+v", rp2)
	}
	rps, _ := database.ListRestorePoints(legacyJobID)
	if len(rps) != 2 {
		t.Fatalf("expected exactly 2 legacy restore points on job %d, got %d", legacyJobID, len(rps))
	}
	_ = canonicalSet1RPID
}

func TestRepair_AmbiguousAndConflictingRecordsLeftUntouched(t *testing.T) {
	ctx := context.Background()
	database := openRepairTestDB(t)
	tmp := t.TempDir()
	backupRoot := filepath.Join(tmp, "ab-backups")
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Missing source directory on disk.
	missingCfg, _ := json.Marshal(map[string]string{"path": filepath.Join(tmp, "does-not-exist")})
	missingDestID, _ := database.CreateStorageDestination(db.StorageDestination{Name: "Missing", Type: "local", Config: string(missingCfg)})
	_, missingRPID := seedOldAppdataImport(t, database, missingDestID, "missing-job", "ab_20260304_040001/plex.tar.gz", false)

	// 2. Remote destination (SFTP).
	remoteDestID, _ := database.CreateStorageDestination(db.StorageDestination{Name: "Remote SFTP", Type: "sftp", Config: `{"host":"nas","path":"/backups"}`})
	_, remoteRPID := seedOldAppdataImport(t, database, remoteDestID, "remote-job", "ab_20260304_040001/plex.tar.gz", false)

	// 3. Mixed Vault job (has a native Vault RP + an old AppData RP on an existing local dir).
	localCfg, _ := json.Marshal(map[string]string{"path": backupRoot})
	localDestID, _ := database.CreateStorageDestination(db.StorageDestination{Name: "Local", Type: "local", Config: string(localCfg)})
	writeTestTarGz(t, filepath.Join(backupRoot, "ab_20260304_040001", "mixed.tar.gz"), map[string]string{"x": "1"})
	mixedJobID, mixedAppdataRPID := seedOldAppdataImport(t, database, localDestID, "mixed-job", "ab_20260304_040001/mixed.tar.gz", false)
	// Add a native Vault restore point to the same job.
	nativeRunID, _ := database.CreateJobRun(db.JobRun{JobID: mixedJobID, Status: "completed", BackupType: "full"})
	_, _ = database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    nativeRunID,
		JobID:       mixedJobID,
		BackupType:  "full",
		StoragePath: "mixed-job/1_2026-03-04_040001",
		Metadata:    `{"items":1}`,
	})

	// 4. Unrecognized storage_path tagged with metadata source=appdata.backup.
	_, weirdRPID := seedOldAppdataImport(t, database, localDestID, "weird-job", "not-an-ab-dir/plex.tar.gz", true)

	// 5. Missing archive file inside existing set directory.
	_, missingArchRPID := seedOldAppdataImport(t, database, localDestID, "ghost-job", "ab_20260304_040001/ghost.tar.gz", false)

	svc := migration.NewService(database, migration.WithPluginCandidates(nil))
	scan, err := svc.ScanPreviousImports(ctx)
	if err != nil {
		t.Fatalf("ScanPreviousImports: %v", err)
	}
	if scan.EligibleCount != 0 || scan.AmbiguousCount != 5 {
		t.Fatalf("expected 0 eligible and 5 ambiguous, got %+v", scan)
	}

	apply, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{})
	if err != nil {
		t.Fatalf("ApplyPreviousImportRepair: %v", err)
	}
	if apply.RepairedSets != 0 || apply.SkippedAmbiguous != 5 || len(apply.Warnings) < 5 {
		t.Fatalf("expected all 5 ambiguous skipped with warnings, got %+v", apply)
	}

	// Verify every ambiguous RP remained completely untouched!
	for _, id := range []int64{missingRPID, remoteRPID, mixedAppdataRPID, weirdRPID, missingArchRPID} {
		rp, err := database.GetRestorePointContext(ctx, id)
		if err != nil {
			t.Fatalf("ambiguous RP %d was unexpectedly removed: %v", id, err)
		}
		if rp.IsLegacy() {
			t.Errorf("ambiguous RP %d must remain untouched, got %+v", id, rp)
		}
	}
}

func TestRepair_NameConflictRequiresConfirmAndNeverModifiesExistingJob(t *testing.T) {
	ctx := context.Background()
	database := openRepairTestDB(t)
	tmp := t.TempDir()
	backupRoot := filepath.Join(tmp, "ab-backups")
	setName := "ab_20260305_040001"
	writeTestTarGz(t, filepath.Join(backupRoot, setName, "radarr.tar.gz"), map[string]string{"r": "1"})

	destCfg, _ := json.Marshal(map[string]string{"path": backupRoot})
	oldDestID, _ := database.CreateStorageDestination(db.StorageDestination{Name: "Old Local", Type: "local", Config: string(destCfg)})
	_, radarrRPID := seedOldAppdataImport(t, database, oldDestID, "radarr", setName+"/radarr.tar.gz", false)

	// Pre-create an unrelated user Job with the default proposed Legacy History Job name.
	existingJobID, err := database.CreateJob(db.Job{
		Name:            "AppData Backup (Imported)",
		Enabled:         true,
		Schedule:        "0 2 * * *",
		BackupTypeChain: "full",
		StorageDestID:   oldDestID,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	svc := migration.NewService(database, migration.WithPluginCandidates(nil))

	// Without ConfirmConflicts: must return ErrImportConflict and make ZERO DB mutations.
	conflictRes, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{ConfirmConflicts: false})
	if !errors.Is(err, migration.ErrImportConflict) {
		t.Fatalf("expected ErrImportConflict, got err=%v res=%+v", err, conflictRes)
	}
	if len(conflictRes.Conflicts) == 0 {
		t.Fatal("expected non-empty Conflicts list")
	}
	rpBefore, _ := database.GetRestorePointContext(ctx, radarrRPID)
	if rpBefore.IsLegacy() {
		t.Fatal("restore point must not be mutated when conflict is unconfirmed")
	}

	// With ConfirmConflicts: creates uniquely named Legacy History Job and leaves existing user Job untouched.
	okRes, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{ConfirmConflicts: true})
	if err != nil {
		t.Fatalf("ApplyPreviousImportRepair(ConfirmConflicts=true): %v", err)
	}
	if okRes.RepairedSets != 1 {
		t.Fatalf("expected 1 repaired set, got %+v", okRes)
	}
	existingAfter, _ := database.GetJob(existingJobID)
	if existingAfter.Name != "AppData Backup (Imported)" || !existingAfter.Enabled || existingAfter.IsLegacyHistory() {
		t.Fatalf("existing user job must never be modified: %+v", existingAfter)
	}
}

func TestRepair_SubfolderAndInvalidRecordIDAndRollbackSafety(t *testing.T) {
	ctx := context.Background()
	database := openRepairTestDB(t)
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "share")
	subRoot := filepath.Join(baseDir, "custom", "appdata")
	setName := "ab_20260306_040001"
	writeTestTarGz(t, filepath.Join(subRoot, setName, "nginx.tar.gz"), map[string]string{"n": "1"})

	destCfg, _ := json.Marshal(map[string]string{"path": baseDir})
	destID, _ := database.CreateStorageDestination(db.StorageDestination{Name: "Share", Type: "local", Config: string(destCfg)})
	_, rpID := seedOldAppdataImport(t, database, destID, "nginx", "custom/appdata/"+setName+"/nginx.tar.gz", false)

	svc := migration.NewService(database, migration.WithPluginCandidates(nil))

	// Invalid record_id returns ErrInvalidInput.
	if _, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{RecordIDs: []int64{999999}}); !errors.Is(err, migration.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unknown record_id, got %v", err)
	}

	// Cancelled context returns ErrOperationCancelled.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ScanPreviousImports(cancelledCtx); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}
	if _, err := svc.ApplyPreviousImportRepair(cancelledCtx, migration.RepairApplyRequest{}); !errors.Is(err, migration.ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled, got %v", err)
	}

	// Rollback-safe failure at DB transaction level: bogus canonical RP ID must roll back cleanly.
	_, txErr := database.RepairLegacyRestorePointSetTx(ctx, db.RepairSetTxParams{
		SessionID:             1,
		SetID:                 1,
		SetName:               setName,
		LegacyJobID:           1,
		ExistingCanonicalRPID: 999999,
		OldRestorePointIDs:    []int64{rpID},
	})
	if txErr == nil {
		t.Fatal("expected RepairLegacyRestorePointSetTx to fail for missing canonical RP")
	}
	rpStillIntact, err := database.GetRestorePointContext(ctx, rpID)
	if err != nil || rpStillIntact.IsLegacy() {
		t.Fatalf("failed tx must leave original RP intact: rp=%+v err=%v", rpStillIntact, err)
	}

	// Now apply repair targeting the specific subfolder record ID.
	res, err := svc.ApplyPreviousImportRepair(ctx, migration.RepairApplyRequest{RecordIDs: []int64{rpID}})
	if err != nil {
		t.Fatalf("ApplyPreviousImportRepair(subfolder): %v", err)
	}
	if res.RepairedSets != 1 || res.Outcomes[0].SourceRoot != subRoot {
		t.Fatalf("expected subfolder root %q, got %+v", subRoot, res)
	}
}

func TestRepair_AdditionalAmbiguityAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	database := openRepairTestDB(t)
	tmp := t.TempDir()
	backupRoot := filepath.Join(tmp, "ab-backups")
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Invalid local destination JSON / relative path.
	badCfgDestID, _ := database.CreateStorageDestination(db.StorageDestination{
		Name: "Bad Local Config", Type: "local", Config: `{"path":"relative/not-abs"}`,
	})
	seedOldAppdataImport(t, database, badCfgDestID, "bad-cfg-job", "ab_20260304_040001/plex.tar.gz", false)

	// 2. Missing set directory inside existing local destination.
	localCfg, _ := json.Marshal(map[string]string{"path": backupRoot})
	localDestID, _ := database.CreateStorageDestination(db.StorageDestination{
		Name: "Existing Local", Type: "local", Config: string(localCfg),
	})
	seedOldAppdataImport(t, database, localDestID, "missing-set-job", "ab_20260309_040001/plex.tar.gz", false)

	// 3. Conflicting set_path inside an existing Migration Session for the same sourceRoot.
	setName := "ab_20260310_040001"
	writeTestTarGz(t, filepath.Join(backupRoot, setName, "plex.tar.gz"), map[string]string{"a": "1"})
	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "appdata:existing-conflict-test",
		SourceKind:     migration.SourceKindManual,
		Status:         migration.SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SourceRoot:  backupRoot,
		Label:       "Main",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     setName,
		SetPath:     filepath.Join(tmp, "different-root", setName),
		SetState:    migration.SetStateOK,
		Available:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	seedOldAppdataImport(t, database, localDestID, "conflict-set-job", setName+"/plex.tar.gz", false)

	svc := migration.NewService(database, migration.WithPluginCandidates(nil))
	scan, err := svc.ScanPreviousImports(ctx)
	if err != nil {
		t.Fatalf("ScanPreviousImports: %v", err)
	}
	if scan.EligibleCount != 0 || scan.AmbiguousCount != 3 {
		t.Fatalf("expected 0 eligible and 3 ambiguous, got %+v", scan)
	}
}

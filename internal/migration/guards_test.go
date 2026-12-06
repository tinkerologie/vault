package migration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/scheduler"
)

func setupGuardEnv(t *testing.T) (*db.DB, *migration.Service, migration.ImportResult, string) {
	t.Helper()
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	backupDir := filepath.Join(tmp, "ab-backups")
	setDir := filepath.Join(backupDir, "ab_20260115_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(setDir, "plex.tar.gz")
	if err := os.WriteFile(archivePath, []byte("legacy-archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"settingsVersion": 3,
		"destination":     backupDir,
		"compression":     "yes",
	})
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	svc := migration.NewService(database, migration.WithPluginCandidates([]migration.PluginCandidate{
		{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))
	sess, err := svc.Discover(context.Background(), migration.DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	imp, err := svc.ImportSets(context.Background(), sess.ID, migration.ImportRequest{
		SetIDs: []int64{sess.Sets[0].ID},
	})
	if err != nil {
		t.Fatalf("ImportSets: %v", err)
	}
	return database, svc, imp, archivePath
}

func TestGuards_SchedulerSkipsLegacyHistoryJobs(t *testing.T) {
	database, _, imp, _ := setupGuardEnv(t)
	legacyJobID := imp.ImportedRestorePoints[0].LegacyJobID

	// Even if DB columns were forcibly mutated to look scheduled, Scheduler must skip it.
	job, err := database.GetJob(legacyJobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	job.Enabled = true
	job.Schedule = "0 3 * * *"
	job.VerifySchedule = "0 4 * * *"
	job.FullBackupSchedule = "0 5 * * 0"
	if err := database.UpdateJob(job); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}

	sched := scheduler.New(database, func(int64) {})
	sched.SetVerifyRunner(func(int64, string) {})
	sched.SetFullBackupRunner(func(int64) {})
	if err := sched.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sched.Stop()

	if next, ok := sched.NextRun(legacyJobID); ok {
		t.Fatalf("expected no NextRun for legacy history job, got %q", next)
	}
	if err := sched.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if next, ok := sched.NextRun(legacyJobID); ok {
		t.Fatalf("expected no NextRun for legacy history job after Reload, got %q", next)
	}
}

func TestGuards_HealthAndProtectionExcludeLegacyHistory(t *testing.T) {
	database, _, imp, _ := setupGuardEnv(t)
	legacyJobID := imp.ImportedRestorePoints[0].LegacyJobID

	// Even if a JobItem were attached to a legacy history job, it must NOT count as protected or pending.
	if _, err := database.AddJobItem(db.JobItem{
		JobID:    legacyJobID,
		ItemType: "container",
		ItemName: "plex",
		ItemID:   "plex",
	}); err != nil {
		t.Fatalf("AddJobItem: %v", err)
	}

	now := time.Now().UTC()
	summary, err := health.BuildSummary(context.Background(), database, now)
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	if got := summary["protected_items"].(int); got != 0 {
		t.Fatalf("expected protected_items=0, got %d", got)
	}
	if got := summary["total_items"].(int); got != 0 {
		t.Fatalf("expected total_items=0, got %d", got)
	}

	// Direct ProtectionClassifier check with both legacy job and legacy RP on a standard job.
	classifier := health.NewProtectionClassifier(now)
	legacyJob, _ := database.GetJob(legacyJobID)
	legacyRPs, _ := database.ListRestorePoints(legacyJobID)
	items := []db.JobItem{{ItemType: "container", ItemName: "plex"}}
	classifier.AddJob(legacyJob, items, legacyRPs)
	if classifier.IsBacked("container:plex") {
		t.Fatalf("ProtectionClassifier must not mark legacy job items as backed")
	}

	stdJob := db.Job{ID: 99, Name: "Standard", JobKind: db.JobKindStandard}
	classifier.AddJob(stdJob, items, legacyRPs)
	if classifier.IsBacked("container:plex") {
		t.Fatalf("ProtectionClassifier must not count legacy RestorePoints as current protection")
	}
}

func TestGuards_JobIntakeBlocksLegacyMutationsAndFileDeletion(t *testing.T) {
	database, _, imp, archivePath := setupGuardEnv(t)
	legacyJobID := imp.ImportedRestorePoints[0].LegacyJobID
	legacyJob, err := database.GetJob(legacyJobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}

	r := runner.New(database, nil, nil)
	intake := jobintake.New(database, r, nil, nil, nil)

	// 1. Enabling a legacy history job must be rejected.
	attempt := legacyJob
	attempt.Enabled = true
	if _, _, err := intake.Update(legacyJobID, attempt, nil); err == nil {
		t.Fatalf("expected error when enabling a legacy history job")
	}

	// 2. Adding a schedule to a legacy history job must be rejected.
	attempt = legacyJob
	attempt.Schedule = "0 3 * * *"
	if _, _, err := intake.Update(legacyJobID, attempt, nil); err == nil {
		t.Fatalf("expected error when scheduling a legacy history job")
	}

	// 3. Converting job_kind away from legacy_history must be rejected.
	attempt = legacyJob
	attempt.JobKind = db.JobKindStandard
	if _, _, err := intake.Update(legacyJobID, attempt, nil); err == nil {
		t.Fatalf("expected error when changing job_kind on legacy history job")
	}

	// 4. Creating a standard job on the read-only legacy destination must be rejected.
	if _, _, err := intake.Create(db.Job{
		Name:            "Sneaky Production Job",
		Enabled:         true,
		Schedule:        "0 2 * * *",
		BackupTypeChain: "full",
		StorageDestID:   legacyJob.StorageDestID,
	}, nil); err == nil {
		t.Fatalf("expected error when targeting read-only legacy destination from standard job")
	}

	// 5. Deleting a legacy history job with deleteFiles=true must be rejected and preserve disk files.
	if _, err := intake.Delete(legacyJobID, jobintake.DeleteOptions{DeleteFiles: true}); err == nil {
		t.Fatalf("expected error when deleting legacy history job with deleteFiles=true")
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("legacy archive file was deleted: %v", err)
	}
}

func TestGuards_ReplicationExcludesLegacyHistoryJobsAndDestinations(t *testing.T) {
	t.Setenv(replication.AllowLoopbackEnv, "1")
	database, _, imp, _ := setupGuardEnv(t)
	legacyJobID := imp.ImportedRestorePoints[0].LegacyJobID
	legacyJob, _ := database.GetJob(legacyJobID)

	// Mock remote Vault server serving one legacy_history job and one standard job with 0 RPs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "test"})
		case "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":       10,
					"name":     "Remote Legacy History",
					"job_kind": db.JobKindLegacyHistory,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Replication into read-only legacy destination must be refused.
	srcReadOnlyID, err := database.CreateReplicationSource(db.ReplicationSource{
		Name:          "Remote Peer (RO Dest)",
		Type:          "remote_vault",
		URL:           srv.URL,
		StorageDestID: legacyJob.StorageDestID,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateReplicationSource: %v", err)
	}
	syncer := replication.NewSyncer(database, nil)
	if _, err := syncer.SyncSource(srcReadOnlyID, nil); err == nil {
		t.Fatalf("expected SyncSource to refuse replicating into read-only legacy destination")
	}

	// 2. Replication into a writable local destination must skip remote legacy_history jobs.
	writableRoot := filepath.Join(t.TempDir(), "writable-dest")
	if err := os.MkdirAll(writableRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	writableCfg, _ := json.Marshal(map[string]string{"path": writableRoot})
	writableDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Writable Local Dest",
		Type:   "local",
		Config: string(writableCfg),
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	srcWritableID, err := database.CreateReplicationSource(db.ReplicationSource{
		Name:          "Remote Peer",
		Type:          "remote_vault",
		URL:           srv.URL,
		StorageDestID: writableDestID,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateReplicationSource: %v", err)
	}
	res, err := syncer.SyncSource(srcWritableID, nil)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if res.JobsSynced != 0 {
		t.Fatalf("expected 0 replicated jobs (legacy_history must be excluded), got %d", res.JobsSynced)
	}
}

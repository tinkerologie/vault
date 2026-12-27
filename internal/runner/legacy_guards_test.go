package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/retention"
	"github.com/tinkerologie/vault/internal/storage"
)

func setupLegacyRunnerFixture(t *testing.T) (*db.DB, *Runner, db.StorageDestination, db.Job, db.RestorePoint, string) {
	t.Helper()
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	srcRoot := filepath.Join(tmp, "appdata-backups")
	setDir := filepath.Join(srcRoot, "ab_20250115_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archiveFile := filepath.Join(setDir, "plex.tar.gz")
	if err := os.WriteFile(archiveFile, []byte("precious-legacy-archive"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgBytes, _ := json.Marshal(map[string]string{"path": srcRoot})
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "AppData Backup (Legacy) Source",
		Type:            "local",
		Config:          string(cfgBytes),
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	dest, err := database.GetStorageDestination(destID)
	if err != nil {
		t.Fatalf("GetStorageDestination: %v", err)
	}

	jobID, err := database.CreateJob(db.Job{
		Name:               "AppData Backup (Legacy)",
		Enabled:            false,
		BackupTypeChain:    "full",
		StorageDestID:      destID,
		JobKind:            db.JobKindLegacyHistory,
		MigrationSessionID: 1,
		ScheduleLocked:     true,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job, err := database.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}

	_, rpID, err := database.CreateLegacyRestorePoint(context.Background(), db.JobRun{
		JobID:      jobID,
		Status:     db.JobRunStatusImported,
		BackupType: "full",
		RunType:    "backup",
	}, db.RestorePoint{
		JobID:           jobID,
		BackupType:      "full",
		StoragePath:     "ab_20250115_030000",
		Metadata:        `{"source":"appdata.backup","legacy_history":true}`,
		SizeBytes:       23,
		LegacySource:    "appdata.backup",
		LegacySetID:     1,
		LegacyAvailable: true,
	}, time.Date(2025, 1, 15, 3, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("CreateLegacyRestorePoint: %v", err)
	}
	rp, err := database.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}

	r := New(database, nil, nil)
	return database, r, dest, job, rp, archiveFile
}

func TestLegacyHistoryGuards_RunnerProtectsLegacyData(t *testing.T) {
	database, r, dest, job, rp, archiveFile := setupLegacyRunnerFixture(t)

	// 1. Execution guards: StartJobManual, RunJob, RunJobManual, RunJobFull, RunJobRetry
	if err := r.StartJobManual(job.ID); !errors.Is(err, ErrLegacyHistoryJobExecution) {
		t.Fatalf("StartJobManual: expected ErrLegacyHistoryJobExecution, got %v", err)
	}
	r.RunJob(job.ID)
	r.RunJobManual(job.ID)
	r.RunJobFull(job.ID)
	r.RunJobRetry(job.ID, rp.JobRunID, 1)

	runs, err := database.GetJobRuns(job.ID, 20)
	if err != nil {
		t.Fatalf("GetJobRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected only the 1 imported run after refused executions, got %d", len(runs))
	}

	// 2. Retention guards: count, days and long-term policies must keep RP and files intact
	enforcePolicy(context.Background(), r, dest, job.ID, retention.Policy{Days: 1})
	enforcePolicy(context.Background(), r, dest, job.ID, retention.Policy{Latest: 1})
	if _, err := database.GetRestorePoint(rp.ID); err != nil {
		t.Fatalf("legacy RP was deleted by retention: %v", err)
	}
	if _, err := os.Stat(archiveFile); err != nil {
		t.Fatalf("legacy archive file was deleted by retention: %v", err)
	}

	// 3. Orphan scan & delete guards
	if _, _, err := r.ScanStorageOrphans(dest); err == nil {
		t.Fatalf("expected ScanStorageOrphans to refuse read-only legacy destination")
	}
	deleted, errs := r.DeleteStorageOrphans(dest, []string{"ab_20250115_030000/plex.tar.gz"})
	if deleted != 0 || len(errs) == 0 {
		t.Fatalf("expected DeleteStorageOrphans refusal, got deleted=%d errs=%v", deleted, errs)
	}

	// 4. Dedup GC guards
	if err := r.StartDedupGC(dest, "gc-test-1"); err == nil {
		t.Fatalf("expected StartDedupGC to refuse read-only legacy destination")
	}
	r.RunDedupGC(dest, "gc-test-2")

	// 5. Storage / Job / RestorePoint cleanup guards
	if err := r.CleanupJobStorage(job.ID); !errors.Is(err, ErrCleanupRefused) {
		t.Fatalf("CleanupJobStorage: expected ErrCleanupRefused, got %v", err)
	}
	if err := r.CleanupStorageDestination(dest); !errors.Is(err, ErrCleanupUnavailable) {
		t.Fatalf("CleanupStorageDestination: expected ErrCleanupUnavailable, got %v", err)
	}
	r.CleanupJobStorageAsync(job.ID, job.Name, dest, []string{rp.StoragePath})
	r.CleanupRestorePointStorageAsync(job.ID, rp.ID, dest, rp.StoragePath)

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer storage.CloseAdapter(adapter)
	if err := r.deleteJobRestorePointDir(adapter, dest.ID, job.ID, rp.StoragePath); !errors.Is(err, ErrCleanupRefused) {
		t.Fatalf("deleteJobRestorePointDir: expected ErrCleanupRefused, got %v", err)
	}

	// Final proof: the archive file on disk was NEVER touched.
	if _, err := os.Stat(archiveFile); err != nil {
		t.Fatalf("legacy archive file disappeared after guard checks: %v", err)
	}
}

package api

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
)

func TestRunnerValidationAdapterEdgeCases(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// Cancelled context
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := runnerValidationAdapter{db: database}
	if _, err := adapter.TriggerBackupRun(cancelledCtx, 1); err == nil {
		t.Fatal("expected error for cancelled context in TriggerBackupRun")
	}
	if _, err := adapter.TriggerIsolatedRestore(cancelledCtx, 1, 1, t.TempDir()); err == nil {
		t.Fatal("expected error for cancelled context in TriggerIsolatedRestore")
	}

	// Nil runner
	ctx := context.Background()
	if _, err := adapter.TriggerBackupRun(ctx, 1); err == nil {
		t.Fatal("expected error when runner is nil")
	}
	if _, err := adapter.TriggerIsolatedRestore(ctx, 1, 1, t.TempDir()); err == nil {
		t.Fatal("expected error when runner is nil")
	}

	// With real runner + DB
	r := runner.New(database, nil, nil)
	adapter = runnerValidationAdapter{db: database, runner: r}

	// Missing restore point
	if _, err := adapter.TriggerIsolatedRestore(ctx, 1, 99999, t.TempDir()); err == nil {
		t.Fatal("expected error for missing restore point")
	}

	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "val-dest",
		Type:   "local",
		Config: `{"path":"` + filepath.ToSlash(t.TempDir()) + `"}`,
	})
	if err != nil {
		t.Fatalf("create dest: %v", err)
	}
	jobID, err := database.CreateJob(db.Job{
		Name:          "val-job",
		StorageDestID: destID,
		JobKind:       db.JobKindMigrationProduction,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	otherJobID, err := database.CreateJob(db.Job{
		Name:          "other-job",
		StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("create other job: %v", err)
	}
	runID, err := database.CreateJobRun(db.JobRun{
		JobID:   otherJobID,
		Status:  "success",
		RunType: "backup",
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	rpID, err := database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       otherJobID,
		BackupType:  "full",
		StoragePath: "other-job/20260101_000000",
	})
	if err != nil {
		t.Fatalf("create rp: %v", err)
	}

	// Mismatched job ID
	if _, err := adapter.TriggerIsolatedRestore(ctx, jobID, rpID, t.TempDir()); err == nil {
		t.Fatal("expected error when restore point belongs to another job")
	}

	// Matching job with zero items -> no restorable items
	if _, err := adapter.TriggerIsolatedRestore(ctx, otherJobID, rpID, t.TempDir()); err == nil {
		t.Fatal("expected error when job has no restorable items")
	}

	// Matching job with an item exercises the full TriggerIsolatedRestore runner call path
	if _, err := database.AddJobItem(db.JobItem{
		JobID:    otherJobID,
		ItemType: "container",
		ItemName: "sample-app",
	}); err != nil {
		t.Fatalf("add item: %v", err)
	}
	if _, err := adapter.TriggerIsolatedRestore(ctx, otherJobID, rpID, t.TempDir()); err != nil {
		t.Logf("runner restore returned expected error without backing archive: %v", err)
	}
}

package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/retention"
)

func seedRetentionStorageRP(t *testing.T, database *db.DB, storageDir string, jobID int64, relPath string, ago time.Duration) db.RestorePoint {
	t.Helper()
	rpID := createRestorePointWithAge(t, database, jobID, "full", relPath, 0, ago)
	dir := filepath.Join(storageDir, relPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.tar"), []byte("payload"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rp, err := database.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint(%d): %v", rpID, err)
	}
	return rp
}

// TestEnforceRetentionDefersWhileDrillHoldsDestination verifies #850:
// count/day retention does not delete a Restore Point while a Restore Drill
// holds the Destination, leaving DB and storage consistent until a later sweep.
func TestEnforceRetentionDefersWhileDrillHoldsDestination(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)
	jobID, err := database.CreateJob(db.Job{
		Name: "drill-ret-job", BackupTypeChain: "full", StorageDestID: dest.ID,
		RetentionCount: 1,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	rp1 := seedRetentionStorageRP(t, database, storageDir, jobID, "drill-ret-job/run_old", 30*24*time.Hour)
	rp2 := seedRetentionStorageRP(t, database, storageDir, jobID, "drill-ret-job/run_new", 1*time.Hour)

	_, release, err := r.HoldDestinationForDrill(t.Context(), rp1)
	if err != nil {
		t.Fatalf("HoldDestinationForDrill: %v", err)
	}

	// Both count-based (keep 1) and day-based (keep 7d) retention must defer.
	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Count: 1})
	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Days: 7})

	if _, err := database.GetRestorePoint(rp1.ID); err != nil {
		t.Fatalf("drilled Restore Point %d was deleted from DB while held: %v", rp1.ID, err)
	}
	if _, err := os.Stat(filepath.Join(storageDir, rp1.StoragePath, "data.tar")); err != nil {
		t.Fatalf("drilled Restore Point storage was deleted while held: %v", err)
	}

	release()

	// Next sweep deletes the deferred Restore Point cleanly from DB and storage.
	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Count: 1})
	remaining, err := database.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("ListRestorePoints: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != rp2.ID {
		t.Fatalf("remaining after deferred sweep = %+v, want only rp2 (%d)", remaining, rp2.ID)
	}
	if _, err := os.Stat(filepath.Join(storageDir, rp1.StoragePath)); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted on next sweep, stat err = %v", rp1.StoragePath, err)
	}
}

// TestEnforceRetentionLTRDefersWhileDrillHoldsDestination verifies #850 for
// long-term retention (LTR): a Restore Drill hold defers LTR deletion until a
// subsequent sweep.
func TestEnforceRetentionLTRDefersWhileDrillHoldsDestination(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)
	jobID, err := database.CreateJob(db.Job{
		Name: "drill-ltr-job", BackupTypeChain: "full", StorageDestID: dest.ID,
		KeepLatest: 1,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	rp1 := seedRetentionStorageRP(t, database, storageDir, jobID, "drill-ltr-job/run_old", 10*24*time.Hour)
	rp2 := seedRetentionStorageRP(t, database, storageDir, jobID, "drill-ltr-job/run_new", 1*time.Hour)

	_, release, err := r.HoldDestinationForDrill(t.Context(), rp1)
	if err != nil {
		t.Fatalf("HoldDestinationForDrill: %v", err)
	}

	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Latest: 1})

	if _, err := database.GetRestorePoint(rp1.ID); err != nil {
		t.Fatalf("drilled Restore Point %d was deleted by LTR while held: %v", rp1.ID, err)
	}
	if _, err := os.Stat(filepath.Join(storageDir, rp1.StoragePath, "data.tar")); err != nil {
		t.Fatalf("drilled Restore Point storage was deleted by LTR while held: %v", err)
	}

	release()

	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Latest: 1})
	remaining, err := database.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("ListRestorePoints: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != rp2.ID {
		t.Fatalf("remaining after deferred LTR sweep = %+v, want only rp2 (%d)", remaining, rp2.ID)
	}
	if _, err := os.Stat(filepath.Join(storageDir, rp1.StoragePath)); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted on next LTR sweep, stat err = %v", rp1.StoragePath, err)
	}
}

// TestEnforceRetentionConcurrentWithExtractForDrill deterministically races
// retention against a Restore Drill extraction using channels (no sleeps),
// verifying -race safety and that the drilled point survives until release.
func TestEnforceRetentionConcurrentWithExtractForDrill(t *testing.T) {
	t.Parallel()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)
	jobID, err := database.CreateJob(db.Job{
		Name: "drill-race-job", BackupTypeChain: "full", StorageDestID: dest.ID,
		RetentionCount: 1,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	rp1 := seedRetentionStorageRP(t, database, storageDir, jobID, "drill-race-job/run_1", 2*time.Hour)
	rp2 := seedRetentionStorageRP(t, database, storageDir, jobID, "drill-race-job/run_2", 1*time.Hour)

	inExtract := make(chan struct{})
	retentionDone := make(chan struct{})
	r.drillRestoreFn = func(ctx context.Context, rp db.RestorePoint, _, _, _, _ string, _ []string, _ bool, _ restoreProgressReporter) error {
		close(inExtract)
		<-retentionDone
		// Verify the drilled point and its storage are still intact right before extraction finishes.
		if _, err := database.GetRestorePoint(rp.ID); err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(storageDir, rp.StoragePath, "data.tar")); err != nil {
			return err
		}
		return nil
	}

	extractErr := make(chan error, 1)
	go func() {
		heldCtx, release, err := r.HoldDestinationForDrill(t.Context(), rp1)
		if err != nil {
			extractErr <- err
			return
		}
		defer release()
		extractErr <- r.ExtractForDrill(heldCtx, rp1, "app", "folder", []string{"app.db"}, t.TempDir(), t.TempDir())
	}()

	<-inExtract
	// Concurrent retention sweeps (both count and LTR) run while the drill is mid-extraction.
	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Count: 1})
	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Latest: 1})
	close(retentionDone)

	if err := <-extractErr; err != nil {
		t.Fatalf("ExtractForDrill failed under concurrent retention: %v", err)
	}

	// Now that the drill released the Destination, the next sweep removes rp1.
	enforcePolicy(t.Context(), r, dest, jobID, retention.Policy{Count: 1})
	remaining, err := database.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("ListRestorePoints: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != rp2.ID {
		t.Fatalf("remaining = %+v, want only rp2 (%d)", remaining, rp2.ID)
	}
}

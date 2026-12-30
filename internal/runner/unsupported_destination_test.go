package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/destsupport"
)

// unsupportedFixture is a Job with one Restore Point on a Destination type that
// supports nothing (#1123).
type unsupportedFixture struct {
	r     *Runner
	d     *db.DB
	dest  db.StorageDestination
	job   db.Job
	point db.RestorePoint
}

func newUnsupportedFixture(t *testing.T) *unsupportedFixture {
	t.Helper()
	r, d, _ := setupTestRunner(t)
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "bare", Type: "nothing", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "stored", Enabled: true, StorageDestID: destID, BackupTypeChain: "full", RetentionCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]string{"path": src})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	f := &unsupportedFixture{r: r, d: d}
	for range 3 {
		runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
		if err != nil {
			t.Fatal(err)
		}
		id, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: destID, BackupType: "full", StoragePath: "stored/x", Metadata: `{"items":["src"]}`})
		if err != nil {
			t.Fatal(err)
		}
		if f.point, err = d.GetRestorePoint(id); err != nil {
			t.Fatal(err)
		}
	}
	if f.dest, err = d.GetStorageDestination(destID); err != nil {
		t.Fatal(err)
	}
	if f.job, err = d.GetJob(jobID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *unsupportedFixture) points(t *testing.T) int {
	t.Helper()
	points, err := f.d.ListRestorePoints(f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(points)
}

func TestRunnerRefusesWhatTheDestinationDoesNotSupport(t *testing.T) {
	f := newUnsupportedFixture(t)
	for name, tc := range map[string]struct {
		action destsupport.Action
		run    func() error
	}{
		"orphan scan":   {destsupport.OrphanCleanup, func() error { _, _, err := f.r.ScanStorageOrphans(f.dest); return err }},
		"scan":          {destsupport.Import, func() error { _, err := f.r.ScanStorageManifests(f.dest); return err }},
		"appdata count": {destsupport.Import, func() error { _, err := f.r.CountAppdataBackupSets(f.dest, ""); return err }},
		"import": {destsupport.Import, func() error {
			_, err := f.r.ImportBackups(f.dest.ID, []map[string]any{{"storage_path": "a"}})
			return err
		}},
		"Destination files": {destsupport.DeleteAllFiles, func() error { return f.r.CleanupStorageDestination(f.dest) }},
		"Verification":      {destsupport.Verification, func() error { _, err := f.r.RunVerify(f.point, VerifyModeQuick); return err }},
		"dedup statistics":  {destsupport.Deduplication, func() error { _, err := f.r.GetDedupStats(f.dest); return err }},
		"dedup manifests":   {destsupport.Deduplication, func() error { _, err := f.r.GetDedupManifest(f.dest, dedup.ID{}); return err }},
		"restore":           {destsupport.Restore, func() error { return f.r.RestoreItem(f.point, "src", "folder", t.TempDir(), "") }},
		"drill extraction": {destsupport.Restore, func() error {
			return f.r.ExtractForDrill(t.Context(), f.point, "src", "folder", []string{"a.txt"}, t.TempDir(), t.TempDir())
		}},
		"job file deletion":  {destsupport.DeleteBackups, func() error { return f.r.CleanupJobStorage(f.job.ID) }},
		"fan-out admission":  {destsupport.Primary, func() error { return f.targetError() }},
		"Database Backup to": {destsupport.DatabaseBackup, func() error { return f.r.backupDatabaseToDest(t.Context(), f.dest, "", "stamp", "") }},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.run()
			refused, ok := errors.AsType[*destsupport.UnsupportedError](err)
			if !ok || refused.Action != tc.action {
				t.Errorf("error = %v, want the refusal of %s", err, tc.action)
			}
		})
	}
	if _, errs := f.r.DeleteStorageOrphans(f.dest, []string{"a/b"}); len(errs) != 1 || !strings.Contains(errs[0], "do not support orphan cleanup") {
		t.Errorf("orphan deletion errors = %q", errs)
	}
	if got := f.points(t); got != 3 {
		t.Errorf("%d Restore Points left, want 3", got)
	}
}

// targetError is the check that every Backup Run makes for its Destination.
func (f *unsupportedFixture) targetError() error {
	items, err := f.d.GetJobItems(f.job.ID)
	if err != nil {
		return err
	}
	for _, target := range f.r.prepareFanoutTargets(context.Background(), f.job, items) {
		if target.preflightErr != nil {
			return target.preflightErr
		}
	}
	return nil
}

func TestScheduledRunIsRefused(t *testing.T) {
	f := newUnsupportedFixture(t)
	f.r.RunJob(f.job.ID)
	runs, err := f.d.GetJobRuns(f.job.ID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v, %v", runs, err)
	}
	if runs[0].Status != "skipped" || runs[0].RetryNextAt != nil || !strings.Contains(runs[0].Log, "do not support being the Primary Destination") {
		t.Errorf("run = %q, retry at %v, log %q; want skipped with the refusal and no retry", runs[0].Status, runs[0].RetryNextAt, runs[0].Log)
	}
	if got := f.points(t); got != 3 {
		t.Errorf("%d Restore Points, want the 3 from before", got)
	}
}

func TestScheduledWorkLeavesAnUnsupportedDestinationAlone(t *testing.T) {
	f := newUnsupportedFixture(t)
	f.r.RunScheduledVerify(f.job.ID, string(VerifyModeQuick))
	if runs, err := f.d.ListVerifyRunsForRestorePoint(f.point.ID, 10); err != nil || len(runs) != 0 {
		t.Errorf("verify runs = %v, %v; want none", runs, err)
	}
	f.r.enforceRetention(t.Context(), f.dest, f.job, 0)
	f.r.pruneStaleDestination(t.Context(), f.job.ID, f.point.JobRunID, f.dest.ID, nil)
	if err := f.r.backupDatabase(t.Context(), f.dest); err != nil {
		t.Errorf("the Database Backup skipped at the Job's Destination failed: %v", err)
	}
	f.r.deleteRestorePointsHeld(t.Context(), f.dest, f.job.ID, "test", []db.RestorePoint{f.point}, heldDeleteOptions{})
	if got := f.points(t); got != 3 {
		t.Errorf("%d Restore Points left, want 3", got)
	}
}

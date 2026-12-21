package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// TestRunJob_AllItemsMissingFails verifies issue #138: when every configured
// backup target no longer exists on the system (here a folder whose path is
// gone), the job must record a "failed" run with a descriptive error instead
// of silently "completing" with zero items backed up.
func TestRunJob_AllItemsMissingFails(t *testing.T) {
	t.Parallel()
	r, d := newTestRunner(t)

	storageDir := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	destCfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "missing-" + nextUniqueRunner(t),
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatalf("create dest: %v", err)
	}

	jobID, err := d.CreateJob(db.Job{
		Name:            "missing-folder-" + nextUniqueRunner(t),
		StorageDestID:   destID,
		BackupTypeChain: "full",
		Enabled:         true,
		Compression:     "none",
		Encryption:      "none",
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}

	// Folder item pointing at a path that does not exist → StatusMissing.
	gonePath := filepath.Join(t.TempDir(), "does-not-exist")
	itemSettings, _ := json.Marshal(map[string]any{"path": gonePath})
	if _, err := d.AddJobItem(db.JobItem{
		JobID:    jobID,
		ItemType: "folder",
		ItemName: "ghost-folder",
		Settings: string(itemSettings),
	}); err != nil {
		t.Fatalf("add job item: %v", err)
	}

	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 10)
	if err != nil {
		t.Fatalf("list job runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected exactly 1 job run, got %d", len(runs))
	}
	run := runs[0]
	if run.Status != "failed" {
		t.Errorf("expected status %q, got %q", "failed", run.Status)
	}
	if run.ItemsTotal != 1 {
		t.Errorf("expected ItemsTotal 1, got %d", run.ItemsTotal)
	}
	if run.ItemsFailed != 1 {
		t.Errorf("expected ItemsFailed 1, got %d", run.ItemsFailed)
	}
	if run.Log == "" {
		t.Errorf("expected a descriptive error log, got empty")
	}
	if !strings.Contains(run.Log, "ghost-folder") {
		t.Errorf("expected error log to name the missing item %q, got: %s", "ghost-folder", run.Log)
	}

	// No restore point should be produced for a fully-missing job.
	rps, err := d.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("list restore points: %v", err)
	}
	if len(rps) != 0 {
		t.Errorf("expected 0 restore points, got %d", len(rps))
	}

	// Every run records a Destination Outcome (#951), this one too.
	if len(run.Destinations) != 1 {
		t.Fatalf("Destination Outcomes = %+v, want one", run.Destinations)
	}
	if o := run.Destinations[0]; o.StorageDestID != destID || o.Status != "failed" || o.CompletedAt == nil ||
		!strings.Contains(o.Error, "missing") {
		t.Errorf("Destination Outcome = %+v, want failed on %d with the missing-targets error", o, destID)
	}
}

// An all-missing run records a failed Destination Outcome for a Destination
// that failed its pre-flight check too, with that check's error.
func TestRunJob_AllItemsMissingRecordsEveryDestinationOutcome(t *testing.T) {
	h := newLockStagingHarness(t)
	primary, _ := h.localDest(t, "primary", false, false)
	broken, _ := h.localDest(t, "broken", false, true)
	jobID, err := h.database.CreateJob(db.Job{Name: "missing-both-" + nextUniqueRunner(t), StorageDestID: primary.ID,
		BackupTypeChain: "full", Enabled: true, Compression: "none", Encryption: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.database.SetJobDestinations(context.Background(), jobID, []db.JobDestination{
		{StorageDestID: broken.ID, InheritRetention: true},
	}); err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": filepath.Join(t.TempDir(), "gone")})
	if _, err := h.database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "ghost", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}

	h.r.RunJob(jobID)

	run := h.lastRun(t, jobID)
	if run.Status != "failed" || len(run.Destinations) != 2 {
		t.Fatalf("run = %s, outcomes %+v; want failed with two outcomes", run.Status, run.Destinations)
	}
	for _, o := range run.Destinations {
		if o.Status != "failed" || o.Error == "" {
			t.Errorf("Destination Outcome = %+v, want failed with an error", o)
		}
		if o.StorageDestID == broken.ID && strings.Contains(o.Error, "missing") {
			t.Errorf("broken Destination's outcome = %q, want its pre-flight error", o.Error)
		}
	}
}

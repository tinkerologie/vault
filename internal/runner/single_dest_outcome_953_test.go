package runner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
	"github.com/tinkerologie/vault/internal/ws"
)

// Single-Destination Backup Runs follow fan-out's outcome and retry rules
// (#953, spec #951, ADR 0019): every run stores a Destination Outcome, every
// run broadcasts job_run_completed, and retention runs only for a
// Destination that received a Restore Point in this run.

// newOutcomeRunner returns a Runner whose WebSocket broadcasts are captured.
func newOutcomeRunner(t *testing.T) (*Runner, *db.DB, *charEvents) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	events := charCaptureEvents(t, hub)
	return New(database, hub, nil), database, events
}

// settleEvents waits until every broadcast the run queued has arrived.
func settleEvents(t *testing.T, r *Runner, events *charEvents) {
	t.Helper()
	r.broadcast(map[string]any{"type": charSentinelEventType})
	select {
	case <-events.done:
	case <-time.After(charObsTimeout):
		t.Fatal("broadcast sentinel did not arrive")
	}
}

// onlyOutcome returns the run's single Destination Outcome.
func onlyOutcome(t *testing.T, run db.JobRun) db.JobRunDestination {
	t.Helper()
	if len(run.Destinations) != 1 {
		t.Fatalf("run %d (%s) has %d Destination Outcomes, want 1: %+v", run.ID, run.Status, len(run.Destinations), run.Destinations)
	}
	return run.Destinations[0]
}

func TestSingleDestOfflineWithOpenBreakerStoresFailedOutcome(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	// An open breaker alone no longer skips a run (#961): the Destination
	// is also offline at run start.
	jobID := d458Seed(t, d, filepath.Join(t.TempDir(), "offline"), d458Job{
		job:   db.Job{Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458FolderItem(t, "src")},
	})
	job, _ := d.GetJob(jobID)
	if err := d.OpenBreaker(job.StorageDestID, 5); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)
	settleEvents(t, r, events)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "skipped" {
		t.Fatalf("run status = %q, want skipped", run.Status)
	}
	out := onlyOutcome(t, run)
	if out.Status != "failed" || out.StorageDestID != job.StorageDestID || out.Role != db.JobRunDestRolePrimary {
		t.Fatalf("outcome = %+v, want failed Primary on dest %d", out, job.StorageDestID)
	}
	if !strings.Contains(out.Error, "offline at run start") {
		t.Fatalf("outcome error = %q, want the run-start check reason", out.Error)
	}
	if events.count("job_run_completed") != 1 {
		t.Fatalf("job_run_completed events = %d, want 1", events.count("job_run_completed"))
	}
}

func TestSingleDestMissingPassphraseBroadcastsCompletionAndStoresOutcome(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{Compression: "none", Encryption: "age"},
		items: []db.JobItem{d458FolderItem(t, "src")},
	})

	r.RunJob(jobID)
	settleEvents(t, r, events)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if out := onlyOutcome(t, run); out.Status != "failed" || !strings.Contains(out.Error, "no passphrase") {
		t.Fatalf("outcome = %+v, want failed with the passphrase reason", out)
	}
	if events.count("job_run_completed") != 1 {
		t.Fatalf("job_run_completed events = %d, want 1", events.count("job_run_completed"))
	}
}

func TestSingleDestPreScriptFailureBroadcastsCompletionAndStoresOutcome(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{Compression: "none", Encryption: "none", PreScript: "exit 1"},
		items: []db.JobItem{d458FolderItem(t, "src")},
	})

	r.RunJob(jobID)
	settleEvents(t, r, events)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if out := onlyOutcome(t, run); out.Status != "failed" || !strings.Contains(out.Error, "pre-script failed") {
		t.Fatalf("outcome = %+v, want failed with the pre-script reason", out)
	}
	if events.count("job_run_completed") != 1 {
		t.Fatalf("job_run_completed events = %d, want 1", events.count("job_run_completed"))
	}
}

// A failed run makes no Restore Point, so it must not prune any: with an
// age- or count-based Retention Policy, pruning while backups keep failing
// deletes the points that are still good.
func TestSingleDestFailedRunStoresOutcomeAndSkipsRetention(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458FolderItem(t, "src")},
	})
	r.RunJob(jobID)
	r.RunJob(jobID)
	if rps, _ := d.ListRestorePoints(jobID); len(rps) != 2 {
		t.Fatalf("seed runs made %d Restore Points, want 2", len(rps))
	}

	// Keep one Restore Point from now on, and make every item fail.
	job, _ := d.GetJob(jobID)
	job.RetentionCount = 1
	if err := d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	items, _ := d.GetJobItems(jobID)
	for _, it := range items {
		if err := d.DeleteJobItem(it.ID); err != nil {
			t.Fatal(err)
		}
	}
	broken := d458BrokenItem("broken")
	broken.JobID = jobID
	if _, err := d.AddJobItem(broken); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)
	settleEvents(t, r, events)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if out := onlyOutcome(t, run); out.Status != "failed" || out.RestorePointID != 0 {
		t.Fatalf("outcome = %+v, want failed with no Restore Point", out)
	}
	if rps, _ := d.ListRestorePoints(jobID); len(rps) != 2 {
		t.Fatalf("failed run left %d Restore Points, want 2: retention must not run", len(rps))
	}
	if events.count("job_run_completed") != 3 {
		t.Fatalf("job_run_completed events = %d, want 3", events.count("job_run_completed"))
	}
}

// charPanicBackup panics during capture, standing in for a defect before the
// run reaches its outcome.
type charPanicBackup struct{}

func (*charPanicBackup) Backup(context.Context, engine.BackupItem, string, engine.ProgressFunc) (*engine.BackupResult, error) {
	panic("capture exploded")
}
func (*charPanicBackup) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return nil
}
func (*charPanicBackup) ListItems() ([]engine.BackupItem, error) { return nil, nil }

func TestSingleDestPanicBeforeOutcomeStoresFailedOutcome(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "0=\"a\"\n", "")
	docker := &charDocker{running: map[string]bool{"id-a": true}, filesAtStop: map[string]int{}}
	r.containerControl = func() (containerController, error) { return docker, nil }
	r.containerProbe = func() (containerProber, error) { return &charProber{docker: docker}, nil }
	r.containerBackupHandler = func() (engine.Handler, error) { return &charPanicBackup{}, nil }
	r.containerLister = func() ([]engine.BackupItem, error) { return []engine.BackupItem{{Name: charContainerA}}, nil }
	r.snapshotReaper = func(context.Context) snapresume.ReapReport { return snapresume.ReapReport{} }
	off := false
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{Compression: "none", Encryption: "none", SnapshotResume: &off},
		items: []db.JobItem{ctr(charContainerA, 0, "")},
	})

	r.RunJob(jobID)
	settleEvents(t, r, events)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" || !strings.Contains(run.Log, "Internal error (panic)") {
		t.Fatalf("run = %q / %q, want failed with the panic text", run.Status, run.Log)
	}
	if out := onlyOutcome(t, run); out.Status != "failed" || !strings.Contains(out.Error, "capture exploded") {
		t.Fatalf("outcome = %+v, want failed with the panic text", out)
	}
}

// A panic after the outcome is stored keeps it, as fan-out keeps every
// Destination that already finished.
func TestSingleDestPanicAfterOutcomeKeepsIt(t *testing.T) {
	r, d, _ := newOutcomeRunner(t)
	r.SetEvaluator(&d458PanicOnceEnqueuer{})
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458FolderItem(t, "src")},
	})

	r.RunJob(jobID)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "failed" {
		t.Fatalf("run status = %q, want failed", run.Status)
	}
	if out := onlyOutcome(t, run); out.Status != "completed" || out.RestorePointID == 0 {
		t.Fatalf("outcome = %+v, want the completed outcome with its Restore Point", out)
	}
}

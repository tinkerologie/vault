package runner

import (
	"context"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dms"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
)

// Cancel works at every step of a Backup Run's preparation, after its
// Destination checks and up to the end of the run (#971). A cancel before
// the run is recorded records nothing, like the cancel during the checks
// (TestCancelWhileStatusShowsCheckingDestinations); a cancel after it is an
// operator cancel, never a stall or a failure.

// cancellingSwitch cancels the run from JobStarted, which the run calls
// right after it records itself.
type cancellingSwitch struct {
	recordingSwitch
	cancel    func() error
	cancelErr error
}

func (s *cancellingSwitch) JobStarted(jobID int64) {
	s.recordingSwitch.JobStarted(jobID)
	s.cancelErr = s.cancel()
}

// cancellingDigestResolver cancels the run from the container image-format
// check.
type cancellingDigestResolver struct {
	fakeSingleCaptureContainerHandler
	cancel    func() error
	cancelErr error
	calls     int
}

func (f *cancellingDigestResolver) ResolveRunningImageDigest(context.Context, string, string) (string, string, string, bool) {
	f.calls++
	f.cancelErr = f.cancel()
	return "nginx:1.27", "", "", true
}

// assertCancelledBeforeRecording checks a run cancelled before it was
// recorded: nothing recorded, nothing sent, one cancelled completion.
func assertCancelledBeforeRecording(t *testing.T, r *Runner, d *db.DB, events *charEvents, n *recordingNotifier, jobID int64, earlierRuns int, cancelErr error) {
	t.Helper()
	if cancelErr != nil {
		t.Fatalf("CancelJob: %v", cancelErr)
	}
	settleEvents(t, r, events)
	if runs, _ := d.GetJobRuns(jobID, 5); len(runs) != earlierRuns {
		t.Fatalf("a run cancelled before it was recorded recorded runs: %+v", runs)
	}
	if events.countStatus("job_run_completed", "cancelled") != 1 || events.count("job_run_completed") != 1 {
		t.Fatalf("want exactly one job_run_completed{status: cancelled}, events: %+v", events.events)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.sent) != 0 {
		t.Fatalf("a cancelled run sent notifications: %+v", n.sent)
	}
	if st := r.Status(); st.Active {
		t.Fatalf("status after the run = %+v, want inactive", st)
	}
}

func TestCancelDuringStaleItemDetectionRecordsNothing(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	n := &recordingNotifier{}
	r.SetNotifier(n)
	// Every item is missing, so stale-item detection would record a failed
	// run if it went on after the cancel.
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{{ItemType: "container", ItemName: "gone"}}})
	var once sync.Once
	var cancelErr error
	r.containerLister = func() ([]engine.BackupItem, error) {
		once.Do(func() { cancelErr = r.CancelJob(jobID) })
		return nil, nil
	}

	r.RunJob(jobID)

	assertCancelledBeforeRecording(t, r, d, events, n, jobID, 0, cancelErr)
	items, err := d.GetJobItems(jobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.MissingSince != nil {
			t.Fatalf("a cancelled run marked item %q missing", it.ItemName)
		}
	}
}

func TestCancelDuringImageFormatCheckRecordsNothing(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	n := &recordingNotifier{}
	r.SetNotifier(n)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{BackupTypeChain: "incremental", ContainerImageDigestOnly: true},
		items: []db.JobItem{{ItemType: "container", ItemName: "web", ItemID: "web-id"}},
	})
	job, _ := d.GetJob(jobID)
	// A parent Restore Point makes the run incremental, which needs the
	// image-format check.
	parentRun, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: parentRun, JobID: jobID, StorageDestID: job.StorageDestID, BackupType: "full", StoragePath: "x"}); err != nil {
		t.Fatal(err)
	}
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: "web", Type: "container"}}, nil
	}
	resolver := &cancellingDigestResolver{cancel: func() error { return r.CancelJob(jobID) }}
	r.containerBackupHandler = func() (engine.Handler, error) { return resolver, nil }

	r.RunJob(jobID)

	if resolver.calls == 0 {
		t.Fatal("the image-format check never ran")
	}
	assertCancelledBeforeRecording(t, r, d, events, n, jobID, 1, resolver.cancelErr)
}

func TestCancelRightAfterTheRunIsRecordedIsAnOperatorCancel(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	n := &recordingNotifier{}
	r.SetNotifier(n)
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	sw := &cancellingSwitch{cancel: func() error { return r.CancelJob(jobID) }}
	r.SetDeadMansSwitch(sw)

	r.RunJob(jobID)
	settleEvents(t, r, events)

	if sw.cancelErr != nil {
		t.Fatalf("CancelJob right after the run was recorded: %v", sw.cancelErr)
	}
	run := d458LatestRun(t, d, jobID)
	if run.Status != "cancelled" {
		t.Fatalf("run status = %q, want cancelled", run.Status)
	}
	if run.RetryNextAt != nil {
		t.Fatalf("an operator cancel scheduled a retry at %s", *run.RetryNextAt)
	}
	sw.mu.Lock()
	finished := append([]dms.JobOutcome(nil), sw.finished...)
	sw.mu.Unlock()
	if len(finished) != 1 || !finished[0].UserCancelled || finished[0].Status != "cancelled" {
		t.Fatalf("dead man's switch outcomes = %+v, want one operator cancel", finished)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.sent) != 0 {
		t.Fatalf("an operator cancel sent notifications: %+v", n.sent)
	}
}

// cancellingNotifier cancels the run when it is first asked to send.
type cancellingNotifier struct {
	recordingNotifier
	cancel    func() error
	cancelErr error
	once      sync.Once
}

func (n *cancellingNotifier) Dispatch(msg notify.Message, route notify.Route) {
	n.recordingNotifier.Dispatch(msg, route)
	n.once.Do(func() { n.cancelErr = n.cancel() })
}

// A cancel that lands after the inventory was read, while the missing items
// are reported, still stops the run before it records a failed run.
func TestCancelAfterItemsAreFoundMissingRecordsNoFailedRun(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{{ItemType: "container", ItemName: "gone"}}})
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, nil }
	n := &cancellingNotifier{cancel: func() error { return r.CancelJob(jobID) }}
	r.SetNotifier(n)

	r.RunJob(jobID)
	settleEvents(t, r, events)

	if n.cancelErr != nil {
		t.Fatalf("CancelJob: %v", n.cancelErr)
	}
	if runs, _ := d.GetJobRuns(jobID, 5); len(runs) != 0 {
		t.Fatalf("a cancelled run recorded runs: %+v", runs)
	}
	if events.countStatus("job_run_completed", "cancelled") != 1 || events.count("job_run_completed") != 1 {
		t.Fatalf("want exactly one job_run_completed{status: cancelled}, events: %+v", events.events)
	}
}

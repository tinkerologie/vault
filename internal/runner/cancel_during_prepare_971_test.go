package runner

import (
	"context"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dms"
	"github.com/tinkerologie/vault/internal/engine"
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
	dest := t.TempDir()
	jobID := d458Seed(t, d, dest, d458Job{items: []db.JobItem{{ItemType: "container", ItemName: "gone"}}})
	var once sync.Once
	var cancelErr error
	r.containerLister = func() ([]engine.BackupItem, error) {
		once.Do(func() { cancelErr = r.CancelJob(jobID) })
		return nil, nil
	}

	r.RunJob(jobID)

	assertCancelledBeforeRecording(t, r, d, events, n, jobID, 0, cancelErr)
	assertNoItemMarkedMissing(t, d, jobID)
	assertDestinationEmpty(t, dest)
}

func TestCancelDuringImageFormatCheckRecordsNothing(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	n := &recordingNotifier{}
	r.SetNotifier(n)
	dest := t.TempDir()
	jobID := d458Seed(t, d, dest, d458Job{
		job: db.Job{BackupTypeChain: "incremental", ContainerImageDigestOnly: true},
		// "gone" is missing: a cancelled run must not mark it or report it.
		items: []db.JobItem{{ItemType: "container", ItemName: "web", ItemID: "web-id"}, {ItemType: "container", ItemName: "gone"}},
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
	assertNoItemMarkedMissing(t, d, jobID)
	assertDestinationEmpty(t, dest)
}

// assertDestinationEmpty checks a run cancelled before any upload left
// nothing on its local Destination (#969).
func assertDestinationEmpty(t *testing.T, dest string) {
	t.Helper()
	var left []string
	_ = filepath.WalkDir(dest, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != dest {
			left = append(left, path)
		}
		return nil
	})
	if len(left) != 0 {
		t.Fatalf("a run cancelled before any upload left files on its Destination: %v", left)
	}
}

func assertNoItemMarkedMissing(t *testing.T, d *db.DB, jobID int64) {
	t.Helper()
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

// A cancel right after the run is recorded ends it as an operator cancel,
// even when the run would otherwise fail before its first Stop Unit: its
// pre-script would fail, or it encrypts without a Backup Passphrase.
func TestCancelRightAfterTheRunIsRecordedIsAnOperatorCancel(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  db.Job
	}{
		{"plain run", db.Job{}},
		{"failing pre-script", db.Job{PreScript: "/nonexistent/vault-971-pre-script.sh"}},
		{"encryption without passphrase", db.Job{Encryption: "age"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, d, events := newOutcomeRunner(t)
			n := &recordingNotifier{}
			r.SetNotifier(n)
			dest := t.TempDir()
			jobID := d458Seed(t, d, dest, d458Job{job: tc.job, items: []db.JobItem{d458FolderItem(t, "appdata")}})
			sw := &cancellingSwitch{cancel: func() error { return r.CancelJob(jobID) }}
			r.SetDeadMansSwitch(sw)

			r.RunJob(jobID)
			settleEvents(t, r, events)

			if sw.cancelErr != nil {
				t.Fatalf("CancelJob right after the run was recorded: %v", sw.cancelErr)
			}
			run := d458LatestRun(t, d, jobID)
			if run.Status != "cancelled" {
				t.Fatalf("run status = %q, want cancelled (log: %s)", run.Status, run.Log)
			}
			if run.RetryNextAt != nil {
				t.Fatalf("an operator cancel scheduled a retry at %s", *run.RetryNextAt)
			}
			assertDestinationEmpty(t, dest)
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
		})
	}
}

// Stale-item detection changes nothing until the run commits to going
// ahead: commit then prunes, marks, clears and announces. A database error
// while committing is logged; the missing-items notice still goes out.
func TestStaleItemChangesWaitForCommit(t *testing.T) {
	for _, failDB := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit applies", true: "database error"}[failDB], func(t *testing.T) {
			r, d := newTestRunner(t)
			n := &recordingNotifier{}
			r.SetNotifier(n)
			longAgo := "2000-01-01T00:00:00Z"
			jobID := d458Seed(t, d, "", d458Job{
				job: db.Job{AutoIncludeContainers: true},
				items: []db.JobItem{
					{ItemType: "container", ItemName: "pruned", MissingSince: &longAgo},
					{ItemType: "container", ItemName: "gone"},
					{ItemType: "container", ItemName: "back"},
				},
			})
			job, _ := d.GetJob(jobID)
			if err := d.MarkJobItemsMissing([]int64{itemsByName(t, d, jobID)["back"].ID}, longAgo); err != nil {
				t.Fatal(err)
			}
			items, _ := d.GetJobItems(jobID)
			r.containerLister = func() ([]engine.BackupItem, error) {
				return []engine.BackupItem{{Name: "back", Type: "container"}}, nil
			}

			kept, commit, ok := r.filterStaleItems(context.Background(), job, items, "full", runOptions{}, nil)

			if !ok || len(kept) != 1 || kept[0].ItemName != "back" {
				t.Fatalf("kept = %+v, ok = %v; want only \"back\"", kept, ok)
			}
			before := itemsByName(t, d, jobID)
			if len(before) != 3 || before["gone"].MissingSince != nil || before["back"].MissingSince == nil {
				t.Fatalf("items changed before commit: %+v", before)
			}
			if len(n.sent) != 0 {
				t.Fatalf("notice sent before commit: %+v", n.sent)
			}
			if failDB {
				_ = d.Close()
			}

			commit(0)

			if len(n.sent) != 1 {
				t.Fatalf("missing-items notices after commit = %d, want 1", len(n.sent))
			}
			if failDB {
				return
			}
			got := itemsByName(t, d, jobID)
			if _, still := got["pruned"]; still {
				t.Fatal("expired item was not pruned on commit")
			}
			if got["gone"].MissingSince == nil {
				t.Fatal("missing item was not marked on commit")
			}
			if got["back"].MissingSince != nil {
				t.Fatal("reappeared item was not cleared on commit")
			}
		})
	}
}

func itemsByName(t *testing.T, d *db.DB, jobID int64) map[string]db.JobItem {
	t.Helper()
	items, err := d.GetJobItems(jobID)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]db.JobItem, len(items))
	for _, it := range items {
		byName[it.ItemName] = it
	}
	return byName
}

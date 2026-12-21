package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dms"
)

type recordingSwitch struct {
	mu       sync.Mutex
	started  []int64
	finished []dms.JobOutcome
}

func (s *recordingSwitch) JobStarted(jobID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, jobID)
}

func (s *recordingSwitch) JobFinished(o dms.JobOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = append(s.finished, o)
}

func TestBackupRunLifecycleReachesDeadMansSwitch(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	jobID := d458Seed(t, database, storageDir, d458Job{
		job:   db.Job{Name: "dms fixture", Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458FolderItem(t, "dms-source")},
	})
	r.RunJob(jobID)
	r.RunJobManual(jobID)
	if len(sw.started) != 2 || sw.started[0] != jobID || len(sw.finished) != 2 {
		t.Fatalf("started=%v finished=%+v", sw.started, sw.finished)
	}
	first, second := sw.finished[0], sw.finished[1]
	if first.JobID != jobID || first.JobName != "dms fixture" || first.Status != "completed" || first.Manual ||
		first.ItemsTotal != 1 || first.ItemsDone != 1 || first.RetryPending {
		t.Errorf("scheduled outcome = %+v", first)
	}
	if !second.Manual || second.Status != "completed" {
		t.Errorf("manual outcome = %+v", second)
	}
}

func TestFailedRunReportsWhetherARetryIsPending(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	if err := database.SetSetting("retry_max_default", "1"); err != nil {
		t.Fatal(err)
	}
	jobID := d458Seed(t, database, storageDir, d458Job{
		job:   db.Job{Name: "broken", Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458BrokenItem("broken-item")},
	})
	r.RunJob(jobID) // scheduled: a retry is scheduled
	failedRun := d458LatestRun(t, database, jobID)
	r.RunJobRetry(jobID, failedRun.ID, 1) // final attempt: no retry left
	r.RunJobManual(jobID)                 // manual runs never retry
	if len(sw.finished) != 3 {
		t.Fatalf("finished = %+v", sw.finished)
	}
	if o := sw.finished[0]; o.Status != "failed" || !o.RetryPending {
		t.Errorf("first failure = %+v, want a pending retry", o)
	}
	if o := sw.finished[1]; o.Status != "failed" || o.RetryPending {
		t.Errorf("final retry = %+v, want no pending retry", o)
	}
	if o := sw.finished[2]; o.Status != "failed" || o.RetryPending || !o.Manual {
		t.Errorf("manual failure = %+v", o)
	}
}

func TestAllItemsMissingIsAFinalFailure(t *testing.T) {
	r, d := newTestRunner(t)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	gone, _ := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "deleted")})
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{{ItemType: "folder", ItemName: "gone", Settings: string(gone)}}})
	r.RunJob(jobID)
	if len(sw.finished) != 1 || sw.finished[0].Status != "failed" || sw.finished[0].RetryPending || len(sw.started) != 0 {
		t.Fatalf("started=%v finished=%+v", sw.started, sw.finished)
	}
}

func TestBreakerSkipOfAFirstAttemptIsReportedAsSkipped(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	// An open breaker alone no longer skips a run (#961): the Destination
	// must also be offline at run start.
	offline := filepath.Join(t.TempDir(), "offline")
	jobID := d458Seed(t, database, offline, d458Job{
		job:   db.Job{Name: "skipped", Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458FolderItem(t, "skip-source")},
	})
	job, _ := database.GetJob(jobID)
	if err := database.OpenBreaker(job.StorageDestID, 5); err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	// No /start: the run never began. The switch decides that a first
	// attempt's skip sends nothing.
	if len(sw.started) != 0 || len(sw.finished) != 1 {
		t.Fatalf("started=%v finished=%+v", sw.started, sw.finished)
	}
	if o := sw.finished[0]; o.Status != "skipped" || o.RetryAttempt != 0 || o.RetryPending {
		t.Fatalf("outcome = %+v", o)
	}
}

// A failed run's retry can end in a breaker skip, which schedules nothing
// more: the outcome must say this was a retry with none left, so the switch
// sends the fail the first failure withheld.
func TestBreakerSkippedRetryClosesTheChain(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	if err := database.SetSetting("retry_max_default", "3"); err != nil {
		t.Fatal(err)
	}
	jobID := d458Seed(t, database, storageDir, d458Job{
		job:   db.Job{Name: "broken", Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458BrokenItem("broken-item")},
	})
	r.RunJob(jobID)
	failedRun := d458LatestRun(t, database, jobID)
	job, _ := database.GetJob(jobID)
	if err := database.OpenBreaker(job.StorageDestID, 5); err != nil {
		t.Fatal(err)
	}
	// The Destination is offline when the retry starts (#961).
	r.sleep = func(context.Context, time.Duration) error { return nil }
	if err := os.RemoveAll(storageDir); err != nil {
		t.Fatal(err)
	}
	r.RunJobRetry(jobID, failedRun.ID, 1)
	if len(sw.finished) != 2 {
		t.Fatalf("finished = %+v", sw.finished)
	}
	if o := sw.finished[1]; o.Status != "skipped" || o.RetryAttempt != 1 || o.RetryPending {
		t.Fatalf("breaker-skipped retry = %+v", o)
	}
}

func TestPreflightSkippedFinalRetryClosesTheChain(t *testing.T) {
	r, d := newTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil } // skip the run-start backoff (#961)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	jobID := d458Seed(t, d, missing, d458Job{
		job:   db.Job{RetryMaxOverride: new(int64(1))},
		items: []db.JobItem{d458FolderItem(t, "a")},
	})
	r.RunJob(jobID) // preflight skip, retry pending
	first := d458LatestRun(t, d, jobID)
	r.RunJobRetry(jobID, first.ID, 1) // final attempt, skipped again
	if len(sw.finished) != 2 {
		t.Fatalf("finished = %+v", sw.finished)
	}
	if o := sw.finished[0]; o.Status != "skipped" || !o.RetryPending {
		t.Errorf("first preflight skip = %+v", o)
	}
	if o := sw.finished[1]; o.Status != "skipped" || o.RetryAttempt != 1 || o.RetryPending {
		t.Errorf("final preflight skip = %+v", o)
	}
}

func TestStallCancelledRunIsNotAUserCancel(t *testing.T) {
	r, d := newTestRunner(t)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	script, started, release := d458GatedPreScript(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{PreScript: script, RetryMaxOverride: new(int64(0))},
		items: []db.JobItem{d458FolderItem(t, "a")},
	})
	d458RunGated(t, r, jobID, started, release, func() {
		r.cancelMu.Lock()
		fn := r.cancelFn
		r.cancelMu.Unlock()
		fn() // the watchdog's cancel: no Cancelling flag
	})
	if len(sw.finished) != 1 {
		t.Fatalf("finished = %+v", sw.finished)
	}
	if o := sw.finished[0]; o.Status != "cancelled" || o.UserCancelled || o.RetryPending {
		t.Fatalf("stall-cancelled outcome = %+v", o)
	}
}

func TestUserCancelledRunIsMarked(t *testing.T) {
	r, d := newTestRunner(t)
	sw := &recordingSwitch{}
	r.SetDeadMansSwitch(sw)
	script, started, release := d458GatedPreScript(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{PreScript: script},
		items: []db.JobItem{d458FolderItem(t, "a")},
	})
	d458RunGated(t, r, jobID, started, release, func() { _ = r.CancelJob(jobID) })
	if len(sw.finished) != 1 || sw.finished[0].Status != "cancelled" || !sw.finished[0].UserCancelled {
		t.Fatalf("finished = %+v", sw.finished)
	}
}

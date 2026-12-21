package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// While a run checks its Destinations it is already shown as running, in a
// "checking_destinations" phase, so the UI shows the run and its Cancel
// button during the up to ~50 s of checks (#961).
func TestRunIsShownAsCheckingDestinationsBeforeItIsRecorded(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	booting := filepath.Join(t.TempDir(), "nas-booting")
	var during RunStatus
	r.sleep = func(context.Context, time.Duration) error {
		during = r.Status()
		return os.MkdirAll(booting, 0o750)
	}
	jobID := d458Seed(t, d, booting, d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)

	r.RunJob(jobID)
	settleEvents(t, r, events)

	if !during.Active || during.JobID != jobID || during.JobName != job.Name || during.RunType != "backup" ||
		during.RunID != 0 || during.Phase != runPhaseCheckingDestinations || during.StartedAt == "" {
		t.Fatalf("status during run-start checks = %+v", during)
	}
	run := d458LatestRun(t, d, jobID)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	events.mu.Lock()
	var starts []map[string]any
	for _, ev := range events.events {
		if ev["type"] == "job_run_started" {
			starts = append(starts, ev)
		}
	}
	events.mu.Unlock()
	if len(starts) != 2 {
		t.Fatalf("job_run_started events = %d, want 2 (checking, then recorded): %+v", len(starts), starts)
	}
	if _, hasRun := starts[0]["run_id"]; hasRun || starts[0]["phase"] != runPhaseCheckingDestinations || starts[0]["job_name"] != job.Name {
		t.Fatalf("first job_run_started = %+v, want a checking_destinations start without run_id", starts[0])
	}
	if starts[1]["run_id"] != float64(run.ID) && starts[1]["run_id"] != run.ID {
		t.Fatalf("second job_run_started = %+v, want run_id %d", starts[1], run.ID)
	}
	if got := r.Status(); got.Active {
		t.Fatalf("status after the run = %+v, want inactive", got)
	}
}

// Cancel works while the Status shows the run checking its Destinations:
// the run stops, records nothing, and its end is announced so the UI
// clears it.
func TestCancelWhileStatusShowsCheckingDestinations(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	checking := make(chan struct{})
	var once sync.Once
	r.sleep = func(ctx context.Context, _ time.Duration) error {
		once.Do(func() { close(checking) })
		<-ctx.Done()
		return ctx.Err()
	}
	jobID := d458Seed(t, d, filepath.Join(t.TempDir(), "asleep"), d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	done := make(chan struct{})
	go func() { r.RunJob(jobID); close(done) }()
	select {
	case <-checking:
	case <-time.After(10 * time.Second):
		t.Fatal("run-start check never started its backoff")
	}
	if st := r.Status(); !st.Active || st.JobID != jobID || st.Phase != runPhaseCheckingDestinations {
		t.Fatalf("status during checks = %+v", st)
	}

	if err := r.CancelJob(jobID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	if st := r.Status(); st.Active && !st.Cancelling {
		t.Fatalf("status after CancelJob = %+v, want cancelling", st)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after CancelJob")
	}
	settleEvents(t, r, events)
	if st := r.Status(); st.Active {
		t.Fatalf("status after the cancelled checks = %+v, want inactive", st)
	}
	if runs, _ := d.GetJobRuns(jobID, 5); len(runs) != 0 {
		t.Fatalf("cancelled checks recorded runs: %+v", runs)
	}
	if events.countStatus("job_run_completed", "cancelled") != 1 {
		t.Fatalf("want one job_run_completed{status: cancelled}, events: %+v", events.events)
	}
}

// A run that ends before it is recorded (here: every Destination offline,
// which records its own skipped run) announces exactly one completion.
func TestUnavailableRunAnnouncesOneCompletion(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	jobID := d458Seed(t, d, filepath.Join(t.TempDir(), "off"), d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})

	r.RunJob(jobID)
	settleEvents(t, r, events)

	if n := events.count("job_run_completed"); n != 1 {
		t.Fatalf("job_run_completed events = %d, want 1", n)
	}
	if st := r.Status(); st.Active {
		t.Fatalf("status = %+v, want inactive", st)
	}
}

// An automatic retry is a run start too (#961): it checks its Destination
// afresh and is not skipped because the daily check opened the breaker.
func TestRetryRunPerformsFreshRunStartCheck(t *testing.T) {
	r, d := newTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)
	origID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	markCachedUnhealthy(t, d, job.StorageDestID)

	r.RunJobRetry(jobID, origID, 1)

	run := d458LatestRun(t, d, jobID)
	if run.ID == origID || run.Status != "completed" || run.RetryAttempt != 1 {
		t.Fatalf("retry run = %+v, want a completed retry", run)
	}
	if logText := d458RunLogText(t, d, run.ID); !strings.Contains(logText, "reachable at run start") {
		t.Fatalf("retry did not run the fresh check:\n%s", logText)
	}
}

// A passing run-start check counts as a success for the circuit breaker, so
// with the delivery that follows a run closes a breaker the daily check
// opened while the NAS slept.
func TestPassingRunStartCheckClosesTheBreaker(t *testing.T) {
	r, d := newTestRunner(t)
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)
	markCachedUnhealthy(t, d, job.StorageDestID)

	r.RunJob(jobID)

	got, _ := d.GetStorageDestination(job.StorageDestID)
	if got.BreakerState != "closed" || got.ConsecutiveFailures != 0 {
		t.Fatalf("breaker after a reachable, delivered run: state=%q failures=%d, want closed/0", got.BreakerState, got.ConsecutiveFailures)
	}
}

// A failing run-start check fails that Destination and counts against the
// breaker, opening it at the threshold.
func TestFailingRunStartCheckOpensTheBreaker(t *testing.T) {
	r, d := newTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	jobID := d458Seed(t, d, filepath.Join(t.TempDir(), "off"), d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)
	if err := d.RecordDestinationFailure(job.StorageDestID, 2); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)

	run := d458LatestRun(t, d, jobID)
	if len(run.Destinations) != 1 || run.Destinations[0].Status != "failed" ||
		!strings.Contains(run.Destinations[0].Error, "offline at run start") {
		t.Fatalf("destinations = %+v, want the offline Destination failed", run.Destinations)
	}
	if got, _ := d.GetStorageDestination(job.StorageDestID); got.BreakerState != "open" {
		t.Fatalf("breaker = %q after the third failure, want open", got.BreakerState)
	}
}

// Retries stay bounded: a retry whose check fails schedules no further
// retry once the breaker is open, and none past the retry policy's maximum.
func TestRetriesOfOfflineDestinationStayBounded(t *testing.T) {
	r, d := newTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	if err := d.SetSetting("retry_max_default", "2"); err != nil {
		t.Fatal(err)
	}
	jobID := d458Seed(t, d, filepath.Join(t.TempDir(), "off"), d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)
	origID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "failed"})

	r.RunJobRetry(jobID, origID, 1)
	if run := d458LatestRun(t, d, jobID); run.RetryNextAt == nil {
		t.Fatalf("retry 1 of 2 with a closed breaker scheduled no retry: %+v", run)
	}
	r.RunJobRetry(jobID, origID, 2)
	if run := d458LatestRun(t, d, jobID); run.RetryNextAt != nil {
		t.Fatalf("retry 2 of 2 scheduled another retry at %v", run.RetryNextAt)
	}

	if err := d.OpenBreaker(job.StorageDestID, 3); err != nil {
		t.Fatal(err)
	}
	r.RunJobRetry(jobID, origID, 1)
	if run := d458LatestRun(t, d, jobID); run.RetryNextAt != nil {
		t.Fatalf("a retry into an open breaker scheduled another retry at %v", run.RetryNextAt)
	}
}

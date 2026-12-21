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

// A passing run-start check proves only that the Destination answers, not
// that it accepts backups, so it leaves the breaker's failure count alone:
// repeated delivery failures still open the breaker (#961, Greptile).
func TestPassingRunStartCheckKeepsTheFailureCount(t *testing.T) {
	r, d := newTestRunner(t)
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "s3", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.RecordDestinationFailure(destID, 2); err != nil {
		t.Fatal(err)
	}
	dest, _ := d.GetStorageDestination(destID)
	targets := []fanoutTarget{{dest: dest, role: db.JobRunDestRolePrimary}}

	r.checkFanoutTargetsAtRunStart(context.Background(), targets)

	if targets[0].preflightErr != nil {
		t.Fatalf("reachable Destination failed its check: %v", targets[0].preflightErr)
	}
	if got, _ := d.GetStorageDestination(destID); got.ConsecutiveFailures != 2 {
		t.Fatalf("failures = %d after a passing check, want 2 kept", got.ConsecutiveFailures)
	}
}

// Delivered backups close a breaker the daily check opened while the NAS
// slept, once the breaker's success threshold is met.
func TestDeliveredRunsCloseTheBreaker(t *testing.T) {
	r, d := newTestRunner(t)
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)
	markCachedUnhealthy(t, d, job.StorageDestID)

	r.RunJob(jobID)
	r.RunJob(jobID)

	got, _ := d.GetStorageDestination(job.StorageDestID)
	if got.BreakerState != "closed" || got.ConsecutiveFailures != 0 {
		t.Fatalf("breaker after two delivered runs: state=%q failures=%d, want closed/0", got.BreakerState, got.ConsecutiveFailures)
	}
}

// A run cancelled while the adaptive probe runs is not postponed: it leaves
// no postponed run and no re-check timer that would start it later.
func TestCancelledRunIsNotPostponed(t *testing.T) {
	r, d := newTestRunner(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{AdaptiveEnabled: true},
		items: []db.JobItem{d458FolderItem(t, "busy")},
	})
	job, _ := d.GetJob(jobID)
	items, _ := d.GetJobItems(jobID)
	if reason := r.adaptiveBusyReason(context.Background(), items); reason == "" {
		t.Skip("the fresh folder does not read as busy here")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.setRunStartCheck(jobID, cancel)
	cancel()

	stop, _ := r.adaptiveGate(ctx, job, items, runOptions{})

	if !stop {
		t.Fatal("a cancelled run went ahead")
	}
	if runs, _ := d.GetJobRuns(jobID, 5); len(runs) != 0 {
		t.Fatalf("a cancelled run recorded runs: %+v", runs)
	}
	r.postponeMu.Lock()
	pending := r.postponedSince[jobID]
	r.postponeMu.Unlock()
	if pending != nil {
		t.Fatal("a cancelled run left a postpone window and re-check timer")
	}
}

// A postponed run announces its end once, even on a later re-check that
// records no new postponed row.
func TestPostponedRunAnnouncesOneCompletion(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	jobID := d458Seed(t, d, "", d458Job{
		job:   db.Job{AdaptiveEnabled: true},
		items: []db.JobItem{d458FolderItem(t, "busy")},
	})
	items, _ := d.GetJobItems(jobID)
	if reason := r.adaptiveBusyReason(context.Background(), items); reason == "" {
		t.Skip("the fresh folder does not read as busy here")
	}
	if err := d.SetSetting("adaptive_max_postpone_minutes", "60"); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)
	r.RunJob(jobID) // re-check: still busy, no new row
	settleEvents(t, r, events)

	if n := events.count("job_run_completed"); n != 2 {
		t.Fatalf("job_run_completed events = %d, want one per postponed attempt: %+v", n, events.events)
	}
	if n := events.countStatus("job_run_completed", "not_started"); n != 0 {
		t.Fatalf("postponed runs also sent %d not_started completions", n)
	}
	if st := r.Status(); st.Active {
		t.Fatalf("status = %+v, want inactive", st)
	}
}

// A run whose items are all missing records its failed run and announces
// that end only.
func TestAllStaleRunAnnouncesOneCompletion(t *testing.T) {
	r, d, events := newOutcomeRunner(t)
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{{ItemType: "folder", ItemName: "gone", Settings: `{"path":"` + filepath.Join(t.TempDir(), "gone") + `"}`}}})

	r.RunJob(jobID)
	settleEvents(t, r, events)

	if n := events.count("job_run_completed"); n != 1 {
		t.Fatalf("job_run_completed events = %d, want 1: %+v", n, events.events)
	}
	if n := events.countStatus("job_run_completed", "not_started"); n != 0 {
		t.Fatal("an all-stale run also sent a not_started completion")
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

// A former Destination that is on-demand and asleep when a run finishes is
// skipped by stale-Destination retention quietly (#857, #961): one info line,
// no warning, and no skip on a failed status left from before it slept.
func TestStaleRetentionSkipsSleepingOnDemandDestinationQuietly(t *testing.T) {
	f := newStaleDestFixture(t, db.Job{RetentionCount: 1}, 3)
	asleep := filepath.Join(t.TempDir(), "asleep")
	if _, err := f.d.Exec(`UPDATE storage_destinations SET health_check_on_demand = 1, config = ? WHERE id = ?`,
		`{"path":"`+asleep+`"}`, f.destA.ID); err != nil {
		t.Fatal(err)
	}

	f.r.RunJobManual(f.jobID)

	run := f.lastRun(t)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed", run.Status)
	}
	assertPointIDs(t, "sleeping Destination A", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID, f.onA[1].ID, f.onA[0].ID)
	entries, err := f.d.ListRunLogEntries(t.Context(), run.ID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	quiet := 0
	for _, e := range entries {
		if e.Level == runLogLevelWarn || e.Level == runLogLevelError {
			t.Fatalf("a sleeping on-demand Destination raised a %s line: %s", e.Level, e.Message)
		}
		if strings.Contains(e.Message, "Retention waits for") {
			quiet++
		}
	}
	if quiet != 1 {
		t.Fatalf("info lines about the sleeping Destination = %d, want 1", quiet)
	}

	// Asleep with a failed status left behind, then awake: it is pruned.
	if err := f.d.UpdateStorageDestinationHealth(f.destA.ID, "failed", "no route to host"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(`UPDATE storage_destinations SET config = ? WHERE id = ?`, `{"path":"`+f.dirA+`"}`, f.destA.ID); err != nil {
		t.Fatal(err)
	}
	f.r.RunJobManual(f.jobID)
	assertPointIDs(t, "woken Destination A", f.pointIDsOn(t, f.destA.ID), f.onA[2].ID)
}

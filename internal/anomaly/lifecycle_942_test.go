package anomaly

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// nextRun adds a second successful run to jobID and returns its id.
func nextRun(t *testing.T, d *db.DB, jobID int64) int64 {
	t.Helper()
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	if err := d.UpdateJobRun(db.JobRun{ID: runID, Status: "success", ItemsDone: 1, SizeBytes: 1024}); err != nil {
		t.Fatalf("UpdateJobRun: %v", err)
	}
	return runID
}

func stubAnomaly(detector string, sev Severity, jobID, runID int64, metric string) Anomaly {
	rid := runID
	return Anomaly{
		Fingerprint: Fingerprint(detector, ScopeJob, jobID, metric),
		Detector:    detector,
		Severity:    sev,
		ScopeKind:   ScopeJob,
		ScopeID:     jobID,
		Metric:      metric,
		Observed:    1,
		JobRunID:    &rid,
		Summary:     "s",
	}
}

func isOpen(t *testing.T, d *db.DB, fp string) bool {
	t.Helper()
	_, err := d.GetOpenAnomalyByFingerprint(fp)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetOpenAnomalyByFingerprint: %v", err)
	}
	return err == nil
}

// TestEvaluateRun942_CleanRunResolvesEarlierSoftAnomalies: a warning raised
// on run 1 resolves when run 2 of the same Job passes every detector; a
// critical from run 1 stays open (#942).
func TestEvaluateRun942_CleanRunResolvesEarlierSoftAnomalies(t *testing.T) {
	d := openTestDB(t)
	hub := &recordingBroadcaster{}
	det := &evalStubDetector{name: "stub_detector"}
	reg := &Registry{}
	reg.Register(det)
	ev := newEvaluatorWithBroadcaster(d, hub, reg, NewFakeClock(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)))

	jobID, run1 := seedJobAndRun(t, d)
	warn := stubAnomaly("stub_detector", SeverityWarning, jobID, run1, "duration_seconds")
	crit := stubAnomaly("stub_detector", SeverityCritical, jobID, run1, "size_bytes")
	det.anomalies = []Anomaly{warn, crit}
	ev.evaluateRun(run1)
	if !isOpen(t, d, warn.Fingerprint) || !isOpen(t, d, crit.Fingerprint) {
		t.Fatal("run 1 should have raised an open warning and critical")
	}

	det.anomalies = nil
	run2 := nextRun(t, d, jobID)
	ev.evaluateRun(run2)

	if isOpen(t, d, warn.Fingerprint) {
		t.Error("warning from run 1 still open after clean run 2, want resolved")
	}
	if !isOpen(t, d, crit.Fingerprint) {
		t.Error("critical from run 1 was resolved, want it kept open")
	}
	if got := countEvents(t, hub, "anomaly.bulk_resolved"); got != 1 {
		t.Errorf("anomaly.bulk_resolved events = %d, want 1", got)
	}
}

// TestEvaluateRun942_FailedDetectorKeepsItsWarning: a detector that errors
// or panics on the clean run did not evaluate it, so its earlier warning
// stays open while a healthy detector's warning resolves.
func TestEvaluateRun942_FailedDetectorKeepsItsWarning(t *testing.T) {
	d := openTestDB(t)
	hub := &recordingBroadcaster{}
	healthy := &evalStubDetector{name: "healthy"}
	broken := &evalStubDetector{name: "broken"}
	reg := &Registry{}
	reg.Register(healthy)
	reg.Register(broken)
	ev := newEvaluatorWithBroadcaster(d, hub, reg, NewFakeClock(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)))

	jobID, run1 := seedJobAndRun(t, d)
	healthyWarn := stubAnomaly("healthy", SeverityWarning, jobID, run1, "m1")
	brokenWarn := stubAnomaly("broken", SeverityWarning, jobID, run1, "m2")
	panicWarn := stubAnomaly("panicky", SeverityInfo, jobID, run1, "m3")
	healthy.anomalies = []Anomaly{healthyWarn}
	broken.anomalies = []Anomaly{brokenWarn, panicWarn}
	ev.evaluateRun(run1)

	healthy.anomalies = nil
	broken.anomalies = nil
	broken.err = errors.New("baseline unreadable")
	reg.Register(&evalPanicDetector{name: "panicky"})
	ev.evaluateRun(nextRun(t, d, jobID))

	if isOpen(t, d, healthyWarn.Fingerprint) {
		t.Error("healthy detector's warning still open, want resolved")
	}
	if !isOpen(t, d, brokenWarn.Fingerprint) {
		t.Error("erroring detector's warning was resolved, want it kept open")
	}
	if !isOpen(t, d, panicWarn.Fingerprint) {
		t.Error("panicking detector's info was resolved, want it kept open")
	}
}

// TestEvaluateRun942_OtherJobUntouched: a clean run of one Job leaves another
// Job's warning open.
func TestEvaluateRun942_OtherJobUntouched(t *testing.T) {
	d := openTestDB(t)
	hub := &recordingBroadcaster{}
	det := &evalStubDetector{name: "stub_detector"}
	reg := &Registry{}
	reg.Register(det)
	ev := newEvaluatorWithBroadcaster(d, hub, reg, NewFakeClock(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)))

	jobA, runA := seedJobAndRun(t, d)
	jobA0, err := d.GetJob(jobA)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	jobB, err := d.CreateJob(db.Job{Name: "other-job", Enabled: true, StorageDestID: jobA0.StorageDestID})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	runB := nextRun(t, d, jobB)
	warnA := stubAnomaly("stub_detector", SeverityWarning, jobA, runA, "m")
	det.anomalies = []Anomaly{warnA}
	ev.evaluateRun(runA)

	det.anomalies = nil
	ev.evaluateRun(runB) // runB > runA, but Job B
	if !isOpen(t, d, warnA.Fingerprint) {
		t.Errorf("Job %d's warning resolved by a clean run of Job %d", jobA, jobB)
	}
	if got := countEvents(t, hub, "anomaly.bulk_resolved"); got != 0 {
		t.Errorf("anomaly.bulk_resolved events = %d, want 0", got)
	}
}

// timedRun adds a run of jobID with the given status, completed items and
// wall-clock duration, and returns its id.
func timedRun(t *testing.T, d *db.DB, jobID int64, status string, itemsDone, seconds int) int64 {
	t.Helper()
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	if _, err := d.Exec(
		`UPDATE job_runs SET status=?, items_done=?, size_bytes=1024,
		 started_at=datetime('now', ?), completed_at=datetime('now') WHERE id=?`,
		status, itemsDone, fmt.Sprintf("-%d seconds", seconds), runID,
	); err != nil {
		t.Fatalf("update run: %v", err)
	}
	return runID
}

// durationWarningSetup registers only the real duration detector, seeds a
// baseline of samples runs with a 100 s median, and opens a duration_drift
// warning from an earlier run. It returns the evaluator, Job id and the
// warning's fingerprint.
func durationWarningSetup(t *testing.T, samples int) (*Evaluator, *db.DB, int64, string) {
	t.Helper()
	d := openTestDB(t)
	reg := &Registry{}
	reg.Register(NewDurationDriftDetector())
	ev := newEvaluatorWithBroadcaster(d, &recordingBroadcaster{}, reg, NewFakeClock(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)))

	jobID, run1 := seedJobAndRun(t, d)
	if err := d.UpsertJobBaseline(db.JobBaseline{
		JobID: jobID, SampleCount: samples, BytesMedian: 1024, BytesMAD: 10,
		DurationMedian: 100, DurationMAD: 10,
	}); err != nil {
		t.Fatalf("UpsertJobBaseline: %v", err)
	}
	warn := stubAnomaly("duration_drift", SeverityWarning, jobID, run1, "duration_seconds")
	ev.persist(warn)
	if !isOpen(t, d, warn.Fingerprint) {
		t.Fatal("seeded duration_drift warning is not open")
	}
	return ev, d, jobID, warn.Fingerprint
}

// TestEvaluateRun942_SkippedDetectorDoesNotResolve: a duration detector that
// had no signal for the run (no work done, a failed or cancelled run, or a
// cold-start baseline) did not score it, so its earlier warning stays open.
func TestEvaluateRun942_SkippedDetectorDoesNotResolve(t *testing.T) {
	cases := []struct {
		name      string
		samples   int
		status    string
		itemsDone int
	}{
		{"failed run with no items done", 20, "failed", 0},
		{"failed run with items done", 20, "failed", 1},
		{"cancelled run", 20, "cancelled", 1},
		{"cold-start baseline", 3, "completed", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, d, jobID, fp := durationWarningSetup(t, tc.samples)
			ev.evaluateRun(timedRun(t, d, jobID, tc.status, tc.itemsDone, 100))
			if !isOpen(t, d, fp) {
				t.Error("duration_drift warning resolved by a run the detector did not score")
			}
		})
	}
}

// TestEvaluateRun942_ScoredCleanRunResolves: a completed run the duration
// detector scored inside its usual range resolves the earlier warning.
func TestEvaluateRun942_ScoredCleanRunResolves(t *testing.T) {
	ev, d, jobID, fp := durationWarningSetup(t, 20)
	ev.evaluateRun(timedRun(t, d, jobID, "completed", 1, 100))
	if isOpen(t, d, fp) {
		t.Error("duration_drift warning still open after a scored clean run, want resolved")
	}
}

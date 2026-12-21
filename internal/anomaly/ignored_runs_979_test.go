package anomaly

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// runSpec describes one finished Backup Run seeded for the #979 tests.
type runSpec struct {
	status      string
	sizeBytes   int64
	durationSec int
	itemsDone   int
	itemsFailed int
	dumpBytes   int64 // > 0 records a Database Dump sample for item "db"
}

// seedFinishedRun records a finished run for jobID that started startedAt and
// ran for spec.durationSec seconds.
func seedFinishedRun(t *testing.T, d *db.DB, jobID int64, startedAt time.Time, spec runSpec) int64 {
	t.Helper()
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	if err := d.UpdateJobRun(db.JobRun{
		ID: runID, Status: spec.status, ItemsDone: spec.itemsDone, ItemsFailed: spec.itemsFailed, SizeBytes: spec.sizeBytes,
	}); err != nil {
		t.Fatalf("UpdateJobRun: %v", err)
	}
	const layout = "2006-01-02 15:04:05"
	if _, err := d.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ? WHERE id = ?`,
		startedAt.UTC().Format(layout), startedAt.Add(time.Duration(spec.durationSec)*time.Second).UTC().Format(layout), runID); err != nil {
		t.Fatalf("set run times: %v", err)
	}
	if spec.dumpBytes > 0 {
		if err := d.RecordDBDumpSample(db.DBDumpSample{
			JobID: jobID, RunID: runID, ItemName: "db", Kind: "postgres", UncompressedBytes: spec.dumpBytes, RecordedAt: startedAt,
		}); err != nil {
			t.Fatalf("RecordDBDumpSample: %v", err)
		}
	}
	return runID
}

// ignoredRunFixture is a Job with a ten-run baseline of 1 GiB, 600 s
// completed runs, evaluated by the real per-run detectors.
type ignoredRunFixture struct {
	d     *db.DB
	ev    *Evaluator
	hub   *recordingBroadcaster
	jobID int64
	next  time.Time
}

func newIgnoredRunFixture(t *testing.T) *ignoredRunFixture {
	t.Helper()
	d := openTestDB(t)
	hub := &recordingBroadcaster{}
	reg := &Registry{}
	reg.Register(NewSizeDriftDetector())
	reg.Register(NewDurationDriftDetector())
	reg.Register(NewReliabilityDetector(d))
	reg.Register(NewDBDumpSizeDropDetector(d))
	ev := newEvaluatorWithBroadcaster(d, hub, reg, NewFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)))

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "d", Type: "local", Config: `{}`})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "j979", Enabled: true, StorageDestID: destID})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	f := &ignoredRunFixture{d: d, ev: ev, hub: hub, jobID: jobID, next: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)}
	for i := range 10 {
		f.run(t, runSpec{status: "completed", sizeBytes: 1<<30 + int64(i)<<20, durationSec: 600 + i*5, itemsDone: 3})
	}
	return f
}

// run seeds the next run (one day after the previous), evaluates it and
// returns its id.
func (f *ignoredRunFixture) run(t *testing.T, spec runSpec) int64 {
	t.Helper()
	id := seedFinishedRun(t, f.d, f.jobID, f.next, spec)
	f.next = f.next.Add(24 * time.Hour)
	f.ev.evaluateRun(id)
	return id
}

func (f *ignoredRunFixture) baseline(t *testing.T) db.JobBaseline {
	t.Helper()
	b, err := f.d.GetJobBaseline(f.jobID)
	if err != nil {
		t.Fatalf("GetJobBaseline: %v", err)
	}
	return b
}

func (f *ignoredRunFixture) openAnomalies(t *testing.T) []db.Anomaly {
	t.Helper()
	rows, err := f.d.ListAnomalies(db.AnomalyFilter{States: []string{"open"}})
	if err != nil {
		t.Fatalf("ListAnomalies: %v", err)
	}
	return rows
}

func sameBaselineStats(a, b db.JobBaseline) bool {
	return a.SampleCount == b.SampleCount && a.BytesMedian == b.BytesMedian && a.BytesMAD == b.BytesMAD &&
		a.DurationMedian == b.DurationMedian && a.DurationMAD == b.DurationMAD
}

// TestIgnoredRun979_CancelledZeroByteRunRaisesNothing: a run cancelled before
// it delivered anything (0 B) is not a backup, so the size detector raises no
// "decreased by 100%" anomaly and the baseline keeps describing real runs.
func TestIgnoredRun979_CancelledZeroByteRunRaisesNothing(t *testing.T) {
	f := newIgnoredRunFixture(t)
	before := f.baseline(t)

	f.run(t, runSpec{status: "cancelled", sizeBytes: 0, durationSec: 4})

	if rows := f.openAnomalies(t); len(rows) != 0 {
		t.Fatalf("cancelled 0 B run raised %d anomaly(s), first %q: %q", len(rows), rows[0].Detector, rows[0].Summary)
	}
	if after := f.baseline(t); !sameBaselineStats(before, after) {
		t.Errorf("baseline changed after a cancelled run:\n before %+v\n after  %+v", before, after)
	}
}

// TestIgnoredRun979_CancelledLongRunRaisesNoDurationAnomaly: a run cancelled
// after running far longer than usual is still a cancelled run, not a
// measured backup, so the duration detector stays silent and the duration
// baseline is unchanged. A stall-watchdog cancel is reported by the run's
// "stalled" notification instead.
func TestIgnoredRun979_CancelledLongRunRaisesNoDurationAnomaly(t *testing.T) {
	f := newIgnoredRunFixture(t)
	before := f.baseline(t)

	f.run(t, runSpec{status: "cancelled", sizeBytes: 1 << 30, durationSec: 6000, itemsDone: 2})

	if rows := f.openAnomalies(t); len(rows) != 0 {
		t.Fatalf("cancelled long run raised %d anomaly(s), first %q: %q", len(rows), rows[0].Detector, rows[0].Summary)
	}
	if after := f.baseline(t); !sameBaselineStats(before, after) {
		t.Errorf("baseline changed after a cancelled run:\n before %+v\n after  %+v", before, after)
	}
}

// TestIgnoredRun979_CancelledRunDumpIsNotScoredOrCompared: a Database Dump a
// cancelled run captured is neither scored itself nor used as the history the
// next real run's dump is compared with.
func TestIgnoredRun979_CancelledRunDumpIsNotScoredOrCompared(t *testing.T) {
	f := newIgnoredRunFixture(t)
	completed := runSpec{status: "completed", sizeBytes: 1 << 30, durationSec: 610, itemsDone: 3}

	// The dump is genuinely 512 B; the cancelled run caught a 1 MiB one and
	// then a 100 B one (both would trip the cold-start collapse rule).
	completed.dumpBytes = 512
	f.run(t, completed)
	f.run(t, runSpec{status: "cancelled", sizeBytes: 1 << 20, durationSec: 30, itemsDone: 1, dumpBytes: 1 << 20})
	f.run(t, completed)
	f.run(t, runSpec{status: "completed", sizeBytes: 1 << 30, durationSec: 610, itemsDone: 3, dumpBytes: 1 << 20})
	f.run(t, runSpec{status: "cancelled", sizeBytes: 0, durationSec: 4, dumpBytes: 100})

	if rows := f.openAnomalies(t); len(rows) != 0 {
		t.Fatalf("cancelled runs' dumps raised %d anomaly(s), first %q: %q", len(rows), rows[0].Detector, rows[0].Summary)
	}
}

// legacyShrink persists the critical "decreased by 100%" size anomaly a
// cancelled run raised before #979, with runID as its evidence.
func (f *ignoredRunFixture) legacyShrink(runID int64) Anomaly {
	a := stubAnomaly("size_drift", SeverityCritical, f.jobID, runID, "total_bytes_low")
	f.ev.persist(a)
	return a
}

// TestIgnoredRun979_AnomalyFromCancelledRunAutoResolves: a critical anomaly
// whose only evidence is a cancelled run resolves on the next evaluation,
// whether the next run is a real backup or another cancelled one.
func TestIgnoredRun979_AnomalyFromCancelledRunAutoResolves(t *testing.T) {
	for _, next := range []runSpec{
		{status: "completed", sizeBytes: 1 << 30, durationSec: 610, itemsDone: 3},
		{status: "cancelled", sizeBytes: 0, durationSec: 3},
	} {
		t.Run("next "+next.status, func(t *testing.T) {
			f := newIgnoredRunFixture(t)
			cancelled := seedFinishedRun(t, f.d, f.jobID, f.next, runSpec{status: "cancelled", durationSec: 4})
			f.next = f.next.Add(24 * time.Hour)
			shrink := f.legacyShrink(cancelled)

			f.run(t, next)

			if isOpen(t, f.d, shrink.Fingerprint) {
				t.Fatal("anomaly raised by a cancelled run is still open, want resolved")
			}
			if got := countEvents(t, f.hub, "anomaly.bulk_resolved"); got != 1 {
				t.Errorf("anomaly.bulk_resolved events = %d, want 1", got)
			}
		})
	}
}

// TestIgnoredRun979_GenuineShrinkStillRaisesAndStaysOpen: a completed run
// that recorded a Restore Point and really shrank still raises the critical
// size anomaly, and the next run does not resolve it.
func TestIgnoredRun979_GenuineShrinkStillRaisesAndStaysOpen(t *testing.T) {
	f := newIgnoredRunFixture(t)

	f.run(t, runSpec{status: "completed", sizeBytes: 100 << 20, durationSec: 600, itemsDone: 3})

	rows := f.openAnomalies(t)
	if len(rows) != 1 || rows[0].Detector != "size_drift" || rows[0].Severity != string(SeverityCritical) {
		t.Fatalf("open anomalies = %+v, want one critical size_drift", rows)
	}
	f.run(t, runSpec{status: "cancelled", sizeBytes: 0, durationSec: 4})
	if !isOpen(t, f.d, rows[0].Fingerprint) {
		t.Error("genuine shrink anomaly resolved by a later cancelled run, want it kept open")
	}
}

// TestIgnoredRun979_RunsWithoutARestorePoint: only a run that recorded a
// Restore Point and backed up every item is scored. A failed run, a partial
// run with failed items and a run whose Destinations all failed are not; a
// partial run that delivered every item is.
func TestIgnoredRun979_RunsWithoutARestorePoint(t *testing.T) {
	shrunk := int64(100 << 20)
	cases := []struct {
		name      string
		spec      runSpec
		restorePt int64 // < 0: no per-Destination outcome row
		wantRaise bool
	}{
		{"failed run", runSpec{status: "failed", sizeBytes: 0, durationSec: 5, itemsFailed: 3}, -1, false},
		{"partial run with a failed item", runSpec{status: "partial", sizeBytes: shrunk, durationSec: 900, itemsDone: 2, itemsFailed: 1}, 7, false},
		{"completed run whose Destination recorded no Restore Point", runSpec{status: "completed", sizeBytes: shrunk, durationSec: 900, itemsDone: 3}, 0, false},
		{"partial run that delivered every item", runSpec{status: "partial", sizeBytes: shrunk, durationSec: 900, itemsDone: 3}, 7, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newIgnoredRunFixture(t)
			before := f.baseline(t)
			id := seedFinishedRun(t, f.d, f.jobID, f.next, c.spec)
			if c.restorePt >= 0 {
				job, err := f.d.GetJob(f.jobID)
				if err != nil {
					t.Fatalf("GetJob: %v", err)
				}
				if _, err := f.d.UpsertJobRunDestination(db.JobRunDestination{
					JobRunID: id, StorageDestID: job.StorageDestID, Role: db.JobRunDestRolePrimary,
					Status: "completed", RestorePointID: c.restorePt,
				}); err != nil {
					t.Fatalf("UpsertJobRunDestination: %v", err)
				}
			}
			f.ev.evaluateRun(id)

			var sizeRaised bool
			for _, a := range f.openAnomalies(t) {
				sizeRaised = sizeRaised || a.Detector == "size_drift"
			}
			if sizeRaised != c.wantRaise {
				t.Errorf("size_drift raised = %v, want %v", sizeRaised, c.wantRaise)
			}
			if after := f.baseline(t); sameBaselineStats(before, after) == c.wantRaise {
				t.Errorf("baseline changed = %v, want %v", !sameBaselineStats(before, after), c.wantRaise)
			}
		})
	}
}

// TestIgnoredRun979_CancelledRunDoesNotExtendTheFailureStreak: a cancelled
// run is not a failure, so it neither raises nor refreshes the reliability
// detector's failure streak.
func TestIgnoredRun979_CancelledRunDoesNotExtendTheFailureStreak(t *testing.T) {
	f := newIgnoredRunFixture(t)
	var lastFailed int64
	for range 5 {
		lastFailed = f.run(t, runSpec{status: "failed", durationSec: 5, itemsFailed: 3})
	}
	streak := f.openAnomalies(t)
	if len(streak) != 1 || streak[0].Detector != "reliability" {
		t.Fatalf("open anomalies after 5 failures = %+v, want the failure streak", streak)
	}

	f.run(t, runSpec{status: "cancelled", sizeBytes: 0, durationSec: 4})

	rows := f.openAnomalies(t)
	if len(rows) != 1 || rows[0].JobRunID == nil || *rows[0].JobRunID != lastFailed || rows[0].Observed != streak[0].Observed {
		t.Errorf("after a cancelled run open anomalies = %+v, want the streak unchanged (run %d, observed %v)",
			rows, lastFailed, streak[0].Observed)
	}
}

// TestIgnoredRun979_ResolveFailureIsLogged: when resolving an anomaly raised
// by a cancelled run fails, the failure is logged and the anomaly stays open
// for the next evaluation to resolve.
func TestIgnoredRun979_ResolveFailureIsLogged(t *testing.T) {
	f := newIgnoredRunFixture(t)
	cancelled := seedFinishedRun(t, f.d, f.jobID, f.next, runSpec{status: "cancelled", durationSec: 4})
	f.next = f.next.Add(24 * time.Hour)
	shrink := f.legacyShrink(cancelled)
	execSQL(t, f.d, `CREATE TRIGGER block_resolve BEFORE UPDATE OF state ON anomalies
		WHEN NEW.state = 'resolved' BEGIN SELECT RAISE(ABORT, 'resolve blocked'); END`)
	logs := captureLog(t)

	f.run(t, runSpec{status: "cancelled", sizeBytes: 0, durationSec: 3})

	if !isOpen(t, f.d, shrink.Fingerprint) {
		t.Fatal("anomaly resolved despite the blocked update")
	}
	if !strings.Contains(logs.String(), "resolveNonSampleAnomalies") {
		t.Errorf("log = %q, want the resolve failure", logs.String())
	}
}

// TestIgnoredRun979_BaselineStoredBeforeUpgradeIsNotUsed: a baseline stored
// by an older Vault was built from cancelled and failed runs too. A run is
// scored only against a baseline of sample runs, so a Job with too few of
// them raises nothing, and its stored baseline is rebuilt or dropped.
func TestIgnoredRun979_BaselineStoredBeforeUpgradeIsNotUsed(t *testing.T) {
	d := openTestDB(t)
	reg := &Registry{}
	reg.Register(NewSizeDriftDetector())
	reg.Register(NewDurationDriftDetector())
	ev := newEvaluatorWithBroadcaster(d, &recordingBroadcaster{}, reg, NewFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)))
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "d", Type: "local", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "upgraded", Enabled: true, StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	// Ten cancelled 0 B, 5 s runs made the old baseline; then real backups.
	start := time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC)
	for range 10 {
		seedFinishedRun(t, d, jobID, start, runSpec{status: "cancelled", durationSec: 5})
		start = start.Add(time.Hour)
	}
	if err := d.UpsertJobBaseline(db.JobBaseline{
		JobID: jobID, SampleCount: 10, BytesMedian: 1, BytesMAD: 1, DurationMedian: 5, DurationMAD: 1,
	}); err != nil {
		t.Fatal(err)
	}

	real := runSpec{status: "completed", sizeBytes: 1 << 30, durationSec: 600, itemsDone: 3}
	first := seedFinishedRun(t, d, jobID, start, real)
	ev.evaluateRun(first)
	if _, err := d.GetJobBaseline(jobID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("stale baseline after 1 sample run: err = %v, want it dropped", err)
	}
	for range 3 {
		start = start.Add(time.Hour)
		ev.evaluateRun(seedFinishedRun(t, d, jobID, start, real))
	}

	rows, err := d.ListAnomalies(db.AnomalyFilter{States: []string{"open"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("real runs scored against the stale baseline raised %d anomaly(s), first %q", len(rows), rows[0].Summary)
	}
	b, err := d.GetJobBaseline(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if b.SampleCount != 4 || b.BytesMedian != 1<<30 {
		t.Errorf("baseline = %+v, want rebuilt from the 4 real runs", b)
	}
}

// TestIgnoredRun979_LaterRunsAreNotHistory: when evaluation lags behind and a
// later run has already finished, that later run is not part of the history
// the earlier run is scored against. Nine earlier sample runs are still too
// few, so the earlier run's shrink is not scored.
func TestIgnoredRun979_LaterRunsAreNotHistory(t *testing.T) {
	d := openTestDB(t)
	reg := &Registry{}
	reg.Register(NewSizeDriftDetector())
	ev := newEvaluatorWithBroadcaster(d, &recordingBroadcaster{}, reg, NewFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)))
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "d", Type: "local", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "lagging", Enabled: true, StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	next := func(size int64) int64 {
		id := seedFinishedRun(t, d, jobID, start, runSpec{status: "completed", sizeBytes: size, durationSec: 600, itemsDone: 3})
		start = start.Add(24 * time.Hour)
		return id
	}
	for range 9 {
		next(1 << 30)
	}
	shrunk := next(100 << 20)
	next(1 << 30) // finished before the shrunk run was evaluated

	ev.evaluateRun(shrunk)

	rows, err := d.ListAnomalies(db.AnomalyFilter{States: []string{"open"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("run scored with a later run in its history: %d anomaly(s), first %q", len(rows), rows[0].Summary)
	}
}

// TestIgnoredRun979_RealFindingStartsFresh: an anomaly a cancelled run raised
// is resolved before the next real run is scored, so a real finding on the
// same fingerprint opens a fresh row with its own severity instead of
// inheriting the false one's.
func TestIgnoredRun979_RealFindingStartsFresh(t *testing.T) {
	f := newIgnoredRunFixture(t)
	cancelled := seedFinishedRun(t, f.d, f.jobID, f.next, runSpec{status: "cancelled", durationSec: 6000})
	f.next = f.next.Add(24 * time.Hour)
	stall := stubAnomaly("duration_drift", SeverityCritical, f.jobID, cancelled, "duration_seconds")
	f.ev.persist(stall)

	// About 1.1× the usual 10 minutes: a real duration warning, not critical.
	f.run(t, runSpec{status: "completed", sizeBytes: 1<<30 + 5<<20, durationSec: 700, itemsDone: 3})

	row, err := f.d.GetOpenAnomalyByFingerprint(stall.Fingerprint)
	if err != nil {
		t.Fatalf("real duration finding not open: %v", err)
	}
	if row.Severity != string(SeverityWarning) || row.NotifiedAt != nil {
		t.Errorf("real finding = severity %q, notified %v; want a fresh warning", row.Severity, row.NotifiedAt)
	}
}

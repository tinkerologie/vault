package health

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/testutil"
)

// checkInNow is a fixed clock; schedules are daily at 02:00 local.
var checkInNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)

type checkInFixture struct {
	t    *testing.T
	d    *db.DB
	dest int64
}

func newCheckInFixture(t *testing.T) *checkInFixture {
	d := openOffsiteDB(t)
	return &checkInFixture{t: t, d: d, dest: newDest(t, d, "NAS", "smb", nil)}
}

func (f *checkInFixture) job(name string, mutate func(*db.Job)) int64 {
	f.t.Helper()
	j := db.Job{Name: name, Enabled: true, Schedule: "0 2 * * *", StorageDestID: f.dest}
	if mutate != nil {
		mutate(&j)
	}
	id, err := f.d.CreateJob(j)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// run records a finished backup run of jobID that started age ago.
func (f *checkInFixture) run(jobID int64, status string, age time.Duration, mutate func(id int64)) int64 {
	f.t.Helper()
	id, err := f.d.CreateJobRun(db.JobRun{JobID: jobID, Status: status, BackupType: "full"})
	if err != nil {
		f.t.Fatal(err)
	}
	at := checkInNow.Add(-age).UTC()
	if _, err := f.d.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ? WHERE id = ?`, at, at.Add(time.Minute), id); err != nil {
		f.t.Fatal(err)
	}
	if mutate != nil {
		mutate(id)
	}
	return id
}

func (f *checkInFixture) eval(opts CheckInOptions) CheckInPosture {
	f.t.Helper()
	p, err := EvaluateCheckIn(context.Background(), f.d, checkInNow, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func TestCheckInZeroJobsIsHealthy(t *testing.T) {
	f := newCheckInFixture(t)
	p := f.eval(CheckInOptions{})
	if !p.Healthy() || p.JobsMonitored != 0 {
		t.Fatalf("posture = %+v", p)
	}
	if got := p.Summary(); got != "OK (no scheduled jobs)" {
		t.Errorf("summary = %q", got)
	}
}

func TestCheckInHealthyJobs(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	b := f.job("VMs", nil)
	f.run(a, "completed", 10*time.Hour, nil)
	f.run(b, "completed", 10*time.Hour, nil)
	p := f.eval(CheckInOptions{})
	if !p.Healthy() || p.JobsMonitored != 2 {
		t.Fatalf("posture = %+v", p)
	}
	if got := p.Summary(); got != "OK (2 jobs healthy)" {
		t.Errorf("summary = %q", got)
	}
}

func TestCheckInStaleScheduledJobIsUnhealthy(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	f.run(a, "completed", 4*24*time.Hour, nil)
	p := f.eval(CheckInOptions{})
	if p.Healthy() || !slices.Equal(p.StaleJobs, []string{"Appdata"}) {
		t.Fatalf("posture = %+v", p)
	}
	if got := p.Summary(); got != `UNHEALTHY: 1 overdue job ("Appdata")` {
		t.Errorf("summary = %q", got)
	}
}

func TestCheckInExcludesDisabledManualLegacyAndReplicatedJobs(t *testing.T) {
	f := newCheckInFixture(t)
	for name, mutate := range map[string]func(*db.Job){
		"Disabled":   func(j *db.Job) { j.Enabled = false },
		"Manual":     func(j *db.Job) { j.Schedule = "" },
		"Legacy":     func(j *db.Job) { j.JobKind = db.JobKindLegacyHistory },
		"Replicated": nil,
	} {
		id := f.job(name, mutate)
		if name == "Replicated" {
			// A replicated Job runs on its source server.
			if _, err := f.d.Exec(`UPDATE jobs SET source_id = 7 WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
		}
		f.run(id, "completed", 90*24*time.Hour, nil)
		f.run(id, "failed", time.Hour, nil)
	}
	if err := f.d.UpdateStorageDestinationHealth(f.dest, "failed", "unreachable"); err != nil {
		t.Fatal(err)
	}
	p := f.eval(CheckInOptions{})
	if !p.Healthy() || p.JobsMonitored != 0 {
		t.Fatalf("excluded jobs made the posture unhealthy: %+v", p)
	}
}

func TestCheckInFailedRunNeedsAcknowledgementOrLaterSuccess(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	f.run(a, "completed", 30*time.Hour, nil)
	failed := f.run(a, "failed", 2*time.Hour, nil)
	if p := f.eval(CheckInOptions{}); p.Healthy() || !slices.Equal(p.FailedJobs, []string{"Appdata"}) {
		t.Fatalf("unacknowledged failure: %+v", p)
	}
	// A retry still pending is not final yet.
	retryAt := checkInNow.Add(time.Hour).UTC()
	if _, err := f.d.Exec(`UPDATE job_runs SET retry_next_at = ? WHERE id = ?`, retryAt, failed); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("pending retry counted as failure: %+v", p)
	}
	if _, err := f.d.Exec(`UPDATE job_runs SET retry_next_at = NULL WHERE id = ?`, failed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.d.AcknowledgeJobRuns(context.Background(), []int64{failed}, "op", "known"); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("acknowledged failure still unhealthy: %+v", p)
	}
	// A later success supersedes an unacknowledged failure; skipped and
	// cancelled runs neither raise nor clear it.
	b := f.job("VMs", nil)
	f.run(b, "failed", 5*time.Hour, nil)
	f.run(b, "completed", 3*time.Hour, nil)
	f.run(b, "skipped", 2*time.Hour, nil)
	f.run(b, "cancelled", time.Hour, nil)
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("superseded failure: %+v", p)
	}
}

func TestCheckInPartialIsHealthyUnlessOptedIn(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	f.run(a, "partial", time.Hour, nil)
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("partial unhealthy by default: %+v", p)
	}
	p := f.eval(CheckInOptions{TreatPartialUnhealthy: true})
	if p.Healthy() || !slices.Equal(p.PartialJobs, []string{"Appdata"}) {
		t.Fatalf("opted-in partial: %+v", p)
	}
}

func TestCheckInDestinationHealth(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	f.run(a, "completed", time.Hour, nil)
	unused := newDest(t, f.d, "Spare", "sftp", nil)
	if err := f.d.UpdateStorageDestinationHealth(unused, "failed", "down"); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("unused destination counted: %+v", p)
	}
	if err := f.d.OpenBreaker(f.dest, 5); err != nil {
		t.Fatal(err)
	}
	p := f.eval(CheckInOptions{})
	if p.Healthy() || !slices.Equal(p.UnhealthyDestinations, []string{"NAS"}) {
		t.Fatalf("open breaker: %+v", p)
	}
	if err := f.d.CloseBreaker(f.dest); err != nil {
		t.Fatal(err)
	}
	if err := f.d.UpdateStorageDestinationHealth(f.dest, "failed", "auth failed"); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); p.Healthy() {
		t.Fatalf("failed health check: %+v", p)
	}
	if err := f.d.UpdateStorageDestinationHealth(f.dest, "ok", ""); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("healthy destination: %+v", p)
	}
}

func TestCheckInCriticalAnomalies(t *testing.T) {
	f := newCheckInFixture(t)
	testutil.EnsureScope(t, f.d, "job", 1)
	insert := func(fp, severity string) {
		t.Helper()
		if _, err := f.d.InsertOpenAnomaly(db.Anomaly{Fingerprint: fp, Detector: "size_drift", Severity: severity,
			ScopeKind: "job", ScopeID: 1, Metric: "bytes", Summary: "x", Details: "{}", State: "open", FirstSeenAt: checkInNow, LastSeenAt: checkInNow}); err != nil {
			t.Fatal(err)
		}
	}
	insert("warn-1", "warning")
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("warning anomaly counted: %+v", p)
	}
	insert("crit-1", "critical")
	p := f.eval(CheckInOptions{})
	if p.Healthy() || p.CriticalAnomalies != 1 {
		t.Fatalf("critical anomaly: %+v", p)
	}
	crit, err := f.d.GetOpenAnomalyByFingerprint("crit-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.AckAnomaly(crit.ID, "expected", "op", "", checkInNow); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("acknowledged critical anomaly: %+v", p)
	}
}

func TestCheckInSummaryListsEveryReasonAndStaysShort(t *testing.T) {
	p := CheckInPosture{
		JobsMonitored:         30,
		StaleJobs:             []string{"A", "B"},
		FailedJobs:            []string{"C"},
		PartialJobs:           []string{"D"},
		UnhealthyDestinations: []string{"NAS"},
		CriticalAnomalies:     2,
	}
	want := `UNHEALTHY: 2 overdue jobs ("A", "B"); 1 failed job ("C"); 1 partial job ("D"); 1 unhealthy destination ("NAS"); 2 critical anomalies`
	if got := p.Summary(); got != want {
		t.Errorf("summary =\n%q\nwant\n%q", got, want)
	}
	many := CheckInPosture{}
	for i := range 40 {
		many.StaleJobs = append(many.StaleJobs, string(rune('a'+i%26))+"-job-with-a-long-name")
	}
	if got := many.Summary(); len([]rune(got)) > 600 {
		t.Errorf("summary too long: %d runes", len([]rune(got)))
	}
}

func TestSummaryCarriesDeadMansSwitchStatus(t *testing.T) {
	d := openOffsiteDB(t)
	ctx := context.Background()
	sum, err := BuildSummary(ctx, d, checkInNow)
	if err != nil {
		t.Fatal(err)
	}
	ov, ok := sum["dead_mans_switch"].(db.DeadMansSwitchOverview)
	if !ok || ov.AnyEnabled() || sum["dead_mans_switch_delivery_error"] != false {
		t.Fatalf("unconfigured summary = %#v / %#v", sum["dead_mans_switch"], sum["dead_mans_switch_delivery_error"])
	}
	s, err := d.SaveDeadMansSwitch(db.DeadMansSwitch{Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/b"}`})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.RecordDeadMansSwitchPing(s.ID, checkInNow, db.DeadMansSwitchDeliveryError, false, "endpoint returned HTTP 500"); err != nil {
		t.Fatal(err)
	}
	sum, err = BuildSummary(ctx, d, checkInNow)
	if err != nil {
		t.Fatal(err)
	}
	ov = sum["dead_mans_switch"].(db.DeadMansSwitchOverview)
	if !ov.GlobalEnabled || ov.DeliveryErrors != 1 || sum["dead_mans_switch_delivery_error"] != true {
		t.Fatalf("summary = %#v", sum["dead_mans_switch"])
	}
}

func TestCheckInSingleJobAndLongNames(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	f.run(a, "completed", 10*time.Hour, nil)
	if got := f.eval(CheckInOptions{}).Summary(); got != "OK (1 job healthy)" {
		t.Fatalf("summary = %q", got)
	}
	long := strings.Repeat("x", 60)
	p := CheckInPosture{JobsMonitored: 1, StaleJobs: []string{long}}
	if got := p.Summary(); !strings.Contains(got, strings.Repeat("x", 39)+"…") || strings.Contains(got, strings.Repeat("x", 41)) {
		t.Fatalf("summary = %q", got)
	}
}

func TestCheckInRestorePointCountsAsFreshAndRunningDefers(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	// The last success is old, but a newer Restore Point keeps the Job fresh.
	f.run(a, "completed", 72*time.Hour, nil)
	runID := f.run(a, "completed", 10*time.Hour, nil)
	if _, err := f.d.Exec(`UPDATE job_runs SET status = 'failed' WHERE id = ?`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: a, StoragePath: "a/b", BackupType: "full"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(`UPDATE restore_points SET created_at = ? WHERE job_id = ?`, checkInNow.Add(-10*time.Hour).UTC(), a); err != nil {
		t.Fatal(err)
	}
	// A run under way supersedes the failure until it settles.
	f.run(a, "running", time.Minute, nil)
	f.run(a, "completed", 2*time.Hour, func(id int64) {
		if _, err := f.d.Exec(`UPDATE job_runs SET run_type = 'verify' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	})
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("posture = %+v", p)
	}
}

func TestCheckInStopsOnCancelAndStorageErrors(t *testing.T) {
	f := newCheckInFixture(t)
	f.job("Appdata", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := EvaluateCheckIn(ctx, f.d, checkInNow, CheckInOptions{}); err == nil {
		t.Fatal("cancelled evaluation succeeded")
	}
	for _, table := range []string{"anomalies", "storage_destinations", "restore_points", "job_runs", "jobs"} {
		if _, err := f.d.Exec(`PRAGMA foreign_keys = OFF; DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
		if _, err := EvaluateCheckIn(context.Background(), f.d, checkInNow, CheckInOptions{}); err == nil {
			t.Fatalf("evaluation succeeded without %s", table)
		}
	}
}

// A scheduled Job that has never succeeded is overdue once its first
// scheduled run after creation, plus the usual day of grace, has passed.
func TestCheckInNeverSucceededJobBecomesOverdue(t *testing.T) {
	f := newCheckInFixture(t)
	old := f.job("Never ran", nil)
	young := f.job("Brand new", nil)
	skippedOnly := f.job("Always skipped", nil)
	f.run(skippedOnly, "skipped", 30*time.Hour, nil)
	// Daily at 02:00 and now is 12:00 on the 13th.
	for id, created := range map[int64]time.Time{
		old:         time.Date(2026, 12, 12, 1, 0, 0, 0, time.Local), // first run 12th 02:00, grace ended 13th 02:00
		young:       time.Date(2026, 12, 12, 3, 0, 0, 0, time.Local), // first run 13th 02:00, grace ends 14th 02:00
		skippedOnly: time.Date(2026, 12, 10, 9, 0, 0, 0, time.Local),
	} {
		if _, err := f.d.Exec(`UPDATE jobs SET created_at = ? WHERE id = ?`, created.UTC(), id); err != nil {
			t.Fatal(err)
		}
	}
	p := f.eval(CheckInOptions{})
	slices.Sort(p.StaleJobs)
	if !slices.Equal(p.StaleJobs, []string{"Always skipped", "Never ran"}) {
		t.Fatalf("stale = %v", p.StaleJobs)
	}
}

// A failed Restore Drill raises a critical restore_drill_failed Anomaly, but
// the Global Dead Man's Switch reports backup posture, not drill posture: a
// failed drill must never make the check-in report down (#795).
func TestCheckInIgnoresRestoreDrillFailedAnomalies(t *testing.T) {
	f := newCheckInFixture(t)
	testutil.EnsureScope(t, f.d, "job", 1)
	if _, err := f.d.InsertOpenAnomaly(db.Anomaly{Fingerprint: anomaly.RestoreDrillFailedFingerprint(1, "pg"),
		Detector: anomaly.RestoreDrillFailedName, Severity: "critical", ScopeKind: "job", ScopeID: 1,
		Metric: "restore_drill", Summary: "x", Details: "{}", State: "open", FirstSeenAt: checkInNow, LastSeenAt: checkInNow}); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{TreatPartialUnhealthy: true}); !p.Healthy() || p.CriticalAnomalies != 0 {
		t.Fatalf("failed drill counted against the check-in: %+v", p)
	}
}

// An on-demand Destination (#961) is often powered off, so a failed health
// check alone does not make the posture unhealthy; an open breaker, which
// only repeated failed runs or checks can trip, still does.
func TestCheckInOnDemandDestinationIgnoresFailedHealthCheck(t *testing.T) {
	f := newCheckInFixture(t)
	a := f.job("Appdata", nil)
	f.run(a, "completed", time.Hour, nil)
	dest, err := f.d.GetStorageDestination(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	dest.HealthCheckOnDemand = true
	if err := f.d.UpdateStorageDestination(dest); err != nil {
		t.Fatal(err)
	}
	if err := f.d.UpdateStorageDestinationHealth(f.dest, "failed", "no route to host"); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); !p.Healthy() {
		t.Fatalf("on-demand destination's failed check counted: %+v", p)
	}
	if err := f.d.OpenBreaker(f.dest, 5); err != nil {
		t.Fatal(err)
	}
	if p := f.eval(CheckInOptions{}); p.Healthy() || !slices.Equal(p.UnhealthyDestinations, []string{"NAS"}) {
		t.Fatalf("on-demand destination's open breaker not counted: %+v", p)
	}
}

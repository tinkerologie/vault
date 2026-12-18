package dms

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
	"github.com/tinkerologie/vault/internal/testutil"
)

type serviceFixture struct {
	t    *testing.T
	d    *db.DB
	fake *monitorFake
	svc  *Service
	now  time.Time
	logs []string
	mu   sync.Mutex
}

func newServiceFixture(t *testing.T, replies ...reply) *serviceFixture {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	fake := &monitorFake{replies: replies}
	srv := outboundtest.New(t, fake, map[string]string{"monitor.example": "203.0.113.10"})
	f := &serviceFixture{t: t, d: d, fake: fake, now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	f.svc = NewService(d, "v2026.12.01", srv.Options())
	f.svc.client.sleep = func(context.Context, time.Duration) error { return nil }
	f.svc.now = func() time.Time { return f.now }
	f.svc.logf = func(format string, args ...any) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.logs = append(f.logs, format)
	}
	t.Cleanup(func() { _ = f.svc.Shutdown(context.Background()) })
	return f
}

func (f *serviceFixture) global(mutate func(*db.DeadMansSwitch)) db.DeadMansSwitch {
	f.t.Helper()
	s := db.DeadMansSwitch{Enabled: true, Mode: ModeHealthchecks, Interval: "15m",
		Config: `{"push_url":"https://monitor.example/ping/global-uuid-0001"}`}
	if mutate != nil {
		mutate(&s)
	}
	saved, err := f.d.SaveDeadMansSwitch(s)
	if err != nil {
		f.t.Fatal(err)
	}
	return saved
}

func (f *serviceFixture) reload(id int64) db.DeadMansSwitch {
	f.t.Helper()
	if id == 0 {
		g, err := f.d.GetGlobalDeadMansSwitch()
		if err != nil {
			f.t.Fatal(err)
		}
		return g
	}
	s, err := f.d.GetJobDeadMansSwitch(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *serviceFixture) warnings() []db.ActivityLogEntry {
	f.t.Helper()
	all, err := f.d.ListActivityLogs(100, "system", 0)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []db.ActivityLogEntry
	for _, e := range all {
		if strings.Contains(e.Message, "Dead Man's Switch") {
			out = append(out, e)
		}
	}
	return out
}

func TestGlobalCheckInHealthy(t *testing.T) {
	f := newServiceFixture(t)
	f.global(nil)
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.fake.got()
	if len(got) != 1 || got[0].Path != "/ping/global-uuid-0001" || got[0].Body != "Vault v2026.12.01: OK (no scheduled jobs)" {
		t.Fatalf("requests = %+v", got)
	}
	g := f.reload(0)
	if g.LastStatus != db.DeadMansSwitchOK || g.LastPingAt == nil || !g.LastPingAt.Equal(f.now) {
		t.Fatalf("global = %+v", g)
	}
}

func TestGlobalCheckInDisabledOrUnconfiguredSendsNothing(t *testing.T) {
	f := newServiceFixture(t)
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.global(func(s *db.DeadMansSwitch) { s.Enabled = false })
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.got()) != 0 {
		t.Fatal("disabled switch checked in")
	}
}

func unhealthyPosture(context.Context, *db.DB, time.Time, health.CheckInOptions) (health.CheckInPosture, error) {
	return health.CheckInPosture{JobsMonitored: 1, FailedJobs: []string{"Appdata"}}, nil
}

func TestGlobalCheckInUnhealthySendsFail(t *testing.T) {
	f := newServiceFixture(t)
	f.global(nil)
	f.svc.evaluate = unhealthyPosture
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.fake.got()
	if len(got) != 1 || got[0].Path != "/ping/global-uuid-0001/fail" || got[0].Body != `Vault v2026.12.01: UNHEALTHY: 1 failed job ("Appdata")` {
		t.Fatalf("requests = %+v", got)
	}
	if g := f.reload(0); g.LastStatus != db.DeadMansSwitchUnhealthy || g.LastPingAt == nil {
		t.Fatalf("global = %+v", g)
	}
}

func TestGlobalCheckInUnhealthyWithheld(t *testing.T) {
	f := newServiceFixture(t)
	f.global(func(s *db.DeadMansSwitch) { s.WithholdUnhealthy = true })
	f.svc.evaluate = unhealthyPosture
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.got()) != 0 {
		t.Fatal("withheld check-in was sent")
	}
	if g := f.reload(0); g.LastStatus != db.DeadMansSwitchUnhealthy || g.LastPingAt != nil {
		t.Fatalf("global = %+v", g)
	}
}

func TestGlobalCheckInPassesPartialPolicy(t *testing.T) {
	f := newServiceFixture(t)
	f.global(func(s *db.DeadMansSwitch) { s.TreatPartialUnhealthy = true })
	var gotOpts health.CheckInOptions
	f.svc.evaluate = func(_ context.Context, _ *db.DB, _ time.Time, o health.CheckInOptions) (health.CheckInPosture, error) {
		gotOpts = o
		return health.CheckInPosture{}, nil
	}
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gotOpts.TreatPartialUnhealthy {
		t.Fatal("partial policy not passed to the evaluation")
	}
}

func TestGlobalCheckInEvaluationErrorReportsUnhealthy(t *testing.T) {
	f := newServiceFixture(t)
	f.global(nil)
	f.svc.evaluate = func(context.Context, *db.DB, time.Time, health.CheckInOptions) (health.CheckInPosture, error) {
		return health.CheckInPosture{}, errors.New("database is locked at /mnt/cache/secret/path")
	}
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.fake.got()
	if len(got) != 1 || !strings.HasSuffix(got[0].Path, "/fail") || strings.Contains(got[0].Body, "/mnt") {
		t.Fatalf("requests = %+v", got)
	}
}

func TestDeliveryErrorIsRecordedAndWarnedHourly(t *testing.T) {
	f := newServiceFixture(t, reply{500, "boom"})
	f.global(nil)
	for range 3 {
		if err := f.svc.CheckInGlobal(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	g := f.reload(0)
	if g.LastStatus != db.DeadMansSwitchDeliveryError || !strings.Contains(g.LastError, "HTTP 500") || strings.Contains(g.LastError, "global-uuid") {
		t.Fatalf("global = %+v", g)
	}
	if w := f.warnings(); len(w) != 1 || w[0].Level != "warn" || strings.Contains(w[0].Details, "global-uuid") {
		t.Fatalf("warnings = %+v", w)
	}
	f.now = f.now.Add(61 * time.Minute)
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := f.warnings(); len(w) != 2 {
		t.Fatalf("warnings after an hour = %d", len(w))
	}
}

func TestLockedCredentialsAreSkipped(t *testing.T) {
	f := newServiceFixture(t)
	f.d.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	f.global(nil)
	f.d.SetCredentialKey([]byte("fedcba9876543210fedcba9876543210"))
	if err := f.svc.CheckInGlobal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.got()) != 0 || len(f.logs) == 0 {
		t.Fatalf("locked switch: requests=%d logs=%v", len(f.fake.got()), f.logs)
	}
}

// --- per-Job lifecycle ---

func (f *serviceFixture) jobSwitch(mode string, mutate func(*db.DeadMansSwitch)) int64 {
	f.t.Helper()
	jobID, err := f.d.CreateJob(db.Job{Name: "Appdata", Enabled: true, Schedule: "0 2 * * *"})
	if err != nil {
		f.t.Fatal(err)
	}
	s := db.DeadMansSwitch{JobID: jobID, Enabled: true, Mode: mode, Config: `{"push_url":"https://monitor.example/ping/job-uuid-0002"}`}
	if mutate != nil {
		mutate(&s)
	}
	if _, err := f.d.SaveDeadMansSwitch(s); err != nil {
		f.t.Fatal(err)
	}
	return jobID
}

func (f *serviceFixture) drain() {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.svc.wait(ctx)
}

func TestJobLifecycleHealthchecks(t *testing.T) {
	f := newServiceFixture(t)
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	f.svc.JobStarted(jobID)
	f.svc.JobFinished(JobOutcome{JobID: jobID, JobName: "Appdata", Status: "completed", ItemsTotal: 5, ItemsDone: 5})
	f.drain()
	got := f.fake.got()
	if len(got) != 2 || got[0].Path != "/ping/job-uuid-0002/start" || got[1].Path != "/ping/job-uuid-0002" {
		t.Fatalf("requests = %+v", got)
	}
	if got[1].Body != `Vault v2026.12.01: Job "Appdata": completed (5/5 items)` {
		t.Errorf("body = %q", got[1].Body)
	}
	if s := f.reload(jobID); s.LastStatus != db.DeadMansSwitchOK {
		t.Fatalf("switch = %+v", s)
	}
}

func TestJobOutcomeSignals(t *testing.T) {
	for _, tc := range []struct {
		name           string
		outcome        JobOutcome
		partialHealthy bool
		wantPath       string // "" = withheld
	}{
		{"manual success", JobOutcome{Status: "completed", Manual: true, ItemsTotal: 1, ItemsDone: 1}, false, "/ping/job-uuid-0002"},
		{"partial fails by default", JobOutcome{Status: "partial", ItemsTotal: 5, ItemsDone: 4, ItemsFailed: 1}, false, "/ping/job-uuid-0002/fail"},
		{"partial healthy override", JobOutcome{Status: "partial", ItemsTotal: 5, ItemsDone: 4, ItemsFailed: 1}, true, "/ping/job-uuid-0002"},
		{"failure after final retry", JobOutcome{Status: "failed", ItemsTotal: 5, ItemsFailed: 5}, false, "/ping/job-uuid-0002/fail"},
		{"failure with retry pending", JobOutcome{Status: "failed", RetryPending: true}, false, ""},
		{"skipped first attempt", JobOutcome{Status: "skipped"}, false, ""},
		{"skipped retry, more pending", JobOutcome{Status: "skipped", RetryAttempt: 1, RetryPending: true}, false, ""},
		{"skipped retry closes the chain", JobOutcome{Status: "skipped", RetryAttempt: 2}, false, "/ping/job-uuid-0002/fail"},
		{"user cancel", JobOutcome{Status: "cancelled", UserCancelled: true}, false, ""},
		{"user cancel of a retry", JobOutcome{Status: "cancelled", UserCancelled: true, RetryAttempt: 1}, false, ""},
		{"stall cancel with retry pending", JobOutcome{Status: "cancelled", RetryPending: true}, false, ""},
		{"stall cancel, no retry left", JobOutcome{Status: "cancelled"}, false, "/ping/job-uuid-0002/fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServiceFixture(t)
			jobID := f.jobSwitch(ModeHealthchecks, func(s *db.DeadMansSwitch) { s.PartialHealthy = tc.partialHealthy })
			o := tc.outcome
			o.JobID, o.JobName = jobID, "Appdata"
			f.svc.JobFinished(o)
			f.drain()
			got := f.fake.got()
			if tc.wantPath == "" {
				if len(got) != 0 {
					t.Fatalf("withheld outcome sent %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Path != tc.wantPath {
				t.Fatalf("requests = %+v, want %s", got, tc.wantPath)
			}
		})
	}
}

func TestJobPartialSummary(t *testing.T) {
	f := newServiceFixture(t)
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	f.svc.JobFinished(JobOutcome{JobID: jobID, JobName: "Appdata", Status: "partial", ItemsTotal: 5, ItemsDone: 4, ItemsFailed: 1})
	f.drain()
	if body := f.fake.got()[0].Body; body != `Vault v2026.12.01: Job "Appdata": partial (1/5 items failed)` {
		t.Errorf("body = %q", body)
	}
}

func TestJobStartIsHealthchecksOnly(t *testing.T) {
	f := newServiceFixture(t)
	jobID := f.jobSwitch(ModeUptimeKuma, nil)
	f.svc.JobStarted(jobID)
	f.drain()
	if len(f.fake.got()) != 0 {
		t.Fatal("start sent for Uptime Kuma")
	}
}

func TestJobWithoutSwitchOrDisabledSendsNothing(t *testing.T) {
	f := newServiceFixture(t)
	f.svc.JobStarted(12345)
	f.svc.JobFinished(JobOutcome{JobID: 12345, Status: "completed"})
	jobID := f.jobSwitch(ModeHealthchecks, func(s *db.DeadMansSwitch) { s.Enabled = false })
	f.svc.JobFinished(JobOutcome{JobID: jobID, Status: "completed"})
	f.drain()
	if len(f.fake.got()) != 0 {
		t.Fatal("unconfigured or disabled switch sent")
	}
}

func TestJobDeliveryErrorNeverBlocksAndIsRecorded(t *testing.T) {
	f := newServiceFixture(t, reply{503, ""})
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	block := make(chan struct{})
	f.svc.client.sleep = func(ctx context.Context, _ time.Duration) error {
		<-block
		return nil
	}
	start := time.Now()
	f.svc.JobFinished(JobOutcome{JobID: jobID, JobName: "Appdata", Status: "completed"})
	if time.Since(start) > time.Second {
		t.Fatal("JobFinished blocked the caller")
	}
	close(block)
	f.drain()
	if s := f.reload(jobID); s.LastStatus != db.DeadMansSwitchDeliveryError {
		t.Fatalf("switch = %+v", s)
	}
	if w := f.warnings(); len(w) != 1 || !strings.Contains(w[0].Message, `"Appdata"`) {
		t.Fatalf("warnings = %+v", w)
	}
}

func TestShutdownRefusesNewPingsAndIsBounded(t *testing.T) {
	f := newServiceFixture(t, reply{503, ""})
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	f.svc.client.sleep = func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}
	f.svc.JobFinished(JobOutcome{JobID: jobID, JobName: "Appdata", Status: "completed"})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.svc.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v", err)
	}
	f.svc.JobFinished(JobOutcome{JobID: jobID, JobName: "Appdata", Status: "completed"})
	f.drain()
	if n := len(f.fake.got()); n != 1 {
		t.Fatalf("requests after shutdown = %d", n)
	}
}

// --- the Global loop ---

func TestRunChecksInAfterStartupThenOnInterval(t *testing.T) {
	f := newServiceFixture(t)
	f.global(nil)
	f.svc.now = time.Now
	f.svc.startupDelay = 10 * time.Millisecond
	f.svc.interval = func(string) time.Duration { return 30 * time.Millisecond }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	testutil.Eventually(t, func() bool { return len(f.fake.got()) >= 3 }, 0)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

func TestRunIdlesWhileDisabledAndWakesOnReconfigure(t *testing.T) {
	f := newServiceFixture(t)
	f.svc.now = time.Now
	f.svc.startupDelay = 10 * time.Millisecond
	f.svc.interval = func(string) time.Duration { return time.Hour }
	// Signal each read of the Global switch: once the first read finds it
	// disabled, the loop has no timer and can only wait for a reconfigure.
	loaded := make(chan struct{}, 1)
	read := f.svc.loadGlobal
	f.svc.loadGlobal = func() (db.DeadMansSwitch, error) {
		g, err := read()
		select {
		case loaded <- struct{}{}:
		default:
		}
		return g, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	select {
	case <-loaded:
	case <-time.After(5 * time.Second):
		t.Fatal("Run never read the Global switch")
	}
	if len(f.fake.got()) != 0 {
		t.Fatal("disabled switch checked in")
	}
	f.global(nil)
	f.svc.Reconfigure()
	testutil.Eventually(t, func() bool { return len(f.fake.got()) == 1 }, 0)
	cancel()
	<-done
}

func TestIntervals(t *testing.T) {
	for preset, want := range map[string]time.Duration{"5m": 5 * time.Minute, "15m": 15 * time.Minute, "30m": 30 * time.Minute,
		"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour} {
		if got, ok := ParseInterval(preset); !ok || got != want {
			t.Errorf("%s = %v %v", preset, got, ok)
		}
	}
	for _, bad := range []string{"", "1m", "2h", "15", "-15m"} {
		if _, ok := ParseInterval(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestNilServiceIsSafe(t *testing.T) {
	var s *Service
	s.Reconfigure()
	s.JobStarted(1)
	s.JobFinished(JobOutcome{JobID: 1, Status: "completed"})
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultIntervalFallsBackToFifteenMinutes(t *testing.T) {
	s := NewService(nil, "v", outboundtest.New(t, &monitorFake{}, nil).Options())
	if got := s.interval("1h"); got != time.Hour {
		t.Fatalf("1h = %v", got)
	}
	if got := s.interval("bogus"); got != 15*time.Minute {
		t.Fatalf("bogus = %v", got)
	}
	s.Reconfigure()
	s.Reconfigure() // a pending wake-up already covers the second call
}

func TestStorageFailuresAreReportedNotFatal(t *testing.T) {
	f := newServiceFixture(t)
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	if _, err := f.d.Exec(`DROP TABLE dead_mans_switches`); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.CheckInGlobal(context.Background()); err == nil {
		t.Fatal("CheckInGlobal on a broken database succeeded")
	}
	f.svc.JobStarted(jobID)
	f.svc.JobFinished(JobOutcome{JobID: jobID, Status: "completed"})
	f.drain()
	if len(f.fake.got()) != 0 {
		t.Fatal("sent without a readable switch")
	}
	f.svc.now = time.Now
	f.svc.startupDelay = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	testutil.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, l := range f.logs {
			if strings.Contains(l, "reading global switch") {
				return true
			}
		}
		return false
	}, 0)
	cancel()
	<-done
}

func TestRecordFailureIsLogged(t *testing.T) {
	f := newServiceFixture(t, reply{404, ""})
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	// The ping goes out, but the outcome cannot be stored.
	if _, err := f.d.Exec(`CREATE TRIGGER block_dms BEFORE UPDATE ON dead_mans_switches BEGIN SELECT RAISE(ABORT, 'read only'); END`); err != nil {
		t.Fatal(err)
	}
	f.svc.JobStarted(jobID)
	f.svc.JobFinished(JobOutcome{JobID: jobID, JobName: "Appdata", Status: "completed"})
	f.drain()
	f.global(nil)
	if err := f.svc.CheckInGlobal(context.Background()); err == nil {
		t.Fatal("CheckInGlobal hid a failed record")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var start, outcome bool
	for _, l := range f.logs {
		start = start || strings.Contains(l, "recording job %d start")
		outcome = outcome || strings.Contains(l, "recording job %d outcome")
	}
	if !start || !outcome {
		t.Fatalf("logs = %v", f.logs)
	}
}

func TestLockedJobSwitchIsSkipped(t *testing.T) {
	f := newServiceFixture(t)
	f.d.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	f.d.SetCredentialKey([]byte("fedcba9876543210fedcba9876543210"))
	f.svc.JobStarted(jobID)
	f.svc.JobFinished(JobOutcome{JobID: jobID, Status: "completed"})
	f.drain()
	if len(f.fake.got()) != 0 {
		t.Fatal("locked job switch sent a ping")
	}
}

func TestJobScopeFallsBackToID(t *testing.T) {
	if got := jobScope(db.DeadMansSwitch{JobID: 7}, ""); got != "Job #7" {
		t.Fatalf("scope = %q", got)
	}
}

func TestClosingSummariesSayWhy(t *testing.T) {
	for _, tc := range []struct {
		o    JobOutcome
		want string
	}{
		{JobOutcome{JobName: "A", Status: "skipped", RetryAttempt: 2}, `Job "A": retry 2 skipped (destination unavailable); backup failed`},
		{JobOutcome{JobName: "A", Status: "cancelled"}, `Job "A": stalled and cancelled; backup failed`},
	} {
		if got := jobSummary(tc.o); got != tc.want {
			t.Errorf("summary = %q, want %q", got, tc.want)
		}
	}
}

// One failed read of the Global switch must not end check-ins: the loop
// records the error where the health summary sees it and tries again.
func TestRunRetriesAFailedGlobalRead(t *testing.T) {
	f := newServiceFixture(t)
	f.global(nil)
	f.svc.now = time.Now
	f.svc.startupDelay = time.Millisecond
	f.svc.readRetry = 5 * time.Millisecond
	f.svc.interval = func(string) time.Duration { return time.Hour }
	var mu sync.Mutex
	failures := 3
	real := f.svc.loadGlobal
	f.svc.loadGlobal = func() (db.DeadMansSwitch, error) {
		mu.Lock()
		defer mu.Unlock()
		if failures > 0 {
			failures--
			return db.DeadMansSwitch{}, errors.New("database is locked")
		}
		return real()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	// Wait for the recorded outcome, not just the ping: the OK status is
	// written after the response arrives, so cancelling as soon as the fake
	// server sees the request can leave the earlier read error in place (#911).
	testutil.Eventually(t, func() bool {
		g := f.reload(0)
		return len(f.fake.got()) == 1 && g.LastStatus == db.DeadMansSwitchOK && g.LastError == ""
	}, 0)
	cancel()
	<-done
	if g := f.reload(0); g.LastStatus != db.DeadMansSwitchOK || g.LastError != "" {
		t.Fatalf("after recovery = %+v", g)
	}
}

func TestFailedGlobalReadIsRecordedForTheHealthSummary(t *testing.T) {
	f := newServiceFixture(t)
	f.global(nil)
	f.svc.now = time.Now
	f.svc.readRetry = 2 * time.Millisecond
	var calls atomic.Int32
	f.svc.loadGlobal = func() (db.DeadMansSwitch, error) {
		calls.Add(1)
		return db.DeadMansSwitch{}, errors.New("disk I/O error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	testutil.Eventually(t, func() bool { return calls.Load() >= 3 }, 0)
	cancel()
	<-done
	g := f.reload(0)
	if g.LastStatus != db.DeadMansSwitchDeliveryError || !strings.Contains(g.LastError, "could not be read") {
		t.Fatalf("global = %+v", g)
	}
	o, err := f.d.DeadMansSwitchOverview(context.Background())
	if err != nil || o.DeliveryErrors != 1 {
		t.Fatalf("overview = %+v, %v", o, err)
	}
}

func TestReadBackoffDoublesUpToTheInterval(t *testing.T) {
	s := &Service{readRetry: time.Minute}
	got := []time.Duration{}
	for i := 1; i <= 6; i++ {
		got = append(got, s.readBackoff(i, 15*time.Minute))
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	if !slices.Equal(got, want) {
		t.Fatalf("backoff = %v, want %v", got, want)
	}
}

func TestErrorTextIsPrintableAndShort(t *testing.T) {
	raw := "line one\nline\ttwo\x1b[31m" + strings.Repeat("é", 400)
	got := ErrorText(errors.New(raw))
	if len(got) > MaxErrorBytes || !utf8.ValidString(got) {
		t.Fatalf("len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	for _, r := range got {
		if !unicode.IsPrint(r) {
			t.Fatalf("unprintable %q in %q", r, got)
		}
	}
	if !strings.HasPrefix(got, "line one line two [31m") {
		t.Fatalf("got %q", got)
	}
	if ErrorText(nil) != "" {
		t.Fatal("nil error has text")
	}
}

func TestRecordedErrorsAreSanitised(t *testing.T) {
	f := newServiceFixture(t)
	jobID := f.jobSwitch(ModeHealthchecks, nil)
	sw := f.reload(jobID)
	long := errors.New("bad\n" + strings.Repeat("x", 2000))
	if err := f.svc.record(sw, "Job \"Appdata\"", "", false, long); err != nil {
		t.Fatal(err)
	}
	if got := f.reload(jobID).LastError; len(got) > MaxErrorBytes || strings.ContainsAny(got, "\n") {
		t.Fatalf("last_error = %q", got)
	}
	w := f.warnings()
	if len(w) != 1 || len(w[0].Details) > 1024 || strings.Contains(w[0].Details, `\n`) {
		t.Fatalf("warning = %+v", w)
	}
}

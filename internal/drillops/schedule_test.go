package drillops

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/testutil"
)

// fakeDrills records scheduled drills. block, when set, holds Run until it
// is closed or ctx ends.
type fakeDrills struct {
	mu    sync.Mutex
	reqs  []drill.Request
	err   error
	block chan struct{}
}

func (f *fakeDrills) Run(ctx context.Context, req drill.Request) (db.RestoreDrillRun, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	block, err := f.block, f.err
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return db.RestoreDrillRun{}, ctx.Err()
		}
	}
	return db.RestoreDrillRun{JobID: req.JobID}, err
}

func (f *fakeDrills) requests() []drill.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]drill.Request(nil), f.reqs...)
}

func openDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// scheduledJob creates an enabled Job with a weekly drill schedule and,
// when withRP, a Restore Point.
func scheduledJob(t *testing.T, d *db.DB, name string, withRP bool) (db.Job, int64) {
	t.Helper()
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: name + "-dest", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.CreateJob(db.Job{Name: name, Enabled: true, BackupTypeChain: "full", StorageDestID: destID, DrillSchedule: "0 5 * * 0"})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := d.GetJob(id)
	var rpID int64
	if withRP {
		runID, _ := d.CreateJobRun(db.JobRun{JobID: id, Status: "success", RunType: "backup"})
		if rpID, err = d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: id, BackupType: "full", StoragePath: "/x"}); err != nil {
			t.Fatal(err)
		}
	}
	return job, rpID
}

// recordingWaits replaces the clock: every wait returns at once (unless ctx
// is done) and is recorded.
type recordingWaits struct {
	mu    sync.Mutex
	waits []time.Duration
	hook  func(n int)
}

func (r *recordingWaits) wait(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	r.waits = append(r.waits, d)
	n := len(r.waits)
	hook := r.hook
	r.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return ctx.Err()
}

func (r *recordingWaits) all() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.waits...)
}

func newTestSchedule(t *testing.T, d *db.DB, drills Runner, opts Options) (*Schedule, *recordingWaits) {
	t.Helper()
	s := NewSchedule(d, drills, opts)
	waits := &recordingWaits{}
	s.wait = waits.wait
	s.jitter = func(max time.Duration) time.Duration { return max / 2 }
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s.Run(ctx)
	})
	return s, waits
}

func activity(t *testing.T, d *db.DB) []db.ActivityLogEntry {
	t.Helper()
	entries, err := d.ListActivityLogs(50, "restore", 0)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func hasActivity(t *testing.T, d *db.DB, level, text string) bool {
	t.Helper()
	for _, e := range activity(t, d) {
		if e.Level == level && strings.Contains(e.Message, text) {
			return true
		}
	}
	return false
}

// A due drill waits a jitter, then drills the Job's latest Restore Point as
// a scheduled drill.
func TestScheduledDrillRunsTheLatestRestorePointAfterJitter(t *testing.T) {
	d := openDB(t)
	job, rpID := scheduledJob(t, d, "dbs", true)
	drills := &fakeDrills{}
	s, waits := newTestSchedule(t, d, drills, Options{MaxJitter: 4 * time.Minute})

	s.Trigger(job.ID)
	s.Wait()
	reqs := drills.requests()
	if len(reqs) != 1 || reqs[0].JobID != job.ID || reqs[0].RestorePoint.ID != rpID || reqs[0].Trigger != db.DrillTriggerScheduled {
		t.Fatalf("requests = %+v", reqs)
	}
	if w := waits.all(); len(w) != 1 || w[0] != 2*time.Minute {
		t.Fatalf("waits = %v, want one 2m jitter", w)
	}
}

// While a Backup Run or Restore Run uses the Destination the drill defers,
// logs once, and runs when the Destination is free.
func TestScheduledDrillDefersWhileTheDestinationIsBusy(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	busy, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "running", RunType: "restore"})
	if err != nil {
		t.Fatal(err)
	}
	drills := &fakeDrills{}
	s, waits := newTestSchedule(t, d, drills, Options{MaxJitter: time.Minute, DeferRetry: 10 * time.Minute, MaxDefer: time.Hour})
	waits.hook = func(n int) {
		if n == 3 { // jitter, then two deferral waits
			if err := d.UpdateJobRun(db.JobRun{ID: busy, Status: "completed"}); err != nil {
				t.Error(err)
			}
		}
	}
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 1 {
		t.Fatalf("drill did not run after the Destination freed: %+v", drills.requests())
	}
	if w := waits.all(); len(w) != 3 || w[1] != 10*time.Minute || w[2] != 10*time.Minute {
		t.Fatalf("waits = %v", w)
	}
	deferred := 0
	for _, e := range activity(t, d) {
		if strings.Contains(e.Message, "deferred") {
			deferred++
		}
	}
	if deferred != 1 {
		t.Fatalf("deferral logged %d times, want once: %+v", deferred, activity(t, d))
	}
}

// A Destination that stays busy past the bound skips this time, with a
// warning, and never drills.
func TestScheduledDrillSkipsWhenTheDestinationStaysBusy(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	if _, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "running", RunType: "backup"}); err != nil {
		t.Fatal(err)
	}
	drills := &fakeDrills{}
	s, waits := newTestSchedule(t, d, drills, Options{DeferRetry: 10 * time.Minute, MaxDefer: 30 * time.Minute})
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 0 {
		t.Fatal("drilled while the Destination was busy")
	}
	if w := waits.all(); len(w) != 4 { // jitter + 3 deferrals of 10m
		t.Fatalf("waits = %v", w)
	}
	if !hasActivity(t, d, "warn", "skipped") {
		t.Fatalf("no skip warning: %+v", activity(t, d))
	}
}

// A second trigger while one is waiting is coalesced: a slow Destination or
// a long drill never piles up drills of one Job.
func TestScheduledDrillCoalescesPerJob(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	drills := &fakeDrills{block: make(chan struct{})}
	s, _ := newTestSchedule(t, d, drills, Options{})
	unblock := sync.OnceFunc(func() { close(drills.block) })
	t.Cleanup(unblock)
	s.Trigger(job.ID)
	testutil.Eventually(t, func() bool { return len(drills.requests()) > 0 }, 0)
	s.Trigger(job.ID)
	unblock()
	s.Wait()
	if n := len(drills.requests()); n != 1 {
		t.Fatalf("drills = %d, want 1", n)
	}
	// Once finished, the next time runs again.
	s.Trigger(job.ID)
	s.Wait()
	if n := len(drills.requests()); n != 2 {
		t.Fatalf("drills = %d, want 2", n)
	}
}

// Nothing to drill, a Job that changed since the entry fired, or a drill
// error is logged and never retried.
func TestScheduledDrillSkips(t *testing.T) {
	d := openDB(t)
	noRP, _ := scheduledJob(t, d, "empty", false)
	withRP, _ := scheduledJob(t, d, "dbs", true)
	unscheduled, _ := scheduledJob(t, d, "manual", true)
	unscheduled.DrillSchedule = ""
	if err := d.UpdateJob(unscheduled); err != nil {
		t.Fatal(err)
	}
	drills := &fakeDrills{err: drill.ErrNoDatabaseDumps}
	s, _ := newTestSchedule(t, d, drills, Options{})

	s.Trigger(noRP.ID)
	s.Trigger(unscheduled.ID)
	s.Trigger(9999)
	s.Wait()
	if n := len(drills.requests()); n != 0 {
		t.Fatalf("drilled %d times", n)
	}
	if !hasActivity(t, d, "info", "no Restore Point") {
		t.Fatalf("no-RP entry missing: %+v", activity(t, d))
	}

	s.Trigger(withRP.ID)
	s.Wait()
	if !hasActivity(t, d, "info", "no Database Dumps") {
		t.Fatalf("no-dumps entry missing: %+v", activity(t, d))
	}
	drills.mu.Lock()
	drills.err = errors.New("database is locked")
	drills.mu.Unlock()
	s.Trigger(withRP.ID)
	s.Wait()
	if !hasActivity(t, d, "warn", "database is locked") {
		t.Fatalf("error entry missing: %+v", activity(t, d))
	}
}

// Shutdown ends a waiting drill without running it and refuses new ones.
func TestScheduledDrillStopsAtShutdown(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	drills := &fakeDrills{}
	s := NewSchedule(d, drills, Options{MaxJitter: time.Hour})
	s.jitter = func(max time.Duration) time.Duration { return max }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	s.Trigger(job.ID)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	s.Trigger(job.ID)
	s.Wait()
	if n := len(drills.requests()); n != 0 {
		t.Fatalf("drilled %d times during shutdown", n)
	}
}

func TestDefaultJitterIsBounded(t *testing.T) {
	for range 100 {
		if j := randomJitter(time.Minute); j < 0 || j >= time.Minute {
			t.Fatalf("jitter = %v", j)
		}
	}
	if randomJitter(0) != 0 {
		t.Fatal("zero bound gave a jitter")
	}
}

// A Job moved to another Destination while deferring is checked against the
// new one; a Job whose schedule is cleared while deferring stops waiting.
func TestScheduledDrillRereadsTheJobWhileDeferring(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	busyDest := job.StorageDestID
	freeDest, err := d.CreateStorageDestination(db.StorageDestination{Name: "free", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	// The running backup belongs to another Job on the old Destination.
	other, err := d.CreateJob(db.Job{Name: "other", Enabled: true, BackupTypeChain: "full", StorageDestID: busyDest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateJobRun(db.JobRun{JobID: other, Status: "running", RunType: "backup"}); err != nil {
		t.Fatal(err)
	}
	drills := &fakeDrills{}
	s, waits := newTestSchedule(t, d, drills, Options{DeferRetry: 10 * time.Minute, MaxDefer: time.Hour})
	waits.hook = func(n int) {
		if n == 2 { // first deferral wait: move the Job and place a newer Restore Point on freeDest
			moved, _ := d.GetJob(job.ID)
			moved.StorageDestID = freeDest
			if err := d.UpdateJob(moved); err != nil {
				t.Error(err)
			}
			runID, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "success", RunType: "backup"})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := d.CreateRestorePoint(db.RestorePoint{
				JobRunID:      runID,
				JobID:         job.ID,
				StorageDestID: freeDest,
				BackupType:    "full",
				StoragePath:   "/free",
			}); err != nil {
				t.Error(err)
			}
		}
	}
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 1 {
		t.Fatalf("drill did not run once the Job moved to a free Destination: waits %v", waits.all())
	}

	waits.hook = func(n int) {
		if n == 4 { // jitter of the second trigger, then a deferral wait
			cleared, _ := d.GetJob(job.ID)
			cleared.StorageDestID = busyDest
			cleared.DrillSchedule = ""
			if err := d.UpdateJob(cleared); err != nil {
				t.Error(err)
			}
		}
	}
	moved, _ := d.GetJob(job.ID)
	moved.StorageDestID = busyDest
	if err := d.UpdateJob(moved); err != nil {
		t.Fatal(err)
	}
	// Make the latest Restore Point point back at busyDest so the second trigger defers.
	runID2, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "success", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      runID2,
		JobID:         job.ID,
		StorageDestID: busyDest,
		BackupType:    "full",
		StoragePath:   "/busy2",
	}); err != nil {
		t.Fatal(err)
	}
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 1 {
		t.Fatal("drilled after the schedule was cleared")
	}
}

// A scheduled Restore Drill checks contention on the Destination holding the
// target Restore Point (e.g. a Secondary Destination after a partial run),
// rather than only checking the Job's Primary Destination.
func TestScheduledDrillChecksRestorePointDestination(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "multi-dest-drill", false)
	secDest, err := d.CreateStorageDestination(db.StorageDestination{Name: "sec", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	// Latest (and only) Restore Point lives on the Secondary Destination.
	rpRun, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "partial", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      rpRun,
		JobID:         job.ID,
		StorageDestID: secDest,
		BackupType:    "full",
		StoragePath:   "/sec-copy",
	}); err != nil {
		t.Fatal(err)
	}
	// Another Job has an active Backup Run on secDest while job.StorageDestID (Primary) is idle.
	otherJob, err := d.CreateJob(db.Job{Name: "sec-writer", Enabled: true, BackupTypeChain: "full", StorageDestID: secDest})
	if err != nil {
		t.Fatal(err)
	}
	activeRunID, err := d.CreateJobRun(db.JobRun{JobID: otherJob, Status: "running", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}

	drills := &fakeDrills{}
	s, waits := newTestSchedule(t, d, drills, Options{DeferRetry: 10 * time.Minute, MaxDefer: time.Hour})
	waits.hook = func(n int) {
		if n == 2 { // finish the active run on secDest after the first deferral wait
			_ = d.UpdateJobRun(db.JobRun{ID: activeRunID, JobID: otherJob, Status: "completed"})
		}
	}
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 1 {
		t.Fatalf("expected drill to run once secDest cleared, got %d requests", len(drills.requests()))
	}
	if len(waits.all()) < 2 {
		t.Fatalf("expected at least one deferral while secDest was busy, waits=%v", waits.all())
	}
}

// With Restore Drills turned off (#855) a due drill does nothing and writes
// no Activity Log entry; the Job keeps its schedule, and the next due drill
// after they are turned on runs.
func TestScheduledDrillPausedWhileDrillsAreOff(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	if err := d.SetSetting(drill.SettingEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	drills := &fakeDrills{}
	s, _ := newTestSchedule(t, d, drills, Options{})
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 0 || len(activity(t, d)) != 0 {
		t.Fatalf("requests = %+v activity = %+v", drills.requests(), activity(t, d))
	}
	if j, _ := d.GetJob(job.ID); j.DrillSchedule != "0 5 * * 0" {
		t.Fatalf("schedule = %q", j.DrillSchedule)
	}
	if err := d.SetSetting(drill.SettingEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	s.Trigger(job.ID)
	s.Wait()
	if len(drills.requests()) != 1 {
		t.Fatalf("requests after turning on = %+v", drills.requests())
	}
}

// A drill turned off between the check and the start is not logged as a
// failure to start.
func TestScheduledDrillDisabledAtStartIsQuiet(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	drills := &fakeDrills{err: drill.ErrDisabled}
	s, _ := newTestSchedule(t, d, drills, Options{})
	s.Trigger(job.ID)
	s.Wait()
	if hasActivity(t, d, "warn", "could not start") {
		t.Fatalf("activity = %+v", activity(t, d))
	}
}

// A PBS Destination has no Restore Drills: the drill tests the copy on another
// Destination, and says so (#1127).
func TestScheduledDrillPassesOverPBS(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "dbs", true)
	pbsID, err := d.CreateStorageDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "completed", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	point := func(dest int64) int64 {
		id, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: job.ID, StorageDestID: dest, BackupType: "full", StoragePath: "x"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	want := point(job.StorageDestID)
	point(pbsID)
	job.StorageDestID = pbsID // PBS is the Primary Destination, so its point leads
	if err := d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	drills := &fakeDrills{}
	s, _ := newTestSchedule(t, d, drills, Options{MaxJitter: time.Minute})
	s.Trigger(job.ID)
	s.Wait()
	if reqs := drills.requests(); len(reqs) != 1 || reqs[0].RestorePoint.ID != want {
		t.Fatalf("requests = %+v, want Restore Point %d", reqs, want)
	}
	if !hasActivity(t, d, "info", `"Backup Server" does not support Restore Drills`) {
		t.Errorf("activity = %+v", activity(t, d))
	}
}

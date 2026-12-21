package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// markCachedUnhealthy gives a Destination the state the daily health check
// leaves on a NAS that sleeps through it (#961): a failed last check and an
// open circuit breaker.
func markCachedUnhealthy(t *testing.T, d *db.DB, destID int64) {
	t.Helper()
	if err := d.UpdateStorageDestinationHealth(destID, "failed", "dial tcp: connect: no route to host"); err != nil {
		t.Fatal(err)
	}
	if err := d.OpenBreaker(destID, 5); err != nil {
		t.Fatal(err)
	}
}

// A NAS that the daily health check found offline, but that woke for its
// backup window, still receives the Backup Run: the run checks the
// Destination afresh at run start and ignores the cached result (#961).
func TestRunStartCheckIgnoresCachedUnhealthyStatus(t *testing.T) {
	r, d := newTestRunner(t)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})
	job, _ := d.GetJob(jobID)
	markCachedUnhealthy(t, d, job.StorageDestID)

	r.RunJob(jobID)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed (log: %s)", run.Status, d458RunLogText(t, d, run.ID))
	}
	if rp, err := d.GetLastRestorePointForDest(jobID, job.StorageDestID); err != nil || rp.ID == 0 {
		t.Fatalf("no Restore Point on the woken Destination: %+v, %v", rp, err)
	}
	logText := d458RunLogText(t, d, run.ID)
	if !strings.Contains(logText, "reachable at run start") {
		t.Fatalf("run log does not record the run-start check:\n%s", logText)
	}
}

// A Destination that is still offline when the run starts fails with a clear
// error after a short retry with backoff.
func TestRunStartCheckFailsOfflineDestinationAfterRetries(t *testing.T) {
	r, d := newTestRunner(t)
	var slept []time.Duration
	r.sleep = func(_ context.Context, dur time.Duration) error { slept = append(slept, dur); return nil }
	missing := filepath.Join(t.TempDir(), "nas-asleep")
	jobID := d458Seed(t, d, missing, d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})

	r.RunJobManual(jobID)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "skipped" {
		t.Fatalf("run status = %q, want skipped", run.Status)
	}
	if len(run.Destinations) != 1 || run.Destinations[0].Status != "failed" {
		t.Fatalf("destinations = %+v", run.Destinations)
	}
	errMsg := run.Destinations[0].Error
	if !strings.Contains(errMsg, "offline at run start") || !strings.Contains(errMsg, "3 attempts") {
		t.Fatalf("destination error = %q, want a clear offline-at-run-start error", errMsg)
	}
	if len(slept) != 2 || slept[0] != 2*time.Second || slept[1] != 4*time.Second {
		t.Fatalf("backoff = %v, want [2s 4s]", slept)
	}
}

// A NAS that is still booting when the run starts is caught by the retry.
func TestRunStartCheckRetriesUntilJustWokenDestinationAnswers(t *testing.T) {
	r, d := newTestRunner(t)
	booting := filepath.Join(t.TempDir(), "nas-booting")
	r.sleep = func(context.Context, time.Duration) error { return os.MkdirAll(booting, 0o750) }
	jobID := d458Seed(t, d, booting, d458Job{items: []db.JobItem{d458FolderItem(t, "appdata")}})

	r.RunJob(jobID)

	run := d458LatestRun(t, d, jobID)
	if run.Status != "completed" {
		t.Fatalf("run status = %q, want completed (log: %s)", run.Status, d458RunLogText(t, d, run.ID))
	}
	if logText := d458RunLogText(t, d, run.ID); !strings.Contains(logText, "attempt 2 of 3") {
		t.Fatalf("run log does not record the retry:\n%s", logText)
	}
}

// The run-start check is bounded by the run's context: cancelling it stops
// the retry instead of waiting out the backoff.
func TestRunStartCheckStopsWhenTheRunContextEnds(t *testing.T) {
	r, _ := newTestRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	sleeps := 0
	r.sleep = func(ctx context.Context, _ time.Duration) error { sleeps++; cancel(); return ctx.Err() }
	target := fanoutTarget{
		dest: db.StorageDestination{ID: 1, Name: "nas", Type: "local", Config: `{"path":"` + filepath.Join(t.TempDir(), "gone") + `"}`},
		role: db.JobRunDestRolePrimary,
	}

	targets := []fanoutTarget{target}
	r.checkFanoutTargetsAtRunStart(ctx, targets)

	if sleeps != 1 {
		t.Fatalf("sleeps = %d, want the retry to stop after the first cancelled backoff", sleeps)
	}
	if err := targets[0].preflightErr; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "after 1 attempt:") {
		t.Fatalf("preflightErr = %v, want a cancelled check after 1 attempt", err)
	}
}

// The periodic health check leaves an on-demand Destination alone (#961):
// no probe, no failure, no breaker trip and no health activity, so a NAS
// that is powered off between backup windows raises nothing. Check now
// still probes it, because the operator asked.
func TestPeriodicHealthCheckSkipsOnDemandDestination(t *testing.T) {
	r, d := newTestRunner(t)
	asleep := filepath.Join(t.TempDir(), "nas-asleep")
	id, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "rtc-nas", Type: "local", Config: `{"path":"` + asleep + `"}`, HealthCheckOnDemand: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	for range 5 {
		r.RunHealthChecks()
	}

	got, _ := d.GetStorageDestination(id)
	if got.LastHealthCheckAt != nil || got.LastHealthCheckStatus != "" || got.ConsecutiveFailures != 0 || got.BreakerState == "open" {
		t.Fatalf("periodic check touched an on-demand Destination: %+v", got)
	}
	if activity := d458ActivityText(t, d); strings.Contains(activity, "rtc-nas") {
		t.Fatalf("periodic check logged activity for an on-demand Destination:\n%s", activity)
	}

	if status, _ := r.CheckStorageDestination(got); status != "failed" {
		t.Fatalf("Check now status = %q, want failed", status)
	}
}

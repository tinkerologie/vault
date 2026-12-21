package runner

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/ctxutil"
	"github.com/tinkerologie/vault/internal/db"
)

// runStartCheckBackoff is the wait before each retry of the run-start
// Destination check (#961). A NAS woken by an RTC alarm just before its
// backup window may still be starting its file service, so a failed first
// probe is retried a few seconds later. Each probe is bounded by
// preflightTimeout, so a Destination that never answers costs at most
// len(backoff)+1 probes plus about six seconds of waiting.
var runStartCheckBackoff = []time.Duration{2 * time.Second, 4 * time.Second}

// runStartCheckAttempts is how many times the run-start check probes a
// Destination before failing it.
var runStartCheckAttempts = len(runStartCheckBackoff) + 1

// checkFanoutTargetsAtRunStart checks every target Destination afresh, in
// parallel, so a run waits for the slowest Destination rather than the sum.
func (r *Runner) checkFanoutTargetsAtRunStart(ctx context.Context, targets []fanoutTarget) {
	var wg sync.WaitGroup
	for i := range targets {
		if targets[i].preflightErr != nil {
			continue
		}
		wg.Go(func() { r.checkFanoutTargetHealth(ctx, &targets[i]) })
	}
	wg.Wait()
}

// checkFanoutTargetHealth decides whether a Destination takes part in the
// run from a fresh connection test only (#961). A cached failure from the
// periodic health check or an open circuit breaker never skips it: the
// Destination fails only when it does not answer now.
func (r *Runner) checkFanoutTargetHealth(ctx context.Context, t *fanoutTarget) {
	t.breakerOpen = r.breaker.IsOpen(t.dest)
	cachedUnhealthy := t.breakerOpen || t.dest.LastHealthCheckStatus == "failed"
	attempt, err := r.probeAtRunStart(ctx, t)
	if ctx.Err() != nil {
		// The run was cancelled: that says nothing about the Destination.
		t.preflightErr = fmt.Errorf("run cancelled while checking destination %q: %w", t.dest.Name, ctx.Err())
		return
	}
	if err != nil {
		t.preflightErr = fmt.Errorf("destination %q is offline at run start: no answer after %d attempt%s: %w", t.dest.Name, attempt, plural(attempt), err)
		r.breaker.RecordFailure(r.db, t.dest)
		r.saveRunStartHealth(t.dest, "failed", redactStorageError(err.Error()))
		return
	}
	// An answer is not a delivered backup: a Destination can answer and
	// still refuse uploads, so the breaker's failure count is left for the
	// run's delivery outcome to settle.
	r.saveRunStartHealth(t.dest, "ok", "")
	t.startCheckNote = fmt.Sprintf("Destination %q (%s) reachable at run start (attempt %d of %d)", t.dest.Name, t.role, attempt, runStartCheckAttempts)
	if cachedUnhealthy {
		t.startCheckNote += "; the earlier unhealthy health check result was ignored"
	}
}

// saveRunStartHealth records a run-start check as the last health check of
// an on-demand Destination, whose card otherwise has no recent result. Other
// Destinations keep their periodic result, which only a delivered backup
// clears (#729).
func (r *Runner) saveRunStartHealth(dest db.StorageDestination, status, errMsg string) {
	if !dest.HealthCheckOnDemand {
		return
	}
	if err := r.db.UpdateStorageDestinationHealth(dest.ID, status, errMsg); err != nil {
		log.Printf("runner: run-start check: saving the result for %q (id=%d): %v", dest.Name, dest.ID, err)
		return
	}
	r.broadcastStorageHealth(dest.ID, status, errMsg)
}

// cancelRunStartCheck cancels jobID's run while it is still checking its
// Destinations, before the run is recorded. It reports whether it did.
func (r *Runner) cancelRunStartCheck(jobID int64) bool {
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	if r.startCheckCancel == nil || r.startCheckJobID != jobID {
		return false
	}
	r.statusMu.Lock()
	if r.currentRun != nil && r.currentRun.JobID == jobID && r.currentRun.RunID == 0 {
		r.currentRun.Cancelling = true
	}
	r.statusMu.Unlock()
	r.startCheckCancel()
	return true
}

// withdrawRunStartCancel stops CancelJob reaching the run through its
// pre-run cancel, before the run records its end. It
// reports false when a cancel already landed: the run must then stop
// without recording anything.
func (r *Runner) withdrawRunStartCancel(ctx context.Context) bool {
	r.cancelMu.Lock()
	r.startCheckJobID, r.startCheckCancel = 0, nil
	r.cancelMu.Unlock()
	return ctx.Err() == nil
}

// recordRunHandingOverCancel records the run and, in the same critical
// section, hands CancelJob over from the run's pre-run cancel to its
// recorded-run cancel, so Cancel works at every point of the run (#971).
// When a cancel already landed it records nothing and reports ok=false.
func (r *Runner) recordRunHandingOverCancel(ctx context.Context, cancel context.CancelFunc, run db.JobRun) (runID int64, ok bool, err error) {
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	r.startCheckJobID, r.startCheckCancel = 0, nil
	if ctx.Err() != nil {
		return 0, false, nil
	}
	runID, err = r.db.CreateJobRun(run)
	if err != nil {
		return 0, false, err
	}
	r.cancelFn, r.cancellingJobID, r.cancellingRunID = cancel, run.JobID, runID
	r.statusMu.Lock()
	if r.currentRun != nil && r.currentRun.JobID == run.JobID {
		r.currentRun.RunID = runID
	}
	r.statusMu.Unlock()
	return runID, true, nil
}

// showRecordedRun replaces the Status with the recorded run's, keeping an
// operator cancel that already landed so the run ends as one (#971).
func (r *Runner) showRecordedRun(s *RunStatus) {
	r.statusMu.Lock()
	if r.currentRun != nil && r.currentRun.Cancelling && r.currentRun.RunID == s.RunID {
		s.Cancelling = true
	}
	r.currentRun = s
	r.statusMu.Unlock()
	r.progress.reset()
}

// announceRunStartChecks shows the run as running, in the
// checking_destinations phase, while it checks its Destinations and before
// it is recorded (#961): the Status and a job_run_started event without a
// run_id, so the UI shows the run and its Cancel button. The returned func
// ends that state for a run that is never recorded; ended reports that the
// caller already announced the run's end.
func (r *Runner) announceRunStartChecks(job db.Job) (finish func(cancelled, ended bool)) {
	now := time.Now().UTC().Format(time.RFC3339)
	r.setRunStatus(&RunStatus{
		Active:         true,
		JobID:          job.ID,
		JobName:        job.Name,
		RunType:        "backup",
		StartedAt:      now,
		Phase:          runPhaseCheckingDestinations,
		PhaseStartedAt: now,
	})
	r.broadcast(map[string]any{
		"type":       "job_run_started",
		"job_id":     job.ID,
		"job_name":   job.Name,
		"run_type":   "backup",
		"started_at": now,
		"phase":      runPhaseCheckingDestinations,
	})
	return func(cancelled, ended bool) {
		r.setRunStatus(nil)
		if ended {
			return
		}
		status := "not_started"
		if cancelled {
			status = "cancelled"
		}
		r.broadcast(map[string]any{
			"type":     "job_run_completed",
			"job_id":   job.ID,
			"run_type": "backup",
			"status":   status,
		})
	}
}

// setRunStartCheck publishes (or, with a nil cancel, withdraws) the cancel
// of a run that is checking its Destinations.
func (r *Runner) setRunStartCheck(jobID int64, cancel context.CancelFunc) {
	r.cancelMu.Lock()
	r.startCheckJobID, r.startCheckCancel = jobID, cancel
	r.cancelMu.Unlock()
}

// probeAtRunStart runs the bounded connection test up to
// runStartCheckAttempts times with backoff, stopping early when ctx ends.
// It returns the attempt that answered, or the last error.
func (r *Runner) probeAtRunStart(ctx context.Context, t *fanoutTarget) (int, error) {
	sleep := r.sleep
	if sleep == nil {
		sleep = ctxutil.Sleep
	}
	attempt := 1
	for {
		err := preflight(ctx, t.dest, r.backgroundWork.Go)
		if err == nil || attempt == runStartCheckAttempts || ctx.Err() != nil {
			return attempt, err
		}
		if serr := sleep(ctx, runStartCheckBackoff[attempt-1]); serr != nil {
			return attempt, serr
		}
		attempt++
	}
}

// runPhaseCheckingDestinations is the Status phase of a run that is checking
// its Destinations, before the run is recorded (#961).
const runPhaseCheckingDestinations = "checking_destinations"

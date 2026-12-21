package runner

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/ctxutil"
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
	if err != nil {
		t.preflightErr = fmt.Errorf("destination %q is offline at run start: no answer after %d attempt%s: %w", t.dest.Name, attempt, plural(attempt), err)
		r.breaker.RecordFailure(r.db, t.dest)
		return
	}
	t.startCheckNote = fmt.Sprintf("Destination %q (%s) reachable at run start (attempt %d of %d)", t.dest.Name, t.role, attempt, runStartCheckAttempts)
	if cachedUnhealthy {
		t.startCheckNote += "; the earlier unhealthy health check result was ignored"
	}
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

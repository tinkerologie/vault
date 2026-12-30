// Package drillops connects Restore Drills (#793, ADR 0016) to the rest of
// the daemon (#795): it runs the drills a Job's drill_schedule asks for, and
// turns finished drills into Notification Channel alerts and
// restore_drill_failed Anomalies. It uses the drill package only through
// Service.Run and Service.AddObserver.
package drillops

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/ctxutil"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
)

// Runner is the part of drill.Service a schedule uses. Run waits for any
// running drill first, so drills stay one at a time per host.
type Runner interface {
	Run(ctx context.Context, req drill.Request) (db.RestoreDrillRun, error)
}

// Options bound a scheduled drill's waiting. The zero value of a field means
// its default.
type Options struct {
	// MaxJitter is the most a due drill waits before it starts, so Jobs that
	// share a schedule (the weekly preset) do not all start at once.
	// Default 10 minutes.
	MaxJitter time.Duration
	// DeferRetry is how often a deferred drill checks its Destination
	// again. Default 10 minutes.
	DeferRetry time.Duration
	// MaxDefer is how long a drill defers before it skips this time.
	// Default 6 hours.
	MaxDefer time.Duration
}

func (o Options) withDefaults() Options {
	if o.MaxJitter <= 0 {
		o.MaxJitter = 10 * time.Minute
	}
	if o.DeferRetry <= 0 {
		o.DeferRetry = 10 * time.Minute
	}
	if o.MaxDefer <= 0 {
		o.MaxDefer = 6 * time.Hour
	}
	return o
}

// Schedule runs scheduled Restore Drills. The scheduler calls Trigger when a
// Job's drill_schedule is due. Each due drill:
//
//   - waits a random jitter of up to MaxJitter;
//   - re-reads the Job, and does nothing if it was disabled or its drill
//     schedule removed meanwhile;
//   - defers, with one Activity Log entry, while a Backup Run or Restore Run
//     uses the Job's Destination, checking every DeferRetry and skipping
//     this time after MaxDefer;
//   - drills the Job's latest Restore Point through Runner.Run.
//
// At most one scheduled drill per Job is pending at a time; a trigger while
// one waits or runs is dropped. Manual drills never pass through here. The
// idle cost is nothing: goroutines exist only while a drill is due.
type Schedule struct {
	db     *db.DB
	drills Runner
	opts   Options

	// Seams for tests.
	jitter func(max time.Duration) time.Duration
	wait   func(ctx context.Context, d time.Duration) error

	base   context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	pending map[int64]bool
	wg      sync.WaitGroup
}

// NewSchedule returns a Schedule that runs drills with drills.
func NewSchedule(database *db.DB, drills Runner, opts Options) *Schedule {
	base, cancel := context.WithCancel(context.Background())
	return &Schedule{
		db:      database,
		drills:  drills,
		opts:    opts.withDefaults(),
		jitter:  randomJitter,
		wait:    ctxutil.Sleep,
		base:    base,
		cancel:  cancel,
		pending: map[int64]bool{},
	}
}

// Trigger starts the scheduled drill of a Job in the background and returns
// at once. It is the scheduler's DrillRunner.
func (s *Schedule) Trigger(jobID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base.Err() != nil {
		return
	}
	if s.pending[jobID] {
		log.Printf("drill schedule: job %d: the previous scheduled Restore Drill is still waiting or running; skipping this one", jobID)
		return
	}
	s.pending[jobID] = true
	s.wg.Go(func() {
		defer func() {
			s.mu.Lock()
			delete(s.pending, jobID)
			s.mu.Unlock()
		}()
		s.run(s.base, jobID)
	})
}

// Run blocks until ctx ends, then stops waiting drills and waits for every
// scheduled drill to return. A drill already running is cancelled by the
// Runner's own shutdown (daemon drain).
func (s *Schedule) Run(ctx context.Context) {
	<-ctx.Done()
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

// Wait blocks until every scheduled drill has returned. Tests use it.
func (s *Schedule) Wait() { s.wg.Wait() }

func (s *Schedule) run(ctx context.Context, jobID int64) {
	if s.wait(ctx, s.jitter(s.opts.MaxJitter)) != nil {
		return
	}
	// Turned off (#855): the schedule is kept and does nothing until
	// Restore Drills are turned on again.
	if !drill.Enabled(s.db) {
		log.Printf("drill schedule: job %d: Restore Drills are turned off; skipping this one", jobID)
		return
	}
	job, ok := s.currentJob(jobID)
	if !ok {
		return
	}
	if !s.waitForDestination(ctx, job) {
		return
	}
	rp, skipped, err := drill.LatestRestorePoint(ctx, s.db, job)
	if err != nil {
		s.activity("info", job, "skipped: the Job has no Restore Point yet")
		return
	}
	if skipped != "" {
		s.activity("info", job, fmt.Sprintf("tests the backup on another Destination: %q does not support Restore Drills", skipped))
	}
	_, err = s.drills.Run(ctx, drill.Request{JobID: job.ID, RestorePoint: rp, Trigger: db.DrillTriggerScheduled})
	switch {
	case err == nil, ctx.Err() != nil, errors.Is(err, drill.ErrDisabled):
	case errors.Is(err, drill.ErrNoDatabaseDumps):
		s.activity("info", job, "skipped: the latest Restore Point has no Database Dumps")
	case errors.Is(err, drill.ErrLegacyRestorePoint):
		s.activity("info", job, "skipped: the latest Restore Point is imported AppData Backup history")
	default:
		s.activity("warn", job, "could not start: "+err.Error())
	}
}

// currentJob reloads the Job: the schedule may have changed since its entry
// fired.
func (s *Schedule) currentJob(jobID int64) (db.Job, bool) {
	job, err := s.db.GetJob(jobID)
	if err != nil {
		log.Printf("drill schedule: job %d: %v", jobID, err)
		return db.Job{}, false
	}
	return job, job.Enabled && job.DrillSchedule != "" && !job.IsLegacyHistory()
}

// waitForDestination defers while a Backup Run or Restore Run uses the
// Destination holding the Job's target Restore Point (falling back to the Job's
// Primary Destination when no Restore Point exists yet). It reports false when
// the drill should not run: the wait ended, the bound passed, or the Job changed.
func (s *Schedule) waitForDestination(ctx context.Context, job db.Job) bool {
	var deferred time.Duration
	for {
		destID := job.StorageDestID
		if rp, _, rpErr := drill.LatestRestorePoint(ctx, s.db, job); rpErr == nil {
			destID = db.EffectiveStorageDestID(rp, job)
		}
		active, err := s.db.CountActiveRunsOnDestination(ctx, destID)
		if err != nil {
			// The drill only reads, so an unreadable count does not stop it.
			log.Printf("drill schedule: job %d: checking the Destination: %v", job.ID, err)
			return ctx.Err() == nil
		}
		if active == 0 {
			return true
		}
		if deferred >= s.opts.MaxDefer {
			s.activity("warn", job, fmt.Sprintf("skipped: a Backup Run or Restore Run kept the Destination busy for %s; it runs at the next scheduled time", s.opts.MaxDefer))
			return false
		}
		if deferred == 0 {
			s.activity("info", job, fmt.Sprintf("deferred: a Backup Run or Restore Run is using the same Destination; Vault checks again every %s", s.opts.DeferRetry))
		}
		if s.wait(ctx, s.opts.DeferRetry) != nil {
			return false
		}
		deferred += s.opts.DeferRetry
		// Re-read the Job: it may have been disabled, unscheduled or moved
		// to another Destination while waiting.
		current, ok := s.currentJob(job.ID)
		if !ok || current.StorageDestID == 0 {
			return false
		}
		job = current
	}
}

func (s *Schedule) activity(level string, job db.Job, what string) {
	msg := fmt.Sprintf("Scheduled Restore Drill for %q %s", job.Name, what)
	log.Printf("drill schedule: %s", msg)
	s.db.LogActivity(level, "restore", msg, fmt.Sprintf(`{"job_id":%d,"trigger":"scheduled"}`, job.ID))
}

// randomJitter returns a duration in [0, max).
func randomJitter(maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	// #nosec G404 -- spreading start times, not a secret.
	return rand.N(maxJitter)
}

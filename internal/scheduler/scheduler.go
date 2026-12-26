package scheduler

import (
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
)

// JobRunner is called when a backup job is due.
type JobRunner func(jobID int64)

// ReplicationRunner is called when a replication source sync is due.
type ReplicationRunner func(sourceID int64)

// HealthChecker is called on a daily cron tick to verify every configured
// storage destination is still reachable. The hook lives on Scheduler so
// the daemon can wire in Runner.RunHealthChecks without scheduler depending
// on the runner package.
type HealthChecker func()

// VerifyRunner is called when a job's scheduled verification is due. The
// daemon wires this in to Runner.RunScheduledVerify so the scheduler does
// not need to depend on the runner package.
type VerifyRunner func(jobID int64, mode string)

// DrillRunner is called when a Job's scheduled Restore Drill is due (#795).
// The daemon wires in the drill scheduler, which jitters, defers and runs the
// drill off the cron goroutine; the callback must return at once.
type DrillRunner func(jobID int64)

// FullBackupRunner is called when a job's scheduled FULL backup is due. It
// forces a full run regardless of the job's backup_type_chain, so an
// incremental or differential job can keep its own cadence and still have a
// periodic full to chain from (issue #322).
type FullBackupRunner func(jobID int64)

// RetryDispatcher is called once per due retry. The daemon wires this
// into Runner.RunJobRetry. Kept as a hook so scheduler does not depend
// on the runner package.
type RetryDispatcher func(jobID, originalRunID int64, attempt int)

// Scheduler manages cron entries for backup jobs and replication sources.
type Scheduler struct {
	cron              *cron.Cron
	db                *db.DB
	runner            JobRunner
	replicationRunner ReplicationRunner
	healthChecker     HealthChecker
	verifyRunner      VerifyRunner
	drillRunner       DrillRunner
	fullBackupRunner  FullBackupRunner
	retryDispatcher   RetryDispatcher
	entries           map[int64]cron.EntryID
	lastDayEntries    map[int64]cron.EntryID // daily-trigger entries for L (last day) schedules
	verifyEntries     map[int64]cron.EntryID
	drillEntries      map[int64]cron.EntryID
	fullBackupEntries map[int64]cron.EntryID
	replEntries       map[int64]cron.EntryID
	mu                sync.Mutex
}

// New creates a Scheduler for backup jobs.
func New(database *db.DB, runner JobRunner) *Scheduler {
	return &Scheduler{
		cron:              cron.New(),
		db:                database,
		runner:            runner,
		entries:           make(map[int64]cron.EntryID),
		lastDayEntries:    make(map[int64]cron.EntryID),
		verifyEntries:     make(map[int64]cron.EntryID),
		drillEntries:      make(map[int64]cron.EntryID),
		fullBackupEntries: make(map[int64]cron.EntryID),
		replEntries:       make(map[int64]cron.EntryID),
	}
}

// SetReplicationRunner sets the callback for replication sync scheduling.
func (s *Scheduler) SetReplicationRunner(fn ReplicationRunner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replicationRunner = fn
}

// SetHealthChecker installs the daily storage-destination health check hook.
// Must be called before Start() for the daily cron entry to be registered.
func (s *Scheduler) SetHealthChecker(fn HealthChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.healthChecker = fn
}

// SetVerifyRunner installs the per-job scheduled-verification callback.
// Must be called before Start() / Reload() for verify entries to register.
func (s *Scheduler) SetVerifyRunner(fn VerifyRunner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verifyRunner = fn
}

// SetDrillRunner installs the per-Job scheduled Restore Drill callback. Must
// be called before Start() / Reload() for drill entries to register. A
// read-only replica never sets it, so it schedules no drills.
func (s *Scheduler) SetDrillRunner(fn DrillRunner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drillRunner = fn
}

// SetFullBackupRunner installs the per-job scheduled full-backup callback.
// Must be called before Start() / Reload() for full-backup entries to register.
func (s *Scheduler) SetFullBackupRunner(fn FullBackupRunner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fullBackupRunner = fn
}

// SetRetryDispatcher installs the callback used by the retry watcher.
// Must be called before Start() for the watcher cron entry to register.
func (s *Scheduler) SetRetryDispatcher(fn RetryDispatcher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryDispatcher = fn
}

func (s *Scheduler) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	jobs, err := s.db.ListJobs()
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.IsLegacyHistory() {
			continue
		}
		if job.Enabled && job.Schedule != "" {
			s.addJob(job)
		}
		// Scheduled verification is independent of the backup schedule:
		// a user can run nightly backups but only verify weekly.
		if job.Enabled && job.VerifySchedule != "" && s.verifyRunner != nil {
			s.addVerifyJob(job)
		}
		// Scheduled Restore Drills are likewise independent (#795).
		if job.Enabled && job.DrillSchedule != "" && s.drillRunner != nil {
			s.addDrillJob(job)
		}
		// A scheduled full backup is likewise independent: hourly
		// incrementals with a weekly full is the shape issue #322 asks for.
		if job.Enabled && job.FullBackupSchedule != "" && s.fullBackupRunner != nil {
			s.addFullBackupJob(job)
		}
	}

	// Schedule replication sources.
	if err := s.loadReplicationSources(); err != nil {
		log.Printf("Warning: failed to load replication sources: %v", err)
	}

	// Daily storage-destination health check (Feature F). Runs at 03:30
	// local time \xe2\x80\x94 deliberately after typical backup windows so a
	// failing destination is caught before the next morning's backup.
	if s.healthChecker != nil {
		if _, err := s.cron.AddFunc("30 3 * * *", s.healthChecker); err != nil {
			log.Printf("Warning: failed to schedule daily storage health check: %v", err)
		}
	}

	// Retry watcher: every minute, claim due retries and dispatch them.
	if s.retryDispatcher != nil {
		if _, err := s.cron.AddFunc("@every 1m", s.fireDueRetries); err != nil {
			log.Printf("Warning: failed to schedule retry watcher: %v", err)
		}
	}

	s.cron.Start()
	log.Printf("Scheduler started with %d jobs, %d replication sources", len(s.entries), len(s.replEntries))
	return nil
}

// Stop stops scheduling and waits for active callbacks to finish.
func (s *Scheduler) Stop() {
	<-s.cron.Stop().Done()
}

func (s *Scheduler) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Remove all existing job entries.
	for jobID, entryID := range s.entries {
		s.cron.Remove(entryID)
		delete(s.entries, jobID)
	}

	// Remove all existing last-day entries.
	for jobID, entryID := range s.lastDayEntries {
		s.cron.Remove(entryID)
		delete(s.lastDayEntries, jobID)
	}

	// Remove all existing verify entries.
	for jobID, entryID := range s.verifyEntries {
		s.cron.Remove(entryID)
		delete(s.verifyEntries, jobID)
	}

	// Remove all existing drill entries.
	for jobID, entryID := range s.drillEntries {
		s.cron.Remove(entryID)
		delete(s.drillEntries, jobID)
	}

	// Remove all existing full-backup entries.
	for jobID, entryID := range s.fullBackupEntries {
		s.cron.Remove(entryID)
		delete(s.fullBackupEntries, jobID)
	}

	// Remove all existing replication entries.
	for srcID, entryID := range s.replEntries {
		s.cron.Remove(entryID)
		delete(s.replEntries, srcID)
	}

	// Reload jobs from DB.
	jobs, err := s.db.ListJobs()
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.IsLegacyHistory() {
			continue
		}
		if job.Enabled && job.Schedule != "" {
			s.addJob(job)
		}
		if job.Enabled && job.VerifySchedule != "" && s.verifyRunner != nil {
			s.addVerifyJob(job)
		}
		// Scheduled Restore Drills are likewise independent (#795).
		if job.Enabled && job.DrillSchedule != "" && s.drillRunner != nil {
			s.addDrillJob(job)
		}
		// A scheduled full backup is likewise independent: hourly
		// incrementals with a weekly full is the shape issue #322 asks for.
		if job.Enabled && job.FullBackupSchedule != "" && s.fullBackupRunner != nil {
			s.addFullBackupJob(job)
		}
	}

	// Reload replication sources.
	if err := s.loadReplicationSources(); err != nil {
		log.Printf("Warning: failed to reload replication sources: %v", err)
	}
	return nil
}

func (s *Scheduler) addJob(job db.Job) {
	jobID := job.ID

	// Check for L (last day of month) in the day-of-month field.
	if schedule, ok := parseLastDaySchedule(job.Schedule); ok {
		entryID, err := s.cron.AddFunc(schedule, func() {
			if isLastDayOfMonth(time.Now()) {
				s.runner(jobID)
			}
		})
		if err != nil {
			log.Printf("Failed to schedule last-day job %d (%s): %v", job.ID, job.Name, err)
			return
		}
		s.lastDayEntries[job.ID] = entryID
		return
	}

	entryID, err := s.cron.AddFunc(job.Schedule, func() {
		s.runner(jobID)
	})
	if err != nil {
		log.Printf("Failed to schedule job %d (%s): %v", job.ID, job.Name, err)
		return
	}
	s.entries[job.ID] = entryID
}

// addVerifyJob registers the per-job scheduled verification cron entry.
// The runner picks the latest restore point and runs verify in the
// configured mode. "" mode defaults to "quick".
func (s *Scheduler) addVerifyJob(job db.Job) {
	jobID := job.ID
	mode := job.VerifyMode
	if mode == "" {
		mode = "quick"
	}
	entryID, err := s.cron.AddFunc(job.VerifySchedule, func() {
		s.verifyRunner(jobID, mode)
	})
	if err != nil {
		log.Printf("Failed to schedule verify for job %d (%s): %v", job.ID, job.Name, err)
		return
	}
	s.verifyEntries[job.ID] = entryID
}

// addDrillJob registers the per-Job scheduled Restore Drill cron entry. The
// "L" (last day of month) token is handled as addJob does. The cron library
// does not run entries missed while the daemon was down, so a restart never
// starts a burst of drills.
func (s *Scheduler) addDrillJob(job db.Job) {
	jobID := job.ID
	spec, fire := job.DrillSchedule, func() { s.drillRunner(jobID) }
	if normalized, ok := parseLastDaySchedule(job.DrillSchedule); ok {
		spec = normalized
		fire = func() {
			if isLastDayOfMonth(time.Now()) {
				s.drillRunner(jobID)
			}
		}
	}
	entryID, err := s.cron.AddFunc(spec, fire)
	if err != nil {
		log.Printf("Failed to schedule Restore Drills for job %d (%s): %v", job.ID, job.Name, err)
		return
	}
	s.drillEntries[job.ID] = entryID
}

// addFullBackupJob registers the per-job scheduled full-backup cron entry.
// The callback forces a full run; the job's own schedule keeps producing
// incrementals or differentials, which then chain from this full.
//
// The "L" (last day of month) token gets the same treatment addJob gives it:
// the entry fires daily and the callback checks the date, because the cron
// parser has no notion of a last day.
func (s *Scheduler) addFullBackupJob(job db.Job) {
	jobID := job.ID
	if schedule, ok := parseLastDaySchedule(job.FullBackupSchedule); ok {
		entryID, err := s.cron.AddFunc(schedule, func() {
			if isLastDayOfMonth(time.Now()) {
				s.fullBackupRunner(jobID)
			}
		})
		if err != nil {
			log.Printf("Failed to schedule last-day full backup for job %d (%s): %v", job.ID, job.Name, err)
			return
		}
		s.fullBackupEntries[job.ID] = entryID
		return
	}
	entryID, err := s.cron.AddFunc(job.FullBackupSchedule, func() {
		s.fullBackupRunner(jobID)
	})
	if err != nil {
		log.Printf("Failed to schedule full backup for job %d (%s): %v", job.ID, job.Name, err)
		return
	}
	s.fullBackupEntries[job.ID] = entryID
}

// ValidateSchedule reports whether spec is a schedule the scheduler can run.
// An empty spec is valid (a manual-only job that the scheduler skips). A
// non-empty spec must parse with the same standard parser cron.New() uses in
// addJob, after the custom "L" (last day of month) day-of-month token is
// normalized. Keeping this in lockstep with addJob ensures the API never
// accepts a schedule the scheduler would later silently reject (leaving the
// job persisted but never firing).
func ValidateSchedule(spec string) error {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	if normalized, ok := parseLastDaySchedule(spec); ok {
		spec = normalized
	}
	sched, err := cron.ParseStandard(spec)
	if err != nil {
		return err
	}
	// The parser looks five years ahead, which covers a leap day.
	if sched.Next(time.Now()).IsZero() {
		return errors.New("it never runs, because no date matches it")
	}
	return nil
}

// parseLastDaySchedule checks if a cron string contains L in the day-of-month
// field and returns a daily equivalent schedule (e.g. "0 2 L * *" → "0 2 * * *").
func parseLastDaySchedule(schedule string) (string, bool) {
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return "", false
	}
	if fields[2] != "L" {
		return "", false
	}
	// Replace L with * to create a daily trigger at the same time.
	fields[2] = "*"
	return strings.Join(fields, " "), true
}

// isLastDayOfMonth reports whether t falls on the last day of its month.
func isLastDayOfMonth(t time.Time) bool {
	tomorrow := t.AddDate(0, 0, 1)
	return tomorrow.Month() != t.Month()
}

// replicationEnabled reports whether scheduled replication should run. An
// explicit replication_enabled setting wins; when unset it derives from
// whether any replication sources exist (so existing users keep replication
// and fresh installs start hidden). Mirrors the UI derive in settings.svelte.js.
func replicationEnabled(d *db.DB) bool {
	v, _ := d.GetSetting("replication_enabled", docsmeta.DefaultFor("replication_enabled"))
	switch v {
	case "true":
		return true
	case "false":
		return false
	}
	sources, err := d.ListReplicationSources()
	if err != nil {
		return false
	}
	return len(sources) > 0
}

// loadReplicationSources loads enabled replication sources into the cron scheduler.
func (s *Scheduler) loadReplicationSources() error {
	if s.replicationRunner == nil {
		return nil
	}

	if !replicationEnabled(s.db) {
		log.Printf("scheduler: replication disabled — skipping replication source scheduling")
		return nil
	}

	sources, err := s.db.ListReplicationSources()
	if err != nil {
		return err
	}
	for _, src := range sources {
		if src.Enabled && src.Schedule != "" {
			s.addReplicationSource(src)
		}
	}
	return nil
}

func (s *Scheduler) addReplicationSource(src db.ReplicationSource) {
	srcID := src.ID
	entryID, err := s.cron.AddFunc(src.Schedule, func() {
		s.replicationRunner(srcID)
	})
	if err != nil {
		log.Printf("Failed to schedule replication source %d (%s): %v", src.ID, src.Name, err)
		return
	}
	s.replEntries[src.ID] = entryID
}

// fireDueRetries is the cron tick body for the retry watcher. It claims
// every job_run whose retry_next_at has expired and dispatches each one
// via the configured RetryDispatcher.
func (s *Scheduler) fireDueRetries() {
	claimed, err := s.db.ClaimDueRetries()
	if err != nil {
		log.Printf("retry watcher: %v", err)
		return
	}
	var dispatched sync.WaitGroup
	for _, c := range claimed {
		log.Printf("retry watcher: dispatching job %d retry attempt %d (orig run %d)",
			c.JobID, c.AttemptSoFar+1, c.OriginalRunID)
		dispatched.Go(func() { s.retryDispatcher(c.JobID, c.OriginalRunID, c.AttemptSoFar+1) })
	}
	dispatched.Wait()
}

func (s *Scheduler) NextRun(jobID int64) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check standard entries first, then last-day entries.
	entryID, ok := s.entries[jobID]
	if !ok {
		entryID, ok = s.lastDayEntries[jobID]
	}
	if !ok {
		return "", false
	}
	entry := s.cron.Entry(entryID)
	return entry.Next.Format("2006-01-02 15:04:05"), true
}

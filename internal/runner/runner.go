// Package runner orchestrates backup job execution.
// It ties together the database, engine handlers, storage adapters,
// and WebSocket hub to actually run backup and restore operations.
package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/dms"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/memlimit"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/snapresume"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/tempdir"
	"github.com/tinkerologie/vault/internal/unraid"
	"github.com/tinkerologie/vault/internal/ws"
)

// Stall watchdog intervals, shared by the backup and restore run paths so the
// two cannot silently diverge. The watchdog warns after stallWarnInterval of
// no progress and cancels the run after stallCancelTimeout.
const (
	stallWarnInterval  = 30 * time.Minute
	stallCancelTimeout = 2 * time.Hour
)

// Runner executes backup and restore operations for jobs.
// RunStatus holds the state of the currently executing backup/restore.
// It is returned by Runner.Status() so the API can inform late-joining
// WebSocket clients or freshly loaded dashboards.
type RunStatus struct {
	Active             bool         `json:"active"`
	JobID              int64        `json:"job_id,omitempty"`
	RunID              int64        `json:"run_id,omitempty"`
	JobName            string       `json:"job_name,omitempty"`
	RunType            string       `json:"run_type,omitempty"`
	RestoreRequestID   string       `json:"restore_request_id,omitempty"`
	ItemsTotal         int          `json:"items_total,omitempty"`
	ItemsDone          int          `json:"items_done,omitempty"`
	ItemsFailed        int          `json:"items_failed,omitempty"`
	StartedAt          string       `json:"started_at,omitempty"`
	CurrentItem        string       `json:"current_item,omitempty"`
	CurrentItemType    string       `json:"current_item_type,omitempty"`
	CurrentItemPercent int          `json:"current_item_percent,omitempty"`
	CurrentItemMessage string       `json:"current_item_message,omitempty"`
	Cancelling         bool         `json:"cancelling,omitempty"`
	Queue              []QueueEntry `json:"queue,omitempty"`

	// Structured progress for the current item (#456). A zero total means
	// unknown: ProgressDeterminate is false and the UI shows the phase
	// without a percentage. ETASeconds is 0 until an estimate is meaningful.
	Phase               string  `json:"phase,omitempty"`
	PhaseStartedAt      string  `json:"phase_started_at,omitempty"`
	BytesDone           int64   `json:"bytes_done,omitempty"`
	BytesTotal          int64   `json:"bytes_total,omitempty"`
	FilesDone           int64   `json:"files_done,omitempty"`
	FilesTotal          int64   `json:"files_total,omitempty"`
	RateBytesPerSec     float64 `json:"rate_bytes_per_sec,omitempty"`
	RateFilesPerSec     float64 `json:"rate_files_per_sec,omitempty"`
	ETASeconds          int64   `json:"eta_seconds,omitempty"`
	ProgressDeterminate bool    `json:"progress_determinate,omitempty"`
	LastProgressAt      string  `json:"last_progress_at,omitempty"`
}

// Queue operation kinds and statuses.
const (
	QueueKindBackup  = "backup"
	QueueKindRestore = "restore"
	QueueKindDelete  = "delete"

	QueueStatusQueued  = "queued"
	QueueStatusRunning = "running"
)

// QueueEntry represents an operation waiting to run or running in the background.
type QueueEntry struct {
	ID       string `json:"id"`
	JobID    int64  `json:"job_id"`
	JobName  string `json:"job_name"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	QueuedAt string `json:"queued_at"`
}

// runOptions controls auxiliary behaviour for a single job invocation.
// The zero value represents a normal scheduled run. Manual and retry
// runs deviate from the default in distinct ways:
//   - manual runs do NOT have a retry scheduled on failure (the user
//     can re-press the Run-now button)
//   - retry runs carry retryOfRunID/retryAttempt forward so the
//     resulting job_run row links back to the original failure.
type runOptions struct {
	retryOfRunID int64
	retryAttempt int
	manual       bool
	// forceType overrides the job's backup_type_chain for this run. The
	// scheduled full backup (issue #322) sets it to "full" so an
	// incremental or differential job gets its periodic full without a
	// duplicate job existing purely to run it.
	forceType string
}

// retryOfRunIDPtr returns the nullable pointer form for db.JobRun. The
// model uses *int64 so JSON serialises NULL as `null` instead of a
// {Valid, Int64} struct.
func (o runOptions) retryOfRunIDPtr() *int64 {
	if o.retryOfRunID <= 0 {
		return nil
	}
	v := o.retryOfRunID
	return &v
}

type restoreProgressReporter struct {
	JobID       int64
	RunID       int64
	ItemName    string
	ItemType    string
	ItemsDone   int
	ItemsFailed int
	ItemsTotal  int
}

// anomalyEnqueuer is the subset of *anomaly.Evaluator used by Runner.
// Defined as an interface so:
//   - runner does not need to import the anomaly package (avoiding a potential
//     import cycle if anomaly ever needs something from runner in the future),
//   - tests can inject a lightweight fake without spinning up a real Evaluator.
//
// The real *anomaly.Evaluator satisfies this interface automatically.
type anomalyEnqueuer interface {
	EnqueueRun(runID int64)
}

// Runner executes backup and restore operations for jobs.
type Runner struct {
	db            *db.DB
	hub           *ws.Hub
	serverKey     []byte // AES-256 key for unsealing secrets.
	vmRestoreHost func() (VMRestoreHost, error)
	// escrowed remembers, per dedup destination, the backup passphrase whose
	// escrow has been confirmed, so the scrypt check runs once per passphrase
	// rather than once per backed-up item (#451). It is the passphrase
	// resolvePassphrase already returns from memory; nothing new is exposed.
	escrowMu        sync.Mutex
	escrowed        map[int64]string
	snapshotManager atomic.Pointer[db.SnapshotManager]
	// backupDatabaseSnapshot makes snapshot failures deterministic in tests.
	backupDatabaseSnapshot func(context.Context, string) error
	backgroundWork         sync.WaitGroup
	breaker                *Breaker
	mu                     sync.Mutex
	// onAdmitted runs, under activeMu, whenever a task is counted active;
	// tests use it to catch a task admitted after Drain returned. Nil in
	// production.
	onAdmitted func()
	// untrackedRestoreFn stands in for restoreItem in tests; nil in production.
	untrackedRestoreFn func(ctx context.Context, rp db.RestorePoint, itemName, itemType, destination, passphrase string, opts ...RestoreItemOptions) error
	// drillRestoreFn stands in for restoreItemChain in ExtractForDrill tests;
	// nil in production.
	drillRestoreFn func(ctx context.Context, rp db.RestorePoint, itemName, itemType, destination, passphrase string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error

	// evaluator is an optional anomaly evaluator. When non-nil, EnqueueRun is
	// called (non-blocking) after every run completes so the anomaly engine can
	// inspect the run asynchronously. Nil means anomaly detection is disabled
	// for this Runner (e.g. in unit tests that don't need it).
	evaluator anomalyEnqueuer

	// containerLister optionally overrides container discovery for tests.
	// When nil, engine.NewContainerHandler().ListItems() is used.
	containerLister func() ([]engine.BackupItem, error)

	// Container orchestration seams (#798), all nil/empty in production:
	// containerControl replaces the Docker batch stop/start, the two paths
	// replace Unraid's userprefs.cfg and unraid-autostart, and sleep replaces
	// the post-start wait timer.
	containerControl    func() (containerController, error)
	dockerUserPrefsPath string
	dockerAutostartPath string
	sleep               unraid.SleepFunc
	containerHealth     func(id, name string, timeout time.Duration) (*engine.HealthCheckResult, error)
	// containerBackupHandler replaces the engine container handler on the
	// classic backup path so tests can drive a container backup to success.
	containerBackupHandler func() (engine.Handler, error)
	// snapshotReaper replaces the Snapshot-and-Resume orphan reaper (#799).
	snapshotReaper func(context.Context) snapresume.ReapReport
	// containerProbe and batchSnapshots replace the read-only container
	// probe and the shared snapshot planner of Container Groups and stop_all
	// batches (#800).
	containerProbe func() (containerProber, error)
	batchSnapshots batchSnapshotter
	// containerUpdate replaces the engine's post-backup auto-update (#801).
	containerUpdate func() (containerUpdater, error)
	// healthChecks tracks each run's background container health checks,
	// so the auto-update phase does not replace a container while its
	// post-backup health check still watches it (#801).
	healthChecks runHealthChecks

	// notifier fans Backup Run and Restore Run outcomes out to Notification
	// Channels (ADR 0015). Nil sends nothing.
	notifier Notifier

	// deadMansSwitch receives per-Job Backup Run lifecycle check-ins
	// (#788). Nil sends nothing.
	deadMansSwitch DeadMansSwitch

	// autoPruneGracePeriod optionally overrides defaultAutoPruneGracePeriod for tests.
	autoPruneGracePeriod time.Duration

	// statusMu protects the live run status fields below.
	statusMu   sync.RWMutex
	currentRun *RunStatus

	// cancelMu protects the cancellation function and its active run owner.
	cancelMu                 sync.Mutex
	cancelFn                 context.CancelFunc
	cancellingJobID          int64
	cancellingRunID          int64
	cancellingRestoreRequest string
	restoreStopRequested     bool
	// restoreStopFn cancels the active restore as an operator stop, so its
	// outcome is recorded as cancelled rather than failed (#701).
	restoreStopFn func()

	// lastProgress tracks the last progress update time for stall detection.
	lastProgressMu sync.Mutex
	lastProgress   time.Time

	// progress tracks structured progress for the current item (#456).
	progress *progressTracker

	// queueMu protects the pending job queue and the cancelled-while-queued
	// set. Queued runs are goroutines blocked on r.mu; a cancelled entry is
	// removed from the display queue and its entry ID recorded here so the
	// goroutine aborts before running once it acquires the lock (issue #238, #302).
	queueMu           sync.Mutex
	queue             []QueueEntry
	queueCancelledIDs map[string]struct{}

	// postponeMu guards postponedSince: per-job adaptive postpone window
	// state (issue #240), cleared when the job runs. In-memory only: a
	// daemon restart forgets an open window, degrading to the next
	// scheduled cron run rather than a fast re-check.
	postponeMu     sync.Mutex
	postponedSince map[int64]*postponeState

	// Drain coordination. activeMu guards activeCount and draining.
	// activeCond is signalled when activeCount transitions to 0 so Drain
	// wakes without polling.
	activeMu     sync.Mutex
	drainOnce    sync.Once
	drainStarted chan struct{}
	activeCond   *sync.Cond
	activeCount  int
	draining     bool
}

// Finalization step timeouts (issue #112). Each blocking call that runs after
// a backup completes is wrapped with runFinalizationStep so a single hung step
// cannot hold the run-slot mutex indefinitely. These constants name the
// per-step limits: generous enough for normal slow storage but bounded so the
// runner always eventually releases r.mu and lets the next job proceed.
const (
	finalizeManifestTimeout  = 5 * time.Minute
	finalizeDBBackupTimeout  = 5 * time.Minute
	finalizeSnapshotTimeout  = 5 * time.Minute
	finalizeRetentionTimeout = 10 * time.Minute
	finalizeNotifyTimeout    = 2 * time.Minute

	// defaultAutoPruneGracePeriod is the duration a deleted container must remain absent
	// before being pruned from an auto-include job (issue #324).
	defaultAutoPruneGracePeriod = 24 * time.Hour
)

// New creates a new Runner.
func New(database *db.DB, hub *ws.Hub, serverKey []byte, vmHost ...func() (VMRestoreHost, error)) *Runner {
	r := &Runner{
		db:                     database,
		hub:                    hub,
		serverKey:              serverKey,
		queueCancelledIDs:      make(map[string]struct{}),
		drainStarted:           make(chan struct{}),
		progress:               newProgressTracker(nil),
		backupDatabaseSnapshot: database.BackupToFile,
	}
	if len(vmHost) != 0 {
		r.vmRestoreHost = vmHost[0]
	}
	failThreshold, _ := database.GetSettingInt("breaker_fail_threshold", docsmeta.DefaultInt("breaker_fail_threshold"))
	closeSuccesses, _ := database.GetSettingInt("breaker_close_successes", docsmeta.DefaultInt("breaker_close_successes"))
	r.breaker = NewBreaker(failThreshold, closeSuccesses)
	r.activeCond = sync.NewCond(&r.activeMu)
	return r
}

// Drain blocks until no job is running or ctx is done. After Drain is
// called, new RunJob invocations are refused with a logged warning.
// Intended for the api shutdown sequence: call with a bounded ctx
// (e.g. 30 s) so a planned restart finishes the active per-file upload
// cleanly.
func (r *Runner) Drain(ctx context.Context) error {
	r.activeMu.Lock()
	r.drainOnce.Do(func() {
		if r.drainStarted != nil {
			close(r.drainStarted)
		}
	})
	r.draining = true
	r.activeMu.Unlock()

	done := make(chan struct{})
	stop := false
	go func() {
		r.activeMu.Lock()
		for r.activeCount > 0 && !stop {
			r.activeCond.Wait()
		}
		r.activeMu.Unlock()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		r.activeMu.Lock()
		stop = true
		r.activeCond.Broadcast()
		r.activeMu.Unlock()
		<-done // wait for inner goroutine to finish before returning
		return ctx.Err()
	}
}

// WaitForBackgroundWork joins auxiliary tasks after HTTP, scheduler and
// Runner producers have stopped.
func (r *Runner) WaitForBackgroundWork() {
	r.backgroundWork.Wait()
}

// startAsync reserves Runner admission before a caller acknowledges a
// background operation. The runtime waits for it even if it has not run yet.
func (r *Runner) startAsync(run func()) error {
	if !r.tryMarkStart() {
		return ErrRunnerDraining
	}
	go func() {
		defer r.markFinish()
		run()
	}()
	return nil
}

// IsDraining reports whether Drain has been called.
func (r *Runner) IsDraining() bool {
	r.activeMu.Lock()
	defer r.activeMu.Unlock()
	return r.draining
}

// tryMarkStart counts a task as active unless the daemon is draining, and
// reports whether it did. Every task that joins the drain protocol (backups,
// restores, dedup GC, orphan deletes, untracked restores) is admitted through
// it: checking and counting under one lock means Drain can never see zero
// active tasks and return while a task it did not refuse is starting.
func (r *Runner) tryMarkStart() bool {
	r.activeMu.Lock()
	defer r.activeMu.Unlock()
	if r.draining {
		return false
	}
	r.countActiveLocked()
	return true
}

// countActiveLocked counts one more active task; activeMu must be held.
func (r *Runner) countActiveLocked() {
	r.activeCount++
	if r.onAdmitted != nil {
		r.onAdmitted()
	}
}

func (r *Runner) markFinish() {
	r.activeMu.Lock()
	r.activeCount--
	if r.activeCount <= 0 {
		r.activeCount = 0
		r.activeCond.Broadcast()
	}
	r.activeMu.Unlock()
}

// Breaker returns the per-destination circuit breaker.
func (r *Runner) Breaker() *Breaker { return r.breaker }

// Status returns a snapshot of the currently running backup/restore, or
// an inactive status if nothing is running. Safe to call concurrently.
func (r *Runner) Status() RunStatus {
	r.statusMu.RLock()
	var s RunStatus
	if r.currentRun != nil {
		s = *r.currentRun
	}
	r.statusMu.RUnlock()
	// Throttled detail reports fold into the tracker without touching
	// currentRun, so overlay the tracker's latest counts.
	if snap, ok := r.progress.snapshot(s.CurrentItem); ok && s.CurrentItem != "" {
		applyProgressSnapshot(&s, snap)
	}

	r.queueMu.Lock()
	if len(r.queue) > 0 {
		s.Queue = make([]QueueEntry, len(r.queue))
		copy(s.Queue, r.queue)
	}
	r.queueMu.Unlock()

	return s
}

// CancelJob cancels the currently running job if it matches the given ID.
// Returns an error if no job is running or the running job has a different ID.
func (r *Runner) CancelJob(jobID int64) error {
	r.statusMu.RLock()
	active := r.currentRun != nil && r.currentRun.Active
	var runningID, runningRunID int64
	if r.currentRun != nil {
		runningID = r.currentRun.JobID
		runningRunID = r.currentRun.RunID
	}
	r.statusMu.RUnlock()

	// A job that is queued behind the active run (e.g. Run Now while a
	// scheduled run holds the lock) has no cancellable context yet — remove
	// it from the queue and flag it so its goroutine aborts before running.
	if !active || runningID != jobID {
		if r.cancelQueued(jobID) {
			return nil
		}
	}

	if !active {
		return fmt.Errorf("no job is currently running")
	}
	if runningID != jobID {
		return fmt.Errorf("job %d is not running (running: %d)", jobID, runningID)
	}

	// Recheck the exact owner because a later run of the same Job may
	// have started after the queue/status decision.
	r.cancelMu.Lock()
	r.statusMu.Lock()
	if r.cancelFn == nil || r.cancellingJobID != jobID ||
		r.currentRun == nil || r.currentRun.RunID != runningRunID || r.cancellingRunID != runningRunID {
		r.statusMu.Unlock()
		r.cancelMu.Unlock()
		return fmt.Errorf("job %d cannot be cancelled", jobID)
	}
	if r.cancellingRestoreRequest != "" {
		r.statusMu.Unlock()
		r.cancelMu.Unlock()
		return errors.New("a Restore Request run requires the signed-in Unraid operator action")
	}
	// Mark the operator cancel before waking the worker so it classifies
	// this as an operator cancel instead of scheduling a stall retry.
	r.currentRun.Cancelling = true
	r.statusMu.Unlock()
	r.cancelFn()
	r.cancelMu.Unlock()

	log.Printf("runner: cancelling job %d", jobID)

	r.broadcast(map[string]any{
		"type":   "job_cancelling",
		"job_id": jobID,
		"run_id": runningRunID,
	})

	return nil
}

func newQueueID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err == nil {
		return fmt.Sprintf("q-%x", b)
	}
	return fmt.Sprintf("q-%d", time.Now().UnixNano())
}

// cancelQueued removes a pending queue entry for jobID and records the
// cancellation so the blocked goroutine skips the run when it wakes up.
// Returns true when a queued entry was cancelled.
func (r *Runner) cancelQueued(jobID int64) bool {
	r.queueMu.Lock()
	var cancelledEntry *QueueEntry
	for i, e := range r.queue {
		if e.JobID == jobID && e.Kind != QueueKindDelete && e.Status != QueueStatusRunning {
			entry := e
			cancelledEntry = &entry
			r.queue = append(r.queue[:i], r.queue[i+1:]...)
			if r.queueCancelledIDs == nil {
				r.queueCancelledIDs = make(map[string]struct{})
			}
			r.queueCancelledIDs[e.ID] = struct{}{}
			break
		}
	}
	r.queueMu.Unlock()
	if cancelledEntry != nil {
		log.Printf("runner: cancelled queued run of job %d (%s)", jobID, cancelledEntry.ID)
		r.broadcastQueueUpdate()
		r.broadcast(map[string]any{
			"type":     "job_cancelling",
			"job_id":   jobID,
			"entry_id": cancelledEntry.ID,
		})
		return true
	}
	return false
}

// CancelQueueEntry cancels a queued entry by its queue ID before execution begins.
// Returns an error if the entry is not found, or cannot be cancelled (e.g. delete operations or already running).
func (r *Runner) CancelQueueEntry(entryID string) error {
	r.queueMu.Lock()
	var cancelledEntry *QueueEntry
	for i, e := range r.queue {
		if e.ID == entryID {
			if e.Kind == QueueKindDelete {
				r.queueMu.Unlock()
				return fmt.Errorf("queue entry %q is a delete operation and cannot be cancelled", entryID)
			}
			if e.Status == QueueStatusRunning {
				r.queueMu.Unlock()
				return fmt.Errorf("queue entry %q is already running and cannot be cancelled from queue", entryID)
			}
			entry := e
			cancelledEntry = &entry
			r.queue = append(r.queue[:i], r.queue[i+1:]...)
			if r.queueCancelledIDs == nil {
				r.queueCancelledIDs = make(map[string]struct{})
			}
			r.queueCancelledIDs[entryID] = struct{}{}
			break
		}
	}
	r.queueMu.Unlock()

	if cancelledEntry == nil {
		return fmt.Errorf("queue entry %q not found", entryID)
	}

	log.Printf("runner: cancelled queued entry %s (job %d)", entryID, cancelledEntry.JobID)
	r.broadcastQueueUpdate()
	r.broadcast(map[string]any{
		"type":     "job_cancelling",
		"job_id":   cancelledEntry.JobID,
		"entry_id": entryID,
	})
	return nil
}

func (r *Runner) setRunStatus(s *RunStatus) {
	r.statusMu.Lock()
	r.currentRun = s
	r.statusMu.Unlock()
	r.progress.reset()
}

func (r *Runner) updateRunProgress(done, failed int, currentItem string) {
	r.statusMu.Lock()
	if r.currentRun != nil {
		r.currentRun.ItemsDone = done
		r.currentRun.ItemsFailed = failed
		if r.currentRun.CurrentItem != currentItem {
			// Progress detail belongs to one item; never let it leak into
			// the next (#456).
			r.progress.reset()
			clearProgressDetail(r.currentRun)
		}
		r.currentRun.CurrentItem = currentItem
		if currentItem == "" {
			r.currentRun.CurrentItemType = ""
			r.currentRun.CurrentItemPercent = 0
			r.currentRun.CurrentItemMessage = ""
		}
	}
	r.statusMu.Unlock()
}

// setCurrentItem names the item in progress without touching the run's
// done and failed counts.
func (r *Runner) setCurrentItem(name string) {
	r.statusMu.RLock()
	done, failed := 0, 0
	if r.currentRun != nil {
		done, failed = r.currentRun.ItemsDone, r.currentRun.ItemsFailed
	}
	r.statusMu.RUnlock()
	r.updateRunProgress(done, failed, name)
}

func (r *Runner) updateCurrentItemProgress(itemType string, percent int, message string) {
	r.statusMu.Lock()
	if r.currentRun != nil {
		r.currentRun.CurrentItemType = itemType
		r.currentRun.CurrentItemMessage = message
		// A determinate phase owns the percentage; milestone percentages
		// only apply while the phase total is unknown (#456).
		if !r.currentRun.ProgressDeterminate {
			r.currentRun.CurrentItemPercent = percent
		}
	}
	r.statusMu.Unlock()
}

// newBroadcastThrottle returns a predicate that admits at most one outbound
// progress broadcast per second. Terminal updates (percent >= 100) always
// pass so a completion event is never swallowed.
//
// The chunked backup and restore walks invoke their progress callback once
// per file — 46,000 times for the folder in issue #256 — and each admitted
// call costs a JSON marshal plus a hub fan-out. Callers still run their
// in-memory status update on every invocation, so the UI's polled state and
// the stall watchdog stay fully informed; only the WebSocket chatter is cut.
//
// Not safe for concurrent use — matching the existing per-upload throttles
// in this file, every call site drives it from a single walk goroutine.
func newBroadcastThrottle() func(percent int) bool {
	var last time.Time
	return func(percent int) bool {
		if percent >= 100 || time.Since(last) >= time.Second {
			last = time.Now()
			return true
		}
		return false
	}
}

func (r *Runner) reportRestoreProgress(reporter restoreProgressReporter, percent int, message string) {
	if reporter.JobID == 0 && reporter.RunID == 0 && reporter.ItemName == "" {
		return
	}

	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}

	r.updateCurrentItemProgress(reporter.ItemType, percent, message)
	r.broadcastProgress(map[string]any{
		"type":         "restore_progress",
		"job_id":       reporter.JobID,
		"run_id":       reporter.RunID,
		"item":         reporter.ItemName,
		"item_type":    reporter.ItemType,
		"items_done":   reporter.ItemsDone,
		"items_failed": reporter.ItemsFailed,
		"items_total":  reporter.ItemsTotal,
		"percent":      percent,
		"message":      message,
	})
}

func scaleRestorePhaseProgress(phaseStart, phaseEnd int, completed, total int64) int {
	if phaseEnd <= phaseStart {
		return phaseEnd
	}
	if total <= 0 {
		return phaseEnd
	}
	if completed < 0 {
		completed = 0
	}
	if completed > total {
		completed = total
	}

	span := phaseEnd - phaseStart
	progress := phaseStart + int((completed*int64(span))/total)
	if completed > 0 && progress == phaseStart {
		return phaseStart + 1
	}
	return progress
}

type countingReader struct {
	reader io.Reader
	onRead func(int64)
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 && r.onRead != nil {
		r.onRead(int64(n))
	}
	return n, err
}

// heartbeatAdapter wraps a storage.Adapter so every byte streamed through
// Write refreshes the stall watchdog. The dedup backup path uploads pack
// files from inside the handler's chunk walk, where the runner's per-file
// progress callback can be hours apart for a single huge file — without
// byte-level heartbeats those healthy uploads were vulnerable to the same
// false stall-cancel fixed for classic uploads (issue #110).
type heartbeatAdapter struct {
	storage.Adapter
	beat func(int64)
}

func (h *heartbeatAdapter) Write(p string, reader io.Reader) error {
	return h.Adapter.Write(p, &countingReader{reader: reader, onRead: h.beat})
}

func (h *heartbeatAdapter) ReadContext(ctx context.Context, p string) (io.ReadCloser, error) {
	return storage.ReadContext(ctx, h.Adapter, p)
}

func (h *heartbeatAdapter) ListContext(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
	return storage.ListContext(ctx, h.Adapter, prefix)
}

var _ storage.ContextReader = (*heartbeatAdapter)(nil)

// SetSnapshotManager sets the snapshot manager used to persist the database
// to the cache drive after successful backup jobs and health transitions.
func (r *Runner) SetSnapshotManager(sm *db.SnapshotManager) {
	r.snapshotManager.Store(sm)
}

func (r *Runner) scheduleSnapshotFlush() {
	if sm := r.snapshotManager.Load(); sm != nil {
		sm.ScheduleFlush()
	}
}

// SetEvaluator wires an anomaly evaluator into the runner. After each
// completed run (success, failure, partial, cancelled, or panic), the
// runner calls e.EnqueueRun(runID) so the anomaly engine can inspect the
// run asynchronously. The call is non-blocking by contract (the real
// *anomaly.Evaluator.EnqueueRun uses a buffered channel with drop-oldest
// semantics). Passing nil disables anomaly evaluation (the default).
func (r *Runner) SetEvaluator(e anomalyEnqueuer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evaluator = e
}

// runFinalizationStep runs a post-backup finalization step with a hard
// timeout so a single wedged step (e.g. a hung USB flush, dead remote
// storage, or stuck notify helper) cannot hold the run-slot lock — and
// thus block every future job — indefinitely. On timeout it cancels the
// context handed to the step — steps that hold a storage adapter abort
// their in-flight I/O via context.AfterFunc(ctx, CloseAdapter) and the
// sweep loops check ctx between items, so the goroutine exits instead of
// leaking — logs a clear ERROR naming the step, and returns without
// waiting further. Components used by steps (SnapshotManager via its own
// mutex, the DB pool, per-job retention) are safe for this. The runtime
// joins any remaining finalization work before closing those resources.
func (r *Runner) runFinalizationStep(name string, jobID, runID int64, timeout time.Duration, fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	r.backgroundWork.Go(func() {
		defer close(done)
		fn(ctx)
	})
	select {
	case <-done:
		return
	case <-time.After(timeout):
		cancel()
		log.Printf("ERROR runner: finalization step %q for job %d run %d exceeded %s; cancelling the step and continuing so the run slot is not held indefinitely (issue #112)", name, jobID, runID, timeout)
	}
}

// RunJob executes a backup for the given job ID. It is safe to call from
// a goroutine. It creates the job_run record, performs backups for each item,
// updates progress via WebSocket, and creates restore points on success.
//
// Scheduled-cron callers use this entry point. Manual "run now" callers
// should use RunJobManual to suppress retry scheduling; the retry watcher
// (Task 8) uses RunJobRetry to fire a delayed retry of a previously
// failed run.
func (r *Runner) RunJob(jobID int64) {
	r.runJobInternal(jobID, runOptions{})
}

// RunJobManual is invoked by the API "run now" button. Manual runs are
// NOT retried automatically — the user can re-press the button.
func (r *Runner) RunJobManual(jobID int64) {
	r.runJobInternal(jobID, runOptions{manual: true})
}

// ErrLegacyHistoryJobExecution is returned when an operation attempts to run
// a backup on a read-only Legacy History Job (ADR 0011).
var ErrLegacyHistoryJobExecution = errors.New("legacy history jobs cannot run backups")

// StartJobManual admits a manual backup and runs it in the background.
func (r *Runner) StartJobManual(jobID int64) error {
	if j, err := r.db.GetJob(jobID); err == nil && j.IsLegacyHistory() {
		return ErrLegacyHistoryJobExecution
	}
	return r.startAsync(func() { r.runAdmittedJob(jobID, runOptions{manual: true}) })
}

// RunJobFull runs a job as a FULL backup whatever its backup_type_chain says.
// The scheduler calls this on a job's full_backup_schedule (issue #322). It
// goes through the same pipeline as every other run, so it queues behind an
// in-flight run rather than racing it.
func (r *Runner) RunJobFull(jobID int64) {
	r.runJobInternal(jobID, runOptions{forceType: "full"})
}

// RunJobRetry executes a retry of a previously-failed run. The new
// job_run row records retry_of_run_id and retry_attempt so the history
// view can group the retry chain.
func (r *Runner) RunJobRetry(jobID, originalRunID int64, attempt int) {
	r.runJobInternal(jobID, runOptions{retryOfRunID: originalRunID, retryAttempt: attempt})
}

// runJobInternal is the workhorse executed by RunJob/RunJobManual/RunJobRetry.
// opts carries auxiliary state (retry attempt, manual flag) that affects
// run-row population and retry scheduling.
func (r *Runner) runJobInternal(jobID int64, opts runOptions) {
	if !r.tryMarkStart() {
		log.Printf("runner: refusing to start job %d — daemon is draining", jobID)
		return
	}
	defer r.markFinish()
	r.runAdmittedJob(jobID, opts)
}

func (r *Runner) runAdmittedJob(jobID int64, opts runOptions) {

	// Look up the job name before queuing so the queue entry is informative.
	jobName := fmt.Sprintf("Job #%d", jobID)
	if j, err := r.db.GetJob(jobID); err == nil {
		if j.IsLegacyHistory() {
			log.Printf("runner: refusing to run legacy history job %d (%q)", jobID, j.Name)
			return
		}
		if !opts.manual && j.ScheduleLocked {
			log.Printf("runner: refusing scheduled run for schedule-locked job %d (%q)", jobID, j.Name)
			return
		}
		jobName = j.Name
	}

	entry := QueueEntry{
		ID:       newQueueID(),
		JobID:    jobID,
		JobName:  jobName,
		Kind:     QueueKindBackup,
		Status:   QueueStatusQueued,
		QueuedAt: time.Now().Format(time.RFC3339),
	}
	r.queueMu.Lock()
	r.queue = append(r.queue, entry)
	r.queueMu.Unlock()

	r.broadcastQueueUpdate()

	r.mu.Lock()
	defer r.mu.Unlock()

	// Remove ourselves from the queue now that we hold the lock. If our
	// entry is already gone and the job is flagged as cancelled-while-queued,
	// abort before doing any work (issue #238, #302).
	r.queueMu.Lock()
	foundSelf := false
	for i, e := range r.queue {
		if e.ID == entry.ID {
			r.queue = append(r.queue[:i], r.queue[i+1:]...)
			foundSelf = true
			break
		}
	}
	cancelled := false
	if !foundSelf {
		if _, ok := r.queueCancelledIDs[entry.ID]; ok {
			delete(r.queueCancelledIDs, entry.ID)
			cancelled = true
		}
	}
	r.queueMu.Unlock()

	r.broadcastQueueUpdate()
	if cancelled {
		log.Printf("runner: job %d was cancelled while queued — skipping run", jobID)
		return
	}

	job, err := r.db.GetJob(jobID)
	if err != nil {
		log.Printf("runner: failed to get job %d: %v", jobID, err)
		return
	}

	// Recover forceType from the original run when retrying, so a failed
	// scheduled full backup (issue #322) or other forced run retries with the
	// same backup type rather than reverting to the job's default chain.
	if opts.retryOfRunID > 0 && opts.forceType == "" {
		if origRun, err := r.db.GetJobRun(opts.retryOfRunID); err == nil {
			if origRun.BackupType == "full" && job.BackupTypeChain != "" && job.BackupTypeChain != "full" {
				opts.forceType = "full"
			}
		}
	}

	items, err := r.db.GetJobItems(jobID)
	if err != nil {
		log.Printf("runner: failed to get items for job %d: %v", jobID, err)
		return
	}

	// Multi-Destination fan-out (#803 / ADR 0014): when a Job has one or more
	// Secondary Destinations attached, capture workloads once locally and fan
	// out concurrently to Primary + Secondary Destinations. Single-Destination
	// Jobs stay on the existing fast path below.
	if len(job.SecondaryDestinations) > 0 {
		r.runMultiDestJob(job, items, opts)
		return
	}

	dest, err := r.db.GetStorageDestination(job.StorageDestID)
	if err != nil {
		log.Printf("runner: failed to get storage for job %d: %v", jobID, err)
		return
	}

	// Circuit breaker: if open for this destination, skip the run.
	if r.breaker.IsOpen(dest) {
		log.Printf("runner: breaker open for dest %d (%s) — skipping job %d (%s)",
			dest.ID, dest.Name, jobID, job.Name)
		skipped := db.JobRun{
			JobID:        job.ID,
			Status:       "skipped",
			BackupType:   r.resolveBackupType(job, opts).BackupType,
			RetryAttempt: opts.retryAttempt,
			RetryOfRunID: opts.retryOfRunIDPtr(),
		}
		runID, createErr := r.db.CreateJobRun(skipped)
		if createErr != nil {
			log.Printf("runner: failed to create breaker-skipped run for job %d: %v", jobID, createErr)
			return
		}
		skipped.ID = runID
		openedAt := ""
		if dest.BreakerOpenedAt != nil {
			openedAt = dest.BreakerOpenedAt.Format(time.RFC3339)
		}
		skipped.Log = fmt.Sprintf("Breaker open for destination %q since %s", dest.Name, openedAt)
		r.runLog(runID, runLogLevelWarn, skipped.Log, nil)
		// Breaker-open skip: do NOT schedule retry. The breaker exists
		// precisely to avoid hammering an unhealthy destination.
		if updErr := r.db.UpdateJobRun(skipped); updErr != nil {
			log.Printf("runner: failed to update breaker-skipped run %d: %v", runID, updErr)
		}
		r.broadcast(map[string]any{
			"type":   "job_run_completed",
			"job_id": jobID,
			"run_id": runID,
			"status": "skipped",
		})
		// A breaker-skipped retry ends a failed run's chain (#788).
		r.reportDeadMansSwitch(job, skipped, opts, false)
		return
	}

	// Pre-flight: verify the destination is reachable before opening any
	// backup pipeline. A flaky destination should not tie up the run slot.
	// Failure records a "skipped" run and returns
	// early so retry policy can pick it up on the next tick (Task 7).
	if pfErr := preflight(context.Background(), dest, r.backgroundWork.Go); pfErr != nil {
		log.Printf("runner: preflight failed for job %d (%s) -> dest %s: %v",
			jobID, job.Name, dest.Name, pfErr)
		skippedRun := db.JobRun{
			JobID:        job.ID,
			Status:       "skipped",
			BackupType:   r.resolveBackupType(job, opts).BackupType,
			ItemsTotal:   0,
			RetryAttempt: opts.retryAttempt,
			RetryOfRunID: opts.retryOfRunIDPtr(),
		}
		runID, createErr := r.db.CreateJobRun(skippedRun)
		if createErr != nil {
			log.Printf("runner: failed to create skipped run for job %d: %v", jobID, createErr)
			return
		}
		skippedRun.ID = runID
		skippedRun.Log = fmt.Sprintf("Pre-flight check failed: %v", pfErr)
		r.runLog(runID, runLogLevelWarn, skippedRun.Log, nil)
		// Preflight failure is potentially transient (DNS blip, mount
		// remount, etc.) — schedule a retry per policy.
		r.scheduleRetryIfDue(&skippedRun, job, dest, opts)
		if updErr := r.db.UpdateJobRun(skippedRun); updErr != nil {
			log.Printf("runner: failed to update skipped run %d: %v", runID, updErr)
		}
		r.broadcast(map[string]any{
			"type":   "job_run_completed",
			"job_id": jobID,
			"run_id": runID,
			"status": "skipped",
		})
		r.breaker.RecordFailure(r.db, dest)
		// A preflight-skipped retry with none left ends a failed run's chain.
		r.reportDeadMansSwitch(job, skippedRun, opts, false)
		return
	}

	// Reconcile auto-include containers (issue #324). When enabled, newly
	// discovered containers are automatically added to the job's item list before
	// adaptive busy checks and backup run.
	if job.AutoIncludeContainers {
		r.reconcileAutoIncludeContainers(job, &items)
	}

	// Adaptive backups gate (issue #240): defer the run while any of the
	// job's workloads are actively in use. Manual "Run Now" is exempt — an
	// operator clicking the button wants the backup immediately. The probe
	// deadline matters: this code holds the global run mutex, so a hung
	// Docker/libvirt socket must degrade to fail-open, not block all jobs.
	if job.AdaptiveEnabled && !opts.manual {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		reason := r.adaptiveBusyReason(probeCtx, items)
		probeCancel()
		if reason != "" && r.adaptivePostpone(jobID, job.Name, reason) {
			return
		}
	}
	// Any run that proceeds (scheduled, manual, or forced after max
	// postpone) closes the job's postpone window.
	r.adaptiveClearPostpone(jobID)

	// Resolve the actual backup type for this run (full/incremental/differential).
	btResult := r.resolveBackupType(job, opts)

	// Stale-item detection (#119). Items whose backing container/VM/folder/
	// plugin/dataset no longer exists are SKIPPED (not failed) and flagged in
	// the DB for user-triggered remediation — Vault never auto-removes them.
	// For jobs with AutoIncludeContainers enabled (issue #324), missing containers
	// that have exceeded the absence grace period are automatically pruned.
	// This runs BEFORE the run record is created so ItemsTotal and the
	// job_run_started broadcast reflect the items we actually process.
	// originalItemCount and staleNames are captured outside the stale-detection
	// block so the all-items-missing guard below (#138) can report how many
	// targets were expected and which ones vanished.
	// Stale-item detection (#119 / #138).
	var ok bool
	items, ok = r.filterStaleItems(job, items, btResult.BackupType, opts)
	if !ok {
		return
	}

	// Pre-flight container image format check (#665, #875, ADR 0018):
	// promote incremental/differential classic runs to a Full Backup whenever
	// any backed-up container transitions between archive and digest-only (or
	// lands a new digest-only container on an archive-only chain).
	var imageFormatPromotionReason string
	if !dest.DedupEnabled && btResult.BackupType != "full" && btResult.ParentRP != nil {
		effectiveFormats := r.resolveEffectiveContainerImageFormats(context.Background(), job, items)
		if promoted, reason := r.chainImageFormatTransition(btResult.ParentRP, effectiveFormats); promoted {
			log.Printf("runner: job %d: promoting %s backup to full: %s", jobID, btResult.BackupType, reason)
			imageFormatPromotionReason = reason
			btResult = backupTypeResult{BackupType: "full"}
		}
	}

	// Containers only coordinated with their Container Group (skip_backup)
	// are stopped and started but never backed up (#800).
	itemsToBackUp := len(items) - countCoordinateOnly(items)
	run := db.JobRun{
		JobID:        job.ID,
		Status:       "running",
		BackupType:   btResult.BackupType,
		ItemsTotal:   itemsToBackUp,
		RetryAttempt: opts.retryAttempt,
		RetryOfRunID: opts.retryOfRunIDPtr(),
	}
	runID, err := r.db.CreateJobRun(run)
	if err != nil {
		log.Printf("runner: failed to create job run for job %d: %v", jobID, err)
		return
	}
	run.ID = runID
	defer r.forgetHealthGroup(runID)
	if imageFormatPromotionReason != "" {
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Promoted backup to full chain boundary: %s", imageFormatPromotionReason),
			map[string]any{"reason": imageFormatPromotionReason})
	}

	// Per-Job Dead Man's Switch (#788): /start now, the outcome once every
	// other deferred step (including panic recovery) has settled the run.
	// Both return at once; delivery runs in the background.
	// userCancelled is set below when the run ends cancelled: the operator
	// pressed Cancel, rather than the stall watchdog stopping it.
	userCancelled := false
	if r.deadMansSwitch != nil {
		r.deadMansSwitch.JobStarted(job.ID)
		defer func() { r.reportDeadMansSwitch(job, run, opts, userCancelled) }()
	}

	// Create a cancellable context with NO wall-clock timeout (issue #110).
	// A backup that is actively transferring data must never be killed by an
	// elapsed-time cap — a legitimate initial backup over a slow WAN link can
	// run for many hours. The no-progress stall watchdog below is the sole
	// automatic canceller (it fires only when zero bytes flow for
	// stallCancelTimeout), and CancelJob() triggers the stored cancel func on
	// demand — per-request stall detection rather than a total-job deadline.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Per-run storage diagnostics (#455): retries, resumes, and bytes read
	// are collected for the run log and its summary.
	runDiag := r.newRunDiag(runID)
	ctx = storage.WithDiagStats(ctx, runDiag)
	ctx = r.withProgressReporter(ctx)

	r.cancelMu.Lock()
	r.cancelFn = cancel
	r.cancellingJobID = jobID
	r.cancellingRunID = runID
	r.cancelMu.Unlock()

	// Clear the cancel function when we're done.
	defer func() {
		r.cancelMu.Lock()
		r.cancelFn = nil
		r.cancellingJobID = 0
		r.cancellingRunID = 0
		r.cancelMu.Unlock()
	}()

	// Recover from panics so the run is marked failed instead of staying "running" forever.
	defer func() {
		r.setRunStatus(nil)
		if rec := recover(); rec != nil {
			log.Printf("runner: PANIC during job %d run %d: %v", jobID, runID, rec)
			run.Status = "failed"
			run.Log = fmt.Sprintf("Internal error (panic): %v", rec)
			r.runLog(runID, runLogLevelError, fmt.Sprintf("Internal error (panic): %v", rec), nil)
			// Panic is potentially transient; schedule a retry. The
			// breaker check inside scheduleRetryIfDue prevents storms
			// against a broken destination.
			r.scheduleRetryIfDue(&run, job, dest, opts)
			if updateErr := r.db.UpdateJobRun(run); updateErr != nil {
				log.Printf("runner: failed to mark panicked run %d as failed: %v", runID, updateErr)
			}
			if freshDest, ferr := r.db.GetStorageDestination(dest.ID); ferr == nil {
				r.breaker.RecordFailure(r.db, freshDest)
			}
			r.broadcast(map[string]any{
				"type":   "job_run_completed",
				"job_id": jobID,
				"run_id": runID,
				"status": "failed",
			})
			// Trigger anomaly evaluation even for panicked runs; the
			// reliability detector needs to know about all failures.
			// EnqueueRun is non-blocking by contract.
			if r.evaluator != nil {
				r.evaluator.EnqueueRun(runID)
			}
		}
	}()

	r.broadcast(map[string]any{
		"type":        "job_run_started",
		"job_id":      jobID,
		"run_id":      runID,
		"job_name":    job.Name,
		"run_type":    "backup",
		"items_total": itemsToBackUp,
	})

	r.setRunStatus(&RunStatus{
		Active:     true,
		JobID:      jobID,
		RunID:      runID,
		JobName:    job.Name,
		RunType:    "backup",
		ItemsTotal: itemsToBackUp,
		StartedAt:  time.Now().Format(time.RFC3339),
	})

	// Initialize progress tracking for stall detection.
	r.lastProgressMu.Lock()
	r.lastProgress = time.Now()
	r.lastProgressMu.Unlock()

	// Start a stall detector goroutine. It warns when no progress is received
	// for stallWarnInterval, and cancels the job after stallCancelTimeout. It
	// lives until this run returns, not until ctx is cancelled, so a run that
	// refuses to unwind keeps reporting instead of going silent (issue #265).
	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	r.startStallWatchdog(ctx, watchdogDone, cancel, jobID, runID, 5*time.Minute, stallWarnInterval, stallCancelTimeout)

	startedDetails := map[string]any{
		"job_id": jobID, "run_id": runID, "items": len(items),
		"items_list":  jobItemNames(items),
		"job_name":    job.Name,
		"backup_type": btResult.BackupType,
		"destination": dest.Name,
	}
	if job.Schedule != "" {
		startedDetails["schedule"] = job.Schedule
	}
	r.logActivity("info", "backup", fmt.Sprintf("Backup started, job=%q", job.Name),
		structuredDetails(startedDetails))
	startedDetails["storage_type"] = dest.Type
	r.runLog(runID, runLogLevelInfo,
		// Identifiers for troubleshooting (#455). Named "Run details", not
		// "Backup started": the activity feed already narrates the start and
		// the run log must not duplicate it (#328).
		fmt.Sprintf("Run details: job=%q, job_id=%d, run_id=%d, destination=%q (%s), items=%d, backup_type=%s",
			job.Name, jobID, runID, dest.Name, dest.Type, len(items), btResult.BackupType),
		startedDetails)

	// <job name>/<timestamp>. The run ID used to lead the folder name, which
	// made every run of a job sort apart from its siblings and buried the one
	// thing an operator browsing storage actually wants — when it ran
	// (issue #319). The run ID lives in the database, where the restore point
	// already links back to it.
	timestamp := time.Now().Format("2006-01-02_150405")
	basePath := uniqueRunPath(dest, fmt.Sprintf("%s/%s", job.Name, timestamp), runID)

	// Resolve encryption passphrase if job has encryption enabled.
	var encryptPassphrase string
	if job.Encryption == "age" {
		encryptPassphrase = r.resolvePassphrase()
		if encryptPassphrase == "" {
			log.Printf("runner: job %d has encryption=age but no passphrase configured", jobID)
			run.Status = "failed"
			run.Log = "Encryption enabled but no passphrase configured in settings\n"
			r.runLog(runID, runLogLevelError, "Encryption enabled but no passphrase configured in settings", nil)
			r.scheduleRetryIfDue(&run, job, dest, opts)
			_ = r.db.UpdateJobRun(run)
			return
		}
	}

	// Execute pre-script if configured.
	if job.PreScript != "" {
		log.Printf("runner: job %d executing pre-script: %s", jobID, job.PreScript)
		output, err := runScript(job.PreScript, defaultScriptTimeout, scriptContextEnv(job, runID, "starting"))
		if output != "" {
			log.Printf("runner: pre-script output: %s", strings.TrimSpace(output))
		}
		if err != nil {
			log.Printf("runner: job %d pre-script failed: %v", jobID, err)
			run.Status = "failed"
			run.Log = fmt.Sprintf("Pre-script failed: %v\nOutput: %s", err, output)
			r.runLog(runID, runLogLevelError, fmt.Sprintf("Pre-script failed: %v", err),
				map[string]any{"output": strings.TrimSpace(output)})
			r.scheduleRetryIfDue(&run, job, dest, opts)
			_ = r.db.UpdateJobRun(run)
			r.logActivity("error", "backup",
				fmt.Sprintf("Pre-script failed, job=%q", job.Name),
				terminalDetails(map[string]any{
					"job_id": jobID, "run_id": runID, "script": job.PreScript, "error": err.Error(),
				}))
			return
		}
	}

	var (
		totalSize      int64
		itemsDone      int
		itemsFailed    int
		itemsProcessed int
		// Items that succeeded but could not archive every file intact
		// (issue #393) — enough on its own to make the run partial.
		itemsWithSkips int
		// Items whose Database Dump failed while their volume files were
		// still archived (#790) — also enough to make the run partial.
		itemsWithDumpFailures int
		itemResults           []map[string]any
		itemChecksums         = make(map[string]map[string]string)
		itemImageFormats      = make(map[string]string)
		itemImageDigests      = make(map[string]string)
		vmCheckpoints         = make(map[string]string)
		// zfsSnapshots records the ZFS snapshot created per item so the next
		// incremental/differential run can resolve its -i parent from the
		// restore point instead of guessing (issue #180).
		zfsSnapshots = make(map[string]string)
		// itemManifests holds per-item dedup manifest IDs (hex-encoded) for
		// the dedup path. Populated when result.Meta["manifest_id"] is set
		// by backupItemChunked. Persisted in restore_point metadata as
		// "item_manifests" so the restore path can resolve manifests per
		// item even in multi-item jobs.
		itemManifests = make(map[string]string)
		// dedupVerified records that at least one item was read back and
		// re-hashed on the dedup path (issue #382). Dedup has no per-file
		// checksums to put in itemChecksums, so without this the restore
		// point of a verified dedup run looked identical to an unverified
		// one.
		dedupVerified bool
		failedNames   []string
		jobStart      = time.Now()
		// vaultRestarted names the containers Vault stopped and started
		// again in this run: the only ones auto-update may touch (#801).
		vaultRestarted = map[string]bool{}
	)

	// Resolve the container order once per run (#798): container items run,
	// stop and start in this order; other items keep their positions.
	var containerPlan containerOrderPlan
	if hasContainerItems(items) {
		containerPlan = r.resolveContainerOrder(job, items)
		if job.ContainerMode == "stop_all" {
			items = applyContainerOrder(items, containerPlan.Start)
		} else {
			// A Container Group runs at its first member's position, its
			// members back to back (#800).
			items = layoutContainerUnits(items, groupContainerUnits(containerPlan.Start))
		}
		r.logContainerOrder(runID, containerPlan)
	}

	// Repair containers an interrupted auto-update left (#801) before the
	// run looks them up by name.
	if hasContainerItems(items) {
		r.reconcileContainerUpdates(ctx, runID)
	}

	// Resolve container IDs by name — stored IDs may be stale after
	// container updates, reboots, or Docker Compose recreates.
	resolvedIDs := make(map[string]string) // item_name -> current container ID
	if hasContainerItems(items) {
		ch, err := engine.NewContainerHandler()
		if err == nil {
			if current, err := ch.ListItems(); err == nil {
				byName := make(map[string]string, len(current))
				for _, c := range current {
					if id, ok := c.Settings["id"].(string); ok {
						byName[c.Name] = id
					}
				}
				for _, item := range items {
					if item.ItemType == "container" {
						if currentID, ok := byName[item.ItemName]; ok && currentID != item.ItemID {
							log.Printf("runner: container %q: ID changed from %s to %s (resolved by name)",
								item.ItemName, engine.ShortID(item.ItemID), engine.ShortID(currentID))
							resolvedIDs[item.ItemName] = currentID
						}
					}
				}
			}
		}
	}

	// Snapshot-and-Resume (#799): clear leftovers of an earlier crash before
	// this run takes snapshots of its own (per container, per Container
	// Group, or shared across a stop_all batch, #800).
	if anySnapshotResume(job, items) {
		r.reapSnapshots(ctx, runID)
	}

	// Read once per run rather than per item: both are global settings, and a
	// mid-run change should not apply to only some of a job's items.
	globalExcludes := r.globalExcludePaths()
	labelExclusions, lblErr := r.db.GetSettingBool("label_exclusions_enabled", docsmeta.DefaultBool("label_exclusions_enabled"))
	if lblErr != nil {
		log.Printf("runner: reading label_exclusions_enabled: %v", lblErr)
	}
	appdataPath := r.appdataPath()

	// probeItem is the engine view of a container item a batch inspects
	// before stopping it: the same volume filters as its backup, and the
	// differential reference when the parent Restore Point holds it.
	probeItem := func(item db.JobItem) engine.BackupItem {
		settings, _ := item.ParsedSettings()
		bi := engine.BackupItem{Name: item.ItemName, Type: item.ItemType,
			Settings: containerItemSettings(job, settings, globalExcludes, appdataPath, labelExclusions)}
		bi.Settings["id"] = item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			bi.Settings["id"] = resolved
		}
		if btResult.ParentRP != nil && itemCapturedInParentRP(btResult.ParentRP, item.ItemName) {
			bi.Settings["changed_since"] = btResult.ParentRP.CreatedAt.Format(time.RFC3339)
		}
		return bi
	}

	// one_by_one Container Groups (#800): each group stops, backs up and
	// starts as one unit. The deferred abandon restarts anything a group
	// still holds stopped on a panic or early return.
	var groups *containerOrchestration
	if job.ContainerMode != "stop_all" && hasContainerItems(items) {
		groups = r.newContainerOrchestration(runID, job, containerPlan, dest, probeItem)
		defer groups.abandon()
	}

	// stop_all mode: Database Dumps need a running server, so the pre-stop
	// live-dump hook runs immediately before the ordered stop and the
	// container backups consume its results (#790).
	if job.ContainerMode == "stop_all" {
		var cleanupDumps func()
		ctx, cleanupDumps = r.preStopDatabaseDumps(ctx, runID, items, resolvedIDs, dest)
		defer cleanupDumps()
	}

	// stop_all mode: stop all container items up-front in reverse start
	// order, set no_stop so the individual handler skips stop/start, then
	// restart them in start order after the loop (#798). A container that
	// fails to stop is failed, never silently backed up live.
	//
	// With Snapshot-and-Resume, one shared snapshot per dataset or subvolume
	// is taken across the batch once it is stopped, and the covered prefix
	// restarts at once; only the others stay stopped while archived (#800).
	// The deferred abandon releases any unreleased snapshots once and restarts
	// any containers still stopped on a panic or early return (#851).
	stopFailures := map[string]error{}
	var stopAll *stopAllBatch
	if job.ContainerMode == "stop_all" && hasContainerItems(items) {
		stopAll = r.newStopAllBatch(runID, job, containerPlan, probeItem)
		defer stopAll.abandon()
		stopFailures = stopAll.begin(ctx, items, resolvedIDs)
	}

	// Deferred remote upload mode (#77): stage every item locally first, restart
	// stop_all containers as soon as staging finishes, then upload to remote
	// storage in a second phase. Local destinations always run inline.
	// Dedup-enabled destinations also run inline so the chunked backup path
	// is taken in backupItem rather than the classic stage-then-upload split.
	deferred := job.DeferRemoteUpload && dest.Type != "local" && !dest.DedupEnabled
	type stagedItemEntry struct {
		engineItem engine.BackupItem
		dbItem     db.JobItem
		itemPath   string
		tmpDir     string
		cleanup    func()
		result     *engine.BackupResult
		// vmMeta is the cold VM shutdown record for the item entry (#836).
		vmMeta map[string]any
	}
	var stagedItems []stagedItemEntry
	// vmShutdownNotes explain aborted cold VM shutdowns in the run's
	// notification (#836).
	var vmShutdownNotes []string
	var vmShutdownAborts int
	defer func() {
		for _, s := range stagedItems {
			if s.cleanup != nil {
				s.cleanup()
			}
		}
	}()

	// Flash Drive items backed up this run, recorded in the Restore Point so
	// restore and ZIP export know each one's scope (#796).
	flashRuns := map[string]flash.Options{}

	for itemIdx, item := range items {
		// Check for cancellation between items.
		if ctx.Err() != nil {
			log.Printf("runner: job %d cancelled between items", jobID)
			break
		}

		// Finish the previous Container Group, or begin this item's group
		// at its first member (#800).
		groups.step(ctx, item, stopFailures)
		stopAll.step(item.ItemName)

		var settings map[string]any
		if err := json.Unmarshal([]byte(item.Settings), &settings); err != nil {
			settings = make(map[string]any)
		}

		itemID := item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			itemID = resolved
		}

		backupItem := engine.BackupItem{
			Name: item.ItemName,
			Type: item.ItemType,
			Settings: map[string]any{
				"id":    itemID,
				"image": settings["image"],
				"state": settings["state"],
			},
			Compression: engine.JoinCompression(job.Compression, job.CompressionLevel),
		}

		// skip_backup (Coordinate stop/start only): stopped and started with
		// its Container Group, never archived (#800). It is not a Backup
		// Item, so a failed stop is a warning, not a failed item.
		if db.CoordinateOnly(settings) && item.ItemType == "container" {
			if stopErr := stopFailures[item.ItemName]; stopErr != nil {
				r.runLog(runID, runLogLevelWarn,
					fmt.Sprintf("%s (Coordinate stop/start only, Container Group %q) did not stop: %v", item.ItemName, db.ContainerGroupName(settings), stopErr),
					map[string]any{"item_name": item.ItemName, "container_group": db.ContainerGroupName(settings), "error": stopErr.Error()})
			}
			r.runLog(runID, runLogLevelInfo,
				fmt.Sprintf("Not backing up %s: only stopped and started with Container Group %q (Coordinate stop/start only)", item.ItemName, db.ContainerGroupName(settings)),
				map[string]any{"item_name": item.ItemName, "container_group": db.ContainerGroupName(settings), "skip_backup": true})
			continue
		}

		if item.ItemType == "container" && stopFailures[item.ItemName] != nil {
			stopErr := stopFailures[item.ItemName]
			itemsProcessed++
			itemsFailed++
			failedNames = append(failedNames, item.ItemName)
			itemResults = append(itemResults, map[string]any{
				"name":     item.ItemName,
				"type":     item.ItemType,
				"item_id":  item.ItemID,
				"settings": item.Settings,
				"status":   "failed",
				"error":    stopErr.Error(),
			})
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Failed: %s (%s): %v, item=%d/%d", item.ItemName, item.ItemType, stopErr, itemsProcessed, itemsToBackUp),
				map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": stopErr.Error()})
			continue
		}

		itemCtx := ctx
		if item.ItemType == "container" {
			maps.Copy(backupItem.Settings, containerItemSettings(job, settings, globalExcludes, appdataPath, labelExclusions))
			if job.ContainerMode == "stop_all" {
				backupItem.Settings["no_stop"] = true
				itemCtx = stopAll.prepare(ctx, item.ItemName, backupItem.Settings)
			} else {
				itemCtx = groups.prepare(ctx, item.ItemName, backupItem.Settings)
			}
		}

		// VM items need the backup mode (snapshot or cold).
		if item.ItemType == "vm" {
			maps.Copy(backupItem.Settings, settings)
			backupItem.Settings["id"] = itemID
			backupItem.Settings["backup_mode"] = job.VMMode
			backupItem.Settings["backup_type"] = btResult.BackupType
			backupItem.Settings["backup_run_id"] = runID
			applyVMShutdownSettings(backupItem.Settings, job)
			// For incremental/differential, read the parent libvirt checkpoint
			// from the parent restore point metadata. The engine falls back
			// to a full backup if the named checkpoint no longer exists.
			if btResult.ParentRP != nil && btResult.BackupType != "full" {
				if cp := vmCheckpointFromRPMeta(btResult.ParentRP.Metadata, item.ItemName); cp != "" {
					backupItem.Settings["parent_checkpoint"] = cp
				}
			}
		}

		// Flash Drive items keep item_type "folder"; their scope settings ride
		// along so the engine resolves the scope and safety floor (#796).
		flashOpts, isFlash := forwardFlashSettings(backupItem.Settings, item.ItemType, settings)
		if isFlash {
			flashRuns[item.ItemName] = flashOpts
		}

		if btResult.ParentRP != nil && classicDiffListingType(item.ItemType) {
			if isFlash && flashScopeChanged(btResult.ParentRP, item, flashOpts) {
				// The parent holds a different part of the boot drive, so its
				// listing and manifest paths do not line up with this one.
				log.Printf("runner: Flash Drive item %s changed scope since restore point #%d — taking full capture", item.ItemName, btResult.ParentRP.ID)
			} else if itemCapturedInParentRP(btResult.ParentRP, item.ItemName) {
				backupItem.Settings["changed_since"] = btResult.ParentRP.CreatedAt.Format(time.RFC3339)
				r.setSQLiteReference(backupItem.Settings, item.ItemType, btResult.ParentRP)
				// Classic (non-dedup) differentials/incrementals load the parent's
				// effective listing (folder: item-relative paths; container:
				// per-volume paths keyed by mount source) so the engine can detect
				// NEW files with stale mtimes (issue #320). When the listing is
				// unavailable the engine degrades to a FULL archive instead of
				// silently mtime-only filtering — which would drop a NEW stale-mtime
				// file (e.g. cp -a), the literal issue #320 data-loss class. The
				// dedup path carries forward via the parent manifest in the engine,
				// so it never takes this branch.
				if !dest.DedupEnabled {
					if item.ItemType == "container" {
						if prevDigest := btResult.ParentRP.ItemImageDigests()[item.ItemName]; prevDigest != "" {
							backupItem.Settings[engine.SettingPrevImageDigest] = prevDigest
						}
					}
					var listingPaths []string
					var volumeListingPaths map[string][]string
					var volumeResolvedSources map[string]string
					if item.ItemType == "folder" || item.ItemType == "plugin" {
						// A plugin's config directory is a single tree, so it
						// takes the folder listing shape (issue #351).
						listingPaths = r.loadParentListingPaths(btResult.ParentRP, dest, item.ItemName, encryptPassphrase)
					} else {
						volumeListingPaths, volumeResolvedSources = r.loadParentVolumeListingPaths(btResult.ParentRP, dest, item.ItemName, encryptPassphrase)
					}
					applyClassicDiffListing(backupItem.Settings, item.ItemType, listingPaths, volumeListingPaths, volumeResolvedSources)
					if _, hasChangedSince := backupItem.Settings["changed_since"]; !hasChangedSince {
						log.Printf("runner: parent listing unavailable for %s — degrading %s backup to a full archive (mtime-only filtering would drop stale-mtime new files)", item.ItemName, btResult.BackupType)
					}
				}
			} else {
				log.Printf("runner: %s item %s not present in parent restore point #%d — taking full capture", item.ItemType, item.ItemName, btResult.ParentRP.ID)
			}
		}

		// Folder items need the path from settings.
		if item.ItemType == "folder" {
			backupItem.Settings["path"] = settings["path"]
			backupItem.Settings["preset"] = settings["preset"]
			if merged := mergeExclusions(settings["exclude_paths"], globalExcludes); len(merged) > 0 {
				backupItem.Settings["exclude_paths"] = merged
			}
		}

		// SQLite Online Backup (#791) is decided from the item's own settings,
		// before stop_all marks every container no_stop for the engine.
		forwardSQLiteSetting(backupItem.Settings, item.ItemType, settings)

		// Plugin items take exclusions the same way, but no path: the handler
		// derives the config directory from the plugin name, and the "path"
		// key is a test-only seam (issue #351).
		if item.ItemType == "plugin" {
			if merged := mergeExclusions(settings["exclude_paths"], globalExcludes); len(merged) > 0 {
				backupItem.Settings["exclude_paths"] = merged
			}
		}

		// ZFS items need the dataset and related metadata from settings.
		if item.ItemType == "zfs" {
			maps.Copy(backupItem.Settings, settings)
			backupItem.Settings["backup_type"] = btResult.BackupType
			// For incremental/differential ZFS backups, read the parent
			// snapshot for this item from the parent restore point's
			// zfs_snapshots metadata (written below on success). The engine
			// falls back to a full backup when it is absent or the snapshot
			// no longer exists on the dataset (issue #180).
			if btResult.ParentRP != nil && btResult.BackupType != "full" {
				if ps := zfsSnapshotFromRPMeta(btResult.ParentRP.Metadata, item.ItemName); ps != "" {
					backupItem.Settings["parent_snapshot"] = ps
				}
			}
		}

		itemPath := filepath.Join(basePath, item.ItemName)

		r.broadcast(map[string]any{
			"type":        "item_backup_start",
			"job_id":      jobID,
			"run_id":      runID,
			"item_name":   item.ItemName,
			"item_type":   item.ItemType,
			"items_total": itemsToBackUp,
			"items_done":  itemsDone,
		})

		r.updateRunProgress(itemsDone, itemsFailed, item.ItemName)
		r.updateCurrentItemProgress(item.ItemType, 0, "Starting...")
		itemStart := time.Now()
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Backing up %s (%s) — item %d of %d",
				item.ItemName, item.ItemType, itemIdx+1, len(items)),
			map[string]any{"item_name": item.ItemName, "item_type": item.ItemType})

		if deferred {
			r.broadcast(map[string]any{
				"type":      "backup_phase",
				"job_id":    jobID,
				"run_id":    runID,
				"phase":     "staging",
				"item_name": item.ItemName,
				"item_type": item.ItemType,
			})
			stageCtx, vmCapture := withVMShutdownCapture(itemCtx, item.ItemType)
			tmpDir, stageResult, cleanup, stageErr := r.stageItemLocally(stageCtx, runID, backupItem, dest)
			if stageErr == nil && item.ItemType == "container" {
				if fmtErr := r.checkCapturedContainerFormatAgainstParent(item.ItemName, btResult.BackupType, dest.DedupEnabled, btResult.ParentRP, stageResult); fmtErr != nil {
					cleanup()
					stageErr = fmtErr
				}
			}
			vmMeta, vmNote := r.noteVMShutdown(runID, job, item.ItemName, vmCapture, stageErr)
			if vmNote != "" {
				vmShutdownNotes = append(vmShutdownNotes, vmNote)
				vmShutdownAborts++
			}
			if stageErr != nil {
				if ctx.Err() != nil {
					log.Printf("runner: job %d item %s cancelled during staging: %v", jobID, item.ItemName, stageErr)
					break
				}
				itemsProcessed++
				itemsFailed++
				failedNames = append(failedNames, item.ItemName)
				failedEntry := map[string]any{
					"name":     item.ItemName,
					"type":     item.ItemType,
					"item_id":  item.ItemID,
					"settings": item.Settings,
					"status":   "failed",
					"error":    stageErr.Error(),
				}
				maps.Copy(failedEntry, vmMeta)
				itemResults = append(itemResults, failedEntry)
				log.Printf("runner: stage item %s failed: %v", item.ItemName, stageErr)
				r.broadcast(map[string]any{
					"type":        "item_backup_failed",
					"job_id":      jobID,
					"run_id":      runID,
					"item_name":   item.ItemName,
					"item_type":   item.ItemType,
					"items_total": itemsToBackUp,
					"items_done":  itemsDone,
					"error":       stageErr.Error(),
				})
				r.runLog(runID, runLogLevelError,
					fmt.Sprintf("Staging failed: %s (%s): %v, item=%d/%d", item.ItemName, item.ItemType, stageErr, itemsProcessed, itemsToBackUp),
					map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": stageErr.Error()})
			} else {
				stagedItems = append(stagedItems, stagedItemEntry{
					engineItem: backupItem,
					dbItem:     item,
					itemPath:   itemPath,
					tmpDir:     tmpDir,
					cleanup:    cleanup,
					result:     stageResult,
					vmMeta:     vmMeta,
				})
				r.broadcast(map[string]any{
					"type":        "item_staged",
					"job_id":      jobID,
					"run_id":      runID,
					"item_name":   item.ItemName,
					"item_type":   item.ItemType,
					"items_total": itemsToBackUp,
				})
				r.runLog(runID, runLogLevelInfo,
					fmt.Sprintf("Staged %s (%s) locally (deferred upload mode)", item.ItemName, item.ItemType),
					map[string]any{"item_name": item.ItemName, "item_type": item.ItemType})
			}
			_ = r.db.UpdateJobRunProgress(runID, itemsDone, itemsFailed, totalSize)
			r.updateRunProgress(itemsDone, itemsFailed, "")
			continue
		}

		backupCtx, vmCapture := withVMShutdownCapture(itemCtx, item.ItemType)
		result, checksums, backupErr := r.backupItem(backupCtx, runID, backupItem, dest, itemPath, job.VerifyBackup, encryptPassphrase, job.Compression, job.EffectiveUploadConcurrency(), btResult.ParentRP)
		vmMeta, vmNote := r.noteVMShutdown(runID, job, item.ItemName, vmCapture, backupErr)
		if vmNote != "" {
			vmShutdownNotes = append(vmShutdownNotes, vmNote)
			vmShutdownAborts++
		}
		if backupErr != nil {
			// If the context was cancelled, stop processing remaining items.
			if ctx.Err() != nil {
				log.Printf("runner: job %d item %s cancelled: %v", jobID, item.ItemName, backupErr)
				break
			}
			itemsProcessed++
			itemsFailed++
			failedNames = append(failedNames, item.ItemName)
			failedEntry := map[string]any{
				"name":     item.ItemName,
				"type":     item.ItemType,
				"item_id":  item.ItemID,
				"settings": item.Settings,
				"status":   "failed",
				"error":    backupErr.Error(),
			}
			maps.Copy(failedEntry, vmMeta)
			itemResults = append(itemResults, failedEntry)
			log.Printf("runner: backup item %s failed: %v", item.ItemName, backupErr)

			r.broadcast(map[string]any{
				"type":        "item_backup_failed",
				"job_id":      jobID,
				"run_id":      runID,
				"item_name":   item.ItemName,
				"item_type":   item.ItemType,
				"items_total": itemsToBackUp,
				"items_done":  itemsDone,
				"error":       backupErr.Error(),
			})
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Failed: %s (%s): %v, item=%d/%d", item.ItemName, item.ItemType, backupErr, itemsProcessed, itemsToBackUp),
				map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "error": backupErr.Error()})
		} else {
			itemsDone++
			itemsProcessed++
			var itemSize int64
			if result != nil {
				for _, f := range result.Files {
					itemSize += f.Size
				}
			}
			totalSize += itemSize

			resEntry := map[string]any{
				"name":       item.ItemName,
				"type":       item.ItemType,
				"item_id":    item.ItemID,
				"settings":   item.Settings,
				"status":     "ok",
				"size_bytes": itemSize,
			}
			if job.VerifyBackup {
				resEntry["verified"] = true
			}
			markUnchanged(resEntry, result)
			if skipped := markSkippedFiles(resEntry, result); len(skipped) > 0 {
				itemsWithSkips++
				r.runLog(runID, runLogLevelWarn,
					skippedFilesMessage(item.ItemName, item.ItemType, skipped),
					map[string]any{"item_name": item.ItemName, "item_type": item.ItemType, "skipped_files": skipped})
			}
			if r.noteDatabaseDump(runID, jobID, item.ItemName, resEntry, result) {
				itemsWithDumpFailures++
			}
			r.noteSnapshotResume(runID, item.ItemName, resEntry, result)
			if item.ItemType == "container" {
				r.recordContainerImageResult(runID, item.ItemName, dest.DedupEnabled, resEntry, result, itemImageFormats, itemImageDigests)
			}
			markVaultRestarted(vaultRestarted, item.ItemName, result)
			// For ZFS items, capture the snapshot the engine created so future
			// incremental/differential backups can reference it as their -i
			// parent (issue #180).
			if item.ItemType == "zfs" {
				captureZFSResult(backupItem.Settings, result, item.ItemName, zfsSnapshots, resEntry)
			}
			// For VM items, capture the libvirt checkpoint name produced by
			// the engine so future incremental/differential backups can
			// reference it as their parent.
			if item.ItemType == "vm" && result != nil {
				if cp, ok := result.Meta["vm_checkpoint"].(string); ok && cp != "" {
					vmCheckpoints[item.ItemName] = cp
					resEntry["vm_checkpoint"] = cp
				}
				if bt, ok := result.Meta["vm_backup_type"].(string); ok && bt != "" {
					resEntry["vm_backup_type"] = bt
				}
			}
			maps.Copy(resEntry, vmMeta)
			itemResults = append(itemResults, resEntry)

			// Store checksums per item for restore-point metadata.
			if len(checksums) > 0 {
				itemChecksums[item.ItemName] = checksums
			}

			// Capture dedup manifest_id (set by backupItemChunked) so the
			// restore-point row can be linked to the chunked manifest.
			if result != nil {
				if mid, ok := result.Meta["manifest_id"].([]byte); ok && len(mid) == 32 {
					itemManifests[item.ItemName] = hex.EncodeToString(mid)
				}
				if v, ok := result.Meta[metaDedupVerified].(bool); ok && v {
					dedupVerified = true
				}
			}

			r.broadcast(map[string]any{
				"type":        "item_backup_done",
				"job_id":      jobID,
				"run_id":      runID,
				"item_name":   item.ItemName,
				"item_type":   item.ItemType,
				"items_total": itemsToBackUp,
				"items_done":  itemsDone,
				"size_bytes":  itemSize,
				"verified":    job.VerifyBackup,
			})
			// Single-item run: the terminal "Backup finished" summary already
			// carries status/size/duration/items, so a per-item completion line
			// would read as a duplicate (issue #328 QA). Only narrate per-item
			// completion when there are 2+ items, where each line is distinct.
			if len(items) > 1 {
				itemElapsed := time.Since(itemStart)
				r.runLog(runID, runLogLevelInfo,
					fmt.Sprintf("Backed up %s (%s), size=%s, duration=%s, item=%d/%d",
						item.ItemName, item.ItemType, format.Bytes(float64(itemSize)), format.Duration(itemElapsed), itemsProcessed, itemsToBackUp),
					map[string]any{
						"item_name":        item.ItemName,
						"item_type":        item.ItemType,
						"size_bytes":       itemSize,
						"items_total":      itemsToBackUp,
						"items_done":       itemsDone,
						"duration_seconds": int(itemElapsed.Seconds()),
						"duration_ms":      itemElapsed.Milliseconds(),
					})
			}

			// After successful backup of a container item (per-item mode), verify health.
			// In per-item mode the engine handler restarts each container after backup.
			// A Container Group member is checked when its group restarts.
			if item.ItemType == "container" && job.ContainerMode != "stop_all" && !groups.manages(item.ItemName) {
				healthChecks := r.healthGroup(runID)
				healthChecks.Add(1)
				go func(itemID, itemName string) {
					defer healthChecks.Done()
					defer guardPanic("container health check")
					result, err := r.verifyContainerHealth(itemID, itemName, 60*time.Second)
					if err != nil {
						log.Printf("runner: health check error for %s: %v", itemName, err)
						return
					}
					result.Message = redactHealthMessage(result.Message)
					r.broadcast(map[string]any{
						"type":        "container_health_check",
						"job_id":      jobID,
						"name":        result.ContainerName,
						"status":      result.Status,
						"message":     result.Message,
						"duration_ms": result.Duration.Milliseconds(),
					})
					// "running" means the container has no Docker HEALTHCHECK
					// defined and is up — that is a passing check, not a warning.
					hcLevel := "info"
					if result.Status == "unhealthy" || result.Status == "failed" {
						hcLevel = "warn"
					}
					hcMsg := fmt.Sprintf("Health check, container=%s, status=%s", result.ContainerName, result.Status)
					if hcLevel == "warn" && result.Message != "" {
						hcMsg = fmt.Sprintf("Health check, container=%s, status=%s, error=%s", result.ContainerName, result.Status, result.Message)
					}
					r.logActivity(hcLevel, "health", hcMsg,
						structuredDetails(map[string]any{
							"job_id":         jobID,
							"run_id":         runID,
							"container_name": result.ContainerName,
							"status":         result.Status,
							"message":        result.Message,
							"duration_ms":    result.Duration.Milliseconds(),
						}))
				}(item.ItemID, item.ItemName)
			}
		}

		// Update in-flight progress so the UI reflects real-time counts.
		_ = r.db.UpdateJobRunProgress(runID, itemsDone, itemsFailed, totalSize)
		r.updateRunProgress(itemsDone, itemsFailed, "")
	}

	// Restart and release the Container Group the loop ended in (also after
	// a cancelled loop).
	groups.finishActive(ctx)
	// Every archive is done (or the run was cancelled): the shared stop_all
	// snapshots go now, before the restart, health checks and uploads.
	stopAll.release()

	// stop_all mode: restart all containers still stopped from before the loop.
	var restartFailures map[string]error
	if remaining := stopAll.remainingDown(); len(remaining) > 0 {
		stoppedContainerIDs := make([]string, len(remaining))
		for i, c := range remaining {
			stoppedContainerIDs[i] = c.ID
		}
		r.broadcast(map[string]any{
			"type":   "containers_restarting_all",
			"job_id": jobID,
			"count":  len(stoppedContainerIDs),
		})
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Restarting %d container(s)", len(stoppedContainerIDs)), nil)
		restartFailures = stopAll.restartRemaining(ctx)

		// Verify container health after restarts (informational — does not affect status).
		r.broadcast(map[string]any{
			"type":    "phase_message",
			"job_id":  jobID,
			"message": fmt.Sprintf("Verifying health of %d containers...", len(stoppedContainerIDs)),
		})

		// Resolve names via both stored and re-resolved IDs: after a container
		// recreate, stoppedContainerIDs holds the RE-RESOLVED ID, which never
		// matches item.ItemID — exactly the case the resolution machinery
		// exists for (issue #178). Raw ID remains the last-resort fallback.
		nameByID := make(map[string]string, len(items))
		for _, item := range items {
			if item.ItemType == "container" && item.ItemID != "" {
				nameByID[item.ItemID] = item.ItemName
			}
		}
		for itemName, rid := range resolvedIDs {
			nameByID[rid] = itemName
		}

		var healthResults []map[string]any
		for _, id := range stoppedContainerIDs {
			name := id
			if n, ok := nameByID[id]; ok {
				name = n
			}
			result, err := r.verifyContainerHealth(id, name, 60*time.Second)
			if err != nil {
				log.Printf("runner: health check error for %s: %v", name, err)
				continue
			}
			result.Message = redactHealthMessage(result.Message)
			healthResults = append(healthResults, map[string]any{
				"name":        result.ContainerName,
				"status":      result.Status,
				"message":     result.Message,
				"duration_ms": result.Duration.Milliseconds(),
			})
			r.broadcast(map[string]any{
				"type":        "container_health_check",
				"job_id":      jobID,
				"name":        result.ContainerName,
				"status":      result.Status,
				"message":     result.Message,
				"duration_ms": result.Duration.Milliseconds(),
			})
		}
		if len(healthResults) > 0 {
			healthy := 0
			for _, hr := range healthResults {
				if hr["status"] == "healthy" {
					healthy++
				}
			}
			r.logActivity("info", "health",
				fmt.Sprintf("Health check, job=%s", job.Name),
				structuredDetails(map[string]any{
					"summary": map[string]any{
						"job_id":               jobID,
						"run_id":               runID,
						"containers_checked":   len(healthResults),
						"containers_healthy":   healthy,
						"containers_unhealthy": len(healthResults) - healthy,
					},
					"results": healthResults,
				}))
		}
	}

	// Phase 2 of deferred mode: upload all staged items to remote storage.
	// Containers have already been restarted (above) so the upload runs in
	// parallel to normal service. Each item's success/failure is recorded
	// here, mirroring the inline path's accounting.
	if deferred && len(stagedItems) > 0 {
		r.broadcast(map[string]any{
			"type":   "backup_phase",
			"job_id": jobID,
			"run_id": runID,
			"phase":  "uploading",
			"count":  len(stagedItems),
		})
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Upload phase, count=%d, destination=%q", len(stagedItems), dest.Name), nil)
		for _, s := range stagedItems {
			if ctx.Err() != nil {
				log.Printf("runner: job %d cancelled before uploading %s", jobID, s.dbItem.ItemName)
				break
			}
			// Name the item being uploaded so its progress detail is shown
			// (#456); staging cleared the current item when it finished.
			r.updateRunProgress(itemsDone, itemsFailed, s.dbItem.ItemName)
			r.broadcast(map[string]any{
				"type":      "item_upload_start",
				"job_id":    jobID,
				"run_id":    runID,
				"item_name": s.dbItem.ItemName,
				"item_type": s.dbItem.ItemType,
			})
			uploadStart := time.Now()
			checksums, uploadErr := r.uploadStagedFilesN(ctx, runID, s.tmpDir, dest, s.itemPath, job.VerifyBackup, encryptPassphrase, job.Compression, s.dbItem.ItemType, s.dbItem.ItemName, job.EffectiveUploadConcurrency())
			if uploadErr != nil {
				if ctx.Err() != nil {
					log.Printf("runner: job %d upload of %s cancelled: %v", jobID, s.dbItem.ItemName, uploadErr)
					break
				}
				itemsProcessed++
				itemsFailed++
				failedNames = append(failedNames, s.dbItem.ItemName)
				failedEntry := map[string]any{
					"name":     s.dbItem.ItemName,
					"type":     s.dbItem.ItemType,
					"item_id":  s.dbItem.ItemID,
					"settings": s.dbItem.Settings,
					"status":   "failed",
					"error":    uploadErr.Error(),
				}
				maps.Copy(failedEntry, s.vmMeta)
				itemResults = append(itemResults, failedEntry)
				log.Printf("runner: upload item %s failed: %v", s.dbItem.ItemName, uploadErr)
				r.broadcast(map[string]any{
					"type":        "item_backup_failed",
					"job_id":      jobID,
					"run_id":      runID,
					"item_name":   s.dbItem.ItemName,
					"item_type":   s.dbItem.ItemType,
					"items_total": itemsToBackUp,
					"items_done":  itemsDone,
					"error":       uploadErr.Error(),
				})
				r.runLog(runID, runLogLevelError,
					fmt.Sprintf("Upload failed: %s (%s): %v, item=%d/%d", s.dbItem.ItemName, s.dbItem.ItemType, uploadErr, itemsProcessed, itemsToBackUp),
					map[string]any{"item_name": s.dbItem.ItemName, "item_type": s.dbItem.ItemType, "error": uploadErr.Error()})
			} else {
				itemsDone++
				itemsProcessed++
				var itemSize int64
				if s.result != nil {
					for _, f := range s.result.Files {
						itemSize += f.Size
					}
				}
				totalSize += itemSize

				resEntry := map[string]any{
					"name":       s.dbItem.ItemName,
					"type":       s.dbItem.ItemType,
					"item_id":    s.dbItem.ItemID,
					"settings":   s.dbItem.Settings,
					"status":     "ok",
					"size_bytes": itemSize,
				}
				if job.VerifyBackup {
					resEntry["verified"] = true
				}
				markUnchanged(resEntry, s.result)
				if skipped := markSkippedFiles(resEntry, s.result); len(skipped) > 0 {
					itemsWithSkips++
					r.runLog(runID, runLogLevelWarn,
						skippedFilesMessage(s.dbItem.ItemName, s.dbItem.ItemType, skipped),
						map[string]any{"item_name": s.dbItem.ItemName, "item_type": s.dbItem.ItemType, "skipped_files": skipped})
				}
				if r.noteDatabaseDump(runID, jobID, s.dbItem.ItemName, resEntry, s.result) {
					itemsWithDumpFailures++
				}
				r.noteSnapshotResume(runID, s.dbItem.ItemName, resEntry, s.result)
				if s.dbItem.ItemType == "container" {
					r.recordContainerImageResult(runID, s.dbItem.ItemName, dest.DedupEnabled, resEntry, s.result, itemImageFormats, itemImageDigests)
				}
				markVaultRestarted(vaultRestarted, s.dbItem.ItemName, s.result)
				if s.dbItem.ItemType == "zfs" {
					captureZFSResult(s.engineItem.Settings, s.result, s.dbItem.ItemName, zfsSnapshots, resEntry)
				}
				if s.dbItem.ItemType == "vm" && s.result != nil {
					if cp, ok := s.result.Meta["vm_checkpoint"].(string); ok && cp != "" {
						vmCheckpoints[s.dbItem.ItemName] = cp
						resEntry["vm_checkpoint"] = cp
					}
					if bt, ok := s.result.Meta["vm_backup_type"].(string); ok && bt != "" {
						resEntry["vm_backup_type"] = bt
					}
				}
				maps.Copy(resEntry, s.vmMeta)
				itemResults = append(itemResults, resEntry)
				if len(checksums) > 0 {
					itemChecksums[s.dbItem.ItemName] = checksums
				}
				if s.result != nil {
					// Defensive symmetry with the non-deferred path (line 1462);
					// deferred remote upload is currently disabled for dedup destinations.
					if v, ok := s.result.Meta[metaDedupVerified].(bool); ok && v {
						dedupVerified = true
					}
				}
				r.broadcast(map[string]any{
					"type":        "item_backup_done",
					"job_id":      jobID,
					"run_id":      runID,
					"item_name":   s.dbItem.ItemName,
					"item_type":   s.dbItem.ItemType,
					"items_total": itemsToBackUp,
					"items_done":  itemsDone,
					"size_bytes":  itemSize,
					"verified":    job.VerifyBackup,
				})
				uploadElapsed := time.Since(uploadStart)
				r.runLog(runID, runLogLevelInfo,
					fmt.Sprintf("Uploaded %s (%s), size=%s, duration=%s, item=%d/%d",
						s.dbItem.ItemName, s.dbItem.ItemType, format.Bytes(float64(itemSize)), format.Duration(uploadElapsed), itemsDone, len(items)),
					map[string]any{
						"item_name":        s.dbItem.ItemName,
						"item_type":        s.dbItem.ItemType,
						"size_bytes":       itemSize,
						"duration_seconds": int(uploadElapsed.Seconds()),
						"duration_ms":      uploadElapsed.Milliseconds(),
					})
			}
			_ = r.db.UpdateJobRunProgress(runID, itemsDone, itemsFailed, totalSize)
			r.updateRunProgress(itemsDone, itemsFailed, "")
		}
	}

	// A container stop_all could not restart fails its item (#798): the
	// never-start-stopped invariant has a twin — never report green while a
	// container Vault stopped is still down.
	if restartFailures == nil {
		restartFailures = map[string]error{}
	}
	if groups != nil {
		maps.Copy(restartFailures, groups.restartFailures)
		annotateBatchResults(itemResults, groups.outcomes)
	}
	if stopAll != nil {
		maps.Copy(restartFailures, stopAll.restartFailures)
		annotateBatchResults(itemResults, stopAll.outcomes)
	}
	if groups != nil {
		markBatchRestarted(vaultRestarted, groups.outcomes, restartFailures)
	}
	if stopAll != nil {
		markBatchRestarted(vaultRestarted, stopAll.outcomes, restartFailures)
	}
	for _, name := range applyRestartFailures(itemResults, restartFailures) {
		itemsDone--
		itemsFailed++
		failedNames = append(failedNames, name)
	}
	var unreported []string
	itemResults, unreported = addUnreportedRestartFailures(itemResults, restartFailures)
	for _, name := range unreported {
		itemsFailed++
		failedNames = append(failedNames, name)
		r.runLog(runID, runLogLevelError,
			fmt.Sprintf("Failed: %s (container): left stopped: %v", name, restartFailures[name]),
			map[string]any{"item_name": name, "item_type": "container", "error": restartFailures[name].Error()})
	}

	var status string
	// userCancelled tells us whether the cancellation came from the API
	// (operator action) vs. ctx timeout / stall-detector goroutine.
	// Operator cancels MUST NOT trigger retry; stall/timeout SHOULD.
	if ctx.Err() != nil {
		status = "cancelled"
		r.statusMu.RLock()
		if r.currentRun != nil && r.currentRun.Cancelling {
			userCancelled = true
		}
		r.statusMu.RUnlock()
		if userCancelled {
			log.Printf("runner: job %d was cancelled by user after %v", jobID, time.Since(jobStart).Truncate(time.Second))
			run.Log = "Job was cancelled by user"
		} else {
			// There is no longer a wall-clock deadline (issue #110); the only
			// other automatic canceller is the no-progress stall watchdog.
			log.Printf("runner: job %d cancelled by stall watchdog (no progress for %v) after %v", jobID, stallCancelTimeout, time.Since(jobStart).Truncate(time.Second))
			run.Log = fmt.Sprintf("Job cancelled: no data transferred for %v (stall watchdog)", stallCancelTimeout)
		}
	} else {
		// Skipped unreadable files (issue #393) and failed Database Dumps
		// (#790) make an otherwise clean run partial: reporting "completed"
		// would hide the gap, so both reuse the partial status and its
		// JobPartial notification.
		status = backupRunStatus(itemsDone, itemsFailed, itemsWithSkips, itemsWithDumpFailures)
	}

	// Safety net (#138): items were configured and survived stale detection, yet
	// the run ended up with zero backed-up AND zero failed items. There is no
	// legitimate "completed" outcome here — it means every item was silently
	// skipped (e.g. an unforeseen handler edge case). Report a failure rather
	// than a misleading success with nothing backed up.
	// A run whose remaining items are all Coordinate stop/start only (#800)
	// has nothing to back up and is no more a success.
	zeroItemsProcessed := status == "completed" && itemsDone == 0 && itemsFailed == 0 && len(items) > 0
	if zeroItemsProcessed {
		status = "failed"
	}

	run.Status = status
	switch {
	case zeroItemsProcessed && run.ItemsTotal == 0:
		run.Log = fmt.Sprintf("No items were backed up: all %d remaining container(s) are Coordinate stop/start only.", len(items))
	case zeroItemsProcessed:
		run.Log = fmt.Sprintf("No items were backed up despite %d item(s) being configured.", run.ItemsTotal)
	default:
		run.Log = structuredDetails(itemResults)
	}
	run.ItemsDone = itemsDone
	run.ItemsFailed = itemsFailed
	run.SizeBytes = totalSize
	// Schedule a retry on:
	//   - "failed"    (genuine end-of-pipeline failure)
	//   - "cancelled" UNLESS the operator pressed Cancel (stall/timeout
	//     paths set Cancelling=false and benefit from a retry).
	// "completed" / "partial" / user-cancel → no retry.
	// A run that failed only because cold VM shutdowns were aborted is not
	// retried (#836).
	switch status {
	case "failed":
		if !r.skipRetryForShutdownAborts(runID, itemsFailed, vmShutdownAborts) {
			r.scheduleRetryIfDue(&run, job, dest, opts)
		}
	case "cancelled":
		if !userCancelled {
			r.scheduleRetryIfDue(&run, job, dest, opts)
		}
	}
	if err := r.db.UpdateJobRun(run); err != nil {
		log.Printf("runner: failed to update job run %d: %v", runID, err)
	}

	// Fix #112 — clear the live "in progress" dashboard status the moment the
	// run is logically complete and persisted to the DB. The deferred
	// setRunStatus(nil) at the top of this function remains as an idempotent
	// safety net, but clearing here ensures the Dashboard reflects completion
	// even if a slow or stuck finalization step (database backup, snapshot
	// flush, retention enforcement, or notification) delays the function return.
	log.Printf("runner: job %d run %d logically complete (%s); finalizing", jobID, runID, status)
	r.setRunStatus(nil)

	// Record breaker outcome based on final job status. "completed" or
	// "partial" runs count as a destination success (the storage was
	// reachable end-to-end); "failed" counts as a destination failure.
	// "cancelled" is operator action and does not affect the breaker.
	// Re-fetch dest so the breaker sees the latest persisted counters.
	if freshDest, ferr := r.db.GetStorageDestination(dest.ID); ferr == nil {
		switch status {
		case "completed", "partial":
			r.breaker.RecordSuccess(r.db, freshDest)
			if itemsDone > 0 && freshDest.LastHealthCheckStatus == "failed" {
				recovered, recErr := r.db.MarkHealthRecoveredByBackup(dest.ID, jobStart)
				if recErr != nil {
					log.Printf("runner: job %d: failed to clear stale unhealthy status for dest %d: %v", jobID, dest.ID, recErr)
				} else if recovered {
					r.broadcastStorageHealth(dest.ID, "ok", "")
					r.scheduleSnapshotFlush()
				}
			}
		case "failed":
			r.breaker.RecordFailure(r.db, freshDest)
		}
	}

	restorePointRecorded := false
	if itemsDone > 0 {
		rpMeta := map[string]any{
			"items":        itemsDone,
			"items_failed": itemsFailed,
			"job_name":     job.Name,
		}
		// Store per-item sizes so the restore wizard can show individual item sizes.
		itemSizes := collectItemSizes(itemResults)
		if len(itemSizes) > 0 {
			rpMeta["item_sizes"] = itemSizes
		}
		itemTypes := make(map[string]string, len(itemSizes))
		for _, result := range itemResults {
			name, _ := result["name"].(string)
			kind, _ := result["type"].(string)
			if result["status"] != "ok" || name == "" || kind == "" {
				continue
			}
			if prior, found := itemTypes[name]; found && prior != kind {
				// A name shared by different types cannot identify one item.
				itemTypes[name] = ""
				continue
			}
			itemTypes[name] = kind
		}
		if len(itemTypes) > 0 {
			rpMeta["item_types"] = itemTypes
		}
		if fi := flashItemsMeta(flashRuns, itemTypes); len(fi) > 0 {
			rpMeta[flash.MetadataKey] = fi
		}
		if job.VerifyBackup && len(itemChecksums) > 0 {
			rpMeta["checksums"] = itemChecksums
		}
		// Dedup contributes no checksums map, so the flag cannot be gated on
		// one or a verified dedup run would report itself unverified (#382).
		if job.VerifyBackup && (len(itemChecksums) > 0 || dedupVerified) {
			rpMeta["verified"] = true
		}
		rpMeta["backup_type"] = btResult.BackupType
		if btResult.ParentRP != nil {
			rpMeta["parent_restore_point_id"] = btResult.ParentRP.ID
		}
		if len(vmCheckpoints) > 0 {
			rpMeta["vm_checkpoints"] = vmCheckpoints
		}
		if len(zfsSnapshots) > 0 {
			rpMeta["zfs_snapshots"] = zfsSnapshots
		}
		if !dest.DedupEnabled {
			if len(itemImageFormats) > 0 {
				rpMeta["item_image_formats"] = itemImageFormats
			}
			if len(itemImageDigests) > 0 {
				rpMeta["item_image_digests"] = itemImageDigests
			}
		}
		// item_manifests carries one hex-encoded dedup manifest ID per item
		// for dedup destinations. The restore path uses this to resolve the
		// per-item manifest within a multi-item restore point. For
		// single-item dedup jobs we additionally set rp.ManifestID (below)
		// so the common case can look up the manifest without parsing JSON.
		if len(itemManifests) > 0 {
			rpMeta["item_manifests"] = itemManifests
		}
		metadata, _ := json.Marshal(rpMeta)

		var parentID int64
		if btResult.ParentRP != nil {
			parentID = btResult.ParentRP.ID
		}
		rp := db.RestorePoint{
			JobRunID:             runID,
			JobID:                jobID,
			StorageDestID:        dest.ID,
			BackupType:           btResult.BackupType,
			StoragePath:          basePath,
			Metadata:             string(metadata),
			SizeBytes:            totalSize,
			ParentRestorePointID: parentID,
		}
		// Persist the row-level ID when there is exactly one deduplicated
		// item. The per-item map still distinguishes any classic items.
		if len(itemManifests) == 1 {
			for _, hexID := range itemManifests {
				if decoded, err := hex.DecodeString(hexID); err == nil && len(decoded) == 32 {
					rp.ManifestID = decoded
				}
			}
		}
		rpID, err := r.db.CreateRestorePoint(rp)
		restorePointRecorded = err == nil
		if err != nil {
			log.Printf("runner: failed to create restore point for run %d: %v", runID, err)
		} else if rp.ManifestID != nil {
			// CreateRestorePoint may not persist ManifestID depending on
			// the repository's INSERT columns; ensure it's stored via the
			// dedicated setter.
			if err := r.db.SetRestorePointManifestID(rpID, rp.ManifestID); err != nil {
				log.Printf("runner: failed to persist manifest_id for rp %d: %v", rpID, err)
			}
		}
		doneAt := time.Now().UTC()
		if _, rdErr := r.db.UpsertJobRunDestination(db.JobRunDestination{
			JobRunID:        runID,
			StorageDestID:   dest.ID,
			StorageDestName: dest.Name,
			Role:            db.JobRunDestRolePrimary,
			Status:          status,
			RestorePointID:  rpID,
			SizeBytes:       totalSize,
			StartedAt:       &jobStart,
			CompletedAt:     &doneAt,
		}); rdErr != nil {
			log.Printf("runner: failed to record primary run destination for run %d: %v", runID, rdErr)
		}

		// Write manifest.json to storage for out-of-band recovery. For dedup
		// destinations we include itemManifests so a re-import on another
		// instance can resolve per-item chunks via the dedup repo.
		// Wrapped with a hard timeout (Fix #112): writeManifest opens its own
		// storage adapter and could hang on a dead remote, which would hold the
		// run-slot mutex indefinitely. The restore point row is already
		// persisted (CreateRestorePoint above), so a bounded/abandoned manifest
		// write only degrades out-of-band recovery, not normal DB-driven restore.
		manifestDest := dest // stable copy for closure
		var manifestImg manifestImageMeta
		if !manifestDest.DedupEnabled {
			manifestImg = manifestImageMeta{
				formats: itemImageFormats,
				digests: itemImageDigests,
			}
		}
		if btResult.BackupType != "full" && btResult.ParentRP != nil && btResult.ParentRP.StoragePath != "" {
			manifestImg.parentStoragePath = btResult.ParentRP.StoragePath
		}
		r.runFinalizationStep("manifest", jobID, runID, finalizeManifestTimeout, func(stepCtx context.Context) {
			r.writeManifest(stepCtx, manifestDest, basePath, job, items, runID, btResult.BackupType, itemsDone, itemsFailed, totalSize, itemChecksums, itemManifests, timestamp, encryptPassphrase, manifestImg)
		})

		// Auto-backup the SQLite database to a centralised storage location.
		// Wrapped with a hard timeout (Fix #112) so a stuck remote write cannot
		// hold the run-slot mutex indefinitely.
		localDest := dest // stable copy for closure
		r.runFinalizationStep("database-backup", jobID, runID, finalizeDBBackupTimeout, func(stepCtx context.Context) {
			r.finalizeDatabaseBackup(stepCtx, localDest, jobID, runID)
		})

		// Persist database to cache drive and USB backup after successful backup.
		// Wrapped with a hard timeout (Fix #112).
		sm := r.snapshotManager.Load()
		if sm != nil {
			r.runFinalizationStep("snapshot-usb", jobID, runID, finalizeSnapshotTimeout, func(stepCtx context.Context) {
				if err := sm.SaveSnapshotAndUSBBackupContext(stepCtx); err != nil {
					log.Printf("runner: snapshot save error: %v", err)
				}
			})
		}
	}

	ltr := ltrPolicyFromJob(job)
	if ltr.IsActive() {
		// Wrapped with a hard timeout (Fix #112).
		localDest := dest
		localLTR := ltr
		r.runFinalizationStep("retention-ltr", jobID, runID, finalizeRetentionTimeout, func(stepCtx context.Context) {
			r.enforceRetentionLTR(stepCtx, localDest, jobID, localLTR)
		})
	} else if job.RetentionCount > 0 || job.RetentionDays > 0 {
		// Wrapped with a hard timeout (Fix #112).
		localDest := dest
		keepCount := job.RetentionCount
		keepDays := job.RetentionDays
		r.runFinalizationStep("retention", jobID, runID, finalizeRetentionTimeout, func(stepCtx context.Context) {
			r.enforceRetention(stepCtx, localDest, jobID, keepCount, keepDays)
		})
	}

	// Post-backup container auto-update (#801): only once the backups are
	// recorded in a Restore Point, and before the post-script. Its outcomes
	// are warnings and never change the run's status.
	if restorePointRecorded && ctx.Err() == nil && !zeroItemsProcessed && hasContainerItems(items) {
		r.waitForHealthChecks(runID)
		if r.autoUpdateContainers(ctx, autoUpdatePhase{runID: runID, jobID: jobID, job: job, plan: containerPlan,
			results: itemResults, restarted: vaultRestarted, resolvedIDs: resolvedIDs}) {
			run.Log = structuredDetails(itemResults)
			if err := r.db.UpdateJobRun(run); err != nil {
				log.Printf("runner: recording auto-update outcomes for run %d: %v", runID, err)
			}
		}
	}

	// Execute post-script if configured. runScript already enforces
	// defaultScriptTimeout internally — no additional wrapper needed.
	if job.PostScript != "" {
		log.Printf("runner: job %d executing post-script: %s", jobID, job.PostScript)
		output, err := runScript(job.PostScript, defaultScriptTimeout, scriptContextEnv(job, runID, run.Status))
		if output != "" {
			log.Printf("runner: post-script output: %s", strings.TrimSpace(output))
		}
		if err != nil {
			log.Printf("runner: job %d post-script failed: %v", jobID, err)
			r.logActivity("warn", "backup",
				fmt.Sprintf("Post-script failed: %s", job.Name),
				terminalDetails(map[string]any{
					"job_id": jobID, "run_id": runID, "script": job.PostScript, "error": err.Error(),
				}))
		}
	}

	// broadcast, EnqueueRun, and logActivity are non-blocking / fast — no
	// timeout wrapper needed.
	r.broadcast(map[string]any{
		"type":         "job_run_completed",
		"job_id":       jobID,
		"run_id":       runID,
		"status":       status,
		"items_done":   itemsDone,
		"items_failed": itemsFailed,
		"size_bytes":   totalSize,
	})

	// Trigger anomaly evaluation for this run. The evaluator inspects the
	// persisted run record asynchronously (on its own worker goroutine) so it
	// sees completed, failed, partial, and cancelled runs alike — the
	// reliability detector in particular needs failure runs to build its
	// signal. EnqueueRun is non-blocking by contract (buffered channel send
	// with drop-oldest semantics), so calling it directly here does not delay
	// the runner.
	if r.evaluator != nil {
		r.evaluator.EnqueueRun(runID)
	}

	log.Printf("runner: job %d run %d finished: %s (done=%d, failed=%d, size=%d)",
		jobID, runID, status, itemsDone, itemsFailed, totalSize)

	// Terminal activity entry: marks the run complete and carries run_log:true
	// so the UI expands this run's run-log stream on (re)load. Without it a
	// reload shows only "Backup started" — the run-log lines (container
	// milestones, per-item lines, and the summary below) are never fetched
	// (#328 r3). The summary is ALSO written to the run log below so it
	// streams live during the run; the two do not double-display (the UI
	// dedupes the activity row once run-log lines exist).
	// One elapsed duration for the activity entry, the run summary, and the
	// notification, so they agree on whether a rate is shown (#455).
	runElapsed := time.Since(jobStart)
	r.logActivity(logLevelForStatus(status), "backup",
		fmt.Sprintf("Backup %s: %s", status, job.Name),
		terminalDetails(map[string]any{
			"job_id": jobID, "job_name": job.Name,
			"run_id": runID, "backup_type": btResult.BackupType,
			"destination": dest.Name,
			"items_done":  itemsDone, "items_failed": itemsFailed,
			"size_bytes": totalSize, "duration_seconds": int(runElapsed.Seconds()),
			"failed_items": failedNames,
		}))

	level, msg, summaryData := runSummaryMessage("Backup", job.Name, status, itemsDone, itemsFailed, run.ItemsTotal, totalSize, runElapsed)
	msg = addDiagTotals(msg, summaryData, runDiag.Snapshot())
	summaryData["job_id"] = jobID
	summaryData["backup_type"] = btResult.BackupType
	summaryData["destination"] = dest.Name
	if len(failedNames) > 0 {
		summaryData["failed_items"] = failedNames
	}
	r.runLog(runID, level, msg, summaryData)

	// Dispatch to Notification Channels. Delivery runs in the background, so
	// only the channel lookup happens here; runFinalizationStep still bounds
	// it. Captures all needed locals in stable copies.
	localJob := job
	notificationStatus := status
	if status == "cancelled" && !userCancelled {
		// A watchdog stop is a backup.failure event while the run itself
		// keeps its cancelled status.
		notificationStatus = "stalled"
	}
	localDone := itemsDone
	localFailed := itemsFailed
	localSize := totalSize
	localDuration := runElapsed
	localFailedNames := failedNames
	localNotes := vmShutdownNotes
	// Dispatch does not block on delivery, so the step context is unused.
	r.runFinalizationStep("notify", jobID, runID, finalizeNotifyTimeout, func(context.Context) {
		r.sendNotification(localJob, notificationStatus, localDone, localFailed, localSize, localDuration, localFailedNames, localNotes...)
	})
}

// listLiveContainers returns the list of containers currently present on the system.
// containerLister is used when set (in tests); otherwise NewContainerHandler().ListItems() is called.
func (r *Runner) listLiveContainers() ([]engine.BackupItem, error) {
	if r.containerLister != nil {
		return r.containerLister()
	}
	ch, err := engine.NewContainerHandler()
	if err != nil {
		return nil, err
	}
	return ch.ListItems()
}

// filterStaleItems skips missing targets, marks/clears missing_since flags,
// auto-prunes absent containers past the grace period (#324), and records a
// failed run when every configured item is missing (#138). Returns ok=false
// when the run was terminated by the all-items-missing guard.
func (r *Runner) filterStaleItems(job db.Job, items []db.JobItem, backupType string, opts runOptions) ([]db.JobItem, bool) {
	jobID := job.ID
	originalItemCount := len(items)
	var staleNames []string
	inv := r.gatherInventory()
	var staleIDs, reappearedIDs []int64
	var staleInfo []map[string]any
	kept := items[:0]
	for _, item := range items {
		settings, err := item.ParsedSettings()
		if err != nil {
			log.Printf("runner: job %d: item %d malformed settings JSON: %v", jobID, item.ID, err)
		}
		status := inv.Status(item.ItemType, item.ItemName, settings)
		if status == engine.StatusMissing {
			if job.AutoIncludeContainers && inv.ContainersAvailable && item.ItemType == "container" {
				if item.MissingSince != nil {
					if missingTime, err := time.Parse(time.RFC3339, *item.MissingSince); err == nil && time.Since(missingTime) >= r.pruneGracePeriod() {
						if err := r.db.DeleteJobItem(item.ID); err != nil {
							log.Printf("runner: job %d: auto-remove deleted container %q (id %d): %v", jobID, item.ItemName, item.ID, err)
						} else {
							log.Printf("runner: job %d: auto-removed container %q absent since %s (exceeded grace period)", jobID, item.ItemName, *item.MissingSince)
							continue
						}
					}
				}
			}
			staleIDs = append(staleIDs, item.ID)
			staleNames = append(staleNames, item.ItemName)
			staleInfo = append(staleInfo, map[string]any{
				"item_id":   item.ID,
				"item_type": item.ItemType,
				"item_name": item.ItemName,
			})
			log.Printf("runner: job %d: stale %s item %q skipped (no longer exists)", jobID, item.ItemType, item.ItemName)
			continue
		}
		if status == engine.StatusPresent && item.MissingSince != nil {
			reappearedIDs = append(reappearedIDs, item.ID)
		}
		kept = append(kept, item)
	}
	items = kept
	if len(staleIDs) > 0 {
		if err := r.db.MarkJobItemsMissing(staleIDs, time.Now().UTC().Format(time.RFC3339)); err != nil {
			log.Printf("runner: job %d: mark stale items: %v", jobID, err)
		}
		if r.notifier != nil {
			r.notifier.Dispatch(notify.ItemsMissingMessage(job.Name, len(staleIDs)), notify.Route{JobID: jobID})
		}
		r.broadcast(map[string]any{
			"type":   "stale_items_detected",
			"job_id": jobID,
			"count":  len(staleIDs),
			"items":  staleInfo,
		})
	}
	if len(reappearedIDs) > 0 {
		if err := r.db.ClearJobItemsMissing(reappearedIDs); err != nil {
			log.Printf("runner: job %d: clear stale flags: %v", jobID, err)
		}
	}

	if len(items) == 0 && len(staleNames) > 0 {
		errMsg := fmt.Sprintf(
			"All %d configured backup target(s) are missing from this server and were skipped: %s. Nothing was backed up.",
			originalItemCount, strings.Join(staleNames, ", "))
		log.Printf("runner: job %d: %s", jobID, errMsg)
		failed := db.JobRun{
			JobID:        job.ID,
			Status:       "failed",
			BackupType:   backupType,
			ItemsTotal:   originalItemCount,
			ItemsFailed:  originalItemCount,
			RetryAttempt: opts.retryAttempt,
			RetryOfRunID: opts.retryOfRunIDPtr(),
		}
		runID, createErr := r.db.CreateJobRun(failed)
		if createErr != nil {
			log.Printf("runner: failed to create all-stale failed run for job %d: %v", jobID, createErr)
			return nil, false
		}
		failed.ID = runID
		failed.Log = errMsg
		r.runLog(runID, runLogLevelError, errMsg, map[string]any{"missing_items": staleNames})
		if updErr := r.db.UpdateJobRun(failed); updErr != nil {
			log.Printf("runner: failed to update all-stale failed run %d: %v", runID, updErr)
		}
		r.logActivity("error", "backup",
			fmt.Sprintf("Backup failed, job=%q", job.Name),
			terminalDetails(map[string]any{
				"job_id": jobID, "run_id": runID, "error": errMsg,
				"missing_items": staleNames,
			}))
		r.broadcast(map[string]any{
			"type":   "job_run_completed",
			"job_id": jobID,
			"run_id": runID,
			"status": "failed",
		})
		if r.evaluator != nil {
			r.evaluator.EnqueueRun(runID)
		}
		r.reportDeadMansSwitch(job, failed, opts, false)
		return nil, false
	}
	return items, true
}

// gatherInventory returns a live system inventory snapshot, using containerLister when injected.
func (r *Runner) gatherInventory() engine.LiveInventory {
	if r.containerLister != nil {
		inv := engine.LiveInventory{
			Containers: map[string]bool{},
			VMs:        map[string]bool{},
			ZFS:        map[string]bool{},
		}
		if items, err := r.containerLister(); err == nil {
			for _, it := range items {
				inv.Containers[it.Name] = true
			}
			inv.ContainersAvailable = true
		}
		return inv
	}
	return engine.GatherInventory()
}

// pruneGracePeriod returns the grace period before an absent container is pruned from an auto-include job.
func (r *Runner) pruneGracePeriod() time.Duration {
	if r.autoPruneGracePeriod > 0 {
		return r.autoPruneGracePeriod
	}
	return defaultAutoPruneGracePeriod
}

// reconcileAutoIncludeContainers discovers newly added Docker containers on the host
// and automatically adds them to the job's item list before backup runs (issue #324).
func (r *Runner) reconcileAutoIncludeContainers(job db.Job, items *[]db.JobItem) {
	liveContainers, err := r.listLiveContainers()
	if err != nil {
		log.Printf("runner: job %d: auto-include failed to list live containers: %v", job.ID, err)
		return
	}

	ignoredList, err := r.db.ListIgnoredItems()
	if err != nil {
		log.Printf("runner: job %d: auto-include failed to list ignored items: %v", job.ID, err)
		return
	}
	ignoredContainers := make(map[string]bool, len(ignoredList))
	for _, ig := range ignoredList {
		if ig.ItemType == "container" {
			ignoredContainers[ig.ItemName] = true
		}
	}

	tracked := make(map[string]bool, len(*items))
	maxSortOrder := -1
	for _, it := range *items {
		if it.ItemType == "container" {
			tracked[it.ItemName] = true
		}
		if it.SortOrder > maxSortOrder {
			maxSortOrder = it.SortOrder
		}
	}

	var addedCount int
	for _, c := range liveContainers {
		if c.Type != "container" {
			continue
		}
		if tracked[c.Name] {
			continue
		}
		if ignoredContainers[c.Name] {
			log.Printf("runner: job %d: skipping ignored container %q from auto-include", job.ID, c.Name)
			continue
		}
		// Skip containers carrying the vault.exclude label.
		if engine.ContainerHasExcludeLabel(c.Settings) {
			log.Printf("runner: job %d: skipping container %q with %s label from auto-include", job.ID, c.Name, engine.VaultExcludeLabel)
			continue
		}

		// Newly auto-added containers default to appdata_only=true so non-appdata mounts
		// (e.g. large media libraries) are safely excluded by default (issues #317, #324).
		settings := make(map[string]any, len(c.Settings)+1)
		maps.Copy(settings, c.Settings)
		settings["appdata_only"] = true
		settingsJSON, err := json.Marshal(settings)
		if err != nil {
			log.Printf("runner: job %d: failed to marshal settings for auto-included container %q: %v", job.ID, c.Name, err)
			continue
		}

		itemID := c.Name
		if id, ok := c.Settings["id"].(string); ok && id != "" {
			itemID = id
		}

		newItem := db.JobItem{
			JobID:     job.ID,
			ItemType:  "container",
			ItemName:  c.Name,
			ItemID:    itemID,
			Settings:  string(settingsJSON),
			SortOrder: maxSortOrder + 1 + addedCount,
		}

		id, err := r.db.AddJobItem(newItem)
		if err != nil {
			log.Printf("runner: job %d: failed to add auto-included container %q: %v", job.ID, c.Name, err)
			continue
		}
		newItem.ID = id
		*items = append(*items, newItem)
		log.Printf("runner: job %d: auto-added new container %q to job", job.ID, c.Name)
		addedCount++
		tracked[c.Name] = true
	}
}

// newHandler instantiates the engine handler for the given backup item type.
// Shared by the classic (stageItemLocally / restoreStagedItem) and chunked
// (backupItemChunked / restoreSinglePointChunked) paths so all five handler
// types stay registered in one place.
func newHandler(itemType string) (engine.Handler, error) {
	switch itemType {
	case "container":
		return engine.NewContainerHandler()
	case "vm":
		return newVMHandler()
	case "folder":
		return engine.NewFolderHandler()
	case "plugin":
		return engine.NewPluginHandler()
	case "zfs":
		return engine.NewZFSHandler()
	default:
		return nil, fmt.Errorf("unknown item type: %s", itemType)
	}
}

// openDedupRepoContext opens or initialises the dedup repo for dest. On first
// backup to a dedup-enabled destination, _vault/repo.json doesn't exist
// yet — Init creates it. Subsequent calls Open the existing one and
// unseal the master key with r.serverKey.
//
// Caller is responsible for storage.CloseAdapter(adapter) when done.
func (r *Runner) openDedupRepoContext(ctx context.Context, adapter storage.Adapter, dest db.StorageDestination) (*dedup.Repo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := adapter.Stat("_vault/repo.json"); err == nil {
		return r.openExistingDedupRepoContext(ctx, adapter, dest)
	}
	if destinationReadOnly(ctx) {
		return nil, errDrillRepositoryMissing
	}
	return dedup.InitRepo(r.db, adapter, dest.ID, r.serverKey)
}

// OpenDedupRepoWithFallback opens an existing dedup repository with serverKey
// and, when that key does not match, through the repository's passphrase
// escrow with each non-empty passphrase in turn (issue #451). It never
// writes: making the new key work permanently is RewrapDedupKeys' job. A
// failure keeps dedup.ErrServerKeyMismatch in its chain, plus the escrow
// error when a passphrase was tried.
func OpenDedupRepoWithFallback(d *db.DB, adapter storage.Adapter, destID int64, serverKey []byte, passphrases ...string) (*dedup.Repo, error) {
	return OpenDedupRepoWithFallbackContext(context.Background(), d, adapter, destID, serverKey, passphrases...)
}

// OpenDedupRepoWithFallbackContext is the context-aware form of
// OpenDedupRepoWithFallback, propagating ctx to automatic index rebuilds.
func OpenDedupRepoWithFallbackContext(ctx context.Context, d *db.DB, adapter storage.Adapter, destID int64, serverKey []byte, passphrases ...string) (*dedup.Repo, error) {
	repo, err := dedup.OpenRepoContext(ctx, d, adapter, destID, serverKey)
	if err == nil || !errors.Is(err, dedup.ErrServerKeyMismatch) {
		return repo, err
	}
	var lastErr error
	seen := map[string]bool{}
	for _, p := range passphrases {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		escrowed, perr := dedup.OpenRepoFromEscrowContext(ctx, d, adapter, destID, p)
		if perr == nil {
			return escrowed, nil
		}
		lastErr = perr
	}
	if lastErr != nil {
		return nil, fmt.Errorf("%w; backup-passphrase escrow: %w", err, lastErr)
	}
	return nil, err
}

// openExistingDedupRepo is OpenDedupRepoWithFallback with this runner's
// server key, trying the supplied passphrases and then the configured one.
func (r *Runner) openExistingDedupRepo(adapter storage.Adapter, dest db.StorageDestination, passphrases ...string) (*dedup.Repo, error) {
	return r.openExistingDedupRepoContext(context.Background(), adapter, dest, passphrases...)
}

func (r *Runner) openExistingDedupRepoContext(ctx context.Context, adapter storage.Adapter, dest db.StorageDestination, passphrases ...string) (*dedup.Repo, error) {
	// A fresh slice: appending to passphrases could write into a caller's
	// backing array.
	return OpenDedupRepoWithFallbackContext(ctx, r.db, adapter, dest.ID, r.serverKey, slices.Concat(passphrases, []string{r.resolvePassphrase()})...)
}

// DedupKeyResult reports what RewrapDedupKeys did for one destination.
type DedupKeyResult struct {
	StorageID int64  `json:"storage_id"`
	Name      string `json:"name"`
	// Status is one of: "ok" (this server's key already opens it),
	// "rewrapped" (unlocked with the backup passphrase and re-sealed with
	// this server's key), "not_initialised" (no dedup backup yet),
	// "locked_needs_passphrase" (no passphrase was given, so nothing was
	// tried), "locked_no_escrow", "locked_wrong_passphrase", or "error".
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// RewrapDedupKeys makes every dedup destination openable with this server's
// vault.key after a recovery onto a server whose key differs (issue #451).
// A destination the key already opens is left alone; otherwise its master
// key is recovered through the passphrase escrow and re-sealed with this
// server's key (dedup.RewrapMaster, which backs up repo.json first). This is
// the only path that rewrites repo.json, and it runs only when the user asks
// for a recovery with their backup passphrase.
func (r *Runner) RewrapDedupKeys(passphrase string) ([]DedupKeyResult, error) {
	return r.RewrapDedupKeysContext(context.Background(), passphrase)
}

// RewrapDedupKeysContext is the context-aware form of RewrapDedupKeys.
func (r *Runner) RewrapDedupKeysContext(ctx context.Context, passphrase string) ([]DedupKeyResult, error) {
	dests, err := r.db.ListStorageDestinations()
	if err != nil {
		return nil, fmt.Errorf("list storage destinations: %w", err)
	}
	var results []DedupKeyResult
	for _, dest := range dests {
		if !dest.DedupEnabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res := DedupKeyResult{StorageID: dest.ID, Name: dest.Name}
		res.Status, err = r.rewrapDedupKey(ctx, dest, passphrase)
		if err != nil {
			res.Error = err.Error()
		}
		results = append(results, res)
	}
	return results, nil
}

func (r *Runner) rewrapDedupKey(ctx context.Context, dest db.StorageDestination, passphrase string) (string, error) {
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return "error", fmt.Errorf("connect: %w", err)
	}
	defer storage.CloseAdapter(adapter)
	if _, err := adapter.Stat("_vault/repo.json"); err != nil {
		if storage.IsNotExist(err) {
			return "not_initialised", nil
		}
		return "error", err
	}
	_, err = dedup.OpenRepoContext(ctx, r.db, adapter, dest.ID, r.serverKey)
	switch {
	case err == nil:
		return "ok", nil
	case !errors.Is(err, dedup.ErrServerKeyMismatch):
		return "error", err
	case passphrase == "":
		return "locked_needs_passphrase", errors.New("enter the backup passphrase to unlock this destination")
	}
	err = dedup.RewrapMaster(adapter, r.serverKey, passphrase, time.Now())
	switch {
	case err == nil:
		log.Printf("runner: dedup: destination %q re-sealed with this server's vault.key", dest.Name)
		return "rewrapped", nil
	case errors.Is(err, dedup.ErrNoPassphraseEscrow):
		return "locked_no_escrow", errors.New(strings.TrimSuffix(dedup.KeyMismatchHint, "."))
	case errors.Is(err, dedup.ErrPassphraseMismatch):
		return "locked_wrong_passphrase", errors.New("the backup passphrase does not open this destination's escrow")
	default:
		return "error", err
	}
}

// ensureDedupEscrow keeps a destination's passphrase escrow in step with the
// configured backup passphrase, so the passphrase alone can recover the
// destination if vault.key is lost (issue #451). It runs on the backup path
// only. The check costs one scrypt derivation, so a passphrase already
// confirmed for a destination is remembered (in memory) and not
// checked again. Failures are logged and never fail the backup.
func (r *Runner) ensureDedupEscrow(repo *dedup.Repo, dest db.StorageDestination) {
	// Not tied to the passphrase or its cache: a failed removal is retried on
	// every dedup backup, with or without a passphrase.
	if err := repo.RemoveRetiredHeaders(r.serverKey); err != nil {
		log.Printf("runner: dedup: destination %q: %v", dest.Name, err)
	}
	pass := r.resolvePassphrase()
	if pass == "" {
		return
	}
	r.escrowMu.Lock()
	confirmed := subtle.ConstantTimeCompare([]byte(r.escrowed[dest.ID]), []byte(pass)) == 1
	r.escrowMu.Unlock()
	if confirmed {
		// Saving the same passphrase again makes a new hash: keep the record
		// in step even when the escrow itself needs no check.
		r.recordEscrowConfirmed(dest)
		return
	}
	// The scrypt check runs without the lock so destinations do not wait on
	// each other. Two items racing on one destination at most both write an
	// escrow, and either one is valid.
	wrote, err := repo.EnsurePassphraseEscrow(pass)
	if err != nil {
		log.Printf("runner: dedup: could not update the backup-passphrase escrow for destination %q: %v", dest.Name, err)
		return
	}
	r.escrowMu.Lock()
	if r.escrowed == nil {
		r.escrowed = map[int64]string{}
	}
	r.escrowed[dest.ID] = pass
	r.escrowMu.Unlock()
	r.recordEscrowConfirmed(dest)
	if wrote {
		log.Printf("runner: dedup: destination %q can now also be unlocked with the backup passphrase", dest.Name)
	}
}

// recordEscrowConfirmed notes which passphrase this destination's escrow opens
// with, so the Dashboard keeps warning about vault.key until the passphrase
// really protects it (#714). It stores a marker of the passphrase hash, never
// the hash, and writes only when the marker changed.
func (r *Runner) recordEscrowConfirmed(dest db.StorageDestination) {
	hash, _ := r.db.GetSetting("encryption_passphrase_hash", "")
	want := db.EscrowConfirmation(hash)
	if want == "" {
		return
	}
	key := db.DedupEscrowConfirmedPrefix + strconv.FormatInt(dest.ID, 10)
	if got, _ := r.db.GetSetting(key, ""); got == want {
		return
	}
	if err := r.db.SetSetting(key, want); err != nil {
		log.Printf("runner: dedup: recording the escrow for destination %q: %v", dest.Name, err)
	}
}

// GetDedupStats opens (read-only) the dedup repo at dest and returns a
// snapshot of its in-memory Stats. Used by the
// GET /api/v1/storage/{id}/dedup-stats handler. Returns an error if dest
// is not dedup-enabled. When the repo has not been initialised yet (no
// backup has run, so _vault/repo.json does not exist) returns a zero-stats
// snapshot with Enabled=true rather than an error — the Storage card calls
// this immediately after Add Storage and a 500 there renders as a broken
// card.
func (r *Runner) GetDedupStats(dest db.StorageDestination) (dedup.Stats, error) {
	return r.GetDedupStatsContext(context.Background(), dest)
}

// GetDedupStatsContext is the context-aware form of GetDedupStats.
func (r *Runner) GetDedupStatsContext(ctx context.Context, dest db.StorageDestination) (dedup.Stats, error) {
	if !dest.DedupEnabled {
		return dedup.Stats{}, fmt.Errorf("destination %q is not dedup-enabled", dest.Name)
	}
	if err := ctx.Err(); err != nil {
		return dedup.Stats{}, err
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return dedup.Stats{}, fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)
	if _, err := adapter.Stat("_vault/repo.json"); err != nil {
		// Repo not yet initialised — return a zero snapshot so the
		// Storage card renders "0 chunks · 0 packs" instead of a 500.
		// The handler adds the "enabled": true key.
		return dedup.Stats{}, nil
	}
	repo, err := r.openExistingDedupRepoContext(ctx, adapter, dest)
	if err != nil {
		return dedup.Stats{}, fmt.Errorf("open dedup repo: %w", err)
	}
	return repo.Stats(), nil
}

// GetDedupManifest opens the dedup repo at dest and returns the manifest
// for the given manifest ID. Used by the RestorePointContents API handler
// so the restore wizard's file picker can list files even for dedup
// restore points (which don't have a tar index sidecar — chunks live in
// /_vault/packs/ instead of per-item tar archives).
func (r *Runner) GetDedupManifest(dest db.StorageDestination, manifestID dedup.ID) (dedup.Manifest, error) {
	get, closeSession, err := r.OpenDedupManifests(dest)
	if err != nil {
		return dedup.Manifest{}, err
	}
	defer closeSession()
	return get(manifestID)
}

// OpenDedupManifests opens the dedup repo at dest once and returns a fetcher
// for manifests on it, plus a closer the caller must invoke.
//
// Callers that resolve several manifests for one destination — browsing a
// container restore point walks the item manifest and then one sub-manifest
// per backed-up volume — should use this rather than calling GetDedupManifest
// repeatedly, which re-opens the adapter and re-reads repo.json (unsealing the
// master key) every time. That is cheap on local storage but costs a round
// trip per manifest on SFTP, SMB, and S3.
func (r *Runner) OpenDedupManifests(dest db.StorageDestination) (func(dedup.ID) (dedup.Manifest, error), func(), error) {
	return r.OpenDedupManifestsContext(context.Background(), dest)
}

// OpenDedupManifestsContext is the context-aware form of OpenDedupManifests.
func (r *Runner) OpenDedupManifestsContext(ctx context.Context, dest db.StorageDestination) (func(dedup.ID) (dedup.Manifest, error), func(), error) {
	if !dest.DedupEnabled {
		return nil, nil, fmt.Errorf("destination %q is not dedup-enabled", dest.Name)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return nil, nil, fmt.Errorf("adapter: %w", err)
	}
	repo, err := r.openExistingDedupRepoContext(ctx, adapter, dest)
	if err != nil {
		storage.CloseAdapter(adapter)
		return nil, nil, fmt.Errorf("open dedup repo: %w", err)
	}
	return repo.GetManifest, func() { storage.CloseAdapter(adapter) }, nil
}

// collectItemSizes extracts the per-item byte sizes from a run's item results,
// for the item_sizes metadata a restore later sums (issue #334).
//
// A zero is kept: an item that legitimately backed up nothing must stay
// distinguishable from one whose size was never reported, or restoring only
// that item falls back to the whole restore point's size. Only a missing,
// non-numeric, or negative size_bytes counts as unknown and is dropped.
func collectItemSizes(itemResults []map[string]any) map[string]int64 {
	sizes := make(map[string]int64, len(itemResults))
	for _, res := range itemResults {
		name, _ := res["name"].(string)
		raw, reported := res["size_bytes"]
		size, numeric := raw.(int64)
		if name == "" || !reported || !numeric || size < 0 {
			continue
		}
		sizes[name] = size
	}
	return sizes
}

// chunkedItemUnchanged reports whether a dedup item's freshly written manifest
// captured anything the parent did not already hold (issue #326).
//
// Re-reading the manifest just written is cheap — it is one chunk, and it is
// still in the repo's cache — and it keeps the decision out of the
// ChunkedHandler interface, which returns only an ID. A read failure is not
// worth failing an otherwise successful backup over, so it is logged and the
// item reports as changed: over-reporting a backup is the safe direction.
//
// With no parent there is nothing to compare against — a full backup, or the
// first run of a chain — which is never unchanged.
func chunkedItemUnchanged(repo *dedup.Repo, manifestID dedup.ID, parent *dedup.Manifest, itemName string) bool {
	if repo == nil || parent == nil {
		return false
	}
	written, err := repo.GetManifest(manifestID)
	if err != nil {
		log.Printf("runner: dedup item %q: re-reading written manifest: %v (reporting as changed)", itemName, err)
		return false
	}
	return engine.ChunkedManifestUnchanged(&written, parent)
}

// markUnchanged records on a per-item run-log entry that the engine captured
// no changed content for the item (engine.MetaUnchanged).
//
// The item's status stays "ok" — the backup succeeded, and the item remains
// restorable from this restore point through its chain. The flag is additive
// so every consumer that reads status keeps its existing meaning, while the
// history and dashboard can tell "backed up again" apart from "nothing had
// changed" (issue #326).
func markUnchanged(resEntry map[string]any, result *engine.BackupResult) {
	if result == nil {
		return
	}
	if unchanged, ok := result.Meta[engine.MetaUnchanged].(bool); ok && unchanged {
		resEntry["unchanged"] = true
	}
}

// markSkippedFiles records on a per-item run-log entry the files the engine
// could not archive intact (engine.MetaSkippedFiles) and returns them.
//
// The item's status stays "ok" — the archive is valid and everything else in it
// restores — but the caller raises the run to "partial" and emits a warning, so
// a bad block on the flash drive is visible to the operator instead of being
// buried in the daemon log (issue #393).
func markSkippedFiles(resEntry map[string]any, result *engine.BackupResult) []string {
	if result == nil {
		return nil
	}
	skipped := skippedFilePaths(result.Meta[engine.MetaSkippedFiles])
	if len(skipped) == 0 {
		return nil
	}
	resEntry["skipped_files"] = skipped
	return skipped
}

// skippedFilePaths reads the MetaSkippedFiles value in both the form the
// engine sets in-process ([]string) and the form it takes after a JSON round
// trip ([]any), so the warning survives whichever path the result travelled.
func skippedFilePaths(v any) []string {
	switch typed := v.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, raw := range typed {
			if p, ok := raw.(string); ok && p != "" {
				out = append(out, p)
			}
		}
		return out
	default:
		return nil
	}
}

// skippedFilesMessage renders a run-log line for the files an item skipped,
// naming the first few so the operator can act without digging through the
// daemon log, and counting the rest so a widely failing disk cannot flood the
// run log.
func skippedFilesMessage(itemName, itemType string, skipped []string) string {
	const named = 5
	shown := skipped
	suffix := ""
	if len(shown) > named {
		shown = shown[:named]
		suffix = fmt.Sprintf(" and %d more", len(skipped)-named)
	}
	return fmt.Sprintf("Skipped %d unreadable file(s) in %s (%s): %s%s",
		len(skipped), itemName, itemType, strings.Join(shown, ", "), suffix)
}

// ResolveItemManifestID is the public counterpart of the private
// resolveManifestID helper. Used by API handlers that need to detect
// whether a (rp, item) pair is a dedup restore point and, if so, fetch its
// manifest ID without duplicating the metadata-parsing logic.
func ResolveItemManifestID(rp db.RestorePoint, itemName string) (dedup.ID, bool) {
	return resolveManifestID(rp, itemName)
}

// RunDedupGC runs a mark-and-sweep GC for the given destination. Intended
// to be invoked from an HTTP handler in a goroutine — broadcasts the
// result over the WebSocket hub as `dedup_gc_complete` and logs progress
// so operators can follow along in the daemon log.
func (r *Runner) RunDedupGC(dest db.StorageDestination, runID string) {
	// GC must never overlap a backup/restore writing to the repo: an
	// in-flight run registers packs immediately but its restore-point row
	// (which makes those packs reachable) only lands at the end, so a
	// concurrent mark-and-sweep would see the new packs as fully dead and
	// delete them — silently corrupting the run's manifest (issue #165).
	// Serialise through the same run-slot mutex backups/restores hold, and
	// join the drain protocol so shutdown waits for an in-progress GC.
	if !r.tryMarkStart() {
		log.Printf("gc: refusing to start for dest %d (%q) — daemon is draining", dest.ID, dest.Name)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       "daemon is shutting down",
		})
		return
	}
	defer r.markFinish()
	r.runAdmittedDedupGC(dest, runID)
}

// StartDedupGC admits garbage collection and runs it in the background.
func (r *Runner) StartDedupGC(dest db.StorageDestination, runID string) error {
	if dest.IsReadOnlyLegacy() {
		return fmt.Errorf("read-only legacy storage destination %q is excluded from garbage collection", dest.Name)
	}
	return r.startAsync(func() { r.runAdmittedDedupGC(dest, runID) })
}

func (r *Runner) runAdmittedDedupGC(dest db.StorageDestination, runID string) {
	if dest.IsReadOnlyLegacy() {
		log.Printf("gc: refusing to run on read-only legacy destination %d (%q)", dest.ID, dest.Name)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       "read-only legacy storage destination is excluded from garbage collection",
		})
		return
	}
	if !dest.DedupEnabled {
		log.Printf("gc: refusing to run on non-dedup destination %d (%q)", dest.ID, dest.Name)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       "destination is not dedup-enabled",
		})
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// An import makes existing packs live only when its row commits, so a sweep
	// during one would delete them. Refuse: holding the run slot while waiting
	// for a long sync would stall every backup.
	releaseDest, claimed := maintlock.TryExclusiveDestination(r.db, dest.ID)
	if !claimed {
		log.Printf("gc: refusing to run on dest %d (%q) while an import, replication sync or Restore Drill reads it", dest.ID, dest.Name)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       errDestinationAdopting.Error(),
		})
		return
	}
	defer releaseDest()

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		log.Printf("gc: adapter for %q: %v", dest.Name, err)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       err.Error(),
		})
		return
	}
	defer storage.CloseAdapter(adapter)

	repo, err := r.openExistingDedupRepo(adapter, dest)
	if err != nil {
		log.Printf("gc: open repo for %q: %v", dest.Name, err)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       err.Error(),
		})
		return
	}

	live, err := r.collectLiveManifestIDs(repo, dest.ID)
	if err != nil {
		log.Printf("gc: live ids for %q: %v", dest.Name, err)
		r.Broadcast(map[string]any{
			"type":        "dedup_gc_complete",
			"gc_run_id":   runID,
			"destination": dest.ID,
			"status":      "failed",
			"error":       err.Error(),
		})
		return
	}

	ratioStr, _ := r.db.GetSetting("dedup_compaction_min_dead_ratio", docsmeta.DefaultFor("dedup_compaction_min_dead_ratio"))
	ratio, perr := strconv.ParseFloat(ratioStr, 64)
	if perr != nil || ratio < 0 || ratio > 1 {
		log.Printf("gc: invalid dedup_compaction_min_dead_ratio %q, falling back to 0.5 (err: %v)", ratioStr, perr)
		ratio = 0.5
	}

	result, gcErr := dedup.RunGC(repo, live, dedup.GCOptions{CompactMinDeadRatio: ratio})
	status := "completed"
	var errMsg string
	if gcErr != nil {
		status = "failed"
		errMsg = gcErr.Error()
		log.Printf("gc: %q: %v", dest.Name, gcErr)
	}
	log.Printf("gc: dest=%q, run=%s, freed_packs=%d, freed_bytes=%d, compacted_packs=%d, reclaimed_bytes=%d, rewritable=%d, errors=%d",
		dest.Name, runID, result.FreedPacks, result.FreedBytes,
		result.CompactedPacks, result.ReclaimedBytes,
		result.RewritableBytes, len(result.Errors))

	msg := map[string]any{
		"type":             "dedup_gc_complete",
		"gc_run_id":        runID,
		"destination":      dest.ID,
		"status":           status,
		"freed_packs":      result.FreedPacks,
		"freed_bytes":      result.FreedBytes,
		"compacted_packs":  result.CompactedPacks,
		"reclaimed_bytes":  result.ReclaimedBytes,
		"rewritable_bytes": result.RewritableBytes,
		"errors":           result.Errors,
	}
	if errMsg != "" {
		msg["error"] = errMsg
	}
	r.Broadcast(msg)
}

// collectLiveManifestIDs is CollectLiveManifestIDs for this runner's database.
func (r *Runner) collectLiveManifestIDs(repo *dedup.Repo, destID int64) ([]dedup.ID, error) {
	return CollectLiveManifestIDs(repo, r.db, destID)
}

// CollectLiveManifestIDs returns every dedup manifest ID that GC must treat as
// reachable for the given destination. It reads each restore point's top-level
// manifest IDs — both restore_points.manifest_id (the single-item shortcut) and
// the per-item hex IDs under restore_points.metadata.item_manifests (multi-item
// jobs) — and then expands that set through engine.WalkManifestClosure so that
// container-volume *sub-manifests* are included too.
//
// The expansion is essential: a container manifest references file data only
// via __vol__ sub-manifests. GC's mark phase only marks the direct chunks of
// each manifest in this list, so without the sub-manifest IDs here, every
// data-only pack of a multi-pack container/plugin backup would be swept (silent
// data loss).
//
// The result must be complete, because anything missing from it is deleted. Any
// metadata or manifest that cannot be read is therefore an error that stops GC
// for the destination: unreclaimed space can be recovered later, swept packs
// cannot.
func CollectLiveManifestIDs(repo *dedup.Repo, d *db.DB, destID int64) ([]dedup.ID, error) {
	rows, err := d.Query(`
        SELECT rp.id, rp.manifest_id, rp.metadata
          FROM restore_points rp
          LEFT JOIN jobs j ON j.id = rp.job_id
         WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) = ?`, destID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tops := make([]dedup.ID, 0, 16)
	seenTop := make(map[dedup.ID]struct{})
	addTop := func(id dedup.ID) {
		if _, ok := seenTop[id]; ok {
			return
		}
		seenTop[id] = struct{}{}
		tops = append(tops, id)
	}
	for rows.Next() {
		var (
			rpID     int64
			mID      []byte
			metadata sql.NullString
		)
		if err := rows.Scan(&rpID, &mID, &metadata); err != nil {
			return nil, err
		}
		switch len(mID) {
		case 0:
		case len(dedup.ID{}):
			addTop(dedup.ID(mID))
		default:
			return nil, fmt.Errorf("restore point %d: manifest_id has %d bytes", rpID, len(mID))
		}
		ids, err := itemManifestIDs(metadata.String)
		if err != nil {
			return nil, fmt.Errorf("restore point %d: %w", rpID, err)
		}
		for _, id := range ids {
			addTop(id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Expand top-level manifests through their container-volume sub-manifests
	// so GC marks the nested data chunks too.
	seen := make(map[dedup.ID]struct{})
	out := make([]dedup.ID, 0, len(tops))
	for _, top := range tops {
		manifests, _, werr := engine.WalkManifestClosure(repo, []dedup.ID{top})
		if werr != nil {
			return nil, fmt.Errorf("manifest %x is unreadable, so its data cannot be protected: %w", top[:8], werr)
		}
		for _, id := range manifests {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// itemManifestIDs parses a restore point's metadata for its item_manifests.
// Empty metadata has none; malformed metadata, or a malformed ID, may be hiding
// live manifests and is an error.
func itemManifestIDs(metadata string) ([]dedup.ID, error) {
	if metadata == "" {
		return nil, nil
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return nil, fmt.Errorf("unreadable metadata: %w", err)
	}
	if meta == nil { // "null": no writer emits it, so it may hide item_manifests
		return nil, errors.New("metadata is null")
	}
	raw, present := meta["item_manifests"]
	if !present {
		return nil, nil
	}
	im, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("item_manifests is not an object")
	}
	ids := make([]dedup.ID, 0, len(im))
	for item, v := range im {
		hexStr, isString := v.(string)
		if isString && hexStr == "" {
			continue
		}
		decoded, err := hex.DecodeString(hexStr)
		if !isString || err != nil || len(decoded) != len(dedup.ID{}) {
			return nil, fmt.Errorf("invalid manifest ID for item %q", item)
		}
		ids = append(ids, dedup.ID(decoded))
	}
	return ids, nil
}

// backupItem executes a single item backup using the appropriate engine handler,
// writing output to a local temp dir and then to the storage adapter.
// If verify is true, it reads each file back and validates SHA-256 checksums.
// If passphrase is non-empty, each file is encrypted with age before uploading.
//
// When dest.DedupEnabled is true and the resolved handler implements
// engine.ChunkedHandler, the call is routed to backupItemChunked instead of
// the classic tar pipeline. Handlers that don't support chunking (vm, zfs)
// transparently fall through to the classic path even on dedup destinations.
func (r *Runner) backupItem(ctx context.Context, runID int64, item engine.BackupItem, dest db.StorageDestination, storagePath string, verify bool, passphrase string, compression string, concurrency int, parentRP *db.RestorePoint) (*engine.BackupResult, map[string]string, error) {
	if dest.DedupEnabled {
		handler, err := newHandler(item.Type)
		if item.Type == "container" {
			handler, err = r.newContainerBackupHandler()
		}
		if err != nil {
			return nil, nil, err
		}
		if chunked, ok := handler.(engine.ChunkedHandler); ok {
			return r.backupItemChunked(ctx, runID, item, dest, parentRP, chunked, verify)
		}
		// Fall through to classic tar for non-chunked handlers (VM, ZFS).
	}

	// The engine stages the item (stop, archive, snapshot). Until it reports
	// its own counters the phase is shown without a percentage (#456).
	engine.ReportDetail(ctx, item.Name, engine.ProgressDetail{Phase: engine.PhaseProcessing})
	stage := r.beginPhase(runID, item.Name, "stage")
	tmpDir, result, cleanup, err := r.stageItemLocally(ctx, runID, item, dest)
	stage.end(err, nil)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	if item.Type == "container" {
		if fmtErr := r.checkCapturedContainerFormatAgainstParent(item.Name, "", dest.DedupEnabled, parentRP, result); fmtErr != nil {
			return nil, nil, fmtErr
		}
	}

	checksums, err := r.uploadStagedFilesN(ctx, runID, tmpDir, dest, storagePath, verify, passphrase, compression, item.Type, item.Name, concurrency)
	if err != nil {
		return nil, nil, err
	}
	engine.ReportDetail(ctx, item.Name, engine.ProgressDetail{Phase: engine.PhaseFinalizing})
	return result, checksums, nil
}

// backupItemChunked runs a single item backup via the dedup path. It opens
// (or initialises on first use) the dedup repo at dest, invokes the
// handler's BackupChunked, flushes any pending pack, and returns a
// BackupResult whose Meta carries the manifest ID for the runner to
// persist on the resulting restore_points row.
//
// When verify is set the chunks across the item's entire manifest closure
// are read back and re-hashed before the item is reported successful, which
// is the dedup equivalent of the classic path's post-upload checksum pass (issue #382).
func (r *Runner) backupItemChunked(ctx context.Context, runID int64, item engine.BackupItem, dest db.StorageDestination, parentRP *db.RestorePoint, handler engine.ChunkedHandler, verify bool) (*engine.BackupResult, map[string]string, error) {
	adapter, err := newRunAdapter(ctx, dest)
	if err != nil {
		return nil, nil, fmt.Errorf("adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	// Pack uploads happen inside the handler's chunk walk; heartbeat the
	// stall watchdog on every byte written so a slow remote can't trigger a
	// false stall-cancel between per-file progress callbacks (issue #110).
	heartbeat := &heartbeatAdapter{Adapter: adapter, beat: func(int64) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
	}}

	repo, err := r.openDedupRepoContext(ctx, heartbeat, dest)
	if err != nil {
		return nil, nil, fmt.Errorf("open dedup repo: %w", err)
	}
	if repo.UnlockedByPassphrase() {
		// The backup can proceed — the master key is the same — but this
		// server's vault.key does not match the destination, so say so
		// rather than letting it run mis-keyed unnoticed. Nothing is
		// re-sealed here: another server may still use the original key.
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf(
			"Destination %q was opened with the backup passphrase because this server's vault.key does not match it. %s",
			dest.Name, dedup.KeyMismatchHint), map[string]any{"destination": dest.Name})
	} else {
		r.ensureDedupEscrow(repo, dest)
	}

	// For differential/incremental backups, load the parent item's manifest
	// so the handler can carry forward unchanged entries and keep the new
	// manifest complete for single-point restore (issue #320). A missing or
	// unreadable parent manifest degrades to a nil parent, in which case the
	// handler ignores changed_since and chunks the item FULLY, so a corrupted
	// parent costs extra work but never drops files or fails the backup.
	var parent *dedup.Manifest
	if parentRP != nil {
		if pid, ok := resolveManifestID(*parentRP, item.Name); ok {
			if pm, gErr := repo.GetManifest(pid); gErr == nil {
				parent = &pm
			} else {
				log.Printf("runner: dedup item %q: loading parent manifest: %v (continuing without carry-forward)", item.Name, gErr)
			}
		}
	}

	admit := newBroadcastThrottle()
	progress := func(name string, pct int, msg string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()

		r.updateCurrentItemProgress(item.Type, pct, msg)
		// Mirror engine milestones into the run log on the chunked/dedup
		// path (the classic path mirrors them in stageItemLocally) for the
		// narrated item types (folder + container). pct < 0 per-file
		// heartbeats ("chunked <rel>") are dropped inside
		// mirrorEngineMilestone — they would flood the log.
		r.mirrorEngineMilestone(runID, item.Type, name, pct, msg)
		if !admit(pct) {
			return
		}
		r.broadcastProgress(map[string]any{
			"type":      "backup_progress",
			"item":      name,
			"item_type": item.Type,
			"percent":   pct,
			"message":   msg,
		})
	}

	engine.ReportDetail(ctx, item.Name, engine.ProgressDetail{Phase: engine.PhaseProcessing})
	store := r.beginPhase(runID, item.Name, "dedup store")
	// BackupChunked returns only an ID, so a container's Database Dump outcome
	// travels back through the context (#790).
	dumpCtx, attachDumpReport := captureDatabaseDumpReport(ctx)
	dumpCtx, attachSnapshotReport := captureSnapshotResumeReport(dumpCtx)
	dumpCtx, cleanupDumpStaging := r.withChunkedDumpStaging(dumpCtx, item, dest)
	defer cleanupDumpStaging()
	manifestID, err := handler.BackupChunked(dumpCtx, item, repo, parent, progress)
	if err == nil {
		if flushErr := repo.Flush(); flushErr != nil {
			err = fmt.Errorf("repo flush: %w", flushErr)
		}
	} else {
		err = fmt.Errorf("backup chunked: %w", err)
	}
	session := repo.SessionStats()
	store.end(err, map[string]any{
		"logical_bytes":    session.LogicalBytes,
		"bytes_uploaded":   session.UploadedBytes,
		"duplicate_chunks": session.DuplicateChunks,
	})
	if err != nil {
		return nil, nil, err
	}

	verified := false
	if verify {
		verifyPhase := r.beginPhase(runID, item.Name, "verify")
		readBefore := repo.SessionStats().ReadBytes
		err := r.verifyChunkedItem(ctx, runID, item, repo, manifestID, progress)
		verifyPhase.end(err, map[string]any{"bytes_read": repo.SessionStats().ReadBytes - readBefore})
		if err != nil {
			return nil, nil, err
		}
		verified = true
	}

	stats := repo.Stats()
	itemLogical := repo.SessionLogicalBytes()
	log.Printf("runner: dedup, item=%q, manifest=%x, chunks_total=%d, packs_total=%d, session_logical=%dB, physical=%dB",
		item.Name, manifestID[:8], stats.TotalChunks, stats.TotalPacks, itemLogical, stats.PhysicalBytes)

	// Dedup session stats belong in the run log too — the classic path's
	// upload/verify lines are the dedup path's closest analogue, and these
	// numbers are exactly what an operator wants to audit after a run
	// (issue #328 QA).
	dedupRatio := 0.0
	if stats.PhysicalBytes > 0 {
		dedupRatio = float64(itemLogical) / float64(stats.PhysicalBytes)
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Dedup %s: chunks=%d, packs=%d, logical=%s, physical=%s, ratio=%.2f",
			item.Name, stats.TotalChunks, stats.TotalPacks,
			format.Bytes(float64(itemLogical)), format.Bytes(float64(stats.PhysicalBytes)), dedupRatio),
		map[string]any{
			"item_name":      item.Name,
			"chunks":         stats.TotalChunks,
			"packs":          stats.TotalPacks,
			"logical_bytes":  itemLogical,
			"physical_bytes": stats.PhysicalBytes,
			"dedup_ratio":    dedupRatio,
		})

	unchanged := chunkedItemUnchanged(repo, manifestID, parent, item.Name)

	midCopy := append([]byte(nil), manifestID[:]...)
	// The existing per-item byte accounting in RunJob sums result.Files[].Size
	// to populate restore_points.size_bytes. For dedup runs we don't write
	// distinct files, so report a single synthetic entry whose size is the
	// session's plaintext-bytes total (every Put through this Repo instance,
	// dedupe-hit or not). That keeps the Storage card's dedup_ratio
	// directionally correct across snapshots: each restore_point row
	// contributes its full logical size to the numerator while the chunk
	// store stays a single shared denominator.
	result := &engine.BackupResult{
		ItemName: item.Name,
		Success:  true,
		Files: []engine.BackupFile{{
			Name: "__manifest:" + item.Name,
			Size: itemLogical,
		}},
		Meta: map[string]any{
			"manifest_id":    midCopy,
			"dedup_logical":  itemLogical,
			"dedup_physical": stats.PhysicalBytes,
			"dedup_chunks":   stats.TotalChunks,
			"dedup_packs":    stats.TotalPacks,
		},
	}
	if unchanged {
		result.Meta[engine.MetaUnchanged] = true
	}
	if verified {
		result.Meta[metaDedupVerified] = true
	}
	attachDumpReport(result)
	attachSnapshotReport(result)
	return result, nil, nil
}

// metaDedupVerified marks a dedup BackupResult whose chunks were read back
// and re-hashed immediately after the backup. The classic path proves the
// same thing with per-file SHA-256 checksums; dedup has no per-file digests
// to report, so it reports the fact instead of inventing checksum data.
const metaDedupVerified = "dedup_verified"

// verifyChunkedItem confirms the newly created manifest closure is readable
// from storage and pack-sequentially verifies every manifest chunk plus every
// chunk newly flushed to storage during this Repo session (O(delta)), leaving
// historical carried-forward pack checks to scheduled/manual Restore Point
// verification. Live byte and chunk progress is emitted under PhaseVerifying.
func (r *Runner) verifyChunkedItem(ctx context.Context, runID int64, item engine.BackupItem, repo *dedup.Repo, manifestID dedup.ID, progress func(name string, pct int, msg string)) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify %s: %w", item.Name, err)
	}

	engine.ReportDetail(ctx, item.Name, engine.ProgressDetail{Phase: engine.PhaseVerifying})

	manifestChunks, _, err := engine.WalkManifestClosure(repo, []dedup.ID{manifestID})
	if err != nil {
		return fmt.Errorf("verify %s: walking manifest: %w", item.Name, err)
	}

	sessionChunks := repo.SessionWrittenChunks()
	targetChunks := make([]dedup.ID, 0, len(manifestChunks)+len(sessionChunks))
	targetChunks = append(targetChunks, manifestChunks...)
	targetChunks = append(targetChunks, sessionChunks...)

	var (
		bytesDone     int64
		bytesTotal    int64
		filesDone     int64
		filesTotal    int64
		lastBroadcast time.Time
		failedChunkID dedup.ID
		hasFailedID   bool
	)

	reportVerify := func() {
		engine.ReportDetail(ctx, item.Name, engine.ProgressDetail{
			Phase:      engine.PhaseVerifying,
			BytesDone:  bytesDone,
			BytesTotal: bytesTotal,
			FilesDone:  filesDone,
			FilesTotal: filesTotal,
		})
	}

	summary, err := repo.VerifyChunks(ctx, targetChunks, dedup.VerifyOptions{
		FailFast: true,
		OnPlan: func(totalChunks int64, totalStoredBytes int64) {
			filesTotal = totalChunks
			bytesTotal = totalStoredBytes
			reportVerify()
		},
		OnChunkVerified: func(_ dedup.ID, _ int64, storedBytes int64) {
			filesDone++
			bytesDone += storedBytes
			reportVerify()

			// Heartbeat the stall watchdog so a large read-back on slow storage
			// does not trigger a false stall-cancel (issue #110, #382).
			r.lastProgressMu.Lock()
			r.lastProgress = time.Now()
			r.lastProgressMu.Unlock()

			if progress != nil && time.Since(lastBroadcast) >= time.Second {
				lastBroadcast = time.Now()
				progress(item.Name, -1, fmt.Sprintf("Verifying %s (%d/%d chunks)", item.Name, filesDone, filesTotal))
			}
		},
		OnFailure: func(id dedup.ID, _ error) {
			if !hasFailedID {
				failedChunkID = id
				hasFailedID = true
			}
		},
	})
	if err != nil {
		if hasFailedID {
			return fmt.Errorf("verify %s: chunk %x: %w", item.Name, failedChunkID[:8], err)
		}
		return fmt.Errorf("verify %s: %w", item.Name, err)
	}

	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Verified %s: %d chunks across %d pack(s) re-read and re-hashed (%s)",
			item.Name, summary.ChunksChecked, summary.PacksRead, format.Bytes(float64(summary.PlaintextBytes))),
		map[string]any{
			"item_name":  item.Name,
			"chunks":     summary.ChunksChecked,
			"packs":      summary.PacksRead,
			"bytes_read": summary.PlaintextBytes,
		})
	return nil
}

// stageItemLocally creates a temp directory and runs the appropriate engine
// handler to stage the item's archive(s) on local disk. It returns the staging
// dir, the backup result, and a cleanup func the caller must invoke when the
// staged files are no longer needed (callers may defer it immediately for the
// non-deferred path, or hold it across the upload phase for deferred mode).
func (r *Runner) stageItemLocally(ctx context.Context, runID int64, item engine.BackupItem, dest db.StorageDestination) (string, *engine.BackupResult, func(), error) {
	stageOverride, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	tmpDir, cleanup, err := tempdir.CreateBackupDir(tempdir.StorageConfig{
		Type:        dest.Type,
		Config:      dest.Config,
		StageBeside: dest.StageBesideDestination,
	}, stageOverride)
	if err != nil {
		return "", nil, func() {}, fmt.Errorf("creating temp dir: %w", err)
	}

	var handler engine.Handler
	switch item.Type {
	case "container":
		handler, err = r.newContainerBackupHandler()
	case "vm":
		handler, err = newVMHandler()
	case "folder":
		handler, err = engine.NewFolderHandler()
	case "plugin":
		handler, err = engine.NewPluginHandler()
	case "zfs":
		handler, err = engine.NewZFSHandler()
	default:
		cleanup()
		return "", nil, func() {}, fmt.Errorf("unknown item type: %s", item.Type)
	}
	if err != nil {
		cleanup()
		return "", nil, func() {}, fmt.Errorf("creating %s handler: %w", item.Type, err)
	}

	admit := newBroadcastThrottle()
	progress := func(name string, pct int, msg string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()

		r.updateCurrentItemProgress(item.Type, pct, msg)
		// Mirror engine milestones into the run log on the classic tar path
		// for the narrated item types (folder + container). Classic backups
		// emit only pct >= 0 milestones; the chunked path's -1 per-file
		// heartbeats are dropped inside mirrorEngineMilestone.
		r.mirrorEngineMilestone(runID, item.Type, name, pct, msg)
		if !admit(pct) {
			return
		}
		r.broadcastProgress(map[string]any{
			"type":      "backup_progress",
			"item":      name,
			"item_type": item.Type,
			"percent":   pct,
			"message":   msg,
		})
	}

	result, err := handler.Backup(ctx, item, tmpDir, progress)
	if err != nil {
		log.Printf("runner: backup %s %q failed: %v", item.Type, item.Name, err)
		cleanup()
		return "", nil, func() {}, fmt.Errorf("backup %s: %w", item.Name, err)
	}
	return tmpDir, result, cleanup, nil
}

// warnUploadBudget logs a run warning when an S3 upload's multipart
// buffers (part size × part concurrency × upload workers) can exceed the
// daemon's memory limit, which would make the garbage collector thrash
// (issue #500). It only warns; upload concurrency is unchanged.
func (r *Runner) warnUploadBudget(runID int64, dest db.StorageDestination, concurrency int) {
	if dest.Type != "s3" {
		return
	}
	limit := memlimit.Current().LimitBytes
	if limit <= 0 {
		return
	}
	est, err := storage.S3UploadBufferBytes(dest.Config, concurrency)
	if err != nil || est <= limit {
		return
	}
	r.runLog(runID, runLogLevelWarn,
		fmt.Sprintf("S3 upload buffers for %s may need %s, above the %s memory limit; expect heavy garbage collection. Raise memory_limit_mb, lower the part size, or reduce parallel uploads.",
			dest.Name, format.Bytes(float64(est)), format.Bytes(float64(limit))),
		map[string]any{"estimate_bytes": est, "limit_bytes": limit, "upload_workers": concurrency})
}

// uploadStagedFilesN streams every regular file in tmpDir through the
// encryption pipeline to the storage adapter, computes SHA-256 checksums during
// upload, and (optionally) verifies by re-reading. Files are uploaded through a
// bounded worker pool of size concurrency (clamped to >=1).
//
// Transient remote-storage failures are retried inside the storage layer via
// adapter.WriteFrom: the per-file reopen closure re-opens the staged file and
// re-applies encryption each attempt, so the retry layer can replay the upload
// from a fresh stream. The runner no longer runs its own per-file backoff loop.
//
// Compression for archive-producing item types (container, folder, plugin)
// is applied by the engine when it produces the archive, so the runner does
// not wrap those uploads — historically the engine always emitted .tar.gz and
// the runner added a second transport-layer compression on top, which yielded
// double-compressed files and ignored the user's "None" selection entirely.
// VM and ZFS backups are the exception: their engines stage raw artifacts
// (disk images, domain.xml, vm_meta.json, NVRAM, zfs send streams) with no
// codec of their own, so the job's compression is applied here as a transport
// wrap. The restore path peels it off content-based via
// decompressStoredReader, the same mechanism used for legacy double-wrapped
// backups.
func (r *Runner) uploadStagedFilesN(ctx context.Context, runID int64, tmpDir string, dest db.StorageDestination, storagePath string, verify bool, passphrase string, compression string, itemType string, itemName string, concurrency int) (map[string]string, error) {
	transportCompression := "none"
	if itemType == "vm" || itemType == "zfs" {
		transportCompression = compression
	}

	progress := func(pct int, msg string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()

		r.updateCurrentItemProgress(itemType, pct, msg)
		r.broadcastProgress(map[string]any{
			"type":      "backup_progress",
			"item":      itemName,
			"item_type": itemType,
			"percent":   pct,
			"message":   msg,
		})
	}

	verbose, vErr := r.db.GetSettingBool("storage_verbose_logging", docsmeta.DefaultBool("storage_verbose_logging"))
	if vErr != nil {
		log.Printf("runner: reading storage_verbose_logging setting: %v", vErr)
	}
	adapter, err := storage.NewAdapterWithOptions(dest.Type, dest.Config, storage.Options{
		VerboseLogging: verbose,
		DestLabel:      dest.Name,
		Diag:           storage.DiagStatsFrom(ctx),
	})
	if err != nil {
		return nil, fmt.Errorf("creating storage adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)
	// If the job context is cancelled, close the adapter so any storage
	// operation blocked acquiring a pooled connection unblocks promptly.
	stopOnCancel := context.AfterFunc(ctx, func() { storage.CloseAdapter(adapter) })
	defer stopOnCancel()

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("reading backup dir: %w", err)
	}

	if concurrency < 1 {
		concurrency = 1
	}
	r.warnUploadBudget(runID, dest, concurrency)
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Uploading %s (%s): %d file(s)", itemName, itemType, len(entries)),
		map[string]any{"item_name": itemName, "item_type": itemType, "files": len(entries)})
	uploadPhase := r.beginPhase(runID, itemName, "upload")
	// storedBytes is what landed on the destination; sentBytes also counts
	// attempts the storage layer retried, so the difference is retry cost.
	var storedBytes, sentBytes atomic.Int64

	// Item-level transfer progress (#456): bytes across every staged file
	// against their combined size, so "Uploading 84.2 GB / 225 GB" replaces a
	// per-file percentage that restarted at 0 for each file.
	var itemTotal, filesTotal int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if fi, err := e.Info(); err == nil {
			itemTotal += fi.Size()
		}
		filesTotal++
	}
	var transferred, filesDone atomic.Int64
	reportTransfer := func() {
		engine.ReportDetail(ctx, itemName, engine.ProgressDetail{
			Phase: engine.PhaseTransferring, BytesDone: transferred.Load(), BytesTotal: itemTotal,
			FilesDone: filesDone.Load(), FilesTotal: filesTotal,
		})
	}
	onBytes := func(n int64) {
		transferred.Add(n)
		reportTransfer()
	}
	reportTransfer()
	uploadTotals := func() map[string]any {
		return map[string]any{"stored_bytes": storedBytes.Load(), "bytes_uploaded": sentBytes.Load()}
	}
	var (
		mu        sync.Mutex
		checksums = make(map[string]string)
		sem       = make(chan struct{}, concurrency)
		wg        sync.WaitGroup
		firstErr  error
		errOnce   sync.Once
	)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(entryName string) {
			defer wg.Done()
			defer func() { <-sem }()
			// A panic in one upload worker must fail the run, not kill the
			// daemon (issue #239 — large-VM uploads crashing the process).
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("runner: PANIC in upload worker for %s: %v", entryName, rec)
					errOnce.Do(func() { firstErr = fmt.Errorf("upload worker for %s panicked: %v", entryName, rec) })
				}
			}()
			// Per-file run-log narration (issue #328 QA): stat the staged
			// file for a size figure and time the upload. Both are cheap;
			// runLog no-ops when runID is 0.
			var fileSize int64
			if fi, err := os.Stat(filepath.Join(tmpDir, entryName)); err == nil {
				fileSize = fi.Size()
			}
			upStart := time.Now()
			storageName, checksum, sent, upErr := r.uploadOneStaged(ctx, adapter, tmpDir, entryName, storagePath, passphrase, transportCompression, itemType, itemName, progress, onBytes)
			sentBytes.Add(sent.total)
			if upErr == nil {
				storedBytes.Add(sent.stored)
				filesDone.Add(1)
				reportTransfer()
				dur := time.Since(upStart)
				r.runLog(runID, runLogLevelInfo,
					fmt.Sprintf("Uploaded %s, file=%s, size=%s, duration=%s",
						itemName, storageName, format.Bytes(float64(fileSize)), format.Duration(dur)),
					map[string]any{
						"item_name":        itemName,
						"file":             storageName,
						"size_bytes":       fileSize,
						"stored_bytes":     sent.stored,
						"bytes_uploaded":   sent.total,
						"duration_seconds": int(dur.Seconds()),
						"duration_ms":      dur.Milliseconds(),
					})
			}
			if storageName != "" {
				mu.Lock()
				checksums[storageName] = checksum // checksum is "" on error; key still enables cleanup
				mu.Unlock()
			}
			if upErr != nil {
				errOnce.Do(func() { firstErr = upErr })
				return
			}
		}(entry.Name())
	}
	wg.Wait()
	if firstErr != nil {
		uploadPhase.end(firstErr, uploadTotals())
		r.cleanupPartialUploads(adapter, storagePath, checksums)
		return nil, firstErr
	}
	if ctx.Err() != nil {
		uploadPhase.end(ctx.Err(), uploadTotals())
		r.cleanupPartialUploads(adapter, storagePath, checksums)
		return nil, fmt.Errorf("upload cancelled: %w", ctx.Err())
	}

	uploadPhase.end(nil, uploadTotals())

	// Verify: read files back from storage and re-compute SHA-256.
	if verify {
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Verifying %s (%s): %d file(s)", itemName, itemType, len(checksums)),
			map[string]any{"item_name": itemName, "item_type": itemType, "files": len(checksums)})
		verifyStart := time.Now()
		verifyPhase := r.beginPhase(runID, itemName, "verify")
		var verifiedBytes, verifiedFiles int64
		verifyTotal := storedBytes.Load()
		reportVerify := func() {
			engine.ReportDetail(ctx, itemName, engine.ProgressDetail{
				Phase: engine.PhaseVerifying, BytesDone: verifiedBytes, BytesTotal: verifyTotal,
				FilesDone: verifiedFiles, FilesTotal: int64(len(checksums)),
			})
		}
		reportVerify()
		failVerify := func(err error) error {
			verifyPhase.end(err, map[string]any{"bytes_read": verifiedBytes})
			r.cleanupPartialUploads(adapter, storagePath, checksums)
			return err
		}
		for fileName, expectedHash := range checksums {
			destPath := filepath.Join(storagePath, fileName)
			reader, err := adapter.Read(destPath)
			if err != nil {
				return nil, failVerify(fmt.Errorf("verification read %s: %w", fileName, err))
			}
			verifyHasher := sha256.New()
			// Heartbeat the stall watchdog while reading the file back — a
			// large verify read is just as long-running as the upload and
			// would otherwise re-freeze the progress timer (issue #110).
			var verifyBroadcast time.Time
			verifyReader := &countingReader{
				reader: reader,
				onRead: func(n int64) {
					verifiedBytes += n
					reportVerify()
					r.lastProgressMu.Lock()
					r.lastProgress = time.Now()
					r.lastProgressMu.Unlock()
					if time.Since(verifyBroadcast) >= time.Second {
						verifyBroadcast = time.Now()
						progress(0, fmt.Sprintf("Verifying %s", fileName))
					}
				},
			}
			var (
				isImageRef   = itemType == "container" && localRestoreName(fileName) == engine.ContainerImageRefFile
				imageRefCap  *boundedCaptureWriter
				verifyWriter io.Writer = verifyHasher
			)
			if isImageRef {
				imageRefCap = &boundedCaptureWriter{limit: maxEncryptedImageRefBytes}
				verifyWriter = io.MultiWriter(verifyHasher, imageRefCap)
			}
			if _, err := io.Copy(verifyWriter, verifyReader); err != nil {
				_ = reader.Close()
				return nil, failVerify(fmt.Errorf("verification hash %s: %w", fileName, err))
			}
			_ = reader.Close()
			actualHash := hex.EncodeToString(verifyHasher.Sum(nil))
			if actualHash != expectedHash {
				return nil, failVerify(fmt.Errorf("verification failed for %s: expected %s, got %s", fileName, expectedHash, actualHash))
			}
			if isImageRef {
				if imageRefCap.overflow {
					return nil, failVerify(fmt.Errorf("verification failed for %s: exceeds %d-byte limit", fileName, maxEncryptedImageRefBytes))
				}
				if err := VerifyUploadedImageRefBytes(fileName, imageRefCap.buf.Bytes(), passphrase); err != nil {
					return nil, failVerify(fmt.Errorf("verification failed for %s: %w", fileName, err))
				}
			}
			verifiedFiles++
			reportVerify()
		}
		verifyElapsed := time.Since(verifyStart)
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Verified %s (%s): %d file(s) checksum OK, read=%s in %s",
				itemName, itemType, len(checksums), format.Bytes(float64(verifiedBytes)), format.Duration(verifyElapsed)),
			map[string]any{
				"item_name":   itemName,
				"item_type":   itemType,
				"files":       len(checksums),
				"outcome":     "ok",
				"bytes_read":  verifiedBytes,
				"duration_ms": verifyElapsed.Milliseconds(),
			})
		verifyPhase.end(nil, map[string]any{"bytes_read": verifiedBytes})
	}

	return checksums, nil
}

// boundedCaptureWriter captures up to limit bytes into buf while discarding any
// overflow bytes so an io.MultiWriter paired with a hash.Hash still computes
// the full digest without unbounded memory allocation (#877).
type boundedCaptureWriter struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (w *boundedCaptureWriter) Write(p []byte) (int, error) {
	if rem := w.limit - w.buf.Len(); rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
			w.overflow = true
		} else {
			w.buf.Write(p)
		}
	} else if len(p) > 0 {
		w.overflow = true
	}
	return len(p), nil
}

// uploadBytes is what one staged-file upload moved: stored is the size of
// the attempt that succeeded, total also counts attempts the storage layer
// retried.
type uploadBytes struct {
	stored int64
	total  int64
}

// uploadOneStaged uploads one staged file via the adapter's retry-aware
// WriteFrom. The reopen closure yields a fresh (re-encrypted) stream each
// attempt; the sha256 hasher is reset at the start of every attempt and tees
// the bytes actually sent, so after a successful WriteFrom it holds the digest
// of the bytes that were stored — correct even if the storage layer retried.
// It returns (storageName, checksumHex, bytes moved, err). All per-attempt
// state (hasher, uploaded counter, broadcast timer) is local so concurrent
// calls never share mutable state.
//
// onBytes (optional) receives byte deltas for item-level progress; a retried
// attempt first takes back the bytes of the attempt it replaces, so the sum
// tracks bytes of the current attempts only.
func (r *Runner) uploadOneStaged(ctx context.Context, adapter storage.Adapter, tmpDir, entryName, storagePath, passphrase, transportCompression, itemType, itemName string, progress func(int, string), onBytes func(int64)) (string, string, uploadBytes, error) {
	_ = itemType
	_ = itemName

	filePath := filepath.Join(tmpDir, entryName)
	// Stat for the source size so we can report an upload percentage. A failure
	// here is non-fatal: we fall back to size 0, which disables the percentage
	// but still heartbeats the stall watchdog.
	var fileSize int64
	if fi, err := os.Stat(filePath); err == nil {
		fileSize = fi.Size()
	}

	// Compression is applied before encryption (encrypted bytes don't
	// compress) and both leave their mark on the stored name so the restore
	// path can peel the layers back off in order.
	compressSuffix := transportCompressionSuffix(transportCompression)
	storageName := entryName + compressSuffix
	if passphrase != "" {
		storageName += ".age"
	}
	destPath := filepath.Join(storagePath, storageName)

	hasher := sha256.New()
	var uploaded int64
	var lastBroadcast time.Time

	// reopen yields a fresh source stream for each WriteFrom attempt. It resets
	// the hasher and byte counter first so a replayed attempt re-hashes from the
	// start and the digest matches exactly the bytes of the successful attempt.
	var sent uploadBytes
	// sourceRead counts staged-file bytes consumed by the current attempt,
	// before compression and encryption, so item progress is measured in the
	// same units as the staged sizes it is compared against.
	var sourceRead int64
	reopen := func() (io.ReadCloser, error) {
		hasher.Reset()
		if onBytes != nil && sourceRead > 0 {
			onBytes(-sourceRead)
		}
		sourceRead = 0
		uploaded = 0
		f, err := os.Open(filePath) // #nosec G304 — tmpDir is a vault-controlled temp directory; entryName from os.ReadDir
		if err != nil {
			return nil, err
		}
		var src io.Reader = f
		if onBytes != nil {
			src = &countingReader{reader: f, onRead: func(n int64) {
				sourceRead += n
				onBytes(n)
			}}
		}
		closers := []io.Closer{f}
		if compressSuffix != "" {
			comp, compErr := transportCompressReader(transportCompression, src)
			if compErr != nil {
				_ = f.Close()
				return nil, fmt.Errorf("compressing %s: %w", entryName, compErr)
			}
			src = comp
			closers = append(closers, comp)
		}
		if passphrase != "" {
			enc, encErr := crypto.EncryptReader(passphrase, src)
			if encErr != nil {
				for _, closer := range slices.Backward(closers) {
					_ = closer.Close()
				}
				return nil, fmt.Errorf("encrypting %s: %w", entryName, encErr)
			}
			src = enc
			closers = append(closers, enc)
		}
		// Tee the bytes-to-be-sent into the hasher, then count them so the stall
		// watchdog (issue #110) sees bytes moving during the blocking write and
		// the user-facing broadcast is rate-limited to ~1/second.
		tee := io.TeeReader(src, hasher)
		counted := &countingReader{
			reader: tee,
			onRead: func(n int64) {
				uploaded += n
				sent.total += n
				r.lastProgressMu.Lock()
				r.lastProgress = time.Now()
				r.lastProgressMu.Unlock()
				if time.Since(lastBroadcast) >= time.Second {
					lastBroadcast = time.Now()
					pct := 0
					if fileSize > 0 {
						pct = min(int(uploaded*100/fileSize), 100)
					}
					progress(pct, fmt.Sprintf("Uploading %s", entryName))
				}
			},
		}
		return &multiCloseReader{Reader: counted, closers: closers}, nil
	}

	if err := adapter.WriteFrom(destPath, reopen); err != nil {
		if ctx.Err() != nil {
			return storageName, "", sent, fmt.Errorf("upload cancelled: %w", ctx.Err())
		}
		return storageName, "", sent, fmt.Errorf("writing %s to storage: %w", storageName, err)
	}
	sent.stored = uploaded
	return storageName, hex.EncodeToString(hasher.Sum(nil)), sent, nil
}

// cleanupPartialUploads best-effort deletes the files named in checksums under
// storagePath after an overall upload/verify failure. Leaving partials behind
// wastes remote storage quota and makes the next run look "half done". Delete
// errors are logged but not surfaced — the original failure is what the caller
// cares about (see issue #83 follow-up).
func (r *Runner) cleanupPartialUploads(adapter storage.Adapter, storagePath string, checksums map[string]string) {
	if len(checksums) == 0 {
		return
	}
	log.Printf("runner: cleaning up %d partial upload(s) under %s after failure", len(checksums), storagePath)
	for name := range checksums {
		p := filepath.Join(storagePath, name)
		if delErr := adapter.Delete(p); delErr != nil {
			log.Printf("runner: cleanup: failed to delete orphaned %s: %v", p, delErr)
		}
	}
}

// multiCloseReader wraps a reader together with the closers that must be
// released when the upload stream is done, closing them in reverse order so
// the encryption pipe is unblocked before the underlying file.
type multiCloseReader struct {
	io.Reader
	closers []io.Closer
}

func (m *multiCloseReader) Close() error {
	var err error
	for _, v := range slices.Backward(m.closers) {
		if e := v.Close(); e != nil && err == nil {
			err = e
		}
	}
	return err
}

// RestoreTarget describes a single item to restore. When FilePaths is non-nil
// the restore extracts only those tar entries from the item's archive(s).
// Paths use the same form as they appear in the tar index sidecar
// (forward-slash separated, no leading slash). An empty/nil FilePaths means
// "restore everything in this item" (legacy behaviour).
type RestoreTarget struct {
	Name      string
	Type      string
	FilePaths []string
	// CleanDestination asks the handler to replace the target's contents
	// rather than merge the backup on top of them (issue #321). Ignored for a
	// partial restore, where FilePaths names only some of the target's files.
	CleanDestination bool
	// AllowHostPrivileges approves host-level container settings from a backup
	// this server cannot vouch for.
	AllowHostPrivileges bool
	// AllowUnpinnedImage accepts the image's current tag when a chunked backup's
	// digest is missing or cannot be obtained.
	AllowUnpinnedImage bool
	// KeepArrayAutostart leaves config/disk.cfg as backed up when a Flash
	// Drive Backup is extracted. By default startArray="yes" becomes "no".
	KeepArrayAutostart bool
}

// startStallWatchdog launches a goroutine that cancels ctx when no progress
// (r.lastProgress) has advanced for cancelAfter, warning at warn. Shared by
// backup and restore runs.
//
// It runs until done is closed — the caller closes it when the run actually
// finishes — rather than until ctx is done. Watching ctx meant the goroutine
// returned the instant it called cancel(), so a run wedged in a handler that
// cannot observe cancellation went completely silent at exactly the moment
// the operator most needed to hear about it: no further log lines at all,
// while the job row sat at "running" for hours (issue #265). Staying alive
// costs one goroutine and keeps the stall visible in the log.
func (r *Runner) startStallWatchdog(ctx context.Context, done <-chan struct{}, cancel context.CancelFunc, jobID, runID int64, tick, warn, cancelAfter time.Duration) {
	r.backgroundWork.Go(func() {
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		var cancelledAt time.Time
		// nextStuckWarn backs off so a run wedged overnight leaves a handful
		// of escalating lines rather than one every tick forever.
		nextStuckWarn := tick
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				// An operator cancel (or any external one) counts as the
				// moment the run was told to stop, so a run that then fails
				// to unwind is reported against that, not against a stall
				// threshold it may never reach.
				if cancelledAt.IsZero() && ctx.Err() != nil {
					cancelledAt = time.Now()
					continue
				}

				if cancelledAt.IsZero() {
					r.lastProgressMu.Lock()
					idle := time.Since(r.lastProgress)
					r.lastProgressMu.Unlock()

					if idle < cancelAfter {
						if idle >= warn {
							log.Printf("runner: WARNING job %d no progress for %v", jobID, idle.Truncate(time.Minute))
						}
						continue
					}
					log.Printf("runner: job %d stalled for %v — cancelling", jobID, idle.Truncate(time.Minute))
					r.markRunStalled(runID, jobID, fmt.Sprintf("no progress for %v; run cancelled by the stall watchdog", idle.Truncate(time.Minute)))
					cancel()
					cancelledAt = time.Now()
					continue
				}

				// Cancelled, and the run still has not unwound. Whatever it
				// is blocked in is not observing ctx, so say so plainly
				// instead of leaving the log dead.
				stuck := time.Since(cancelledAt)
				if stuck < nextStuckWarn {
					continue
				}
				nextStuckWarn *= 2
				log.Printf("runner: WARNING job %d has not unwound %v after being cancelled — the run is blocked in a handler that is not observing cancellation; restart the daemon if this persists",
					jobID, stuck.Truncate(time.Second))
				r.markRunStalled(runID, jobID, fmt.Sprintf(
					"cancelled %v ago but still running: the run is blocked in a handler that is not observing cancellation",
					stuck.Truncate(time.Second)))
			}
		}
	})
}

// markRunStalled records the stall on the run row and tells connected clients,
// so a wedged run is distinguishable from a healthy one through the API rather
// than only in the daemon log. Best-effort: a failure here must never take
// down the watchdog, which is the only thing still reporting on a stuck run.
func (r *Runner) markRunStalled(runID, jobID int64, reason string) {
	if runID == 0 || r.db == nil {
		return
	}
	if err := r.db.MarkJobRunStalled(runID, reason); err != nil {
		log.Printf("runner: recording stall for run %d: %v", runID, err)
		return
	}
	r.broadcast(map[string]any{
		"type":   "job_stalled",
		"job_id": jobID,
		"run_id": runID,
		"reason": reason,
	})
	r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Run stalled: %s", reason), nil)
}

// RunRestore executes a tracked restore operation. It creates a job_run
// record with run_type="restore", restores each target item, updates
// progress via WebSocket, and finalises the run record.
func (r *Runner) RunRestore(restorePoint db.RestorePoint, targets []RestoreTarget, destination, passphrase string) {
	// Restores participate in the drain protocol exactly like backups
	// (issue #172): a draining daemon must not start a new restore, and
	// shutdown must wait for an in-flight restore — killing one mid-write
	// leaves half-restored appdata/VM disks, the state Drain exists to
	// prevent.
	if !r.tryMarkStart() {
		log.Printf("runner: refusing to start restore for job %d — daemon is draining", restorePoint.JobID)
		return
	}
	defer r.markFinish()
	r.runAdmittedRestore(restorePoint, targets, destination, passphrase, false)
}

// RunIsolatedRestoreDrill executes a non-destructive isolated restore drill
// into destination. Unlike RunRestore, container items only extract their
// volumes into destination and never load images or stop, remove, or recreate
// live production containers.
func (r *Runner) RunIsolatedRestoreDrill(restorePoint db.RestorePoint, targets []RestoreTarget, destination, passphrase string) {
	if strings.TrimSpace(destination) == "" {
		log.Printf("runner: refusing to start isolated restore drill for job %d — isolated destination is empty", restorePoint.JobID)
		return
	}
	if !r.tryMarkStart() {
		log.Printf("runner: refusing to start isolated restore drill for job %d — daemon is draining", restorePoint.JobID)
		return
	}
	defer r.markFinish()
	r.runAdmittedRestore(restorePoint, targets, destination, passphrase, true)
}

// AcquireExclusiveSlot reserves the runner's exclusive execution slot and
// participates in the daemon drain protocol so external live-host operations
// (such as approved in-place legacy restores) cannot overlap with native
// backups, restores, or dedup GC.
func (r *Runner) AcquireExclusiveSlot(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !r.tryMarkStart() {
		return nil, ErrRunnerDraining
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if r.mu.TryLock() {
			var once sync.Once
			return func() {
				once.Do(func() {
					r.mu.Unlock()
					r.markFinish()
				})
			}, nil
		}
		select {
		case <-ctx.Done():
			r.markFinish()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// StartRestore admits a tracked restore and runs it in the background.
func (r *Runner) StartRestore(restorePoint db.RestorePoint, targets []RestoreTarget, destination, passphrase string) error {
	return r.startAsync(func() { r.runAdmittedRestore(restorePoint, targets, destination, passphrase, false) })
}

func (r *Runner) runAdmittedRestore(restorePoint db.RestorePoint, targets []RestoreTarget, destination, passphrase string, isolatedDrill bool) {

	jobName := fmt.Sprintf("Job #%d", restorePoint.JobID)
	if job, err := r.db.GetJob(restorePoint.JobID); err == nil {
		jobName = job.Name
	}

	entry := QueueEntry{
		ID:       newQueueID(),
		JobID:    restorePoint.JobID,
		JobName:  jobName,
		Kind:     QueueKindRestore,
		Status:   QueueStatusQueued,
		QueuedAt: time.Now().Format(time.RFC3339),
	}
	r.queueMu.Lock()
	r.queue = append(r.queue, entry)
	r.queueMu.Unlock()

	r.broadcastQueueUpdate()

	r.mu.Lock()
	defer r.mu.Unlock()

	// Remove ourselves from the queue now that we hold the lock. If our
	// entry was cancelled while queued, abort before running (issue #302).
	r.queueMu.Lock()
	foundSelf := false
	for i, e := range r.queue {
		if e.ID == entry.ID {
			r.queue = append(r.queue[:i], r.queue[i+1:]...)
			foundSelf = true
			break
		}
	}
	cancelled := false
	if !foundSelf {
		if _, ok := r.queueCancelledIDs[entry.ID]; ok {
			delete(r.queueCancelledIDs, entry.ID)
			cancelled = true
		}
	}
	r.queueMu.Unlock()

	r.broadcastQueueUpdate()
	if cancelled {
		log.Printf("runner: restore for job %d was cancelled while queued — skipping run", restorePoint.JobID)
		return
	}

	run := db.JobRun{
		JobID:      restorePoint.JobID,
		Status:     "running",
		BackupType: restorePoint.BackupType,
		RunType:    "restore",
		ItemsTotal: len(targets),
	}
	runID, err := r.db.CreateJobRun(run)
	if err != nil {
		log.Printf("runner: failed to create restore run: %v", err)
		return
	}
	run.ID = runID
	r.runTrackedRestore(run, restorePoint, targets, destination, passphrase, jobName, isolatedDrill)
}

func (r *Runner) runTrackedRestore(run db.JobRun, restorePoint db.RestorePoint, targets []RestoreTarget, destination, passphrase, jobName string, isolatedDrill bool) {
	baseCtx := context.Background()
	if isolatedDrill {
		baseCtx = engine.WithIsolatedDrill(baseCtx)
	}
	ctx, cancel := context.WithCancelCause(baseCtx)
	r.publishRestoreCancellation(&RunStatus{
		Active: true, JobID: restorePoint.JobID, RunID: run.ID, JobName: jobName,
		RunType: "restore", ItemsTotal: len(targets), StartedAt: time.Now().Format(time.RFC3339),
	}, cancel)
	r.runPublishedRestore(ctx, cancel, run, restorePoint, targets, destination, passphrase, jobName, nil)
}

// runPublishedRestore runs a restore whose cancellation is already published.
// It owns cancel and releases the run context when the restore ends.
func (r *Runner) runPublishedRestore(ctx context.Context, cancel context.CancelCauseFunc, run db.JobRun, restorePoint db.RestorePoint, targets []RestoreTarget, destination, passphrase, jobName string, approved *ApprovedRestore) {
	runID := run.ID
	requestID := ""
	if approved != nil {
		requestID = approved.RequestID
	}

	restoreStart := time.Now()
	defer cancel(nil)
	// Recover from panics so the run is marked failed.
	defer func() {
		defer r.setRunStatus(nil)
		if rec := recover(); rec != nil {
			panicText := fmt.Sprintf("Internal error (panic): %v", rec)
			if approved != nil {
				panicText = "Internal error during approved restore"
			}
			log.Printf("runner: restore run %d: %s", runID, panicText)
			run.Status = "failed"
			run.Log = panicText
			r.runLog(runID, runLogLevelError, panicText, nil)
			if !r.finishTrackedRestore(run, approved, run.Status, "restore_failed") {
				return
			}
			r.broadcast(map[string]any{
				"type":     "job_run_completed",
				"job_id":   restorePoint.JobID,
				"run_id":   runID,
				"run_type": "restore",
				"status":   "failed",
			})
		}
	}()

	runDiag := r.newRunDiag(runID)
	ctx = storage.WithDiagStats(ctx, runDiag)
	ctx = r.withProgressReporter(ctx)

	r.lastProgressMu.Lock()
	r.lastProgress = time.Now()
	r.lastProgressMu.Unlock()
	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	r.startStallWatchdog(ctx, watchdogDone, func() { cancel(errRestoreWatchdog) }, restorePoint.JobID, runID, 5*time.Minute, stallWarnInterval, stallCancelTimeout)

	targetNames := make([]string, 0, len(targets))
	for _, t := range targets {
		targetNames = append(targetNames, t.Name)
	}

	r.broadcast(map[string]any{
		"type":               "job_run_started",
		"job_id":             restorePoint.JobID,
		"run_id":             runID,
		"job_name":           jobName,
		"run_type":           "restore",
		"restore_request_id": requestID,
		"items_total":        len(targets),
	})

	r.logActivity("info", "restore",
		fmt.Sprintf("Restore started: %d item(s) from restore point %d", len(targets), restorePoint.ID),
		structuredDetails(map[string]any{
			"job_id":           restorePoint.JobID,
			"run_id":           runID,
			"restore_point_id": restorePoint.ID,
			"items":            len(targets),
			"items_list":       targetNames,
		}))
	destName, destType := "", ""
	if job, jErr := r.db.GetJob(restorePoint.JobID); jErr == nil {
		if d, dErr := r.db.GetStorageDestination(db.EffectiveStorageDestID(restorePoint, job)); dErr == nil {
			destName, destType = d.Name, d.Type
		}
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Run details: job=%q, job_id=%d, run_id=%d, restore_point_id=%d, destination=%q (%s), items=%d",
			jobName, restorePoint.JobID, runID, restorePoint.ID, destName, destType, len(targets)),
		map[string]any{
			"job_id":              restorePoint.JobID,
			"job_name":            jobName,
			"run_id":              runID,
			"restore_point_id":    restorePoint.ID,
			"destination":         destName,
			"restore_destination": destination,
			"isolated_drill":      engine.IsIsolatedDrill(ctx),
			"storage_type":        destType,
			"items":               len(targets),
			"items_list":          targetNames,
		})

	// Per-item sizes recorded at backup time, used to report what this restore
	// actually wrote rather than the whole restore point's size (issue #334).
	itemSizes, _ := restorePoint.ItemSizes()

	var (
		requestReason string
		itemsDone     int
		itemsFailed   int
		itemResults   []map[string]any
		// restoredBytes sums only the items whose size is known;
		// restoredSizesKnown counts them, so "nothing known" stays
		// distinguishable from "known to be zero bytes".
		restoredBytes      int64
		restoredSizesKnown int
	)

	for _, t := range targets {
		if errors.Is(context.Cause(ctx), errOperatorRestoreStop) {
			itemResults = append(itemResults, map[string]any{"name": t.Name, "type": t.Type, "status": "not_attempted"})
			requestReason = "stopped_by_operator"
			continue
		}
		reporter := restoreProgressReporter{
			JobID:       restorePoint.JobID,
			RunID:       runID,
			ItemName:    t.Name,
			ItemType:    t.Type,
			ItemsDone:   itemsDone,
			ItemsFailed: itemsFailed,
			ItemsTotal:  len(targets),
		}

		r.broadcast(map[string]any{
			"type":         "item_restore_start",
			"job_id":       restorePoint.JobID,
			"run_id":       runID,
			"item_name":    t.Name,
			"item_type":    t.Type,
			"items_done":   itemsDone,
			"items_failed": itemsFailed,
			"items_total":  len(targets),
		})
		r.updateRunProgress(itemsDone, itemsFailed, t.Name)
		r.reportRestoreProgress(reporter, 0, "Starting...")
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Restoring %s (%s) — item %d of %d",
				t.Name, t.Type, itemsDone+itemsFailed+1, len(targets)),
			map[string]any{"item_name": t.Name, "item_type": t.Type})

		start := time.Now()
		// The tally counts what the engine actually wrote, so a selective
		// restore reports its own size instead of the whole item's (#455).
		tally := &engine.RestoreTally{}
		diagBefore := runDiag.Snapshot()
		itemCtx := engine.WithRestoreTrust(engine.WithRestoreTally(ctx, tally), engine.RestoreTrust{AllowHostPrivileges: t.AllowHostPrivileges, AllowUnpinnedImage: t.AllowUnpinnedImage})
		itemCtx = withFlashKeepAutostart(itemCtx, t.KeepArrayAutostart)
		var vmReadiness *engine.VMReadinessResult
		if t.Type == "vm" {
			vmReadiness = &engine.VMReadinessResult{}
			itemCtx = engine.WithVMReadinessResult(itemCtx, vmReadiness)
		}
		var restoreErr error
		var operatorDiagnostic string
		if approved == nil {
			restoreErr = r.restoreItemWithReporter(itemCtx, restorePoint, t.Name, t.Type, destination, passphrase, t.FilePaths, t.CleanDestination, reporter)
		} else {
			itemCtx = context.WithValue(itemCtx, approvedRestoreKey{}, true)
			restoreErr = approved.Plan.Work.restore(itemCtx, r, approved, passphrase, reporter)
		}
		stopped := errors.Is(context.Cause(ctx), errOperatorRestoreStop) && errors.Is(restoreErr, context.Canceled)
		if approved != nil && !stopped {
			if restoreErr != nil {
				requestReason = approvedRestoreFailure(restoreErr)
				operatorDiagnostic = approvedRestoreOperatorDiagnostic(restoreErr)
				restoreErr = errors.New(requestReason)
			}
			r.sendRestoreNotification(restorePoint.JobID, t.Name, t.Type, restoreErr)
		}
		elapsed := time.Since(start)
		itemDiag := diagDelta(diagBefore, runDiag.Snapshot())

		result := map[string]any{
			"name":     t.Name,
			"type":     t.Type,
			"duration": elapsed.String(),
		}

		if approved != nil {
			result["readiness_checks"] = approved.checks
		}
		if vmReadiness != nil {
			result["vm_readiness"] = vmReadiness
		}

		event := map[string]any{
			"job_id": restorePoint.JobID, "run_id": runID, "item_name": t.Name, "item_type": t.Type,
			"items_total": len(targets),
		}
		if vmReadiness != nil {
			event["vm_readiness"] = vmReadiness
		}
		if stopped {
			requestReason = "stopped_by_operator"
			result["status"] = "cancelled"
			r.runLog(runID, runLogLevelWarn, "Restore stopped by operator. The restore location may be partly restored.", nil)
		} else if restoreErr != nil {
			itemsFailed++
			result["status"] = "failed"
			result["error"] = restoreErr.Error()
			event["type"] = "item_restore_failed"
			event["error"] = restoreErr.Error()
			event["items_done"], event["items_failed"] = itemsDone, itemsFailed
			r.broadcast(event)
			logMessage := restoreErr.Error()
			if operatorDiagnostic != "" {
				logMessage = operatorDiagnostic
			}
			r.runLog(runID, runLogLevelError,
				fmt.Sprintf("Restore failed: %s (%s): %s", t.Name, t.Type, logMessage),
				map[string]any{"item_name": t.Name, "item_type": t.Type, "error": logMessage})
		} else {
			itemsDone++
			result["status"] = "ok"
			event["type"] = "item_restore_done"
			event["items_done"], event["items_failed"] = itemsDone, itemsFailed
			r.broadcast(event)
			okDetails := map[string]any{"item_name": t.Name, "item_type": t.Type, "duration_seconds": int(elapsed.Seconds()), "duration_ms": elapsed.Milliseconds()}
			size, sizeLabel, known := restoredItemSize(t, tally, itemSizes)
			msg := fmt.Sprintf("Restored %s (%s) in %s", t.Name, t.Type, format.Duration(elapsed))
			if known {
				restoredBytes += size
				restoredSizesKnown++
				result["size_bytes"] = size
				okDetails["size_bytes"] = size
				okDetails["size_source"] = sizeLabel
				msg += fmt.Sprintf(", %s=%s", sizeLabel, format.Bytes(float64(size)))
			}
			if files := tally.Files(); files > 0 {
				okDetails["files_restored"] = files
				msg += fmt.Sprintf(" (%d file(s))", files)
			}
			if itemDiag.BytesRead > 0 {
				okDetails["bytes_read"] = itemDiag.BytesRead
				msg += ", read=" + format.Bytes(float64(itemDiag.BytesRead))
			}
			if n := itemDiag.Retries + itemDiag.Resumes + itemDiag.PartRestarts; n > 0 {
				okDetails["retries"] = itemDiag.Retries
				okDetails["resumes"] = itemDiag.Resumes
				msg += fmt.Sprintf(", retries=%d", n)
			}
			r.runLog(runID, runLogLevelInfo, msg, okDetails)
		}

		itemResults = append(itemResults, result)
		_ = r.db.UpdateJobRunProgress(runID, itemsDone, itemsFailed, 0)
		r.updateRunProgress(itemsDone, itemsFailed, "")
	}

	// Finalise the run.
	status := "completed"
	if requestReason == "stopped_by_operator" {
		status = "cancelled"
	} else if itemsFailed > 0 && itemsDone > 0 {
		status = "partial"
	} else if itemsFailed > 0 {
		status = "failed"
	}

	// Report what this restore actually wrote, not the size of the whole
	// restore point (issue #334): restoring one container out of twenty read
	// as the full backup size on the history and dashboard pages.
	//
	// When no per-item size is known, fall back to the restore point's total.
	// That is the old, inflated number, but for a whole-item restore it is
	// correct, and it beats reporting 0 bytes for a restore that demonstrably
	// moved data. Restore points predating item_sizes metadata take this path,
	// as do items whose recorded size was 0.
	//
	// A run in which nothing succeeded reports 0 regardless: the fallback
	// exists to describe restored content, and there is none.
	restoredSize := restoredBytes
	if restoredSizesKnown == 0 && itemsDone > 0 {
		restoredSize = restorePoint.SizeBytes
		log.Printf("runner: restore point %d records no per-item sizes — reporting the restore point total (%d bytes) for run %d", restorePoint.ID, restoredSize, runID)
	}

	logJSON, _ := json.Marshal(itemResults)
	run.Status = status
	run.Log = string(logJSON)
	run.ItemsDone = itemsDone
	run.ItemsFailed = itemsFailed
	run.SizeBytes = restoredSize
	requestStatus := status
	if requestReason == "reviewed_operation_changed" {
		requestStatus = "invalidated"
	}
	if !r.finishTrackedRestore(run, approved, requestStatus, requestReason) {
		return
	}

	r.broadcast(map[string]any{
		"type":         "job_run_completed",
		"job_id":       restorePoint.JobID,
		"run_id":       runID,
		"run_type":     "restore",
		"status":       status,
		"items_done":   itemsDone,
		"items_failed": itemsFailed,
		"items_total":  len(targets),
		"size_bytes":   restoredSize,
	})

	// Terminal activity entry gates run-log expansion in the UI (same
	// rationale as the backup path above) (#328 r3).
	r.logActivity(logLevelForStatus(status), "restore",
		fmt.Sprintf("Restore %s: %d item(s) from restore point %d", status, itemsDone, restorePoint.ID),
		terminalDetails(map[string]any{
			"job_id":           restorePoint.JobID,
			"run_id":           runID,
			"restore_point_id": restorePoint.ID,
			"items_done":       itemsDone,
			"items_failed":     itemsFailed,
			"size_bytes":       restoredSize,
		}))

	sumLevel, sumMsg, sumData := runSummaryMessage("Restore", jobName, status, itemsDone, itemsFailed, len(targets), restoredSize, time.Since(restoreStart))
	sumData["restore_point_id"] = restorePoint.ID
	sumData["job_id"] = restorePoint.JobID
	if destName != "" {
		sumMsg += fmt.Sprintf(", destination=%q", destName)
		sumData["destination"] = destName
	}
	sumMsg = addDiagTotals(sumMsg, sumData, runDiag.Snapshot())
	r.runLog(runID, sumLevel, sumMsg, sumData)
}

// RestoreItemOptions carries the choices a scripted restore can make that the
// HTTP API exposes as request fields.
type RestoreItemOptions struct {
	// CleanDestination replaces the destination's contents rather than
	// merging into them. Nil means the default — replace, matching the API's
	// clean_destination — so an automation that wants the old additive
	// behaviour has to ask for it, but can.
	CleanDestination *bool
}

// RestoreItem restores a single item from a restore point.
// If destination is non-empty, it overrides the original restore path.
// If passphrase is non-empty, .age files are decrypted before restoring.
// For incremental/differential restore points, the full chain is restored
// in order (base full → incremental/differential overlays).
// The destination is replaced unless opts says otherwise (issue #321).
//
// Like every untracked restore it refuses with ErrRunnerBusy while a backup,
// restore or maintenance task holds the runner, rather than run alongside it
// (#611).
func (r *Runner) RestoreItem(restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, opts ...RestoreItemOptions) error {
	release, err := r.acquireUntrackedRestore()
	if err != nil {
		return err
	}
	defer release()
	// Deliberately context.Background(): this is the un-tracked scripted/MCP
	// entry point with no registered cancel func or stall watchdog. The tracked
	// RunRestore path threads its own cancellable ctx through the chain.
	return r.untrackedRestore(context.Background(), restorePoint, itemName, itemType, destination, passphrase, opts...)
}

// ErrRunnerBusy refuses an untracked restore while a backup, restore or
// maintenance task holds the runner.
var ErrRunnerBusy = errors.New("a backup, restore or maintenance task is running; try again when it finishes")

// ErrRunnerDraining refuses new work while the daemon shuts down.
var ErrRunnerDraining = errors.New("the Vault daemon is shutting down; try again after it restarts")

// ErrLegacyRestoreUnsupported refuses routing legacy AppData Backup restore
// points through Vault's native container/item staging and recreation path (#762).
var ErrLegacyRestoreUnsupported = errors.New("legacy AppData Backup restore points must use the dedicated migration restore path instead of native container or item restoration")

// ErrAppdataMigrationRequired refuses importing AppData Backup archives through
// Vault's retired native-container import route and directs callers to the
// guided AppData Backup migration workflow (#765).
var ErrAppdataMigrationRequired = errors.New("AppData Backup archives cannot be imported via the native container importer; use the guided AppData Backup migration workflow (/api/v1/migrations/appdata)")

// isUnrepairedAppdataRestorePoint reports whether rp is an unrepaired record
// created by Vault's retired AppData Backup importer.
func isUnrepairedAppdataRestorePoint(rp db.RestorePoint) bool {
	if isAppdataArchivePath(rp.StoragePath) {
		return true
	}
	if rp.Metadata != "" {
		var meta map[string]any
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err == nil {
			if src, _ := meta["source"].(string); strings.EqualFold(strings.TrimSpace(src), "appdata.backup") {
				return true
			}
		}
	}
	return false
}

// acquireUntrackedRestore gives an untracked restore the same exclusion as a
// tracked one: it holds r.mu, which backups, tracked restores, dedup GC and
// orphan deletes also hold, and joins the drain protocol so shutdown waits
// for it. It refuses rather than queue: the MCP caller gets its answer once
// the restore is past its approval checks (#601), and a queued wait behind a
// backup could hold that call open for hours (#611). release must be called
// once the restore has finished.
func (r *Runner) acquireUntrackedRestore() (release func(), err error) {
	if !r.tryMarkStart() {
		return nil, ErrRunnerDraining
	}
	if !r.mu.TryLock() {
		r.markFinish()
		return nil, ErrRunnerBusy
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Unlock()
			r.markFinish()
		})
	}, nil
}

// untrackedRestore runs an untracked restore once the runner is held. It is
// restoreItem, except in tests that stand in a fake to watch for overlap.
func (r *Runner) untrackedRestore(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, opts ...RestoreItemOptions) error {
	if r.untrackedRestoreFn != nil {
		return r.untrackedRestoreFn(ctx, restorePoint, itemName, itemType, destination, passphrase, opts...)
	}
	return r.restoreItem(ctx, restorePoint, itemName, itemType, destination, passphrase, opts...)
}

// restoreItem is RestoreItem on a caller-supplied context, which must carry no
// approvals: an agent driving it must not be able to approve its own privileged
// restore, so refusals point the person to the Vault UI.
func (r *Runner) restoreItem(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, opts ...RestoreItemOptions) error {
	cleanDestination := true
	for _, o := range opts {
		if o.CleanDestination != nil {
			cleanDestination = *o.CleanDestination
		}
	}
	return approvalInUI(r.restoreItemWithReporter(ctx, restorePoint, itemName, itemType, destination, passphrase, nil, cleanDestination, restoreProgressReporter{}))
}

// StartRestoreItem runs RestoreItem in the background. It returns nil once the
// restore is past every check that could refuse it for want of approval, or
// the error that ended the restore before then, so a caller that cannot
// approve anything hears about a refusal straight away instead of being told
// the restore started (#601). A refusal names the Vault UI step that approves
// it. ctx bounds only the wait: the restore carries on without it, and its
// later failures are logged.
//
// It refuses straight away with ErrRunnerBusy while a backup, restore or
// maintenance task holds the runner (#611), and holds the runner itself until
// the background restore ends.
func (r *Runner) StartRestoreItem(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, opts ...RestoreItemOptions) error {
	release, err := r.acquireUntrackedRestore()
	if err != nil {
		return err
	}
	return startUntilApprovalsSettled(ctx, itemName, func(restoreCtx context.Context) error {
		defer release()
		return r.untrackedRestore(restoreCtx, restorePoint, itemName, itemType, destination, passphrase, opts...)
	})
}

// startUntilApprovalsSettled runs restore in the background and waits until
// it reports its approval checks settled, it ends, or ctx is done.
func startUntilApprovalsSettled(ctx context.Context, itemName string, restore func(context.Context) error) error {
	settled := make(chan struct{})
	var once sync.Once
	restoreCtx := engine.WithApprovalsSettled(context.Background(), func() { once.Do(func() { close(settled) }) })
	done := make(chan error, 1)
	go func() { done <- restore(restoreCtx) }()
	logLater := func() {
		go func() {
			if err := <-done; err != nil {
				log.Printf("runner: restore of %s failed: %v", itemName, err)
			}
		}()
	}
	isSettled := func() bool {
		select {
		case <-settled:
			return true
		default:
			return false
		}
	}
	select {
	case err := <-done:
		// A restore that got past its checks has started, whatever happened
		// next; only one that ended before them reports its error here.
		if err != nil && isSettled() {
			log.Printf("runner: restore of %s failed: %v", itemName, err)
			return nil
		}
		return err
	case <-settled:
		logLater()
		return nil
	case <-ctx.Done():
		logLater()
		return fmt.Errorf("restore of %s is still running its checks; its outcome is in the Vault log: %w", itemName, ctx.Err())
	}
}

// settleApprovalsIfNoneApply tells a waiting caller the restore cannot be
// refused for want of approval. Only container restores can need approval —
// for host privileges on untrusted backups, or for unpinned image fallback on
// chunked and classic digest-only backups — and both ContainerHandler.Restore
// and ContainerHandler.RestorePreparedChunked unconditionally call
// engine.ApprovalsSettled once their own checks pass.
func settleApprovalsIfNoneApply(ctx context.Context, itemType string) {
	if itemType != "container" {
		engine.ApprovalsSettled(ctx)
	}
}

// approvalInUI points a refusal that needs approval at the Vault UI, the only
// place an untracked restore can be approved.
func approvalInUI(err error) error {
	if errors.Is(err, engine.ErrRestoreNeedsApproval) {
		return fmt.Errorf("this restore needs approval in the Vault UI (Restore → Container approvals); it cannot be approved through this interface: %w", err)
	}
	return err
}

func (r *Runner) restoreItemWithReporter(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error {
	// Notify exactly once per item restore, after the whole chain (if any)
	// has been replayed — not once per chain step.
	err := r.restoreItemChain(ctx, restorePoint, itemName, itemType, destination, passphrase, filePaths, cleanDestination, reporter)
	r.sendRestoreNotification(restorePoint.JobID, itemName, itemType, err)
	return err
}

func (r *Runner) restoreItemChain(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error {
	if restorePoint.IsLegacy() {
		return fmt.Errorf("%w: restore point %d (%s)", ErrLegacyRestoreUnsupported, restorePoint.ID, restorePoint.LegacySource)
	}
	if isUnrepairedAppdataRestorePoint(restorePoint) {
		return fmt.Errorf("%w: restore point %d is an unrepaired AppData Backup import; repair it via guided migration first", ErrLegacyRestoreUnsupported, restorePoint.ID)
	}
	if err := checkRestorePointImageFormatSupported(restorePoint, itemName); err != nil {
		return err
	}
	flashOpts, isFlash, err := r.FlashRestorePoint(restorePoint, itemName, itemType)
	if err != nil {
		return err
	}
	if isFlash {
		return r.restoreFlashItem(ctx, flashOpts, destination, filePaths, reporter.RunID, func(dest string) error {
			return r.restoreItemChainTo(ctx, restorePoint, itemName, itemType, dest, passphrase, filePaths, cleanDestination, reporter)
		})
	}
	if err := r.checkBootDriveRoot(restorePoint, itemName, itemType, destination); err != nil {
		return err
	}
	return r.restoreItemChainTo(ctx, restorePoint, itemName, itemType, destination, passphrase, filePaths, cleanDestination, reporter)
}

// restoreItemChainTo is restoreItemChain once the Flash Drive boundary has
// settled the destination.
func (r *Runner) restoreItemChainTo(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error {
	trust := engine.RestoreTrustFrom(ctx)
	trust.ArtifactTrusted = r.restorePointVouched(restorePoint, itemName)
	ctx = engine.WithRestoreTrust(ctx, trust)

	_, chunked, err := lookupItemManifest(restorePoint, itemName)
	if err != nil {
		return err
	}

	// For incremental/differential, walk the chain and restore in order.
	if restorePoint.BackupType == "incremental" || restorePoint.BackupType == "differential" {
		chain, failure := walkRestoreChain(ctx, r.db, restorePoint, 0)
		if failure != nil {
			return fmt.Errorf("building restore chain: %w", failure)
		}
		if err := checkChainImageFormatSupported(chain, itemName); err != nil {
			return err
		}
		// Dedup restore points (folder, container, plugin) carry a COMPLETE
		// manifest — BackupChunked walks the item and, for differential/
		// incremental runs, carries unchanged entries forward from the parent
		// manifest (issue #320). Restoring the selected point alone
		// reproduces the exact point-in-time state and cannot resurrect files
		// deleted or excluded after the base full backup (issue #231). This
		// must run BEFORE the merged-chain dispatch because containers use
		// merged chains but dedup containers must take the single-point
		// chunked restore path.
		if chunked {
			log.Printf("runner: dedup restore point %d has a complete manifest — restoring it directly (no chain replay)", restorePoint.ID)
			r.runLog(reporter.RunID, runLogLevelInfo,
				fmt.Sprintf("Restore point %d carries a complete dedup manifest — restoring %s directly (no chain replay)", restorePoint.ID, itemName),
				map[string]any{"restore_point_id": restorePoint.ID, "item_name": itemName})
			settleApprovalsIfNoneApply(ctx, itemType)
			return r.restoreSinglePoint(ctx, restorePoint, itemName, itemType, destination, passphrase, filePaths, cleanDestination, reporter)
		}
		if len(chain) == 0 || chain[0].BackupType != "full" {
			return fmt.Errorf("cannot restore %s backup (restore point %d): missing base full backup in chain", restorePoint.BackupType, restorePoint.ID)
		}
		for _, step := range chain[:len(chain)-1] {
			if rpContainsItem(step, itemName) {
				if _, _, err := lookupItemManifest(step, itemName); err != nil {
					return fmt.Errorf("restore point %d: %w", step.ID, err)
				}
			}
		}
		// A chain replay can take its config from any step, so every step has
		// to be this server's own, not just the one selected.
		trust.ArtifactTrusted = trust.ArtifactTrusted && r.chainProvenanceLocal(chain, itemName)
		ctx = engine.WithRestoreTrust(ctx, trust)
		settleApprovalsIfNoneApply(ctx, itemType)
		if usesMergedRestoreChain(itemType) {
			return r.restoreMergedChain(ctx, chain, itemName, itemType, destination, passphrase, filePaths, cleanDestination, reporter)
		}
		var writes map[string]os.FileInfo
		if (itemType == "folder" || itemType == "plugin") && len(filePaths) == 0 {
			writes = make(map[string]os.FileInfo)
			ctx = engine.WithRestoreWrites(ctx, writes)
		}
		replayedSteps := 0
		for i, rp := range chain {
			// Skip steps that conclusively did not capture this item (e.g. the
			// item was added to the job after this step's backup ran).
			if !rpContainsItem(rp, itemName) {
				continue
			}
			r.runLog(reporter.RunID, runLogLevelInfo,
				fmt.Sprintf("Restore chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID),
				map[string]any{"step": i + 1, "steps": len(chain), "backup_type": rp.BackupType, "restore_point_id": rp.ID})
			log.Printf("runner: restoring chain step %d/%d (type=%s, id=%d)",
				i+1, len(chain), rp.BackupType, rp.ID)
			if err := r.restoreSinglePoint(ctx, rp, itemName, itemType, destination, passphrase, filePaths, cleanDestination && replayedSteps == 0, reporter); err != nil {
				return fmt.Errorf("restoring chain step %d (id=%d): %w", i+1, rp.ID, err)
			}
			replayedSteps++
		}
		if replayedSteps == 0 {
			return fmt.Errorf("item %q is not present in the restore chain", itemName)
		}
		r.runLog(reporter.RunID, runLogLevelInfo,
			fmt.Sprintf("Restore chain replayed for %s: %d step(s)", itemName, replayedSteps),
			map[string]any{"item_name": itemName, "steps": replayedSteps})
		// Classic folder and plugin chains overlay without deletion
		// tracking; prune files the overlay wrote that are absent from the
		// newest point's authoritative listing (issue #231, extended to
		// plugins in #351 now that they write a listing). Whole-item
		// restores only — a partial file-picker restore writes nothing
		// prunable.
		if writes != nil {
			r.pruneChainResurrected(chain, itemName, destination, passphrase, writes)
		}
		return nil
	}
	settleApprovalsIfNoneApply(ctx, itemType)
	return r.restoreSinglePoint(ctx, restorePoint, itemName, itemType, destination, passphrase, filePaths, cleanDestination, reporter)
}

// pruneChainResurrected removes files that the classic chain overlay wrote
// but that are absent from the newest restore point's authoritative listing
// (deleted or newly excluded after the base full — issue #231). Best-effort:
// without a listing (pre-listing backups) or without every step's tar index
// the prune is skipped, preserving the old overlay behaviour.
func (r *Runner) pruneChainResurrected(chain []db.RestorePoint, itemName, destination, passphrase string, writes map[string]os.FileInfo) {
	newest := chain[len(chain)-1]

	job, err := r.db.GetJob(newest.JobID)
	if err != nil {
		return
	}
	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(newest, job))
	if err != nil {
		return
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return
	}
	defer storage.CloseAdapter(adapter)

	listing, ok := r.readItemSidecar(adapter, newest, itemName, engine.ListingSuffix, passphrase)
	if !ok {
		log.Printf("runner: restore point %d has no effective listing — skipping chain prune", newest.ID)
		return
	}

	indexes := make([]engine.TarIndex, 0, len(chain)-1)
	for _, step := range chain[:len(chain)-1] {
		if !rpContainsItem(step, itemName) {
			continue
		}
		idx, ok := r.readItemSidecar(adapter, step, itemName, engine.IndexSuffix, passphrase)
		if !ok {
			log.Printf("runner: chain step %d has no readable tar index — skipping chain prune", step.ID)
			return
		}
		indexes = append(indexes, idx)
	}

	destPath := destination
	if destPath == "" {
		if jobItems, itemsErr := r.db.GetJobItems(newest.JobID); itemsErr == nil {
			for _, ji := range jobItems {
				if ji.ItemName == itemName {
					if ji.ItemType == "folder" {
						var s map[string]any
						if json.Unmarshal([]byte(ji.Settings), &s) == nil {
							if p, ok := s["path"].(string); ok {
								destPath = p
							}
						}
						break
					} else if ji.ItemType == "plugin" {
						var s map[string]any
						if json.Unmarshal([]byte(ji.Settings), &s) == nil {
							if p, ok := s["path"].(string); ok && p != "" {
								destPath = p
							}
						}
						if destPath == "" {
							pluginID := ji.ItemID
							if pluginID == "" {
								pluginID = itemName
							}
							destPath = engine.PluginPath(pluginID)
						}
						break
					}
				}
			}
		}
		if destPath == "" {
			destPath = engine.PluginPath(itemName)
		}
	}
	if destPath == "" {
		return
	}

	root, err := os.OpenRoot(destPath)
	if err != nil {
		return
	}
	defer root.Close()
	pruneRestoreWrites(root, newest.ID, listing, indexes, writes)
}

func pruneRestoreWrites(root *os.Root, pointID int64, listing engine.TarIndex, indexes []engine.TarIndex, writes map[string]os.FileInfo) {
	keep := make(map[string]struct{}, len(listing.Files))
	for _, file := range listing.Files {
		keep[file.Path] = struct{}{}
	}
	// Later steps win so the size matches the surviving extraction.
	type writtenEntry struct {
		isDir bool
		size  int64
	}
	written := make(map[string]writtenEntry)
	for _, index := range indexes {
		for _, file := range index.Files {
			written[file.Path] = writtenEntry{isDir: file.IsDir, size: file.Size}
		}
	}

	// The index sidecar is stored off-host and could be tampered with. All
	// prune I/O goes through an os.Root scoped to the restore destination:
	// the kernel-enforced boundary rejects absolute paths, ".." traversal,
	// AND escapes through symlinked intermediate directories (CWE-22),
	// while operating on the exact index path with no normalization.
	pruned := 0
	var pruneDirs []string
	for rel, we := range written {
		if rel == "" {
			continue
		}
		if _, ok := keep[rel]; ok {
			continue
		}
		if we.isDir {
			pruneDirs = append(pruneDirs, rel)
			continue
		}
		// Sidecars alone cannot authorize deletion. Match the regular file
		// this replay wrote, even when extraction preserved an old mtime.
		restored := writes[rel]
		if restored == nil {
			continue
		}
		info, statErr := root.Lstat(rel)
		if statErr != nil || !info.Mode().IsRegular() ||
			!os.SameFile(restored, info) || info.Size() != we.size {
			continue
		}
		if err := root.Remove(rel); err == nil {
			pruned++
		}
	}
	// Directories last, deepest first, and only when empty (Remove, not
	// RemoveAll, so a non-empty directory is left alone).
	sort.Slice(pruneDirs, func(i, j int) bool { return len(pruneDirs[i]) > len(pruneDirs[j]) })
	for _, rel := range pruneDirs {
		if removeEmptyDirEntry(root, rel) {
			pruned++
		}
	}
	if pruned > 0 {
		log.Printf("runner: chain prune removed %d entr%s deleted/excluded since restore point %d's chain base",
			pruned, map[bool]string{true: "y", false: "ies"}[pruned == 1], pointID)
	}
}

// importedItemSetting marks a job item created by an import, whose name and
// settings came from a backup rather than from this server.
const importedItemSetting = "imported"

// zfsRestoreSettings returns the settings that let engine.ZFSRestoreTarget pick
// a ZFS restore's target: the trusted dataset, if any, and the destination the
// user chose for this restore, if any.
func (r *Runner) zfsRestoreSettings(jobID int64, itemName, destination string) (map[string]any, error) {
	settings := map[string]any{}
	ds, err := r.configuredZFSDataset(jobID, itemName)
	if err != nil {
		return nil, err
	}
	if ds != "" {
		settings["dataset"] = ds
	}
	if destination != "" {
		settings["restore_destination"] = destination
	}
	return settings, nil
}

// configuredZFSDataset returns the dataset a restore of a job's ZFS item may
// target, or "" when none is trusted, which zfsRestoreTarget refuses unless the
// user chose a destination. A dataset set on the item wins. Otherwise an item
// created on this server names its dataset, as ZFSHandler.Backup reads it, but
// an item that came from a peer (replicated job) or from a backup (marked as
// imported, by the importer or by the upgrade migration) does not.
func (r *Runner) configuredZFSDataset(jobID int64, itemName string) (string, error) {
	job, err := r.db.GetJob(jobID)
	if err != nil {
		return "", fmt.Errorf("loading job for ZFS restore: %w", err)
	}
	jobItems, err := r.db.GetJobItems(jobID)
	if err != nil {
		return "", fmt.Errorf("loading job items for ZFS restore: %w", err)
	}
	for _, ji := range jobItems {
		if ji.ItemName != itemName || ji.ItemType != "zfs" {
			continue
		}
		s, err := ji.ParsedSettings()
		if err != nil {
			return "", fmt.Errorf("reading settings of ZFS item %q: %w", itemName, err)
		}
		if ds, _ := s["dataset"].(string); ds != "" {
			return ds, nil
		}
		if imported, _ := s[importedItemSetting].(bool); imported || job.SourceID != 0 {
			return "", nil
		}
		return ji.ItemName, nil
	}
	return "", nil
}

// removeEmptyDirEntry removes a path a tar index marked as a directory, only if
// it is one now. The index is unauthenticated and Remove also unlinks files and
// symlinks, so the mark alone must not authorise deleting whatever is there.
func removeEmptyDirEntry(root *os.Root, rel string) bool {
	info, err := root.Lstat(rel)
	if err != nil || !info.IsDir() {
		return false
	}
	return root.Remove(rel) == nil
}

// pruneContainerChainResurrected removes files that the classic container
// chain merge wrote but that the newest restore point's authoritative
// per-volume listing no longer holds — files deleted, or newly excluded,
// after the base full (issue #345). It is the container counterpart of
// pruneChainResurrected, which does the same for folders (issue #231).
//
// Best-effort and per-volume: a volume whose newest listing or whose earlier
// tar indexes cannot be read is left alone, preserving the pure-union
// behaviour for that volume rather than guessing.
//
// Unlike the folder prune this applies NO modification-time guard. The
// container untar restores each file's archived mtime (os.Chtimes from the
// tar header), so a freshly extracted file carries its ORIGINAL timestamp,
// not the extraction time — an "extracted during this replay" mtime test
// would match nothing and the prune would never fire. Membership in the
// written set plus an exact size match is the ownership guard instead.
func (r *Runner) pruneContainerChainResurrected(stepDirs []string, mergedDir, destination string, newestID int64) {
	if len(stepDirs) < 2 {
		return
	}
	newestStep := stepDirs[len(stepDirs)-1]

	// Resolve the volumes and their on-disk targets from the merged
	// directory, which carries the newest step's config and manifest — the
	// same inputs ContainerHandler.Restore just used, so the targets are the
	// exact paths it wrote to.
	volumes, err := engine.ContainerVolumeTargets(mergedDir, destination)
	if err != nil {
		log.Printf("runner: cannot resolve container volume targets — skipping chain prune: %v", err)
		return
	}

	// Per-step source -> archive name. A step names its archives however the
	// Vault that wrote it did, so each step is asked separately.
	archivesByStep := make([]map[string]string, len(stepDirs))
	for i, dir := range stepDirs {
		archives, archErr := engine.ContainerVolumeArchives(dir)
		if archErr != nil {
			log.Printf("runner: chain step %s has an unreadable volumes manifest — skipping chain prune: %v", filepath.Base(dir), archErr)
			return
		}
		archivesByStep[i] = archives
	}

	totalPruned := 0
	for _, vol := range volumes {
		// A file mount is a single file the restore overwrites wholesale, and
		// a volume that was never backed up was never written.
		if !vol.BackedUp || vol.IsFile {
			continue
		}
		pruned, ok := r.pruneContainerVolume(vol, stepDirs, archivesByStep, newestStep)
		if !ok {
			continue
		}
		totalPruned += pruned
	}

	if totalPruned > 0 {
		log.Printf("runner: container chain prune removed %d entr%s deleted/excluded since restore point %d's chain base",
			totalPruned, map[bool]string{true: "y", false: "ies"}[totalPruned == 1], newestID)
	}
}

// pruneContainerVolume prunes one volume's restore target. It reports the
// number of entries removed and whether the prune ran at all; a false ok means
// the volume's sidecars were incomplete and it was deliberately left alone.
func (r *Runner) pruneContainerVolume(vol engine.ContainerVolumeTarget, stepDirs []string, archivesByStep []map[string]string, newestStep string) (int, bool) {
	// Keep set: the newest step's effective listing for THIS volume. That
	// listing is the authoritative post-exclusion file set at backup time,
	// so anything absent from it was deleted or newly excluded.
	newestArchive, ok := archivesByStep[len(stepDirs)-1][vol.Source]
	if !ok {
		return 0, false
	}
	listing, ok := readLocalSidecar(newestStep, newestArchive, engine.ListingSuffix)
	if !ok {
		log.Printf("runner: volume %s has no effective listing in the newest step — skipping its chain prune", vol.Source)
		return 0, false
	}
	keep := make(map[string]struct{}, len(listing.Files))
	for _, f := range listing.Files {
		keep[f.Path] = struct{}{}
	}

	// Written set: the union of everything the EARLIER steps could have
	// written for this volume. Later steps win, so a recorded size matches
	// the extraction that survived the merge. A step that did not archive
	// this volume simply has no entry; a step that did but whose index is
	// unreadable means we cannot know its writes, so the volume is skipped
	// rather than guessed at.
	type writtenEntry struct {
		isDir     bool
		isSymlink bool
		size      int64
	}
	written := make(map[string]writtenEntry)
	for i, dir := range stepDirs[:len(stepDirs)-1] {
		archive, present := archivesByStep[i][vol.Source]
		if !present {
			continue
		}
		idx, idxOK := readLocalSidecar(dir, archive, engine.IndexSuffix)
		if !idxOK {
			log.Printf("runner: chain step %s has no readable tar index for volume %s — skipping its chain prune", filepath.Base(dir), vol.Source)
			return 0, false
		}
		for _, f := range idx.Files {
			// Tar directory entries carry a trailing slash; the effective
			// listing records the same path without one. Normalise so a
			// directory the newest listing still holds is matched by the
			// keep set rather than being offered up for removal.
			rel := strings.TrimSuffix(f.Path, "/")
			written[rel] = writtenEntry{isDir: f.IsDir, isSymlink: f.IsSymlink, size: f.Size}
		}
	}
	if len(written) == 0 {
		return 0, true
	}

	// The index sidecars travel with the backup and could be tampered with.
	// All prune I/O goes through an os.Root scoped to the volume's restore
	// target: the kernel-enforced boundary rejects absolute paths, ".."
	// traversal, AND escapes through symlinked intermediate directories
	// (CWE-22), while operating on the exact index path with no
	// normalization.
	root, err := os.OpenRoot(vol.Target)
	if err != nil {
		return 0, false
	}
	defer root.Close()

	pruned := 0
	var pruneDirs []string
	for rel, we := range written {
		if rel == "" {
			continue
		}
		if _, kept := keep[rel]; kept {
			continue
		}
		if we.isDir {
			pruneDirs = append(pruneDirs, rel)
			continue
		}
		if we.isSymlink {
			// A symlink's tar header records size 0 while its Lstat size is
			// the length of its target, so the size guard below can never
			// match one. Being a symlink at the archived path is the
			// ownership evidence instead. A sidecar written before the
			// index recorded symlinks reports isSymlink false, so those
			// backups' symlinks stay unpruned as they always were.
			if info, statErr := root.Lstat(rel); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
				if err := root.Remove(rel); err == nil {
					pruned++
				}
			}
			continue
		}
		// Ownership guard: only remove a regular file whose size matches the
		// archived entry, so a same-named file the user put there themselves
		// (different size) survives. See the note on the caller about why
		// there is no mtime component here.
		info, statErr := root.Lstat(rel)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != we.size {
			continue
		}
		if err := root.Remove(rel); err == nil {
			pruned++
		}
	}
	// Directories last, deepest first, and only when empty (Remove, not
	// RemoveAll, so a directory holding anything kept is left alone).
	sort.Slice(pruneDirs, func(i, j int) bool { return len(pruneDirs[i]) > len(pruneDirs[j]) })
	for _, rel := range pruneDirs {
		if removeEmptyDirEntry(root, rel) {
			pruned++
		}
	}
	return pruned, true
}

// readLocalSidecar reads an archive's sidecar out of a staged chain step.
// The archive name recorded in a manifest carries its compression suffix, but
// the merge re-tars under the plain base, so both spellings are tried.
func readLocalSidecar(stepDir, archive, suffix string) (engine.TarIndex, bool) {
	candidates := []string{archive + suffix}
	if base := engine.TarBaseName(archive); base != archive {
		candidates = append(candidates, base+suffix)
	}
	for _, name := range candidates {
		f, err := os.Open(filepath.Join(stepDir, name)) // #nosec G304 — stepDir is a vault-controlled staging directory and name is a validated archive base
		if err != nil {
			continue
		}
		idx, readErr := engine.ReadTarIndex(f)
		_ = f.Close()
		if readErr != nil {
			continue
		}
		return idx, true
	}
	return engine.TarIndex{}, false
}

// ReadItemSidecar exposes sidecar reading for API handlers (the restore
// wizard's file picker filters merged chain contents by the listing).
func (r *Runner) ReadItemSidecar(dest db.StorageDestination, rp db.RestorePoint, itemName, suffix string) (engine.TarIndex, bool) {
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return engine.TarIndex{}, false
	}
	defer storage.CloseAdapter(adapter)
	return r.readItemSidecar(adapter, rp, itemName, suffix, "")
}

// isSidecarBase reports whether base is a valid per-item sidecar name for the
// given suffix: it must end in suffix (or suffix+".age") AND the part before
// the suffix must itself be an archive base name — every engine archive
// (data.tar[.gz|.zst], volume_N.tar[.gz|.zst], image.tar, config.tar) carries
// ".tar". This rejects unrelated files that merely end in the suffix, which
// the previous bare HasSuffix match would have accepted (issue #320 review
// feedback).
func isSidecarBase(base, suffix string) bool {
	rest, ok := strings.CutSuffix(base, suffix+".age")
	if !ok {
		rest, ok = strings.CutSuffix(base, suffix)
		if !ok {
			return false
		}
	}
	return strings.Contains(rest, ".tar")
}

// readItemSidecar reads a per-item JSON sidecar (tar index or effective
// listing) for a restore point, decrypting .age variants with the supplied
// passphrase (falling back to the configured one when empty).
func (r *Runner) readItemSidecar(adapter storage.Adapter, rp db.RestorePoint, itemName, suffix, passphrase string) (engine.TarIndex, bool) {
	itemPrefix := path.Join(rp.StoragePath, itemName)
	entries, err := adapter.List(itemPrefix)
	if err != nil {
		return engine.TarIndex{}, false
	}
	var candidate string
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		if isSidecarBase(path.Base(e.Path), suffix) {
			candidate = e.Path
			break
		}
	}
	if candidate == "" {
		return engine.TarIndex{}, false
	}
	rc, err := adapter.Read(candidate)
	if err != nil {
		return engine.TarIndex{}, false
	}
	defer rc.Close()
	var src io.Reader = rc
	if strings.HasSuffix(candidate, ".age") {
		pass := passphrase
		if pass == "" {
			pass = r.ResolvePassphrase()
		}
		if pass == "" {
			return engine.TarIndex{}, false
		}
		dec, decErr := crypto.DecryptReader(pass, rc)
		if decErr != nil {
			return engine.TarIndex{}, false
		}
		defer dec.Close()
		src = dec
	}
	idx, err := engine.ReadTarIndex(src)
	if err != nil {
		return engine.TarIndex{}, false
	}
	return idx, true
}

// loadParentListingPaths returns the item-relative path set recorded in the
// parent restore point's effective listing, so a differential/incremental
// classic folder backup can detect NEW files whose mtime predates changed_since
// (issue #320). Returns nil when no listing is available (pre-listing backups,
// or a read failure); the caller then clears changed_since to degrade to a
// full archive (see applyClassicDiffListing).
func (r *Runner) loadParentListingPaths(parentRP *db.RestorePoint, dest db.StorageDestination, itemName, passphrase string) []string {
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return nil
	}
	defer storage.CloseAdapter(adapter)

	listing, ok := r.readItemSidecar(adapter, *parentRP, itemName, engine.ListingSuffix, passphrase)
	if !ok {
		return nil
	}
	return engine.ListingPaths(listing)
}

// closeChainReader pairs a decoded reader with its underlying storage reader
// so closing the returned ReadCloser releases both.
type closeChainReader struct {
	io.Reader
	outer io.Closer
	inner io.Closer
}

func (r closeChainReader) Close() error {
	return errors.Join(r.outer.Close(), r.inner.Close())
}

// loadParentVolumeListingPaths reads the parent restore point's volumes.json
// manifest and each backed-up volume's effective-listing sidecar, returning a
// map keyed by mount source host path -> volume-relative paths. Used by classic
// container differentials/incrementals to detect NEW files whose mtime predates
// changed_since (issue #320). Resolution is all-or-nothing: nil is returned
// when ANY backed-up volume's listing is missing or unreadable (pre-listing
// backups, a partial write, or a read failure); the caller then clears
// changed_since to degrade to a full archive (see applyClassicDiffListing) —
// never a partial map that would leave the unresolved volume on mtime-only
// filtering.
func (r *Runner) loadParentVolumeListingPaths(parentRP *db.RestorePoint, dest db.StorageDestination, itemName, passphrase string) (map[string][]string, map[string]string) {
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return nil, nil
	}
	defer storage.CloseAdapter(adapter)
	return r.loadParentVolumeListingPathsWithAdapter(adapter, parentRP, itemName, passphrase)
}

func (r *Runner) loadParentVolumeListingPathsWithAdapter(adapter storage.Adapter, parentRP *db.RestorePoint, itemName, passphrase string) (map[string][]string, map[string]string) {
	itemPrefix := path.Join(parentRP.StoragePath, itemName)
	entries, err := adapter.List(itemPrefix)
	if err != nil {
		return nil, nil
	}

	// Index files by base name so the manifest's archive names resolve to
	// their listing sidecars (encrypted variants included).
	byName := make(map[string]storage.FileInfo, len(entries))
	for _, e := range entries {
		if !e.IsDir {
			byName[path.Base(e.Path)] = e
		}
	}

	resolvePass := func() string {
		if passphrase != "" {
			return passphrase
		}
		return r.ResolvePassphrase()
	}

	// openSidecar locates a file by base name (or its .age variant), opens it,
	// and decrypts it when needed. ok=false on any failure.
	openSidecar := func(name string) (io.ReadCloser, bool) {
		info, ok := byName[name]
		if !ok {
			info, ok = byName[name+".age"]
			if !ok {
				return nil, false
			}
		}
		rc, err := adapter.Read(info.Path)
		if err != nil {
			return nil, false
		}
		if !strings.HasSuffix(info.Path, ".age") {
			return rc, true
		}
		pass := resolvePass()
		if pass == "" {
			_ = rc.Close()
			return nil, false
		}
		dec, decErr := crypto.DecryptReader(pass, rc)
		if decErr != nil {
			_ = rc.Close()
			return nil, false
		}
		return closeChainReader{Reader: dec, outer: dec, inner: rc}, true
	}

	// volumes.json maps each backed-up volume's source host path to its
	// archive base name (e.g. volume_0.tar.gz). The mount source is the stable
	// correlation key — the volume_N index can shift when mounts are reordered.
	manifestRC, ok := openSidecar("volumes.json")
	if !ok {
		return nil, nil
	}
	var vols []struct {
		Source string `json:"source"`
		// ResolvedSource is the symlink-resolved path the listing's relative
		// paths are keyed to (issue #353). Absent in backups taken before it
		// was recorded; the engine then trusts the listing only for a source
		// that resolves to itself.
		ResolvedSource string `json:"resolved_source,omitempty"`
		Archive        string `json:"archive,omitempty"`
	}
	decodeErr := bounded.DecodeJSON(manifestRC, bounded.ManifestBytes, &vols)
	_ = manifestRC.Close()
	if decodeErr != nil {
		return nil, nil
	}

	out := make(map[string][]string)
	resolved := make(map[string]string)
	for _, v := range vols {
		if v.Archive == "" {
			continue
		}
		listingRC, ok := openSidecar(v.Archive + engine.ListingSuffix)
		if !ok {
			// All-or-nothing (issue #320 review follow-up): a single
			// missing listing would leave that volume on mtime-only
			// filtering in the engine — silently dropping a NEW
			// stale-mtime file. Returning nil makes the caller clear
			// changed_since and degrade to a full archive instead.
			return nil, nil
		}
		idx, err := engine.ReadTarIndex(listingRC)
		_ = listingRC.Close()
		if err != nil {
			return nil, nil
		}
		out[v.Source] = engine.ListingPaths(idx)
		if v.ResolvedSource != "" {
			resolved[v.Source] = v.ResolvedSource
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, resolved
}

// classicDiffListingType reports whether an item type participates in the
// parent-listing flow: a differential/incremental capture that needs the
// parent's effective listing to spot new files with stale mtimes, and that
// degrades to a full archive when that listing is unavailable.
func classicDiffListingType(itemType string) bool {
	switch itemType {
	case "container", "folder", "plugin":
		return true
	default:
		return false
	}
}

// applyClassicDiffListing resolves the changed_since / prev-listing settings
// for a classic (non-dedup) differential/incremental folder, container, or plugin item.
// When the parent's effective listing is available it is attached so the engine
// detects NEW files with stale mtimes (issue #320); when it is unavailable the
// changed_since gate is CLEARED so the engine degrades to a FULL archive —
// never silent mtime-only filtering, which would drop a NEW stale-mtime file
// (e.g. cp -a), the literal issue #320 data-loss class. Dedup items carry
// forward via the parent manifest in the engine and never reach this helper.
func applyClassicDiffListing(settings map[string]any, itemType string, listingPaths []string, volumeListingPaths map[string][]string, volumeResolvedSources map[string]string) {
	switch itemType {
	case "folder", "plugin":
		// A plugin's config directory is a single tree, so it uses the
		// folder's flat listing shape (issue #351).
		if listingPaths != nil {
			settings["prev_listing_paths"] = listingPaths
		} else {
			delete(settings, "changed_since")
		}
	case "container":
		if volumeListingPaths != nil {
			settings["prev_volume_listing_paths"] = volumeListingPaths
			// The resolution each listing was keyed to, so the engine can
			// prove the mount still points at the same tree (issue #353).
			// Absent for a parent taken before it was recorded, which the
			// engine treats as "trust only an unsymlinked source".
			if len(volumeResolvedSources) > 0 {
				settings["prev_volume_resolved_sources"] = volumeResolvedSources
			}
		} else {
			delete(settings, "changed_since")
		}
	}
}

// guardPanic recovers and logs a panic in a fire-and-forget worker goroutine
// so a single failing background task can never crash the daemon (issue
// #239). Use only where there is no error channel to propagate into.
func guardPanic(label string) {
	if rec := recover(); rec != nil {
		log.Printf("runner: PANIC in %s (recovered): %v", label, rec)
	}
}

// createRestoreStage makes the directory a restore downloads archives into:
// inside the restore's scratch directory when it has one (a Restore Drill
// keeps everything in its own staging, #793), otherwise in the staging
// cascade.
func (r *Runner) createRestoreStage(ctx context.Context) (string, func(), error) {
	if scratch := engine.RestoreScratch(ctx); scratch != "" {
		dir, err := os.MkdirTemp(scratch, "restore-*")
		if err != nil {
			return "", nil, err
		}
		return dir, func() {
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("runner: removing restore scratch %s: %v", dir, err)
			}
		}, nil
	}
	stageOverride, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	return tempdir.CreateRestoreDir(tempdir.StorageConfig{}, stageOverride)
}

func usesMergedRestoreChain(itemType string) bool {
	switch itemType {
	case "container", "vm":
		return true
	default:
		return false
	}
}

func (r *Runner) restoreMergedChain(ctx context.Context, chain []db.RestorePoint, itemName, itemType, destination, passphrase string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error {
	tmpDir, cleanup, err := r.createRestoreStage(ctx)
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer cleanup()

	// VM qcow2 chains must be assembled per-step then flattened with
	// qemu-img so each chain step keeps its own dirty-block deltas. For
	// non-VM items we keep the simple flat staging where each chain step
	// can safely overlay files in the same directory (folder rsync, etc.).
	if itemType == "vm" && len(chain) > 1 {
		stepDirs := make([]string, 0, len(chain))
		for i, rp := range chain {
			if !rpContainsItem(rp, itemName) {
				continue
			}
			r.runLog(reporter.RunID, runLogLevelInfo,
				fmt.Sprintf("Staging chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID),
				map[string]any{"step": i + 1, "steps": len(chain), "backup_type": rp.BackupType, "restore_point_id": rp.ID})
			log.Printf("runner: staging VM chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID)
			stepDir := filepath.Join(tmpDir, fmt.Sprintf("step_%d", i))
			if err := os.MkdirAll(stepDir, 0o755); err != nil {
				return fmt.Errorf("creating chain step dir: %w", err)
			}
			phaseStart := (i * 30) / len(chain)
			phaseEnd := ((i + 1) * 30) / len(chain)
			if err := r.stageRestorePointItem(ctx, rp, itemName, stepDir, passphrase, phaseStart, phaseEnd, reporter); err != nil {
				return fmt.Errorf("staging VM chain step %d (id=%d): %w", i+1, rp.ID, err)
			}
			stepDirs = append(stepDirs, stepDir)
		}

		if len(stepDirs) == 0 {
			return fmt.Errorf("item %q is not present in the restore chain", itemName)
		}

		r.reportRestoreProgress(reporter, 30, "Flattening VM chain")
		flattenedDir := filepath.Join(tmpDir, "flat")
		if err := flattenVMChain(ctx, stepDirs, flattenedDir); err != nil {
			return fmt.Errorf("flattening VM chain: %w", err)
		}
		return r.restoreStagedItem(ctx, chain[len(chain)-1].JobID, itemName, itemType, destination, flattenedDir, filePaths, cleanDestination, false, reporter, 40, 100)
	}

	if itemType == "container" {
		// Classic container chains must be merged, not flattened: a
		// differential/incremental step's partial volume archive would
		// otherwise overwrite the full step's complete archive in the shared
		// staging dir, dropping base files (issue #320).
		mergedDir, stepDirs, err := r.stageContainerChainMerged(ctx, chain, itemName, passphrase, reporter, tmpDir)
		if err != nil {
			return err
		}
		if err := r.restoreStagedItem(ctx, chain[len(chain)-1].JobID, itemName, itemType, destination, mergedDir, filePaths, cleanDestination, chainItemIsDigestOnly(chain, itemName), reporter, 40, 100); err != nil {
			return err
		}
		// The merge is a pure union, so a file deleted after the base full
		// comes back (issue #345). Prune what the overlay wrote but the
		// newest point's authoritative listing no longer holds. Whole-item
		// restores only — a partial file-picker restore writes nothing
		// prunable — and only when there is an earlier step to have
		// resurrected anything.
		if len(filePaths) == 0 && len(stepDirs) > 1 {
			r.pruneVouchedContainerChain(chain, itemName, stepDirs, mergedDir, destination, reporter)
		}
		return nil
	}

	stagedSteps := 0
	for i, rp := range chain {
		if !rpContainsItem(rp, itemName) {
			continue
		}
		r.runLog(reporter.RunID, runLogLevelInfo,
			fmt.Sprintf("Staging chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID),
			map[string]any{"step": i + 1, "steps": len(chain), "backup_type": rp.BackupType, "restore_point_id": rp.ID})
		log.Printf("runner: staging chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID)
		phaseStart := (i * 40) / len(chain)
		phaseEnd := ((i + 1) * 40) / len(chain)
		if err := r.stageRestorePointItem(ctx, rp, itemName, tmpDir, passphrase, phaseStart, phaseEnd, reporter); err != nil {
			return fmt.Errorf("staging chain step %d (id=%d): %w", i+1, rp.ID, err)
		}
		stagedSteps++
	}
	if stagedSteps == 0 {
		return fmt.Errorf("item %q is not present in the restore chain", itemName)
	}

	return r.restoreStagedItem(ctx, chain[len(chain)-1].JobID, itemName, itemType, destination, tmpDir, filePaths, cleanDestination, false, reporter, 40, 100)
}

// chainItemIsDigestOnly reports whether the newest step in chain that records
// an explicit container image format for itemName uses classic digest-only mode.
func chainItemIsDigestOnly(chain []db.RestorePoint, itemName string) bool {
	for i := len(chain) - 1; i >= 0; i-- {
		if !rpContainsItem(chain[i], itemName) {
			continue
		}
		if format := chain[i].ItemImageFormats()[itemName]; format != "" {
			return format == db.ImageFormatDigest
		}
	}
	return false
}

// stageContainerChainMerged stages each restore point in a classic container
// chain into its own step directory and merges the per-step volume archives
// oldest-first into a single directory that ContainerHandler.Restore can
// consume. A differential/incremental step's partial volume_N.tar must not
// overwrite the full step's complete archive, or base files would be dropped
// (issue #320).
//
// The merge stays a pure union — a file deleted after the base full is merged
// back in. pruneContainerChainResurrected removes those afterwards (issue
// #345), which is why the ordered step directories are returned alongside the
// merged one: the prune reads each step's manifest and sidecars from them.
func (r *Runner) stageContainerChainMerged(ctx context.Context, chain []db.RestorePoint, itemName, passphrase string, reporter restoreProgressReporter, tmpDir string) (string, []string, error) {
	if engine.IsIsolatedDrill(ctx) {
		ctx = withDrillContainer(ctx)
	}
	stepDirs := make([]string, 0, len(chain))
	for i, rp := range chain {
		if !rpContainsItem(rp, itemName) {
			continue
		}
		r.runLog(reporter.RunID, runLogLevelInfo,
			fmt.Sprintf("Staging chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID),
			map[string]any{"step": i + 1, "steps": len(chain), "backup_type": rp.BackupType, "restore_point_id": rp.ID})
		log.Printf("runner: staging chain step %d/%d (type=%s, id=%d)", i+1, len(chain), rp.BackupType, rp.ID)
		stepDir := filepath.Join(tmpDir, fmt.Sprintf("step_%d", i))
		if err := os.MkdirAll(stepDir, 0o755); err != nil {
			return "", nil, fmt.Errorf("creating chain step dir: %w", err)
		}
		phaseStart := (i * 40) / len(chain)
		phaseEnd := ((i + 1) * 40) / len(chain)
		if err := r.stageRestorePointItem(ctx, rp, itemName, stepDir, passphrase, phaseStart, phaseEnd, reporter); err != nil {
			return "", nil, fmt.Errorf("staging chain step %d (id=%d): %w", i+1, rp.ID, err)
		}
		if rp.ItemImageFormats()[itemName] == db.ImageFormatDigest {
			refPath := filepath.Join(stepDir, engine.ContainerImageRefFile)
			info, statErr := os.Stat(refPath)
			if statErr != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				return "", nil, fmt.Errorf("staging chain step %d (id=%d): missing required %s for digest-only container %q", i+1, rp.ID, engine.ContainerImageRefFile, itemName)
			}
		}
		stepDirs = append(stepDirs, stepDir)
	}
	if len(stepDirs) == 0 {
		return "", nil, fmt.Errorf("item %q is not present in the restore chain", itemName)
	}

	mergedDir := filepath.Join(tmpDir, "merged")
	// A Restore Drill restores a few files: merge only those, so a large
	// container chain is not unpacked whole into the drill's staging.
	var selection []string
	if engine.IsIsolatedDrill(ctx) {
		selection = engine.RestoreSelection(ctx)
	}
	if err := engine.MergeContainerChainStagingSelected(ctx, stepDirs, mergedDir, selection); err != nil {
		return "", nil, fmt.Errorf("merging container chain: %w", err)
	}
	// The step directories stay in place for the caller's prune; they live
	// under the restore temp dir and go away with it.
	return mergedDir, stepDirs, nil
}

// restoreSinglePoint restores a single restore point (without chain logic).
// For dedup restore points (manifest_id set, or item_manifests in metadata),
// the chunked restore path is taken instead of the classic stage + restore.
func (r *Runner) restoreSinglePoint(ctx context.Context, restorePoint db.RestorePoint, itemName, itemType, destination, passphrase string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error {
	if restorePoint.IsLegacy() {
		return fmt.Errorf("%w: restore point %d (%s)", ErrLegacyRestoreUnsupported, restorePoint.ID, restorePoint.LegacySource)
	}
	if isUnrepairedAppdataRestorePoint(restorePoint) {
		return fmt.Errorf("%w: restore point %d is an unrepaired AppData Backup import; repair it via guided migration first", ErrLegacyRestoreUnsupported, restorePoint.ID)
	}
	if err := checkRestorePointImageFormatSupported(restorePoint, itemName); err != nil {
		return err
	}
	manifestID, chunked, err := lookupItemManifest(restorePoint, itemName)
	if err != nil {
		return err
	}
	if chunked {
		return r.restoreSinglePointChunked(ctx, restorePoint, manifestID, itemName, itemType, destination, filePaths, cleanDestination, reporter)
	}

	tmpDir, cleanup, err := r.createRestoreStage(ctx)
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer cleanup()

	download := r.beginPhase(reporter.RunID, itemName, "download")
	readBefore := storage.DiagStatsFrom(ctx).Snapshot().BytesRead
	stageCtx := ctx
	if itemType == "container" && engine.IsIsolatedDrill(ctx) {
		stageCtx = withDrillContainer(ctx)
	}
	err = r.stageRestorePointItem(stageCtx, restorePoint, itemName, tmpDir, passphrase, 0, 40, reporter)
	download.end(err, map[string]any{"bytes_read": storage.DiagStatsFrom(ctx).Snapshot().BytesRead - readBefore})
	if err != nil {
		return err
	}

	engine.ReportDetail(ctx, itemName, engine.ProgressDetail{Phase: engine.PhaseProcessing})
	extract := r.beginPhase(reporter.RunID, itemName, "extract")
	digestOnly := itemType == "container" && restorePoint.ItemImageFormats()[itemName] == db.ImageFormatDigest
	err = r.restoreStagedItem(ctx, restorePoint.JobID, itemName, itemType, destination, tmpDir, filePaths, cleanDestination, digestOnly, reporter, 40, 100)
	tally := engine.RestoreTallyFrom(ctx)
	extract.end(err, map[string]any{"files_restored": tally.Files(), "bytes_restored": tally.Bytes()})
	return err
}

// resolveManifestID finds the selected item's manifest for callers that can
// continue without it, such as an incremental backup's carry-forward lookup.
func resolveManifestID(rp db.RestorePoint, itemName string) (dedup.ID, bool) {
	id, found, err := lookupItemManifest(rp, itemName)
	return id, found && err == nil
}

var errInvalidItemManifest = errors.New("invalid deduplicated manifest metadata for the selected item")

// lookupItemManifest treats the per-item map as authoritative whenever it is
// present. A row-level ID is also stored when a mixed Restore Point has one
// deduplicated item, so it cannot identify an item omitted by that map.
func lookupItemManifest(rp db.RestorePoint, itemName string) (dedup.ID, bool, error) {
	var metadata map[string]json.RawMessage
	if rp.Metadata != "" && json.Unmarshal([]byte(rp.Metadata), &metadata) != nil {
		if len(rp.ManifestID) != 0 {
			return dedup.ID{}, false, errInvalidItemManifest
		}
		return dedup.ID{}, false, nil
	}
	if rawMap, present := metadata["item_manifests"]; present {
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(rawMap, &entries); err != nil || entries == nil {
			return dedup.ID{}, false, errInvalidItemManifest
		}
		rawID, exists := entries[itemName]
		if !exists {
			return dedup.ID{}, false, nil
		}
		var hexID *string
		if err := json.Unmarshal(rawID, &hexID); err != nil || hexID == nil {
			return dedup.ID{}, false, errInvalidItemManifest
		}
		if *hexID == "" {
			// Some classic entries use an empty placeholder in a mixed point.
			return dedup.ID{}, false, nil
		}
		decoded, err := hex.DecodeString(*hexID)
		if err != nil || len(decoded) != len(dedup.ID{}) {
			return dedup.ID{}, false, errInvalidItemManifest
		}
		return dedup.ID(decoded), true, nil
	}
	if len(rp.ManifestID) == 0 {
		return dedup.ID{}, false, nil
	}
	if len(rp.ManifestID) != len(dedup.ID{}) {
		return dedup.ID{}, false, errInvalidItemManifest
	}
	// Older single-item points may carry only the row-level ID. When a
	// membership record is available it must identify exactly this item.
	if items, known := rp.BackedUpItems(); known {
		if _, contains := items[itemName]; len(items) != 1 || !contains {
			return dedup.ID{}, false, errInvalidItemManifest
		}
	}
	return dedup.ID(rp.ManifestID), true, nil
}

// restoreSinglePointChunked restores one item from a dedup restore point.
// It opens the dedup repo at the destination, resolves the handler (must
// implement engine.ChunkedHandler — otherwise it's a corrupted RP where a
// manifest_id was persisted for a handler that can't chunk), and invokes
// RestoreChunked. destPath is passed through to the handler so it can write
// directly to the target — no local staging required.
func (r *Runner) restoreSinglePointChunked(ctx context.Context, rp db.RestorePoint, manifestID dedup.ID, itemName, itemType, destination string, filePaths []string, cleanDestination bool, reporter restoreProgressReporter) error {
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return fmt.Errorf("getting job: %w", err)
	}
	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		return fmt.Errorf("getting storage destination: %w", err)
	}
	adapter, err := newRunAdapter(ctx, dest)
	if err != nil {
		return fmt.Errorf("creating storage adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	openRepo := r.beginPhase(reporter.RunID, itemName, "open repository")
	repo, err := r.openDedupRepoContext(ctx, adapter, dest)
	if err != nil {
		if errors.Is(err, dedup.ErrServerKeyMismatch) {
			err = fmt.Errorf("open dedup repo: %s: %w", dedup.KeyMismatchHint, err)
		} else {
			err = fmt.Errorf("open dedup repo: %w", err)
		}
		openRepo.end(err, nil)
		return err
	}
	openRepo.end(nil, nil)

	handler, err := newHandler(itemType)
	if err != nil {
		return err
	}
	chunked, ok := handler.(engine.ChunkedHandler)
	if !ok {
		return fmt.Errorf("restore: handler for %q does not support chunked restore but restore point %d has manifest_id (data corruption?)", itemType, rp.ID)
	}

	// Resolve restore destination: explicit override wins; otherwise pull
	// the original path from the job's item settings (folder items only;
	// container/plugin handlers determine their own destination internally).
	destPath := destination
	if destPath == "" && itemType == "folder" {
		if jobItems, itemsErr := r.db.GetJobItems(rp.JobID); itemsErr == nil {
			for _, ji := range jobItems {
				if ji.ItemName == itemName && ji.ItemType == "folder" {
					var s map[string]any
					if json.Unmarshal([]byte(ji.Settings), &s) == nil {
						if p, ok := s["path"].(string); ok {
							destPath = p
						}
					}
					break
				}
			}
		}
	}

	item := engine.BackupItem{
		Name: itemName,
		Type: itemType,
		Settings: map[string]any{
			"path": destPath,
		},
	}
	if destination != "" {
		item.Settings["restore_destination"] = destination
	}
	// Partial-restore include list from the file picker — RestoreChunked
	// filters manifest entries by it (whole tree when empty).
	if len(filePaths) > 0 {
		item.Settings["restore_file_paths"] = filePaths
	}
	// Replace-don't-merge (issue #321).
	item.Settings[engine.SettingCleanDestination] = cleanDestination
	// The engine re-applies the boot-drive boundary to a Flash Drive item;
	// it knows one from the preset, as a classic restore's settings carry.
	if _, isFlash, _ := r.FlashRestorePoint(rp, itemName, itemType); isFlash {
		item.Settings["preset"] = flash.Preset
	}

	admit := newBroadcastThrottle()
	progress := func(name string, pct int, msg string) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
		reporter.ItemName = name
		// Mirror engine restore milestones into the run log (folder and
		// container; the chunked restore walk's -1 per-file "restored <fp>"
		// heartbeats are dropped inside mirrorEngineMilestone) (#328 QA).
		r.mirrorEngineMilestone(reporter.RunID, itemType, name, pct, msg)
		if !admit(pct) {
			return
		}
		r.reportRestoreProgress(reporter, pct, msg)
	}

	engine.ReportDetail(ctx, itemName, engine.ProgressDetail{Phase: engine.PhaseProcessing})
	restorePhase := r.beginPhase(reporter.RunID, itemName, "restore")
	err = chunked.RestoreChunked(ctx, item, repo, manifestID, destPath, progress)
	readBytes := repo.SessionStats().ReadBytes
	storage.DiagStatsFrom(ctx).AddBytesRead(readBytes)
	tally := engine.RestoreTallyFrom(ctx)
	restorePhase.end(err, map[string]any{"bytes_read": readBytes, "files_restored": tally.Files(), "bytes_restored": tally.Bytes()})
	return err
}

func (r *Runner) stageRestorePointItem(ctx context.Context, restorePoint db.RestorePoint, itemName, tmpDir, passphrase string, phaseStart, phaseEnd int, reporter restoreProgressReporter) error {
	job, err := r.db.GetJob(restorePoint.JobID)
	if err != nil {
		return fmt.Errorf("getting job: %w", err)
	}

	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(restorePoint, job))
	if err != nil {
		return fmt.Errorf("getting storage destination: %w", err)
	}

	return r.stageRestorePointItemFrom(ctx, job, dest, restorePoint, itemName, tmpDir, passphrase, phaseStart, phaseEnd, reporter, nil)
}

func (r *Runner) stageRestorePointItemFrom(ctx context.Context, job db.Job, dest db.StorageDestination, restorePoint db.RestorePoint, itemName, tmpDir, passphrase string, phaseStart, phaseEnd int, reporter restoreProgressReporter, files []storage.FileInfo) error {
	adapter, err := newRunAdapter(ctx, dest)
	if err != nil {
		return fmt.Errorf("creating storage adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)
	stopOnCancel := context.AfterFunc(ctx, func() { storage.CloseAdapter(adapter) })
	defer stopOnCancel()

	itemStoragePath := filepath.Join(restorePoint.StoragePath, itemName)

	// Parse checksums from restore point metadata for verification.
	expectedChecksums := parseItemChecksums(restorePoint.Metadata, itemName)
	requireImageRef := restorePoint.ItemImageFormats()[itemName] == db.ImageFormatDigest

	if files == nil {
		files, err = adapter.List(itemStoragePath)
	}
	if err != nil {
		if storage.IsNotExist(err) {
			if requireImageRef {
				return fmt.Errorf("missing required %s for digest-only container %q (restore point %d)", engine.ContainerImageRefFile, itemName, restorePoint.ID)
			}
			r.reportRestoreProgress(reporter, phaseEnd, "Restore data ready")
			r.runLog(reporter.RunID, runLogLevelWarn,
				fmt.Sprintf("No restore data found for %s (restore point %d)", itemName, restorePoint.ID), nil)
			return nil
		}
		return fmt.Errorf("listing restore files: %w", err)
	}

	restoreFiles, unlisted, err := selectRestoreObjects(files, expectedChecksums)
	if err != nil {
		return fmt.Errorf("restore files for %s: %w", itemName, err)
	}
	if len(unlisted) > 0 {
		r.runLog(reporter.RunID, runLogLevelWarn,
			fmt.Sprintf("Ignored %d file(s) in the backup of %s that this backup never recorded: %s", len(unlisted), itemName, strings.Join(unlisted, ", ")), nil)
	}
	if requireImageRef {
		foundImageRef := false
		for _, fi := range restoreFiles {
			if localRestoreName(path.Base(fi.Path)) == engine.ContainerImageRefFile {
				foundImageRef = true
				break
			}
		}
		if !foundImageRef {
			return fmt.Errorf("missing required %s for digest-only container %q (restore point %d)", engine.ContainerImageRefFile, itemName, restorePoint.ID)
		}
	}

	concurrency := max(job.EffectiveUploadConcurrency(), 1)
	preDownloaded := 0
	if engine.IsIsolatedDrill(ctx) && (isDrillContainer(ctx) || looksLikeContainerRestoreFiles(restoreFiles)) {
		restoreFiles, preDownloaded, err = r.stageContainerDrillFilter(ctx, adapter, restoreFiles, tmpDir, passphrase, job.Compression, expectedChecksums, requireImageRef, concurrency)
		if err != nil {
			return err
		}
	}

	var totalBytes int64
	for _, fi := range restoreFiles {
		if fi.Size > 0 {
			totalBytes += fi.Size
		}
	}

	if len(restoreFiles) == 0 {
		r.reportRestoreProgress(reporter, phaseEnd, "Restore data ready")
		if preDownloaded == 0 {
			r.runLog(reporter.RunID, runLogLevelWarn,
				fmt.Sprintf("No restore data found for %s (restore point %d)", itemName, restorePoint.ID), nil)
		}
		return nil
	}

	r.reportRestoreProgress(reporter, phaseStart, "Preparing restore data")
	r.runLog(reporter.RunID, runLogLevelInfo,
		fmt.Sprintf("Downloading %s: %d file(s), size=%s", itemName, len(restoreFiles), format.Bytes(float64(totalBytes))),
		map[string]any{"item_name": itemName, "files": len(restoreFiles), "size_bytes": totalBytes})

	var (
		dlMu sync.Mutex
		dl   int64 // bytes downloaded across all files (for progress)
		// filesDone counts completed downloads for file-level progress (#456).
		filesDone atomic.Int64
		dlLast    time.Time // last broadcast, guarded by dlMu (rate limit, issue #256)
		sem       = make(chan struct{}, concurrency)
		wg        sync.WaitGroup
		firstErr  error
		errOnce   sync.Once
	)
	heartbeat := func(n int64) {
		r.lastProgressMu.Lock()
		r.lastProgress = time.Now()
		r.lastProgressMu.Unlock()
		// This fires per read across every concurrent download worker. Admit
		// at most one broadcast per second — the watchdog above still sees
		// every byte, so a slow remote cannot be mistaken for a stall.
		dlMu.Lock()
		dl += n
		cur := dl
		emit := time.Since(dlLast) >= time.Second
		if emit {
			dlLast = time.Now()
		}
		dlMu.Unlock()
		// A retried download part re-reads bytes, so clamp to the total; the
		// tracker keeps the reported value monotonic (#456).
		engine.ReportDetail(ctx, itemName, engine.ProgressDetail{
			Phase: engine.PhaseTransferring, BytesDone: min(cur, totalBytes), BytesTotal: totalBytes,
			FilesDone: filesDone.Load(), FilesTotal: int64(len(restoreFiles)),
		})
		if totalBytes > 0 && emit {
			r.reportRestoreProgress(reporter, scaleRestorePhaseProgress(phaseStart, phaseEnd, cur, totalBytes), "Downloading")
		}
	}

	for _, fi := range restoreFiles {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(fi storage.FileInfo) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if rec := recover(); rec != nil {
					if approvedRestoreContext(ctx) {
						errOnce.Do(func() { firstErr = errors.New("restore download worker failed") })
						return
					}
					log.Printf("runner: PANIC in download worker for %s: %v", fi.Path, rec)
					errOnce.Do(func() { firstErr = fmt.Errorf("download worker for %s panicked: %v", fi.Path, rec) })
				}
			}()
			dlStart := time.Now()
			if err := r.downloadRestoreFile(ctx, adapter, fi, tmpDir, passphrase, job.Compression, expectedChecksums, heartbeat, storage.RestorePartSize, concurrency); err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
			filesDone.Add(1)
			heartbeat(0) // reports the completed file count
			// Per-file run-log narration (issue #328 QA). Classic restore
			// downloads are few per item (archive + sidecars); the chunked
			// restore path narrates per-file via its own -1 heartbeats,
			// which mirrorEngineMilestone drops.
			dlElapsed := time.Since(dlStart)
			r.runLog(reporter.RunID, runLogLevelInfo,
				fmt.Sprintf("Downloaded %s, file=%s, size=%s, duration=%s",
					itemName, filepath.Base(fi.Path), format.Bytes(float64(fi.Size)), format.Duration(dlElapsed)),
				map[string]any{
					"item_name":        itemName,
					"file":             filepath.Base(fi.Path),
					"size_bytes":       fi.Size,
					"duration_seconds": int(dlElapsed.Seconds()),
					"duration_ms":      dlElapsed.Milliseconds(),
				})
		}(fi)
	}
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	r.reportRestoreProgress(reporter, phaseEnd, "Restore data ready")
	r.runLog(reporter.RunID, runLogLevelInfo,
		fmt.Sprintf("Restore data ready for %s: %d file(s)", itemName, len(restoreFiles)),
		map[string]any{"item_name": itemName, "files": len(restoreFiles)})

	return nil
}

// downloadRestoreFile fetches one stored object into tmpDir, choosing the
// parallel-range path for plain large objects and the sequential resumable path
// otherwise, then verifies the checksum when one is recorded.
//
// partSize and concurrency are passed explicitly so tests can exercise the
// parallel path without large allocations; production callers use
// storage.RestorePartSize and job.EffectiveUploadConcurrency().
func (r *Runner) downloadRestoreFile(ctx context.Context, adapter storage.Adapter, fi storage.FileInfo, tmpDir, passphrase, compression string, expected map[string]string, onBytes func(int64), partSize int64, concurrency int) error {
	storageName := filepath.Base(fi.Path)
	encrypted := strings.HasSuffix(storageName, ".age") && passphrase != ""

	if !encrypted && fi.Size >= 2*partSize && !r.objectIsCompressed(adapter, fi.Path) {
		return r.downloadParallelPlain(ctx, adapter, fi, tmpDir, expected, onBytes, partSize, concurrency)
	}
	return r.downloadSequentialResumable(ctx, adapter, fi, tmpDir, passphrase, compression, expected, onBytes)
}

// objectIsCompressed peeks the first 4 bytes to detect gzip/zstd transport
// compression — the same content-based test decompressStoredReader uses via
// looksCompressed. On any peek error it conservatively returns true (forcing
// the safe sequential path).
//
// It takes no context: the ReadRange call is not cancellable directly. To
// unblock a stuck peek on cancellation it relies on the caller having installed
// context.AfterFunc(ctx, func() { storage.CloseAdapter(adapter) }) — closing the
// adapter aborts the in-flight ReadRange. stageRestorePointItem (the only
// caller) installs that hook, so callers needing cancellation must do the same.
func (r *Runner) objectIsCompressed(adapter storage.Adapter, path string) bool {
	rc, err := adapter.ReadRange(path, 0, 4)
	if err != nil {
		return true // conservative: use sequential path
	}
	defer rc.Close()
	head := make([]byte, 4)
	n, _ := io.ReadFull(rc, head)
	return looksCompressed(head[:n])
}

// downloadParallelPlain assembles a plain (unencrypted, uncompressed) object
// via concurrent ranged GETs, then verifies the whole-file SHA-256 against the
// stored checksum when one is present.
func (r *Runner) downloadParallelPlain(ctx context.Context, adapter storage.Adapter, fi storage.FileInfo, tmpDir string, expected map[string]string, onBytes func(int64), partSize int64, concurrency int) error {
	storageName := filepath.Base(fi.Path)
	localPath := filepath.Join(tmpDir, storageName)
	out, err := os.Create(localPath) // #nosec G304 — tmpDir is vault-controlled
	if err != nil {
		return fmt.Errorf("creating local file %s: %w", localPath, err)
	}
	if err := storage.ParallelRangeDownload(ctx, adapter, fi.Path, out, fi.Size, partSize, concurrency, onBytes); err != nil {
		_ = out.Close()
		// The partial file is left in tmpDir on purpose: the caller's deferred
		// cleanup (RemoveAll on tmpDir) reclaims it, so no explicit remove here.
		return fmt.Errorf("downloading %s: %w", fi.Path, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", localPath, err)
	}
	if want, ok := expected[storageName]; ok {
		got, hashErr := sha256File(localPath)
		if hashErr != nil {
			return fmt.Errorf("verifying %s: %w", storageName, hashErr)
		}
		if got != want {
			return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", storageName, want, got)
		}
	}
	return nil
}

// downloadSequentialResumable streams a (possibly encrypted/compressed) object
// through the resumable reader and the decrypt→decompress→write pipeline,
// verifying the storage-content SHA-256 inline.
func (r *Runner) downloadSequentialResumable(ctx context.Context, adapter storage.Adapter, fi storage.FileInfo, tmpDir, passphrase, compression string, expected map[string]string, onBytes func(int64)) error {
	reader := storage.NewResumableReader(ctx, adapter, fi.Path, fi.Size, storage.DefaultRetryPolicy)
	defer reader.Close()

	storageHasher := sha256.New()
	hashingReader := io.TeeReader(&countingReader{reader: reader, onRead: onBytes}, storageHasher)

	dataReader := hashingReader
	localName := filepath.Base(fi.Path)
	if strings.HasSuffix(localName, ".age") && passphrase != "" {
		decrypted, decErr := crypto.DecryptReader(passphrase, hashingReader)
		if decErr != nil {
			return fmt.Errorf("decrypting %s: %w", fi.Path, decErr)
		}
		dataReader = decrypted
		localName = strings.TrimSuffix(localName, ".age")
	}

	decompressed, closeDecompress, restoredName, decmpErr := decompressStoredReader(dataReader, localName, compression)
	if decmpErr != nil {
		return fmt.Errorf("decompressing %s: %w", fi.Path, decmpErr)
	}
	defer closeDecompress() //nolint:errcheck
	localName = restoredName

	localPath := filepath.Join(tmpDir, localName)
	out, err := os.Create(localPath) // #nosec G304 — tmpDir is vault-controlled
	if err != nil {
		return fmt.Errorf("creating local file %s: %w", localPath, err)
	}
	if _, copyErr := io.Copy(out, decompressed); copyErr != nil {
		_ = out.Close()
		return fmt.Errorf("downloading %s: %w", fi.Path, copyErr)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", localPath, err)
	}

	storageName := filepath.Base(fi.Path)
	if want, ok := expected[storageName]; ok {
		got := hex.EncodeToString(storageHasher.Sum(nil))
		if got != want {
			return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", storageName, want, got)
		}
	}
	return nil
}

// sha256File computes the SHA-256 of a local file by streaming it.
func sha256File(path string) (string, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (r *Runner) restoreStagedItem(ctx context.Context, jobID int64, itemName, itemType, destination, tmpDir string, filePaths []string, cleanDestination, digestOnly bool, reporter restoreProgressReporter, phaseStart, phaseEnd int) error {
	var handler engine.Handler
	var err error
	switch itemType {
	case "container":
		handler, err = engine.NewContainerHandler()
	case "vm":
		handler, err = newVMHandler()
	case "folder":
		handler, err = engine.NewFolderHandler()
	case "plugin":
		handler, err = engine.NewPluginHandler()
	case "zfs":
		handler, err = engine.NewZFSHandler()
	default:
		return fmt.Errorf("unknown item type: %s", itemType)
	}
	if err != nil {
		return fmt.Errorf("creating %s handler: %w", itemType, err)
	}

	progress := func(name string, pct int, msg string) {
		scaledPct := phaseStart + ((pct * (phaseEnd - phaseStart)) / 100)
		reporter.ItemName = name
		r.mirrorEngineMilestone(reporter.RunID, itemType, name, pct, msg)
		r.reportRestoreProgress(reporter, scaledPct, msg)
	}

	backupItem := engine.BackupItem{
		Name:     itemName,
		Type:     itemType,
		Settings: make(map[string]any),
	}

	// For folder items, load the path from job items settings.
	if itemType == "folder" {
		jobItems, itemsErr := r.db.GetJobItems(jobID)
		if itemsErr == nil {
			for _, ji := range jobItems {
				if ji.ItemName == itemName && ji.ItemType == "folder" {
					// ParsedSettings, not a raw unmarshal: a settings blob of
					// literal "null" decodes successfully into a NIL map, and
					// the destination/file-path overrides below write into it.
					// Assigning to a nil map panics.
					if s, err := ji.ParsedSettings(); err == nil {
						backupItem.Settings = s
					}
					break
				}
			}
		}
	}

	// A ZFS restore force-receives into the dataset configured on the job's
	// item; the backup's own metadata never chooses it (see zfsRestoreTarget).
	if itemType == "zfs" {
		zs, err := r.zfsRestoreSettings(jobID, itemName, destination)
		if err != nil {
			return err
		}
		maps.Copy(backupItem.Settings, zs)
	}

	// Override restore destination if specified.
	if destination != "" {
		backupItem.Settings["restore_destination"] = destination
	}

	// Per-item partial-restore filter (file picker in the restore wizard).
	// The engine handler is responsible for honouring this; non-supporting
	// handlers fall back to whole-archive restore.
	if len(filePaths) > 0 {
		backupItem.Settings["restore_file_paths"] = filePaths
	}

	// Replace-don't-merge (issue #321). Handlers that extract a directory
	// tree clear their resolved target first; the rest ignore the setting,
	// and every handler declines it for a partial restore.
	backupItem.Settings[engine.SettingCleanDestination] = cleanDestination
	if itemType == "container" && digestOnly {
		backupItem.Settings[engine.SettingContainerImageDigestOnly] = true
	}

	return handler.Restore(ctx, backupItem, tmpDir, progress)
}

// broadcast sends a JSON message to all connected WebSocket clients.
func (r *Runner) broadcast(data map[string]any) {
	if r.hub == nil {
		return
	}
	msg, err := json.Marshal(data)
	if err != nil {
		log.Printf("runner: failed to marshal broadcast: %v", err)
		return
	}
	r.hub.Broadcast(msg)
}

// broadcastProgress sends a self-superseding progress event. Unlike
// broadcast it is dropped rather than queued when the hub is saturated, so a
// browser that has stopped reading can never hold up the backup goroutine.
// Terminal and control events must keep using broadcast — losing one of
// those would leave the UI showing a finished job as still running.
func (r *Runner) broadcastProgress(data map[string]any) {
	if r.hub == nil {
		return
	}
	r.mergeProgressDetail(data)
	msg, err := json.Marshal(data)
	if err != nil {
		log.Printf("runner: failed to marshal progress broadcast: %v", err)
		return
	}
	r.hub.BroadcastLossy(msg)
}

// Broadcast sends a JSON event to every connected WebSocket client. It is
// the public entry point used by API handlers (e.g., storage / job CRUD)
// to notify the UI that derived state — health summary, 3-2-1 compliance,
// recovery plan — needs to be re-fetched.
func (r *Runner) Broadcast(data map[string]any) {
	r.broadcast(data)
}

// broadcastQueueUpdate sends the current queue state to all WebSocket clients.
func (r *Runner) broadcastQueueUpdate() {
	r.queueMu.Lock()
	q := make([]QueueEntry, len(r.queue))
	copy(q, r.queue)
	r.queueMu.Unlock()

	r.broadcast(map[string]any{
		"type":  "queue_update",
		"queue": q,
	})
}

// logActivity writes an activity log entry and broadcasts it via WebSocket
// so connected clients can update in real time.
func (r *Runner) logActivity(level, category, message, details string) {
	entry := db.ActivityLogEntry{
		Level:    level,
		Category: category,
		Message:  message,
		Details:  details,
	}
	id, _ := r.db.CreateActivityLog(entry)
	entry.ID = id
	entry.CreatedAt = time.Now()
	r.broadcast(map[string]any{
		"type": "activity",
		"entry": map[string]any{
			"id":         entry.ID,
			"level":      entry.Level,
			"category":   entry.Category,
			"message":    entry.Message,
			"details":    entry.Details,
			"created_at": entry.CreatedAt.Format(time.RFC3339),
		},
	})
}

// Notifier delivers notifications without blocking the caller.
// *notify.Dispatcher implements it.
type Notifier interface {
	Dispatch(msg notify.Message, route notify.Route)
}

// DeadMansSwitch receives per-Job Backup Run lifecycle check-ins without
// blocking the caller. *dms.Service implements it.
type DeadMansSwitch interface {
	JobStarted(jobID int64)
	JobFinished(o dms.JobOutcome)
}

// SetDeadMansSwitch installs the per-Job Dead Man's Switch. Call it during
// daemon start-up, before any run starts.
func (r *Runner) SetDeadMansSwitch(d DeadMansSwitch) { r.deadMansSwitch = d }

// reportDeadMansSwitch passes a settled Backup Run to the per-Job Dead
// Man's Switch, which decides what (if anything) to send.
func (r *Runner) reportDeadMansSwitch(job db.Job, run db.JobRun, opts runOptions, userCancelled bool) {
	if r.deadMansSwitch == nil {
		return
	}
	r.deadMansSwitch.JobFinished(dms.JobOutcome{
		JobID: job.ID, JobName: job.Name, Status: run.Status, Manual: opts.manual,
		ItemsTotal: run.ItemsTotal, ItemsDone: run.ItemsDone, ItemsFailed: run.ItemsFailed,
		RetryPending: run.RetryNextAt != nil, RetryAttempt: run.RetryAttempt, UserCancelled: userCancelled,
	})
}

// SetNotifier installs the Notification Channel dispatcher. Call it during
// daemon start-up, before any run starts.
func (r *Runner) SetNotifier(n Notifier) { r.notifier = n }

// sendNotification dispatches a Backup Run outcome to the Job's matching
// Notification Channels. The Job's Notify On policy and each channel's event
// subscriptions both have to allow it.
//
// notes are per-item explanations for the message, such as an aborted cold
// VM shutdown (#836).
func (r *Runner) sendNotification(job db.Job, status string, done, failed int, sizeBytes int64, duration time.Duration, failedNames []string, notes ...string) {
	if r.notifier == nil {
		return
	}
	msg, ok := notify.BackupMessage(notify.BackupOutcome{
		JobName: job.Name, Status: status, Done: done, Failed: failed,
		SizeBytes: sizeBytes, Duration: duration, FailedNames: failedNames, Notes: notes,
	})
	if !ok {
		return
	}
	r.notifier.Dispatch(msg, notify.Route{JobID: job.ID, NotifyOn: job.NotifyOn})
}

// sendRestoreNotification records a restore outcome in the Activity Log and
// dispatches it to the Job's matching Notification Channels.
func (r *Runner) sendRestoreNotification(jobID int64, itemName, itemType string, err error) {
	if err != nil {
		r.logActivity("error", "restore", fmt.Sprintf("Restore failed: %s", itemName),
			structuredDetails(map[string]any{
				"item_name": itemName, "item_type": itemType,
				"error": err.Error(),
			}))
	} else {
		r.logActivity("info", "restore", fmt.Sprintf("Restore completed: %s", itemName),
			structuredDetails(map[string]any{
				"item_name": itemName, "item_type": itemType,
			}))
	}
	if r.notifier != nil {
		r.notifier.Dispatch(notify.RestoreMessage(itemName, itemType, err), notify.Route{JobID: jobID})
	}
}

// logLevelForStatus maps a job run status to an activity log level.
func logLevelForStatus(status string) string {
	switch status {
	case "completed":
		return "info"
	case "partial":
		return "warning"
	case "failed":
		return "error"
	case "cancelled":
		return "warning"
	default:
		return "info"
	}
}

// resolvePassphrase returns the encryption passphrase by trying (in order):
// 1. Sealed passphrase in DB (decrypted with server key).
// 2. Legacy plaintext passphrase in DB (migration compatibility).
func (r *Runner) resolvePassphrase() string {
	return ResolvePassphraseFrom(r.db, r.serverKey)
}

// ResolvePassphraseFrom returns the configured backup passphrase: the sealed
// setting unsealed with serverKey, else the legacy plaintext setting. It
// exists for daemon components that need the passphrase without a Runner
// (the mount manager's dedup escrow fallback, #451).
func ResolvePassphraseFrom(d *db.DB, serverKey []byte) string {
	// Try sealed passphrase first.
	if sealed, _ := d.GetSetting("encryption_passphrase_sealed", docsmeta.DefaultFor("encryption_passphrase_sealed")); sealed != "" && len(serverKey) > 0 {
		passphrase, err := crypto.Unseal(serverKey, sealed)
		if err != nil {
			log.Printf("runner: failed to unseal passphrase: %v", err)
		} else {
			return passphrase
		}
	}

	// Fall back to legacy plaintext (will be cleaned up on next SetEncryption call).
	plaintext, _ := d.GetSetting("encryption_passphrase", docsmeta.DefaultFor("encryption_passphrase"))
	return plaintext
}

// ResolvePassphrase exposes the configured encryption passphrase to other
// packages that need to read encrypted artifacts (e.g. the contents API
// handler that decrypts tar index sidecars). Returns the empty string when
// no passphrase is configured.
func (r *Runner) ResolvePassphrase() string {
	return r.resolvePassphrase()
}

// writeManifest writes a manifest.json file to storage containing metadata
// about the backup run: files, checksums, encryption status, and timestamps.
// This enables out-of-band recovery without access to the database.
//
// For destinations with deduplication enabled, or classic jobs with age encryption
// enabled, the manifest body is encrypted before writing and wrapped in an
// envelope (issue #325).
//
// itemManifests carries per-item dedup manifest IDs (hex-encoded) when the
// destination has dedup enabled; pass nil/empty for non-dedup jobs. Without
// it, restoring an imported dedup backup on another instance can't resolve
// chunks because the manifest-ID linkage lives only in the local DB.
func (r *Runner) writeManifest(ctx context.Context, dest db.StorageDestination, basePath string, job db.Job, items []db.JobItem, runID int64, backupType string, itemsDone, itemsFailed int, totalSize int64, itemChecksums map[string]map[string]string, itemManifests map[string]string, timestamp string, encryptPassphrase string, extra ...manifestImageMeta) {
	// Serialize items so a future import can recreate JobItems with the
	// correct type, name, and per-item settings (e.g. folder path,
	// container exclude_paths, ZFS dataset). Without this, importing a
	// backup from a different Vault installation produces an empty job
	// with no restorable items.
	manifestItems := make([]map[string]any, 0, len(items))
	for _, it := range items {
		entry := map[string]any{
			"name": it.ItemName,
			"type": it.ItemType,
			"id":   it.ItemID,
		}
		if it.Settings != "" {
			entry["settings"] = json.RawMessage(it.Settings)
		}
		manifestItems = append(manifestItems, entry)
	}

	var imageMeta manifestImageMeta
	if len(extra) > 0 {
		imageMeta = extra[0]
	}
	manifestVersion := manifestVersionForRun(dest.DedupEnabled, imageMeta.formats)

	manifest := map[string]any{
		"version":                     manifestVersion,
		"job_name":                    job.Name,
		"job_id":                      job.ID,
		"run_id":                      runID,
		"backup_type":                 backupType,
		"backup_type_chain":           job.BackupTypeChain,
		"encryption":                  job.Encryption,
		"compression":                 job.Compression,
		"retention_count":             job.RetentionCount,
		"retention_days":              job.RetentionDays,
		"container_mode":              job.ContainerMode,
		"container_image_digest_only": job.ContainerImageDigestOnly,
		"vm_mode":                     job.VMMode,
		"notify_on":                   job.NotifyOn,
		"verify_backup":               job.VerifyBackup,
		"items":                       manifestItems,
		"items_done":                  itemsDone,
		"items_failed":                itemsFailed,
		"size_bytes":                  totalSize,
		"verified":                    job.VerifyBackup,
		"timestamp":                   timestamp,
		"created_at":                  time.Now().UTC().Format(time.RFC3339),
	}
	if len(itemChecksums) > 0 {
		manifest["checksums"] = itemChecksums
	}
	if len(itemManifests) > 0 {
		manifest["item_manifests"] = itemManifests
	}
	if !dest.DedupEnabled {
		if len(imageMeta.formats) > 0 {
			manifest["item_image_formats"] = imageMeta.formats
		}
		if len(imageMeta.digests) > 0 {
			manifest["item_image_digests"] = imageMeta.digests
		}
	}
	if backupType != "full" && imageMeta.parentStoragePath != "" && (!dest.DedupEnabled || manifestHasClassicItems(items, itemManifests)) {
		manifest["parent_storage_path"] = imageMeta.parentStoragePath
	}

	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		log.Printf("runner: failed to marshal manifest: %v", err)
		return
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		log.Printf("runner: failed to create adapter for manifest: %v", err)
		return
	}
	defer storage.CloseAdapter(adapter)
	// Closing the adapter on cancellation aborts an in-flight write so a
	// timed-out finalization step's goroutine exits instead of leaking.
	stopOnCancel := context.AfterFunc(ctx, func() { storage.CloseAdapter(adapter) })
	defer stopOnCancel()

	payloadToWrite := data
	if dest.DedupEnabled {
		repo, err := r.openDedupRepoContext(ctx, adapter, dest)
		if err != nil {
			log.Printf("runner: failed to open dedup repo to encrypt manifest: %v", err)
			return
		}
		ciphertext, err := repo.EncryptManifest(data)
		if err != nil {
			log.Printf("runner: failed to encrypt dedup manifest: %v", err)
			return
		}
		envBytes, err := encodeManifestEnvelope("dedup", "aes-256-gcm", ciphertext)
		if err != nil {
			log.Printf("runner: failed to encode dedup manifest envelope: %v", err)
			return
		}
		payloadToWrite = envBytes
	} else if job.Encryption == "age" && encryptPassphrase != "" {
		encReader, err := crypto.EncryptReader(encryptPassphrase, bytes.NewReader(data))
		if err != nil {
			log.Printf("runner: failed to start age encryption for manifest: %v", err)
			return
		}
		ciphertext, err := io.ReadAll(encReader)
		_ = encReader.Close()
		if err != nil {
			log.Printf("runner: failed to encrypt age manifest: %v", err)
			return
		}
		envBytes, err := encodeManifestEnvelope("age", "age", ciphertext)
		if err != nil {
			log.Printf("runner: failed to encode age manifest envelope: %v", err)
			return
		}
		payloadToWrite = envBytes
	}

	manifestPath := filepath.Join(basePath, "manifest.json")
	if err := adapter.Write(manifestPath, bytes.NewReader(payloadToWrite)); err != nil {
		log.Printf("runner: failed to write manifest to %s: %v", manifestPath, err)
	}
}

// enforceRetentionLTR deletes restore points that are not protected by the
// long-term retention policy. Chain-ancestor protection mirrors the
// classic enforceRetention path: any parent restore point still required by
// a kept incremental/differential survives the sweep.
func (r *Runner) enforceRetentionLTR(ctx context.Context, dest db.StorageDestination, jobID int64, policy LTRPolicy) {
	if dest.IsReadOnlyLegacy() {
		log.Printf("runner: skipping LTR retention for read-only legacy destination %d (%q)", dest.ID, dest.Name)
		return
	}
	if job, err := r.db.GetJob(jobID); err == nil && job.IsLegacyHistory() {
		log.Printf("runner: skipping LTR retention for legacy history job %d (%q)", job.ID, job.Name)
		return
	}

	var (
		allRestorePoints []db.RestorePoint
		err              error
	)
	if dest.ID > 0 {
		allRestorePoints, err = r.db.ListRestorePointsForDest(ctx, jobID, dest.ID)
	} else {
		allRestorePoints, err = r.db.ListRestorePoints(jobID)
	}
	if err != nil {
		log.Printf("runner: failed to list restore points for job %d dest %d: %v", jobID, dest.ID, err)
		return
	}

	protected := ltrProtectedRestorePointIDs(allRestorePoints, policy, time.Local)
	log.Printf("runner: LTR retention for job %d dest %d (%q): keeping %d of %d restore points (policy: latest=%d, daily=%d, weekly=%d, monthly=%d, yearly=%d)",
		jobID, dest.ID, dest.Name, len(protected), len(allRestorePoints),
		policy.KeepLatest, policy.KeepDaily, policy.KeepWeekly, policy.KeepMonthly, policy.KeepYearly)
	r.deleteExpiredRestorePoints(ctx, dest, jobID, "LTR retention", allRestorePoints, protected)
}

// enforceRetention deletes old restore points and their storage files.
// It handles both count-based and time-based (days) retention. Count-based
// retention runs first, then time-based cleanup removes any remaining
// restore points older than the specified days.
func (r *Runner) enforceRetention(ctx context.Context, dest db.StorageDestination, jobID int64, keepCount, keepDays int) {
	if dest.IsReadOnlyLegacy() {
		log.Printf("runner: skipping retention for read-only legacy destination %d (%q)", dest.ID, dest.Name)
		return
	}
	if job, err := r.db.GetJob(jobID); err == nil && job.IsLegacyHistory() {
		log.Printf("runner: skipping retention for legacy history job %d (%q)", job.ID, job.Name)
		return
	}

	var (
		allRestorePoints []db.RestorePoint
		err              error
	)
	if dest.ID > 0 {
		allRestorePoints, err = r.db.ListRestorePointsForDest(ctx, jobID, dest.ID)
	} else {
		allRestorePoints, err = r.db.ListRestorePoints(jobID)
	}
	if err != nil {
		log.Printf("runner: failed to list restore points for job %d dest %d: %v", jobID, dest.ID, err)
		return
	}

	protected := protectedRestorePointIDs(allRestorePoints, keepCount, keepDays, time.Now())
	r.deleteExpiredRestorePoints(ctx, dest, jobID, "retention", allRestorePoints, protected)
}

// deleteExpiredRestorePoints removes every non-legacy Restore Point outside
// protected under the Destination's exclusive maintenance lock (#850). When a
// Restore Drill, import or replication sync holds the Destination, the sweep is
// deferred to the next run rather than stalling the Backup Run or deleting a
// point mid-drill.
func (r *Runner) deleteExpiredRestorePoints(ctx context.Context, dest db.StorageDestination, jobID int64, label string, allRestorePoints []db.RestorePoint, protected map[int64]struct{}) {
	var expired []db.RestorePoint
	for _, rp := range allRestorePoints {
		if _, ok := protected[rp.ID]; ok || rp.IsLegacy() {
			continue
		}
		expired = append(expired, rp)
	}
	if len(expired) == 0 {
		return
	}

	releaseDest, claimed := maintlock.TryExclusiveDestination(r.db, dest.ID)
	if !claimed {
		log.Printf("runner: deferring %s sweep for job %d on destination %d (%q): destination is held by another operation (%d restore point(s) left for next sweep)",
			label, jobID, dest.ID, dest.Name, len(expired))
		return
	}
	defer releaseDest()

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		log.Printf("runner: failed to create adapter for %s cleanup: %v", label, err)
	}
	defer storage.CloseAdapter(adapter)
	stopOnCancel := context.AfterFunc(ctx, func() { storage.CloseAdapter(adapter) })
	defer stopOnCancel()

	for _, rp := range expired {
		if ctx.Err() != nil {
			log.Printf("runner: %s sweep for job %d cancelled; remaining restore points untouched until the next run", label, jobID)
			return
		}
		// Best-effort cleanup of libvirt checkpoints associated with VM
		// items in this restore point. Failures are logged and ignored
		// so retention continues to delete storage and the DB row.
		r.deleteVMCheckpointsForRP(rp)
		if adapter != nil && rp.StoragePath != "" {
			_ = r.deleteJobRestorePointDir(adapter, dest.ID, jobID, rp.StoragePath) // best-effort; errors are logged inside
		}
		if err := r.db.DeleteRestorePoint(rp.ID); err != nil {
			log.Printf("runner: failed to delete restore point %d for job %d: %v", rp.ID, jobID, err)
		}
	}
}

// deleteVMCheckpointsForRP removes any libvirt checkpoints recorded in the
// given restore point's metadata. It is safe to call for non-VM restore
// points and on systems without libvirt — both result in no-ops.
func (r *Runner) deleteVMCheckpointsForRP(rp db.RestorePoint) {
	if rp.Metadata == "" {
		return
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		return
	}
	raw, ok := meta["vm_checkpoints"].(map[string]any)
	if !ok || len(raw) == 0 {
		return
	}
	handler, err := engine.NewVMHandler()
	if err != nil {
		log.Printf("runner: skipping VM checkpoint cleanup for RP %d: %v", rp.ID, err)
		return
	}
	defer handler.Close()
	for domainName, v := range raw {
		cp, _ := v.(string)
		if cp == "" {
			continue
		}
		if err := handler.DeleteCheckpoint(domainName, cp); err != nil {
			log.Printf("runner: failed to delete checkpoint %s for VM %s (RP %d): %v", cp, domainName, rp.ID, err)
		}
	}
}

// DeleteStorageDir recursively deletes all files under a storage path prefix,
// then removes the directory itself. It returns a joined error describing every
// list/delete operation that failed (nil when the subtree was removed cleanly)
// so callers that report completion status — e.g. the async cleanup goroutines
// — can tell success from partial failure rather than always claiming success.
// Errors are also logged for operators tailing the daemon log.
func (r *Runner) DeleteStorageDir(adapter storage.Adapter, prefix string) error {
	// Never recurse from the destination root or from a path that escapes
	// it: "", ".", "/" and ".." would sweep the whole destination (#514).
	if _, err := safepath.NormalizeRelative(prefix, false); err != nil {
		log.Printf("runner: refusing recursive delete of %q: %v", prefix, err)
		return fmt.Errorf("%w: %q: %w", ErrCleanupRefused, prefix, err)
	}
	files, err := adapter.List(prefix)
	if err != nil {
		// A directory that no longer exists is already clean — nothing to
		// delete. Treating this as a hard failure made job/restore-point
		// cleanup report "files may remain on storage" when a path had been
		// removed already or never existed (e.g. WebDAV PROPFIND 404). (#143)
		if storage.IsNotExist(err) {
			return nil
		}
		log.Printf("runner: failed to list storage dir %s for cleanup: %v", prefix, err)
		return fmt.Errorf("list %s: %w", prefix, err)
	}

	var errs []error
	for _, fi := range files {
		if fi.IsDir {
			if e := r.DeleteStorageDir(adapter, fi.Path); e != nil {
				errs = append(errs, e)
			}
			continue
		}
		// A file or directory already gone is deleted as far as cleanup is
		// concerned: another cleanup, such as the job's own, may have got
		// there first (#603).
		if e := adapter.Delete(fi.Path); e != nil && !storage.IsNotExist(e) {
			log.Printf("runner: failed to delete storage file %s: %v", fi.Path, e)
			errs = append(errs, fmt.Errorf("delete %s: %w", fi.Path, e))
		}
	}

	// Remove the now-empty directory itself.
	if e := adapter.Delete(prefix); e != nil && !storage.IsNotExist(e) {
		log.Printf("runner: failed to remove storage directory %s: %v", prefix, e)
		errs = append(errs, fmt.Errorf("delete %s: %w", prefix, e))
	}
	r.sweepEmptyParents(adapter, prefix, "")
	return errors.Join(errs...)
}

// sweepEmptyParents removes now-empty directories from start's parent upward,
// stopping at root or the first non-empty directory. No-op for adapters that do
// not implement the optional dir-removal interface (object stores, WebDAV).
func (r *Runner) sweepEmptyParents(adapter storage.Adapter, start, root string) {
	dr, ok := adapter.(interface{ RemoveEmptyDir(string) error })
	if !ok {
		return
	}
	dir := path.Dir(start)
	for dir != "" && dir != "." && dir != "/" && dir != root {
		if err := dr.RemoveEmptyDir(dir); err != nil {
			return // non-empty or unsupported: stop walking up
		}
		dir = path.Dir(dir)
	}
}

// CleanupJobStorage deletes all backup files on storage for the given job.
// It fetches all restore points, removes their storage directories, then
// removes the top-level job directory (<job_name>/).
func (r *Runner) CleanupJobStorage(jobID int64) error {
	job, err := r.db.GetJob(jobID)
	if err != nil {
		return fmt.Errorf("getting job %d: %w", jobID, err)
	}
	if job.IsLegacyHistory() {
		return fmt.Errorf("%w: legacy history job %q storage is read-only", ErrCleanupRefused, job.Name)
	}

	rps, err := r.db.ListRestorePoints(jobID)
	if err != nil {
		return fmt.Errorf("listing restore points for job %d: %w", jobID, err)
	}
	pathsByDest := make(map[int64][]string)
	destOrder := make([]int64, 0, 1+len(job.SecondaryDestinations))
	addDest := func(destID int64) {
		if destID <= 0 {
			return
		}
		if _, seen := pathsByDest[destID]; !seen {
			pathsByDest[destID] = nil
			destOrder = append(destOrder, destID)
		}
	}
	addDest(job.StorageDestID)
	for _, sd := range job.SecondaryDestinations {
		addDest(sd.StorageDestID)
	}
	for _, rp := range rps {
		effDest := db.EffectiveStorageDestID(rp, job)
		addDest(effDest)
		if rp.StoragePath != "" && effDest > 0 {
			pathsByDest[effDest] = append(pathsByDest[effDest], rp.StoragePath)
		}
	}
	if len(destOrder) == 0 {
		return fmt.Errorf("getting storage destination for job %d: %w", jobID, db.ErrNotFound)
	}
	for _, destID := range destOrder {
		dest, dErr := r.db.GetStorageDestination(destID)
		if dErr != nil {
			return fmt.Errorf("getting storage destination %d for job %d: %w", destID, jobID, dErr)
		}
		if dest.IsReadOnlyLegacy() {
			return fmt.Errorf("%w: read-only legacy destination %q cannot be cleaned", ErrCleanupRefused, dest.Name)
		}
		adapter, aErr := storage.NewAdapter(dest.Type, dest.Config)
		if aErr != nil {
			return fmt.Errorf("creating storage adapter for destination %d: %w", destID, aErr)
		}
		for _, p := range pathsByDest[destID] {
			_ = r.deleteJobRestorePointDir(adapter, dest.ID, jobID, p) // best-effort; errors are logged inside
		}
		// Sweep the job directory for managed run folders the rows missed. Only
		// directories holding a manifest.json are deleted, so foreign content in
		// a directory that shares the job's name survives (#514).
		_ = r.sweepManagedRunDirs(adapter, dest, jobID, job.Name) // best-effort
		storage.CloseAdapter(adapter)
	}
	return nil
}

// CleanupJobStorageAsync deletes a job's backup files on remote storage in a
// background goroutine, then broadcasts a job_cleanup_complete (or
// job_cleanup_failed) WebSocket event. Cleanup of a large backup on a slow
// remote (e.g. ~30 GB on a Hetzner Storage Box) can take far longer than an
// HTTP client is willing to wait, which previously surfaced as a spurious
// "daemon unavailable" error even though the server eventually returned 204
// (issue #111). The caller deletes the DB row first and passes the details
// here because the job (and its restore points) are gone by the time this runs.
func (r *Runner) CleanupJobStorageAsync(jobID int64, jobName string, dest db.StorageDestination, storagePaths []string) {
	if dest.IsReadOnlyLegacy() {
		log.Printf("runner: refusing async job cleanup for read-only legacy destination %d (%q)", dest.ID, dest.Name)
		return
	}
	entry := QueueEntry{
		ID:       newQueueID(),
		JobID:    jobID,
		JobName:  jobName,
		Kind:     QueueKindDelete,
		Status:   QueueStatusRunning,
		QueuedAt: time.Now().Format(time.RFC3339),
	}
	r.queueMu.Lock()
	r.queue = append(r.queue, entry)
	r.queueMu.Unlock()
	r.broadcastQueueUpdate()

	r.backgroundWork.Go(func() {
		defer func() {
			r.queueMu.Lock()
			for i, e := range r.queue {
				if e.ID == entry.ID {
					r.queue = append(r.queue[:i], r.queue[i+1:]...)
					break
				}
			}
			r.queueMu.Unlock()
			r.broadcastQueueUpdate()
		}()

		// A cleanup panic must stay observable: the job row is already gone,
		// so a silent partial sweep would orphan remote data with no record.
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("runner: PANIC in async job storage cleanup for job %d (recovered): %v", jobID, rec)
				r.logActivity("error", "cleanup", fmt.Sprintf("Backup file cleanup for deleted job %q crashed — files may remain on storage", jobName),
					structuredDetails(map[string]any{"job_id": jobID, "panic": fmt.Sprint(rec), "storage_paths": storagePaths}))
				r.broadcast(map[string]any{
					"type": "job_cleanup_failed", "job_id": jobID, "job_name": jobName,
					"error": fmt.Sprintf("cleanup panicked: %v — some backup files may remain on storage", rec),
				})
			}
		}()
		adapter, err := storage.NewAdapter(dest.Type, dest.Config)
		if err != nil {
			log.Printf("runner: async cleanup for job %d: creating storage adapter: %v", jobID, err)
			r.broadcast(map[string]any{
				"type": "job_cleanup_failed", "job_id": jobID, "job_name": jobName, "error": err.Error(),
			})
			return
		}
		defer storage.CloseAdapter(adapter)

		// The recorded restore-point paths are authoritative backup data; a
		// failure to delete any of them is a real cleanup failure.
		var errs []error
		for _, p := range storagePaths {
			if p != "" {
				if e := r.deleteJobRestorePointDir(adapter, dest.ID, jobID, p); e != nil {
					errs = append(errs, e)
				}
			}
		}
		// Sweep the job directory for managed run folders the recorded paths
		// missed. Only directories holding a manifest.json are deleted, so
		// foreign content in a directory that shares the job's name survives
		// (#514). A missing job directory is not an error (the sweep returns
		// nil for it); any other failure leaves Vault data behind and is
		// reported.
		if e := r.sweepManagedRunDirs(adapter, dest, jobID, jobName); e != nil {
			errs = append(errs, e)
		}

		// Dedup destinations keep backup data in a shared content-addressed
		// repo (_vault/), so deleting a job's manifests above leaves its chunks
		// behind. Reclaim them: if this was the last job on the destination the
		// whole repo is orphaned and removed outright; otherwise run GC to free
		// only the chunks no longer referenced by a surviving job. (issue #143)
		if dest.DedupEnabled {
			r.reclaimDedupAfterJobDelete(adapter, jobID, dest, &errs)
		}

		if err := errors.Join(errs...); err != nil {
			log.Printf("runner: async cleanup for job %d (%q) failed: %v", jobID, jobName, err)
			// Activity log makes the failure durably visible: cleanup can finish
			// minutes after the delete request, when no page may be listening.
			r.logActivity("error", "system",
				fmt.Sprintf("Failed to delete backup files for deleted job %q — files may remain on storage", jobName),
				err.Error())
			r.broadcast(map[string]any{
				"type": "job_cleanup_failed", "job_id": jobID, "job_name": jobName, "error": err.Error(),
			})
			return
		}

		log.Printf("runner: async cleanup for job %d (%q) complete", jobID, jobName)
		r.broadcast(map[string]any{
			"type": "job_cleanup_complete", "job_id": jobID, "job_name": jobName,
		})
	})
}

// reclaimDedupAfterJobDelete frees dedup data left behind by a just-deleted
// job. The job row and its restore points are already gone, so:
//   - if no jobs reference the destination anymore, the entire _vault repo is
//     orphaned: remove it and clear the destination's dedup index rows so a
//     future backup re-initialises cleanly;
//   - otherwise other jobs still share the repo, so run GC to reclaim only the
//     chunks no longer referenced by a surviving restore point.
//
// Repo-removal errors are appended to errs (genuine cleanup failures); GC
// reports its own outcome via the dedup_gc_complete broadcast and the log.
func (r *Runner) reclaimDedupAfterJobDelete(adapter storage.Adapter, jobID int64, dest db.StorageDestination, errs *[]error) {
	// Hold the destination from the count through the removal, or an import
	// finishing in between would lose its data to a stale count.
	release, claimed := maintlock.TryExclusiveDestination(r.db, dest.ID)
	if !claimed {
		*errs = append(*errs, fmt.Errorf("dedup repository left in place: %w", errDestinationAdopting))
		return
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	remainingJobs, err := r.db.CountAllJobsByStorageDestID(dest.ID)
	if err != nil {
		log.Printf("runner: dedup cleanup: counting jobs for dest %d: %v", dest.ID, err)
		return
	}
	remainingRPs, err := r.db.CountRestorePointsByStorageDestID(dest.ID)
	if err != nil {
		log.Printf("runner: dedup cleanup: counting restore points for dest %d: %v", dest.ID, err)
		return
	}
	if remainingJobs > 0 || remainingRPs > 0 {
		// Other jobs or preserved Restore Points (e.g. from a detached
		// Secondary Destination) still reference this repo — reclaim only
		// orphaned chunks. GC claims the destination itself.
		release()
		release = nil
		r.RunDedupGC(dest, fmt.Sprintf("job-delete-%d", jobID))
		return
	}
	// Last dedup job on this destination — the repo is orphaned. Delete ONLY
	// the dedup-owned subpaths, never the _vault root: the runner's database
	// backups (vault.db.<timestamp> + vault.db.latest) share that directory,
	// and removing the root destroyed the daemon's own disaster-recovery
	// copies on this destination (issue #183).
	*errs = append(*errs, r.removeDedupRepoFiles(adapter)...)
	// Surface a failure to clear the dedup index too: leaving stale pack/chunk
	// rows behind would corrupt the repo re-init on the next backup, so it must
	// not fail silently.
	if e := r.db.DeleteDedupState(dest.ID); e != nil {
		*errs = append(*errs, fmt.Errorf("clear dedup index state: %w", e))
	}
}

// CleanupRestorePointStorageAsync deletes a single restore point's files on
// remote storage in a background goroutine, mirroring CleanupJobStorageAsync.
// Deleting a large restore point on a slow remote suffers the same HTTP-timeout
// problem as job deletion (issue #111), so the caller removes the DB row first
// and the remote sweep happens here.
func (r *Runner) CleanupRestorePointStorageAsync(jobID, rpID int64, dest db.StorageDestination, storagePath string) {
	if dest.IsReadOnlyLegacy() {
		log.Printf("runner: refusing async restore point cleanup for read-only legacy destination %d (%q)", dest.ID, dest.Name)
		return
	}
	jobName := fmt.Sprintf("Job #%d", jobID)
	if job, err := r.db.GetJob(jobID); err == nil {
		if job.IsLegacyHistory() {
			log.Printf("runner: refusing async restore point cleanup for legacy history job %d (%q)", job.ID, job.Name)
			return
		}
		if job.Name != "" {
			jobName = job.Name
		}
	}
	entry := QueueEntry{
		ID:       newQueueID(),
		JobID:    jobID,
		JobName:  jobName,
		Kind:     QueueKindDelete,
		Status:   QueueStatusRunning,
		QueuedAt: time.Now().Format(time.RFC3339),
	}
	r.queueMu.Lock()
	r.queue = append(r.queue, entry)
	r.queueMu.Unlock()
	r.broadcastQueueUpdate()

	r.backgroundWork.Go(func() {
		defer func() {
			r.queueMu.Lock()
			for i, e := range r.queue {
				if e.ID == entry.ID {
					r.queue = append(r.queue[:i], r.queue[i+1:]...)
					break
				}
			}
			r.queueMu.Unlock()
			r.broadcastQueueUpdate()
		}()

		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("runner: PANIC in async restore point cleanup for rp %d (recovered): %v", rpID, rec)
				r.logActivity("error", "cleanup", fmt.Sprintf("Backup file cleanup for deleted restore point %d crashed — files may remain on storage", rpID),
					structuredDetails(map[string]any{"job_id": jobID, "restore_point_id": rpID, "panic": fmt.Sprint(rec), "storage_path": storagePath}))
				r.broadcast(map[string]any{
					"type": "restore_point_cleanup_failed", "job_id": jobID, "restore_point_id": rpID,
					"error": fmt.Sprintf("cleanup panicked: %v — some backup files may remain on storage", rec),
				})
			}
		}()
		adapter, err := storage.NewAdapter(dest.Type, dest.Config)
		if err != nil {
			log.Printf("runner: async cleanup for restore point %d: creating storage adapter: %v", rpID, err)
			r.broadcast(map[string]any{
				"type": "restore_point_cleanup_failed", "job_id": jobID, "restore_point_id": rpID, "error": err.Error(),
			})
			return
		}
		defer storage.CloseAdapter(adapter)

		if storagePath != "" {
			if e := r.deleteJobRestorePointDir(adapter, dest.ID, jobID, storagePath); e != nil {
				log.Printf("runner: async cleanup for restore point %d failed: %v", rpID, e)
				r.logActivity("error", "system",
					fmt.Sprintf("Failed to delete backup files for deleted restore point %d — files may remain on storage", rpID),
					e.Error())
				r.broadcast(map[string]any{
					"type": "restore_point_cleanup_failed", "job_id": jobID, "restore_point_id": rpID, "error": e.Error(),
				})
				return
			}
		}

		log.Printf("runner: async cleanup for restore point %d complete", rpID)
		r.broadcast(map[string]any{
			"type": "restore_point_cleanup_complete", "job_id": jobID, "restore_point_id": rpID,
		})
	})
}

// CleanupStorageDestination deletes Vault's backup files from a storage
// destination. It removes only data Vault can prove it owns (#514): the
// restore point paths recorded for jobs on this destination, run directories
// that contain a manifest.json, and the dedup repository. Unrelated files and
// directories, and the _vault database backups, are left in place.
//
// It returns an error wrapping ErrCleanupUnavailable when nothing could be
// attempted (the adapter cannot be built or the root cannot be listed), and
// a joined error describing every refusal or failed delete
// otherwise (nil when the cleanup was complete).
func (r *Runner) CleanupStorageDestination(dest db.StorageDestination) error {
	if dest.IsReadOnlyLegacy() {
		return fmt.Errorf("%w: read-only legacy storage destination %q cannot have its files deleted", ErrCleanupUnavailable, dest.Name)
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return fmt.Errorf("%w: creating storage adapter: %w", ErrCleanupUnavailable, err)
	}
	defer storage.CloseAdapter(adapter)

	// Probe the destination before deleting anything: if its root cannot be
	// listed, the cleanup is unavailable rather than partial, so the caller
	// keeps the record and the user can choose "Keep backup files".
	// List the root with an empty prefix: every adapter accepts it, while
	// S3 rejects "." as a key segment.
	topEntries, err := adapter.List("")
	if err != nil && !storage.IsNotExist(err) {
		return fmt.Errorf("%w: list destination root: %w", ErrCleanupUnavailable, err)
	}

	release, claimed := maintlock.TryExclusiveDestination(r.db, dest.ID)
	if !claimed {
		return fmt.Errorf("%w: %w", ErrCleanupUnavailable, errDestinationAdopting)
	}
	defer release()

	var errs []error

	// 1. Restore points the database records for jobs on this destination.
	jobs, err := r.db.ListJobs()
	if err != nil {
		errs = append(errs, fmt.Errorf("list jobs: %w", err))
	}
	for _, job := range jobs {
		if job.IsLegacyHistory() {
			continue
		}
		rps, err := r.db.ListRestorePoints(job.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list restore points for job %d: %w", job.ID, err))
			continue
		}
		for _, rp := range rps {
			if db.EffectiveStorageDestID(rp, job) != dest.ID {
				continue
			}
			if rp.StoragePath == "" || rp.IsLegacy() {
				continue
			}
			if e := r.deleteRestorePointDir(adapter, rp.StoragePath); e != nil {
				errs = append(errs, e)
			}
		}
	}

	// 2. Run directories found by layout (<job>/<run>/manifest.json), which
	// covers backups from jobs that were deleted or never imported.
	for _, entry := range topEntries {
		if !entry.IsDir || path.Clean(entry.Path) == "_vault" {
			continue
		}
		if e := r.sweepManagedRunDirs(adapter, dest, 0, entry.Path); e != nil {
			errs = append(errs, e)
		}
	}

	// 3. The dedup repository, identified by its repo.json. The _vault
	// database backups that share the directory are kept (#183).
	if fi, statErr := adapter.Stat("_vault/repo.json"); statErr == nil && !fi.IsDir {
		errs = append(errs, r.removeDedupRepoFiles(adapter)...)
		if e := r.db.DeleteDedupState(dest.ID); e != nil {
			errs = append(errs, fmt.Errorf("clear dedup index state: %w", e))
		}
	}

	if err := errors.Join(errs...); err != nil {
		log.Printf("runner: cleanup of destination %q incomplete: %v", dest.Name, err)
		return err
	}
	return nil
}

// Manifest schema versions written by writeManifest and supported on import.
// Archive-only and deduplicated Backup Runs stay on manifestVersionArchive (2)
// for downgrade compatibility; classic runs containing at least one
// Digest-Only Container Backup write manifestVersionDigestOnly (3) (#665, #876).
// Manifests with a higher version (written by a newer Vault) are skipped with
// an actionable upgrade warning instead of being silently mis-parsed as legacy.
const (
	manifestVersionArchive    = 2
	manifestVersionDigestOnly = 3
	manifestVersionCurrent    = manifestVersionDigestOnly
)

// manifestVersionTooNew reports whether a discovered manifest declares a
// schema version newer than this daemon supports. A missing or non-numeric
// version means a legacy (v1) manifest and is always accepted.
func manifestVersionTooNew(m map[string]any) (int, bool) {
	v, ok := m["version"].(float64)
	return int(v), ok && int(v) > manifestVersionCurrent
}

// ScanStorageManifests scans a storage destination for backup manifests
// and returns metadata about each discovered backup run. Optional passphrase
// allows decrypting age-encrypted manifests during discovery (issue #325).
func (r *Runner) ScanStorageManifests(dest db.StorageDestination, passphrase ...string) ([]map[string]any, error) {
	return r.ScanStorageManifestsContext(context.Background(), dest, passphrase...)
}

// ScanStorageManifestsContext is the context-aware form of ScanStorageManifests.
func (r *Runner) ScanStorageManifestsContext(ctx context.Context, dest db.StorageDestination, passphrase ...string) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var pass string
	if len(passphrase) > 0 {
		pass = passphrase[0]
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return nil, fmt.Errorf("creating storage adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	return ScanManifestsContext(ctx, adapter, r.db, dest.ID, r.serverKey, pass)
}

// ScanManifests is the adapter-level core of ScanStorageManifests. It needs no
// Runner, so the standalone recovery CLI (issue #313) can scan a destination
// through its own read-only adapter. d and destID are only used to open the
// dedup repository that decrypts dedup manifest envelopes.
func ScanManifests(adapter storage.Adapter, d *db.DB, destID int64, serverKey []byte, pass string) ([]map[string]any, error) {
	return ScanManifestsContext(context.Background(), adapter, d, destID, serverKey, pass)
}

// ScanManifestsContext is the context-aware form of ScanManifests, propagating
// ctx to dedup repository auto-rebuilds and canceling between manifest walks.
func ScanManifestsContext(ctx context.Context, adapter storage.Adapter, d *db.DB, destID int64, serverKey []byte, pass string) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Every dedup manifest on a destination shares one repository; open it
	// once. With a mismatched server key the escrow fallback costs a scrypt
	// derivation, which must not be paid per manifest.
	var (
		dedupRepo *dedup.Repo
		dedupErr  error
		dedupDone bool
	)
	openDedup := func() (*dedup.Repo, error) {
		if !dedupDone {
			dedupRepo, dedupErr = OpenDedupRepoWithFallbackContext(ctx, d, adapter, destID, serverKey, pass)
			dedupDone = true
		}
		return dedupRepo, dedupErr
	}

	// List all entries under the storage root.
	// Empty prefix = destination root for every adapter (S3 rejects ".").
	topEntries, err := storage.ListContext(ctx, adapter, "")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("listing storage root: %w", err)
	}

	var manifests []map[string]any

	// Walk <job_name>/<run_folder>/manifest.json. The run folder is a plain
	// timestamp since issue #319 and was <run_id>_<timestamp> before it; the
	// walk reads whatever directory names it finds and never parses them, so
	// both layouts are discovered without a migration.
	for _, jobDir := range topEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !jobDir.IsDir {
			continue
		}
		runEntries, err := storage.ListContext(ctx, adapter, jobDir.Path)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			log.Printf("runner: scan: failed to list %s: %v", jobDir.Path, err)
			continue
		}
		for _, runDir := range runEntries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !runDir.IsDir {
				continue
			}
			manifestPath := runDir.Path + "/manifest.json"
			rc, err := storage.ReadContext(ctx, adapter, manifestPath)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				continue // No manifest — skip.
			}
			data, err := bounded.ReadAll(rc, bounded.ManifestBytes)
			_ = rc.Close()
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				log.Printf("runner: scan: skipping %s: %v", manifestPath, err)
				continue
			}

			// If this manifest is wrapped in an encrypted envelope (issue #325),
			// attempt decryption according to the key scheme.
			if isEnv, env := detectManifestEnvelope(data); isEnv {
				var plaintext []byte
				switch env.Key {
				case "dedup":
					if _, statErr := adapter.Stat("_vault/repo.json"); statErr == nil {
						repo, openErr := openDedup()
						if openErr == nil {
							if cipherBytes, decErr := decodeManifestEnvelope(env); decErr == nil {
								if pt, decErr2 := repo.DecryptManifest(cipherBytes); decErr2 == nil {
									plaintext = pt
								} else {
									log.Printf("runner: scan: failed to decrypt dedup manifest %s: %v", manifestPath, decErr2)
								}
							}
						} else if errors.Is(openErr, dedup.ErrServerKeyMismatch) {
							log.Printf("runner: scan: cannot read dedup manifest %s: %s", manifestPath, dedup.KeyMismatchHint)
						} else {
							log.Printf("runner: scan: failed to open dedup repo for %s: %v", manifestPath, openErr)
						}
					}
				case "age":
					if pass != "" {
						if cipherBytes, decErr := decodeManifestEnvelope(env); decErr == nil {
							if decReader, err := crypto.DecryptReader(pass, bytes.NewReader(cipherBytes)); err == nil {
								if pt, readErr := bounded.ReadAll(decReader, bounded.ManifestBytes); readErr == nil {
									plaintext = pt
								}
								_ = decReader.Close()
							}
						}
					}
				}

				if plaintext == nil {
					// Decryption not possible or passphrase missing/wrong: return placeholder.
					manifests = append(manifests, map[string]any{
						"job_name":     filepath.Base(jobDir.Path),
						"storage_path": runDir.Path,
						"encrypted":    true,
						"key":          env.Key,
						"algo":         env.Algo,
						"encryption":   env.Key,
					})
					continue
				}
				data = plaintext
			}

			var manifest map[string]any
			if err := json.Unmarshal(data, &manifest); err != nil {
				continue
			}
			if v, tooNew := manifestVersionTooNew(manifest); tooNew {
				log.Printf("runner: scan: skipping %s: manifest version %d is newer than this daemon supports (max %d) — upgrade Vault to import this backup", manifestPath, v, manifestVersionCurrent)
				continue
			}
			if err := manifestUnsupportedImageFormat(manifest); err != nil {
				log.Printf("runner: scan: skipping %s: %v", manifestPath, err)
				continue
			}
			// Add the storage path so the import handler knows where this backup lives.
			manifest["storage_path"] = runDir.Path
			manifests = append(manifests, manifest)
		}
	}

	return manifests, nil
}

// ScanAppdataBackups is retired (#765). Raw AppData Backup archives are no
// longer returned as importable native container backups; callers should use
// CountAppdataBackupSets to detect ab_* sets and guide users to the guided
// AppData Backup migration workflow (/migration).
func (r *Runner) ScanAppdataBackups(dest db.StorageDestination, basePath string) ([]map[string]any, error) {
	if _, err := r.CountAppdataBackupSets(dest, basePath); err != nil {
		return nil, err
	}
	return []map[string]any{}, nil
}

// CountAppdataBackupSets counts ab_* directories created by Commifreak's
// unraid-appdata.backup plugin under basePath so storage scans can direct
// users to the guided AppData Backup migration workflow without exposing
// incompatible raw archives for native-container import (#765).
func (r *Runner) CountAppdataBackupSets(dest db.StorageDestination, basePath string) (int, error) {
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return 0, fmt.Errorf("creating storage adapter: %w", err)
	}
	defer storage.CloseAdapter(adapter)

	topEntries, err := adapter.List(basePath)
	if err != nil {
		return 0, fmt.Errorf("listing root directory: %w", err)
	}

	count := 0
	for _, entry := range topEntries {
		if !entry.IsDir {
			continue
		}
		dirName := filepath.Base(entry.Path)
		if strings.HasPrefix(dirName, "ab_") {
			count++
		}
	}
	return count, nil
}

// ImportBackups creates job and restore point records from previously
// discovered manifests. For each manifest, it finds or creates the job
// by name, creates a synthetic job run, and creates a restore point
// referencing the original storage path. When a manifest is from the
// native Vault format (writeManifest) it also propagates job-level
// settings (retention, modes, verify) and recreates the per-item rows
// (JobItems) so the restore wizard can list snapshots immediately.
// Optional passphrase allows decrypting age-encrypted manifests if encrypted
// placeholders are passed (issue #325).
func (r *Runner) ImportBackups(storageDestID int64, backups []map[string]any, passphrase ...string) (int, error) {
	// Refuse any AppData Backup archives up front (#765): they must go through
	// the guided migration workflow (/api/v1/migrations/appdata) rather than
	// the incompatible native-container importer.
	for _, b := range backups {
		source, _ := b["source"].(string)
		rawPath, _ := b["storage_path"].(string)
		if strings.EqualFold(strings.TrimSpace(source), "appdata.backup") || isAppdataArchivePath(rawPath) {
			return 0, fmt.Errorf("%w: %s", ErrAppdataMigrationRequired, rawPath)
		}
	}

	// Hold off orphan deletion: a file adopted here must not be deleted between
	// its ownership check and its row being committed.
	defer maintlock.HoldDestination(r.db, storageDestID)()

	var pass string
	if len(passphrase) > 0 {
		pass = passphrase[0]
	}

	// One dedup repository serves every encrypted manifest in the import;
	// open it once, so a key-mismatch escrow fallback (a scrypt derivation)
	// is not repeated per backup.
	var (
		importRepo    *dedup.Repo
		importRepoErr error
		importOpened  bool
		importDest    db.StorageDestination
		importAdapter storage.Adapter
		adapterErr    error
		adapterOpened bool
	)
	defer func() {
		if importAdapter != nil {
			storage.CloseAdapter(importAdapter)
		}
	}()
	// One adapter serves every entry: each storage path is checked against
	// the destination before a row is created for it.
	openAdapter := func() (storage.Adapter, error) {
		if adapterOpened {
			return importAdapter, adapterErr
		}
		adapterOpened = true
		importDest, adapterErr = r.db.GetStorageDestination(storageDestID)
		if adapterErr != nil {
			return nil, adapterErr
		}
		importAdapter, adapterErr = storage.NewAdapter(importDest.Type, importDest.Config)
		return importAdapter, adapterErr
	}
	openDedup := func() (*dedup.Repo, error) {
		if importOpened {
			return importRepo, importRepoErr
		}
		importOpened = true
		adapter, err := openAdapter()
		if err != nil {
			importRepoErr = err
			return nil, err
		}
		importRepo, importRepoErr = r.openExistingDedupRepo(adapter, importDest, pass)
		if errors.Is(importRepoErr, dedup.ErrServerKeyMismatch) {
			log.Printf("runner: import: %s", dedup.KeyMismatchHint)
		}
		return importRepo, importRepoErr
	}

	unsealImportManifest := func(env manifestEnvelope) ([]byte, error) {
		return unsealManifest(env, openDedup, pass)
	}

	type importCandidate struct {
		manifest          map[string]any
		jobName           string
		storagePath       string
		backupType        string
		sizeBytes         float64
		compression       string
		encryption        string
		runTime           time.Time
		parentStoragePath string
	}
	candidates := make([]importCandidate, 0, len(backups))
	for _, b := range backups {
		// An imported row later authorises retention and job deletion to
		// recursively delete its storage path, so the client-supplied path
		// must have the managed <job>/<run> shape and hold a manifest.json on
		// this destination (#514).
		rawPath, _ := b["storage_path"].(string)
		if rawPath == "" {
			continue
		}
		validPath, err := safepath.NormalizeRestorePointPath(rawPath)
		if err != nil {
			log.Printf("runner: import: skipping %q: %v", rawPath, err)
			continue
		}
		adapter, err := openAdapter()
		if err != nil {
			log.Printf("runner: import: destination %d unavailable: %v", storageDestID, err)
			continue
		}
		if err := checkImportPathOwned(adapter, b, validPath, unsealImportManifest); err != nil {
			log.Printf("runner: import: skipping %q: %v", rawPath, err)
			continue
		}

		if isEnc, _ := b["encrypted"].(bool); isEnc {
			storagePath := validPath
			manifestPath := storagePath + "/manifest.json"
			rc, err := adapter.Read(manifestPath)
			if err != nil {
				log.Printf("runner: import: failed to read manifest %s: %v", manifestPath, err)
				continue
			}
			data, err := bounded.ReadAll(rc, bounded.ManifestBytes)
			_ = rc.Close()
			if err != nil {
				log.Printf("runner: import: failed to read %s: %v", manifestPath, err)
				continue
			}

			if isEnv, env := detectManifestEnvelope(data); isEnv {
				plaintext, unsealErr := unsealImportManifest(env)
				if unsealErr != nil {
					log.Printf("runner: import: cannot decrypt encrypted backup %s: %v", storagePath, unsealErr)
					continue
				}
				var decryptedManifest map[string]any
				if err := json.Unmarshal(plaintext, &decryptedManifest); err != nil {
					log.Printf("runner: import: invalid decrypted manifest %s: %v", manifestPath, err)
					continue
				}
				decryptedManifest["storage_path"] = storagePath
				b = decryptedManifest
			}
		}

		jobName, _ := b["job_name"].(string)
		storagePath := validPath
		backupType, _ := b["backup_type"].(string)
		sizeBytes, _ := b["size_bytes"].(float64)
		compression, _ := b["compression"].(string)
		encryption, _ := b["encryption"].(string)

		if jobName == "" || storagePath == "" {
			continue
		}
		if v, tooNew := manifestVersionTooNew(b); tooNew {
			log.Printf("runner: import: skipping %q (%s): manifest version %d is newer than this daemon supports (max %d) — upgrade Vault to import this backup", jobName, storagePath, v, manifestVersionCurrent)
			continue
		}
		if err := manifestUnsupportedImageFormat(b); err != nil {
			log.Printf("runner: import: skipping %q (%s): %v", jobName, storagePath, err)
			continue
		}
		if backupType == "" {
			backupType = "full"
		}

		// The caller's job name decides which job's retention and cleanup govern
		// this path, so a Vault backup must keep the job its directory names, and
		// an existing job must live on this destination.
		if source, _ := b["source"].(string); source != "appdata.backup" && !jobNameMatchesDir(jobName, path.Dir(storagePath)) {
			log.Printf("runner: import: skipping %q: job name %q does not match its directory", storagePath, jobName)
			continue
		}

		// Use the manifest's original backup time as both started_at
		// and completed_at so the History page shows when the backup
		// actually ran — not when it was imported. Prefer ISO-8601
		// `created_at` (RFC3339), then the legacy `timestamp`
		// (`2006-01-02_150405`); fall back to time.Now() if both are
		// missing.
		runTime := time.Time{}
		if v, ok := b["created_at"].(string); ok && v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				runTime = t
			}
		}
		if runTime.IsZero() {
			if v, ok := b["timestamp"].(string); ok && v != "" {
				if t, err := time.Parse("2006-01-02_150405", v); err == nil {
					runTime = t
				}
			}
		}
		if runTime.IsZero() {
			runTime = time.Now()
		}

		var parentStoragePath string
		if backupType != "full" {
			if rawParent, ok := b["parent_storage_path"].(string); ok && rawParent != "" {
				if normParent, pErr := safepath.NormalizeRestorePointPath(rawParent); pErr == nil && normParent != storagePath && jobNameMatchesDir(jobName, path.Dir(normParent)) {
					parentStoragePath = normParent
				}
			}
		}

		candidates = append(candidates, importCandidate{
			manifest:          b,
			jobName:           jobName,
			storagePath:       storagePath,
			backupType:        backupType,
			sizeBytes:         sizeBytes,
			compression:       compression,
			encryption:        encryption,
			runTime:           runTime,
			parentStoragePath: parentStoragePath,
		})
	}

	// Process manifests oldest-first, preferring "full" ahead of dependent
	// incremental/differential steps on equal timestamps so base restore points
	// are created before their children (#665).
	slices.SortStableFunc(candidates, func(a, b importCandidate) int {
		if !a.runTime.Equal(b.runTime) {
			if a.runTime.Before(b.runTime) {
				return -1
			}
			return 1
		}
		aFull := a.backupType == "full"
		bFull := b.backupType == "full"
		if aFull != bFull {
			if aFull {
				return -1
			}
			return 1
		}
		return strings.Compare(a.storagePath, b.storagePath)
	})

	type importRPKey struct {
		jobID       int64
		storagePath string
	}
	type pendingImportParent struct {
		rpID              int64
		jobID             int64
		parentStoragePath string
	}
	seededJobs := map[int64]bool{}
	pathToRP := map[importRPKey]int64{}
	parentByRPID := map[int64]int64{}
	var pendingLinks []pendingImportParent
	imported := 0

	for _, cand := range candidates {
		b := cand.manifest
		jobName := cand.jobName
		storagePath := cand.storagePath
		backupType := cand.backupType
		sizeBytes := cand.sizeBytes
		compression := cand.compression
		encryption := cand.encryption

		// Find or create the job.
		job, err := r.db.GetJobByName(jobName)
		if err == nil && !job.UsesStorageDestination(storageDestID) {
			log.Printf("runner: import: skipping %q: job %q uses another destination", storagePath, jobName)
			continue
		}
		jobIsNew := false
		if err != nil {
			// Job doesn't exist — populate from the manifest where
			// possible so retention, container/VM modes, and verify
			// settings survive across installations.
			chain, _ := b["backup_type_chain"].(string)
			if chain == "" {
				chain = "full"
			}
			retentionCount := 7
			if v, ok := b["retention_count"].(float64); ok && v > 0 {
				retentionCount = int(v)
			}
			retentionDays := 30
			if v, ok := b["retention_days"].(float64); ok && v >= 0 {
				retentionDays = int(v)
			}
			containerMode, _ := b["container_mode"].(string)
			if containerMode == "" {
				containerMode = "one_by_one"
			}
			vmMode, _ := b["vm_mode"].(string)
			notifyOn, _ := b["notify_on"].(string)
			if notifyOn == "" {
				notifyOn = "failure"
			}
			verifyBackup := true
			if v, ok := b["verify_backup"].(bool); ok {
				verifyBackup = v
			}
			containerImageDigestOnly, _ := b["container_image_digest_only"].(bool)

			job = db.Job{
				Name:                     jobName,
				Enabled:                  false,
				BackupTypeChain:          chain,
				RetentionCount:           retentionCount,
				RetentionDays:            retentionDays,
				Compression:              compression,
				Encryption:               encryption,
				ContainerMode:            containerMode,
				ContainerImageDigestOnly: containerImageDigestOnly,
				VMMode:                   vmMode,
				NotifyOn:                 notifyOn,
				VerifyBackup:             verifyBackup,
				StorageDestID:            storageDestID,
			}
			job.ID, err = r.db.CreateJob(job)
			if err != nil {
				log.Printf("runner: import: failed to create job %q: %v", jobName, err)
				continue
			}
			jobIsNew = true
		}

		// Recreate JobItems so the restore wizard can list items.
		// Only populate for newly-created jobs; if the job already
		// existed locally, trust the user's current configuration.
		if jobIsNew {
			itemRows := buildImportJobItems(b)
			for _, item := range itemRows {
				item.JobID = job.ID
				if _, err := r.db.AddJobItem(item); err != nil {
					log.Printf("runner: import: failed to add item %q for job %q: %v", item.ItemName, jobName, err)
				}
			}
		}

		// Seed existing restore points for this job on this destination once so
		// duplicate checks and parent-chain linking see both pre-existing and
		// newly-imported rows.
		if !seededJobs[job.ID] {
			if existingRPs, listErr := r.db.ListRestorePointsForDest(context.Background(), job.ID, storageDestID); listErr == nil {
				for _, erp := range existingRPs {
					pathToRP[importRPKey{jobID: job.ID, storagePath: erp.StoragePath}] = erp.ID
					if norm, normErr := safepath.NormalizeRestorePointPath(erp.StoragePath); normErr == nil {
						pathToRP[importRPKey{jobID: job.ID, storagePath: norm}] = erp.ID
					}
					if erp.ParentRestorePointID > 0 {
						parentByRPID[erp.ID] = erp.ParentRestorePointID
					}
				}
			}
			seededJobs[job.ID] = true
		}
		if _, duplicate := pathToRP[importRPKey{jobID: job.ID, storagePath: storagePath}]; duplicate {
			continue
		}

		// Create a synthetic job run.
		// Manifest schema (writeManifest):
		//   items        — array of {name,type,id,...}; len = total items
		//   items_done   — int, succeeded
		//   items_failed — int, failed
		//   size_bytes   — int64, total archive size
		// We populate items_total from len(items) (or fall back to
		// items_done if the manifest predates v2), items_done /
		// items_failed / size_bytes from their respective fields, so
		// the Backup & Restore History page shows the original
		// success counts and contributes to the Total Size card —
		// not "0/14 items" with "—" size.
		itemsDone := 0
		if v, ok := b["items_done"].(float64); ok {
			itemsDone = int(v)
		}
		itemsFailed := 0

		if v, ok := b["items_failed"].(float64); ok {
			itemsFailed = int(v)
		}
		itemsTotal := itemsDone
		if rawItems, ok := b["items"].([]any); ok && len(rawItems) > 0 {
			itemsTotal = len(rawItems)
		}
		runSizeBytes := int64(sizeBytes)

		run := db.JobRun{
			JobID:       job.ID,
			Status:      db.JobRunStatusImported,
			BackupType:  backupType,
			ItemsTotal:  itemsTotal,
			ItemsDone:   itemsDone,
			ItemsFailed: itemsFailed,
			SizeBytes:   runSizeBytes,
		}
		runID, err := r.db.CreateImportedJobRun(run, cand.runTime)
		if err != nil {
			log.Printf("runner: import: failed to create job run for %q: %v", jobName, err)
			continue
		}

		// For dedup backups the manifest carries item_manifests: a map of
		// item name -> hex-encoded dedup manifest ID. Propagate it so the
		// restore path's resolveManifestID lookup succeeds for imported
		// dedup restore points. Without this, the row would appear in the
		// UI but restore would fail (chunks unreachable, IDs lost).
		itemManifests := map[string]string{}
		if v, ok := b["item_manifests"].(map[string]any); ok {
			for name, raw := range v {
				if hexID, ok := raw.(string); ok && hexID != "" {
					itemManifests[name] = hexID
				}
			}
		}

		// Reconnect parent links when this manifest contains at least one
		// classic (non-dedup) item (for example classic containers, folders,
		// or VMs on a deduplicated Destination). Purely deduplicated snapshots
		// carry complete per-item manifests for every item and stay parentless
		// on import so arbitrarily long imported dedup histories never hit
		// ancestor chain limits (#665).
		hasClassicItems := importedManifestHasClassicItems(b, itemManifests)
		var parentID int64
		if hasClassicItems && cand.parentStoragePath != "" {
			if pid, ok := pathToRP[importRPKey{jobID: job.ID, storagePath: cand.parentStoragePath}]; ok && pid > 0 {
				parentID = pid
			}
		}

		// Build metadata JSON from manifest. The native runner stores
		// `items` as a count (int) on restore points, but Vault
		// manifests carry `items` as an array of {name,type,id,...}
		// objects. Normalize to the runner's restore-point shape so
		// the restore wizard's `meta.items` rendering doesn't end up
		// stringifying an array of objects.
		rpMeta := map[string]any{
			"items":       itemsTotal,
			"job_name":    jobName,
			"backup_type": backupType,
			"imported":    true,
		}
		if itemsFailed > 0 {
			rpMeta["items_failed"] = itemsFailed
		}
		if parentID > 0 {
			rpMeta["parent_restore_point_id"] = parentID
		}
		if v, ok := b["item_sizes"].(map[string]any); ok && len(v) > 0 {
			rpMeta["item_sizes"] = v
		}
		if v, ok := b["checksums"].(map[string]any); ok && len(v) > 0 {
			rpMeta["checksums"] = v
		}
		if v, ok := b["verified"].(bool); ok {
			rpMeta["verified"] = v
		}
		if rawItems, ok := b["items"].([]any); ok {
			// Keep the original manifest items under a non-conflicting
			// key for diagnostics / future use without breaking the UI.
			rpMeta["manifest_items"] = rawItems
		}
		if len(itemManifests) > 0 {
			rpMeta["item_manifests"] = itemManifests
		}
		if itemFormats := extractManifestStringMap(b, "item_image_formats"); len(itemFormats) > 0 {
			rpMeta["item_image_formats"] = itemFormats
		}
		if itemDigests := extractManifestStringMap(b, "item_image_digests"); len(itemDigests) > 0 {
			rpMeta["item_image_digests"] = itemDigests
		}
		metaBytes, _ := json.Marshal(rpMeta)

		rp := db.RestorePoint{
			JobRunID:             runID,
			JobID:                job.ID,
			StorageDestID:        storageDestID,
			BackupType:           backupType,
			StoragePath:          storagePath,
			Metadata:             string(metaBytes),
			SizeBytes:            int64(sizeBytes),
			ParentRestorePointID: parentID,
		}
		// Mirror a single dedup ID onto the row for legacy readers. The
		// item map stays authoritative for item-specific restore dispatch.
		if len(itemManifests) == 1 {
			for _, hexID := range itemManifests {
				if decoded, err := hex.DecodeString(hexID); err == nil && len(decoded) == 32 {
					rp.ManifestID = decoded
				}
			}
		}
		rpID, err := r.db.CreateRestorePoint(rp)
		if err != nil {
			log.Printf("runner: import: failed to create restore point for %q: %v", jobName, err)
			continue
		}
		if rp.ManifestID != nil {
			if err := r.db.SetRestorePointManifestID(rpID, rp.ManifestID); err != nil {
				log.Printf("runner: import: failed to persist manifest_id for rp %d: %v", rpID, err)
			}
		}
		pathToRP[importRPKey{jobID: job.ID, storagePath: storagePath}] = rpID
		if parentID > 0 {
			parentByRPID[rpID] = parentID
		} else if hasClassicItems && cand.parentStoragePath != "" {
			pendingLinks = append(pendingLinks, pendingImportParent{
				rpID:              rpID,
				jobID:             job.ID,
				parentStoragePath: cand.parentStoragePath,
			})
		}

		imported++
	}

	// Second pass for dependent steps whose parent was imported later in the
	// same batch (e.g. equal timestamps with non-chronological folder names).
	for _, pending := range pendingLinks {
		pid, ok := pathToRP[importRPKey{jobID: pending.jobID, storagePath: pending.parentStoragePath}]
		if !ok || pid <= 0 || pid == pending.rpID {
			continue
		}
		cyclic := false
		for cur, steps := pid, 0; cur > 0 && steps <= len(parentByRPID); steps++ {
			if cur == pending.rpID {
				cyclic = true
				break
			}
			cur = parentByRPID[cur]
		}
		if cyclic {
			log.Printf("runner: import: skipping cyclic parent link %d -> %d", pending.rpID, pid)
			continue
		}
		if err := r.db.SetRestorePointParent(pending.rpID, pid); err != nil {
			log.Printf("runner: import: failed to link parent %d for rp %d: %v", pid, pending.rpID, err)
			continue
		}
		parentByRPID[pending.rpID] = pid
	}

	if imported > 0 {
		// Notify connected clients so the History and Restore pages
		// refresh after a successful import without requiring a manual
		// page reload.
		r.broadcast(map[string]any{
			"type":     "import_completed",
			"imported": imported,
		})
	}

	return imported, nil
}

// buildImportJobItems extracts JobItem rows from an import manifest. It
// supports three sources, in order of preference:
//
//  1. Native Vault manifests v2+ with an explicit "items" array containing
//     {name, type, settings, id} per item.
//  2. Older Vault manifests without an items array — falls back to the
//     "item_sizes" map (item names only, type defaulted to "container").
//  3. appdata.backup imports (source == "appdata.backup") — produces a
//     single container item matching the job/container name.
//
// Returns an empty slice if no items can be inferred; callers must treat
// that as "skip item creation" rather than an error.
func buildImportJobItems(b map[string]any) []db.JobItem {
	if rawItems, ok := b["items"].([]any); ok && len(rawItems) > 0 {
		items := make([]db.JobItem, 0, len(rawItems))
		for _, raw := range rawItems {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			if name == "" {
				continue
			}
			itemType, _ := m["type"].(string)
			if itemType == "" {
				itemType = "container"
			}
			itemID, _ := m["id"].(string)
			settingsJSON := "{}"
			s, hasSettings := m["settings"]
			// A manifest's dataset and item name are unauthenticated and would
			// later choose a forced ZFS receive target, so an imported ZFS item
			// drops the dataset and is marked as imported until the user
			// configures one (configuredZFSDataset).
			if itemType == "zfs" {
				sm, isMap := s.(map[string]any)
				if !isMap {
					sm = map[string]any{}
				}
				delete(sm, "dataset")
				sm[importedItemSetting] = true
				s, hasSettings = sm, true
			}
			if hasSettings && s != nil {
				if sb, err := json.Marshal(s); err == nil {
					settingsJSON = string(sb)
				}
			}
			items = append(items, db.JobItem{
				ItemType: itemType,
				ItemName: name,
				ItemID:   itemID,
				Settings: settingsJSON,
			})
		}
		if len(items) > 0 {
			return items
		}
	}

	// Fallback: appdata.backup produces one container per file.
	if source, _ := b["source"].(string); source == "appdata.backup" {
		jobName, _ := b["job_name"].(string)
		if jobName != "" {
			return []db.JobItem{{
				ItemType: "container",
				ItemName: jobName,
				Settings: "{}",
			}}
		}
	}

	// Fallback for legacy Vault manifests: derive names from item_sizes.
	if sizes, ok := b["item_sizes"].(map[string]any); ok {
		items := make([]db.JobItem, 0, len(sizes))
		for name := range sizes {
			if name == "" {
				continue
			}
			items = append(items, db.JobItem{
				ItemType: "container",
				ItemName: name,
				Settings: "{}",
			})
		}
		return items
	}

	return nil
}

// captureZFSResult folds a ZFS item's engine result into the run's shared
// accounting (zfs_dataset for display back-compat, zfs_snapshot as the next
// chain parent — issue #180). Shared by the inline and deferred-upload result
// paths so the two cannot drift.
func captureZFSResult(settings map[string]any, result *engine.BackupResult, itemName string, zfsSnapshots map[string]string, resEntry map[string]any) {
	if ds, ok := settings["dataset"].(string); ok {
		resEntry["zfs_dataset"] = ds
	}
	if result == nil {
		return
	}
	if snap, ok := result.Meta["zfs_snapshot"].(string); ok && snap != "" {
		zfsSnapshots[itemName] = snap
		resEntry["zfs_snapshot"] = snap
	}
	if bt, ok := result.Meta["zfs_backup_type"].(string); ok && bt != "" {
		resEntry["zfs_backup_type"] = bt
	}
}

// zfsSnapshotFromRPMeta returns the ZFS snapshot name recorded for the given
// item in a restore point's metadata JSON (the zfs_snapshots map written on
// successful ZFS backups). Returns "" when the metadata does not include a
// snapshot for that item — e.g. restore points created before issue #180 was
// fixed — in which case the engine downgrades the run to a full backup.
func zfsSnapshotFromRPMeta(metadata, itemName string) string {
	if metadata == "" || itemName == "" {
		return ""
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return ""
	}
	raw, ok := meta["zfs_snapshots"].(map[string]any)
	if !ok {
		return ""
	}
	snap, _ := raw[itemName].(string)
	return snap
}

// vmCheckpointFromRPMeta returns the libvirt checkpoint name recorded for the
// given VM item in a restore point's metadata JSON. Returns "" when the
// metadata does not include a checkpoint for that item.
func vmCheckpointFromRPMeta(metadata, itemName string) string {
	if metadata == "" || itemName == "" {
		return ""
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return ""
	}
	raw, ok := meta["vm_checkpoints"].(map[string]any)
	if !ok {
		return ""
	}
	cp, _ := raw[itemName].(string)
	return cp
}

// rpContainsItem reports whether rp captured itemName. If membership cannot be
// determined (e.g. legacy restore points without per-item metadata), it fails
// open (returns true) so existing restore chains continue without disruption.
func rpContainsItem(rp db.RestorePoint, itemName string) bool {
	members, known := rp.BackedUpItems()
	if !known {
		return true
	}
	_, ok := members[itemName]
	return ok
}

// itemCapturedInParentRP reports whether the item was captured in the parent
// restore point.
func itemCapturedInParentRP(parentRP *db.RestorePoint, itemName string) bool {
	if parentRP == nil {
		return false
	}
	return rpContainsItem(*parentRP, itemName)
}

// parseItemChecksums extracts the SHA-256 checksums for a specific item from
// restore point metadata JSON. Returns filename→hash map, or empty if unavailable.
func parseItemChecksums(metadata, itemName string) map[string]string {
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return nil
	}

	checksums, ok := meta["checksums"]
	if !ok {
		return nil
	}

	allChecksums, ok := checksums.(map[string]any)
	if !ok {
		return nil
	}

	itemChecksums, ok := allChecksums[itemName]
	if !ok {
		return nil
	}

	fileChecksums, ok := itemChecksums.(map[string]any)
	if !ok {
		return nil
	}

	result := make(map[string]string, len(fileChecksums))
	for fileName, hash := range fileChecksums {
		if h, ok := hash.(string); ok {
			result[fileName] = h
		}
	}
	return result
}

// structuredDetails marshals data to a JSON string for activity log details.
// Falls back to fmt.Sprint if marshalling fails.
func structuredDetails(data any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return fmt.Sprint(data)
	}
	return string(b)
}

// terminalDetails wraps structuredDetails for activity entries that
// represent the terminal state of a backup run (completed, failed,
// partial, cancelled). The "run_log" flag gates inline run-log expansion
// in the unified console UI — only terminal entries carry the flag, so
// the run's log renders once instead of once per activity row when a
// "Backup started" and "Backup completed" entry share the same run_id.
func terminalDetails(data map[string]any) string {
	data["run_log"] = true
	return structuredDetails(data)
}

// jobItemNames extracts item names from a slice of job items.
func jobItemNames(items []db.JobItem) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.ItemName
	}
	return names
}

// backupTypeResult contains the resolved backup type and parent restore point.
type backupTypeResult struct {
	// BackupType is the actual type for this run ("full", "incremental", or "differential").
	BackupType string
	// ParentRP is the reference restore point (nil for full backups).
	ParentRP *db.RestorePoint
}

// resolveBackupType determines the actual backup type for this run based on
// the job's backup_type_chain configuration and the history of past restores.
//
//   - "full": always returns "full"
//   - "incremental": returns "full" if no previous restore points exist,
//     otherwise "incremental" with the most recent restore point as parent
//   - "differential": returns "full" if no previous full exists,
//     otherwise "differential" with the last full as parent
//
// opts.forceType == "full" short-circuits all of it: the run was requested as
// a full regardless of the chain.
func (r *Runner) resolveBackupType(job db.Job, opts runOptions) backupTypeResult {
	return r.resolveBackupTypeForDest(job, job.StorageDestID, opts)
}

// resolveBackupTypeForDest resolves the backup type and parent Restore Point
// scoped independently to (job.ID, destID) so each Destination maintains its
// own Backup Chain (#803 / ADR 0014).
func (r *Runner) resolveBackupTypeForDest(job db.Job, destID int64, opts runOptions) backupTypeResult {
	// A forced full has no parent by definition: it is the new base of the
	// chain that later incrementals and differentials attach to (#322).
	if opts.forceType == "full" {
		return backupTypeResult{BackupType: "full"}
	}
	chain := job.BackupTypeChain
	if chain == "" || chain == "full" {
		return backupTypeResult{BackupType: "full"}
	}

	switch chain {
	case "incremental":
		lastRP, err := r.db.GetLastRestorePointForDest(job.ID, destID)
		if err != nil {
			// No previous restore points on this destination — force a full backup.
			log.Printf("runner: no previous restore point for job %d on dest %d, creating full backup", job.ID, destID)
			return backupTypeResult{BackupType: "full"}
		}
		return backupTypeResult{BackupType: "incremental", ParentRP: &lastRP}

	case "differential":
		lastFull, err := r.db.GetLastRestorePointByTypeForDest(job.ID, destID, "full")
		if err != nil {
			log.Printf("runner: no previous full restore point for job %d on dest %d, creating full backup", job.ID, destID)
			return backupTypeResult{BackupType: "full"}
		}
		return backupTypeResult{BackupType: "differential", ParentRP: &lastFull}

	default:
		// Unknown chain type — fall back to full.
		return backupTypeResult{BackupType: "full"}
	}
}

// BuildRestoreChain exposes the restore chain walk for API handlers (the
// restore wizard's file picker merges the chain's indexes).
func (r *Runner) BuildRestoreChain(rp db.RestorePoint) ([]db.RestorePoint, error) {
	return r.buildRestoreChain(rp)
}

// buildRestoreChain walks the parent_restore_point_id chain to build an ordered
// list of restore points from the base full backup to the given restore point.
// The returned slice is ordered oldest (full) first.
func (r *Runner) buildRestoreChain(rp db.RestorePoint) ([]db.RestorePoint, error) {
	chain, failure := walkRestoreChain(context.Background(), r.db, rp, 0)
	if failure != nil {
		return nil, failure
	}
	return chain, nil
}

func protectedRestorePointIDs(all []db.RestorePoint, keepCount, keepDays int, now time.Time) map[int64]struct{} {
	protected := make(map[int64]struct{}, len(all))
	if len(all) == 0 {
		return protected
	}

	candidates := all
	if keepCount > 0 && keepCount < len(candidates) {
		candidates = candidates[:keepCount]
	}
	if keepDays > 0 {
		cutoff := now.AddDate(0, 0, -keepDays)
		filtered := make([]db.RestorePoint, 0, len(candidates))
		for _, rp := range candidates {
			if !rp.CreatedAt.Before(cutoff) {
				filtered = append(filtered, rp)
			}
		}
		candidates = filtered
	}

	byID := make(map[int64]db.RestorePoint, len(all))
	for _, rp := range all {
		byID[rp.ID] = rp
	}

	for _, rp := range candidates {
		current := rp
		for {
			if _, ok := protected[current.ID]; ok {
				break
			}
			protected[current.ID] = struct{}{}
			if current.ParentRestorePointID <= 0 {
				break
			}
			parent, ok := byID[current.ParentRestorePointID]
			if !ok {
				break
			}
			current = parent
		}
	}

	return protected
}

// hasContainerItems returns true if any item in the list is a container.
func hasContainerItems(items []db.JobItem) bool {
	for _, item := range items {
		if item.ItemType == "container" {
			return true
		}
	}
	return false
}

package dms

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/outbound"
)

// StartupDelay is the wait before the first Global check-in after the
// daemon starts, so the database and scheduler are ready.
const StartupDelay = 30 * time.Second

// WarningEvery rate-limits the delivery-error Activity Log warning per switch.
const WarningEvery = time.Hour

// ReadRetry is the first wait after the Global switch could not be read; it
// doubles on each failure, up to the check-in interval.
const ReadRetry = time.Minute

// maxConcurrentPings bounds per-Job check-ins in flight at once.
const maxConcurrentPings = 4

// pingTimeout bounds one check-in including its single retry:
// two 10-second requests and the 3-second wait between them.
const pingTimeout = 2*outbound.DefaultTimeout + RetryDelay + time.Second

// intervals are the Global check-in presets.
var intervals = map[string]time.Duration{
	"5m": 5 * time.Minute, "15m": 15 * time.Minute, "30m": 30 * time.Minute,
	"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour,
}

// IntervalPresets lists the Global cadence presets in display order.
var IntervalPresets = []string{"5m", "15m", "30m", "1h", "6h", "24h"}

// ParseInterval returns a preset's duration. Only the presets are valid.
func ParseInterval(preset string) (time.Duration, bool) {
	d, ok := intervals[preset]
	return d, ok
}

// Evaluator judges the backup posture. health.EvaluateCheckIn is the real one.
type Evaluator func(ctx context.Context, database *db.DB, now time.Time, opts health.CheckInOptions) (health.CheckInPosture, error)

// JobOutcome is a finished Backup Run as the per-Job switch sees it.
type JobOutcome struct {
	JobID       int64
	JobName     string
	Status      string // completed, partial, failed, skipped, cancelled
	Manual      bool
	ItemsTotal  int
	ItemsDone   int
	ItemsFailed int
	// RetryPending is true when a retry of this run is scheduled, so its
	// failure is not final yet.
	RetryPending bool
	// RetryAttempt is 0 for a first attempt and n for the nth retry of a
	// failed run. A retry that is skipped with none left closes the chain.
	RetryAttempt int
	// UserCancelled is true when the operator cancelled the run; any other
	// cancellation is the stall watchdog's.
	UserCancelled bool
}

// Service runs the Global Dead Man's Switch loop and the per-Job lifecycle
// check-ins. Per-Job check-ins never block the caller: each runs on its own
// goroutine, at most maxConcurrentPings at once. While idle it holds no
// goroutines except Run's, which sleeps on a timer (or only on its
// reconfigure channel while the Global switch is off).
type Service struct {
	db       *db.DB
	client   *Client
	evaluate Evaluator
	version  string
	now      func() time.Time
	logf     func(format string, args ...any)

	startupDelay time.Duration
	interval     func(preset string) time.Duration
	reconfigure  chan struct{}
	// loadGlobal reads the Global switch; readRetry is the first wait
	// after a failed read, doubling up to the check-in interval.
	loadGlobal func() (db.DeadMansSwitch, error)
	readRetry  time.Duration

	sem    chan struct{}
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
	starts map[int64]chan struct{} // in-flight /start per Job
	base   context.Context
	cancel context.CancelFunc
}

// NewService returns a Service. opts is the zero value in production.
func NewService(database *db.DB, version string, opts outbound.Options) *Service {
	base, cancel := context.WithCancel(context.Background())
	return &Service{
		db:           database,
		client:       NewClient(opts),
		evaluate:     health.EvaluateCheckIn,
		version:      version,
		now:          time.Now,
		logf:         log.Printf,
		startupDelay: StartupDelay,
		interval: func(preset string) time.Duration {
			if d, ok := ParseInterval(preset); ok {
				return d
			}
			return intervals[db.DefaultDeadMansSwitchInterval]
		},
		reconfigure: make(chan struct{}, 1),
		loadGlobal:  database.GetGlobalDeadMansSwitch,
		readRetry:   ReadRetry,
		sem:         make(chan struct{}, maxConcurrentPings),
		starts:      map[int64]chan struct{}{},
		base:        base,
		cancel:      cancel,
	}
}

// Reconfigure wakes Run after the Global switch changed. It never blocks.
func (s *Service) Reconfigure() {
	if s == nil {
		return
	}
	select {
	case s.reconfigure <- struct{}{}:
	default:
	}
}

// Run is the Global check-in loop: the first check-in StartupDelay after it
// starts, then one per configured interval. A disabled switch costs one
// goroutine blocked on Reconfigure and ctx, with no timer. A failed read of
// the switch is recorded and retried after ReadRetry, doubling up to the
// interval, so one database hiccup never ends check-ins. It returns when ctx
// is cancelled; an in-flight check-in is cancelled with it.
func (s *Service) Run(ctx context.Context) {
	first := s.now().Add(s.startupDelay)
	var last time.Time
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	readFailures := 0
	every := s.interval(db.DefaultDeadMansSwitchInterval)
	for {
		g, err := s.loadGlobal()
		var wake <-chan time.Time
		reread := false
		switch {
		case err != nil:
			readFailures++
			s.logf("dead man's switch: reading global switch: %v", err)
			s.recordReadError()
			timer.Reset(s.readBackoff(readFailures, every))
			wake, reread = timer.C, true
		case g.Enabled && g.PushURL() != "":
			readFailures = 0
			every = s.interval(g.Interval)
			next := first
			if !last.IsZero() {
				next = last.Add(every)
			}
			timer.Reset(max(next.Sub(s.now()), 0))
			wake = timer.C
		default:
			readFailures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-s.reconfigure:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-wake:
			if reread {
				continue
			}
			if err := s.CheckInGlobal(ctx); err != nil && ctx.Err() == nil {
				s.logf("dead man's switch: global check-in: %v", err)
			}
			last = s.now()
		}
	}
}

// readBackoff is the wait before the nth retry of a failed read: ReadRetry
// doubling each time, never longer than the check-in interval.
func (s *Service) readBackoff(n int, limit time.Duration) time.Duration {
	d := s.readRetry
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// recordReadError marks the Global switch so Settings and the health
// summary show the problem. When the database is down this fails too and
// only the daemon log has it.
func (s *Service) recordReadError() {
	const msg = "Global Dead Man's Switch settings could not be read; retrying"
	if err := s.db.RecordGlobalDeadMansSwitchError(s.now(), msg); err != nil {
		s.logf("dead man's switch: recording global read error: %v", err)
	}
}

// CheckInGlobal evaluates the posture and sends one Global check-in now. It does
// nothing while the switch is disabled or has no push URL. Delivery problems
// are recorded on the switch, not returned.
func (s *Service) CheckInGlobal(ctx context.Context) error {
	g, err := s.loadGlobal()
	if err != nil {
		return fmt.Errorf("reading global switch: %w", err)
	}
	if !g.Enabled || g.PushURL() == "" {
		return nil
	}
	if credentials.IsLocked(g.Config) {
		s.logf("Warning: Global Dead Man's Switch skipped: its push URL is Credentials Locked")
		return nil
	}
	posture, err := s.evaluate(ctx, s.db, s.now(), health.CheckInOptions{TreatPartialUnhealthy: g.TreatPartialUnhealthy})
	summary := posture.Summary()
	healthy := posture.Healthy()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The evaluation error may name database paths; the monitor gets
		// a fixed reason and the daemon log the detail.
		s.logf("dead man's switch: evaluating posture: %v", err)
		summary, healthy = "UNHEALTHY: backup health could not be evaluated", false
	}
	summary = s.prefix(summary)
	if !healthy && g.WithholdUnhealthy {
		return s.record(g, "Global", db.DeadMansSwitchUnhealthy, false, nil)
	}
	sig := SignalHealthy
	status := db.DeadMansSwitchOK
	if !healthy {
		sig, status = SignalFail, db.DeadMansSwitchUnhealthy
	}
	pctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	res, sendErr := s.client.Send(pctx, g.Mode, g.PushURL(), sig, summary)
	if sendErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return s.record(g, "Global", status, res.Sent, sendErr)
}

func (s *Service) prefix(summary string) string {
	return "Vault " + s.version + ": " + summary
}

// record stores an outcome and writes the rate-limited Activity Log warning
// for a delivery error. The error is already free of the push URL.
func (s *Service) record(sw db.DeadMansSwitch, scope, status string, sent bool, sendErr error) error {
	at := s.now()
	if sendErr != nil {
		msg := ErrorText(sendErr)
		if err := s.db.RecordDeadMansSwitchPing(sw.ID, at, db.DeadMansSwitchDeliveryError, false, msg); err != nil {
			return err
		}
		claimed, err := s.db.ClaimDeadMansSwitchWarning(sw.ID, at, WarningEvery)
		if err != nil {
			return err
		}
		if claimed {
			details, _ := json.Marshal(map[string]any{"scope": scope, "job_id": sw.JobID, "mode": sw.Mode, "error": msg})
			if _, err := s.db.CreateActivityLog(db.ActivityLogEntry{Level: "warn", Category: "system",
				Message: "Dead Man's Switch check-in could not be delivered (" + scope + ")", Details: string(details)}); err != nil {
				return fmt.Errorf("writing activity log: %w", err)
			}
		}
		return nil
	}
	return s.db.RecordDeadMansSwitchPing(sw.ID, at, status, sent, "")
}

// JobStarted sends the per-Job /start signal (Healthchecks.io only). It
// returns at once; the check-in runs in the background.
func (s *Service) JobStarted(jobID int64) {
	if s == nil {
		return
	}
	done := make(chan struct{})
	s.mu.Lock()
	s.starts[jobID] = done
	s.mu.Unlock()
	spawned := s.spawn(func(ctx context.Context) {
		defer close(done)
		defer s.clearStart(jobID, done)
		sw, ok := s.jobSwitch(jobID)
		if !ok || sw.Mode != ModeHealthchecks {
			return
		}
		_, err := s.client.Send(ctx, sw.Mode, sw.PushURL(), SignalStart, s.prefix("Backup Run started"))
		if err != nil && s.base.Err() == nil {
			if rerr := s.record(sw, jobScope(sw, ""), "", false, err); rerr != nil {
				s.logf("dead man's switch: recording job %d start: %v", jobID, rerr)
			}
		}
	})
	if !spawned {
		s.clearStart(jobID, done)
	}
}

func (s *Service) clearStart(jobID int64, done chan struct{}) {
	s.mu.Lock()
	if s.starts[jobID] == done {
		delete(s.starts, jobID)
	}
	s.mu.Unlock()
}

// JobFinished reports a finished Backup Run: healthy on success (scheduled
// or manual), fail on a Partial Backup unless the Job treats it as healthy,
// and fail on a failure, a stall-cancelled run or a skipped retry once no
// retry is pending. A first attempt's skip and an operator's cancel send
// nothing. It returns at once.
func (s *Service) JobFinished(o JobOutcome) {
	if s == nil {
		return
	}
	sig, ok := jobSignal(o, false)
	if !ok {
		return
	}
	s.mu.Lock()
	started := s.starts[o.JobID]
	s.mu.Unlock()
	s.spawn(func(ctx context.Context) {
		if started != nil {
			// Keep /start ahead of the outcome so the monitor times the run.
			select {
			case <-started:
			case <-ctx.Done():
				return
			}
		}
		sw, found := s.jobSwitch(o.JobID)
		if !found {
			return
		}
		sig, _ = jobSignal(o, sw.PartialHealthy)
		status := db.DeadMansSwitchOK
		if sig == SignalFail {
			status = db.DeadMansSwitchUnhealthy
		}
		res, err := s.client.Send(ctx, sw.Mode, sw.PushURL(), sig, s.prefix(jobSummary(o)))
		if err != nil && s.base.Err() != nil {
			return // abandoned at shutdown: record nothing
		}
		if rerr := s.record(sw, jobScope(sw, o.JobName), status, res.Sent, err); rerr != nil {
			s.logf("dead man's switch: recording job %d outcome: %v", o.JobID, rerr)
		}
	})
}

func jobScope(sw db.DeadMansSwitch, name string) string {
	if name == "" {
		return fmt.Sprintf("Job #%d", sw.JobID)
	}
	return fmt.Sprintf("Job %q", name)
}

// jobSignal maps an outcome to a signal; ok is false when it is withheld.
func jobSignal(o JobOutcome, partialHealthy bool) (Signal, bool) {
	switch o.Status {
	case "completed", "success":
		return SignalHealthy, true
	case "partial":
		if partialHealthy {
			return SignalHealthy, true
		}
		return SignalFail, true
	case "failed", "error":
		return SignalFail, !o.RetryPending
	case "skipped":
		// A skipped retry with none left closes the failed run's chain.
		return SignalFail, o.RetryAttempt > 0 && !o.RetryPending
	case "cancelled":
		// The stall watchdog's cancel is a failure; the operator's is not.
		return SignalFail, !o.UserCancelled && !o.RetryPending
	}
	return 0, false
}

func jobSummary(o JobOutcome) string {
	head := fmt.Sprintf("Job %q: %s", o.JobName, o.Status)
	switch {
	case o.Status == "skipped" && o.RetryAttempt > 0:
		return fmt.Sprintf("Job %q: retry %d skipped (destination unavailable); backup failed", o.JobName, o.RetryAttempt)
	case o.Status == "cancelled" && !o.UserCancelled:
		head = fmt.Sprintf("Job %q: stalled and cancelled; backup failed", o.JobName)
	}
	switch {
	case o.ItemsTotal == 0:
		return head
	case o.ItemsFailed > 0:
		return fmt.Sprintf("%s (%d/%d items failed)", head, o.ItemsFailed, o.ItemsTotal)
	default:
		return fmt.Sprintf("%s (%d/%d items)", head, o.ItemsDone, o.ItemsTotal)
	}
}

// jobSwitch loads an enabled, usable per-Job switch.
func (s *Service) jobSwitch(jobID int64) (db.DeadMansSwitch, bool) {
	sw, err := s.db.GetJobDeadMansSwitch(jobID)
	if err != nil {
		return sw, false
	}
	if !sw.Enabled || sw.PushURL() == "" {
		return sw, false
	}
	if credentials.IsLocked(sw.Config) {
		s.logf("Warning: Dead Man's Switch for job %d skipped: its push URL is Credentials Locked", jobID)
		return sw, false
	}
	return sw, true
}

// spawn runs fn on its own goroutine unless the Service is shut down.
func (s *Service) spawn(fn func(ctx context.Context)) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		select {
		case s.sem <- struct{}{}:
		case <-s.base.Done():
			return
		}
		defer func() { <-s.sem }()
		ctx, cancel := context.WithTimeout(s.base, pingTimeout)
		defer cancel()
		fn(ctx)
	}()
	return true
}

// wait blocks until every in-flight per-Job check-in finishes or ctx ends.
func (s *Service) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown refuses new per-Job check-ins and waits for those in flight until
// ctx ends, then cancels them; abandoned check-ins record nothing.
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	err := s.wait(ctx)
	s.cancel()
	return err
}

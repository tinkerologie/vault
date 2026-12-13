package notify

import (
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
)

// MaxConcurrentSends bounds how many channel deliveries run at once.
const MaxConcurrentSends = 4

// SendTimeout bounds one channel delivery. HTTP providers stop earlier at
// outbound.DefaultTimeout; the Unraid helper has its own 30-second limit.
const SendTimeout = 35 * time.Second

// Store is the persistence the Dispatcher needs. *db.DB satisfies it.
type Store interface {
	ListNotificationChannels() ([]db.NotificationChannel, error)
	JobNotificationChannelIDs(jobID int64) ([]int64, error)
	RecordNotificationDelivery(id int64, at time.Time, errMsg string) error
}

// Route says which channels an event may reach.
type Route struct {
	// JobID scopes the event to a Job's channel selection. Zero means the
	// event has no Job, so every subscribed channel matches.
	JobID int64
	// NotifyOn is the Job's Notify On policy. It gates backup.* events.
	NotifyOn string
	// AnomalySeverity is the Anomaly's severity, checked against each
	// channel's minimum. The caller has already applied the global and
	// per-Job Anomaly rules.
	AnomalySeverity string
	// SupersededBy skips every channel subscribed to that event: it has
	// already been told about the same thing by that event. A
	// restore_drill_failed Anomaly sets it to drill.failure (#795).
	SupersededBy Event
}

// Dispatcher fans an event out to every matching Notification Channel
// concurrently, without blocking the caller. One channel's failure or delay
// never affects another.
type Dispatcher struct {
	store Store
	env   Env
	sem   chan struct{}
	wg    sync.WaitGroup
	now   func() time.Time
	logf  func(format string, args ...any)

	// mu orders Dispatch against Shutdown so no delivery starts once
	// Shutdown has begun waiting.
	mu     sync.RWMutex
	closed bool
	// base parents every delivery; Shutdown cancels it at its deadline.
	base   context.Context
	cancel context.CancelFunc
}

// NewDispatcher returns a Dispatcher reading channels from store.
func NewDispatcher(store Store, env Env) *Dispatcher {
	base, cancel := context.WithCancel(context.Background())
	return &Dispatcher{
		store:  store,
		env:    env,
		sem:    make(chan struct{}, MaxConcurrentSends),
		now:    time.Now,
		logf:   log.Printf,
		base:   base,
		cancel: cancel,
	}
}

// Dispatch starts delivering msg to every matching channel and returns
// without waiting. Delivery outcomes are stored on each channel.
func (d *Dispatcher) Dispatch(msg Message, route Route) {
	if d == nil {
		return
	}
	channels := d.match(msg.Event, route)
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		if len(channels) > 0 {
			d.logf("WARN notify: %s not sent: Vault is shutting down", msg.Event)
		}
		return
	}
	for _, ch := range channels {
		d.wg.Add(1)
		go d.deliver(ch, msg)
	}
}

// Wait blocks until every started delivery has finished. Tests use it.
func (d *Dispatcher) Wait() { d.wg.Wait() }

// Shutdown stops new deliveries and waits for those in flight until ctx
// ends. At the deadline it cancels what is left, which then records
// nothing, and returns ctx's error. The daemon calls it after the runner has
// drained and before the final database flush.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		d.cancel()
		return ctx.Err()
	}
}

func (d *Dispatcher) match(event Event, route Route) []db.NotificationChannel {
	spec, known := LookupEvent(event)
	if !known {
		d.logf("WARN notify: unregistered event %q not sent", event)
		return nil
	}
	if spec.BackupOutcome && !notifyOnAllows(route.NotifyOn, event) {
		return nil
	}
	channels, err := d.store.ListNotificationChannels()
	if err != nil {
		d.logf("WARN notify: list notification channels: %v", err)
		return nil
	}
	var allow []int64
	if route.JobID > 0 {
		if allow, err = d.store.JobNotificationChannelIDs(route.JobID); err != nil {
			d.logf("WARN notify: read channel selection of job %d: %v", route.JobID, err)
			return nil
		}
	}
	var out []db.NotificationChannel
	for _, ch := range channels {
		switch {
		case !ch.Enabled, !slices.Contains(ch.Events, string(event)):
			continue
		case len(allow) > 0 && !slices.Contains(allow, ch.ID):
			continue
		case event == EventAnomaly && !severityAtLeast(route.AnomalySeverity, ch.MinAnomalySeverity):
			continue
		case route.SupersededBy != "" && slices.Contains(ch.Events, string(route.SupersededBy)):
			continue
		case credentials.IsLocked(ch.Config):
			d.logf("WARN notify: channel %q skipped: Credentials Locked (restore the original vault.key or re-enter its secrets)", ch.Name)
			continue
		}
		out = append(out, ch)
	}
	return out
}

func (d *Dispatcher) deliver(ch db.NotificationChannel, msg Message) {
	defer d.wg.Done()
	d.sem <- struct{}{}
	defer func() { <-d.sem }()
	ctx, cancel := context.WithTimeout(d.base, SendTimeout)
	defer cancel()
	err := Deliver(ctx, d.env, ch.Type, ch.Config, msg)
	if d.base.Err() != nil {
		// Shutdown gave up on this delivery; the database may be closing.
		return
	}
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
		d.logf("WARN notify: channel %q: %s", ch.Name, errMsg)
	}
	if rerr := d.store.RecordNotificationDelivery(ch.ID, d.now(), errMsg); rerr != nil {
		d.logf("WARN notify: record delivery for channel %q: %v", ch.Name, rerr)
	}
}

// notifyOnAllows applies a Job's Notify On policy to a backup event. The
// policy is a comma-separated list whose base token is "always", "failure"
// (the default) or "never"; "anomaly:*" tokens are for Anomalies only.
func notifyOnAllows(notifyOn string, event Event) bool {
	base := "failure"
	for token := range strings.SplitSeq(notifyOn, ",") {
		switch t := strings.TrimSpace(token); t {
		case "always", "failure", "never":
			base = t
		}
	}
	switch base {
	case "never":
		return false
	case "always":
		return true
	default:
		return event != EventBackupSuccess
	}
}

func severityRank(s string) int {
	switch s {
	case "critical":
		return 2
	case "warning":
		return 1
	case "info", "":
		return 0
	default:
		return -1
	}
}

// severityAtLeast reports whether sev meets min. An empty min accepts all.
func severityAtLeast(sev, minimum string) bool {
	return minimum == "" || severityRank(sev) >= severityRank(minimum)
}

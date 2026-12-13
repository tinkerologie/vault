package notify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// recorder is a test provider that records deliveries per channel name.
type recorder struct {
	mu        sync.Mutex
	sent      []string
	failFor   map[string]error
	block     chan struct{}
	inFlight  atomic.Int32
	maxFlight atomic.Int32
}

var testRecorder = &recorder{}

func init() {
	mustRegisterProvider(testProvider{typ: "testonly-recorder", rec: testRecorder})
	mustRegisterProvider(testProvider{typ: "testonly-endpoint", rec: &recorder{}, dest: []string{"server_url"}})
}

type testProvider struct {
	typ  string
	rec  *recorder
	dest []string
}

func (p testProvider) Type() string                { return p.typ }
func (p testProvider) Label() string               { return p.typ }
func (p testProvider) DestinationFields() []string { return p.dest }
func (p testProvider) Validate(Config) error       { return nil }
func (p testProvider) Send(_ context.Context, _ Env, cfg Config, _ Message) error {
	r := p.rec
	n := r.inFlight.Add(1)
	defer r.inFlight.Add(-1)
	for {
		m := r.maxFlight.Load()
		if n <= m || r.maxFlight.CompareAndSwap(m, n) {
			break
		}
	}
	r.mu.Lock()
	block := r.block
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	name := cfg.String("name")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, name)
	if err := r.failFor[name]; err != nil {
		return err
	}
	return nil
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent, r.failFor, r.block = nil, nil, nil
	r.maxFlight.Store(0)
}

func (r *recorder) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.sent)
	slices.Sort(out)
	return out
}

type fakeStore struct {
	mu        sync.Mutex
	channels  []db.NotificationChannel
	allow     map[int64][]int64
	listErr   error
	allowErr  error
	delivered map[int64]string
}

func (s *fakeStore) ListNotificationChannels() ([]db.NotificationChannel, error) {
	return s.channels, s.listErr
}

func (s *fakeStore) JobNotificationChannelIDs(jobID int64) ([]int64, error) {
	return s.allow[jobID], s.allowErr
}

func (s *fakeStore) RecordNotificationDelivery(id int64, _ time.Time, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delivered == nil {
		s.delivered = map[int64]string{}
	}
	s.delivered[id] = errMsg
	return nil
}

func channel(id int64, name string, events ...Event) db.NotificationChannel {
	keys := make([]string, len(events))
	for i, e := range events {
		keys[i] = string(e)
	}
	return db.NotificationChannel{ID: id, Name: name, Type: "testonly-recorder", Enabled: true, Events: keys, Config: `{"name":"` + name + `","token":"tok-` + name + `"}`}
}

func newTestDispatcher(t *testing.T, store *fakeStore) (*Dispatcher, *[]string) {
	t.Helper()
	testRecorder.reset()
	d := NewDispatcher(store, Env{})
	var logs []string
	var mu sync.Mutex
	d.logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	return d, &logs
}

func backup(status string) Message {
	m, _ := BackupMessage(BackupOutcome{JobName: "j", Status: status})
	return m
}

func TestDispatchRouting(t *testing.T) {
	all := []Event{EventBackupSuccess, EventBackupPartial, EventBackupFailure, EventRestoreSuccess, EventRestoreFailure, EventAnomaly}
	disabled := channel(4, "disabled", all...)
	disabled.Enabled = false
	pager := channel(3, "pager", EventBackupFailure, EventAnomaly)
	pager.MinAnomalySeverity = "critical"
	store := &fakeStore{
		channels: []db.NotificationChannel{channel(1, "ops", all...), channel(2, "chat", all...), pager, disabled},
		allow:    map[int64][]int64{7: {2, 3}},
	}
	for _, tc := range []struct {
		name  string
		msg   Message
		route Route
		want  []string
	}{
		{"no job selection reaches all subscribed", backup("failed"), Route{NotifyOn: "failure"}, []string{"chat", "ops", "pager"}},
		{"job selection restricts", backup("failed"), Route{JobID: 7, NotifyOn: "failure"}, []string{"chat", "pager"}},
		{"job without selection reaches all", backup("failed"), Route{JobID: 8, NotifyOn: "failure"}, []string{"chat", "ops", "pager"}},
		{"notify on never mutes everywhere", backup("failed"), Route{NotifyOn: "never"}, nil},
		{"notify on failure skips success", backup("completed"), Route{NotifyOn: "failure"}, nil},
		{"default policy is failure", backup("completed"), Route{}, nil},
		{"notify on always sends success", backup("completed"), Route{NotifyOn: "always,anomaly:any"}, []string{"chat", "ops"}},
		{"partial is a failure outcome", backup("partial"), Route{NotifyOn: "failure"}, []string{"chat", "ops"}},
		{"stalled is backup.failure", backup("stalled"), Route{NotifyOn: "failure"}, []string{"chat", "ops", "pager"}},
		{"restore ignores notify on", RestoreMessage("x", "", nil), Route{NotifyOn: "never"}, []string{"chat", "ops"}},
		{"warning anomaly below pager minimum", AnomalyMessage(AnomalyParams{Severity: "warning"}), Route{AnomalySeverity: "warning"}, []string{"chat", "ops"}},
		{"critical anomaly reaches pager", AnomalyMessage(AnomalyParams{Severity: "critical"}), Route{AnomalySeverity: "critical"}, []string{"chat", "ops", "pager"}},
		{"job-scoped anomaly follows selection", AnomalyMessage(AnomalyParams{Severity: "critical"}), Route{JobID: 7, AnomalySeverity: "critical"}, []string{"chat", "pager"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestDispatcher(t, store)
			d.Dispatch(tc.msg, tc.route)
			d.Wait()
			if got := testRecorder.names(); !slices.Equal(got, tc.want) {
				t.Fatalf("delivered to %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDispatchIsolatesFailuresAndRecordsStatus(t *testing.T) {
	store := &fakeStore{channels: []db.NotificationChannel{channel(1, "good", EventBackupFailure), channel(2, "bad", EventBackupFailure)}}
	d, logs := newTestDispatcher(t, store)
	testRecorder.failFor = map[string]error{"bad": errors.New("provider rejected tok-bad at https://x.example/hook/tok-bad")}
	d.Dispatch(backup("failed"), Route{})
	d.Wait()
	if got := testRecorder.names(); !slices.Equal(got, []string{"bad", "good"}) {
		t.Fatalf("delivered to %v", got)
	}
	if store.delivered[1] != "" {
		t.Fatalf("good channel status = %q", store.delivered[1])
	}
	if msg := store.delivered[2]; msg == "" || strings.Contains(msg, "tok-bad") {
		t.Fatalf("bad channel status = %q (must be set and redacted)", msg)
	}
	for _, l := range *logs {
		if strings.Contains(l, "tok-bad") {
			t.Fatalf("secret logged: %s", l)
		}
	}
}

func TestDispatchSkipsLockedChannelsWithWarning(t *testing.T) {
	locked := channel(2, "locked", EventBackupFailure)
	locked.Config = `{"name":"locked","token":"vault-sealed:v1:` + strings.Repeat("A", 40) + `"}`
	store := &fakeStore{channels: []db.NotificationChannel{channel(1, "open", EventBackupFailure), locked}}
	d, logs := newTestDispatcher(t, store)
	d.Dispatch(backup("failed"), Route{})
	d.Wait()
	if got := testRecorder.names(); !slices.Equal(got, []string{"open"}) {
		t.Fatalf("delivered to %v", got)
	}
	if !slices.ContainsFunc(*logs, func(l string) bool { return strings.Contains(l, "Credentials Locked") && strings.Contains(l, "locked") }) {
		t.Fatalf("no Credentials Locked warning in %v", *logs)
	}
}

func TestDispatchIsNonBlockingAndBounded(t *testing.T) {
	var channels []db.NotificationChannel
	for i := range 10 {
		channels = append(channels, channel(int64(i+1), fmt.Sprintf("c%02d", i), EventBackupFailure))
	}
	store := &fakeStore{channels: channels}
	d, _ := newTestDispatcher(t, store)
	release := make(chan struct{})
	testRecorder.block = release
	done := make(chan struct{})
	go func() {
		d.Dispatch(backup("failed"), Route{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Dispatch blocked on slow providers")
	}
	close(release)
	d.Wait()
	if n := len(testRecorder.names()); n != 10 {
		t.Fatalf("delivered %d, want 10", n)
	}
	if m := testRecorder.maxFlight.Load(); m > MaxConcurrentSends || m < 1 {
		t.Fatalf("max concurrent sends = %d, want 1..%d", m, MaxConcurrentSends)
	}
}

func TestDispatchStoreErrorsAndUnknownEvents(t *testing.T) {
	store := &fakeStore{listErr: errors.New("db down")}
	d, logs := newTestDispatcher(t, store)
	d.Dispatch(backup("failed"), Route{})
	store.listErr = nil
	store.channels = []db.NotificationChannel{channel(1, "x", EventBackupFailure)}
	store.allowErr = errors.New("db down")
	d.Dispatch(backup("failed"), Route{JobID: 3})
	d.Dispatch(Message{Event: "not.registered"}, Route{})
	d.Wait()
	if len(testRecorder.names()) != 0 || len(*logs) != 3 {
		t.Fatalf("sent %v, logs %v", testRecorder.names(), *logs)
	}
	var nilDispatcher *Dispatcher
	nilDispatcher.Dispatch(backup("failed"), Route{})
}

func TestSeverityAtLeast(t *testing.T) {
	for _, tc := range []struct {
		sev, minimum string
		want         bool
	}{
		{"info", "", true}, {"warning", "warning", true}, {"warning", "critical", false},
		{"critical", "info", true}, {"bogus", "info", false},
	} {
		if got := severityAtLeast(tc.sev, tc.minimum); got != tc.want {
			t.Errorf("severityAtLeast(%q,%q) = %v", tc.sev, tc.minimum, got)
		}
	}
}

// stuckProvider blocks until released or its context ends, for shutdown tests.
type stuckProvider struct{ release chan struct{} }

var stuck = stuckProvider{release: make(chan struct{})}

func init() { mustRegisterProvider(stuck) }

func (stuckProvider) Type() string                { return "testonly-stuck" }
func (stuckProvider) Label() string               { return "stuck" }
func (stuckProvider) DestinationFields() []string { return []string{} }
func (stuckProvider) Validate(Config) error       { return nil }
func (p stuckProvider) Send(ctx context.Context, _ Env, _ Config, _ Message) error {
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func stuckChannel(id int64) db.NotificationChannel {
	return db.NotificationChannel{ID: id, Name: "stuck", Type: "testonly-stuck", Enabled: true, Events: []string{string(EventAnomaly)}, Config: `{}`}
}

// Shutdown waits for deliveries already started, then refuses new ones.
func TestDispatcherShutdownDrainsInFlightDeliveries(t *testing.T) {
	store := &fakeStore{channels: []db.NotificationChannel{channel(1, "a", EventAnomaly)}}
	d, _ := newTestDispatcher(t, store)
	block := make(chan struct{})
	testRecorder.mu.Lock()
	testRecorder.block = block
	testRecorder.mu.Unlock()
	d.Dispatch(Message{Event: EventAnomaly}, Route{})
	done := make(chan error, 1)
	go func() { done <- d.Shutdown(context.Background()) }()
	select {
	case <-done:
		t.Fatal("Shutdown returned while a delivery was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	store.mu.Lock()
	_, recorded := store.delivered[1]
	store.mu.Unlock()
	if !recorded {
		t.Fatal("the drained delivery was not recorded")
	}
	d.Dispatch(Message{Event: EventAnomaly}, Route{})
	if got := testRecorder.names(); len(got) != 1 {
		t.Fatalf("a dispatch after Shutdown was sent: %v", got)
	}
}

// Shutdown gives up at its deadline, cancels what is left and records nothing
// further, so a stuck endpoint can't hold the daemon or write to a closed DB.
func TestDispatcherShutdownIsBounded(t *testing.T) {
	store := &fakeStore{channels: []db.NotificationChannel{stuckChannel(9)}}
	d, _ := newTestDispatcher(t, store)
	d.Dispatch(Message{Event: EventAnomaly}, Route{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := d.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("Shutdown overran its deadline")
	}
	d.Wait()
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.delivered[9]; ok {
		t.Fatal("a cancelled delivery was recorded after Shutdown")
	}
}

func TestNilDispatcherShutdown(t *testing.T) {
	var d *Dispatcher
	if err := d.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

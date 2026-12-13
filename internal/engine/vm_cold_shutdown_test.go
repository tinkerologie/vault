package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
)

// fakeColdDomain is an in-memory coldShutdownDomain. States are returned in
// order, then the last one repeats.
type fakeColdDomain struct {
	mu          sync.Mutex
	states      []libvirt.DomainState
	stateErr    error
	shutdownErr error
	destroyErr  error
	resumeErr   error
	createErr   error
	onState     func(n int)
	calls       []string
	stateCalls  int
	// After deadline, the first read still returns the scripted state (the
	// wait's last poll); later reads return final, or finalErr.
	deadline    time.Time
	final       libvirt.DomainState
	finalErr    error
	sawDeadline bool
	// finalDelay is how many further post-deadline reads still return the
	// scripted state before final takes over: a guest that finishes its
	// shutdown only after Vault's first check.
	finalDelay   int
	postDeadline int
}

func (f *fakeColdDomain) record(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

func (f *fakeColdDomain) count(c string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, got := range f.calls {
		if got == c {
			n++
		}
	}
	return n
}

func (f *fakeColdDomain) pastDeadlineReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.postDeadline
}

func (f *fakeColdDomain) Shutdown() error { f.record("shutdown"); return f.shutdownErr }
func (f *fakeColdDomain) Destroy(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.record("destroy")
	return f.destroyErr
}
func (f *fakeColdDomain) Resume() error { f.record("resume"); return f.resumeErr }
func (f *fakeColdDomain) Create() error { f.record("create"); return f.createErr }
func (f *fakeColdDomain) State() (libvirt.DomainState, error) {
	f.mu.Lock()
	f.stateCalls++
	n := f.stateCalls
	i := min(n-1, len(f.states)-1)
	s := f.states[i]
	hook := f.onState
	useFinal := false
	if !f.deadline.IsZero() && time.Now().After(f.deadline) {
		f.postDeadline++
		useFinal = f.postDeadline > 1+f.finalDelay
		f.sawDeadline = true
	}
	f.mu.Unlock()
	if useFinal {
		if f.finalErr != nil {
			return 0, f.finalErr
		}
		return f.final, nil
	}
	if hook != nil {
		hook(n)
	}
	if f.stateErr != nil {
		return 0, f.stateErr
	}
	return s, nil
}

// withFastColdPolling shrinks the poll interval and sets the default timeout
// for one test. Tests that call it must not run in parallel.
func withFastColdPolling(t *testing.T, defaultTimeout time.Duration) {
	t.Helper()
	oldTimeout, oldPoll := vmShutdownTimeout, vmShutdownPollInterval
	vmShutdownTimeout, vmShutdownPollInterval = defaultTimeout, time.Millisecond
	t.Cleanup(func() { vmShutdownTimeout, vmShutdownPollInterval = oldTimeout, oldPoll })
}

type forcedRecorder struct {
	mu     sync.Mutex
	events []VMForcedPoweroff
}

func (r *forcedRecorder) ctx(parent context.Context) context.Context {
	return WithVMForcedPoweroffReporter(parent, func(ev VMForcedPoweroff) {
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.mu.Unlock()
	})
}

func (r *forcedRecorder) all() []VMForcedPoweroff {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]VMForcedPoweroff(nil), r.events...)
}

func TestColdShutdownGracefulReportsNothing(t *testing.T) {
	for _, policy := range []ColdShutdownPolicy{{}, {Abort: true}} {
		withFastColdPolling(t, time.Minute)
		d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning, libvirt.DomainShutoff}}
		rec := &forcedRecorder{}
		if err := coldStopDomain(rec.ctx(context.Background()), d, "vm1", policy, noColdProgress); err != nil {
			t.Fatalf("abort=%v: %v", policy.Abort, err)
		}
		if d.count("destroy") != 0 || len(rec.all()) != 0 {
			t.Fatalf("abort=%v: graceful shutdown forced or reported: calls=%v events=%v", policy.Abort, d.calls, rec.all())
		}
	}
}

func TestColdShutdownTimeoutForceDestroysAndReports(t *testing.T) {
	withFastColdPolling(t, 20*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning, libvirt.DomainRunning}}
	// The destroy lands: the post-destroy wait sees shutoff.
	d.onState = func(int) {
		if d.count("destroy") > 0 {
			d.mu.Lock()
			d.states = []libvirt.DomainState{libvirt.DomainShutoff}
			d.stateCalls = 0
			d.mu.Unlock()
		}
	}
	rec := &forcedRecorder{}
	if err := coldStopDomain(rec.ctx(context.Background()), d, "vm1", ColdShutdownPolicy{}, noColdProgress); err != nil {
		t.Fatal(err)
	}
	if d.count("destroy") != 1 {
		t.Fatalf("calls = %v", d.calls)
	}
	ev := rec.all()
	if len(ev) != 1 || ev[0].VM != "vm1" || ev[0].Timeout != 20*time.Millisecond || ev[0].Reason == "" {
		t.Fatalf("forced power-off events = %+v", ev)
	}
}

func TestColdShutdownRefusedRequestForceReports(t *testing.T) {
	withFastColdPolling(t, time.Minute)
	d := &fakeColdDomain{shutdownErr: errors.New("no ACPI"), states: []libvirt.DomainState{libvirt.DomainShutoff}}
	rec := &forcedRecorder{}
	if err := coldStopDomain(rec.ctx(context.Background()), d, "vm1", ColdShutdownPolicy{}, noColdProgress); err != nil {
		t.Fatal(err)
	}
	if ev := rec.all(); len(ev) != 1 || !strings.Contains(ev[0].Reason, "no ACPI") {
		t.Fatalf("events = %+v", ev)
	}
}

func TestColdShutdownForceDestroyFailureIsNotReportedAsForced(t *testing.T) {
	withFastColdPolling(t, 5*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}, destroyErr: errors.New("busy")}
	rec := &forcedRecorder{}
	err := coldStopDomain(rec.ctx(context.Background()), d, "vm1", ColdShutdownPolicy{}, noColdProgress)
	if err == nil || !strings.HasPrefix(err.Error(), "forcing domain stop for cold backup: busy") {
		t.Fatalf("err = %v", err)
	}
	if len(rec.all()) != 0 {
		t.Fatalf("a failed destroy was reported as a forced power-off: %+v", rec.all())
	}
	d2 := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}, shutdownErr: errors.New("boom"), destroyErr: errors.New("busy")}
	err = coldStopDomain(context.Background(), d2, "vm1", ColdShutdownPolicy{}, noColdProgress)
	if err == nil || err.Error() != "stopping domain for cold backup: shutdown failed: boom; destroy failed: busy" {
		t.Fatalf("err = %v", err)
	}
}

// A non-default timeout must be the one the wait uses: with a one-hour
// default, a one-second Job timeout still escalates after about a second.
func TestColdShutdownUsesTheJobTimeout(t *testing.T) {
	withFastColdPolling(t, time.Hour)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}}
	start := time.Now()
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{Timeout: time.Second, Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("waited %s: the Job timeout was ignored", elapsed)
	}
	if aborted.Timeout != time.Second {
		t.Fatalf("reported timeout = %s", aborted.Timeout)
	}
}

func TestColdShutdownTimeoutAbortLeavesARunningVM(t *testing.T) {
	withFastColdPolling(t, 5*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}}
	rec := &forcedRecorder{}
	err := coldStopDomain(rec.ctx(context.Background()), d, "win11", ColdShutdownPolicy{Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) || !errors.Is(err, ErrVMShutdownAborted) {
		t.Fatalf("err = %v", err)
	}
	if aborted.VM != "win11" || aborted.FinalState != "running" || aborted.RestoreErr != nil {
		t.Fatalf("aborted = %+v", aborted)
	}
	for _, want := range []string{"win11", "did not shut down within 5ms", "abort", "running"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	for _, c := range []string{"destroy", "resume", "create"} {
		if d.count(c) != 0 {
			t.Fatalf("abort issued %s: %v", c, d.calls)
		}
	}
	if d.count("shutdown") != 1 || len(rec.all()) != 0 {
		t.Fatalf("calls=%v events=%v", d.calls, rec.all())
	}
}

func TestColdShutdownAbortNeverTouchesAShuttingDownVM(t *testing.T) {
	withFastColdPolling(t, 5*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainShutdown}}
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) || aborted.FinalState != "shutdown" {
		t.Fatalf("err = %v", err)
	}
	if d.count("shutdown") != 1 || d.count("destroy") != 0 || d.count("create") != 0 || d.count("resume") != 0 {
		t.Fatalf("calls = %v", d.calls)
	}
}

func TestColdShutdownAbortReturnsTheVMToRunning(t *testing.T) {
	for _, tc := range []struct {
		name        string
		final       libvirt.DomainState
		finalDelay  int
		failCreate  bool
		wantCreate  int
		wantState   string
		wantRestart bool
		wantMsg     string
	}{
		{name: "shut off at the first check is started again", final: libvirt.DomainShutoff,
			wantCreate: 1, wantState: "shutoff", wantRestart: true, wantMsg: "finished shutting down after the timeout, so Vault started it again"},
		// The request cannot be withdrawn: a guest still running at the
		// first check may finish later, and Vault keeps watching for it.
		{name: "running at the check, shut off later, is started again", final: libvirt.DomainShutoff, finalDelay: 3,
			wantCreate: 1, wantState: "shutoff", wantRestart: true, wantMsg: "started it again"},
		{name: "restart fails", final: libvirt.DomainShutoff, failCreate: true,
			wantCreate: 1, wantState: "shutoff", wantMsg: "starting it again failed: restarting VM: nope"},
		// Vault never pauses a guest on the cold path, so a paused one was
		// paused by someone else (or by qemu on an I/O error): leave it.
		{name: "paused guest is left paused", final: libvirt.DomainPaused,
			wantState: "paused", wantMsg: "Vault did not pause it and left it paused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withFastColdPolling(t, 50*time.Millisecond)
			d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}, deadline: time.Now().Add(50 * time.Millisecond),
				final: tc.final, finalDelay: tc.finalDelay}
			if tc.failCreate {
				d.createErr = errors.New("nope")
			}
			err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{Abort: true}, noColdProgress)
			var aborted *VMShutdownAbortedError
			if !errors.As(err, &aborted) {
				t.Fatalf("err = %v", err)
			}
			if d.count("create") != tc.wantCreate || d.count("resume") != 0 || d.count("destroy") != 0 || d.count("shutdown") != 1 {
				t.Fatalf("calls = %v", d.calls)
			}
			if aborted.FinalState != tc.wantState || aborted.Restarted != tc.wantRestart || (tc.failCreate != (aborted.RestoreErr != nil)) {
				t.Fatalf("aborted = %+v", aborted)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("message %q lacks %q", err, tc.wantMsg)
			}
		})
	}
}

// A guest still running when Vault stops watching may yet finish the
// shutdown it was asked for; the message says so rather than calling it
// running.
func TestColdShutdownAbortWarnsTheGuestMayStillShutDown(t *testing.T) {
	withFastColdPolling(t, 5*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}}
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) || aborted.Watched != 5*time.Millisecond {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "may still finish shutting down") || d.count("create") != 0 {
		t.Fatalf("message %q calls %v", err, d.calls)
	}
}

// The watch is bounded: never longer than five minutes, even for a long
// Job timeout.
func TestColdShutdownAbortWatchIsBounded(t *testing.T) {
	if got := abortWatch(time.Hour); got != 5*time.Minute {
		t.Fatalf("abortWatch(1h) = %s", got)
	}
	if got := abortWatch(90 * time.Second); got != 90*time.Second {
		t.Fatalf("abortWatch(90s) = %s", got)
	}
}

// The watch runs after a cancel too: Vault's own request may still power
// the guest off, so it must be able to start it again.
func TestColdShutdownAbortWatchOutlivesACancel(t *testing.T) {
	withFastColdPolling(t, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}, deadline: time.Now().Add(50 * time.Millisecond),
		final: libvirt.DomainShutoff, finalDelay: 2}
	d.onState = func(int) {
		if d.pastDeadlineReads() > 1 {
			cancel()
		}
	}
	defer cancel()
	err := coldStopDomain(ctx, d, "vm1", ColdShutdownPolicy{Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) || !aborted.Restarted || d.count("create") != 1 {
		t.Fatalf("err = %v calls = %v", err, d.calls)
	}
}

func TestColdShutdownAbortReportsAnUnreadableFinalState(t *testing.T) {
	withFastColdPolling(t, 5*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}, deadline: time.Now().Add(5 * time.Millisecond), finalErr: errors.New("rpc")}
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) || aborted.FinalState != "unknown" || d.count("destroy") != 0 {
		t.Fatalf("err = %v calls = %v", err, d.calls)
	}
}

func TestColdShutdownAbortOnRefusedRequest(t *testing.T) {
	withFastColdPolling(t, time.Minute)
	d := &fakeColdDomain{shutdownErr: errors.New("no ACPI"), states: []libvirt.DomainState{libvirt.DomainRunning}}
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{Abort: true}, noColdProgress)
	var aborted *VMShutdownAbortedError
	if !errors.As(err, &aborted) || !strings.Contains(err.Error(), "refused the shutdown request: no ACPI") {
		t.Fatalf("err = %v", err)
	}
	if d.count("destroy") != 0 {
		t.Fatalf("calls = %v", d.calls)
	}
}

// Cancellation outranks the timeout under both policies: an operator cancel
// never escalates to a forced stop and is never reported as an abort.
func TestColdShutdownCancelDuringWaitNeverForces(t *testing.T) {
	for _, policy := range []ColdShutdownPolicy{{}, {Abort: true}} {
		withFastColdPolling(t, time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}}
		d.onState = func(n int) {
			if n == 3 {
				cancel()
			}
		}
		rec := &forcedRecorder{}
		err := coldStopDomain(rec.ctx(ctx), d, "vm1", policy, noColdProgress)
		cancel()
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrVMShutdownAborted) {
			t.Fatalf("abort=%v: err = %v", policy.Abort, err)
		}
		if d.count("destroy") != 0 || d.count("create") != 0 || d.count("resume") != 0 || len(rec.all()) != 0 {
			t.Fatalf("abort=%v: calls=%v events=%v", policy.Abort, d.calls, rec.all())
		}
	}
}

// A cancel arriving exactly as the deadline passes still wins.
func TestColdShutdownCancelAtTheDeadlineNeverForces(t *testing.T) {
	withFastColdPolling(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}}
	d.onState = func(int) { cancel() }
	err := coldStopDomain(ctx, d, "vm1", ColdShutdownPolicy{Timeout: time.Nanosecond}, noColdProgress)
	if !errors.Is(err, context.Canceled) || d.count("destroy") != 0 {
		t.Fatalf("err=%v calls=%v", err, d.calls)
	}
}

func TestColdShutdownWaitStateErrorIsFatal(t *testing.T) {
	withFastColdPolling(t, time.Minute)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}, stateErr: errors.New("rpc")}
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{}, noColdProgress)
	if err == nil || err.Error() != "waiting for domain vm1 to shut off: rpc" || d.count("destroy") != 0 {
		t.Fatalf("err=%v calls=%v", err, d.calls)
	}
}

func TestColdShutdownPolicyFromSettings(t *testing.T) {
	withFastColdPolling(t, 5*time.Minute)
	for _, tc := range []struct {
		name     string
		settings map[string]any
		want     ColdShutdownPolicy
		wantWait time.Duration
	}{
		{name: "absent keeps the built-in default and force", settings: nil, wantWait: 5 * time.Minute},
		{name: "int seconds", settings: map[string]any{"vm_shutdown_timeout_seconds": 90}, want: ColdShutdownPolicy{Timeout: 90 * time.Second}, wantWait: 90 * time.Second},
		{name: "json number and abort", settings: map[string]any{"vm_shutdown_timeout_seconds": float64(600), "vm_shutdown_failure_policy": "abort"},
			want: ColdShutdownPolicy{Timeout: 600 * time.Second, Abort: true}, wantWait: 600 * time.Second},
		{name: "int64 seconds, force", settings: map[string]any{"vm_shutdown_timeout_seconds": int64(45), "vm_shutdown_failure_policy": "force"},
			want: ColdShutdownPolicy{Timeout: 45 * time.Second}, wantWait: 45 * time.Second},
		{name: "above the ceiling is capped", settings: map[string]any{"vm_shutdown_timeout_seconds": 99999}, want: ColdShutdownPolicy{Timeout: 99999 * time.Second}, wantWait: time.Hour},
		{name: "zero or junk uses the default", settings: map[string]any{"vm_shutdown_timeout_seconds": "x", "vm_shutdown_failure_policy": "explode"}, wantWait: 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ColdShutdownPolicyFromSettings(tc.settings)
			if got != tc.want || got.wait() != tc.wantWait {
				t.Fatalf("got %+v wait %s, want %+v wait %s", got, got.wait(), tc.want, tc.wantWait)
			}
		})
	}
}

func TestVMForcedPoweroffReporterIsOptional(t *testing.T) {
	ReportVMForcedPoweroff(context.Background(), VMForcedPoweroff{VM: "x"})
	WithVMForcedPoweroffReporter(context.Background(), nil)
	ReportVMForcedPoweroff(WithVMForcedPoweroffReporter(context.Background(), nil), VMForcedPoweroff{VM: "x"})
}

func TestDomainStateNames(t *testing.T) {
	if domainStateString(libvirt.DomainPaused) != "paused" || domainStateString(libvirt.DomainState(99)) != "unknown" {
		t.Fatal("unexpected state names")
	}
}

func noColdProgress(string, int, string) {}

func TestColdShutdownPostDestroyWaitFailureIsReturned(t *testing.T) {
	withFastColdPolling(t, 5*time.Millisecond)
	d := &fakeColdDomain{states: []libvirt.DomainState{libvirt.DomainRunning}}
	d.onState = func(int) {
		if d.count("destroy") > 0 {
			d.mu.Lock()
			d.stateErr = errors.New("rpc")
			d.mu.Unlock()
		}
	}
	err := coldStopDomain(context.Background(), d, "vm1", ColdShutdownPolicy{}, noColdProgress)
	if err == nil || err.Error() != "waiting for domain vm1 to shut off: rpc" {
		t.Fatalf("err = %v", err)
	}
}

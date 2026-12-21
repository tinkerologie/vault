package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestNFSSystem returns an nfsSystem private to t, so no other test's
// background unmount retry can call its fakes or race on them (#981). Its
// mount is refused and its unmount succeeds until the test sets its own
// fakes, which it must do before the first adapter uses the system. When t
// ends, the system stops: its background retry ends, and the test fails if a
// goroutine the system started is still running.
func newTestNFSSystem(t *testing.T) *nfsSystem {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &nfsSystem{
		mountContext: func(context.Context, ...string) ([]byte, error) {
			return nil, errors.New("mount refused in test")
		},
		unmount: func(context.Context, string) error { return nil },
		ctx:     ctx,
	}
	t.Cleanup(func() {
		s.mu.Lock()
		cancel()
		s.mu.Unlock()
		deadline := time.Now().Add(10 * time.Second)
		for s.runningCount() > 0 {
			if time.Now().After(deadline) {
				t.Errorf("%d NFS background goroutine(s) outlived the test", s.runningCount())
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	return s
}

func (s *nfsSystem) runningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// waitIdle waits until no background retry of failed unmounts runs on s.
func (s *nfsSystem) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		s.mu.Lock()
		idle := !s.cleaning
		s.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background NFS unmount retry did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *nfsSystem) pendingDirs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.pending...)
}

// Every production adapter runs the real mount commands, and the shared
// system's background work is never stopped.
func TestNFSDefaultSystemRunsTheMountCommands981(t *testing.T) {
	a, err := NewNFSAdapter(NFSConfig{Host: "h", Export: "/exp"})
	if err != nil {
		t.Fatal(err)
	}
	if a.system() != defaultNFSSystem {
		t.Fatal("a new adapter does not use the default NFS system")
	}
	if defaultNFSSystem.mount != nil || defaultNFSSystem.ctx.Done() != nil {
		t.Fatal("the default NFS system has a test mount or a stoppable context")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	// A cancelled context stops before mount(8) or umount(8) is started.
	if _, err := defaultNFSSystem.mountContext(cancelled, "-t", "nfs"); !errors.Is(err, context.Canceled) {
		t.Fatalf("mount = %v; want the cancel", err)
	}
	if err := defaultNFSSystem.unmount(cancelled, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("unmount = %v; want the cancel", err)
	}
	// Nothing is queued on the shared system, so this has nothing to retry.
	CleanupPendingNFSMounts()
}

// A failed unmount is retried with the unmount of the system that queued it,
// never with another system's: one test's retry cannot call another test's
// fake (#981).
func TestNFSSystemsKeepTheirPendingUnmountsApart981(t *testing.T) {
	sysA, sysB := newTestNFSSystem(t), newTestNFSSystem(t)
	var aCalls, bCalls atomic.Int32
	sysA.unmount = func(context.Context, string) error {
		if aCalls.Add(1) == 1 {
			return errors.New("device or resource busy")
		}
		return nil
	}
	sysB.unmount = func(context.Context, string) error { bCalls.Add(1); return nil }

	a, dirA := newPreMountedNFSAdapter(t)
	a.sys = sysA
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if got := sysA.pendingDirs(); len(got) != 1 || got[0] != dirA {
		t.Fatalf("system A pending = %v; want %s", got, dirA)
	}

	b, _ := newPreMountedNFSAdapter(t)
	b.sys = sysB
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	sysB.waitIdle(t)
	if got := bCalls.Load(); got != 1 {
		t.Fatalf("system B unmounts = %d; want only its own", got)
	}
	if got := sysA.pendingDirs(); len(got) != 1 {
		t.Fatalf("system B's Close touched system A's queue: %v", got)
	}

	sysA.triggerCleanup()
	sysA.waitIdle(t)
	if got := aCalls.Load(); got != 2 {
		t.Fatalf("system A unmounts = %d; want the retry", got)
	}
	if got := sysA.pendingDirs(); len(got) != 0 {
		t.Fatalf("system A pending after the retry = %v", got)
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("retried mount dir still there: %v", err)
	}
}

// Stopping a system ends its background retry: the unmount it runs is
// cancelled, the directories it did not reach stay queued, and no goroutine
// outlives the stop.
func TestNFSPendingRetryStopsWithItsSystem981(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	entered := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	s := &nfsSystem{
		unmount: func(ctx context.Context, _ string) error {
			calls.Add(1)
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return ctx.Err()
		},
		ctx: ctx,
	}
	root := t.TempDir()
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	s.recordPending(first)
	s.recordPending(second)
	s.recordPending("") // no mount point: nothing to queue
	s.triggerCleanup()
	<-entered

	s.mu.Lock()
	cancel()
	s.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for s.runningCount() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the background retry did not stop")
		}
		time.Sleep(time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("unmount calls = %d; want the retry to stop after the cancelled one", got)
	}
	if got := s.pendingDirs(); len(got) != 2 {
		t.Fatalf("pending = %v; want both directories kept", got)
	}
	// A stopped system starts no new retry.
	s.triggerCleanup()
	if s.runningCount() != 0 {
		t.Fatal("a stopped system started a retry")
	}
}

// A mount that ignores its context and succeeds after the caller gave up is
// unmounted by the system's own goroutine, which the system tracks so the
// test can tell when it has ended.
func TestNFSLateMountIsUnmountedOnItsSystem981(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	sys := newTestNFSSystem(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var mountDir atomic.Value
	sys.mount = func(args ...string) ([]byte, error) {
		mountDir.Store(args[len(args)-1])
		close(entered)
		<-release
		return nil, nil
	}
	unmounted := make(chan string, 1)
	sys.unmount = func(_ context.Context, dir string) error { unmounted <- dir; return nil }
	a, err := NewNFSAdapter(NFSConfig{Host: "nas.invalid", Export: "/export"})
	if err != nil {
		t.Fatal(err)
	}
	a.sys = sys

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.mountContext(ctx) }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("mount = %v; want the cancel", err)
	}
	close(release)
	dir := <-unmounted
	if want := mountDir.Load(); dir != want {
		t.Fatalf("unmounted %q; want the late mount %q", dir, want)
	}
	deadline := time.Now().Add(5 * time.Second)
	for sys.runningCount() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the late mount's goroutine did not end")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("late mount dir still there: %v", err)
	}
	if got := sys.pendingDirs(); len(got) != 0 {
		t.Fatalf("pending = %v; want none after a clean unmount", got)
	}
}

package cli

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/scheduler"
)

func TestDaemonWorkersJoinBlockedLoop(t *testing.T) {
	d := openTestDB(t)
	path := filepath.Join(t.TempDir(), "final.db")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiting, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		workers := daemonWorkers{
			scheduler: scheduler.New(d, func(int64) {}),
			snapshots: db.NewSnapshotManager(d, path, path),
			evaluator: anomaly.NewEvaluator(d, nil, &anomaly.Registry{}, anomaly.RealClock{}),
			throttle: func(ctx context.Context) {
				<-ctx.Done()
				close(waiting)
				<-release
			},
		}
		shutdown := workers.start(ctx)
		cancel()
		<-waiting
		shutdown.WaitForDispatch()
		joined := make(chan struct{})
		go func() {
			shutdown.Join()
			close(joined)
		}()
		synctest.Wait()
		select {
		case <-joined:
			t.Fatal("worker cleanup finished before the in-flight work completed")
		default:
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("snapshot appeared before the worker finished: %v", err)
		}
		unblock()
		<-joined
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("final snapshot missing after join: %v", err)
		}
	})
}

func TestDaemonWorkersWaitForRestoreRequestExpiryBeforeFinalSnapshot(t *testing.T) {
	d := openTestDB(t)
	path := filepath.Join(t.TempDir(), "final.db")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		expiring, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		workers := daemonWorkers{
			scheduler: scheduler.New(d, func(int64) {}),
			snapshots: db.NewSnapshotManager(d, path, path),
			restoreRequestExpiry: func(ctx context.Context) error {
				close(expiring)
				<-ctx.Done()
				<-release
				return ctx.Err()
			},
		}
		shutdown := workers.start(ctx)
		<-expiring
		cancel()
		shutdown.WaitForDispatch()
		joined := make(chan struct{})
		go func() {
			shutdown.Join()
			close(joined)
		}()
		synctest.Wait()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("snapshot appeared before expiry finished: %v", err)
		}
		unblock()
		<-joined
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("final snapshot missing after expiry joined: %v", err)
		}
	})
}

func TestRunPeriodicSnapshotsSavesOnTick(t *testing.T) {
	d := openTestDB(t)
	path := filepath.Join(t.TempDir(), "periodic.db")
	sm := db.NewSnapshotManager(d, path, path)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			runPeriodicSnapshots(ctx, sm)
		}()

		time.Sleep(30 * time.Minute)
		synctest.Wait()

		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected periodic snapshot at %s after 30m tick: %v", path, err)
		}

		cancel()
		<-done
	})
}

// fakeNotifications records the deadline Shutdown was given and when it ran.
type fakeNotifications struct {
	called   chan time.Duration
	release  chan struct{}
	snapshot string
	sawSnap  bool
	err      error
}

func (f *fakeNotifications) Shutdown(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	_, err := os.Stat(f.snapshot)
	f.sawSnap = err == nil
	f.called <- time.Until(deadline)
	<-f.release
	return f.err
}

// A drain that runs out of time is logged and the final snapshot still runs.
func TestDaemonWorkersSnapshotAfterAbandonedNotifications(t *testing.T) {
	d := openTestDB(t)
	path := filepath.Join(t.TempDir(), "final.db")
	n := &fakeNotifications{called: make(chan time.Duration, 1), release: make(chan struct{}), snapshot: path, err: context.DeadlineExceeded}
	close(n.release)
	ctx, cancel := context.WithCancel(t.Context())
	workers := daemonWorkers{
		scheduler:     scheduler.New(d, func(int64) {}),
		snapshots:     db.NewSnapshotManager(d, path, path),
		notifications: n,
	}
	shutdown := workers.start(ctx)
	cancel()
	shutdown.WaitForDispatch()
	shutdown.Join()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("final snapshot missing after an abandoned drain: %v", err)
	}
}

// Notification deliveries still in flight are drained, within a bounded
// wait, before the final snapshot so their status reaches flash (#783).
func TestDaemonWorkersDrainNotificationsBeforeFinalSnapshot(t *testing.T) {
	d := openTestDB(t)
	path := filepath.Join(t.TempDir(), "final.db")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		n := &fakeNotifications{called: make(chan time.Duration, 1), release: make(chan struct{}), snapshot: path}
		workers := daemonWorkers{
			scheduler:     scheduler.New(d, func(int64) {}),
			snapshots:     db.NewSnapshotManager(d, path, path),
			notifications: n,
		}
		shutdown := workers.start(ctx)
		cancel()
		shutdown.WaitForDispatch()
		joined := make(chan struct{})
		go func() {
			shutdown.Join()
			close(joined)
		}()
		budget := <-n.called
		if budget <= 0 || budget > notificationDrainTimeout {
			t.Fatalf("drain budget = %v, want within %v", budget, notificationDrainTimeout)
		}
		if n.sawSnap {
			t.Fatal("final snapshot was written before notifications drained")
		}
		close(n.release)
		<-joined
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("final snapshot missing: %v", err)
		}
	})
}

// fakeDeadMansSwitch records that its loop ran and stopped, and the drain.
type fakeDeadMansSwitch struct {
	running  chan struct{}
	stopped  chan struct{}
	drained  chan time.Duration
	snapshot string
	sawSnap  bool
}

func (f *fakeDeadMansSwitch) Run(ctx context.Context) {
	close(f.running)
	<-ctx.Done()
	close(f.stopped)
}

func (f *fakeDeadMansSwitch) Shutdown(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	_, err := os.Stat(f.snapshot)
	f.sawSnap = err == nil
	f.drained <- time.Until(deadline)
	return nil
}

// The Global check-in loop runs with the daemon and stops on shutdown; the
// per-Job check-ins drain, bounded, before the final snapshot.
func TestDaemonWorkersRunAndStopDeadMansSwitch(t *testing.T) {
	d := openTestDB(t)
	path := filepath.Join(t.TempDir(), "final.db")
	sw := &fakeDeadMansSwitch{running: make(chan struct{}), stopped: make(chan struct{}), drained: make(chan time.Duration, 1), snapshot: path}
	ctx, cancel := context.WithCancel(t.Context())
	workers := daemonWorkers{
		scheduler:      scheduler.New(d, func(int64) {}),
		snapshots:      db.NewSnapshotManager(d, path, path),
		deadMansSwitch: sw,
	}
	shutdown := workers.start(ctx)
	select {
	case <-sw.running:
	case <-time.After(5 * time.Second):
		t.Fatal("dead man's switch loop did not start")
	}
	cancel()
	shutdown.WaitForDispatch()
	shutdown.Join()
	select {
	case <-sw.stopped:
	default:
		t.Fatal("Join returned before the loop stopped")
	}
	budget := <-sw.drained
	if budget <= 0 || budget > notificationDrainTimeout {
		t.Fatalf("drain budget = %v", budget)
	}
	if sw.sawSnap {
		t.Fatal("final snapshot written before the per-Job check-ins drained")
	}
}

package cli

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/scheduler"
)

type fakeDrillSchedule struct{ running, stopped chan struct{} }

func (f *fakeDrillSchedule) Run(ctx context.Context) {
	close(f.running)
	<-ctx.Done()
	close(f.stopped)
}

// The drill schedule runs with the daemon and Join waits for it to stop
// (#795).
func TestDaemonWorkersRunAndStopDrillSchedule(t *testing.T) {
	d := openTestDB(t)
	ds := &fakeDrillSchedule{running: make(chan struct{}), stopped: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	shutdown := daemonWorkers{scheduler: scheduler.New(d, func(int64) {}), drillSchedule: ds}.start(ctx)
	select {
	case <-ds.running:
	case <-time.After(5 * time.Second):
		t.Fatal("drill schedule did not start")
	}
	cancel()
	shutdown.WaitForDispatch()
	shutdown.Join()
	select {
	case <-ds.stopped:
	default:
		t.Fatal("Join returned before the drill schedule stopped")
	}
}

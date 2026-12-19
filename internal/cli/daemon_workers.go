package cli

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/api"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/discovery"
	"github.com/tinkerologie/vault/internal/scheduler"
)

// daemonWorkers owns work shared by the daemon and replica. The API runtime
// cancels its context when serving stops and calls the returned join before
// the CLI closes the database.
type daemonWorkers struct {
	scheduler            *scheduler.Scheduler
	restoreRequestExpiry func(context.Context) error
	throttle             func(context.Context)
	snapshots            *db.SnapshotManager
	evaluator            *anomaly.Evaluator
	// notifications drains Notification Channel deliveries at shutdown.
	notifications interface {
		Shutdown(context.Context) error
	}
	// deadMansSwitch runs the Global check-in loop and drains per-Job
	// check-ins at shutdown (#788). Nil on replicas.
	deadMansSwitch interface {
		Run(context.Context)
		Shutdown(context.Context) error
	}
	// drillSchedule runs scheduled Restore Drills until shutdown (#795).
	// Nil on replicas, which never drill.
	drillSchedule interface {
		Run(context.Context)
	}
	// icons fetches remote container icons Unraid has not cached (#949).
	// Nil on replicas, which serve no icons.
	icons interface {
		Run(context.Context)
	}
	heartbeatPath string
	discovery     bool
	addr          string
	tls           bool
}

// notificationDrainTimeout bounds the shutdown wait for in-flight
// Notification Channel deliveries. rc.vault allows the daemon 45 seconds
// after SIGTERM before escalating, shared with the runner drain and the
// final flush.
const notificationDrainTimeout = 5 * time.Second

func (w daemonWorkers) run(ctx context.Context, srv *api.Server) error {
	// Preserve the immediate first write even if the listener or TLS
	// credentials fail. The CLI owns and joins this startup worker.
	if w.heartbeatPath != "" {
		stopHeartbeat := daemonStartHeartbeat(ctx, w.heartbeatPath, version)
		defer stopHeartbeat()
	}
	return srv.Run(ctx, w.start)
}

func (w daemonWorkers) start(ctx context.Context) api.WorkerShutdown {
	var loops sync.WaitGroup
	if w.evaluator != nil {
		w.evaluator.Start()
		loops.Go(func() { runAnomalyTrendTicker(ctx, w.evaluator) })
	}
	schedulerDone := make(chan struct{})
	if err := w.scheduler.Start(); err != nil {
		log.Printf("Warning: scheduler failed to start: %v", err)
		close(schedulerDone)
	} else {
		go func() {
			defer close(schedulerDone)
			<-ctx.Done()
			w.scheduler.Stop()
		}()
	}

	if w.throttle != nil {
		loops.Go(func() { w.throttle(ctx) })
	}
	if w.restoreRequestExpiry != nil {
		loops.Go(func() { runRestoreRequestExpiry(ctx, time.Minute, w.restoreRequestExpiry) })
	}
	if w.snapshots != nil {
		loops.Go(func() { runPeriodicSnapshots(ctx, w.snapshots) })
	}
	if w.deadMansSwitch != nil {
		// One goroutine on a timer: StartupDelay, then the configured
		// interval (5m to 24h). Stops with ctx.
		loops.Go(func() { w.deadMansSwitch.Run(ctx) })
	}
	if w.drillSchedule != nil {
		// Idle until a drill is due; stops waiting drills with ctx.
		loops.Go(func() { w.drillSchedule.Run(ctx) })
	}
	if w.icons != nil {
		// Syncs at start and every few minutes; stops with ctx.
		loops.Go(func() { w.icons.Run(ctx) })
	}
	joinDiscovery := startDiscovery(ctx, w.discovery, w.addr, w.tls)
	return api.WorkerShutdown{
		WaitForDispatch: func() { <-schedulerDone },
		Join: func() {
			loops.Wait()
			joinDiscovery()
			if w.evaluator != nil {
				_ = w.evaluator.Drain(context.WithoutCancel(ctx))
			}
			// The runner and evaluator are done, so nothing new is sent.
			// Give deliveries already started a short, bounded wait so
			// their status is in the final snapshot.
			if w.notifications != nil {
				drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notificationDrainTimeout)
				if err := w.notifications.Shutdown(drainCtx); err != nil {
					log.Printf("Warning: notification deliveries still running at shutdown were abandoned: %v", err)
				}
				cancel()
			}
			if w.deadMansSwitch != nil {
				drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notificationDrainTimeout)
				if err := w.deadMansSwitch.Shutdown(drainCtx); err != nil {
					log.Printf("Warning: Dead Man's Switch check-ins still running at shutdown were abandoned: %v", err)
				}
				cancel()
			}
			if w.snapshots != nil {
				if err := w.snapshots.Close(); err != nil {
					log.Printf("Warning: final snapshot save failed: %v", err)
				}
			}
		},
	}
}

func runRestoreRequestExpiry(ctx context.Context, interval time.Duration, reconcile func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := reconcile(ctx); err != nil && ctx.Err() == nil {
				log.Printf("Warning: Restore Request expiry reconciliation failed: %v", err)
			}
		}
	}
}

// runPeriodicSnapshots refreshes the pool snapshot. The snapshot manager
// throttles the USB shadow copy to at most one write per hour.
func runPeriodicSnapshots(ctx context.Context, snapshots *db.SnapshotManager) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := snapshots.SaveSnapshotAndUSBBackupContext(ctx); err != nil && ctx.Err() == nil {
				log.Printf("Warning: periodic snapshot save failed: %v", err)
			}
		}
	}
}

// startDiscovery advertises non-loopback listeners unless mDNS was disabled.
func startDiscovery(ctx context.Context, enabled bool, addr string, tlsEnabled bool) func() {
	if !enabled {
		log.Println("discovery: mDNS advertisement disabled by configuration (--mdns=false)")
		return func() {}
	}
	return discovery.New(addr, version, tlsEnabled).Start(ctx)
}

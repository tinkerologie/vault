package cli

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/api"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/fsstat"
	"github.com/tinkerologie/vault/internal/scheduler"
)

func TestDaemonShutdown_PreShutdownHookAndWorkersJoinDeduplication(t *testing.T) {
	t.Run("idle shutdown flushes primary and USB shadow once", func(t *testing.T) {
		dir := t.TempDir()
		d, err := db.Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		if err := d.SetSetting("log_level", "debug"); err != nil {
			t.Fatal(err)
		}

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := db.NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		srv := api.NewServer(d, api.ServerConfig{Addr: "127.0.0.1:0"})
		var preDrainSnap, preDrainUSB os.FileInfo
		srv.SetPreShutdownHook(func() {
			if err := sm.FlushBeforeShutdown(); err != nil {
				t.Errorf("FlushBeforeShutdown: %v", err)
			}
			var err error
			preDrainSnap, err = os.Stat(snapPath)
			if err != nil {
				t.Errorf("stat primary after PreShutdownHook: %v", err)
			}
			preDrainUSB, err = os.Stat(usbPath)
			if err != nil {
				t.Errorf("stat USB after PreShutdownHook: %v", err)
			}
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		workerStarted := make(chan struct{})
		workers := daemonWorkers{
			scheduler: scheduler.New(d, func(int64) {}),
			snapshots: sm,
			throttle: func(wctx context.Context) {
				close(workerStarted)
				<-wctx.Done()
			},
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- workers.run(ctx, srv)
		}()
		<-workerStarted
		cancel()
		if err := <-errCh; err != nil && err.Error() != "http: Server closed" {
			t.Fatalf("workers.run: %v", err)
		}

		if got := statFSCount.Load(); got != 1 {
			t.Fatalf("usbStatFS calls = %d, want 1", got)
		}
		postSnap, err := os.Stat(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		postUSB, err := os.Stat(usbPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(preDrainSnap, postSnap) {
			t.Error("primary snapshot rewritten by Close after idle drain")
		}
		if !os.SameFile(preDrainUSB, postUSB) {
			t.Error("USB shadow rewritten by Close after idle drain")
		}
	})

	t.Run("drain write during worker exit triggers final flush", func(t *testing.T) {
		dir := t.TempDir()
		d, err := db.Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := db.NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		preHookDone := make(chan struct{})
		srv := api.NewServer(d, api.ServerConfig{Addr: "127.0.0.1:0"})
		srv.SetPreShutdownHook(func() {
			defer close(preHookDone)
			if err := sm.FlushBeforeShutdown(); err != nil {
				t.Errorf("FlushBeforeShutdown: %v", err)
			}
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		workerStarted := make(chan struct{})
		workers := daemonWorkers{
			scheduler: scheduler.New(d, func(int64) {}),
			snapshots: sm,
			throttle: func(wctx context.Context) {
				close(workerStarted)
				<-wctx.Done()
				<-preHookDone
				if err := d.SetSetting("drain_worker_key", "persisted"); err != nil {
					t.Errorf("SetSetting during drain: %v", err)
				}
			},
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- workers.run(ctx, srv)
		}()
		<-workerStarted
		cancel()
		if err := <-errCh; err != nil && err.Error() != "http: Server closed" {
			t.Fatalf("workers.run: %v", err)
		}

		if got := statFSCount.Load(); got != 2 {
			t.Fatalf("usbStatFS calls = %d, want 2 after worker drain write", got)
		}
		for _, p := range []string{snapPath, usbPath} {
			if got := readSetting458(t, p, "drain_worker_key"); got != "persisted" {
				t.Errorf("%s drain_worker_key = %q, want persisted", p, got)
			}
		}
	})
}

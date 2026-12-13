package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/storage"
)

// drillAfterBackup backs up a folder of SQLite databases, then drills the
// Restore Point through the real drill service and the real restore path.
func drillAfterBackup(t *testing.T, source string, dedupDest bool) (db.RestoreDrillRun, *db.DB) {
	t.Helper()
	run, d := runSQLiteFolderJob791(t, source, dedupDest)
	return drillRun(t, d, run), d
}

// recordingHost is the Runner as a drill host, recording the files each
// extraction left in the drill's staging.
type recordingHost struct {
	*Runner
	mu     sync.Mutex
	staged []string
}

func (h *recordingHost) ExtractForDrill(ctx context.Context, rp db.RestorePoint, item, typ string, paths []string, dir, scratch string) error {
	err := h.Runner.ExtractForDrill(ctx, rp, item, typ, paths, dir, scratch)
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			h.mu.Lock()
			h.staged = append(h.staged, filepath.ToSlash(rel))
			h.mu.Unlock()
		}
		return nil
	})
	return err
}

// drillRun drills the Restore Point of a finished Backup Run.
//
// While the drill runs the system temp directory is read-only, holding only
// the drill's staging, so anything the restore tried to write there instead
// of the drill's own staging fails the drill (when the test does not run as
// root). The staging is in the test's temp directory, which is RAM on an
// Unraid host, so the RAM check is relaxed.
func drillRun(t *testing.T, d *db.DB, run db.JobRun) db.RestoreDrillRun {
	t.Helper()
	got, _ := drillRunStaged(t, d, run)
	return got
}

// drillRunStaged is drillRun, also returning the files the drill restored.
func drillRunStaged(t *testing.T, d *db.DB, run db.JobRun) (db.RestoreDrillRun, []string) {
	t.Helper()
	tmp := t.TempDir()
	stage := filepath.Join(tmp, "stage")
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("staging_dir_override", stage); err != nil {
		t.Fatal(err)
	}
	rp, err := d.GetLastRestorePoint(run.JobID)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	if err := os.Chmod(tmp, 0o500); err != nil { // #nosec G302 -- a read-only test directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tmp, 0o700) }) // #nosec G302 -- restored so the test can remove it
	host := &recordingHost{Runner: New(d, nil, make([]byte, 32))}
	svc := drill.NewService(d, host, drill.Limits{}, drill.DefaultKinds()...)
	svc.SetRAMCheck(func(string) bool { return false })
	started, err := svc.Start(context.Background(), drill.Request{JobID: run.JobID, RestorePoint: rp})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	svc.Wait()
	got, err := d.GetRestoreDrillRun(context.Background(), started.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Every staging directory is gone afterwards.
	entries, _ := os.ReadDir(filepath.Join(stage, ".vault-stage"))
	for _, e := range entries {
		t.Errorf("staging %s left behind", e.Name())
	}
	return got, host.staged
}

// snapshotTree records every file under dir with its bytes and mtime.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(p) // #nosec G304 -- test fixture
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("%x|%s", data, info.ModTime())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSQLiteRestoreDrillEndToEnd(t *testing.T) {
	for _, dedupDest := range []bool{false, true} {
		t.Run(fmt.Sprintf("dedup=%v", dedupDest), func(t *testing.T) {
			src := t.TempDir()
			writeSQLiteDB791(t, filepath.Join(src, "app.db"))
			if err := os.Mkdir(filepath.Join(src, "sub"), 0o750); err != nil {
				t.Fatal(err)
			}
			writeSQLiteDB791(t, filepath.Join(src, "sub", "other.sqlite"))
			if err := os.WriteFile(filepath.Join(src, "notes.txt"), []byte("not a database"), 0o600); err != nil {
				t.Fatal(err)
			}
			backup, d := runSQLiteFolderJob791(t, src, dedupDest)
			before := snapshotTree(t, src)

			run, staged := drillRunStaged(t, d, backup)
			if run.Status != db.DrillStatusPassed || len(run.Items) != 1 {
				t.Fatalf("drill = %+v", run)
			}
			// Only the databases were restored.
			for _, f := range staged {
				if !strings.HasSuffix(f, ".db") && !strings.HasSuffix(f, ".sqlite") {
					t.Errorf("restored %s, which is not a database", f)
				}
			}
			it := run.Items[0]
			if it.ItemName != "appdata" || it.DBEngine != "sqlite" || !strings.Contains(it.ProbeDetail, "2 of 2 SQLite databases passed") {
				t.Fatalf("item = %+v", it)
			}
			// The production folder was never written.
			if after := snapshotTree(t, src); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatalf("the source changed during the drill")
			}
		})
	}
}

func TestSQLiteRestoreDrillCatchesACorruptDatabase(t *testing.T) {
	for _, dedupDest := range []bool{false, true} {
		t.Run(fmt.Sprintf("dedup=%v", dedupDest), func(t *testing.T) {
			src := t.TempDir()
			corruptSQLiteDB791(t, filepath.Join(src, "library.db"))
			writeSQLiteDB791(t, filepath.Join(src, "app.db"))
			run, _ := drillAfterBackup(t, src, dedupDest)
			if run.Status != db.DrillStatusFailed || len(run.Items) != 1 {
				t.Fatalf("drill = %+v", run)
			}
			if it := run.Items[0]; !strings.Contains(it.ErrorSummary, "library.db") || !strings.Contains(it.ProbeDetail, "1 of 2") {
				t.Fatalf("item = %+v", it)
			}
		})
	}
}

func TestExtractForDrillHoldsTheDestinationAndIsolates(t *testing.T) {
	r, d := newTestRunner(t)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "drill-dest", Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "drill-job", StorageDestID: destID, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	rp := db.RestorePoint{ID: 7, JobID: jobID}
	dir, scratch := t.TempDir(), t.TempDir()
	want := []string{"/config/app.db"}
	called := false
	r.drillRestoreFn = func(ctx context.Context, got db.RestorePoint, item, typ, dest, _ string, paths []string, clean bool, _ restoreProgressReporter) error {
		called = true
		if _, ok := maintlock.TryExclusiveDestination(d, destID); ok {
			t.Error("the Destination could be claimed for deletion during the drill")
		}
		if !engine.IsIsolatedDrill(ctx) || !destinationReadOnly(ctx) || engine.RestoreScratch(ctx) != scratch {
			t.Error("drill context is not isolated, read-only and scratch-bound")
		}
		if got.ID != 7 || item != "plex" || typ != "container" || dest != dir || fmt.Sprint(paths) != fmt.Sprint(want) || clean {
			t.Errorf("restore(%d, %s, %s, %s, %v, %v)", got.ID, item, typ, dest, paths, clean)
		}
		return nil
	}
	if err := r.ExtractForDrill(context.Background(), rp, "plex", "container", want, dir, scratch); err != nil || !called {
		t.Fatalf("ExtractForDrill = %v (called %v)", err, called)
	}
	release, ok := maintlock.TryExclusiveDestination(d, destID)
	if !ok {
		t.Fatal("the Destination is still held after the drill")
	}
	release()

	called = false
	for _, tc := range []struct {
		name, typ, dir, scratch string
		paths                   []string
		rp                      db.RestorePoint
	}{
		{"vm", "vm", dir, scratch, want, rp},
		{"relative staging", "folder", "stage", scratch, want, rp},
		{"empty staging", "folder", "", scratch, want, rp},
		{"relative scratch", "folder", dir, "scratch", want, rp},
		{"whole item", "folder", dir, scratch, nil, rp},
		{"missing job", "folder", dir, scratch, want, db.RestorePoint{ID: 8, JobID: 9999}},
	} {
		if err := r.ExtractForDrill(context.Background(), tc.rp, "x", tc.typ, tc.paths, tc.dir, tc.scratch); err == nil {
			t.Errorf("%s: want a refusal", tc.name)
		}
	}
	flashRP := db.RestorePoint{ID: 9, JobID: jobID, Metadata: `{"flash_items":{"flash":{}}}`}
	if err := r.ExtractForDrill(context.Background(), flashRP, "flash", "folder", want, dir, scratch); err == nil || !strings.Contains(err.Error(), "flash") || called {
		t.Fatalf("Flash Drive Backup = %v (restored %v)", err, called)
	}

	// Under the drill's own hold, extraction does not take the lock again,
	// and the hold keeps deletion out until it is released.
	held, releaseHeld, err := r.HoldDestinationForDrill(context.Background(), rp)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := maintlock.TryExclusiveDestination(d, destID); ok {
		t.Fatal("the Destination could be claimed during the drill's hold")
	}
	called = false
	if err := r.ExtractForDrill(held, rp, "plex", "container", want, dir, scratch); err != nil || !called {
		t.Fatalf("extract under the hold = %v (called %v)", err, called)
	}
	releaseHeld()
	called = false
	if _, _, err := r.HoldDestinationForDrill(context.Background(), db.RestorePoint{JobID: 9999}); err == nil {
		t.Fatal("held the Destination of a missing job")
	}
	claim, _ := maintlock.TryExclusiveDestination(d, destID)
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, _, err := r.HoldDestinationForDrill(cancelled, rp); !errors.Is(err, context.Canceled) {
		t.Fatalf("hold on a claimed Destination = %v", err)
	}
	claim()

	// Waiting for Destination maintenance ends with the drill's context
	// (Cancel, the time limit, daemon shutdown) instead of blocking it.
	release, _ = maintlock.TryExclusiveDestination(d, destID)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.ExtractForDrill(ctx, rp, "plex", "container", want, dir, scratch); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("waiting on a claimed Destination = %v (restored %v)", err, called)
	}
	release()
}

func TestDrillNeverCreatesADedupRepository(t *testing.T) {
	r, _ := newTestRunner(t)
	root := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": root})
	dest := db.StorageDestination{ID: 1, Name: "empty", Type: "local", Config: string(cfg), DedupEnabled: true}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	ctx := withReadOnlyDestination(context.Background())
	if _, err := r.openDedupRepoContext(ctx, adapter, dest); !errors.Is(err, errDrillRepositoryMissing) {
		t.Fatalf("open in a drill = %v, want errDrillRepositoryMissing", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("the drill wrote to the Destination: %v", entries)
	}
}

func TestAdmitDrillTakesPartInDrain(t *testing.T) {
	r, _ := newTestRunner(t)
	ctx, done, err := r.AdmitDrill()
	if err != nil {
		t.Fatal(err)
	}
	// The run slot stays free: a Backup Run is not blocked by a drill.
	if !r.mu.TryLock() {
		t.Fatal("a drill took the run slot")
	}
	r.mu.Unlock()

	drained := make(chan error, 1)
	go func() {
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drained <- r.Drain(dctx)
	}()
	select {
	case <-ctx.Done(): // draining cancels the drill
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not cancel the drill")
	}
	select {
	case err := <-drained:
		t.Fatalf("drain finished before the drill cleaned up: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	done()
	if err := <-drained; err != nil {
		t.Fatalf("drain = %v", err)
	}
	if _, _, err := r.AdmitDrill(); !errors.Is(err, ErrRunnerDraining) {
		t.Fatalf("admission while draining = %v", err)
	}
}

func TestLogActivityRecordsDetails(t *testing.T) {
	r, d := newTestRunner(t)
	r.LogActivity("warn", "restore", "Restore Drill skipped", map[string]any{"drill_run_id": 3})
	logs, err := d.ListActivityLogs(10, "restore", 0)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %+v, %v", logs, err)
	}
	if logs[0].Level != "warn" || !bytes.Contains([]byte(logs[0].Details), []byte(`"drill_run_id":3`)) {
		t.Fatalf("entry = %+v", logs[0])
	}
}

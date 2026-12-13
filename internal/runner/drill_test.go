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

// drillRun drills the Restore Point of a finished Backup Run.
func drillRun(t *testing.T, d *db.DB, run db.JobRun) db.RestoreDrillRun {
	t.Helper()
	stage := t.TempDir()
	if err := d.SetSetting("staging_dir_override", stage); err != nil {
		t.Fatal(err)
	}
	rp, err := d.GetLastRestorePoint(run.JobID)
	if err != nil {
		t.Fatal(err)
	}
	r := New(d, nil, make([]byte, 32))
	svc := drill.NewService(d, r, drill.Limits{}, drill.DefaultKinds()...)
	started, err := svc.Start(context.Background(), drill.Request{JobID: run.JobID, RestorePoint: rp})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	svc.Wait()
	got, err := d.GetRestoreDrillRun(context.Background(), started.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Every drill staging directory is gone afterwards.
	entries, _ := os.ReadDir(filepath.Join(stage, ".vault-stage"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "drill-") {
			t.Errorf("drill staging %s left behind", e.Name())
		}
	}
	return got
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
			backup, d := runSQLiteFolderJob791(t, src, dedupDest)
			before := snapshotTree(t, src)

			run := drillRun(t, d, backup)
			if run.Status != db.DrillStatusPassed || len(run.Items) != 1 {
				t.Fatalf("drill = %+v", run)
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
	dir := t.TempDir()
	called := false
	r.drillRestoreFn = func(ctx context.Context, got db.RestorePoint, item, typ, dest, _ string, paths []string, clean bool, _ restoreProgressReporter) error {
		called = true
		if _, ok := maintlock.TryExclusiveDestination(d, destID); ok {
			t.Error("the Destination could be claimed for deletion during the drill")
		}
		if !engine.IsIsolatedDrill(ctx) || !destinationReadOnly(ctx) {
			t.Error("drill context is not isolated and read-only")
		}
		if got.ID != 7 || item != "plex" || typ != "container" || dest != dir || paths != nil || clean {
			t.Errorf("restore(%d, %s, %s, %s, %v, %v)", got.ID, item, typ, dest, paths, clean)
		}
		return nil
	}
	if err := r.ExtractForDrill(context.Background(), rp, "plex", "container", dir); err != nil || !called {
		t.Fatalf("ExtractForDrill = %v (called %v)", err, called)
	}
	release, ok := maintlock.TryExclusiveDestination(d, destID)
	if !ok {
		t.Fatal("the Destination is still held after the drill")
	}
	release()

	for _, tc := range []struct {
		name, typ, dir string
		rp             db.RestorePoint
	}{
		{"vm", "vm", dir, rp},
		{"relative staging", "folder", "stage", rp},
		{"empty staging", "folder", "", rp},
		{"missing job", "folder", dir, db.RestorePoint{ID: 8, JobID: 9999}},
	} {
		if err := r.ExtractForDrill(context.Background(), tc.rp, "x", tc.typ, tc.dir); err == nil {
			t.Errorf("%s: want a refusal", tc.name)
		}
	}
	called = false
	flashRP := db.RestorePoint{ID: 9, JobID: jobID, Metadata: `{"flash_items":{"flash":{}}}`}
	if err := r.ExtractForDrill(context.Background(), flashRP, "flash", "folder", dir); err == nil || !strings.Contains(err.Error(), "flash") || called {
		t.Fatalf("Flash Drive Backup = %v (restored %v)", err, called)
	}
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

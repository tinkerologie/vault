package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// seedMultiPageSettings inserts enough data to exceed 256 SQLite pages (~1 MiB)
// so online backup requires multiple 256-page steps.
func seedMultiPageSettings(t *testing.T, d *DB, prefix string, rows int) {
	t.Helper()
	tx, err := d.Begin()
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	payload := strings.Repeat("x", 4096)
	for i := range rows {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)`,
			fmt.Sprintf("%s-%04d", prefix, i), payload); err != nil {
			_ = tx.Rollback()
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
}

func TestSaveSnapshotSteppedAllowsConcurrentReads(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "working.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	const rowCount = 400 // > 1.6 MiB => > 400 4KiB pages => >= 2 batches of 256
	seedMultiPageSettings(t, d, "step-data", rowCount)

	snapPath := filepath.Join(dir, "snap", "vault.db")
	sm := NewSnapshotManager(d, snapPath, snapPath)

	paused := make(chan struct{})
	resume := make(chan struct{})
	var pauseOnce sync.Once
	var steps atomic.Int32

	d.afterBackupStep = func(more bool) {
		n := steps.Add(1)
		if n == 1 && more {
			pauseOnce.Do(func() {
				close(paused)
			})
			<-resume
		}
	}
	defer func() { d.afterBackupStep = nil }()

	saveErr := make(chan error, 1)
	go func() {
		saveErr <- sm.SaveSnapshot()
	}()

	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("timed out waiting for SaveSnapshot to pause after first 256-page step")
	}

	// While SaveSnapshot is paused holding the writer, concurrent reads through
	// the shared *DB must complete promptly via the WAL reader pool.
	readCtx, readCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer readCancel()

	var wg sync.WaitGroup
	readErrs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			var count int
			if err := d.QueryRowContext(readCtx, `SELECT COUNT(*) FROM settings WHERE key LIKE 'step-data-%'`).Scan(&count); err != nil {
				readErrs <- err
				return
			}
			if count != rowCount {
				readErrs <- fmt.Errorf("count = %d, want %d", count, rowCount)
			}
		})
	}
	wg.Wait()
	close(readErrs)
	for err := range readErrs {
		close(resume)
		t.Fatalf("concurrent read blocked or failed during stepped SaveSnapshot: %v", err)
	}

	// A writer operation still waits on the occupied single writer connection.
	writeCtx, writeCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer writeCancel()
	if _, err := d.ExecContext(writeCtx, `INSERT OR REPLACE INTO settings (key, value) VALUES ('blocked', '1')`); !errors.Is(err, context.DeadlineExceeded) {
		close(resume)
		t.Fatalf("writer ExecContext during stepped SaveSnapshot = %v, want context.DeadlineExceeded", err)
	}

	close(resume)
	select {
	case err := <-saveErr:
		if err != nil {
			t.Fatalf("SaveSnapshot failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SaveSnapshot to finish")
	}

	if got := steps.Load(); got < 2 {
		t.Fatalf("backup steps = %d, want >= 2 (256-page stepping)", got)
	}

	// Verify standalone snapshot integrity and contents.
	verifyCopy := filepath.Join(t.TempDir(), "verify.db")
	if err := copyFile(snapPath, verifyCopy); err != nil {
		t.Fatal(err)
	}
	recovered, err := Open(verifyCopy)
	if err != nil {
		t.Fatalf("open snapshot copy: %v", err)
	}
	defer recovered.Close()
	if err := recovered.IntegrityCheck(); err != nil {
		t.Fatalf("snapshot integrity_check: %v", err)
	}
	var count int
	if err := recovered.QueryRow(`SELECT COUNT(*) FROM settings WHERE key LIKE 'step-data-%'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != rowCount {
		t.Fatalf("snapshot row count = %d, want %d", count, rowCount)
	}
}

func TestSaveSnapshotContextCancellationPreservesPreviousArtifact(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "working.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if err := d.SetSetting("snap_version", "v1"); err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(dir, "snap", "vault.db")
	usbPath := filepath.Join(dir, "usb", "vault.db.backup")
	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.SetUSBBackupPath(usbPath)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatalf("initial SaveSnapshot: %v", err)
	}

	// Update working DB with > 256 pages and version v2.
	if err := d.SetSetting("snap_version", "v2"); err != nil {
		t.Fatal(err)
	}
	seedMultiPageSettings(t, d, "cancel-data", 400)

	paused := make(chan struct{})
	resume := make(chan struct{})
	var pauseOnce sync.Once
	d.afterBackupStep = func(more bool) {
		if more {
			pauseOnce.Do(func() {
				close(paused)
			})
			<-resume
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	saveErr := make(chan error, 1)
	go func() {
		saveErr <- sm.SaveSnapshotAndUSBBackupContext(ctx)
	}()

	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		cancel()
		close(resume)
		t.Fatal("timed out waiting for pause before cancel")
	}

	cancel()
	close(resume)

	select {
	case err := <-saveErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled SaveSnapshotAndUSBBackupContext = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled SaveSnapshotAndUSBBackupContext")
	}

	// Temp file must be cleaned up, USB fallback must NOT have run, and previous v1 snapshot must be intact.
	if _, err := os.Stat(snapPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s.tmp to be removed, stat err = %v", snapPath, err)
	}
	if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
		t.Fatalf("expected canceled SaveSnapshotAndUSBBackupContext not to write USB shadow, stat err = %v", err)
	}
	prevCopy := filepath.Join(t.TempDir(), "prev.db")
	if err := copyFile(snapPath, prevCopy); err != nil {
		t.Fatal(err)
	}
	prevDB, err := Open(prevCopy)
	if err != nil {
		t.Fatal(err)
	}
	gotVer, err := prevDB.GetSetting("snap_version", "")
	_ = prevDB.Close()
	if err != nil || gotVer != "v1" {
		t.Fatalf("previous snapshot version = %q (err=%v), want v1", gotVer, err)
	}

	// Repeat save after cancellation must succeed and persist v2.
	d.afterBackupStep = nil
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatalf("repeat SaveSnapshot after cancel: %v", err)
	}
	nextCopy := filepath.Join(t.TempDir(), "next.db")
	if err := copyFile(snapPath, nextCopy); err != nil {
		t.Fatal(err)
	}
	nextDB, err := Open(nextCopy)
	if err != nil {
		t.Fatal(err)
	}
	defer nextDB.Close()
	gotVer, err = nextDB.GetSetting("snap_version", "")
	if err != nil || gotVer != "v2" {
		t.Fatalf("repeat snapshot version = %q (err=%v), want v2", gotVer, err)
	}

	// Pre-canceled context returns immediately without touching snapshot or USB.
	preCanceled, preCancel := context.WithCancel(t.Context())
	preCancel()
	if err := sm.SaveSnapshotContext(preCanceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled SaveSnapshotContext = %v, want context.Canceled", err)
	}
	if err := sm.SaveSnapshotAndUSBBackupContext(preCanceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled SaveSnapshotAndUSBBackupContext = %v, want context.Canceled", err)
	}
	if err := sm.saveUSBBackupContext(preCanceled, true, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled saveUSBBackupContext = %v, want context.Canceled", err)
	}
	if err := sm.backupWorkingDBToPathContext(preCanceled, snapPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled backupWorkingDBToPathContext = %v, want context.Canceled", err)
	}

	// Context canceled while waiting for occupied writer connection during checkpoint.
	conn, err := d.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer waitCancel()
	if err := sm.SaveSnapshotContext(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		_ = conn.Close()
		t.Fatalf("SaveSnapshotContext while writer held = %v, want context.DeadlineExceeded", err)
	}
	_ = conn.Close()

	// Context canceled while waiting on saveMu: once the holder unlocks, the
	// waiter rechecks ctx.Err() and aborts without writing a snapshot.
	enteringSaveMu := make(chan struct{})
	sm.beforeSaveMuLock = func() { close(enteringSaveMu) }
	sm.saveMu.Lock()
	lockCtx, lockCancel := context.WithCancel(t.Context())
	lockErr := make(chan error, 1)
	go func() {
		lockErr <- sm.SaveSnapshotContext(lockCtx)
	}()
	<-enteringSaveMu
	lockCancel()
	sm.saveMu.Unlock()
	if err := <-lockErr; !errors.Is(err, context.Canceled) {
		sm.beforeSaveMuLock = nil
		t.Fatalf("SaveSnapshotContext while saveMu held = %v, want context.Canceled", err)
	}
	sm.beforeSaveMuLock = nil

	// Context canceled while waiting on writeMu.
	enteringWriteMu := make(chan struct{})
	sm.beforeWriteMuLock = func() { close(enteringWriteMu) }
	sm.writeMu.Lock()
	writeLockCtx, writeLockCancel := context.WithCancel(t.Context())
	writeLockErr := make(chan error, 1)
	go func() {
		writeLockErr <- sm.backupWorkingDBToPathContext(writeLockCtx, snapPath)
	}()
	<-enteringWriteMu
	writeLockCancel()
	sm.writeMu.Unlock()
	if err := <-writeLockErr; !errors.Is(err, context.Canceled) {
		sm.beforeWriteMuLock = nil
		t.Fatalf("backupWorkingDBToPathContext while writeMu held = %v, want context.Canceled", err)
	}
	sm.beforeWriteMuLock = nil
}

func TestSaveSnapshotPinnedReaderPASSIVECheckpoint(t *testing.T) {
	dir := t.TempDir()
	src, err := Open(filepath.Join(dir, "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	if _, err := src.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}

	// Pin a read snapshot on the WAL reader pool so a blocking TRUNCATE
	// checkpoint could not truncate past this reader's mark.
	pinnedRows, err := src.Query(`SELECT key FROM settings LIMIT 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer pinnedRows.Close()
	if !pinnedRows.Next() {
		t.Fatalf("expected seeded settings row, err=%v", pinnedRows.Err())
	}

	// Commit WAL-only rows while the reader snapshot is pinned.
	for i := range 100 {
		if _, err := src.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`,
			fmt.Sprintf("wal-pinned-%d", i), "v"); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	snapPath := filepath.Join(dir, "snap.db")
	sm := NewSnapshotManager(src, snapPath, snapPath)

	done := make(chan error, 1)
	go func() {
		done <- sm.SaveSnapshot()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SaveSnapshot while reader pinned: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SaveSnapshot blocked on pinned WAL reader")
	}

	_ = pinnedRows.Close()

	// Verify standalone snapshot includes the WAL-only data and passes integrity_check.
	verifyCopy := filepath.Join(t.TempDir(), "verify.db")
	if err := copyFile(snapPath, verifyCopy); err != nil {
		t.Fatal(err)
	}
	dst, err := Open(verifyCopy)
	if err != nil {
		t.Fatalf("open snap: %v", err)
	}
	defer dst.Close()
	if err := dst.IntegrityCheck(); err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	var n int
	if err := dst.QueryRow(`SELECT COUNT(*) FROM settings WHERE key LIKE 'wal-pinned-%'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 100 {
		t.Errorf("got %d WAL-pinned rows in snapshot, want 100", n)
	}
}

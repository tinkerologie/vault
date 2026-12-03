package db

import (
	"bytes"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/fsstat"
)

func TestSnapshotManager_IdleShutdownFlushesOnce(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "working #1.db")
	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	// Write a setting so uncheckpointed WAL frames exist before shutdown.
	if err := d.SetSetting("log_level", "debug"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	var statFSCount atomic.Int32
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		statFSCount.Add(1)
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	if err := sm.FlushBeforeShutdown(); err != nil {
		t.Fatalf("FlushBeforeShutdown: %v", err)
	}

	snapBefore, err := os.Stat(snapPath)
	if err != nil {
		t.Fatalf("stat primary after FlushBeforeShutdown: %v", err)
	}
	usbBefore, err := os.Stat(usbPath)
	if err != nil {
		t.Fatalf("stat USB shadow after FlushBeforeShutdown: %v", err)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := statFSCount.Load(); got != 1 {
		t.Fatalf("usbStatFS calls = %d, want 1 (idle Close must skip second FlushToUSB)", got)
	}

	snapAfter, err := os.Stat(snapPath)
	if err != nil {
		t.Fatalf("stat primary after Close: %v", err)
	}
	usbAfter, err := os.Stat(usbPath)
	if err != nil {
		t.Fatalf("stat USB shadow after Close: %v", err)
	}

	if !os.SameFile(snapBefore, snapAfter) {
		t.Errorf("primary snapshot file was rewritten on idle Close")
	}
	if !os.SameFile(usbBefore, usbAfter) {
		t.Errorf("USB shadow file was rewritten on idle Close")
	}

	rotatedEntries, err := os.ReadDir(filepath.Join(filepath.Dir(snapPath), "rotated"))
	if err != nil {
		t.Fatalf("ReadDir rotated: %v", err)
	}
	if len(rotatedEntries) != 1 {
		t.Errorf("rotated snapshot count = %d, want 1", len(rotatedEntries))
	}

	// Verify reopened snapshot and USB shadow preserve the setting.
	for _, p := range []string{snapPath, usbPath} {
		verifyDB, err := Open(p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		got, err := verifyDB.GetSetting("log_level", "")
		_ = verifyDB.Close()
		if err != nil || got != "debug" {
			t.Errorf("%s log_level = %q (err=%v), want debug", p, got, err)
		}
	}
}

func TestSnapshotManager_DrainWriteTriggersFinalFlush(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "working.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	if err := d.SetSetting("drain_test", "before"); err != nil {
		t.Fatal(err)
	}

	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	var statFSCount atomic.Int32
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		statFSCount.Add(1)
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	if err := sm.FlushBeforeShutdown(); err != nil {
		t.Fatalf("FlushBeforeShutdown: %v", err)
	}
	snapBefore, err := os.Stat(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	usbBefore, err := os.Stat(usbPath)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a worker committing a transaction during drain.
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('drain_test', 'after')`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := statFSCount.Load(); got != 2 {
		t.Fatalf("usbStatFS calls = %d, want 2", got)
	}

	snapAfter, err := os.Stat(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	usbAfter, err := os.Stat(usbPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(snapBefore, snapAfter) {
		t.Errorf("primary snapshot was not updated after drain commit")
	}
	if os.SameFile(usbBefore, usbAfter) {
		t.Errorf("USB shadow was not updated after drain commit")
	}

	for _, p := range []string{snapPath, usbPath} {
		verifyDB, err := Open(p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		got, err := verifyDB.GetSetting("drain_test", "")
		_ = verifyDB.Close()
		if err != nil || got != "after" {
			t.Errorf("%s drain_test = %q (err=%v), want after", p, got, err)
		}
	}
}

func TestSnapshotManager_RolledBackDrainTxSkipsFinalFlush(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "working.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	var statFSCount atomic.Int32
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		statFSCount.Add(1)
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	if err := sm.FlushBeforeShutdown(); err != nil {
		t.Fatalf("FlushBeforeShutdown: %v", err)
	}

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('rolled_back', 'yes')`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := statFSCount.Load(); got != 1 {
		t.Fatalf("usbStatFS calls = %d, want 1 after rolled-back tx", got)
	}
}

func TestSnapshotManager_CommitBetweenBackupAndFlushReturnTriggersCloseFlush(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "working.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)

	// Commit a write right after SaveSnapshot completes (during USB preflight)
	// before FlushBeforeShutdown returns. Sampling PRAGMA main.data_version
	// BEFORE the flush guarantees Close detects this post-backup commit.
	var calls atomic.Int32
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		if calls.Add(1) == 1 {
			if err := d.SetSetting("mid_flush", "committed"); err != nil {
				t.Errorf("SetSetting during mid-flush: %v", err)
			}
		}
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	if err := sm.FlushBeforeShutdown(); err != nil {
		t.Fatalf("FlushBeforeShutdown: %v", err)
	}
	// Primary written by first flush does not yet have mid_flush="committed".
	preCloseSnap, err := Open(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	preVal, err := preCloseSnap.GetSetting("mid_flush", "")
	_ = preCloseSnap.Close()
	if err != nil {
		t.Fatal(err)
	}
	if preVal != "" {
		t.Fatalf("expected pre-Close snapshot to predate mid-flush write, got %q", preVal)
	}

	if err := sm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("usbStatFS calls = %d, want 2", got)
	}

	for _, p := range []string{snapPath, usbPath} {
		verifyDB, err := Open(p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		got, err := verifyDB.GetSetting("mid_flush", "")
		_ = verifyDB.Close()
		if err != nil || got != "committed" {
			t.Errorf("%s mid_flush = %q (err=%v), want committed", p, got, err)
		}
	}
}

func TestSnapshotManager_ShutdownDisabledUSBWritesZeroShadow(t *testing.T) {
	t.Run("missing shadow stays absent on idle and dirty drain", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")

		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, false)

		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatalf("FlushBeforeShutdown: %v", err)
		}
		if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
			t.Fatalf("disabled shadow created on FlushBeforeShutdown: %v", err)
		}

		// Dirty write during drain updates primary only, still zero USB shadow writes.
		if err := d.SetSetting("disabled_drain", "v2"); err != nil {
			t.Fatal(err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
			t.Fatalf("disabled shadow created on Close: %v", err)
		}
		verifyDB, err := Open(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		got, err := verifyDB.GetSetting("disabled_drain", "")
		_ = verifyDB.Close()
		if err != nil || got != "v2" {
			t.Errorf("primary disabled_drain = %q (err=%v), want v2", got, err)
		}
	})

	t.Run("existing shadow stays untouched on idle disabled shutdown", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		if err := os.MkdirAll(filepath.Dir(usbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		sentinel := []byte("existing-shadow-untouched")
		if err := os.WriteFile(usbPath, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(usbPath, past, past); err != nil {
			t.Fatal(err)
		}

		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, false)

		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatalf("FlushBeforeShutdown: %v", err)
		}
		snapBefore, err := os.Stat(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		snapAfter, err := os.Stat(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(snapBefore, snapAfter) {
			t.Errorf("primary snapshot rewritten on idle disabled Close")
		}

		got, err := os.ReadFile(usbPath)
		if err != nil || !bytes.Equal(got, sentinel) {
			t.Errorf("existing shadow altered: got=%q err=%v", got, err)
		}
		fi, err := os.Stat(usbPath)
		if err != nil || !fi.ModTime().Equal(past) {
			t.Errorf("existing shadow mtime altered: got=%v want=%v (err=%v)", fi.ModTime(), past, err)
		}
	})
}

func TestSnapshotManager_ShutdownFallbacksAndInvalidations(t *testing.T) {
	t.Run("Close without FlushBeforeShutdown flushes and repeated Close is idempotent", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		if err := sm.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if got := statFSCount.Load(); got != 1 {
			t.Fatalf("usbStatFS calls = %d, want 1", got)
		}
		if _, err := os.Stat(snapPath); err != nil {
			t.Errorf("missing primary snapshot: %v", err)
		}
		if _, err := os.Stat(usbPath); err != nil {
			t.Errorf("missing USB shadow: %v", err)
		}
	})

	t.Run("failed FlushBeforeShutdown retries in Close", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		badSnap := filepath.Join(blocker, "sub", "vault.db")
		goodSnap := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")

		sm := NewSnapshotManager(d, badSnap, badSnap)
		sm.ConfigureUSBBackup(usbPath, true)

		if err := sm.FlushBeforeShutdown(); err == nil {
			t.Fatal("expected error from FlushBeforeShutdown when primary path parent is a file")
		}
		// Fix the snapshot path before Close.
		if _, err := sm.SetSnapshotPath(goodSnap); err != nil {
			t.Fatalf("SetSnapshotPath: %v", err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("Close after recovery: %v", err)
		}
		if _, err := os.Stat(goodSnap); err != nil {
			t.Errorf("primary snapshot missing after Close retry: %v", err)
		}
	})

	t.Run("DB Reopen invalidates shutdown baseline", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatal(err)
		}
		if err := d.Reopen(); err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := statFSCount.Load(); got != 2 {
			t.Fatalf("usbStatFS calls = %d, want 2 after DB.Reopen", got)
		}
	})

	t.Run("destination change invalidates shutdown baseline", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usb1 := filepath.Join(dir, "boot1", "vault.db.backup")
		usb2 := filepath.Join(dir, "boot2", "vault.db.backup")
		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usb1, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatal(err)
		}
		sm.ConfigureUSBBackup(usb2, true)
		if err := sm.Close(); err != nil {
			t.Fatal(err)
		}
		if got := statFSCount.Load(); got != 2 {
			t.Fatalf("usbStatFS calls = %d, want 2 after ConfigureUSBBackup change", got)
		}
		if _, err := os.Stat(usb2); err != nil {
			t.Errorf("new USB shadow path %s missing after Close: %v", usb2, err)
		}
	})

	t.Run("memory DB observer fallback flushes conservatively on Close", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatalf("FlushBeforeShutdown: %v", err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := statFSCount.Load(); got != 2 {
			t.Fatalf("usbStatFS calls = %d, want 2 for :memory: DB", got)
		}
	})

	t.Run("FlushBeforeShutdown cancels queued debounce timer", func(t *testing.T) {
		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.flushDebounce = 5 * time.Second
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		sm.ScheduleFlush()
		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatalf("FlushBeforeShutdown: %v", err)
		}
		if err := sm.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := statFSCount.Load(); got != 1 {
			t.Fatalf("usbStatFS calls = %d, want 1", got)
		}
	})

	t.Run("openShutdownObserver rejects nil DB and closed observer falls back", func(t *testing.T) {
		if _, _, _, err := openShutdownObserver(nil); err == nil {
			t.Fatalf("expected error for nil DB")
		}
		var nilDB *DB
		if got := nilDB.reopenGeneration(); got != 0 {
			t.Fatalf("nil DB reopenGeneration = %d, want 0", got)
		}

		dir := t.TempDir()
		d, err := Open(filepath.Join(dir, "working.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		snapPath := filepath.Join(dir, "pool", "vault.db")
		usbPath := filepath.Join(dir, "boot", "vault.db.backup")
		sm := NewSnapshotManager(d, snapPath, snapPath)
		sm.ConfigureUSBBackup(usbPath, true)
		var statFSCount atomic.Int32
		sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			statFSCount.Add(1)
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})

		// Repeated FlushBeforeShutdown replaces any earlier baseline cleanly.
		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatal(err)
		}
		if err := sm.FlushBeforeShutdown(); err != nil {
			t.Fatal(err)
		}
		// Simulate an invalidated observer connection before Close.
		sm.shutdownMu.Lock()
		_ = sm.shutdownBaseline.observerConn.Close()
		sm.shutdownMu.Unlock()

		if err := sm.Close(); err != nil {
			t.Fatal(err)
		}
		if got := statFSCount.Load(); got != 3 {
			t.Fatalf("usbStatFS calls = %d, want 3 when observer fails", got)
		}

		// openShutdownObserver rejects :memory:, file: URI, and missing DB files;
		// nil baseline matchesLocked returns false.
		memDB, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer memDB.Close()
		if _, _, _, err := openShutdownObserver(memDB); err == nil {
			t.Error("expected openShutdownObserver error for :memory: DB")
		}
		if _, _, _, err := openShutdownObserver(&DB{path: "file:foo.db"}); err == nil {
			t.Error("expected openShutdownObserver error for file: URI DB")
		}
		if _, _, _, err := openShutdownObserver(&DB{path: filepath.Join(t.TempDir(), "missing.db")}); err == nil {
			t.Error("expected openShutdownObserver error for missing DB file")
		}
		var nilBaseline *shutdownBaseline
		if nilBaseline.matchesLocked(sm) {
			t.Error("expected nil baseline matchesLocked to return false")
		}
		// Non-SQLite file causes PRAGMA main.data_version to fail inside openShutdownObserver.
		garbageDB := filepath.Join(dir, "garbage.db")
		if err := os.WriteFile(garbageDB, []byte("not-sqlite-at-all"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := openShutdownObserver(&DB{path: garbageDB}); err == nil {
			t.Error("expected openShutdownObserver error on corrupt non-SQLite file")
		}

		// FlushBeforeShutdown discards baseline if policy mutates mid-flush.
		dMut, err := Open(filepath.Join(dir, "mut.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer dMut.Close()
		smMut := NewSnapshotManager(dMut, filepath.Join(dir, "mut-pool", "vault.db"), filepath.Join(dir, "mut-pool", "vault.db"))
		smMut.ConfigureUSBBackup(filepath.Join(dir, "mut-boot", "vault.db.backup"), true)
		smMut.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})
		smMut.afterUSBChunkCopy = func() {
			smMut.mu.Lock()
			smMut.destGen++
			smMut.mu.Unlock()
		}
		if err := smMut.FlushBeforeShutdown(); err != nil {
			t.Fatalf("FlushBeforeShutdown mid-mutation: %v", err)
		}
		smMut.afterUSBChunkCopy = nil
		smMut.shutdownMu.Lock()
		if smMut.shutdownBaseline != nil {
			t.Error("expected shutdownBaseline to be discarded when policy mutated mid-flush")
		}
		smMut.shutdownMu.Unlock()
	})
}

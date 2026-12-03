package cli

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/config"
	"github.com/tinkerologie/vault/internal/db"
)

func seedLegacyBootDBForDaemonTest(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenWithoutDedup(path)
	if err != nil {
		t.Fatal(err)
	}
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "d1", Type: "local", Config: "{}", DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, stmt := range []string{
		`CREATE TABLE dedup_packs (id TEXT PRIMARY KEY, storage_id INTEGER NOT NULL, path TEXT NOT NULL, size_bytes INTEGER NOT NULL, chunk_count INTEGER NOT NULL, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, pending_delete INTEGER DEFAULT 0)`,
		`CREATE TABLE dedup_chunks (chunk_id BLOB NOT NULL, storage_id INTEGER NOT NULL, pack_id TEXT NOT NULL, offset INTEGER NOT NULL, length INTEGER NOT NULL, PRIMARY KEY (storage_id, chunk_id))`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count) VALUES ('p-legacy', ?, '_vault/packs/p-legacy', 512, 1)`, destID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length) VALUES (X'aabbcc', ?, 'p-legacy', 0, 512)`, destID); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonStartup_DedupDBPlacementAndMigration(t *testing.T) {
	t.Run("hybrid mode puts dedup.db in snapshot dir and migrates legacy vault.db", func(t *testing.T) {
		e := newDaemonEnv458(t)
		pool := e.mountPool(t, "cache", true)
		seedLegacyBootDBForDaemonTest(t, e.dbPath)

		if err := e.run(t); err != nil {
			t.Fatalf("daemon RunE: %v", err)
		}

		poolSnap := filepath.Join(pool, ".vault", "vault.db")
		poolDedup := filepath.Join(pool, ".vault", "dedup.db")

		if _, err := os.Stat(poolDedup); err != nil {
			t.Fatalf("expected dedup.db on pool at %s: %v", poolDedup, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(e.dbPath), "dedup.db")); !os.IsNotExist(err) {
			t.Errorf("dedup.db must never be created alongside USB dbPath %s", e.dbPath)
		}

		// Verify migrated pack lives in pool dedup.db and not in pool snapshot vault.db.
		rawDedup, err := sql.Open("sqlite", poolDedup)
		if err != nil {
			t.Fatal(err)
		}
		defer rawDedup.Close()
		var cnt int
		if err := rawDedup.QueryRow("SELECT COUNT(*) FROM dedup_packs WHERE id = 'p-legacy'").Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("pool dedup.db pack count = %d (err=%v), want 1", cnt, err)
		}

		rawSnap, err := sql.Open("sqlite", poolSnap)
		if err != nil {
			t.Fatal(err)
		}
		defer rawSnap.Close()
		var dummy string
		if err := rawSnap.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='dedup_packs'").Scan(&dummy); err != sql.ErrNoRows {
			t.Errorf("pool snapshot vault.db still contains dedup_packs (err=%v)", err)
		}
	})

	t.Run("non-hybrid mode puts dedup.db in working dir and migrates legacy vault.db", func(t *testing.T) {
		e := newDaemonEnv458(t)
		// Remove hybrid working dir first to prove daemon creates it even in non-hybrid mode.
		if err := os.RemoveAll(hybridWorkingDir); err != nil {
			t.Fatal(err)
		}
		seedLegacyBootDBForDaemonTest(t, e.dbPath)

		if err := e.run(t); err != nil {
			t.Fatalf("daemon RunE: %v", err)
		}

		workingDedup := filepath.Join(hybridWorkingDir, "dedup.db")
		if _, err := os.Stat(workingDedup); err != nil {
			t.Fatalf("expected dedup.db in working dir %s: %v", workingDedup, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(e.dbPath), "dedup.db")); !os.IsNotExist(err) {
			t.Errorf("dedup.db must never be created alongside USB dbPath %s", e.dbPath)
		}

		rawDedup, err := sql.Open("sqlite", workingDedup)
		if err != nil {
			t.Fatal(err)
		}
		defer rawDedup.Close()
		var cnt int
		if err := rawDedup.QueryRow("SELECT COUNT(*) FROM dedup_packs WHERE id = 'p-legacy'").Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("working dedup.db pack count = %d (err=%v), want 1", cnt, err)
		}
	})

	t.Run("CLI dedup resolves pool snapshot override from vault.cfg", func(t *testing.T) {
		e := newDaemonEnv458(t)
		pool := e.mountPool(t, "cache", true)
		customDir := filepath.Join(e.mntDir, "nvme", "vault-db")
		if err := os.MkdirAll(customDir, 0o755); err != nil {
			t.Fatal(err)
		}
		customSnap := filepath.Join(customDir, "vault.db")
		cfgPath := filepath.Join(filepath.Dir(e.dbPath), "vault.cfg")
		if err := config.WriteCfgValue(cfgPath, "SNAPSHOT_PATH", customSnap); err != nil {
			t.Fatal(err)
		}

		got := resolveCLIDedupDBPath(e.dbPath, "")
		want := filepath.Join(customDir, "dedup.db")
		if got != want {
			t.Errorf("resolveCLIDedupDBPath = %q, want %q (pool=%s)", got, want, pool)
		}

		// When SNAPSHOT_PATH points to /boot, CLI must fall back to working dir.
		if err := config.WriteCfgValue(cfgPath, "SNAPSHOT_PATH", "/boot/config/plugins/vault/vault.db"); err != nil {
			t.Fatal(err)
		}
		gotBootFallback := resolveCLIDedupDBPath(e.dbPath, "")
		wantWorking := filepath.Join(hybridWorkingDir, "dedup.db")
		if gotBootFallback != wantWorking {
			t.Errorf("resolveCLIDedupDBPath(/boot cfg) = %q, want %q", gotBootFallback, wantWorking)
		}

		// When dbPath dir has no vault.cfg, vault.cfg next to --key is consulted;
		// and a /boot --db without a mounted pool still falls back to working dir.
		keyDir := t.TempDir()
		if err := config.WriteCfgValue(filepath.Join(keyDir, "vault.cfg"), "SNAPSHOT_PATH", customSnap); err != nil {
			t.Fatal(err)
		}
		noCfgDB := filepath.Join(t.TempDir(), "vault.db")
		if gotKeyCfg := resolveCLIDedupDBPath(noCfgDB, filepath.Join(keyDir, "vault.key")); gotKeyCfg != want {
			t.Errorf("resolveCLIDedupDBPath(keyDir cfg) = %q, want %q", gotKeyCfg, want)
		}
		if err := os.RemoveAll(pool); err != nil {
			t.Fatal(err)
		}
		if gotNoPool := resolveCLIDedupDBPath("/boot/config/plugins/vault/vault.db", ""); gotNoPool != wantWorking {
			t.Errorf("resolveCLIDedupDBPath(/boot without pool) = %q, want %q", gotNoPool, wantWorking)
		}
		customDB := filepath.Join(t.TempDir(), "custom", "vault.db")
		if gotCustomNoPool := resolveCLIDedupDBPath(customDB, ""); gotCustomNoPool != wantWorking {
			t.Errorf("resolveCLIDedupDBPath(custom without pool) = %q, want %q", gotCustomNoPool, wantWorking)
		}
		if gotMem := resolveCLIDedupDBPath(":memory:", ""); gotMem != ":memory:" {
			t.Errorf("resolveCLIDedupDBPath(:memory:) = %q, want :memory:", gotMem)
		}
	})

	t.Run("vault dedup repair and gc target pool dedup.db when pool is mounted", func(t *testing.T) {
		resetDedupFlags458(t)
		e := newDaemonEnv458(t)
		pool := e.mountPool(t, "cache", true)
		poolDedup := filepath.Join(pool, ".vault", "dedup.db")

		// Seed storage repo and boot vault.db + key.
		dbPath, keyPath, destID := dedupTestEnv(t)
		seedDedupRepo458(t, dbPath, keyPath, destID, false)

		// Copy seeded vault.db + key into e.dbPath (simulating boot config dir).
		rawBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.dbPath, rawBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		keyBytes, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		bootKey := filepath.Join(filepath.Dir(e.dbPath), "vault.key")
		if err := os.WriteFile(bootKey, keyBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// Point host maintenance lock to a temp dir so tests don't touch /var/run.
		dedupDestID, dedupRepairDBVal, dedupRepairKey = destID, e.dbPath, bootKey
		var repairErr error
		stdout, _ := captureStd458(t, func() { repairErr = runDedupRepair(nil, nil) })
		if repairErr != nil {
			t.Fatalf("runDedupRepair: %v", repairErr)
		}
		if _, err := os.Stat(poolDedup); err != nil {
			t.Fatalf("expected pool dedup.db created at %s: %v", poolDedup, err)
		}
		if stdout == "" {
			t.Error("expected non-empty repair output")
		}

		dedupDestID, dedupGCDBVal, dedupGCKey = destID, e.dbPath, bootKey
		var gcErr error
		gcOut, _ := captureStd458(t, func() { gcErr = runDedupGC(nil, nil) })
		if gcErr != nil {
			t.Fatalf("runDedupGC: %v", gcErr)
		}
		if gcOut == "" {
			t.Error("expected non-empty gc output")
		}
	})
}

func TestRemoveSiblingDedupArtifacts(t *testing.T) {
	dir := t.TempDir()
	dedupFile := filepath.Join(dir, "dedup.db")
	walFile := dedupFile + "-wal"

	// Non-SQLite dedup.db must be preserved.
	if err := os.WriteFile(dedupFile, []byte("not-sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	removeSiblingDedupArtifacts(root, dir, false)
	if _, err := os.Stat(dedupFile); err != nil {
		t.Errorf("non-SQLite dedup.db should be kept: %v", err)
	}

	// Real SQLite header + sidecar removed.
	if err := os.WriteFile(dedupFile, []byte("SQLite format 3\x00rest"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walFile, []byte("wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeSiblingDedupArtifacts(root, dir, false)
	if _, err := os.Stat(dedupFile); !os.IsNotExist(err) {
		t.Errorf("valid dedup.db was not removed: %v", err)
	}
	if _, err := os.Stat(walFile); !os.IsNotExist(err) {
		t.Errorf("dedup.db-wal was not removed: %v", err)
	}

	// Orphan sidecar removed only when orphanSidecars=true.
	if err := os.WriteFile(walFile, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeSiblingDedupArtifacts(root, dir, false)
	if _, err := os.Stat(walFile); err != nil {
		t.Errorf("orphan -wal should be kept when orphanSidecars=false: %v", err)
	}
	removeSiblingDedupArtifacts(root, dir, true)
	if _, err := os.Stat(walFile); !os.IsNotExist(err) {
		t.Errorf("orphan -wal should be removed when orphanSidecars=true: %v", err)
	}
}

func TestDaemonStartup_USBRestoreRetiresStalePoolDedupDB(t *testing.T) {
	e := newDaemonEnv458(t)
	pool := e.mountPool(t, "cache", true)

	// Allow unsigned stale pool snapshot so restoreWithFallback sees both candidates
	// and chooses the newer USB-direct live DB by mtime.
	cfgPath := filepath.Join(filepath.Dir(e.dbPath), "vault.cfg")
	if err := config.WriteCfgValue(cfgPath, "ALLOW_UNSIGNED_SNAPSHOT", "yes"); err != nil {
		t.Fatal(err)
	}

	poolSnap := filepath.Join(pool, ".vault", "vault.db")
	poolDedup := filepath.Join(pool, ".vault", "dedup.db")
	if err := os.MkdirAll(filepath.Dir(poolSnap), 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed an older pool snapshot and a stale pool dedup.db (+ sidecar) from before
	// the USB-direct session.
	stalePoolDB, err := db.OpenWithOptions(poolSnap, db.OpenOptions{DedupPath: poolDedup})
	if err != nil {
		t.Fatal(err)
	}
	destID, err := stalePoolDB.CreateStorageDestination(db.StorageDestination{
		Name: "d1", Type: "local", Config: "{}", DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stalePoolDB.UpsertDedupPack(db.DedupPack{
		ID: "p-stale-pool", StorageID: destID, Path: "_vault/packs/p-stale-pool", SizeBytes: 256, ChunkCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	_ = stalePoolDB.Close()
	if err := os.WriteFile(poolDedup+"-wal", []byte("stale-wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(poolSnap, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Seed a newer compact USB-direct DB at e.dbPath.
	usbDB, err := db.OpenWithoutDedup(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := usbDB.CreateStorageDestination(db.StorageDestination{
		Name: "usb-d1", Type: "local", Config: "{}", DedupEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	_ = usbDB.Close()

	if err := e.run(t); err != nil {
		t.Fatalf("daemon RunE: %v", err)
	}

	// Stale pre-USB pool dedup.db must have been retired before reopening so it is empty
	// and ready for ensureIndexPopulated to rebuild from storage.
	rawDedup, err := sql.Open("sqlite", poolDedup)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDedup.Close()
	var cnt int
	if err := rawDedup.QueryRow("SELECT COUNT(*) FROM dedup_packs WHERE id = 'p-stale-pool'").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("stale pool dedup pack count = %d (err=%v), want 0 after USB restore", cnt, err)
	}
}

func TestDaemonStartup_HybridRetiresPoolDedupAfterUSBDirectSession(t *testing.T) {
	e := newDaemonEnv458(t)
	pool := e.mountPool(t, "cache", true)

	cfgPath := filepath.Join(filepath.Dir(e.dbPath), "vault.cfg")
	if err := config.WriteCfgValue(cfgPath, "ALLOW_UNSIGNED_SNAPSHOT", "yes"); err != nil {
		t.Fatal(err)
	}

	poolSnap := filepath.Join(pool, ".vault", "vault.db")
	poolDedup := filepath.Join(pool, ".vault", "dedup.db")
	if err := os.MkdirAll(filepath.Dir(poolSnap), 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed a stale pool dedup.db from before the USB-direct session.
	stalePoolDB, err := db.OpenWithOptions(poolSnap, db.OpenOptions{DedupPath: poolDedup})
	if err != nil {
		t.Fatal(err)
	}
	destID, err := stalePoolDB.CreateStorageDestination(db.StorageDestination{
		Name: "d1", Type: "local", Config: "{}", DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stalePoolDB.UpsertDedupPack(db.DedupPack{
		ID: "p-stale-pool", StorageID: destID, Path: "_vault/packs/p-stale-pool", SizeBytes: 256, ChunkCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// Record last_dedup_db_path as /var/local/vault/dedup.db (from a USB-direct session)
	// in the snapshot restored as "primary" so reconciliation triggers even when
	// restorationInfo.Source is not a usb_* source.
	if err := stalePoolDB.SetSetting(db.SettingLastDedupDBPath, "/var/local/vault/dedup.db"); err != nil {
		t.Fatal(err)
	}
	_ = stalePoolDB.Close()

	if err := e.run(t); err != nil {
		t.Fatalf("daemon RunE: %v", err)
	}

	// Stale pool dedup.db must have been retired before reopening.
	rawDedup, err := sql.Open("sqlite", poolDedup)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDedup.Close()
	var cnt int
	if err := rawDedup.QueryRow("SELECT COUNT(*) FROM dedup_packs WHERE id = 'p-stale-pool'").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("stale pool dedup pack count = %d (err=%v), want 0 after USB-direct path reconciliation", cnt, err)
	}

	// Updated snapshot must now record poolDedup as last_dedup_db_path.
	checkSnap, err := db.OpenWithoutDedup(poolSnap)
	if err != nil {
		t.Fatal(err)
	}
	defer checkSnap.Close()
	if got, _ := checkSnap.GetSetting(db.SettingLastDedupDBPath, ""); got != poolDedup {
		t.Errorf("restored snapshot %s = %q, want %q", db.SettingLastDedupDBPath, got, poolDedup)
	}

	// Non-hybrid daemon run records hybridWorkingDir/dedup.db as last_dedup_db_path.
	eNonHybrid := newDaemonEnv458(t)
	seedLegacyBootDBForDaemonTest(t, eNonHybrid.dbPath)
	if err := eNonHybrid.run(t); err != nil {
		t.Fatalf("non-hybrid daemon RunE: %v", err)
	}
	nonHybridDB, err := db.OpenWithoutDedup(eNonHybrid.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer nonHybridDB.Close()
	wantWorkingDedup := filepath.Join(hybridWorkingDir, "dedup.db")
	if got, _ := nonHybridDB.GetSetting(db.SettingLastDedupDBPath, ""); got != wantWorkingDedup {
		t.Errorf("non-hybrid %s = %q, want %q", db.SettingLastDedupDBPath, got, wantWorkingDedup)
	}

	// Edge branches for helpers.
	retireStaleDedupDB("")
	retireStaleDedupDB(":memory:")
	retireStaleDedupDB("/bad/../dedup.db")
	// Non-empty directory at dedup.db triggers RemoveAllowlistedFiles error log branch.
	errDir := filepath.Join(t.TempDir(), "dedup-err")
	if err := os.MkdirAll(filepath.Join(errDir, "dedup.db", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	retireStaleDedupDB(filepath.Join(errDir, "dedup.db"))

	reconcileLastDedupDBPath(nil)
	noDedupDB, err := db.OpenWithoutDedup(filepath.Join(t.TempDir(), "nodedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	reconcileLastDedupDBPath(noDedupDB)
	_ = noDedupDB.Close()

	closedDedupDB, err := db.OpenWithOptions(filepath.Join(t.TempDir(), "closed.db"), db.OpenOptions{
		DedupPath: filepath.Join(t.TempDir(), "cache", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = closedDedupDB.Close()
	reconcileUSBBackupSetting(closedDedupDB, true)
	reconcileLastDedupDBPath(closedDedupDB)

	// CLI dedup helpers: canceled context, commandContext with cmd.Context(), empty hybridWorkingDir fallback.
	resetDedupFlags458(t)
	dedupDestID = 1
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := openDedupContext(cctx, filepath.Join(t.TempDir(), "v.db"), "", "", false); err == nil {
		t.Error("expected openDedupContext error with canceled context")
	}
	cmdWithCtx := rootCmd
	cmdWithCtx.SetContext(cctx)
	if gotCtx := commandContext(cmdWithCtx); gotCtx != cctx {
		t.Error("expected commandContext to return cmd.Context()")
	}
	cmdWithCtx.SetContext(nil)

	prevWD := hybridWorkingDir
	hybridWorkingDir = ""
	dbFallback := filepath.Join(t.TempDir(), "vault.db")
	if got := resolveCLIDedupDBPath(dbFallback, ""); got != filepath.Join(filepath.Dir(dbFallback), "dedup.db") {
		t.Errorf("resolveCLIDedupDBPath empty working dir = %q", got)
	}
	hybridWorkingDir = prevWD
}

package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func createLegacyVaultFixture(t *testing.T, path string, withPendingDelete bool, packCount, chunksPerPack int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	pendingCol := ""
	if withPendingDelete {
		pendingCol = ", pending_delete INTEGER DEFAULT 0"
	}

	stmts := []string{
		`CREATE TABLE storage_destinations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			type TEXT NOT NULL,
			config TEXT NOT NULL DEFAULT '{}',
			dedup_enabled INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			storage_dest_id INTEGER REFERENCES storage_destinations(id)
		)`,
		`CREATE TABLE job_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
			status TEXT NOT NULL DEFAULT 'running',
			backup_type TEXT NOT NULL,
			started_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE restore_points (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_run_id INTEGER NOT NULL REFERENCES job_runs(id) ON DELETE CASCADE,
			job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
			backup_type TEXT NOT NULL,
			storage_path TEXT NOT NULL,
			size_bytes INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE dedup_packs (
			id TEXT PRIMARY KEY,
			storage_id INTEGER NOT NULL,
			path TEXT NOT NULL,
			size_bytes INTEGER NOT NULL,
			chunk_count INTEGER NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP` + pendingCol + `
		)`,
		`CREATE TABLE dedup_chunks (
			chunk_id BLOB NOT NULL,
			storage_id INTEGER NOT NULL,
			pack_id TEXT NOT NULL,
			offset INTEGER NOT NULL,
			length INTEGER NOT NULL,
			PRIMARY KEY (storage_id, chunk_id)
		)`,
		`CREATE TABLE dedup_gc_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			storage_id INTEGER NOT NULL,
			started_at DATETIME NOT NULL,
			completed_at DATETIME NOT NULL,
			reachable INTEGER NOT NULL DEFAULT 0,
			freed_packs INTEGER NOT NULL DEFAULT 0,
			freed_bytes INTEGER NOT NULL DEFAULT 0,
			rewritable_bytes INTEGER NOT NULL DEFAULT 0,
			error_count INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO storage_destinations (id, name, type, config, dedup_enabled) VALUES (1, 'dest1', 'local', '{}', 1)`,
		`INSERT INTO jobs (id, name, storage_dest_id) VALUES (1, 'job1', 1)`,
		`INSERT INTO job_runs (id, job_id, status, backup_type) VALUES (1, 1, 'success', 'full')`,
		`INSERT INTO restore_points (id, job_run_id, job_id, backup_type, storage_path, size_bytes) VALUES (1, 1, 1, 'full', 'job1/run1', 8192)`,
		`INSERT INTO dedup_gc_runs (storage_id, started_at, completed_at, reachable, freed_packs, freed_bytes) VALUES (1, '2026-01-01T00:00:00Z', '2026-01-01T00:01:00Z', 10, 2, 1024)`,
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("exec %s: %v", s, err)
		}
	}

	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for p := range packCount {
		packID := fmt.Sprintf("pack-%04d", p)
		packPath := fmt.Sprintf("_vault/packs/%s-%s", packID, strings.Repeat("x", 64))
		if withPendingDelete {
			pending := p % 3
			if _, err := tx.Exec(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at, pending_delete) VALUES (?, 1, ?, ?, ?, '2026-01-02 03:04:05', ?)`,
				packID, packPath, int64(1000+p), chunksPerPack, pending); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := tx.Exec(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at) VALUES (?, 1, ?, ?, ?, '2026-01-02 03:04:05')`,
				packID, packPath, int64(1000+p), chunksPerPack); err != nil {
				t.Fatal(err)
			}
		}
		for c := range chunksPerPack {
			chunkID := []byte(fmt.Sprintf("chunk-%04d-%06d-%s", p, c, strings.Repeat("y", 16)))
			if _, err := tx.Exec(`INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length) VALUES (?, 1, ?, ?, ?)`,
				chunkID, packID, int64(c*64), int64(64)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyDedupMigration_ShrinksVaultDBAndPreservesState(t *testing.T) {
	t.Parallel()

	for _, withPending := range []bool{true, false} {
		name := fmt.Sprintf("with_pending_delete=%v", withPending)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			vaultPath := filepath.Join(dir, "vault.db")
			dedupPath := filepath.Join(dir, "pool", "dedup.db")

			createLegacyVaultFixture(t, vaultPath, withPending, 40, 200)
			beforeInfo, err := os.Stat(vaultPath)
			if err != nil {
				t.Fatal(err)
			}

			d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath})
			if err != nil {
				t.Fatalf("OpenWithOptions: %v", err)
			}
			defer d.Close()

			// Verify all packs and chunks migrated into dedup.db.
			packs, err := d.ListDedupPacks(1)
			if err != nil {
				t.Fatal(err)
			}
			if len(packs) != 40 {
				t.Fatalf("migrated packs = %d, want 40", len(packs))
			}
			if withPending {
				seenPending := map[int]int{}
				for _, p := range packs {
					seenPending[p.DeleteState]++
				}
				if seenPending[PackMarked] == 0 || seenPending[PackTombstoned] == 0 {
					t.Errorf("expected pending_delete states preserved, got %v", seenPending)
				}
			}

			agg, err := d.DedupAggregates(1)
			if err != nil {
				t.Fatal(err)
			}
			if agg.TotalPacks != 40 || agg.TotalChunks != 8000 || agg.LogicalBytes != 8192 {
				t.Fatalf("agg = %+v, want packs=40 chunks=8000 logical=8192", agg)
			}

			// GC history preserved in vault.db.
			gcRun, found, err := d.LatestDedupGCRun(1)
			if err != nil || !found || gcRun.Reachable != 10 {
				t.Fatalf("GC run lost or altered: found=%v err=%v run=%+v", found, err, gcRun)
			}

			// Legacy tables removed from vault.db.
			for _, tbl := range []string{"dedup_packs", "dedup_chunks"} {
				var dummy string
				err := d.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&dummy)
				if err != sql.ErrNoRows {
					t.Errorf("vault.db still contains %s (err=%v)", tbl, err)
				}
			}

			// vault.db freelist must be 0 and file size measurably smaller.
			var freelist int64
			if err := d.QueryRow("PRAGMA freelist_count").Scan(&freelist); err != nil {
				t.Fatal(err)
			}
			if freelist != 0 {
				t.Errorf("freelist_count after migration VACUUM = %d, want 0", freelist)
			}
			afterInfo, err := os.Stat(vaultPath)
			if err != nil {
				t.Fatal(err)
			}
			if afterInfo.Size() >= beforeInfo.Size() {
				t.Errorf("vault.db size did not shrink: before=%d after=%d", beforeInfo.Size(), afterInfo.Size())
			}

			// Snapshot and USB shadow saved from migrated DB must contain no dedup tables.
			snapPath := filepath.Join(dir, "pool", "snap.db")
			usbPath := filepath.Join(dir, "usb", "vault.db.backup")
			sm := NewSnapshotManager(d, snapPath, snapPath)
			sm.SetUSBBackupPath(usbPath)
			if err := sm.FlushToUSB(); err != nil {
				t.Fatalf("FlushToUSB: %v", err)
			}
			for _, copyPath := range []string{snapPath, usbPath} {
				raw, err := sql.Open("sqlite", copyPath)
				if err != nil {
					t.Fatal(err)
				}
				for _, tbl := range []string{"dedup_packs", "dedup_chunks"} {
					var dummy string
					err := raw.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&dummy)
					if err != sql.ErrNoRows {
						t.Errorf("backup copy %s contains %s", copyPath, tbl)
					}
				}
				_ = raw.Close()
			}
		})
	}
}

func TestLegacyDedupMigration_CrashRetryAndConflictFailClosed(t *testing.T) {
	t.Parallel()

	t.Run("crash after dedup commit retries idempotently", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 2, 5)
		// Pre-populate dedup.db with the exact same rows (simulating crash after
		// dedup.db commit, before vault.db DROP TABLE).
		h, err := openDedupHandles(dedupPath)
		if err != nil {
			t.Fatal(err)
		}
		for p := range 2 {
			packID := fmt.Sprintf("pack-%04d", p)
			packPath := fmt.Sprintf("_vault/packs/%s-%s", packID, strings.Repeat("x", 64))
			if _, err := h.writer.Exec(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at, pending_delete) VALUES (?, 1, ?, ?, 5, '2026-01-02 03:04:05', ?)`,
				packID, packPath, int64(1000+p), p%3); err != nil {
				t.Fatal(err)
			}
			for c := range 5 {
				chunkID := []byte(fmt.Sprintf("chunk-%04d-%06d-%s", p, c, strings.Repeat("y", 16)))
				if _, err := h.writer.Exec(`INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length) VALUES (?, 1, ?, ?, 64)`,
					chunkID, packID, int64(c*64)); err != nil {
					t.Fatal(err)
				}
			}
		}
		_ = closeHandles(h)

		d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath})
		if err != nil {
			t.Fatalf("OpenWithOptions retry failed: %v", err)
		}
		defer d.Close()

		packs, err := d.ListDedupPacks(1)
		if err != nil || len(packs) != 2 {
			t.Fatalf("packs = %d (%v), want 2", len(packs), err)
		}
	})

	t.Run("conflicting pack in dedup.db fails closed without dropping vault.db tables", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 1, 2)
		h, err := openDedupHandles(dedupPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.writer.Exec(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count) VALUES ('pack-0000', 1, '_vault/packs/different', 999999, 1)`); err != nil {
			t.Fatal(err)
		}
		_ = closeHandles(h)

		if _, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath}); err == nil {
			t.Fatal("expected conflict error, got nil")
		}

		// Legacy tables in vault.db must still be intact.
		raw, err := sql.Open("sqlite", vaultPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		var cnt int
		if err := raw.QueryRow("SELECT COUNT(*) FROM dedup_packs").Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("vault.db dedup_packs count = %d, err=%v, want 1", cnt, err)
		}
	})

	t.Run("pending vacuum marker completes VACUUM on next open", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath})
		if err != nil {
			t.Fatal(err)
		}
		// Create freelist pages and set the pending vacuum marker.
		payload := strings.Repeat("z", 4096)
		for i := range 500 {
			if _, err := d.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`, fmt.Sprintf("vac-%03d", i), payload); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Exec(`DELETE FROM settings WHERE key LIKE 'vac-%'`); err != nil {
			t.Fatal(err)
		}
		if err := d.SetSetting(settingDedupVacuumPending, "1"); err != nil {
			t.Fatal(err)
		}
		_ = d.Close()

		d2, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath})
		if err != nil {
			t.Fatal(err)
		}
		defer d2.Close()

		var freelist int64
		if err := d2.QueryRow("PRAGMA freelist_count").Scan(&freelist); err != nil {
			t.Fatal(err)
		}
		if freelist != 0 {
			t.Errorf("freelist = %d after pending vacuum recovery, want 0", freelist)
		}
		if got, _ := d2.GetSetting(settingDedupVacuumPending, ""); got != "" {
			t.Errorf("pending vacuum marker = %q, want cleared", got)
		}
	})

	t.Run("conflicting chunk in dedup.db fails closed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 1, 2)
		h, err := openDedupHandles(dedupPath)
		if err != nil {
			t.Fatal(err)
		}
		packPath := fmt.Sprintf("_vault/packs/%s-%s", "pack-0000", strings.Repeat("x", 64))
		if _, err := h.writer.Exec(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at, pending_delete) VALUES ('pack-0000', 1, ?, 1000, 2, '2026-01-02 03:04:05', 0)`, packPath); err != nil {
			t.Fatal(err)
		}
		chunkID := []byte(fmt.Sprintf("chunk-%04d-%06d-%s", 0, 0, strings.Repeat("y", 16)))
		if _, err := h.writer.Exec(`INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length) VALUES (?, 1, 'pack-0000', 9999, 64)`, chunkID); err != nil {
			t.Fatal(err)
		}
		_ = closeHandles(h)

		if _, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath}); err == nil {
			t.Fatal("expected chunk conflict error, got nil")
		}
	})

	t.Run("SkipDedupMigration leaves legacy vault.db untouched", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 1, 2)
		d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath, SkipDedupMigration: true})
		if err != nil {
			t.Fatalf("OpenWithOptions(SkipDedupMigration): %v", err)
		}
		defer d.Close()

		if has, err := d.HasDedupPacks(context.Background(), 1); err != nil || has {
			t.Fatalf("HasDedupPacks = %v, %v, want false when migration skipped", has, err)
		}
	})

	t.Run("empty legacy tables drop without forcing VACUUM", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 0, 0)
		raw, err := sql.Open("sqlite", vaultPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
			t.Fatal(err)
		}
		// Leave unrelated freelist pages and a non-"1" pending marker to prove empty legacy
		// migration neither sets dedup_vacuum_pending nor forces VACUUM.
		payload := strings.Repeat("k", 4096)
		for i := range 20 {
			if _, err := raw.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`, fmt.Sprintf("free-%02d", i), payload); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := raw.Exec(`DELETE FROM settings WHERE key LIKE 'free-%'`); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, '0')`, settingDedupVacuumPending); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()

		d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath})
		if err != nil {
			t.Fatalf("OpenWithOptions(empty legacy): %v", err)
		}
		defer d.Close()

		for _, tbl := range []string{"dedup_packs", "dedup_chunks"} {
			var dummy string
			if err := d.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&dummy); err != sql.ErrNoRows {
				t.Errorf("empty legacy table %s still present (err=%v)", tbl, err)
			}
		}
		var freelist int64
		if err := d.QueryRow("PRAGMA freelist_count").Scan(&freelist); err != nil {
			t.Fatal(err)
		}
		if freelist == 0 {
			t.Errorf("expected freelist > 0 when no legacy rows moved (no forced VACUUM), got 0")
		}
	})

	t.Run("partial legacy schema without dedup_chunks drops dedup_packs cleanly", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 0, 0)
		raw, err := sql.Open("sqlite", vaultPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`DROP TABLE dedup_chunks`); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()

		d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath})
		if err != nil {
			t.Fatalf("OpenWithOptions(partial legacy): %v", err)
		}
		defer d.Close()

		var dummy string
		if err := d.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='dedup_packs'").Scan(&dummy); err != sql.ErrNoRows {
			t.Errorf("partial legacy dedup_packs still present (err=%v)", err)
		}
	})

	t.Run("corrupt legacy dedup_packs schema fails closed without dropping table", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 0, 0)
		raw, err := sql.Open("sqlite", vaultPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`DROP TABLE dedup_packs`,
			`CREATE TABLE dedup_packs (id TEXT PRIMARY KEY)`,
			`INSERT INTO dedup_packs (id) VALUES ('bad-pack')`,
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		_ = raw.Close()

		if _, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath}); err == nil {
			t.Fatal("expected error migrating incompatible legacy dedup_packs schema")
		}
	})

	t.Run("corrupt legacy dedup_chunks schema fails closed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 0, 0)
		raw, err := sql.Open("sqlite", vaultPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`DROP TABLE dedup_chunks`,
			`CREATE TABLE dedup_chunks (id TEXT PRIMARY KEY)`,
			`INSERT INTO dedup_chunks (id) VALUES ('bad-chunk')`,
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		_ = raw.Close()

		if _, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath}); err == nil {
			t.Fatal("expected error migrating incompatible legacy dedup_chunks schema")
		}
	})

	t.Run("copyLegacyDedupRows closed dedup writer and trigger abort errors", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		vaultPath := filepath.Join(dir, "vault.db")
		dedupPath := filepath.Join(dir, "pool", "dedup.db")

		createLegacyVaultFixture(t, vaultPath, true, 1, 1)
		d, err := OpenWithOptions(vaultPath, OpenOptions{DedupPath: dedupPath, SkipDedupMigration: true})
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()

		// 1. Insert trigger on dedup_chunks aborts copyLegacyDedupRows inside migrateLegacyDedup.
		if _, err := d.ExecDedup(`CREATE TRIGGER blk_ins_chunk BEFORE INSERT ON dedup_chunks BEGIN SELECT RAISE(ABORT, 'chunk-ins'); END;`); err != nil {
			t.Fatal(err)
		}
		if err := d.migrateLegacyDedup(t.Context()); err == nil {
			t.Error("expected migrateLegacyDedup error when dedup_chunks insert trigger aborts")
		}

		// 2. Insert trigger on dedup_packs aborts copyLegacyDedupRows.
		if _, err := d.ExecDedup(`DROP TRIGGER blk_ins_chunk; CREATE TRIGGER blk_ins_pack BEFORE INSERT ON dedup_packs BEGIN SELECT RAISE(ABORT, 'pack-ins'); END;`); err != nil {
			t.Fatal(err)
		}
		if err := d.migrateLegacyDedup(t.Context()); err == nil {
			t.Error("expected migrateLegacyDedup error when dedup_packs insert trigger aborts")
		}

		// 3. Closed dedup writer fails dedupW.Conn(ctx).
		_ = d.dedupHandles.Load().writer.Close()
		if err := d.copyLegacyDedupRows(t.Context(), true, true, true); err == nil {
			t.Error("expected copyLegacyDedupRows error when dedup writer is closed")
		}
	})
}

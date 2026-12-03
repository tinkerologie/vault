package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestRestoreDB_ResetsFreshDedupCacheAndPreservesOnRollback(t *testing.T) {
	t.Parallel()

	t.Run("successful restore activates fresh dedup.db and leaves no temp cache", func(t *testing.T) {
		t.Parallel()
		h, destID, storageDir := newFileBackedStorageHandler(t)
		dedupPath := h.db.DedupPath()
		if dedupPath == "" {
			t.Fatal("expected file-backed dedupPath")
		}
		// Seed a pack in the pre-restore dedup.db that must NOT survive a compact DB restore.
		if err := h.db.UpsertDedupPack(db.DedupPack{
			ID: "stale-pack", StorageID: destID, Path: "_vault/packs/stale", SizeBytes: 10, ChunkCount: 1,
		}); err != nil {
			t.Fatal(err)
		}

		snapPath := writePlaintextDBFixture(t, storageDir, "_vault/vault.db.latest.db")
		body := fmt.Sprintf(`{"storage_path": %q}`, snapPath)
		w := httptest.NewRecorder()
		h.RestoreDB(w, reqWithID(http.MethodPost, "/api/v1/storage/{id}/restore-db", strconv.FormatInt(destID, 10), []byte(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}

		// After restoring a compact vault.db, dedup.db is fresh (0 packs for destID).
		has, err := h.db.HasDedupPacks(context.Background(), destID)
		if err != nil {
			t.Fatalf("HasDedupPacks: %v", err)
		}
		if has {
			t.Error("expected fresh dedup.db after restoring compact vault.db")
		}
	})

	t.Run("successful restore imports legacy dedup rows if backup has them", func(t *testing.T) {
		t.Parallel()
		h, destID, storageDir := newFileBackedStorageHandler(t)

		// Build a legacy backup DB containing dedup_packs and dedup_chunks.
		srcPath := filepath.Join(t.TempDir(), "legacy.db")
		fd, err := db.OpenWithoutDedup(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = fd.Close()
		raw, err := sql.Open("sqlite", srcPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`CREATE TABLE dedup_packs (id TEXT PRIMARY KEY, storage_id INTEGER NOT NULL, path TEXT NOT NULL, size_bytes INTEGER NOT NULL, chunk_count INTEGER NOT NULL, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, pending_delete INTEGER DEFAULT 0)`,
			`CREATE TABLE dedup_chunks (chunk_id BLOB NOT NULL, storage_id INTEGER NOT NULL, pack_id TEXT NOT NULL, offset INTEGER NOT NULL, length INTEGER NOT NULL, PRIMARY KEY (storage_id, chunk_id))`,
			fmt.Sprintf(`INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count) VALUES ('legacy-pack', %d, '_vault/packs/legacy', 256, 1)`, destID),
			fmt.Sprintf(`INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length) VALUES (X'010203', %d, 'legacy-pack', 0, 256)`, destID),
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		_ = raw.Close()

		data, err := os.ReadFile(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		full := filepath.Join(storageDir, "_vault", "vault.db.latest.db")
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}

		w := httptest.NewRecorder()
		h.RestoreDB(w, reqWithID(http.MethodPost, "/api/v1/storage/{id}/restore-db", strconv.FormatInt(destID, 10), []byte(`{"storage_path":"_vault/vault.db.latest.db"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}

		has, err := h.db.HasDedupPacks(context.Background(), destID)
		if err != nil || !has {
			t.Fatalf("HasDedupPacks after legacy restore = %v, %v, want true", has, err)
		}
		hasChunk, err := h.db.HasDedupChunk(destID, []byte{1, 2, 3})
		if err != nil || !hasChunk {
			t.Fatalf("HasDedupChunk after legacy restore = %v, %v, want true", hasChunk, err)
		}
	})

	t.Run("failed swap preserves previous dedup.db", func(t *testing.T) {
		t.Parallel()
		h, destID, storageDir := newFileBackedStorageHandler(t)
		if err := h.db.UpsertDedupPack(db.DedupPack{
			ID: "keep-pack", StorageID: destID, Path: "_vault/packs/keep", SizeBytes: 10, ChunkCount: 1,
		}); err != nil {
			t.Fatal(err)
		}

		snapPath := writePlaintextDBFixture(t, storageDir, "_vault/vault.db.latest.db")
		bakPath := h.db.Path() + ".bak"
		if err := os.MkdirAll(filepath.Join(bakPath, "keep"), 0o755); err != nil {
			t.Fatal(err)
		}

		body := fmt.Sprintf(`{"storage_path": %q}`, snapPath)
		w := httptest.NewRecorder()
		h.RestoreDB(w, reqWithID(http.MethodPost, "/api/v1/storage/{id}/restore-db", strconv.FormatInt(destID, 10), []byte(body)))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", w.Code, w.Body.String())
		}

		has, err := h.db.HasDedupPacks(context.Background(), destID)
		if err != nil || !has {
			t.Fatalf("previous dedup.db lost on rollback: %v, %v", has, err)
		}
	})

	t.Run("failed dedup.db rotation aborts restore and rolls back both DBs", func(t *testing.T) {
		t.Parallel()
		h, destID, storageDir := newFileBackedStorageHandler(t)
		if err := h.db.SetSetting("restore_rollback_marker", "original-value"); err != nil {
			t.Fatal(err)
		}
		if err := h.db.UpsertDedupPack(db.DedupPack{
			ID: "keep-pack-rotation", StorageID: destID, Path: "_vault/packs/keep", SizeBytes: 10, ChunkCount: 1,
		}); err != nil {
			t.Fatal(err)
		}

		snapPath := writePlaintextDBFixture(t, storageDir, "_vault/vault.db.latest.db")
		// Make dedup.db.bak a non-empty directory so os.Rename(dedupPath, dedupBackupPath) fails.
		dedupBak := h.db.DedupPath() + ".bak"
		if err := os.MkdirAll(filepath.Join(dedupBak, "blocker"), 0o755); err != nil {
			t.Fatal(err)
		}

		body := fmt.Sprintf(`{"storage_path": %q}`, snapPath)
		w := httptest.NewRecorder()
		h.RestoreDB(w, reqWithID(http.MethodPost, "/api/v1/storage/{id}/restore-db", strconv.FormatInt(destID, 10), []byte(body)))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body = %s", w.Code, w.Body.String())
		}

		if got, err := h.db.GetSetting("restore_rollback_marker", ""); err != nil || got != "original-value" {
			t.Errorf("vault.db not rolled back after dedup rotation failure: got=%q err=%v", got, err)
		}
		has, err := h.db.HasDedupPacks(context.Background(), destID)
		if err != nil || !has {
			t.Errorf("original dedup.db not preserved after rotation failure: has=%v err=%v", has, err)
		}
	})
}

func TestRestoreDBAndSetSnapshotPath_ShareMaintenanceLock(t *testing.T) {
	t.Parallel()
	storageH, destID, storageDir := newFileBackedStorageHandler(t)
	settingsH := NewSettingsHandler(storageH.db, nil)
	settingsH.SetCfgPath(filepath.Join(t.TempDir(), "vault.cfg"))
	settingsH.SetMaintenanceLock(storageH.MaintenanceLock())

	snapPath := writePlaintextDBFixture(t, storageDir, "_vault/vault.db.latest.db")

	// 1. Hold MaintenanceLock -> RestoreDB immediately rejects with 409 Conflict.
	storageH.MaintenanceLock().Lock()
	w := httptest.NewRecorder()
	storageH.RestoreDB(w, reqWithID(http.MethodPost, "/api/v1/storage/{id}/restore-db", strconv.FormatInt(destID, 10), []byte(fmt.Sprintf(`{"storage_path": %q}`, snapPath))))
	if w.Code != http.StatusConflict {
		storageH.MaintenanceLock().Unlock()
		t.Fatalf("RestoreDB while MaintenanceLock held: status = %d, want 409; body = %s", w.Code, w.Body.String())
	}

	// 2. SetSnapshotPath blocks while MaintenanceLock is held and proceeds once released.
	newDir, err := os.MkdirTemp("/tmp", "vault-lock-snap-*")
	if err != nil {
		storageH.MaintenanceLock().Unlock()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(newDir) })
	newSnap := filepath.Join(newDir, "vault.db")

	done := make(chan int, 1)
	go func() {
		sw := httptest.NewRecorder()
		settingsH.SetSnapshotPath(sw, httptest.NewRequest(http.MethodPut, "/api/v1/settings/database", strings.NewReader(fmt.Sprintf(`{"snapshot_path": %q}`, newSnap))))
		done <- sw.Code
	}()

	select {
	case code := <-done:
		storageH.MaintenanceLock().Unlock()
		t.Fatalf("SetSnapshotPath returned status %d while MaintenanceLock was held", code)
	case <-time.After(100 * time.Millisecond):
	}

	storageH.MaintenanceLock().Unlock()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("SetSnapshotPath after unlock status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SetSnapshotPath did not complete after MaintenanceLock release")
	}
}

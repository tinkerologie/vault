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
	"testing"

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
}

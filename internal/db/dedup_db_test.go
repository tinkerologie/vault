package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenWithOptions_DedupDBPlacementAndWAL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, "vault.db")
	dedupDir := filepath.Join(dir, "pool", ".vault")
	if err := os.MkdirAll(dedupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dedupPath := filepath.Join(dedupDir, "dedup.db")

	d, err := OpenWithOptions(primaryPath, OpenOptions{DedupPath: dedupPath})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	defer d.Close()

	if d.DedupPath() != dedupPath {
		t.Fatalf("DedupPath() = %q, want %q", d.DedupPath(), dedupPath)
	}
	if _, err := os.Stat(dedupPath); err != nil {
		t.Fatalf("dedup.db not created at %s: %v", dedupPath, err)
	}

	// Primary DB must NOT contain dedup_packs or dedup_chunks.
	for _, tbl := range []string{"dedup_packs", "dedup_chunks"} {
		var name string
		err := d.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&name)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("primary vault.db should not contain %s (err=%v, name=%q)", tbl, err, name)
		}
	}

	// Dedup DB must contain dedup_packs and dedup_chunks and use WAL + pragmas.
	for _, tbl := range []string{"dedup_packs", "dedup_chunks"} {
		var name string
		if err := d.QueryRowDedup(t.Context(), "SELECT name FROM sqlite_master WHERE type='table' AND name=?", []any{tbl}, &name); err != nil {
			t.Errorf("dedup.db missing table %s: %v", tbl, err)
		}
	}

	var mode string
	if err := d.QueryRowDedup(t.Context(), "PRAGMA journal_mode", nil, &mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("dedup.db journal_mode = %q, want wal", mode)
	}
	var fk int
	if err := d.QueryRowDedup(t.Context(), "PRAGMA foreign_keys", nil, &fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("dedup.db foreign_keys = %d, want 1", fk)
	}
	var busy int
	if err := d.QueryRowDedup(t.Context(), "PRAGMA busy_timeout", nil, &busy); err != nil {
		t.Fatal(err)
	}
	if busy != 30000 {
		t.Errorf("dedup.db busy_timeout = %d, want 30000", busy)
	}
}

func TestOpenWithoutDedup_CacheFreeAndErrorsOnDedupOps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, "vault.db")
	d, err := OpenWithoutDedup(primaryPath)
	if err != nil {
		t.Fatalf("OpenWithoutDedup: %v", err)
	}
	defer d.Close()

	if _, err := os.Stat(filepath.Join(dir, "dedup.db")); !os.IsNotExist(err) {
		t.Fatalf("OpenWithoutDedup created dedup.db unexpectedly (err=%v)", err)
	}
	if _, err := d.HasDedupPacks(context.Background(), 1); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("HasDedupPacks err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p1", StorageID: 1, Path: "p", SizeBytes: 1, ChunkCount: 1}); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("UpsertDedupPack err = %v, want ErrDedupDBNotConfigured", err)
	}
}

func TestValidateDedupDBPath_RejectsBootSymlinksAndCollisions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	primary := filepath.Join(dir, "vault.db")

	// Reject /boot paths directly.
	if err := ValidateDedupDBPath("/boot/config/plugins/vault/dedup.db", primary); err == nil {
		t.Error("expected error for /boot path")
	}
	if err := ValidateDedupDBPath("/boot/dedup.db", primary); err == nil {
		t.Error("expected error for /boot root child")
	}

	// Reject basename / path collisions with primary DB or its sidecars.
	for _, collide := range []string{
		primary,
		filepath.Join(dir, "vault.db-wal"),
		filepath.Join(dir, "vault.db.tmp"),
	} {
		if err := ValidateDedupDBPath(collide, primary); err == nil {
			t.Errorf("expected collision error for %q against %q", collide, primary)
		}
	}

	// Reject symlinked dedup.db file.
	target := filepath.Join(dir, "real.db")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "dedup.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDedupDBPath(link, primary); err == nil {
		t.Error("expected error for symlinked dedup.db")
	}

	// Reject symlinked parent pointing to /boot.
	bootLink := filepath.Join(dir, "bootlink")
	if err := os.Symlink("/boot", bootLink); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDedupDBPath(filepath.Join(bootLink, "dedup.db"), primary); err == nil {
		t.Error("expected error for symlinked parent resolving to /boot")
	}

	// Reject traversal and control chars, while allowing ".." inside a directory name.
	if err := ValidateDedupDBPath(dir+"/../dedup.db", primary); err == nil {
		t.Error("expected error for .. traversal")
	}
	if err := ValidateDedupDBPath(filepath.Join(dir, `..\dedup.db`), primary); err == nil {
		t.Error("expected error for backslash .. traversal")
	}
	dotDir := filepath.Join(dir, "Test..Subtest")
	if err := os.MkdirAll(dotDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDedupDBPath(filepath.Join(dotDir, "dedup.db"), primary); err != nil {
		t.Errorf("expected directory name with .. substring to be allowed, got: %v", err)
	}
	if err := ValidateDedupDBPath(filepath.Join(dir, "bad\ndedup.db"), primary); err == nil {
		t.Error("expected error for control character")
	}
}

func TestResolveDedupDBPath_FallbackOffBoot(t *testing.T) {
	t.Parallel()
	working := filepath.Join(t.TempDir(), "working")

	got, err := ResolveDedupDBPath("/mnt/cache/.vault/vault.db", working)
	if err != nil {
		t.Fatalf("ResolveDedupDBPath(pool): %v", err)
	}
	if got != "/mnt/cache/.vault/dedup.db" {
		t.Errorf("got %q, want /mnt/cache/.vault/dedup.db", got)
	}

	// Empty snapshot path falls back to working dir.
	got, err = ResolveDedupDBPath("", working)
	if err != nil {
		t.Fatalf("ResolveDedupDBPath(empty): %v", err)
	}
	if got != filepath.Join(working, "dedup.db") {
		t.Errorf("got %q, want %q", got, filepath.Join(working, "dedup.db"))
	}

	// Snapshot path under /boot must NEVER place dedup.db on /boot.
	got, err = ResolveDedupDBPath("/boot/config/plugins/vault/vault.db", working)
	if err != nil {
		t.Fatalf("ResolveDedupDBPath(/boot): %v", err)
	}
	if strings.HasPrefix(got, "/boot") {
		t.Fatalf("dedup.db path landed under /boot: %q", got)
	}
	if got != filepath.Join(working, "dedup.db") {
		t.Errorf("got %q, want %q", got, filepath.Join(working, "dedup.db"))
	}
}

func TestDedupRoutingAggregatesAndDeleteStorageDestination(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := OpenWithOptions(filepath.Join(dir, "vault.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	dest1, err := d.CreateStorageDestination(StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	dest2, err := d.CreateStorageDestination(StorageDestination{Name: "d2", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	job1, err := d.CreateJob(Job{Name: "j1", StorageDestID: dest1})
	if err != nil {
		t.Fatal(err)
	}
	run1, err := d.CreateJobRun(JobRun{JobID: job1, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(RestorePoint{JobRunID: run1, JobID: job1, BackupType: "full", StoragePath: "x", SizeBytes: 4096}); err != nil {
		t.Fatal(err)
	}

	if err := d.UpsertDedupPack(DedupPack{ID: "p1", StorageID: dest1, Path: "_vault/packs/p1", SizeBytes: 512, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c1"), StorageID: dest1, PackID: "p1", Offset: 0, Length: 512}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p2", StorageID: dest2, Path: "_vault/packs/p2", SizeBytes: 256, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c2"), StorageID: dest2, PackID: "p2", Offset: 0, Length: 256}); err != nil {
		t.Fatal(err)
	}

	has1, err := d.HasDedupPacks(context.Background(), dest1)
	if err != nil || !has1 {
		t.Fatalf("HasDedupPacks(dest1) = %v, %v", has1, err)
	}
	agg, err := d.DedupAggregates(dest1)
	if err != nil {
		t.Fatal(err)
	}
	if agg.TotalPacks != 1 || agg.TotalChunks != 1 || agg.PhysicalBytes != 512 || agg.LogicalBytes != 4096 {
		t.Fatalf("DedupAggregates = %+v, want packs=1 chunks=1 phys=512 logical=4096", agg)
	}

	// Deleting dest1 must explicitly purge dest1 rows in dedup.db while leaving dest2 intact.
	if _, err := d.DeleteStorageDestination(dest1); err != nil {
		t.Fatalf("DeleteStorageDestination: %v", err)
	}
	has1, err = d.HasDedupPacks(context.Background(), dest1)
	if err != nil || has1 {
		t.Fatalf("HasDedupPacks(dest1) after delete = %v, %v, want false", has1, err)
	}
	hasChunk1, err := d.HasDedupChunk(dest1, []byte("c1"))
	if err != nil || hasChunk1 {
		t.Fatalf("HasDedupChunk(dest1) after delete = %v, %v, want false", hasChunk1, err)
	}
	has2, err := d.HasDedupPacks(context.Background(), dest2)
	if err != nil || !has2 {
		t.Fatalf("HasDedupPacks(dest2) after delete of dest1 = %v, %v, want true", has2, err)
	}
	hasChunk2, err := d.HasDedupChunk(dest2, []byte("c2"))
	if err != nil || !hasChunk2 {
		t.Fatalf("HasDedupChunk(dest2) after delete of dest1 = %v, %v, want true", hasChunk2, err)
	}
}

func TestDedupDB_ValidationEdgeCasesAndAtomicRebuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	primary := filepath.Join(dir, "vault.db")

	if IsBootPath("") {
		t.Error("IsBootPath(\"\") = true, want false")
	}
	if _, err := ResolveDedupDBPath("", ""); err == nil {
		t.Error("expected error when both snapshotPath and workingDir are empty")
	}
	if _, err := ResolveDedupDBPath("/boot/vault.db", "/boot/working"); err == nil {
		t.Error("expected error when fallback workingDir is on /boot")
	}
	if err := ValidateDedupDBPath("   ", primary); err == nil {
		t.Error("expected error for whitespace dedup path")
	}

	// Symlinked sidecar must be rejected even if main dedup.db path does not exist yet.
	realSidecar := filepath.Join(dir, "real-wal")
	if err := os.WriteFile(realSidecar, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cand := filepath.Join(dir, "dedup-sidecar-test.db")
	if err := os.Symlink(realSidecar, cand+"-wal"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDedupDBPath(cand, primary); err == nil {
		t.Error("expected error when dedup.db-wal is a symlink")
	}

	// Test RebuildDedupDestinationIndex commit and rollback in dedup.db.
	d, err := OpenWithOptions(primary, OpenOptions{DedupPath: filepath.Join(dir, "pool", "dedup.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "rb", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p-orig", StorageID: destID, Path: "_vault/packs/p-orig", SizeBytes: 100, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c-orig"), StorageID: destID, PackID: "p-orig", Offset: 0, Length: 100}); err != nil {
		t.Fatal(err)
	}

	// Callback returning an error must roll back the DELETE + INSERT cleanly.
	boom := os.ErrInvalid
	err = d.RebuildDedupDestinationIndex(context.Background(), destID, func(
		replacePack func(DedupPack) error,
		replaceChunk func(DedupChunk) error,
	) error {
		if err := replacePack(DedupPack{ID: "p-new", StorageID: destID, Path: "_vault/packs/p-new", SizeBytes: 200, ChunkCount: 1}); err != nil {
			return err
		}
		if err := replaceChunk(DedupChunk{ChunkID: []byte("c-new"), StorageID: destID, PackID: "p-new", Offset: 0, Length: 200}); err != nil {
			return err
		}
		return boom
	})
	if err != boom {
		t.Fatalf("RebuildDedupDestinationIndex err = %v, want %v", err, boom)
	}
	if has, err := d.HasDedupChunk(destID, []byte("c-orig")); err != nil || !has {
		t.Fatalf("rollback failed: original chunk missing (%v, %v)", has, err)
	}

	// Successful rebuild replaces old packs/chunks with the new set.
	err = d.RebuildDedupDestinationIndex(context.Background(), destID, func(
		replacePack func(DedupPack) error,
		replaceChunk func(DedupChunk) error,
	) error {
		if err := replacePack(DedupPack{ID: "p-new", StorageID: destID, Path: "_vault/packs/p-new", SizeBytes: 200, ChunkCount: 1}); err != nil {
			return err
		}
		return replaceChunk(DedupChunk{ChunkID: []byte("c-new"), StorageID: destID, PackID: "p-new", Offset: 0, Length: 200})
	})
	if err != nil {
		t.Fatalf("RebuildDedupDestinationIndex commit failed: %v", err)
	}
	if has, _ := d.HasDedupChunk(destID, []byte("c-orig")); has {
		t.Error("expected c-orig to be removed after rebuild commit")
	}
	if has, err := d.HasDedupChunk(destID, []byte("c-new")); err != nil || !has {
		t.Errorf("expected c-new after rebuild commit (%v, %v)", has, err)
	}

	// Cancelled context fails cleanly inside RebuildDedupDestinationIndex.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.RebuildDedupDestinationIndex(cctx, destID, func(func(DedupPack) error, func(DedupChunk) error) error {
		return nil
	}); err == nil {
		t.Error("expected error on cancelled RebuildDedupDestinationIndex context")
	}
}

func TestDedupDB_OpenOptionsAndWithoutDedup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// File-backed primary DB with :memory: dedup.db (ephemeral cache).
	memDedupDB, err := OpenWithOptions(filepath.Join(dir, "mem-dedup-vault.db"), OpenOptions{DedupPath: ":memory:"})
	if err != nil {
		t.Fatalf("OpenWithOptions(:memory: dedup): %v", err)
	}
	_ = memDedupDB.Close()

	// Reject /boot dedup.db path at open.
	if _, err := OpenWithOptions(filepath.Join(dir, "boot-rej.db"), OpenOptions{DedupPath: "/boot/dedup.db"}); err == nil {
		t.Error("expected OpenWithOptions to reject /boot dedup path")
	}
	if _, _, err := (&DB{path: "/boot/config/plugins/vault/vault.db"}).resolveInitialDedupPath(OpenOptions{}); err == nil {
		t.Error("expected resolveInitialDedupPath error when primary DB is on /boot without DedupPath")
	}

	// Reject non-directory parent for dedup.db.
	blockingFile := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenWithOptions(filepath.Join(dir, "dir-err.db"), OpenOptions{DedupPath: filepath.Join(blockingFile, "dedup.db")}); err == nil {
		t.Error("expected OpenWithOptions error when dedup parent is a file")
	}

	// OpenWithoutDedup disables dedup repo operations cleanly without affecting primary metadata.
	noDedup, err := OpenWithoutDedup(filepath.Join(dir, "nodedup.db"))
	if err != nil {
		t.Fatalf("OpenWithoutDedup: %v", err)
	}
	defer noDedup.Close()

	destID, err := noDedup.CreateStorageDestination(StorageDestination{Name: "nd", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noDedup.HasDedupPacks(context.Background(), destID); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("HasDedupPacks err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, err := noDedup.ListDedupPacks(destID); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("ListDedupPacks err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, err := noDedup.ListDedupChunksByPack(destID, "p1"); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("ListDedupChunksByPack err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, err := noDedup.LocateDedupChunksContext(context.Background(), destID, [][]byte{[]byte("c1")}); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("LocateDedupChunksContext err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, err := noDedup.DedupAggregates(destID); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("DedupAggregates err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, _, _, err := noDedup.LocateDedupChunk(destID, []byte("c1")); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("LocateDedupChunk err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := noDedup.QueryRowDedup(t.Context(), "SELECT 1", nil, new(int)); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("QueryRowDedup on WithoutDedup err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := noDedup.UpsertDedupPack(DedupPack{ID: "p1", StorageID: destID}); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("UpsertDedupPack err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := noDedup.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c1"), StorageID: destID, PackID: "p1"}); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("UpsertDedupChunk err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := noDedup.DeleteDedupPack(destID, "p1"); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("DeleteDedupPack err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := noDedup.RepointDedupChunks(destID, []DedupChunk{{ChunkID: []byte("c1"), StorageID: destID, PackID: "p2"}}); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("RepointDedupChunks err = %v, want ErrDedupDBNotConfigured", err)
	}
	if err := noDedup.DropDedupState(destID); err != nil {
		t.Errorf("DropDedupState on WithoutDedup err = %v, want nil", err)
	}
	if err := noDedup.DeleteDedupState(destID); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("DeleteDedupState err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, err := noDedup.ExecDedup("SELECT 1"); !errors.Is(err, ErrDedupDBNotConfigured) {
		t.Errorf("ExecDedup err = %v, want ErrDedupDBNotConfigured", err)
	}
	if _, err := noDedup.DeleteStorageDestination(destID); err != nil {
		t.Errorf("DeleteStorageDestination on WithoutDedup err = %v, want nil", err)
	}
}

func TestDedupDB_HandleFailureRollbackAndIntegrityErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := OpenWithOptions(filepath.Join(dir, "vault.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "err-dest", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// Constraint error inside RebuildDedupDestinationIndex rolls back cleanly.
	if err := d.RebuildDedupDestinationIndex(context.Background(), destID, func(
		replacePack func(DedupPack) error,
		replaceChunk func(DedupChunk) error,
	) error {
		if err := replacePack(DedupPack{ID: "p1", StorageID: destID, Path: "x", SizeBytes: 1, ChunkCount: 1}); err != nil {
			return err
		}
		return replaceChunk(DedupChunk{ChunkID: nil, StorageID: destID, PackID: "p1", Offset: 0, Length: 1})
	}); err == nil {
		t.Error("expected NOT NULL constraint error for nil chunk_id")
	}

	// Read-only target directory causes MoveDedupDB reserve file error before swap.
	if os.Geteuid() != 0 {
		roDir := filepath.Join(dir, "ro-target")
		if err := os.MkdirAll(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roDir, 0o755) }()
		if _, err := d.MoveDedupDB(context.Background(), filepath.Join(roDir, "dedup.db")); err == nil {
			t.Error("expected MoveDedupDB error on read-only target directory")
		}
	}

	// Closing underlying dedup reader causes reader ops to error.
	h := d.dedupHandles.Load()
	_ = h.reader.Close()
	if err := integrityCheckSQLDB(t.Context(), h.reader); err == nil {
		t.Error("expected integrityCheckSQLDB error on closed handle")
	}
	if _, err := d.HasDedupPacks(context.Background(), destID); err == nil {
		t.Error("expected HasDedupPacks error with closed reader")
	}
	if _, err := d.ListDedupPacks(destID); err == nil {
		t.Error("expected ListDedupPacks error with closed reader")
	}
	if _, err := d.ListDedupChunksByPack(destID, "p1"); err == nil {
		t.Error("expected ListDedupChunksByPack error with closed reader")
	}
	if _, err := d.LocateDedupChunksContext(context.Background(), destID, [][]byte{[]byte("c1")}); err == nil {
		t.Error("expected LocateDedupChunksContext error with closed reader")
	}
	if _, err := d.DedupAggregates(destID); err == nil {
		t.Error("expected DedupAggregates error with closed reader")
	}

	// Closing underlying dedup writer causes DeleteStorageDestination to roll back primary DB!
	_ = h.writer.Close()
	if _, err := d.DeleteStorageDestination(destID); err == nil {
		t.Fatal("expected DeleteStorageDestination error when dedup writer is closed")
	}
	if _, err := d.GetStorageDestination(destID); err != nil {
		t.Errorf("DeleteStorageDestination did not roll back primary destination row: %v", err)
	}
	if err := d.DeleteDedupState(destID); err == nil {
		t.Error("expected DeleteDedupState error with closed writer")
	}
	if _, err := d.MoveDedupDB(context.Background(), filepath.Join(dir, "pool2", "dedup.db")); err == nil {
		t.Error("expected MoveDedupDB error with closed source writer")
	}

	// Closed primary writer checks in migration helpers.
	_ = d.writer().Close()
	if err := d.migrateLegacyDedup(context.Background()); err == nil {
		t.Error("expected migrateLegacyDedup error on closed primary writer")
	}
	if err := d.cleanupLegacyDedupTables(context.Background(), true, true, true); err == nil {
		t.Error("expected cleanupLegacyDedupTables error on closed primary writer")
	}
	if err := d.completePendingDedupVacuum(context.Background()); err == nil {
		t.Error("expected completePendingDedupVacuum error on closed primary writer")
	}
}

func TestMoveDedupDB_SymlinkIdentityNoOp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dedupPath := filepath.Join(realDir, "dedup.db")
	d, err := OpenWithOptions(filepath.Join(dir, "vault.db"), OpenOptions{DedupPath: dedupPath})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "sym", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p-sym", StorageID: destID, Path: "_vault/packs/p-sym", SizeBytes: 64, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c-sym"), StorageID: destID, PackID: "p-sym", Offset: 0, Length: 64}); err != nil {
		t.Fatal(err)
	}

	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	mig, err := d.MoveDedupDB(t.Context(), filepath.Join(linkDir, "dedup.db"))
	if err != nil || mig != nil {
		t.Fatalf("MoveDedupDB via symlinked parent = (%+v, %v), want (nil, nil)", mig, err)
	}
	if d.DedupPath() != dedupPath {
		t.Errorf("d.DedupPath() = %q, want %q", d.DedupPath(), dedupPath)
	}
	if _, err := os.Stat(dedupPath); err != nil {
		t.Fatalf("live dedup.db deleted by symlink MoveDedupDB: %v", err)
	}
	has, err := d.HasDedupChunk(destID, []byte("c-sym"))
	if err != nil || !has {
		t.Fatalf("HasDedupChunk after symlink no-op = (%v, %v), want (true, nil)", has, err)
	}
}

func TestDedupDB_SameLocationAndErrorBranches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d1 := filepath.Join(dir, "a", "dedup.db")
	d2 := filepath.Join(dir, "b", "dedup.db")
	if err := os.MkdirAll(filepath.Dir(d1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(d2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d1, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(d1, d2); err != nil {
		t.Fatal(err)
	}
	if !SameDedupDBLocation(d1, d2) {
		t.Errorf("SameDedupDBLocation hardlinked files = false, want true")
	}

	// OpenWithOptions rejects invalid dedup path and /boot implicit sibling.
	if _, err := OpenWithOptions(filepath.Join(dir, "vault.db"), OpenOptions{DedupPath: dir + "/../bad/dedup.db"}); err == nil {
		t.Error("expected OpenWithOptions error on traversal dedup path")
	}
	if _, err := OpenWithOptions("/boot/config/plugins/vault/vault.db", OpenOptions{}); err == nil {
		t.Error("expected OpenWithOptions error when /boot primary DB omits DedupPath")
	}
	blocking := filepath.Join(dir, "file-dir")
	if err := os.WriteFile(blocking, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openDedupHandles(filepath.Join(blocking, "dedup.db")); err == nil {
		t.Error("expected openDedupHandles error when parent is a file")
	}

	// deleteDedupIndexForStorage returns nil when WithoutDedup and errors when writer closed.
	noDedup, err := OpenWithoutDedup(filepath.Join(dir, "nodedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer noDedup.Close()
	if err := noDedup.deleteDedupIndexForStorage(1); err != nil {
		t.Errorf("deleteDedupIndexForStorage on WithoutDedup = %v, want nil", err)
	}

	dbWithDedup, err := OpenWithOptions(filepath.Join(dir, "withdedup.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbWithDedup.Close()
	destID, err := dbWithDedup.CreateStorageDestination(StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := dbWithDedup.UpsertDedupPack(DedupPack{ID: "p1", StorageID: destID, Path: "_vault/packs/p1", SizeBytes: 10, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	// RebuildDedupDestinationIndexIfEmpty is a no-op when packs already exist.
	called := false
	if err := dbWithDedup.RebuildDedupDestinationIndexIfEmpty(t.Context(), destID, func(func(DedupPack) error, func(DedupChunk) error) error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("RebuildDedupDestinationIndexIfEmpty: %v", err)
	}
	if called {
		t.Error("RebuildDedupDestinationIndexIfEmpty should not replay when destination already has packs")
	}

	_ = dbWithDedup.dedupHandles.Load().writer.Close()
	if err := dbWithDedup.deleteDedupIndexForStorage(destID); err == nil {
		t.Error("expected deleteDedupIndexForStorage error when dedup writer is closed")
	}

	// nil stagedDedupMove helpers and MoveDedupDB after Close() are safe no-ops.
	var nilMove *stagedDedupMove
	if oldP, newP := nilMove.commit(); oldP != "" || newP != "" {
		t.Errorf("nil commit = (%q, %q), want empty", oldP, newP)
	}
	nilMove.abort()

	dbMoveClosed, err := OpenWithOptions(filepath.Join(dir, "closed-move.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache2", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = dbMoveClosed.Close()
	if mig, err := dbMoveClosed.MoveDedupDB(t.Context(), filepath.Join(dir, "cache3", "dedup.db")); err != nil || mig != nil {
		t.Errorf("MoveDedupDB after Close = (%+v, %v), want (nil, nil)", mig, err)
	}

	// deleteDedupIndexForStorage error inside tx (DELETE FROM dedup_packs fails when table dropped).
	dbDrop, err := OpenWithOptions(filepath.Join(dir, "drop-pack.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache4", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbDrop.Close()
	if _, err := dbDrop.ExecDedup("DROP TABLE dedup_packs"); err != nil {
		t.Fatal(err)
	}
	if err := dbDrop.deleteDedupIndexForStorage(1); err == nil {
		t.Error("expected deleteDedupIndexForStorage error when dedup_packs table is missing")
	}

	// completePendingDedupVacuum returns nil when settingDedupVacuumPending != "1".
	if err := dbDrop.SetSetting(settingDedupVacuumPending, "0"); err != nil {
		t.Fatal(err)
	}
	if err := dbDrop.completePendingDedupVacuum(t.Context()); err != nil {
		t.Errorf("completePendingDedupVacuum(0) = %v, want nil", err)
	}

	// ListDedupPacks scan error and RebuildDedupDestinationIndexIfEmpty closed error.
	dbScan, err := OpenWithOptions(filepath.Join(dir, "scan-err.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache5", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbScan.Close()
	if _, err := dbScan.ExecDedup("INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count) VALUES ('bad', 1, 'p', 'not-int', 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := dbScan.ListDedupPacks(1); err == nil {
		t.Error("expected ListDedupPacks scan error on non-integer size_bytes")
	}
	_ = dbDrop.dedupHandles.Load().writer.Close()
	if err := dbDrop.RebuildDedupDestinationIndexIfEmpty(t.Context(), 1, func(func(DedupPack) error, func(DedupChunk) error) error { return nil }); err == nil {
		t.Error("expected RebuildDedupDestinationIndexIfEmpty error on closed dedup writer")
	}

	// deleteDedupIndexForStorage error on first statement (dedup_chunks missing).
	dbNoChunks, err := OpenWithOptions(filepath.Join(dir, "no-chunks.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache6", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbNoChunks.Close()
	if _, err := dbNoChunks.ExecDedup("DROP TABLE dedup_chunks"); err != nil {
		t.Fatal(err)
	}
	if err := dbNoChunks.deleteDedupIndexForStorage(1); err == nil {
		t.Error("expected deleteDedupIndexForStorage error when dedup_chunks table is missing")
	}

	// MoveDedupDB into a read-only parent directory (new subdir) fails at mkdirAllValidated.
	if os.Geteuid() != 0 {
		roParent := filepath.Join(dir, "ro-parent")
		if err := os.MkdirAll(roParent, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roParent, 0o755) }()
		if _, err := dbNoChunks.MoveDedupDB(t.Context(), filepath.Join(roParent, "sub", "dedup.db")); err == nil {
			t.Error("expected MoveDedupDB error when creating subdirectory under read-only parent")
		}
	}

	// completePendingDedupVacuum returns error when context is canceled.
	if err := dbNoChunks.SetSetting(settingDedupVacuumPending, "1"); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := dbNoChunks.completePendingDedupVacuum(cctx); err == nil {
		t.Error("expected completePendingDedupVacuum error with canceled context")
	}

	// columnExistsInSQLDB error on closed DB.
	_ = dbDrop.dedupHandles.Load().reader.Close()
	if _, err := columnExistsInSQLDB(t.Context(), dbDrop.dedupHandles.Load().reader, "dedup_packs", "pending_delete"); err == nil {
		t.Error("expected columnExistsInSQLDB error on closed DB")
	}

	// cleanupLegacyDedupTables error when trigger aborts DELETE on non-empty table.
	if _, err := dbNoChunks.Exec(`CREATE TABLE dedup_packs (id TEXT PRIMARY KEY); INSERT INTO dedup_packs (id) VALUES ('x'); CREATE TRIGGER block_del_packs BEFORE DELETE ON dedup_packs BEGIN SELECT RAISE(ABORT, 'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := dbNoChunks.cleanupLegacyDedupTables(t.Context(), true, false, false); err == nil {
		t.Error("expected cleanupLegacyDedupTables error when DELETE trigger aborts")
	}

	// rebuildDedupDestinationIndex error paths via triggers / dropped tables.
	dbReb, err := OpenWithOptions(filepath.Join(dir, "reb-err.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache7", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbReb.Close()
	if err := dbReb.UpsertDedupPack(DedupPack{ID: "p1", StorageID: 1, Path: "p", SizeBytes: 1, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := dbReb.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c1"), StorageID: 1, PackID: "p1", Offset: 0, Length: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := dbReb.ExecDedup(`CREATE TRIGGER blk_ins_pack BEFORE INSERT ON dedup_packs BEGIN SELECT RAISE(ABORT, 'ins-pack'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := dbReb.RebuildDedupDestinationIndex(t.Context(), 1, func(replacePack func(DedupPack) error, _ func(DedupChunk) error) error {
		return replacePack(DedupPack{ID: "p2", StorageID: 1, Path: "p2", SizeBytes: 1, ChunkCount: 1})
	}); err == nil {
		t.Error("expected replacePack error")
	}
	if _, err := dbReb.ExecDedup(`CREATE TRIGGER blk_del_pack BEFORE DELETE ON dedup_packs BEGIN SELECT RAISE(ABORT, 'del-pack'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := dbReb.RebuildDedupDestinationIndex(t.Context(), 1, func(func(DedupPack) error, func(DedupChunk) error) error { return nil }); err == nil {
		t.Error("expected clear dedup_packs error")
	}
	if _, err := dbReb.ExecDedup(`CREATE TRIGGER blk_del_chunk BEFORE DELETE ON dedup_chunks BEGIN SELECT RAISE(ABORT, 'del-chunk'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := dbReb.RebuildDedupDestinationIndex(t.Context(), 1, func(func(DedupPack) error, func(DedupChunk) error) error { return nil }); err == nil {
		t.Error("expected clear dedup_chunks error")
	}
	if _, err := dbReb.ExecDedup(`DROP TRIGGER blk_del_chunk; DROP TRIGGER blk_del_pack; DROP TABLE dedup_chunks;`); err != nil {
		t.Fatal(err)
	}
	if err := dbReb.RebuildDedupDestinationIndex(t.Context(), 1, func(func(DedupPack) error, func(DedupChunk) error) error { return nil }); err == nil {
		t.Error("expected prepare replace chunk error when dedup_chunks dropped")
	}
	if _, err := dbReb.ExecDedup(`DROP TABLE dedup_packs;`); err != nil {
		t.Fatal(err)
	}
	if err := dbReb.RebuildDedupDestinationIndexIfEmpty(t.Context(), 1, func(func(DedupPack) error, func(DedupChunk) error) error { return nil }); err == nil {
		t.Error("expected check existing dedup packs error when dedup_packs dropped")
	}
	if err := dbReb.RebuildDedupDestinationIndex(t.Context(), 1, func(func(DedupPack) error, func(DedupChunk) error) error { return nil }); err == nil {
		t.Error("expected clear dedup chunks error when dedup_chunks dropped")
	}

	// openDedupHandles fails on read-only non-initialized dedup.db file.
	if os.Geteuid() != 0 {
		roDedupFile := filepath.Join(dir, "ro-dedup.db")
		if err := os.WriteFile(roDedupFile, []byte{}, 0o444); err != nil {
			t.Fatal(err)
		}
		if _, err := openDedupHandles(roDedupFile); err == nil {
			t.Error("expected openDedupHandles error on read-only 0-byte file")
		}
	}

	// completePendingDedupVacuum errors: VACUUM inside open transaction and trigger blocking DELETE on settings.
	dbVac, err := OpenWithOptions(filepath.Join(dir, "vac-err.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache8", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbVac.Close()
	if err := dbVac.SetSetting(settingDedupVacuumPending, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := dbVac.Exec(`CREATE TRIGGER blk_del_vac BEFORE DELETE ON settings WHEN OLD.key = 'dedup_vacuum_pending' BEGIN SELECT RAISE(ABORT, 'del-vac'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := dbVac.completePendingDedupVacuum(t.Context()); err == nil {
		t.Error("expected completePendingDedupVacuum error when DELETE trigger blocks clearing marker")
	}
	if _, err := dbVac.Exec(`DROP TRIGGER blk_del_vac`); err != nil {
		t.Fatal(err)
	}
	if _, err := dbVac.Exec(`PRAGMA query_only = ON`); err != nil {
		t.Fatal(err)
	}
	if err := dbVac.completePendingDedupVacuum(t.Context()); err == nil {
		t.Error("expected completePendingDedupVacuum error when query_only=ON")
	}
	_, _ = dbVac.Exec(`PRAGMA query_only = OFF`)

	// migrateLegacyDedup propagates cleanupLegacyDedupTables error and copyLegacyDedupRows ATTACH error.
	if err := dbNoChunks.migrateLegacyDedup(t.Context()); err == nil {
		t.Error("expected migrateLegacyDedup error when cleanupLegacyDedupTables trigger aborts")
	}
	dbAttachErr := &DB{path: filepath.Join(dir, "missing-dir", "vault.db")}
	dbAttachErr.dedupHandles.Store(dbVac.dedupHandles.Load())
	dbAttachErr.handles.Store(dbVac.handles.Load())
	if err := dbAttachErr.copyLegacyDedupRows(t.Context(), false, false, false); err == nil {
		t.Error("expected copyLegacyDedupRows ATTACH error on missing directory primary path")
	}

	// deleteDedupIndexForStorage error on DELETE FROM dedup_packs (with dedup_packs intact).
	dbPackTrig, err := OpenWithOptions(filepath.Join(dir, "pack-trig.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache9", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbPackTrig.Close()
	if err := dbPackTrig.UpsertDedupPack(DedupPack{ID: "px", StorageID: 1, Path: "p", SizeBytes: 1, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := dbPackTrig.ExecDedup(`CREATE TRIGGER blk_del_pack_2 BEFORE DELETE ON dedup_packs BEGIN SELECT RAISE(ABORT, 'pack-del'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := dbPackTrig.deleteDedupIndexForStorage(1); err == nil {
		t.Error("expected deleteDedupIndexForStorage error when dedup_packs delete trigger aborts")
	}

	// migrateLegacyDedup propagates cleanupLegacyDedupTables error when settings marker insert aborts.
	dbMigClean, err := OpenWithOptions(filepath.Join(dir, "mig-clean.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "cache10", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dbMigClean.Close()
	if _, err := dbMigClean.Exec(`
		CREATE TABLE dedup_packs (id TEXT PRIMARY KEY, storage_id INTEGER NOT NULL, path TEXT NOT NULL, size_bytes INTEGER NOT NULL, chunk_count INTEGER NOT NULL, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, pending_delete INTEGER DEFAULT 0);
		INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count) VALUES ('p-mig', 1, 'p', 1, 1);
		CREATE TRIGGER blk_vac_marker BEFORE INSERT ON settings WHEN NEW.key = 'dedup_vacuum_pending' BEGIN SELECT RAISE(ABORT, 'marker-blk'); END;
	`); err != nil {
		t.Fatal(err)
	}
	if err := dbMigClean.migrateLegacyDedup(t.Context()); err == nil {
		t.Error("expected migrateLegacyDedup error when vacuum marker trigger aborts")
	}
}

package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSetSnapshotPath_MovesDedupDBWithWALAndPreservesForeignFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldDir := filepath.Join(dir, "pool1", ".vault")
	newDir := filepath.Join(dir, "pool2", "custom")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSnap := filepath.Join(oldDir, "vault.db")
	newSnap := filepath.Join(newDir, "vault.db")
	oldDedup := filepath.Join(oldDir, "dedup.db")
	newDedup := filepath.Join(newDir, "dedup.db")

	// Unrelated file in newDir and oldDir (if not .vault) must be untouched.
	foreign := filepath.Join(newDir, "unrelated.txt")
	if err := os.WriteFile(foreign, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(dir, "working"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := OpenWithOptions(filepath.Join(dir, "working", "vault.db"), OpenOptions{DedupPath: oldDedup})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p-wal", StorageID: destID, Path: "_vault/packs/p-wal", SizeBytes: 128, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c-wal"), StorageID: destID, PackID: "p-wal", Offset: 0, Length: 128}); err != nil {
		t.Fatal(err)
	}

	sm := NewSnapshotManager(d, oldSnap, oldSnap)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}

	mig, err := sm.SetSnapshotPath(newSnap)
	if err != nil {
		t.Fatalf("SetSnapshotPath(newSnap): %v", err)
	}
	if mig == nil || !mig.Completed {
		t.Fatalf("expected completed migration, got %+v", mig)
	}
	if d.DedupPath() != newDedup {
		t.Errorf("d.DedupPath() = %q, want %q", d.DedupPath(), newDedup)
	}
	if _, err := os.Stat(newDedup); err != nil {
		t.Errorf("new dedup.db missing at %s: %v", newDedup, err)
	}
	if _, err := os.Stat(oldDedup); !os.IsNotExist(err) {
		t.Errorf("old dedup.db still exists at %s (err=%v)", oldDedup, err)
	}
	for _, sidecar := range []string{oldDedup + "-wal", oldDedup + "-shm"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Errorf("old sidecar %s still exists", sidecar)
		}
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Errorf("empty .vault directory %s was not retired", oldDir)
	}

	// Committed WAL data survived the move and live handle still reads/writes cleanly.
	has, err := d.HasDedupChunk(destID, []byte("c-wal"))
	if err != nil || !has {
		t.Fatalf("HasDedupChunk after move = %v, %v, want true", has, err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p-after", StorageID: destID, Path: "_vault/packs/p-after", SizeBytes: 64, ChunkCount: 1}); err != nil {
		t.Fatalf("write after move: %v", err)
	}

	// Same-directory move is a no-op for dedup.db.
	if _, err := sm.SetSnapshotPath(newSnap); err != nil {
		t.Fatalf("same-path SetSnapshotPath: %v", err)
	}
	if d.DedupPath() != newDedup {
		t.Errorf("DedupPath changed on same-dir SetSnapshotPath: %q", d.DedupPath())
	}

	// Foreign file untouched.
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep-me" {
		t.Errorf("foreign file disturbed: %q (%v)", got, err)
	}

	// Reset to default moves dedup.db back.
	if _, err := sm.SetSnapshotPath(""); err != nil {
		t.Fatalf("SetSnapshotPath reset: %v", err)
	}
	if d.DedupPath() != oldDedup {
		t.Errorf("DedupPath after reset = %q, want %q", d.DedupPath(), oldDedup)
	}
	if _, err := os.Stat(newDedup); !os.IsNotExist(err) {
		t.Errorf("custom dedup.db not retired after reset: %v", err)
	}
	if has, err := d.HasDedupPacks(context.Background(), destID); err != nil || !has {
		t.Fatalf("HasDedupPacks after reset = %v, %v", has, err)
	}
}

func TestSetSnapshotPath_TargetFailureAndSymlinkRejectionKeepOldCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldDir := filepath.Join(dir, "old")
	badDir := filepath.Join(dir, "bad")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSnap := filepath.Join(oldDir, "vault.db")
	oldDedup := filepath.Join(oldDir, "dedup.db")

	if err := os.MkdirAll(filepath.Join(dir, "working"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := OpenWithOptions(filepath.Join(dir, "working", "vault.db"), OpenOptions{DedupPath: oldDedup})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p1", StorageID: destID, Path: "_vault/packs/p1", SizeBytes: 10, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}

	sm := NewSnapshotManager(d, oldSnap, oldSnap)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}

	// Plant a symlink at target dedup.db to force MoveDedupDB rejection.
	victim := filepath.Join(dir, "victim.db")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(badDir, "dedup.db")); err != nil {
		t.Fatal(err)
	}

	badSnap := filepath.Join(badDir, "vault.db")
	if _, err := sm.SetSnapshotPath(badSnap); err == nil {
		t.Fatal("expected SetSnapshotPath error when target dedup.db is a symlink")
	}

	// Old snapshot path and dedup handle must remain active and usable.
	if sm.SnapshotPath() != oldSnap {
		t.Errorf("SnapshotPath() = %q, want %q after failure", sm.SnapshotPath(), oldSnap)
	}
	if d.DedupPath() != oldDedup {
		t.Errorf("DedupPath() = %q, want %q after failure", d.DedupPath(), oldDedup)
	}
	if has, err := d.HasDedupPacks(context.Background(), destID); err != nil || !has {
		t.Errorf("old dedup handle unusable after failed move: %v, %v", has, err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Errorf("symlink victim modified: %q", got)
	}
	if _, err := os.Stat(badSnap); !os.IsNotExist(err) {
		t.Errorf("failed target snapshot %s was left behind", badSnap)
	}
}

func TestMoveDedupDB_EdgeCasesAndWorkingDedupDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dedupA := filepath.Join(dir, "a", "dedup.db")
	dedupB := filepath.Join(dir, "b", "dedup.db")

	d, err := OpenWithOptions(filepath.Join(dir, "vault.db"), OpenOptions{DedupPath: dedupA})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	sm := NewSnapshotManager(d, filepath.Join(dir, "a", "vault.db"), filepath.Join(dir, "a", "vault.db"))
	sm.SetWorkingDedupDir(filepath.Join(dir, "working"))
	if sm.workingDedupDir != filepath.Join(dir, "working") {
		t.Fatalf("workingDedupDir = %q, want %q", sm.workingDedupDir, filepath.Join(dir, "working"))
	}

	// Cancelled context fails before moving.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.MoveDedupDB(cctx, dedupB); err == nil {
		t.Error("expected error on cancelled context")
	}

	// In-memory and /boot targets are rejected.
	if _, err := d.MoveDedupDB(context.Background(), ":memory:"); err == nil {
		t.Error("expected error moving dedup.db to :memory:")
	}
	if _, err := d.MoveDedupDB(context.Background(), "/boot/config/plugins/vault/dedup.db"); err == nil {
		t.Error("expected error moving dedup.db to /boot")
	}

	// Same path is a nil no-op.
	if mig, err := d.MoveDedupDB(context.Background(), dedupA); err != nil || mig != nil {
		t.Errorf("same-path MoveDedupDB = (%v, %v), want (nil, nil)", mig, err)
	}

	// Valid move succeeds even if stale sidecars or .tmp exist in target dir.
	if err := os.MkdirAll(filepath.Dir(dedupB), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{dedupB + "-wal", dedupB + ".tmp"} {
		if err := os.WriteFile(s, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mig, err := d.MoveDedupDB(context.Background(), dedupB)
	if err != nil || mig == nil || !mig.Completed {
		t.Fatalf("MoveDedupDB(dedupB) = (%+v, %v), want completed", mig, err)
	}
	if _, err := os.Stat(dedupB + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("stale target .tmp was not cleaned up")
	}
	if rawWAL, walErr := os.ReadFile(dedupB + "-wal"); walErr == nil && string(rawWAL) == "stale" {
		t.Errorf("stale target -wal was not cleaned up before opening %s", dedupB)
	}

	// Moving into a path whose parent is a file fails cleanly.
	blocking := filepath.Join(dir, "file-parent")
	if err := os.WriteFile(blocking, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MoveDedupDB(context.Background(), filepath.Join(blocking, "dedup.db")); err == nil {
		t.Error("expected MoveDedupDB error when target parent is a file")
	}

	working := filepath.Join(dir, "working")
	if got := targetDedupPathForSnapshot("/boot/config/plugins/vault/vault.db", "/tmp/cur/dedup.db", working); got != filepath.Join(working, "dedup.db") {
		t.Errorf("targetDedupPathForSnapshot(/boot) = %q, want %q", got, filepath.Join(working, "dedup.db"))
	}
	if got := targetDedupPathForSnapshot("/boot/config/plugins/vault/vault.db", "/tmp/cur/dedup.db", ""); got != "/tmp/cur/dedup.db" {
		t.Errorf("targetDedupPathForSnapshot(/boot empty working) = %q, want /tmp/cur/dedup.db", got)
	}

	// Non-removable source dedup.db records incomplete migration warning instead of failing move.
	dedupC := filepath.Join(dir, "c", "dedup.db")
	dirB := filepath.Dir(dedupB)
	sm2 := NewSnapshotManager(d, filepath.Join(dirB, "vault.db"), filepath.Join(dirB, "vault.db"))
	if err := sm2.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dirB, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dirB, 0o755) }()

	migWarn, err := sm2.SetSnapshotPath(filepath.Join(dir, "c", "vault.db"))
	if err != nil {
		t.Fatalf("SetSnapshotPath(c) with read-only old dir failed: %v", err)
	}
	if os.Geteuid() != 0 && (migWarn == nil || migWarn.Completed || migWarn.Warning == "") {
		t.Errorf("expected incomplete migration warning for read-only old dir, got %+v", migWarn)
	}
	if d.DedupPath() != dedupC {
		t.Errorf("d.DedupPath() = %q, want %q", d.DedupPath(), dedupC)
	}
	_ = os.Chmod(dirB, 0o755)

	// SetSnapshotPath with SnapshotAuth cleans up .auth envelope when dedup move fails.
	encDir := filepath.Join(dir, "enc-fail")
	if err := os.MkdirAll(encDir, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "enc-victim")
	_ = os.WriteFile(victim, []byte("keep"), 0o600)
	if err := os.Symlink(victim, filepath.Join(encDir, "dedup.db")); err != nil {
		t.Fatal(err)
	}
	encSnap := filepath.Join(dir, "c", "vault.db")
	smEnc := NewSnapshotManager(d, encSnap, encSnap)
	smEnc.SetSnapshotAuth(NewSnapshotAuth([]byte("0123456789abcdef0123456789abcdef"), dir, false))
	if _, err := smEnc.SetSnapshotPath(filepath.Join(encDir, "vault.db")); err == nil {
		t.Fatal("expected SetSnapshotPath with symlinked target dedup.db to fail")
	}
	if _, err := os.Stat(envelopePath(filepath.Join(encDir, "vault.db"))); !os.IsNotExist(err) {
		t.Errorf("expected failed target .auth envelope to be removed, stat err = %v", err)
	}
}

func TestSetSnapshotPath_RejectsDedupCollisionBeforeWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldDir := filepath.Join(dir, "old")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSnap := filepath.Join(oldDir, "vault.db")
	customDedup := filepath.Join(dir, "custom-cache", "custom.db")

	d, err := OpenWithOptions(filepath.Join(dir, "working.db"), OpenOptions{DedupPath: customDedup})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	sm := NewSnapshotManager(d, oldSnap, oldSnap)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}

	newDir := filepath.Join(dir, "new-unused")
	cases := []struct {
		name string
		path string
	}{
		{"dedup.db basename", filepath.Join(newDir, "dedup.db")},
		{"dedup.db-wal sidecar", filepath.Join(newDir, "dedup.db-wal")},
		{"dedup.db.tmp artifact", filepath.Join(newDir, "dedup.db.tmp")},
		{"boot dedup.db", "/boot/config/plugins/vault/dedup.db"},
		{"collides with active custom dedup", customDedup},
		{"collides with active custom dedup sidecar", customDedup + "-wal"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := sm.SetSnapshotPathContext(t.Context(), tc.path); err == nil {
				t.Fatalf("expected collision rejection for %q", tc.path)
			}
			if sm.SnapshotPath() != oldSnap {
				t.Errorf("SnapshotPath changed to %q on rejected collision", sm.SnapshotPath())
			}
			if d.DedupPath() != customDedup {
				t.Errorf("DedupPath changed to %q on rejected collision", d.DedupPath())
			}
		})
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Errorf("rejected collision path created directory %s", newDir)
	}
}

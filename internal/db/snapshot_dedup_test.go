package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestSetSnapshotPathWithCommit_RollbackLeavesOldDedupActiveWithoutCopyBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldDir := filepath.Join(dir, "oldpool", ".vault")
	newDir := filepath.Join(dir, "newpool", ".vault")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSnap := filepath.Join(oldDir, "vault.db")
	oldDedup := filepath.Join(oldDir, "dedup.db")
	newSnap := filepath.Join(newDir, "vault.db")
	newDedup := filepath.Join(newDir, "dedup.db")

	workingDB := filepath.Join(dir, "working", "vault.db")
	if err := os.MkdirAll(filepath.Dir(workingDB), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := OpenWithOptions(workingDB, OpenOptions{DedupPath: oldDedup})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p-orig", StorageID: destID, Path: "_vault/packs/p-orig", SizeBytes: 64, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(DedupChunk{ChunkID: []byte("c-orig"), StorageID: destID, PackID: "p-orig", Offset: 0, Length: 64}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting(SettingLastDedupDBPath, oldDedup); err != nil {
		t.Fatal(err)
	}

	sm := NewSnapshotManager(d, oldSnap, oldSnap)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}

	// Make oldDir read-only so any attempt to copy dedup.db back from newDir to
	// oldDir would fail (simulating a full old pool). Two-phase staged move must
	// keep oldH and oldDedup untouched and only clean up the staged newDedup.
	if os.Geteuid() != 0 {
		if err := os.Chmod(oldDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(oldDir, 0o755) }()
	}

	oldInfoBefore, err := os.Stat(oldDedup)
	if err != nil {
		t.Fatal(err)
	}

	wantCommitErr := errors.New("boom writing SNAPSHOT_PATH")
	_, gotErr := sm.SetSnapshotPathWithCommitContext(t.Context(), newSnap, func() error {
		return wantCommitErr
	})
	var commitErr *SnapshotCommitError
	if !errors.As(gotErr, &commitErr) {
		t.Fatalf("expected *SnapshotCommitError, got %v", gotErr)
	}
	if !errors.Is(gotErr, wantCommitErr) {
		t.Errorf("Unwrap() did not match wantCommitErr: %v", gotErr)
	}
	if !strings.Contains(commitErr.Error(), wantCommitErr.Error()) {
		t.Errorf("SnapshotCommitError.Error() = %q, want %q", commitErr.Error(), wantCommitErr.Error())
	}

	if d.DedupPath() != oldDedup {
		t.Errorf("d.DedupPath() = %q, want %q", d.DedupPath(), oldDedup)
	}
	if sm.SnapshotPath() != oldSnap {
		t.Errorf("sm.SnapshotPath() = %q, want %q", sm.SnapshotPath(), oldSnap)
	}
	oldInfoAfter, err := os.Stat(oldDedup)
	if err != nil {
		t.Fatalf("oldDedup missing after abort: %v", err)
	}
	if !os.SameFile(oldInfoBefore, oldInfoAfter) {
		t.Errorf("oldDedup was replaced/copied back instead of staying untouched in place")
	}
	if has, err := d.HasDedupChunk(destID, []byte("c-orig")); err != nil || !has {
		t.Errorf("HasDedupChunk after abort = (%v, %v), want (true, nil)", has, err)
	}
	if err := d.UpsertDedupPack(DedupPack{ID: "p-after-abort", StorageID: destID, Path: "_vault/packs/p-after-abort", SizeBytes: 32, ChunkCount: 1}); err != nil {
		t.Errorf("write to old dedup handle after abort failed: %v", err)
	}
	if got, _ := d.GetSetting(SettingLastDedupDBPath, ""); got != oldDedup {
		t.Errorf("%s = %q, want %q after rollback", SettingLastDedupDBPath, got, oldDedup)
	}
	for _, gone := range []string{newSnap, newSnap + ".tmp", newDedup, newDedup + ".tmp", newDedup + "-wal", newDedup + "-shm"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("staged target artifact %s left behind after abort (err=%v)", gone, err)
		}
	}
}

func TestSnapshotAndDedupValidationErrorBranches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := OpenWithOptions(filepath.Join(dir, "vault.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// CheckSnapshotDedupCollision rejects invalid/traversal paths and /boot workingDedupDir collision.
	if err := CheckSnapshotDedupCollision("", ""); err == nil {
		t.Error("expected error for empty snapshot path")
	}
	if err := CheckSnapshotDedupCollision("/tmp/a/../b/vault.db", ""); err == nil {
		t.Error("expected error for traversal snapshot path")
	}
	if err := checkSnapshotDedupCollision("/boot/config/plugins/vault/dedup.db", "/tmp/work", ""); err == nil {
		t.Error("expected error for reserved dedup.db basename under /boot")
	}
	if err := checkSnapshotDedupCollision("/boot/config/plugins/vault/vault.db", "/tmp/work", "/boot/config/plugins/vault/vault.db"); err == nil {
		t.Error("expected collision error when curDedupPaths matches /boot snapshot")
	}
	if err := checkSnapshotVsDedupCollision("/tmp/a/vault.db", "/tmp/a/vault.db", "/tmp/a/vault.db"); err == nil {
		t.Error("expected direct path collision")
	}

	// SetSnapshotPathWithCommitContext early validation & canceled ctx branches.
	sm := NewSnapshotManager(d, filepath.Join(dir, "pool", "vault.db"), filepath.Join(dir, "pool", "vault.db"))
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := sm.SetSnapshotPathWithCommitContext(cctx, filepath.Join(dir, "b", "vault.db"), nil); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	if _, err := sm.SetSnapshotPathWithCommitContext(t.Context(), "/etc/passwd", nil); err == nil {
		t.Error("expected location policy error")
	}
	// Parent path is a file -> mkdirAllValidated fails and rolls back SettingLastDedupDBPath.
	fileParent := filepath.Join(dir, "file-parent")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.SetSnapshotPathWithCommitContext(t.Context(), filepath.Join(fileParent, "vault.db"), nil); err == nil {
		t.Error("expected mkdirAllValidated error when parent is a file")
	}

	// Canceled while waiting on saveMu.
	ctxWait, cancelWait := context.WithCancel(t.Context())
	sm.saveMu.Lock()
	started := make(chan struct{})
	waitErrCh := make(chan error, 1)
	go func() {
		close(started)
		_, err := sm.SetSnapshotPathWithCommitContext(ctxWait, filepath.Join(dir, "b", "vault.db"), nil)
		waitErrCh <- err
	}()
	<-started
	time.Sleep(15 * time.Millisecond)
	cancelWait()
	sm.saveMu.Unlock()
	if err := <-waitErrCh; !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled while waiting on saveMu, got %v", err)
	}

	// SetSnapshotPathWithCommitContext with SnapshotAuth cleans up .auth envelope on commitFn failure,
	// and rollbackLastDedup logs cleanly if SettingLastDedupDBPath rollback fails.
	authDir := filepath.Join(dir, "auth-commit-fail")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dAuthCommit, err := OpenWithOptions(filepath.Join(dir, "auth-commit-work.db"), OpenOptions{
		DedupPath: filepath.Join(dir, "auth-commit-old", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dAuthCommit.Close()
	if _, err := dAuthCommit.Exec(`CREATE TRIGGER block_last_dedup_rb BEFORE UPDATE ON settings WHEN NEW.key = 'last_dedup_db_path' AND NEW.value = '' BEGIN SELECT RAISE(ABORT, 'rb-blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	smAC := NewSnapshotManager(dAuthCommit, filepath.Join(dir, "auth-commit-old", "vault.db"), filepath.Join(dir, "auth-commit-old", "vault.db"))
	smAC.SetSnapshotAuth(NewSnapshotAuth([]byte("0123456789abcdef0123456789abcdef"), dir, false))
	if err := smAC.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	acSnap := filepath.Join(authDir, "vault.db")
	if _, err := smAC.SetSnapshotPathWithCommitContext(t.Context(), acSnap, func() error {
		return errors.New("commit fail")
	}); err == nil {
		t.Fatal("expected SnapshotCommitError")
	}
	if _, err := os.Stat(envelopePath(acSnap)); !os.IsNotExist(err) {
		t.Errorf("failed commit target .auth envelope left behind")
	}

	// Same snapshot path while dedup.db moves from custom location into snapshot dir
	// exercises mig == nil && dedupMig != nil merge branch.
	customDedup := filepath.Join(dir, "custom-dedup-src", "dedup.db")
	dMerge, err := OpenWithOptions(filepath.Join(dir, "merge-work.db"), OpenOptions{DedupPath: customDedup})
	if err != nil {
		t.Fatal(err)
	}
	defer dMerge.Close()
	mergeSnap := filepath.Join(dir, "merge-pool", "vault.db")
	smMerge := NewSnapshotManager(dMerge, mergeSnap, mergeSnap)
	if err := smMerge.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	if mig, err := smMerge.SetSnapshotPath(mergeSnap); err != nil || mig == nil || !mig.Completed {
		t.Fatalf("same-snap dedup move = (%+v, %v), want completed SnapshotMigration", mig, err)
	}

	// Writable old snapshot dir + read-only old dedup dir exercises mig.Warning == "" with !dedupMig.Completed.
	if os.Geteuid() != 0 {
		roDedupDir := filepath.Join(dir, "ro-dedup-only")
		if err := os.MkdirAll(roDedupDir, 0o755); err != nil {
			t.Fatal(err)
		}
		dWarn, err := OpenWithOptions(filepath.Join(dir, "warn-work.db"), OpenOptions{
			DedupPath: filepath.Join(roDedupDir, "dedup.db"),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer dWarn.Close()
		wSnap := filepath.Join(dir, "rw-snap-old", "vault.db")
		smWarn := NewSnapshotManager(dWarn, wSnap, wSnap)
		if err := smWarn.SaveSnapshot(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDedupDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roDedupDir, 0o755) }()
		migW, err := smWarn.SetSnapshotPath(filepath.Join(dir, "rw-snap-new", "vault.db"))
		if err != nil {
			t.Fatalf("SetSnapshotPath with roDedupDir: %v", err)
		}
		if migW == nil || migW.Completed || migW.Warning == "" {
			t.Errorf("expected incomplete dedup warning, got %+v", migW)
		}
		_ = os.Chmod(roDedupDir, 0o755)
	}

	// SettingLastDedupDBPath write failure returns error before modifying files.
	if _, err := dMerge.Exec(`CREATE TRIGGER block_last_dedup BEFORE INSERT ON settings WHEN NEW.key = 'last_dedup_db_path' BEGIN SELECT RAISE(ABORT, 'blocked'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := smMerge.SetSnapshotPath(filepath.Join(dir, "merge-pool-2", "vault.db")); err == nil {
		t.Error("expected SetSnapshotPath error when SettingLastDedupDBPath trigger aborts")
	}

	// Failure during prepareDedupDBMove AFTER saveSnapshotToPathLocked cleans up
	// the newly written snapshot + .auth envelope and rolls back SettingLastDedupDBPath.
	failDir := filepath.Join(dir, "post-snap-fail")
	if err := os.MkdirAll(failDir, 0o755); err != nil {
		t.Fatal(err)
	}
	smAuth := NewSnapshotManager(d, filepath.Join(dir, "pool", "vault.db"), filepath.Join(dir, "pool", "vault.db"))
	smAuth.SetSnapshotAuth(NewSnapshotAuth([]byte("0123456789abcdef0123456789abcdef"), dir, false))
	if err := smAuth.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "post-victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.afterBackupStep = func(more bool) {
		if !more {
			_ = os.Symlink(victim, filepath.Join(failDir, "dedup.db"))
		}
	}
	failSnap := filepath.Join(failDir, "vault.db")
	_, postErr := smAuth.SetSnapshotPathWithCommitContext(t.Context(), failSnap, nil)
	d.afterBackupStep = nil
	if postErr == nil {
		t.Fatal("expected prepareDedupDBMove error after saveSnapshotToPathLocked")
	}
	if _, err := os.Stat(failSnap); !os.IsNotExist(err) {
		t.Errorf("new snapshot %s left behind after post-save dedup failure", failSnap)
	}
	if _, err := os.Stat(envelopePath(failSnap)); !os.IsNotExist(err) {
		t.Errorf("new snapshot envelope left behind after post-save dedup failure")
	}

	// Combined warning when both old snapshot dir and old dedup dir are read-only.
	if os.Geteuid() != 0 {
		roBoth := filepath.Join(dir, "ro-both")
		if err := os.MkdirAll(roBoth, 0o755); err != nil {
			t.Fatal(err)
		}
		dBoth, err := OpenWithOptions(filepath.Join(dir, "both-work.db"), OpenOptions{
			DedupPath: filepath.Join(roBoth, "dedup.db"),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer dBoth.Close()
		smBoth := NewSnapshotManager(dBoth, filepath.Join(roBoth, "vault.db"), filepath.Join(roBoth, "vault.db"))
		if err := smBoth.SaveSnapshot(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roBoth, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roBoth, 0o755) }()
		migBoth, err := smBoth.SetSnapshotPath(filepath.Join(dir, "both-dest", "vault.db"))
		if err != nil {
			t.Fatalf("SetSnapshotPath with roBoth: %v", err)
		}
		if migBoth == nil || migBoth.Completed || !strings.Contains(migBoth.Warning, ";") {
			t.Errorf("expected combined warning in SnapshotMigration, got %+v", migBoth)
		}
		_ = os.Chmod(roBoth, 0o755)
	}

	// Validated fs helpers reject relative and traversal paths.
	for _, bad := range []string{"rel/path", "/tmp/a/../b"} {
		if err := removeValidated(bad); err == nil {
			t.Errorf("removeValidated(%q) succeeded, want error", bad)
		}
		if err := mkdirAllValidated(bad, 0o750); err == nil {
			t.Errorf("mkdirAllValidated(%q) succeeded, want error", bad)
		}
		if _, err := statValidated(bad); err == nil {
			t.Errorf("statValidated(%q) succeeded, want error", bad)
		}
		if err := renameValidated(bad, "/tmp/ok"); err == nil {
			t.Errorf("renameValidated(%q, ...) succeeded, want error", bad)
		}
		if err := renameValidated("/tmp/ok", bad); err == nil {
			t.Errorf("renameValidated(..., %q) succeeded, want error", bad)
		}
		if _, err := openFileValidated(bad, os.O_RDONLY, 0o600); err == nil {
			t.Errorf("openFileValidated(%q) succeeded, want error", bad)
		}
		if _, err := openValidated(bad); err == nil {
			t.Errorf("openValidated(%q) succeeded, want error", bad)
		}
		if err := chtimesValidated(bad, sm.LastSnapshot(), sm.LastSnapshot()); err == nil {
			t.Errorf("chtimesValidated(%q) succeeded, want error", bad)
		}
	}
}

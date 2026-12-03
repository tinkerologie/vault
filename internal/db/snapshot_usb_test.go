package db

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/fsstat"
)

func TestUSBShadowPreflight_FAT32AndFreeSpace(t *testing.T) {
	const fatLimit = int64((1 << 32) - 1)
	const headroom = uint64(64 << 20)

	cases := []struct {
		name        string
		fsInfo      fsstat.FilesystemInfo
		fsErr       error
		sourceSize  int64
		sizeErr     error
		wantOutcome USBShadowOutcome
	}{
		{
			name:        "FAT below limit succeeds",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: uint64(fatLimit) + headroom, IsFAT: true, FSType: "vfat/msdos"},
			sourceSize:  fatLimit - 1,
			wantOutcome: USBShadowWritten,
		},
		{
			name:        "FAT at exact 4 GiB - 1 limit skips",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: uint64(fatLimit) + headroom + 1024, IsFAT: true, FSType: "vfat/msdos"},
			sourceSize:  fatLimit,
			wantOutcome: USBShadowSkipped,
		},
		{
			name:        "FAT above 4 GiB - 1 skips",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: uint64(fatLimit) + headroom + 4096, IsFAT: true, FSType: "vfat/msdos"},
			sourceSize:  fatLimit + 1024,
			wantOutcome: USBShadowSkipped,
		},
		{
			name:        "non-FAT at 4 GiB succeeds",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: uint64(1<<32) + headroom, IsFAT: false, FSType: "zfs"},
			sourceSize:  1 << 32,
			wantOutcome: USBShadowWritten,
		},
		{
			name:        "exact headroom boundary passes",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: 4096 + headroom, IsFAT: true, FSType: "vfat/msdos"},
			sourceSize:  4096,
			wantOutcome: USBShadowWritten,
		},
		{
			name:        "one byte below headroom boundary skips",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: 4096 + headroom - 1, IsFAT: true, FSType: "vfat/msdos"},
			sourceSize:  4096,
			wantOutcome: USBShadowSkipped,
		},
		{
			name:        "overflow-safe huge size skips",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: uint64(math.MaxInt64) + 1024, IsFAT: false},
			sourceSize:  math.MaxInt64,
			wantOutcome: USBShadowSkipped,
		},
		{
			name:        "statfs failure skips safely",
			fsErr:       errors.New("statfs failed"),
			sourceSize:  4096,
			wantOutcome: USBShadowSkipped,
		},
		{
			name:        "source size probe failure skips safely",
			fsInfo:      fsstat.FilesystemInfo{FreeBytes: 1 << 30, IsFAT: false},
			sizeErr:     errors.New("stat failed"),
			wantOutcome: USBShadowSkipped,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			d := setupTestDB(t)
			snapPath := filepath.Join(dir, "pool", "vault.db")
			usbPath := filepath.Join(dir, "boot", "vault.db.backup")

			if err := os.MkdirAll(filepath.Dir(usbPath), 0o755); err != nil {
				t.Fatal(err)
			}
			priorContent := []byte("prior-valid-shadow")
			if err := os.WriteFile(usbPath, priorContent, 0o600); err != nil {
				t.Fatal(err)
			}
			priorTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
			if err := os.Chtimes(usbPath, priorTime, priorTime); err != nil {
				t.Fatal(err)
			}

			sm := NewSnapshotManager(d, snapPath, snapPath)
			sm.SetUSBBackupPath(usbPath)
			sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
				return tc.fsInfo, tc.fsErr
			})
			sm.SetUSBSourceSizeFunc(func(string) (int64, error) {
				return tc.sourceSize, tc.sizeErr
			})

			res := sm.FlushToUSBResult()
			if res.SnapshotErr != nil {
				t.Fatalf("SnapshotErr = %v, want nil", res.SnapshotErr)
			}
			if res.ShadowOutcome != tc.wantOutcome {
				t.Fatalf("ShadowOutcome = %v, want %v (reason=%q err=%v)", res.ShadowOutcome, tc.wantOutcome, res.ShadowReason, res.ShadowErr)
			}
			// Regular FlushToUSB must treat skipped shadow as non-fatal.
			if err := sm.FlushToUSB(); err != nil {
				t.Fatalf("FlushToUSB returned unexpected error: %v", err)
			}

			gotBytes, err := os.ReadFile(usbPath)
			if err != nil {
				t.Fatalf("ReadFile usbPath: %v", err)
			}
			fi, err := os.Stat(usbPath)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantOutcome == USBShadowSkipped {
				if !bytes.Equal(gotBytes, priorContent) {
					t.Errorf("skipped write modified existing shadow")
				}
				if !fi.ModTime().Equal(priorTime) {
					t.Errorf("skipped write altered existing shadow mtime: got %v want %v", fi.ModTime(), priorTime)
				}
				if _, err := os.Stat(usbPath + ".tmp"); !os.IsNotExist(err) {
					t.Errorf("skipped write left temp file behind: %v", err)
				}
				// Skipped write must not advance throttle timestamp.
				if !sm.lastUSBBackup.IsZero() {
					t.Errorf("skipped write advanced lastUSBBackup to %v", sm.lastUSBBackup)
				}
			} else {
				if bytes.Equal(gotBytes, priorContent) {
					t.Errorf("expected shadow to be overwritten on %v", tc.name)
				}
				if sm.lastUSBBackup.IsZero() {
					t.Errorf("successful write did not update lastUSBBackup")
				}
			}
		})
	}
}

func TestUSBShadowPreflight_PoolFailureFallbackIncludesWAL(t *testing.T) {
	dir := t.TempDir()
	d := setupTestDB(t)

	// Insert substantial WAL data without checkpointing so the live main file
	// stays smaller than the standalone online backup artifact.
	payload := string(bytes.Repeat([]byte("A"), 4096))
	for i := 0; i < 40; i++ {
		if _, err := d.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)`, "wal_test_"+string(rune('a'+i)), payload); err != nil {
			t.Fatal(err)
		}
	}

	mainInfo, err := os.Stat(d.Path())
	if err != nil {
		t.Fatal(err)
	}

	// Make primary snapshot fail (parent is a regular file) so USB backup takes
	// the working-DB fallback path.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(blocker, "sub", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")
	if err := os.MkdirAll(filepath.Dir(usbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	prior := []byte("keep-me")
	if err := os.WriteFile(usbPath, prior, 0o600); err != nil {
		t.Fatal(err)
	}

	// Allow enough space for the tiny main file + headroom, which is LESS than
	// the full WAL-merged standalone SQLite artifact + headroom.
	const headroom = uint64(64 << 20)
	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.SetUSBBackupPath(usbPath)
	var probedDir string
	sm.SetUSBStatFSFunc(func(targetDir string) (fsstat.FilesystemInfo, error) {
		probedDir = targetDir
		return fsstat.FilesystemInfo{
			FreeBytes: uint64(mainInfo.Size()) + headroom + 1024,
			IsFAT:     false,
		}, nil
	})

	res := sm.FlushToUSBResult()
	if res.SnapshotErr == nil {
		t.Fatal("expected SnapshotErr when snapshot parent is a file")
	}
	if res.ShadowOutcome != USBShadowSkipped {
		t.Fatalf("ShadowOutcome = %v, want USBShadowSkipped (main=%d)", res.ShadowOutcome, mainInfo.Size())
	}
	if probedDir != filepath.Dir(usbPath) {
		t.Errorf("probedDir = %q, want %q", probedDir, filepath.Dir(usbPath))
	}
	got, err := os.ReadFile(usbPath)
	if err != nil || !bytes.Equal(got, prior) {
		t.Fatalf("existing USB shadow altered on fallback skip: got=%q err=%v", got, err)
	}
}

func TestSnapshotManager_DisableAndEnableUSBBackup(t *testing.T) {
	dir := t.TempDir()
	d := setupTestDB(t)
	snapPath := filepath.Join(dir, "pool", "vault.db")
	bootDir := filepath.Join(dir, "boot")
	usbPath := filepath.Join(bootDir, "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	sm.usbMinInterval = 24 * time.Hour

	if res := sm.FlushToUSBResult(); res.SnapshotErr != nil || res.ShadowOutcome != USBShadowWritten {
		t.Fatalf("initial flush = %+v", res)
	}
	// Plant sibling tmp and an unrelated file in bootDir.
	if err := os.WriteFile(usbPath+".tmp", []byte("stale-tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(bootDir, "vault.cfg")
	if err := os.WriteFile(unrelated, []byte("PORT=24085\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Disable: removes owned shadow + tmp, keeps unrelated files, blocks further writes.
	disRes := sm.SetUSBBackupEnabled(false)
	if disRes.ShadowOutcome != USBShadowDisabled || disRes.ShadowErr != nil {
		t.Fatalf("disable result = %+v", disRes)
	}
	if sm.USBBackupEnabled() {
		t.Fatal("USBBackupEnabled() = true after disable")
	}
	for _, p := range []string{usbPath, usbPath + ".tmp"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists after disable (err=%v)", p, err)
		}
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated file %s removed on disable: %v", unrelated, err)
	}

	// Subsequent FlushToUSB must persist pool snapshot and skip USB shadow.
	if res := sm.FlushToUSBResult(); res.SnapshotErr != nil || res.ShadowOutcome != USBShadowDisabled {
		t.Fatalf("flush while disabled = %+v", res)
	}
	if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
		t.Errorf("USB shadow recreated while disabled")
	}

	// Re-enable: immediately writes fresh shadow bypassing 24h throttle.
	enRes := sm.SetUSBBackupEnabled(true)
	if enRes.SnapshotErr != nil || enRes.ShadowOutcome != USBShadowWritten || enRes.ShadowErr != nil {
		t.Fatalf("enable result = %+v", enRes)
	}
	if !sm.USBBackupEnabled() {
		t.Fatal("USBBackupEnabled() = false after enable")
	}
	if _, err := os.Stat(usbPath); err != nil {
		t.Errorf("USB shadow not immediately written on enable: %v", err)
	}
}

func TestSnapshotManager_DisableSerializesWithQueuedWriter(t *testing.T) {
	dir := t.TempDir()
	d := setupTestDB(t)
	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}

	// Hold the statfs probe inside an active USB backup write, trigger disable
	// concurrently, then release the probe. Once disable returns, no shadow file
	// may remain or appear afterwards.
	inProbe := make(chan struct{})
	releaseProbe := make(chan struct{})
	var once sync.Once
	sm.SetUSBStatFSFunc(func(p string) (fsstat.FilesystemInfo, error) {
		once.Do(func() {
			close(inProbe)
			<-releaseProbe
		})
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = sm.FlushToUSB()
	}()

	enteringUSBMu := make(chan struct{})
	sm.beforeUSBMuLock = func() { close(enteringUSBMu) }

	<-inProbe
	disableDone := make(chan FlushResult, 1)
	go func() {
		disableDone <- sm.SetUSBBackupEnabled(false)
	}()
	<-enteringUSBMu
	close(releaseProbe)

	res := <-disableDone
	sm.beforeUSBMuLock = nil
	wg.Wait()
	if res.ShadowErr != nil {
		t.Fatalf("disable error: %v", res.ShadowErr)
	}
	if _, err := os.Stat(usbPath); !os.IsNotExist(err) {
		t.Fatalf("USB shadow exists after serialized disable (err=%v)", err)
	}
}

func TestSnapshotManager_USBAccessorsAndRetirementEdges(t *testing.T) {
	dir := t.TempDir()
	d := setupTestDB(t)
	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	sm := NewSnapshotManager(d, snapPath, snapPath)

	// Enabling with empty path stays disabled cleanly.
	emptyRes := sm.SetUSBBackupEnabled(true)
	if emptyRes.ShadowOutcome != USBShadowDisabled {
		t.Fatalf("empty enable outcome = %v, want USBShadowDisabled", emptyRes.ShadowOutcome)
	}
	if err := sm.RetireUSBBackupArtifacts(); err != nil {
		t.Fatalf("RetireUSBBackupArtifacts on empty path: %v", err)
	}

	// Invalid path rejected by ConfigureUSBBackup.
	sm.ConfigureUSBBackup("/bad/../vault.db.backup", true)
	if sm.USBBackupPath() != "" {
		t.Fatalf("USBBackupPath = %q, want empty", sm.USBBackupPath())
	}

	sm.ConfigureUSBBackup(usbPath, true)
	if sm.USBBackupPath() != usbPath {
		t.Fatalf("USBBackupPath = %q, want %q", sm.USBBackupPath(), usbPath)
	}
	sm.SetUSBBackupPolicy(false)
	if sm.USBBackupPath() != "" || sm.USBBackupEnabled() {
		t.Fatalf("SetUSBBackupPolicy(false) did not disable USBBackupPath/Enabled")
	}
	sm.SetUSBBackupPolicy(true)
	if sm.USBBackupPath() != usbPath || !sm.USBBackupEnabled() {
		t.Fatalf("SetUSBBackupPolicy(true) did not re-enable USBBackupPath/Enabled")
	}

	// Resetting probe hooks to nil restores defaults without panicking.
	sm.SetUSBStatFSFunc(nil)
	sm.SetUSBSourceSizeFunc(nil)

	// Missing parent directory during retirement is a no-op.
	if err := sm.RetireUSBBackupArtifacts(); err != nil {
		t.Fatalf("RetireUSBBackupArtifacts on missing dir: %v", err)
	}

	// Non-empty directory at usbPath causes retire error.
	if err := os.MkdirAll(filepath.Join(usbPath, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	disRes := sm.SetUSBBackupEnabled(false)
	if disRes.ShadowErr == nil {
		t.Fatal("expected error when retiring non-empty directory")
	}

	// Negative source size skips preflight safely.
	sm.ConfigureUSBBackup(filepath.Join(dir, "boot2", "vault.db.backup"), true)
	sm.SetUSBSourceSizeFunc(func(string) (int64, error) { return -1, nil })
	if res := sm.FlushToUSBResult(); res.ShadowOutcome != USBShadowSkipped {
		t.Fatalf("negative source size outcome = %v, want USBShadowSkipped", res.ShadowOutcome)
	}

	// Invalid path to retireUSBShadowArtifacts returns validation error.
	if err := retireUSBShadowArtifacts("/bad/../vault.db.backup"); err == nil {
		t.Fatal("expected error for traversal path in retireUSBShadowArtifacts")
	}
}

func TestCopySnapshotArtifactContext_Cancellation(t *testing.T) {
	dir := t.TempDir()
	d := setupTestDB(t)
	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")

	if err := os.MkdirAll(filepath.Dir(snapPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(usbPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a snapshot larger than 2 chunks (>512 KiB) so chunked copy runs multiple iterations.
	snapPayload := bytes.Repeat([]byte("S"), 600<<10)
	if err := os.WriteFile(snapPath, snapPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	priorContent := []byte("prior-usb-shadow")
	if err := os.WriteFile(usbPath, priorContent, 0o600); err != nil {
		t.Fatal(err)
	}
	priorTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(usbPath, priorTime, priorTime); err != nil {
		t.Fatal(err)
	}

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	// 1. Pre-cancelled context aborts immediately without touching destination or .tmp.
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	if err := sm.copySnapshotArtifactContext(preCtx, snapPath, usbPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled copySnapshotArtifactContext err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(usbPath + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("pre-cancelled copy left temp file behind: %v", err)
	}

	// 2. Mid-copy cancellation after the first 256 KiB chunk cleans up .tmp and keeps prior USB shadow.
	midCtx, midCancel := context.WithCancel(t.Context())
	chunks := 0
	sm.afterUSBChunkCopy = func() {
		chunks++
		if chunks == 1 {
			midCancel()
		}
	}
	defer func() { sm.afterUSBChunkCopy = nil }()

	outcome, _, err := sm.saveUSBBackupWithOutcome(midCtx, true, true)
	if outcome != USBShadowFailed || !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-copy cancel = (outcome=%v, err=%v), want (USBShadowFailed, context.Canceled)", outcome, err)
	}
	if chunks != 1 {
		t.Errorf("copied %d chunk(s), want 1 before cancel", chunks)
	}
	if _, err := os.Stat(usbPath + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("cancelled copy left temp file behind: %v", err)
	}
	got, err := os.ReadFile(usbPath)
	if err != nil || !bytes.Equal(got, priorContent) {
		t.Errorf("existing USB shadow altered on cancel: got=%q err=%v", got, err)
	}
	fi, err := os.Stat(usbPath)
	if err != nil || !fi.ModTime().Equal(priorTime) {
		t.Errorf("existing USB shadow mtime altered on cancel: got=%v want=%v (err=%v)", fi.ModTime(), priorTime, err)
	}
}

func TestUSBShadowErrorBranchesAndRefresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := setupTestDB(t)
	snapPath := filepath.Join(dir, "pool", "vault.db")
	usbPath := filepath.Join(dir, "boot", "vault.db.backup")
	if err := os.MkdirAll(filepath.Dir(snapPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(usbPath), 0o755); err != nil {
		t.Fatal(err)
	}

	sm := NewSnapshotManager(d, snapPath, snapPath)
	sm.ConfigureUSBBackup(usbPath, true)
	sm.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})

	// statRegularFileSize on missing path returns error.
	if _, err := statRegularFileSize(filepath.Join(dir, "missing.db")); err == nil {
		t.Error("expected error from statRegularFileSize on missing file")
	}

	// usbPreflightSkipError.Error() returns reason.
	skipErr := &usbPreflightSkipError{reason: "custom reason"}
	if skipErr.Error() != "custom reason" {
		t.Errorf("usbPreflightSkipError.Error() = %q, want custom reason", skipErr.Error())
	}

	// copySnapshotArtifactContext validation and missing source errors.
	if err := sm.copySnapshotArtifactContext(t.Context(), "/bad/../snap.db", usbPath); err == nil {
		t.Error("expected error for traversal snapshot source")
	}
	if err := sm.copySnapshotArtifactContext(t.Context(), snapPath, "/bad/../usb.db"); err == nil {
		t.Error("expected error for traversal USB dest")
	}
	if err := sm.copySnapshotArtifactContext(t.Context(), snapPath, usbPath); err == nil {
		t.Error("expected error when snapshot source does not exist")
	}
	// Missing dest directory after snapshot exists.
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatal(err)
	}
	if err := sm.copySnapshotArtifactContext(t.Context(), snapPath, filepath.Join(dir, "no-such-dir", "vault.db.backup")); err == nil {
		t.Error("expected error when USB backup parent directory does not exist")
	}

	// RefreshUSBBackupContext writes shadow from snapshot and handles canceled ctx.
	res := sm.RefreshUSBBackupContext(t.Context())
	if res.ShadowOutcome != USBShadowWritten || res.ShadowErr != nil {
		t.Fatalf("RefreshUSBBackupContext = %+v, want USBShadowWritten", res)
	}
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	cRes := sm.RefreshUSBBackupContext(cctx)
	if cRes.ShadowOutcome != USBShadowFailed || !errors.Is(cRes.ShadowErr, context.Canceled) {
		t.Fatalf("RefreshUSBBackupContext(canceled) = %+v, want USBShadowFailed", cRes)
	}

	// backupWorkingDBToUSBWithPreflight validation, cancel, and rename failure branches.
	if err := sm.backupWorkingDBToUSBWithPreflight(cctx, usbPath); !errors.Is(err, context.Canceled) {
		t.Errorf("backupWorkingDBToUSBWithPreflight(canceled) = %v, want context.Canceled", err)
	}
	if err := sm.backupWorkingDBToUSBWithPreflight(t.Context(), "/bad/../usb.db"); err == nil {
		t.Error("expected error for traversal dest")
	}
	// Make usbPath a non-empty directory so renameValidated(tmp, validDest) fails.
	_ = os.Remove(usbPath)
	if err := os.MkdirAll(filepath.Join(usbPath, "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sm.backupWorkingDBToUSBWithPreflight(t.Context(), usbPath); err == nil {
		t.Error("expected rename error when destination is a non-empty directory")
	}

	// SetUSBBackupEnabledContext(canceled, true) and SaveSnapshotAndUSBBackupContext(canceled).
	if res := sm.SetUSBBackupEnabledContext(cctx, true); res.ShadowOutcome != USBShadowFailed || !errors.Is(res.ShadowErr, context.Canceled) {
		t.Errorf("SetUSBBackupEnabledContext(canceled, true) = %+v, want USBShadowFailed", res)
	}
	if err := sm.SaveSnapshotAndUSBBackupContext(cctx); !errors.Is(err, context.Canceled) {
		t.Errorf("SaveSnapshotAndUSBBackupContext(canceled) = %v, want context.Canceled", err)
	}

	// copyFileContext error branches: pre-canceled ctx, missing src, directory src (Read error), cancel after last chunk.
	if err := copyFileContext(cctx, filepath.Join(dir, "nope.db"), filepath.Join(dir, "out.db"), nil); !errors.Is(err, context.Canceled) {
		t.Errorf("expected copyFileContext canceled error, got %v", err)
	}
	if err := copyFileContext(t.Context(), filepath.Join(dir, "nope.db"), filepath.Join(dir, "out.db"), nil); err == nil {
		t.Error("expected copyFileContext error on missing src")
	}
	if err := copyFileContext(t.Context(), dir, filepath.Join(dir, "out.db"), nil); err == nil {
		t.Error("expected copyFileContext error when src is a directory")
	}
	smallSrc := filepath.Join(dir, "small.bin")
	if err := os.WriteFile(smallSrc, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	eofCtx, eofCancel := context.WithCancel(t.Context())
	if err := copyFileContext(eofCtx, smallSrc, filepath.Join(dir, "eof.bin"), func() {
		eofCancel()
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("copyFileContext cancel after chunk = %v, want context.Canceled", err)
	}

	// backupWorkingDBToPathContext canceled right after onlineBackup finishes.
	bckCtx, bckCancel := context.WithCancel(t.Context())
	d.afterBackupStep = func(more bool) {
		if !more {
			bckCancel()
		}
	}
	if err := sm.backupWorkingDBToPathContext(bckCtx, filepath.Join(dir, "pool", "canceled-after-step.db")); !errors.Is(err, context.Canceled) {
		t.Errorf("backupWorkingDBToPathContext post-backup cancel = %v, want context.Canceled", err)
	}
	d.afterBackupStep = nil

	// backupWorkingDBToUSBWithPreflight canceled after onlineBackup and during chunk copy.
	usbFile := filepath.Join(dir, "boot", "clean.backup")
	d.afterBackupStep = func(more bool) {
		if !more {
			bckCancel()
		}
	}
	if err := sm.backupWorkingDBToUSBWithPreflight(bckCtx, usbFile); !errors.Is(err, context.Canceled) {
		t.Errorf("backupWorkingDBToUSBWithPreflight post-backup cancel = %v, want context.Canceled", err)
	}
	d.afterBackupStep = nil

	usbChunkCtx, usbChunkCancel := context.WithCancel(t.Context())
	sm.afterUSBChunkCopy = func() { usbChunkCancel() }
	if err := sm.backupWorkingDBToUSBWithPreflight(usbChunkCtx, usbFile); !errors.Is(err, context.Canceled) {
		t.Errorf("backupWorkingDBToUSBWithPreflight chunk cancel = %v, want context.Canceled", err)
	}
	sm.afterUSBChunkCopy = nil

	// copyFileContext openFileValidated error (parent is a file) and backupWorkingDBToUSBWithPreflight
	// stageBase fallback when working DB dir is read-only.
	fileParent := filepath.Join(dir, "copy-file-parent")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyFileContext(t.Context(), smallSrc, filepath.Join(fileParent, "out.bin"), nil); err == nil {
		t.Error("expected copyFileContext error when dst parent is a file")
	}
	if os.Geteuid() != 0 {
		roWorkDir := filepath.Join(dir, "ro-work")
		if err := os.MkdirAll(roWorkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		dRO, err := OpenWithoutDedup(filepath.Join(roWorkDir, "vault.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer dRO.Close()
		smRO := NewSnapshotManager(dRO, snapPath, snapPath)
		smRO.ConfigureUSBBackup(filepath.Join(dir, "boot", "ro-fallback.backup"), true)
		smRO.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
			return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
		})
		if err := os.Chmod(roWorkDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roWorkDir, 0o755) }()
		if err := smRO.backupWorkingDBToUSBWithPreflight(t.Context(), filepath.Join(dir, "boot", "ro-fallback.backup")); err != nil {
			t.Errorf("backupWorkingDBToUSBWithPreflight stageBase fallback = %v, want nil", err)
		}
		_ = os.Chmod(roWorkDir, 0o755)
	}

	// saveUSBBackupWithOutcome mkdirAllValidated failure and fromSnapshot=false non-skip error.
	smFail := NewSnapshotManager(d, snapPath, snapPath)
	smFail.ConfigureUSBBackup(filepath.Join(fileParent, "vault.db.backup"), true)
	if out, _, err := smFail.saveUSBBackupWithOutcome(t.Context(), true, true); out != USBShadowFailed || err == nil {
		t.Errorf("mkdirAllValidated failure = (%v, %v), want USBShadowFailed", out, err)
	}
	// fromSnapshot=false with non-empty dir at usbPath triggers USBShadowFailed.
	if out, _, err := sm.saveUSBBackupWithOutcome(t.Context(), true, false); out != USBShadowFailed || err == nil {
		t.Errorf("fromSnapshot=false dir blocker = (%v, %v), want USBShadowFailed", out, err)
	}

	// copySnapshotArtifactContext when dest is a non-empty directory fails at renameValidated.
	if err := sm.copySnapshotArtifactContext(t.Context(), snapPath, usbPath); err == nil {
		t.Error("expected copySnapshotArtifactContext rename error when dest is a non-empty dir")
	}

	// fromSnapshot=false preflight skip returns USBShadowSkipped.
	smSkip := NewSnapshotManager(d, snapPath, snapPath)
	smSkip.ConfigureUSBBackup(filepath.Join(dir, "boot", "skip-working.backup"), true)
	smSkip.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		return fsstat.FilesystemInfo{FreeBytes: 128, IsFAT: true}, nil
	})
	if out, _, err := smSkip.saveUSBBackupWithOutcome(t.Context(), true, false); out != USBShadowSkipped || err != nil {
		t.Errorf("fromSnapshot=false preflight skip = (%v, %v), want (USBShadowSkipped, nil)", out, err)
	}

	// Canceled context while waiting on writeMu in backupWorkingDBToUSBWithPreflight & copySnapshotArtifactContext.
	smW := NewSnapshotManager(d, snapPath, snapPath)
	smW.ConfigureUSBBackup(filepath.Join(dir, "boot", "wait.backup"), true)
	smW.SetUSBStatFSFunc(func(string) (fsstat.FilesystemInfo, error) {
		return fsstat.FilesystemInfo{FreeBytes: 1 << 30}, nil
	})
	for _, tc := range []struct {
		name string
		fn   func(context.Context) error
	}{
		{"backupWorkingDBToUSBWithPreflight", func(c context.Context) error {
			return smW.backupWorkingDBToUSBWithPreflight(c, filepath.Join(dir, "boot", "w1.backup"))
		}},
		{"copySnapshotArtifactContext", func(c context.Context) error {
			return smW.copySnapshotArtifactContext(c, snapPath, filepath.Join(dir, "boot", "w2.backup"))
		}},
	} {
		wctx, wcancel := context.WithCancel(t.Context())
		smW.writeMu.Lock()
		started := make(chan struct{})
		errCh := make(chan error, 1)
		go func() {
			close(started)
			errCh <- tc.fn(wctx)
		}()
		<-started
		time.Sleep(15 * time.Millisecond)
		wcancel()
		smW.writeMu.Unlock()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Errorf("%s canceled while waiting on writeMu = %v, want context.Canceled", tc.name, err)
		}
	}

	// preflightUSBShadow defaults nil usbStatFS/usbSourceSize and saveUSBBackupWithOutcome rejects invalid usbBackupPath.
	smDef := NewSnapshotManager(d, snapPath, snapPath)
	smDef.SetUSBStatFSFunc(nil)
	smDef.SetUSBSourceSizeFunc(nil)
	smDef.usbStatFS = nil
	smDef.usbSourceSize = nil
	_ = smDef.preflightUSBShadow(snapPath, filepath.Join(dir, "boot", "def.backup"))
	smDef.mu.Lock()
	smDef.usbBackupPath = "/bad/../usb.db"
	smDef.usbBackupEnabled = true
	smDef.mu.Unlock()
	if out, _, err := smDef.saveUSBBackupWithOutcome(t.Context(), true, true); out != USBShadowFailed || err == nil {
		t.Errorf("invalid usbBackupPath = (%v, %v), want USBShadowFailed", out, err)
	}

	// backupWorkingDBToUSBWithPreflight fails at BackupToFile when DB is closed.
	dClosedUSB, err := OpenWithoutDedup(filepath.Join(dir, "closed-usb.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = dClosedUSB.Close()
	smClosedUSB := NewSnapshotManager(dClosedUSB, snapPath, snapPath)
	if err := smClosedUSB.backupWorkingDBToUSBWithPreflight(t.Context(), filepath.Join(dir, "boot", "closed.backup")); err == nil {
		t.Error("expected BackupToFile error on closed DB")
	}
}

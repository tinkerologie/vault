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

package tempdir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateDrillDirUsesOverrideWithPrivateMode(t *testing.T) {
	t.Cleanup(SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	override := t.TempDir()
	dir, cleanup, err := CreateDrillDir(override)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != filepath.Join(override, StageDirName) || !strings.HasPrefix(filepath.Base(dir), drillPrefix) {
		t.Fatalf("drill dir = %s", dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("mode = %o, want 0700", info.Mode().Perm())
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cleanup left %s: %v", dir, err)
	}
}

func TestCreateDrillDirNeverFallsBackToSystemTemp(t *testing.T) {
	t.Cleanup(SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	if _, _, err := CreateDrillDir(""); !errors.Is(err, ErrNoDrillStaging) {
		t.Fatalf("CreateDrillDir with no staging = %v, want ErrNoDrillStaging", err)
	}
	// A restore still falls back to the system temp directory, as before.
	_, cleanup, err := CreateRestoreDir(StorageConfig{}, "")
	if err != nil {
		t.Fatalf("restore staging without a cache pool: %v", err)
	}
	cleanup()
}

func TestReapDrillDirsRemovesOnlyDrillStaging(t *testing.T) {
	cache := t.TempDir()
	override := t.TempDir()
	t.Cleanup(SetCachePathsForTest([]string{cache}))
	var drills []string
	for _, base := range []string{cache, override} {
		d, _, err := CreateDrillDir(base)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "app.db"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		drills = append(drills, d)
	}
	restore, restoreCleanup, err := CreateRestoreDir(StorageConfig{}, cache)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreCleanup()

	if n := ReapDrillDirs(override); n != 2 {
		t.Fatalf("reaped %d, want 2", n)
	}
	for _, d := range drills {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("drill staging %s left behind: %v", d, err)
		}
	}
	if _, err := os.Stat(restore); err != nil {
		t.Fatalf("a restore's staging was removed: %v", err)
	}
	if n := ReapDrillDirs(""); n != 0 {
		t.Fatalf("second reap removed %d", n)
	}
}

func TestReapDrillDirsNeverFollowsALinkedStageDir(t *testing.T) {
	cache := t.TempDir()
	victim := t.TempDir()
	t.Cleanup(SetCachePathsForTest([]string{cache}))
	keep := filepath.Join(victim, drillPrefix+"keep")
	if err := os.Mkdir(keep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(cache, StageDirName)); err != nil {
		t.Fatal(err)
	}
	if n := ReapDrillDirs(""); n != 0 {
		t.Fatalf("reaped %d through a link", n)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("followed the link: %v", err)
	}
}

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
	override := realTempDir(t)
	staging, err := CreateDrillDir(override)
	if err != nil {
		t.Fatal(err)
	}
	dir, cleanup := staging.Path, staging.Cleanup
	if err := staging.Intact(); err != nil {
		t.Fatalf("a fresh drill dir is not intact: %v", err)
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
	if _, err := CreateDrillDir(""); !errors.Is(err, ErrNoDrillStaging) {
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
		staging, err := CreateDrillDir(base)
		if err != nil {
			t.Fatal(err)
		}
		d := staging.Path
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

func TestDrillStagingProblemRefusesFlashAndUserShares(t *testing.T) {
	for path, refused := range map[string]bool{
		"/boot":                 true,
		"/boot/config/stage":    true,
		"/mnt/user":             true,
		"/mnt/user/appdata/stg": true,
		"/mnt/user0/share":      true,
		"/mnt/user/../user/x":   true,
		"/mnt/userdata":         false,
		"/mnt/cache/stage":      false,
		"":                      false,
	} {
		if got := DrillStagingProblem(path) != ""; got != refused {
			t.Errorf("DrillStagingProblem(%q) refused = %v, want %v", path, got, refused)
		}
	}
}

func TestCreateDrillDirSkipsARefusedOverride(t *testing.T) {
	cache := realTempDir(t)
	override := realTempDir(t)
	t.Cleanup(SetCachePathsForTest([]string{cache}))
	t.Cleanup(setDrillRefusedRootsForTest(append(drillRefusedRoots, override)))
	staging, err := CreateDrillDir(override)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Cleanup()
	if !strings.HasPrefix(staging.Path, filepath.Join(cache, StageDirName)) {
		t.Fatalf("drill staged at %s, want the cache pool instead of the refused override", staging.Path)
	}
	if _, err := os.Stat(filepath.Join(override, StageDirName)); !os.IsNotExist(err) {
		t.Fatalf("a refused override was written to: %v", err)
	}

	t.Cleanup(SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	if _, err := CreateDrillDir(override); !errors.Is(err, ErrNoDrillStaging) {
		t.Fatalf("only a refused override = %v, want ErrNoDrillStaging", err)
	}
}

func TestCreateDrillDirRefusesAWritableStageDir(t *testing.T) {
	t.Cleanup(SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	override := t.TempDir()
	stage := filepath.Join(override, StageDirName)
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stage, 0o777); err != nil { // #nosec G302 -- the test plants an unsafe directory
		t.Fatal(err)
	}
	_, err := CreateDrillDir(override)
	if !errors.Is(err, ErrNoDrillStaging) {
		t.Fatalf("a world-writable .vault-stage = %v, want refused", err)
	}
	// The refusal names the directory and why, for the drill's skip reason.
	if !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), "other users can write to it") {
		t.Fatalf("refusal = %q, want the directory and the reason", err)
	}
	entries, _ := os.ReadDir(stage)
	if len(entries) != 0 {
		t.Fatalf("a drill dir was created in an unsafe .vault-stage: %v", entries)
	}
	// Group-writable is refused too.
	if err := os.Chmod(stage, 0o770); err != nil { // #nosec G302 -- the test plants an unsafe directory
		t.Fatal(err)
	}
	if _, err := CreateDrillDir(override); !errors.Is(err, ErrNoDrillStaging) {
		t.Fatalf("a group-writable .vault-stage = %v, want refused", err)
	}
}

func TestDrillDirIntactDetectsASwap(t *testing.T) {
	t.Cleanup(SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	override := t.TempDir()
	staging, err := CreateDrillDir(override)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Cleanup()
	moved := staging.Path + "-moved"
	if err := os.Rename(staging.Path, moved); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, staging.Path); err != nil {
		t.Fatal(err)
	}
	if err := staging.Intact(); err == nil {
		t.Fatal("a drill dir swapped for a link reads as intact")
	}
	// Replacing it with a fresh real directory is caught too.
	if err := os.Remove(staging.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(staging.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := staging.Intact(); err == nil {
		t.Fatal("a drill dir replaced by another directory reads as intact")
	}
	// Cleanup never follows the swap: the planted directory's sibling stays.
	staging.Cleanup()
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("cleanup removed a directory outside the staging: %v", err)
	}
}

// realTempDir is t.TempDir with its links resolved, as drill paths are.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestResolveInfoWarnsAboutARefusedDrillOverride(t *testing.T) {
	if w := ResolveInfo(nil, "/mnt/user/stage").DrillStagingWarning; !strings.Contains(w, "/mnt/user") {
		t.Fatalf("warning = %q", w)
	}
	if w := ResolveInfo(nil, "/mnt/cache/stage").DrillStagingWarning; w != "" {
		t.Fatalf("an accepted override warns: %q", w)
	}
}

func setDrillRefusedRootsForTest(roots []string) func() {
	prev := drillRefusedRoots
	drillRefusedRoots = roots
	return func() { drillRefusedRoots = prev }
}

func TestDrillDirRefusalsAndLifecycle(t *testing.T) {
	t.Cleanup(SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := createDrillDirIn(file); err == nil {
		t.Error("a file used as drill staging")
	}
	if err := checkPrivateDir(file, false); err == nil {
		t.Error("a file passed as a private directory")
	}
	if err := checkPrivateDir(filepath.Join(t.TempDir(), "missing"), false); err == nil {
		t.Error("a missing directory passed as private")
	}
	loose := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(loose, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateDir(loose, false); err != nil {
		t.Errorf("a 0750 directory refused: %v", err)
	}
	if err := checkPrivateDir(loose, true); err == nil {
		t.Error("a 0750 drill directory passed as 0700")
	}

	staging, err := CreateDrillDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := staging.Intact(); err != nil {
		t.Fatalf("a fresh drill dir is not intact: %v", err)
	}
	if err := os.Remove(staging.Path); err != nil {
		t.Fatal(err)
	}
	if err := staging.Intact(); err == nil {
		t.Fatal("a removed drill dir reads as intact")
	}
	staging.Cleanup()
	staging.Cleanup() // idempotent
}

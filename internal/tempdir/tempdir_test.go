package tempdir

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPreviewRestoreStaging(t *testing.T) {
	override, cache, unusable := t.TempDir(), t.TempDir(), t.TempDir()
	stage := filepath.Join(cache, StageDirName)
	if err := os.Mkdir(stage, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stage, filepath.Join(unusable, StageDirName)); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, override, want, source string
		caches                       []string
	}{
		{"override first", override, override, "override", []string{cache}},
		{"bad override falls through", unusable, stage, "cache", []string{cache}},
		{"missing override falls through", filepath.Join(override, "missing"), stage, "cache", []string{cache}},
		{"unsafe cache falls through", "", stage, "cache", []string{unusable, cache}},
		{"system fallback", "", os.TempDir(), "system temp", []string{unusable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(SetCachePathsForTest(tc.caches))
			path, source := PreviewRestoreStaging(tc.override)
			if path != tc.want || source != tc.source {
				t.Errorf("path = %q, source = %q, want %q, %q", path, source, tc.want, tc.source)
			}
		})
	}
	if _, err := os.Lstat(filepath.Join(override, StageDirName)); !os.IsNotExist(err) {
		t.Errorf("preview changed the override: lstat error = %v", err)
	}
	entries, err := os.ReadDir(stage)
	if err != nil || len(entries) > 0 {
		t.Errorf("preview wrote to staging: entries = %v, error = %v", entries, err)
	}
}

func TestCreateBackupDir(t *testing.T) {
	tests := []struct {
		name string
		dest StorageConfig
	}{
		{
			name: "local storage destination",
			dest: StorageConfig{
				Type:   "local",
				Config: `{"path":"` + t.TempDir() + `"}`,
			},
		},
		{
			name: "non-local storage destination uses system temp",
			dest: StorageConfig{
				Type:   "sftp",
				Config: `{"host":"example.com"}`,
			},
		},
		{
			name: "local with invalid config uses system temp",
			dest: StorageConfig{
				Type:   "local",
				Config: `{invalid`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, cleanup, err := CreateBackupDir(tt.dest, "")
			if err != nil {
				t.Fatalf("CreateBackupDir() error = %v", err)
			}
			defer cleanup()

			if dir == "" {
				t.Fatal("CreateBackupDir() returned empty path")
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("staging dir %s does not exist: %v", dir, err)
			}

			// Verify the directory contains the appropriate prefix.
			base := filepath.Base(dir)
			if len(base) < 6 { // "backup" prefix minimum
				t.Errorf("unexpected dir name: %s", base)
			}
		})
	}
}

func TestCreateRestoreDir(t *testing.T) {
	dest := StorageConfig{
		Type:   "local",
		Config: `{"path":"` + t.TempDir() + `"}`,
	}

	dir, cleanup, err := CreateRestoreDir(dest, "")
	if err != nil {
		t.Fatalf("CreateRestoreDir() error = %v", err)
	}
	defer cleanup()

	if dir == "" {
		t.Fatal("CreateRestoreDir() returned empty path")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("staging dir %s does not exist: %v", dir, err)
	}
}

func TestCreateBackupDirLocalStaging(t *testing.T) {
	localPath := t.TempDir()
	dest := StorageConfig{
		Type:   "local",
		Config: `{"path":"` + localPath + `"}`,
	}

	// Override cache paths so the cache cascade doesn't match.
	restorePaths := SetCachePathsForTest([]string{"/nonexistent-cache-path"})
	defer restorePaths()

	dir, cleanup, err := CreateBackupDir(dest, "")
	if err != nil {
		t.Fatalf("CreateBackupDir() error = %v", err)
	}
	defer cleanup()

	// Should have created under <localPath>/.vault-stage/
	stageBase := filepath.Join(localPath, StageDirName)
	rel, err := filepath.Rel(stageBase, dir)
	if err != nil {
		t.Fatalf("unexpected: dir %s not relative to %s: %v", dir, stageBase, err)
	}
	if filepath.IsAbs(rel) || len(rel) >= 2 && rel[:2] == ".." {
		t.Errorf("expected dir under %s, got %s", stageBase, dir)
	}
}

func TestCreateBackupDirWithOverride(t *testing.T) {
	overridePath := t.TempDir()
	dest := StorageConfig{Type: "sftp", Config: `{}`}

	dir, cleanup, err := CreateBackupDir(dest, overridePath)
	if err != nil {
		t.Fatalf("CreateBackupDir() error = %v", err)
	}
	defer cleanup()

	stageBase := filepath.Join(overridePath, StageDirName)
	rel, err := filepath.Rel(stageBase, dir)
	if err != nil {
		t.Fatalf("dir %s not relative to %s: %v", dir, stageBase, err)
	}
	if filepath.IsAbs(rel) || (len(rel) >= 2 && rel[:2] == "..") {
		t.Errorf("expected dir under %s, got %s", stageBase, dir)
	}
}

func TestCleanupFunc(t *testing.T) {
	tmpBase := filepath.Join(t.TempDir(), StageDirName)
	if err := os.MkdirAll(tmpBase, 0750); err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp(tmpBase, "backup-*")
	if err != nil {
		t.Fatal(err)
	}

	// Write a file inside to verify RemoveAll works.
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	fn := cleanupFunc(dir, tmpBase)
	fn()

	// Dir should be gone.
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("expected dir %s to be removed", dir)
	}

	// Parent .vault-stage should be pruned (it's empty).
	if _, err := os.Stat(tmpBase); !os.IsNotExist(err) {
		t.Errorf("expected empty parent %s to be pruned", tmpBase)
	}
}

func TestCleanupFuncPreservesNonEmpty(t *testing.T) {
	tmpBase := filepath.Join(t.TempDir(), StageDirName)
	if err := os.MkdirAll(tmpBase, 0750); err != nil {
		t.Fatal(err)
	}

	dir1, _ := os.MkdirTemp(tmpBase, "backup-*")
	dir2, _ := os.MkdirTemp(tmpBase, "backup-*")

	// Clean up only dir1; dir2 still exists.
	fn := cleanupFunc(dir1, tmpBase)
	fn()

	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Errorf("expected dir1 %s to be removed", dir1)
	}

	// Parent should NOT be pruned because dir2 still exists.
	if _, err := os.Stat(tmpBase); err != nil {
		t.Errorf("parent %s should still exist (dir2 present): %v", tmpBase, err)
	}

	// Cleanup dir2 as well.
	os.RemoveAll(dir2)
}

func TestCleanupStale(t *testing.T) {
	localPath := t.TempDir()
	stageBase := filepath.Join(localPath, StageDirName)
	if err := os.MkdirAll(stageBase, 0750); err != nil {
		t.Fatal(err)
	}

	// Create some "stale" directories.
	stale1, _ := os.MkdirTemp(stageBase, "backup-*")
	stale2, _ := os.MkdirTemp(stageBase, "restore-*")

	// Write files in one to verify RemoveAll works.
	os.WriteFile(filepath.Join(stale1, "file.tar"), []byte("data"), 0644)

	// Override cache paths to avoid scanning real system paths.
	restorePaths := SetCachePathsForTest([]string{"/nonexistent-cache-path"})
	defer restorePaths()

	dests := []StorageConfig{
		{Type: "local", Config: `{"path":"` + localPath + `"}`},
	}

	CleanupStale(dests)

	// Both dirs should be removed.
	if _, err := os.Stat(stale1); !os.IsNotExist(err) {
		t.Errorf("stale dir %s should have been cleaned", stale1)
	}
	if _, err := os.Stat(stale2); !os.IsNotExist(err) {
		t.Errorf("stale dir %s should have been cleaned", stale2)
	}

	// Parent .vault-stage should be pruned.
	if _, err := os.Stat(stageBase); !os.IsNotExist(err) {
		t.Errorf("empty stage base %s should have been pruned", stageBase)
	}
}

func TestCleanupStaleLegacy(t *testing.T) {
	tmpRoot := t.TempDir()

	// Create a legacy .vault-tmp directory under a "cache" path.
	legacyBase := filepath.Join(tmpRoot, ".vault-tmp")
	if err := os.MkdirAll(legacyBase, 0750); err != nil {
		t.Fatal(err)
	}
	stale, _ := os.MkdirTemp(legacyBase, "backup-*")
	os.WriteFile(filepath.Join(stale, "data.gz"), []byte("old"), 0644)

	// Override cache paths so it hits our tmpRoot.
	restorePaths := SetCachePathsForTest([]string{tmpRoot})
	defer restorePaths()

	CleanupStale(nil)

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("legacy stale dir %s should have been cleaned", stale)
	}
}

func TestCleanupStaleNoOp(t *testing.T) {
	// Should not panic on empty input.
	restorePaths := SetCachePathsForTest([]string{"/nonexistent-cache-path"})
	defer restorePaths()

	CleanupStale(nil)
	CleanupStale([]StorageConfig{})
}

func TestResolveInfo(t *testing.T) {
	localPath := t.TempDir()
	dests := []StorageConfig{
		{Type: "local", Config: `{"path":"` + localPath + `"}`},
	}

	info := ResolveInfo(dests, "")
	if info.ResolvedPath == "" {
		t.Fatal("ResolvedPath should not be empty")
	}
	if info.Source == "" {
		t.Fatal("Source should not be empty")
	}
	if info.DiskTotalBytes == 0 {
		t.Fatal("DiskTotalBytes should be non-zero")
	}
	if len(info.Cascade) == 0 {
		t.Fatal("Cascade should not be empty")
	}
}

func TestResolveInfoWithOverride(t *testing.T) {
	overridePath := t.TempDir()
	info := ResolveInfo(nil, overridePath)
	if info.Source != "override" {
		t.Errorf("Source = %q, want %q", info.Source, "override")
	}
	if info.ResolvedPath != overridePath {
		t.Errorf("ResolvedPath = %q, want %q", info.ResolvedPath, overridePath)
	}
}

func TestGetCachePaths(t *testing.T) {
	cleanup := SetCachePathsForTest([]string{"/mnt/cache", "/mnt/nvme"})
	defer cleanup()
	got := GetCachePaths()
	if len(got) != 2 || got[0] != "/mnt/cache" {
		t.Errorf("got %v", got)
	}
}

func TestPrependCachePathsBasic(t *testing.T) {
	cleanup := SetCachePathsForTest([]string{"/mnt/cache"})
	defer cleanup()
	PrependCachePaths([]string{"/mnt/fast", "/mnt/cache"}) // dedupe cache
	got := GetCachePaths()
	if len(got) != 2 || got[0] != "/mnt/fast" || got[1] != "/mnt/cache" {
		t.Errorf("got %v, want [/mnt/fast /mnt/cache]", got)
	}
}

func TestPrependCachePathsEmptyAndRoot(t *testing.T) {
	cleanup := SetCachePathsForTest([]string{"/mnt/cache"})
	defer cleanup()
	PrependCachePaths(nil)
	PrependCachePaths([]string{"/", "/"}) // rejected
	got := GetCachePaths()
	if len(got) != 1 || got[0] != "/mnt/cache" {
		t.Errorf("got %v", got)
	}
}

func TestCleanStageDirReadError(t *testing.T) {
	// Non-existent path — should silently no-op.
	cleanStageDir(filepath.Join(t.TempDir(), "does-not-exist"))
}

func TestPruneEmptyNonEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pruneEmpty(dir)
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("non-empty dir was removed: %v", err)
	}
}

func TestPruneEmptyMissing(t *testing.T) {
	pruneEmpty(filepath.Join(t.TempDir(), "missing"))
}

func TestCreateBackupDirLocalBadConfig(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	// Bad JSON — should fall back to system temp.
	dest := StorageConfig{Type: "local", Config: "{not valid json"}
	dir, cleanupDir, err := CreateBackupDir(dest, "")
	if err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	defer cleanupDir()
	if dir == "" {
		t.Error("got empty dir")
	}
}

func TestCreateBackupDirOverrideMissing(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	// Override is a path that doesn't exist — should fall back.
	dir, cleanupDir, err := CreateBackupDir(StorageConfig{}, "/nonexistent/path/abc123")
	if err != nil {
		t.Fatalf("fallback failed: %v", err)
	}
	defer cleanupDir()
	if dir == "" {
		t.Error("got empty dir")
	}
}

func TestResolveInfoLocalStorage(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	root := t.TempDir()
	dest := StorageConfig{Type: "local", Config: `{"path":"` + root + `"}`}
	info := ResolveInfo([]StorageConfig{dest}, "")
	if info.ResolvedPath == "" {
		t.Error("expected a resolved path")
	}
	// Ensure the local-storage cascade entry exists and is available.
	found := false
	for _, c := range info.Cascade {
		if c.Source == "local-storage" && c.Available {
			found = true
		}
	}
	if !found {
		t.Errorf("local-storage cascade entry missing: %+v", info.Cascade)
	}
}

func TestResolveInfoLocalBadJSON(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	dest := StorageConfig{Type: "local", Config: "garbage"}
	info := ResolveInfo([]StorageConfig{dest}, "")
	for _, c := range info.Cascade {
		if c.Source == "local-storage" {
			t.Errorf("should have skipped bad JSON: %+v", c)
		}
	}
}

func TestResolveInfoOverrideMissing(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	info := ResolveInfo(nil, "/nonexistent/abc999")
	if info.Source == "override" {
		t.Errorf("nonexistent override should not win, got %+v", info)
	}
}

func TestCreateBackupDirUsesCachePath(t *testing.T) {
	root := t.TempDir()
	cleanup := SetCachePathsForTest([]string{root})
	defer cleanup()
	dir, cleanupDir, err := CreateBackupDir(StorageConfig{}, "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer cleanupDir()
	if !strings.HasPrefix(dir, root) {
		t.Errorf("dir %q should be inside cache root %q", dir, root)
	}
	// The .vault-stage directory should now exist.
	stageDir := filepath.Join(root, StageDirName)
	if _, err := os.Stat(stageDir); err != nil {
		t.Errorf("stage dir not created: %v", err)
	}
}

func TestCreateBackupDirSkipsBadCacheEntry(t *testing.T) {
	good := t.TempDir()
	bad := filepath.Join(t.TempDir(), "missing-or-file")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanup := SetCachePathsForTest([]string{bad, good})
	defer cleanup()
	dir, cleanupDir, err := CreateBackupDir(StorageConfig{}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupDir()
	if !strings.HasPrefix(dir, good) {
		t.Errorf("expected dir under %s, got %s", good, dir)
	}
}

func TestCleanupStaleWithRealCachePaths(t *testing.T) {
	root := t.TempDir()
	stageBase := filepath.Join(root, StageDirName)
	stale := filepath.Join(stageBase, "backup-old")
	if err := os.MkdirAll(stale, 0o750); err != nil {
		t.Fatal(err)
	}
	cleanup := SetCachePathsForTest([]string{root})
	defer cleanup()
	CleanupStale(nil)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale dir should be removed, got err=%v", err)
	}
}

func TestCleanupStaleWithLocalDestination(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	root := t.TempDir()
	stale := filepath.Join(root, StageDirName, "restore-old")
	if err := os.MkdirAll(stale, 0o750); err != nil {
		t.Fatal(err)
	}
	dest := StorageConfig{Type: "local", Config: `{"path":"` + root + `"}`}
	CleanupStale([]StorageConfig{dest, {Type: "sftp"}, {Type: "local", Config: "bad"}})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale dir should be removed: %v", err)
	}
}

func TestCleanupFuncPrunesParentWhenEmpty(t *testing.T) {
	root := t.TempDir()
	stageBase := filepath.Join(root, StageDirName)
	if err := os.MkdirAll(stageBase, 0o750); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(stageBase, "backup-*")
	if err != nil {
		t.Fatal(err)
	}
	cleanupFunc(dir, stageBase)()
	if _, err := os.Stat(stageBase); !os.IsNotExist(err) {
		t.Errorf("expected stage base pruned: %v", err)
	}
}

func TestPrependCachePathsTriggersDiscovery(t *testing.T) {
	// Reset state so the discovery branch runs.
	cachePathsMu.Lock()
	origVal := cachePathsVal
	origDone := cachePathsDone
	cachePathsVal = nil
	cachePathsDone = false
	cachePathsTest = nil
	cachePathsMu.Unlock()
	defer func() {
		cachePathsMu.Lock()
		cachePathsVal = origVal
		cachePathsDone = origDone
		cachePathsMu.Unlock()
	}()
	// Prepend to exercise the discovery branch (unraid.DiscoverPools may
	// return nothing on a non-Unraid host; we just check no panic).
	PrependCachePaths([]string{"/mnt/zzz-test-only"})
}

func TestResolveInfoOverrideWins(t *testing.T) {
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	override := t.TempDir()
	info := ResolveInfo(nil, override)
	if info.Source != "override" || info.ResolvedPath != override {
		t.Errorf("expected override to win, got %+v", info)
	}
	if info.DiskTotalBytes == 0 {
		t.Error("expected disk total bytes to be populated")
	}
}

func TestResolveInfoNoCascade(t *testing.T) {
	// Stand in for a host whose discovery found a real pool (an Unraid
	// server's /mnt/cache): an empty override must still hide it.
	cachePathsMu.Lock()
	origVal, origDone := cachePathsVal, cachePathsDone
	cachePathsVal, cachePathsDone = []string{t.TempDir()}, true
	cachePathsMu.Unlock()
	t.Cleanup(func() {
		cachePathsMu.Lock()
		cachePathsVal, cachePathsDone = origVal, origDone
		cachePathsMu.Unlock()
	})
	cleanup := SetCachePathsForTest(nil)
	defer cleanup()
	info := ResolveInfo(nil, "")
	// System temp is always available — should win.
	if info.Source != "system" || len(info.Cascade) != 1 {
		t.Errorf("expected system fallback only, got %+v", info)
	}
}

func TestResolveInfoCacheCascadePopulated(t *testing.T) {
	root := t.TempDir()
	cleanup := SetCachePathsForTest([]string{root, "/nonexistent-cache-xyz"})
	defer cleanup()
	info := ResolveInfo(nil, "")
	cacheCount := 0
	availableCount := 0
	for _, ci := range info.Cascade {
		if ci.Source == "cache" {
			cacheCount++
			if ci.Available {
				availableCount++
			}
		}
	}
	if cacheCount != 2 {
		t.Errorf("expected 2 cache entries, got %d (%+v)", cacheCount, info.Cascade)
	}
	if availableCount != 1 {
		t.Errorf("expected 1 available cache, got %d", availableCount)
	}
}

func TestCreateBackupDirStageBesideWins(t *testing.T) {
	cacheRoot := t.TempDir()
	cleanup := SetCachePathsForTest([]string{cacheRoot})
	defer cleanup()

	localDestDir := t.TempDir()

	// 1. StageBeside = true: local destination-adjacent path wins over cache pool.
	destBeside := StorageConfig{
		Type:        "local",
		Config:      `{"path":"` + localDestDir + `"}`,
		StageBeside: true,
	}
	dir, cleanupDir, err := CreateBackupDir(destBeside, "")
	if err != nil {
		t.Fatalf("CreateBackupDir(StageBeside=true) error = %v", err)
	}
	defer cleanupDir()

	if !strings.HasPrefix(dir, localDestDir) {
		t.Errorf("expected dir under localDestDir %s, got %s", localDestDir, dir)
	}

	// 2. StageBeside = false: cache pool wins over local destination.
	destNormal := StorageConfig{
		Type:        "local",
		Config:      `{"path":"` + localDestDir + `"}`,
		StageBeside: false,
	}
	dirNorm, cleanupNorm, err := CreateBackupDir(destNormal, "")
	if err != nil {
		t.Fatalf("CreateBackupDir(StageBeside=false) error = %v", err)
	}
	defer cleanupNorm()

	if !strings.HasPrefix(dirNorm, cacheRoot) {
		t.Errorf("expected dir under cacheRoot %s, got %s", cacheRoot, dirNorm)
	}
}

func TestResolveInfoStageBesideWins(t *testing.T) {
	cacheRoot := t.TempDir()
	cleanup := SetCachePathsForTest([]string{cacheRoot})
	defer cleanup()

	localDestDir := t.TempDir()
	dests := []StorageConfig{
		{
			Type:        "local",
			Config:      `{"path":"` + localDestDir + `"}`,
			StageBeside: true,
		},
	}

	info := ResolveInfo(dests, "")
	if info.Source != "destination" {
		t.Errorf("Source = %q, want %q", info.Source, "destination")
	}
	expectedPath := filepath.Join(localDestDir, StageDirName)
	if info.ResolvedPath != expectedPath {
		t.Errorf("ResolvedPath = %q, want %q", info.ResolvedPath, expectedPath)
	}
	foundCascade := false
	for _, c := range info.Cascade {
		if c.Source == "destination" && c.Available && c.Path == expectedPath {
			foundCascade = true
		}
	}
	if !foundCascade {
		t.Errorf("expected available cascade entry with Source 'destination' and path %q, got: %+v", expectedPath, info.Cascade)
	}
}

func TestRankCandidatesByFreeSpace(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	ranked := rankCandidatesByFreeSpace([]string{dir1, missing, dir2})
	if len(ranked) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(ranked))
	}
	// Missing directory was filtered out.
	for _, p := range ranked {
		if p == missing {
			t.Errorf("unexpected missing dir in ranked candidates: %s", missing)
		}
	}
}

// A symlink named .vault-stage must not have its target's contents deleted.
func TestCleanStageDirIgnoresSymlink(t *testing.T) {
	base, victim := t.TempDir(), t.TempDir()
	keep := filepath.Join(victim, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(base, StageDirName)
	if err := os.Symlink(victim, stage); err != nil {
		t.Fatal(err)
	}
	cleanStageDir(stage)
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("symlink target's contents were deleted: %v", err)
	}
}

func TestCleanStageDirRemovesRealEntries(t *testing.T) {
	stage := filepath.Join(t.TempDir(), StageDirName)
	if err := os.MkdirAll(filepath.Join(stage, "backup-1", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	cleanStageDir(stage)
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("stage dir not removed: %v", err)
	}
}

// A symlinked or non-directory stage location is skipped for a usable one.
func TestCreateDirSkipsUnsafeStageBase(t *testing.T) {
	victim := t.TempDir()
	override := t.TempDir()
	if err := os.Symlink(victim, filepath.Join(override, StageDirName)); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, StageDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetCachePathsForTest([]string{cache}))
	dir, cleanup, err := CreateBackupDir(StorageConfig{}, override)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if strings.HasPrefix(dir, victim) || strings.HasPrefix(dir, filepath.Join(override, StageDirName)) || strings.HasPrefix(dir, filepath.Join(cache, StageDirName)) {
		t.Fatalf("staged in an unsafe location: %s", dir)
	}
	if entries, _ := os.ReadDir(victim); len(entries) != 0 {
		t.Fatalf("wrote through the symlink: %v", entries)
	}
}

func TestStageDirRefusesNonDirectories(t *testing.T) {
	file := filepath.Join(t.TempDir(), StageDirName)
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanStageDir(file)
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("file removed: %v", err)
	}
	if err := ensureStageDir(file); err == nil {
		t.Fatal("regular file accepted as a stage directory")
	}
	if err := ensureStageDir(filepath.Join(t.TempDir(), "missing", StageDirName)); err == nil {
		t.Fatal("missing parent accepted")
	}
	real := filepath.Join(t.TempDir(), StageDirName)
	for range 2 { // creating and reusing are both fine
		if err := ensureStageDir(real); err != nil {
			t.Fatal(err)
		}
	}
	cleanStageDir(filepath.Join(t.TempDir(), "absent"))
}

// A symlinked stage directory on the cascade path falls through to the next one.
func TestCreateDirCascadeSkipsSymlinkedStage(t *testing.T) {
	victim, bad, good := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(victim, filepath.Join(bad, StageDirName)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetCachePathsForTest([]string{bad, good}))
	dir, cleanup, err := CreateRestoreDir(StorageConfig{}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if !strings.HasPrefix(dir, filepath.Join(good, StageDirName)) {
		t.Fatalf("staged at %s", dir)
	}
}

// A persisted override whose parent is a symlink into a system tree is unusable.
func TestEnsureStageDirRefusesSymlinkedParent(t *testing.T) {
	link := filepath.Join(t.TempDir(), "override")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	if err := ensureStageDir(filepath.Join(link, StageDirName)); err == nil {
		t.Fatal("stage directory through a symlink to /etc accepted")
	}
}

// Once resolved, the stage location is walked without following links, so a parent
// swapped for a symlink after the checks cannot redirect the new run directory.
func TestMkdirPinnedTempRefusesSwappedSymlink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "victim")
	if err := os.Mkdir(victim, 0o750); err != nil {
		t.Fatal(err)
	}
	swapped := filepath.Join(dir, "swapped")
	if err := os.Symlink(victim, swapped); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{swapped, filepath.Join(swapped, "sub")} {
		if _, err := mkdirPinnedTemp(target, "backup-*"); err == nil {
			t.Fatalf("created through symlink at %s", target)
		}
	}
	if entries, _ := os.ReadDir(victim); len(entries) != 0 {
		t.Fatalf("wrote through the symlink: %v", entries)
	}
	name, err := mkdirPinnedTemp(dir, "backup-*")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "backup-") || strings.Contains(name, "*") {
		t.Fatalf("name = %q", name)
	}
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %v", info.Mode())
	}
	if _, err := mkdirPinnedTemp(filepath.Join(dir, "missing"), "backup-*"); err == nil {
		t.Fatal("missing directory accepted")
	}
	if _, err := makeStageTemp(filepath.Join(dir, "missing"), "backup-*"); err == nil {
		t.Fatal("unresolvable stage location accepted")
	}
}

// Cleanup is pinned after resolving, so it still works through a legitimate
// symlinked ancestor but refuses a stage location that resolves into a system tree.
func TestCleanStageDirResolvesAncestors(t *testing.T) {
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, StageDirName, "backup-1"), 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "pool")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	cleanStageDir(filepath.Join(link, StageDirName))
	if _, err := os.Lstat(filepath.Join(real, StageDirName)); !os.IsNotExist(err) {
		t.Fatalf("stage dir behind a legitimate symlink not cleaned: %v", err)
	}
	cleanStageDir("/etc")
	if _, err := os.Stat("/etc/hosts"); err != nil {
		t.Fatal(err)
	}
}

func TestMkdirPinnedTempFailures(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mkdirPinnedTemp(dir, "fixed"); err != nil {
		t.Fatal(err)
	}
	if _, err := mkdirPinnedTemp(dir, "fixed"); err == nil {
		t.Fatal("a pattern without a wildcard reused an existing name")
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := makeStageTemp(file, "backup-*"); err == nil {
		t.Fatal("staged inside a regular file")
	}
}

// Issue #545: an ancestor swapped for a symlink before startup must not point
// stale-stage cleanup at a directory outside the approved roots. Resolving alone
// is not enough, because the resolved target can be any non-system directory
// that happens to hold a ".vault-stage".
func TestCleanStageDirRefusesAncestorSwapOutsideApprovedRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need elevated rights on Windows")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	victim, err := os.MkdirTemp(home, "vault-victim-")
	if err != nil {
		t.Skipf("home not writable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(victim) })
	if resolved, err := filepath.EvalSymlinks(victim); err != nil || strings.HasPrefix(resolved, "/mnt/") || strings.HasPrefix(resolved, "/tmp/") {
		t.Skip("home is inside an approved root here")
	}
	keep := filepath.Join(victim, StageDirName, "keep")
	if err := os.MkdirAll(keep, 0o750); err != nil {
		t.Fatal(err)
	}
	pool := filepath.Join(t.TempDir(), "pool")
	if err := os.Symlink(victim, pool); err != nil {
		t.Fatal(err)
	}
	cleanStageDir(filepath.Join(pool, StageDirName))
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("cleanup followed the swapped ancestor: %v", err)
	}
}

func TestOwnedByDaemon(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !ownedByDaemon(info) {
		t.Fatal("own temp directory not recognised")
	}
}

func TestStageHelpersPermissionFailures(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(dir, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	if _, err := mkdirPinnedTemp(ro, "backup-*"); err == nil {
		t.Fatal("created inside a read-only directory")
	}
	// Traversable but unreadable: the path resolves, the pinned walk cannot open it.
	noread := filepath.Join(dir, "noread")
	stage := filepath.Join(noread, StageDirName)
	if err := os.MkdirAll(filepath.Join(stage, "backup-1"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(noread, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noread, 0o700) })
	cleanStageDir(stage)
	_ = os.Chmod(noread, 0o700)
	if _, err := os.Stat(filepath.Join(stage, "backup-1")); err != nil {
		t.Fatalf("cleaned through a directory the pinned walk could not open: %v", err)
	}

	link := filepath.Join(dir, "etc")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	if _, err := makeStageTemp(link, "backup-*"); err == nil {
		t.Fatal("staged in /etc through a symlink")
	}
}

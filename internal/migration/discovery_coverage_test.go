package migration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoveryPinnedValidationEdgeCases(t *testing.T) {
	tmp := t.TempDir()

	// ValidateConfigPath: missing, directory, symlink
	if _, err := ValidateConfigPath(filepath.Join(tmp, "missing.json")); err == nil {
		t.Fatal("expected error for missing config path")
	}
	if _, err := ValidateConfigPath(tmp); err == nil {
		t.Fatal("expected error for directory as config path")
	}
	realCfg := filepath.Join(tmp, "real.json")
	if err := os.WriteFile(realCfg, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	symCfg := filepath.Join(tmp, "sym.json")
	if err := os.Symlink(realCfg, symCfg); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateConfigPath(symCfg); err == nil {
		t.Fatal("expected error for symlink config path")
	}
	if _, err := ParseConfigFile(symCfg); err == nil {
		t.Fatal("expected ParseConfigFile error for symlink")
	}
	if _, err := ParseConfigFile(tmp); err == nil {
		t.Fatal("expected ParseConfigFile error for directory")
	}
	if _, err := ParseConfigFile(filepath.Join(tmp, "does-not-exist", "config.json")); err == nil {
		t.Fatal("expected ParseConfigFile error for missing parent")
	}

	// ValidateSourceDir: missing, file, symlink
	if _, err := ValidateSourceDir(filepath.Join(tmp, "no-such-dir")); err == nil {
		t.Fatal("expected error for missing source dir")
	}
	if _, err := ValidateSourceDir(realCfg); err == nil {
		t.Fatal("expected error for file as source dir")
	}
	symDir := filepath.Join(tmp, "sym-dir")
	realDir := filepath.Join(tmp, "real-dir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateSourceDir(symDir); err == nil {
		t.Fatal("expected error for symlink source dir")
	}
	gotDir, err := ValidateSourceDir(realDir)
	if err != nil || gotDir != filepath.Clean(realDir) {
		t.Fatalf("expected valid source dir, got %q err=%v", gotDir, err)
	}
}

func TestScanScheduleSourceAndChecksumsEdgeCases(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Empty source root
	sets, warnings, avail, err := scanScheduleSource(ctx, "main", "")
	if err != nil || avail || len(sets) != 0 || len(warnings) == 0 || warnings[0].Code != "empty_source_root" {
		t.Fatalf("unexpected empty source result: sets=%d warnings=%+v avail=%v err=%v", len(sets), warnings, avail, err)
	}

	// Missing source root
	_, warnings, avail, err = scanScheduleSource(ctx, "main", filepath.Join(tmp, "missing-root"))
	if err != nil || avail || len(warnings) == 0 || warnings[0].Code != "source_unavailable" {
		t.Fatalf("unexpected missing source result: warnings=%+v avail=%v err=%v", warnings, avail, err)
	}

	// File instead of directory
	fileAsRoot := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(fileAsRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, warnings, avail, err = scanScheduleSource(ctx, "main", fileAsRoot)
	if err != nil || avail || len(warnings) == 0 || warnings[0].Code != "source_invalid" {
		t.Fatalf("unexpected file source result: warnings=%+v avail=%v err=%v", warnings, avail, err)
	}

	// Empty directory -> no_sets_found
	emptyDir := filepath.Join(tmp, "empty-source")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Put a file and a symlink matching ab_* naming to exercise set_not_directory warnings
	if err := os.WriteFile(filepath.Join(emptyDir, "ab_20260101_000000"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fileAsRoot, filepath.Join(emptyDir, "ab_20260102_000000")); err != nil {
		t.Fatal(err)
	}
	sets, warnings, avail, err = scanScheduleSource(ctx, "main", emptyDir)
	if err != nil || !avail || len(sets) != 0 || len(warnings) < 3 {
		t.Fatalf("expected available empty source with set_not_directory + no_sets_found warnings, got sets=%d warnings=%+v avail=%v err=%v", len(sets), warnings, avail, err)
	}

	// parseChecksumsFile edge cases: missing, symlink, oversized
	_, cw := parseChecksumsFile(filepath.Join(tmp, "missing-checksums.sha256"))
	if len(cw) == 0 || cw[0].Code != "checksums_unreadable" {
		t.Fatalf("expected checksums_unreadable, got %+v", cw)
	}
	symSum := filepath.Join(tmp, "sym-checksums.sha256")
	if err := os.Symlink(fileAsRoot, symSum); err != nil {
		t.Fatal(err)
	}
	_, cw = parseChecksumsFile(symSum)
	if len(cw) == 0 || cw[0].Code != "checksums_invalid_file" {
		t.Fatalf("expected checksums_invalid_file, got %+v", cw)
	}
	bigSum := filepath.Join(tmp, "big-checksums.sha256")
	if err := os.WriteFile(bigSum, []byte(strings.Repeat("a", maxChecksumsFileBytes+16)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, cw = parseChecksumsFile(bigSum)
	if len(cw) == 0 || cw[0].Code != "checksums_too_large" {
		t.Fatalf("expected checksums_too_large, got %+v", cw)
	}
}

func TestOpenPinnedAlternateDestinationNestedCreation(t *testing.T) {
	tmp := t.TempDir()
	nested := filepath.Join(tmp, "level1", "level2", "restore-out")
	root, resolved, err := openPinnedAlternateDestination(nested, filepath.Join(tmp, "set"), filepath.Join(tmp, "source"))
	if err != nil {
		t.Fatalf("expected nested alternate destination creation to succeed, got %v", err)
	}
	defer root.Close()
	if !strings.HasSuffix(resolved, filepath.Join("level1", "level2", "restore-out")) {
		t.Fatalf("unexpected resolved path %q", resolved)
	}
}

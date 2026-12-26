//go:build linux

package engine

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

func TestPluginKeepsLinks(t *testing.T) {
	base := t.TempDir()
	orig := pluginsDir
	pluginsDir = base
	t.Cleanup(func() { pluginsDir = orig })
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	src := t.TempDir()
	linkFixture(t, src, linkSource)

	h := &PluginHandler{}
	id, err := h.BackupChunked(t.Context(), BackupItem{Name: "p", Type: "plugin", Settings: map[string]any{"path": src, "exclude_paths": []any{"dangling"}}}, repo, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := h.RestoreChunked(t.Context(), BackupItem{Name: "p", Type: "plugin", Settings: map[string]any{}}, repo, id, dest, nil); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(linkSource)
	delete(want, "dangling")
	requireLinkTree(t, dest, want)
}

// A configuration that holds only links is a configuration.
func TestPluginRestoresAConfigurationOfLinksOnly(t *testing.T) {
	orig := pluginsDir
	pluginsDir = t.TempDir()
	t.Cleanup(func() { pluginsDir = orig })
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	chunk, err := repo.Put([]byte("<PLUGIN/>"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := repo.PutManifest("p", dedup.Manifest{
		Version:   dedup.ManifestVersion,
		Files:     map[string]dedup.ManifestEntry{},
		Links:     map[string]dedup.ManifestLink{"current": {Target: "elsewhere"}},
		Installer: &dedup.ManifestEntry{Size: 9, Mode: 0o600, Chunks: []dedup.ID{chunk}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := (&PluginHandler{}).RestoreChunked(t.Context(), BackupItem{Name: "p", Type: "plugin", Settings: map[string]any{}}, repo, id, dest, nil); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(dest, "current")); err != nil || target != "elsewhere" {
		t.Fatalf("link = %q, %v", target, err)
	}
}

// A chosen folder that was there keeps its mode; a recorded mode of zero counts.
func TestReviewedRestoreRootMode(t *testing.T) {
	src := t.TempDir()
	if err := os.Chmod(src, 0o710); err != nil {
		t.Fatal(err)
	}
	staging := t.TempDir()
	h := &FolderHandler{}
	if _, err := h.Backup(t.Context(), BackupItem{Name: "f", Type: "folder", Settings: map[string]any{"path": src}}, staging, func(string, int, string) {}); err != nil {
		t.Fatal(err)
	}
	for _, original := range []bool{true, false} {
		dest := t.TempDir()
		if err := os.Chmod(dest, 0o705); err != nil {
			t.Fatal(err)
		}
		resolved, err := ResolveFolderRestoreTarget(dest, true)
		if err != nil {
			t.Fatal(err)
		}
		ctx := WithReviewedFolderTarget(t.Context(), ReviewedFolderTarget{Configured: dest, Resolved: resolved, Original: original})
		if err := h.Restore(ctx, BackupItem{Name: "f", Type: "folder", Settings: map[string]any{"path": dest}}, staging, func(string, int, string) {}); err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o705)
		if original {
			want = 0o710
		}
		if got := modeOf(t, dest); got.Perm() != want {
			t.Errorf("original %v: mode %o, want %o", original, got.Perm(), want)
		}
	}

	dir := t.TempDir()
	restoredRoot{path: dir, owns: true}.apply(&dedup.ManifestEntry{Mode: 0, IsDir: true})
	if got := modeOf(t, dir); got.Perm() != 0 {
		t.Errorf("mode %o, want the recorded 0", got.Perm())
	}
	if planRestoredRoot(t.Context(), BackupItem{}, "../x", true).owns {
		t.Error("an unsafe path was accepted")
	}
}

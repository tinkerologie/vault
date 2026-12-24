//go:build linux

package engine

import (
	"maps"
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

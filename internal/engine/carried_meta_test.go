package engine

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// A chmod or chown does not touch the modification time, so the file is still
// carried forward from the parent. Its mode and owner are those of this run.
func TestCarriedForwardFileTakesModeAndOwnerOfThisRun(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	src := t.TempDir()
	linkFixture(t, src, map[string]string{"f": "file f"})
	chmodTest(t, filepath.Join(src, "f"), 0o644)
	parent := getManifest(t, repo, backupTestVolume(t, repo, src))
	// The test cannot chown, so the parent recorded another owner instead.
	stale := func(m *dedup.Manifest) {
		e := m.Files["f"]
		uid, gid := 4242, 4243
		e.UID, e.GID, e.ModTime = &uid, &gid, "2001-01-01T00:00:00Z"
		m.Files["f"] = e
	}
	stale(parent)
	chmodTest(t, filepath.Join(src, "f"), 0o600)
	info, err := os.Stat(filepath.Join(src, "f"))
	if err != nil {
		t.Fatal(err)
	}
	wantUID, wantGID := fileOwner(info)
	check := func(t *testing.T, m dedup.Manifest) {
		t.Helper()
		e := m.Files["f"]
		uid, gid := e.Owner()
		if e.Mode != 0o600 || uid != wantUID || gid != wantGID {
			t.Errorf("mode %o owner %d:%d, want 600 %d:%d", e.Mode, uid, gid, wantUID, wantGID)
		}
		if e.ModTime != "2001-01-01T00:00:00Z" || len(e.Chunks) != 1 || e.Chunks[0] != parent.Files["f"].Chunks[0] {
			t.Errorf("entry %+v was not carried forward", e)
		}
	}
	since := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)

	t.Run("direct", func(t *testing.T) {
		item := BackupItem{Name: "links", Type: "folder", Settings: map[string]any{"path": src, "changed_since": since}}
		m, _, _, err := (&FolderHandler{}).buildChunkedManifest(t.Context(), item, repo, parent, nil)
		if err != nil {
			t.Fatal(err)
		}
		check(t, m)
	})

	t.Run("staged", func(t *testing.T) {
		stage := t.TempDir()
		archive := filepath.Join(stage, "data.tar")
		if err := tarDirectory(t.Context(), t.TempDir(), archive, nil, CompressionNone); err != nil {
			t.Fatal(err)
		}
		if err := WriteEffectiveListing(src, archive, nil); err != nil {
			t.Fatal(err)
		}
		id, err := ChunkStagedItem(t.Context(), BackupItem{Name: "f", Type: "folder"}, stage, repo, parent, StagedChunkOptions{Incremental: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		check(t, *getManifest(t, repo, id))
	})

	// The classic capture leaves the whole volume out as unchanged.
	t.Run("staged unchanged volume", func(t *testing.T) {
		v := newStagedVolume(t, map[string]string{"f": "file f", "d": "dir"})
		full := v.backup(t, nil)
		chmodTest(t, filepath.Join(v.src, "f"), 0o600)
		chmodTest(t, filepath.Join(v.src, "d"), 0o775|fs.ModeSetgid)
		chmodTest(t, v.src, 0o750)
		got := v.backup(t, full)
		vol := got.Files[containerVolPrefix+"/data"]
		sub := getManifest(t, v.repo, vol.Chunks[0])
		if vol.Mode != 0o750 || sub.Files["f"].Mode != 0o600 || sub.Files["d"].Mode != 0o2775 {
			t.Errorf("modes: volume %o, f %o, d %o", vol.Mode, sub.Files["f"].Mode, sub.Files["d"].Mode)
		}
	})
}

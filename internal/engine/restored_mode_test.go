package engine

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

func chmodTest(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func requireMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode() &^ fs.ModeDir; got != want {
		t.Errorf("%s: mode = %v, want %v", filepath.Base(path), got, want)
	}
}

func specialModeSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	linkFixture(t, src, map[string]string{"shared/f": "file f", "drop": "dir", "tool": "file x"})
	chmodTest(t, filepath.Join(src, "shared"), 0o775|fs.ModeSetgid)
	chmodTest(t, filepath.Join(src, "drop"), 0o777|fs.ModeSticky)
	chmodTest(t, filepath.Join(src, "tool"), 0o755|fs.ModeSetuid|fs.ModeSetgid)
	return src
}

// Directories get setgid and sticky back. Files never get setuid or setgid
// back: a backup can be imported from storage that others can write, and the
// daemon that restores it is root.
func requireSpecialModes(t *testing.T, dest string) {
	t.Helper()
	requireMode(t, filepath.Join(dest, "shared"), 0o775|fs.ModeSetgid)
	requireMode(t, filepath.Join(dest, "drop"), 0o777|fs.ModeSticky)
	requireMode(t, filepath.Join(dest, "tool"), 0o755)
}

func TestRestoreKeepsSpecialBitsOfDirectoriesOnly(t *testing.T) {
	t.Run("classic", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "data.tar")
		if err := tarDirectory(t.Context(), specialModeSource(t), archive, nil, CompressionNone); err != nil {
			t.Fatal(err)
		}
		dest := t.TempDir()
		if err := untarDirectoryFiltered(t.Context(), archive, dest, nil); err != nil {
			t.Fatal(err)
		}
		requireSpecialModes(t, dest)
	})
	t.Run("dedup", func(t *testing.T) {
		repo, _, cleanup := dedup.NewTestRepoForEngine(t)
		defer cleanup()
		id := backupTestVolume(t, repo, specialModeSource(t))
		dest := t.TempDir()
		if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
			t.Fatal(err)
		}
		requireSpecialModes(t, dest)
	})
	// A manifest can claim any mode for a file.
	t.Run("crafted manifest", func(t *testing.T) {
		repo, _, cleanup := dedup.NewTestRepoForEngine(t)
		defer cleanup()
		m, _ := linkManifest(t, repo, map[string]string{"tool": "file x"})
		e := m.Files["tool"]
		e.Mode = uint32(0o6755 | fs.ModeSetuid | fs.ModeSetgid)
		m.Files["tool"] = e
		id, err := repo.PutManifest("links", m)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.Flush(); err != nil {
			t.Fatal(err)
		}
		dest := t.TempDir()
		if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
			t.Fatal(err)
		}
		requireMode(t, filepath.Join(dest, "tool"), 0o755)
	})
	t.Run("volume root", func(t *testing.T) {
		src := t.TempDir()
		chmodTest(t, src, 0o770|fs.ModeSetgid)
		entry := volumePointerEntry(src, dedup.ID{})
		// Older builds take the plain permissions from the low nine bits.
		if entry.Mode != 0o2770 {
			t.Fatalf("recorded mode = %o, want 2770", entry.Mode)
		}
		dest := t.TempDir()
		uid, gid := entry.Owner()
		applyVolumeRootMeta(dest, entry.Mode, uid, gid)
		requireMode(t, dest, 0o770|fs.ModeSetgid)
	})
}

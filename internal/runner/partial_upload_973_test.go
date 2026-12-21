package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/storage"
)

// writeDestFile creates rel under root with a small body.
func writeDestFile(t *testing.T, root, rel string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Once a cancel's cleanup removes the interrupted item's partial files, the
// item folder they leave empty goes too, so a kept Restore Point folder
// holds no empty folder for an item its manifest leaves out (#973).
func TestPartialUploadCleanupRemovesTheEmptyItemFolder(t *testing.T) {
	f := newRunFolderFixture(t, "two-items")
	writeDestFile(t, f.root, "two-items/run/small/data.tar")
	writeDestFile(t, f.root, "two-items/run/big/data.tar")
	open := func() (storage.Adapter, error) { return storage.NewLocalAdapter(f.root), nil }

	f.r.cleanupPartialUploads(open, f.runID, "big", "two-items/run/big", map[string]string{"data.tar": ""})

	if _, err := os.Stat(filepath.Join(f.root, "two-items", "run", "big")); !os.IsNotExist(err) {
		t.Errorf("item folder big: stat err = %v; want it removed", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "two-items", "run", "small", "data.tar")); err != nil {
		t.Errorf("delivered item: %v; want it kept", err)
	}
	logs := f.runLogText(t)
	if want := "Removed 1 partial file(s) of big left by the interrupted upload, and its empty folder"; !strings.Contains(logs, want) {
		t.Fatalf("run log = %q; want %q", logs, want)
	}
	if n := strings.Count(logs, "big"); n != 1 {
		t.Fatalf("run log = %q; want one line about big, got %d mentions", logs, n)
	}
}

// An item folder that still holds a file the upload did not write is kept,
// file and all: only an empty folder is removed.
func TestPartialUploadCleanupKeepsANonEmptyItemFolder(t *testing.T) {
	f := newRunFolderFixture(t, "kept-item")
	writeDestFile(t, f.root, "kept-item/run/big/data.tar")
	writeDestFile(t, f.root, "kept-item/run/big/other.bin")
	open := func() (storage.Adapter, error) { return storage.NewLocalAdapter(f.root), nil }

	f.r.cleanupPartialUploads(open, f.runID, "big", "kept-item/run/big", map[string]string{"data.tar": ""})

	if _, err := os.Stat(filepath.Join(f.root, "kept-item", "run", "big", "other.bin")); err != nil {
		t.Errorf("other.bin: %v; want the non-empty item folder kept", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "kept-item", "run", "big", "data.tar")); !os.IsNotExist(err) {
		t.Errorf("data.tar: stat err = %v; want the partial file removed", err)
	}
	logs := f.runLogText(t)
	if want := "info: Removed 1 partial file(s) of big left by the interrupted upload"; !strings.Contains(logs, want) {
		t.Fatalf("run log = %q; want %q", logs, want)
	}
	if strings.Contains(logs, "empty folder") {
		t.Fatalf("run log = %q; want no folder removal claimed", logs)
	}
}

// An interrupted upload that made the item folder but no file there still
// leaves no empty folder behind, and says so in one line.
func TestPartialUploadCleanupRemovesAnItemFolderWithNoPartialFile(t *testing.T) {
	f := newRunFolderFixture(t, "no-file")
	if err := os.MkdirAll(filepath.Join(f.root, "no-file", "run", "big"), 0o750); err != nil {
		t.Fatal(err)
	}
	open := func() (storage.Adapter, error) { return storage.NewLocalAdapter(f.root), nil }

	f.r.cleanupPartialUploads(open, f.runID, "big", "no-file/run/big", map[string]string{"data.tar": ""})

	if _, err := os.Stat(filepath.Join(f.root, "no-file", "run", "big")); !os.IsNotExist(err) {
		t.Errorf("item folder big: stat err = %v; want it removed", err)
	}
	if logs := f.runLogText(t); logs != "info: Removed the empty folder of big left by the interrupted upload\n" {
		t.Fatalf("run log = %q; want one line for the removed empty folder", logs)
	}
}

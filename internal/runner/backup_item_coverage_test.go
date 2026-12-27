package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// TestStageItem_UnknownType drives the early error branch when
// stageItemLocally is asked to handle a type it doesn't know.
func TestStageItem_UnknownType(t *testing.T) {
	t.Parallel()
	r, _ := newTestRunner(t)

	cfg, _ := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "store")})
	dest := db.StorageDestination{Type: "local", Config: string(cfg)}

	_, _, cleanup, err := r.stageItemLocally(context.Background(), 0, engine.BackupItem{Name: "x", Type: "garbage-type"}, dest)
	cleanup()
	if err == nil {
		t.Fatal("expected unknown-type error")
	}
}

// TestStageItem_VMHandlerError exercises the stageItemLocally error
// branch on non-Linux hosts where the VM handler always errors.
func TestStageItem_VMHandlerError(t *testing.T) {
	t.Parallel()
	r, _ := newTestRunner(t)

	cfg, _ := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "store")})
	dest := db.StorageDestination{Type: "local", Config: string(cfg)}

	_, _, cleanup, err := r.stageItemLocally(context.Background(), 0, engine.BackupItem{Name: "x", Type: "vm"}, dest)
	cleanup()
	if err == nil {
		t.Fatal("expected VMHandler init error on non-Linux")
	}
}

// TestStageItem_FolderHappyPath drives the full happy path:
// stageItemLocally creates a tmpDir, NewFolderHandler succeeds, the
// engine writes a tar archive, uploadStagedFiles streams it to storage.
// Requires a real source directory and a destination directory.
func TestStageItem_FolderHappyPath(t *testing.T) {
	t.Parallel()
	r, _ := newTestRunner(t)

	// Source dir with a file to back up.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("setup source: %v", err)
	}

	// Local storage destination.
	storageDir := filepath.Join(t.TempDir(), "store")
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	dest := db.StorageDestination{Type: "local", Config: string(cfg)}

	item := engine.BackupItem{
		Name: "src-folder",
		Type: "folder",
		Settings: map[string]any{
			"path": srcDir,
		},
	}

	tmpDir, _, cleanup, err := r.stageItemLocally(context.Background(), 0, item, dest)
	if err != nil {
		t.Fatalf("stageItemLocally: %v", err)
	}
	defer cleanup()
	checksums, err := r.uploadStagedFilesN(context.Background(), 0, tmpDir, dest, "rp-test", false, "", "none", item.Type, item.Name, 1)
	if err != nil {
		t.Fatalf("uploadStagedFilesN: %v", err)
	}
	// At least one upload should have been recorded.
	if len(checksums) == 0 {
		t.Errorf("expected at least one checksum, got 0")
	}
}

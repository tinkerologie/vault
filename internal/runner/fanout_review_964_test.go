package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// A Job with a Secondary Destination whose only healthy Destination is a
// Deduplicated one stages its captures: it does not stream. The staged
// capture has no parent listing, so it must be a full capture, or a new file
// with an old modification time is left out of the backup (#951, PR #964).
func TestLoneHealthyDedupStagedCaptureKeepsNewFileWithOldMtime(t *testing.T) {
	r, d := newDedupTestRunner(t)
	ctx := context.Background()

	primary := createLocalDestWithMode(t, d, "dedup-primary", filepath.Join(t.TempDir(), "prim"), true)
	srcDir := makeTestFolderSource(t, map[string]string{"old.txt": "first"})

	jobID, err := d.CreateJob(db.Job{
		Name:            "lone-dedup-staged",
		Enabled:         true,
		BackupTypeChain: "incremental",
		Compression:     "none",
		StorageDestID:   primary.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "src", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)
	first, err := d.GetLastRestorePoint(jobID)
	if err != nil {
		t.Fatalf("first run made no Restore Point: %v", err)
	}

	// The Secondary is unreachable on the second run, so the Primary is the
	// only healthy Destination but the run does not stream.
	broken, _ := charDest(t, d, "broken-secondary", false, true)
	if err := d.SetJobDestinations(ctx, jobID, []db.JobDestination{{StorageDestID: broken.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(srcDir, "copied-in.txt")
	if err := os.WriteFile(newFile, []byte("copied with an old mtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := first.CreatedAt.Add(-24 * time.Hour)
	if err := os.Chtimes(newFile, old, old); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)
	second, err := d.GetLastRestorePointForDest(jobID, primary.ID)
	if err != nil || second.ID == first.ID {
		t.Fatalf("second run made no Restore Point on the Primary: %v", err)
	}

	out := t.TempDir()
	if err := r.RestoreItem(second, "src", "folder", out, ""); err != nil {
		t.Fatalf("RestoreItem: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(out, "copied-in.txt"))
	if err != nil {
		t.Fatalf("new file with an old mtime is missing from the backup: %v", err)
	}
	if string(got) != "copied with an old mtime" {
		t.Errorf("restored content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, "old.txt")); err != nil {
		t.Errorf("old.txt missing from the restore: %v", err)
	}
}

// newDedupTestRunner returns a Runner whose database has a dedup index and
// whose server key can seal Deduplicated Destination keys.
func newDedupTestRunner(t *testing.T) (*Runner, *db.DB) {
	t.Helper()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{DedupPath: filepath.Join(dir, "pool", "dedup.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return New(d, nil, bytes.Repeat([]byte{0xcd}, 32)), d
}

package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/storage"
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

// A run cancelled after item one reached the Destination writes a
// manifest.json that lists item one only. Standalone recovery (`vault
// recover`, internal/recovery) lists a Restore Point's items from that
// manifest through ScanManifests, so it must not offer item two, which this
// Restore Point holds no data for (#951, PR #964).
func TestCancelledRunRecoveryManifestListsOnlyDeliveredItems(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	dir := filepath.Join(t.TempDir(), "p")
	dest := createLocalDestWithMode(t, d, "cancel-manifest", dir, false)
	jobID, err := d.CreateJob(db.Job{Name: "cancel-manifest", Enabled: true, BackupTypeChain: "full", StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	var (
		allItems []db.JobItem
		captured []capturedItemEntry
	)
	for _, name := range []string{"one", "two"} {
		stage := t.TempDir()
		if err := os.WriteFile(filepath.Join(stage, "data.tar"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		item := db.JobItem{JobID: jobID, ItemName: name, ItemType: "folder", Settings: `{"path":"/mnt/user/` + name + `"}`}
		allItems = append(allItems, item)
		captured = append(captured, capturedItemEntry{
			engineItem: engine.BackupItem{Name: name, Type: "folder"}, dbItem: item,
			tmpDir: stage, fullCapture: true, result: &engine.BackupResult{Files: []engine.BackupFile{{Name: "data.tar", Size: int64(len(name))}}},
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := &fanoutTarget{dest: dest, role: db.JobRunDestRolePrimary, basePath: "cancel-manifest/run", bt: backupTypeResult{BackupType: "full"},
		itemFinished: func(fanoutItemKey, int64, string) { cancel() }}
	r.deliverCapturedItemsToDest(ctx, db.Job{ID: jobID, Name: "cancel-manifest"}, allItems, runID, "2026-12-21_000000", "", nil, captured, 0, 0, 0, target, 1)
	r.WaitForBackgroundWork()

	if target.status != "cancelled" || target.restorePointID == 0 {
		t.Fatalf("target status=%q restorePointID=%d; want cancelled with a Restore Point", target.status, target.restorePointID)
	}
	adapter, err := storage.NewAdapter("local", dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := ScanManifests(adapter, d, dest.ID, nil, "")
	manifests := scan.Manifests
	if err != nil || len(manifests) != 1 {
		t.Fatalf("ScanManifests = %d manifests, %v; want 1", len(manifests), err)
	}
	var names []string
	items, _ := manifests[0]["items"].([]any)
	for _, raw := range items {
		if it, ok := raw.(map[string]any); ok {
			name, _ := it["name"].(string)
			names = append(names, name)
		}
	}
	if len(names) != 1 || names[0] != "one" {
		t.Fatalf("recovery manifest items = %v; want only the delivered item [one]", names)
	}
}

// cancelledAfterFirstCheck is a cancelled context whose first Err call
// still reports nil, so a delivery loop passes its cancel check and the
// cancel then interrupts the item's upload.
type cancelledAfterFirstCheck struct {
	context.Context
	checks atomic.Int32
}

func (c *cancelledAfterFirstCheck) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return c.Context.Err()
}

// An upload interrupted by a cancel is not a failed item: the Destination
// does not tell live progress it failed, so no failed item_backup_done is
// sent for an item the saved run does not count (#951, PR #964).
func TestCancelInterruptingUploadSendsNoItemFailure(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	dest := createLocalDestWithMode(t, d, "cancel-upload", filepath.Join(t.TempDir(), "p"), false)
	jobID, err := d.CreateJob(db.Job{Name: "cancel-upload", Enabled: true, BackupTypeChain: "full", StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "data.tar"), []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	item := db.JobItem{JobID: jobID, ItemName: "one", ItemType: "folder"}
	captured := []capturedItemEntry{{
		engineItem: engine.BackupItem{Name: "one", Type: "folder"}, dbItem: item,
		tmpDir: stage, fullCapture: true, result: &engine.BackupResult{Files: []engine.BackupFile{{Name: "data.tar", Size: 3}}},
	}}
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	ctx := &cancelledAfterFirstCheck{Context: parent}

	var failures []string
	target := &fanoutTarget{dest: dest, role: db.JobRunDestRolePrimary, basePath: "cancel-upload/run", bt: backupTypeResult{BackupType: "full"},
		itemFinished: func(_ fanoutItemKey, _ int64, errMsg string) {
			if errMsg != "" {
				failures = append(failures, errMsg)
			}
		}}
	r.deliverCapturedItemsToDest(ctx, db.Job{ID: jobID, Name: "cancel-upload"}, []db.JobItem{item}, runID, "2026-12-21_000000", "", nil, captured, 0, 0, 0, target, 1)

	if ctx.checks.Load() < 2 {
		t.Fatal("the cancel did not reach the upload")
	}
	if len(failures) != 0 {
		t.Errorf("itemFinished reported failures %q; a cancelled upload is not a failed item", failures)
	}
	if target.itemsFailed != 0 || target.status != "cancelled" {
		t.Errorf("target itemsFailed=%d status=%q; want 0 failed, cancelled", target.itemsFailed, target.status)
	}
}

// Starting the next item keeps live progress on delivered counts: an item
// that was captured but failed delivery stays failed, not done (#951, PR
// #964).
func TestCaptureItemKeepsDeliveredCountsInLiveProgress(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	stageDest := createLocalDestWithMode(t, d, "stage", filepath.Join(t.TempDir(), "p"), false)
	r.currentRun = &RunStatus{Active: true, JobID: 1, RunID: 1}

	captured := db.JobItem{ItemName: "a", ItemType: "folder"}
	src := makeTestFolderSource(t, map[string]string{"b.txt": "b"})
	next := db.JobItem{ItemName: "b", ItemType: "folder", ItemID: src, Settings: `{"path":"` + src + `"}`}
	p := &fanoutRun{
		r: r, job: db.Job{ID: 1, Compression: "none"}, runID: 1, items: []db.JobItem{captured, next}, itemsToBackUp: 2,
		stageDest: stageDest, flashRuns: map[string]flash.Options{},
		captured:  []capturedItemEntry{{dbItem: captured}},
		liveItems: r.newFanoutItemProgress(1, 1, 2, false, 1, 0),
	}
	defer p.cleanupAll()
	// Item a reached no Destination: live progress has it failed.
	p.liveItems.finish(fanoutItemKey{itemType: "folder", itemName: "a"}, 0, "stage", "upload failed")

	if _, ok := p.captureItem(context.Background(), next); !ok {
		t.Fatal("item b was not staged")
	}
	st := r.Status()
	if st.ItemsDone != 0 || st.ItemsFailed != 1 {
		t.Errorf("live progress while b runs = %d done, %d failed; want 0 done, 1 failed", st.ItemsDone, st.ItemsFailed)
	}
}

func TestFanoutItemProgressCountsIsNilSafe(t *testing.T) {
	var p *fanoutItemProgress
	if done, failed := p.counts(); done != 0 || failed != 0 {
		t.Errorf("nil progress counts = %d, %d; want 0, 0", done, failed)
	}
}

// A Job created by an import takes its items from every imported manifest,
// not only the oldest: a cancelled run's manifest lists only the items it
// delivered, so a later Restore Point can hold an item the oldest one does
// not (#951, PR #964).
func TestImportBackupsCreatedJobTakesItemsFromEveryManifest(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, d, storageDir)
	item := func(name string) map[string]any {
		return map[string]any{"name": name, "type": "folder", "settings": map[string]any{"path": "/mnt/user/" + name}}
	}
	backups := []map[string]any{
		{"job_name": "cancelled-first", "storage_path": "cancelled-first/2026-12-01_020000", "backup_type": "full",
			"created_at": "2026-12-01T02:00:00Z", "items": []any{item("a")}},
		{"job_name": "cancelled-first", "storage_path": "cancelled-first/2026-12-02_020000", "backup_type": "full",
			"created_at": "2026-12-02T02:00:00Z", "items": []any{item("a"), item("b")}},
	}
	seedImportManifests(t, storageDir, backups)
	if n, err := importCount(r, dest.ID, backups); err != nil || n != 2 {
		t.Fatalf("ImportBackups = %d, %v; want 2", n, err)
	}
	job, err := d.GetJobByName("cancelled-first")
	if err != nil {
		t.Fatal(err)
	}
	items, err := d.GetJobItems(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		names = append(names, it.ItemName)
	}
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("imported Job items = %v; want [a b]", names)
	}
}

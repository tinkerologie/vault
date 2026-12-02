package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/ws"
)

// Issue #382: verify_backup was honoured for classic tar uploads and silently
// ignored on dedup destinations, so a job with verification switched on got no
// verification at all and said nothing about it.

// runDedupVerifyJob runs a one-folder dedup backup with verify_backup set and
// returns the DB, runner, restore point and storage dir.
func runDedupVerifyJob(t *testing.T, verify bool) (*db.DB, *Runner, db.RestorePoint, string) {
	t.Helper()

	storageDir := t.TempDir()
	sourceDir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		body := bytes.Repeat([]byte("verify-backup content for "+name+" "), 64)
		if err := os.WriteFile(filepath.Join(sourceDir, name), body, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	hub := ws.NewHub()
	go hub.Run()
	r := New(d, hub, bytes.Repeat([]byte{0xee}, 32))

	destCfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-verify-backup", Type: "local", Config: string(destCfg), DedupEnabled: true,
	})
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name: "dedup-verify-backup-job", StorageDestID: destID,
		BackupTypeChain: "full", Enabled: true, VerifyBackup: verify,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"path": sourceDir})
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(itemSettings),
	}); err != nil {
		t.Fatalf("add job item: %v", err)
	}

	r.RunJob(jobID)

	rps, err := d.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("list restore points: %v", err)
	}
	if len(rps) != 1 {
		t.Fatalf("expected 1 restore point, got %d", len(rps))
	}
	return d, r, rps[0], storageDir
}

func TestDedupBackupRecordsVerifiedMetadata(t *testing.T) {
	t.Run("verify_backup on marks the restore point verified", func(t *testing.T) {
		_, _, rp, _ := runDedupVerifyJob(t, true)
		var meta map[string]any
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
			t.Fatalf("restore point metadata: %v (raw %q)", err, rp.Metadata)
		}
		if v, _ := meta["verified"].(bool); !v {
			// Dedup has no per-file checksums, so gating "verified" on a
			// checksums map left every dedup run looking unverified.
			t.Errorf("metadata[verified] = %v, want true (metadata: %v)", meta["verified"], meta)
		}
	})

	t.Run("verify_backup off leaves it unset", func(t *testing.T) {
		_, _, rp, _ := runDedupVerifyJob(t, false)
		var meta map[string]any
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
			t.Fatalf("restore point metadata: %v", err)
		}
		if _, ok := meta["verified"]; ok {
			t.Errorf("metadata[verified] should be absent when verification is off, got %v", meta["verified"])
		}
	})
}

// openFixtureRepo reopens the dedup repo behind a restore point.
func openFixtureRepo(t *testing.T, d *db.DB, rp db.RestorePoint) (*dedup.Repo, storage.Adapter, dedup.ID) {
	t.Helper()
	job, err := d.GetJob(rp.JobID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	dest, err := d.GetStorageDestination(job.StorageDestID)
	if err != nil {
		t.Fatalf("get dest: %v", err)
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatalf("adapter: %v", err)
	}
	t.Cleanup(func() { storage.CloseAdapter(adapter) })
	repo, err := dedup.OpenRepo(d, adapter, dest.ID, bytes.Repeat([]byte{0xee}, 32))
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	var mID dedup.ID
	copy(mID[:], rp.ManifestID)
	return repo, adapter, mID
}

func TestVerifyChunkedItemDetectsCorruption(t *testing.T) {
	storageDir := t.TempDir()
	sourceDir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		body := bytes.Repeat([]byte("verify-backup content for "+name+" "), 64)
		if err := os.WriteFile(filepath.Join(sourceDir, name), body, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	hub := ws.NewHub()
	go hub.Run()
	r := New(d, hub, bytes.Repeat([]byte{0xee}, 32))

	destCfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-corrupt", Type: "local", Config: string(destCfg), DedupEnabled: true,
	})
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	adapter := storage.NewLocalAdapter(storageDir)
	repo, err := dedup.InitRepo(d, adapter, destID, bytes.Repeat([]byte{0xee}, 32))
	if err != nil {
		t.Fatalf("init repo: %v", err)
	}
	handler, err := engine.NewFolderHandler()
	if err != nil {
		t.Fatalf("folder handler: %v", err)
	}
	item := engine.BackupItem{
		Name:     "src",
		Type:     "folder",
		Settings: map[string]any{"path": sourceDir},
	}
	manifestID, err := handler.BackupChunked(context.Background(), item, repo, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// The bytes that were just written in this session must pass.
	if err := r.verifyChunkedItem(context.Background(), 0, item, repo, manifestID, nil); err != nil {
		t.Fatalf("a freshly written manifest should verify clean: %v", err)
	}

	// Corrupt a newly written file chunk inside its pack and assert verifyChunkedItem fails.
	m, err := repo.GetManifest(manifestID)
	if err != nil {
		t.Fatalf("get manifest: %v", err)
	}
	var chunkID dedup.ID
	found := false
	for _, entry := range m.Files {
		if len(entry.Chunks) > 0 {
			chunkID, found = entry.Chunks[0], true
			break
		}
	}
	if !found {
		t.Fatal("manifest has no file chunks to corrupt")
	}
	packRel, offset, length, err := repo.LocateForVerify(chunkID)
	if err != nil {
		t.Fatalf("locate chunk: %v", err)
	}
	packPath := filepath.Join(storageDir, packRel)
	pack, err := os.ReadFile(packPath) // #nosec G304 — test-local path
	if err != nil {
		t.Fatalf("read pack: %v", err)
	}
	at := int(offset) + 1 + int(length)/2
	if at >= len(pack) {
		t.Fatalf("tamper offset %d out of range (pack %d bytes)", at, len(pack))
	}
	pack[at] ^= 0xff
	if err := os.WriteFile(packPath, pack, 0o600); err != nil {
		t.Fatalf("rewrite pack: %v", err)
	}

	err = r.verifyChunkedItem(context.Background(), 0, item, repo, manifestID, nil)
	if err == nil {
		t.Fatal("a corrupted session chunk must fail verification — silently passing is the bug")
	}
	if !strings.Contains(err.Error(), "verify src") {
		t.Errorf("error %q should name the item being verified", err)
	}

	// Corrupting a manifest chunk must also fail verification even on a reopened repo.
	d2, r2, rp2, storageDir2 := runDedupVerifyJob(t, true)
	repo2, _, manifestID2 := openFixtureRepo(t, d2, rp2)
	mRel, mOff, mLen, err := repo2.LocateForVerify(manifestID2)
	if err != nil {
		t.Fatalf("locate manifest chunk: %v", err)
	}
	mPackPath := filepath.Join(storageDir2, mRel)
	mPack, err := os.ReadFile(mPackPath) // #nosec G304 — test-local path
	if err != nil {
		t.Fatalf("read manifest pack: %v", err)
	}
	mPack[int(mOff)+1+int(mLen)/2] ^= 0xff
	if err := os.WriteFile(mPackPath, mPack, 0o600); err != nil {
		t.Fatalf("rewrite manifest pack: %v", err)
	}
	if err := r2.verifyChunkedItem(context.Background(), rp2.JobRunID, item, repo2, manifestID2, nil); err == nil {
		t.Fatal("a corrupted manifest chunk must fail verification")
	}
}

func TestVerifyChunkedItemHonoursCancellation(t *testing.T) {
	d, r, rp, _ := runDedupVerifyJob(t, true)
	repo, _, manifestID := openFixtureRepo(t, d, rp)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := r.verifyChunkedItem(ctx, rp.JobRunID, engine.BackupItem{Name: "src", Type: "folder"}, repo, manifestID, nil)
	if err == nil {
		t.Fatal("a cancelled verification should stop, not re-read the whole repo")
	}
	if !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("error %q should report the cancellation", err)
	}
}

func TestVerifyChunkedItemMissingManifest(t *testing.T) {
	d, r, rp, _ := runDedupVerifyJob(t, true)
	repo, _, _ := openFixtureRepo(t, d, rp)

	var bogus dedup.ID
	bogus[0] = 0x42
	err := r.verifyChunkedItem(context.Background(), rp.JobRunID, engine.BackupItem{Name: "src"}, repo, bogus, nil)
	if err == nil {
		t.Fatal("verifying an unreadable manifest should error")
	}
	if !strings.Contains(err.Error(), "walking manifest") {
		t.Errorf("error %q should say the manifest walk failed", err)
	}
}

type runnerCountingAdapter struct {
	storage.Adapter
	mu         sync.Mutex
	reads      map[string]int
	readRanges map[string]int
}

func newRunnerCountingAdapter(inner storage.Adapter) *runnerCountingAdapter {
	return &runnerCountingAdapter{
		Adapter:    inner,
		reads:      make(map[string]int),
		readRanges: make(map[string]int),
	}
}

func (c *runnerCountingAdapter) Read(p string) (io.ReadCloser, error) {
	c.mu.Lock()
	c.reads[p]++
	c.mu.Unlock()
	return c.Adapter.Read(p)
}

func (c *runnerCountingAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	c.mu.Lock()
	c.readRanges[p]++
	c.mu.Unlock()
	return c.Adapter.ReadRange(p, offset, length)
}

func (c *runnerCountingAdapter) Reset() {
	c.mu.Lock()
	c.reads = make(map[string]int)
	c.readRanges = make(map[string]int)
	c.mu.Unlock()
}

func (c *runnerCountingAdapter) Counts(p string) (reads, readRanges int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[p], c.readRanges[p]
}

func TestDedupIncrementalVerifySkipsHistoricalPacks(t *testing.T) {
	storageDir := t.TempDir()
	sourceDir := t.TempDir()
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	for _, name := range []string{"unchanged1.txt", "unchanged2.txt", "changing.txt"} {
		body := bytes.Repeat([]byte("historical content "+name+" "), 256)
		p := filepath.Join(sourceDir, name)
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}

	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	hub := ws.NewHub()
	go hub.Run()
	serverKey := bytes.Repeat([]byte{0xee}, 32)
	r := New(d, hub, serverKey)

	destCfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-inc-verify", Type: "local", Config: string(destCfg), DedupEnabled: true,
	})
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name: "dedup-inc-job", StorageDestID: destID,
		BackupTypeChain: "incremental", Enabled: true, VerifyBackup: true,
	})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"path": sourceDir})
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(itemSettings),
	}); err != nil {
		t.Fatalf("add job item: %v", err)
	}

	// 1. Baseline Full Backup via RunJob.
	r.RunJob(jobID)
	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("list baseline restore points: err=%v len=%d", err, len(rps))
	}
	fullRP := rps[0]
	var fullManifestID dedup.ID
	copy(fullManifestID[:], fullRP.ManifestID)

	// Record every historical pack written during the baseline Full Backup.
	localAdapter := storage.NewLocalAdapter(storageDir)
	counting := newRunnerCountingAdapter(localAdapter)
	repoBaseline, err := dedup.OpenRepo(d, counting, destID, serverKey)
	if err != nil {
		t.Fatalf("open baseline repo: %v", err)
	}
	_, fullDataChunks, err := engine.WalkManifestClosure(repoBaseline, []dedup.ID{fullManifestID})
	if err != nil {
		t.Fatalf("walk baseline closure: %v", err)
	}
	historicalPacks := make(map[string]struct{})
	for _, cid := range fullDataChunks {
		p, _, _, lErr := repoBaseline.LocateForVerify(cid)
		if lErr != nil {
			t.Fatalf("locate baseline chunk: %v", lErr)
		}
		historicalPacks[p] = struct{}{}
	}
	if len(historicalPacks) == 0 {
		t.Fatal("expected at least one historical data pack")
	}

	// 2. Modify 1 file with a newer mtime while leaving unchanged1/2 untouched.
	newTime := time.Now().Add(time.Minute).Truncate(time.Second)
	changedPath := filepath.Join(sourceDir, "changing.txt")
	if err := os.WriteFile(changedPath, bytes.Repeat([]byte("modified incremental payload "), 256), 0o644); err != nil {
		t.Fatalf("rewrite changing.txt: %v", err)
	}
	if err := os.Chtimes(changedPath, newTime, newTime); err != nil {
		t.Fatalf("chtimes changing.txt: %v", err)
	}

	// Execute incremental BackupChunked + Flush against counting adapter so we
	// can directly count Read vs ReadRange per pack during verifyChunkedItem.
	repoInc, err := dedup.OpenRepo(d, counting, destID, serverKey)
	if err != nil {
		t.Fatalf("open incremental repo: %v", err)
	}
	parentManifest, err := repoInc.GetManifest(fullManifestID)
	if err != nil {
		t.Fatalf("load parent manifest: %v", err)
	}
	handler, err := engine.NewFolderHandler()
	if err != nil {
		t.Fatalf("folder handler: %v", err)
	}
	incItem := engine.BackupItem{
		Name: "src",
		Type: "folder",
		Settings: map[string]any{
			"path":          sourceDir,
			"changed_since": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		},
	}
	incManifestID, err := handler.BackupChunked(context.Background(), incItem, repoInc, &parentManifest, nil)
	if err != nil {
		t.Fatalf("incremental BackupChunked: %v", err)
	}
	if err := repoInc.Flush(); err != nil {
		t.Fatalf("incremental Flush: %v", err)
	}

	sessionWritten := repoInc.SessionWrittenChunks()
	if len(sessionWritten) == 0 {
		t.Fatal("expected incremental run to flush new session chunks")
	}
	newPacks := make(map[string]struct{})
	for _, cid := range sessionWritten {
		p, _, _, lErr := repoInc.LocateForVerify(cid)
		if lErr != nil {
			t.Fatalf("locate session chunk: %v", lErr)
		}
		newPacks[p] = struct{}{}
	}

	// Reset counters right before verifyChunkedItem and verify incremental scope.
	counting.Reset()
	if err := r.verifyChunkedItem(context.Background(), fullRP.JobRunID, incItem, repoInc, incManifestID, nil); err != nil {
		t.Fatalf("incremental verifyChunkedItem: %v", err)
	}

	for histPack := range historicalPacks {
		reads, ranges := counting.Counts(histPack)
		if reads != 0 || ranges != 0 {
			t.Errorf("historical pack %s had reads=%d readRanges=%d during incremental verify, want (0, 0)", histPack, reads, ranges)
		}
	}
	for newPack := range newPacks {
		reads, _ := counting.Counts(newPack)
		if reads != 1 {
			t.Errorf("newly flushed pack %s had Read count=%d, want 1", newPack, reads)
		}
	}

	// Also verify end-to-end RunJob incremental run marks metadata["verified"] = true.
	r.RunJob(jobID)
	rps2, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps2) != 2 {
		t.Fatalf("list restore points after incremental RunJob: err=%v len=%d", err, len(rps2))
	}
	var incMeta map[string]any
	if err := json.Unmarshal([]byte(rps2[0].Metadata), &incMeta); err != nil {
		t.Fatalf("parse incremental metadata: %v", err)
	}
	if v, _ := incMeta["verified"].(bool); !v {
		t.Errorf("incremental RunJob metadata[verified] = %v, want true", incMeta["verified"])
	}
}

func TestDedupIncrementalZeroChangesVerify(t *testing.T) {
	storageDir := t.TempDir()
	sourceDir := t.TempDir()
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	p := filepath.Join(sourceDir, "steady.txt")
	if err := os.WriteFile(p, bytes.Repeat([]byte("steady payload "), 128), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chtimes(p, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	hub := ws.NewHub()
	go hub.Run()
	serverKey := bytes.Repeat([]byte{0xee}, 32)
	r := New(d, hub, serverKey)

	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-zero-inc", Type: "local", Config: `{"path":"` + storageDir + `"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	localAdapter := storage.NewLocalAdapter(storageDir)
	counting := newRunnerCountingAdapter(localAdapter)

	// Seed an earlier pack holding pre-existing file data so the full backup's
	// manifest lands in a separate pack from this historical data pack.
	repoPre, err := dedup.InitRepo(d, counting, destID, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	preBody := bytes.Repeat([]byte("pre-existing historical payload "), 128)
	prePath := filepath.Join(sourceDir, "pre.txt")
	if err := os.WriteFile(prePath, preBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(prePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	chunker, err := dedup.NewChunker(repoPre.SplitterSecret())
	if err != nil {
		t.Fatal(err)
	}
	var preChunkID dedup.ID
	if err := chunker.Split(bytes.NewReader(preBody), func(chunk []byte) error {
		id, putErr := repoPre.Put(chunk)
		if putErr != nil {
			return putErr
		}
		preChunkID = id
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repoPre.Flush(); err != nil {
		t.Fatal(err)
	}
	histPack, _, _, err := repoPre.LocateForVerify(preChunkID)
	if err != nil {
		t.Fatal(err)
	}

	repo1, err := dedup.OpenRepo(d, counting, destID, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := engine.NewFolderHandler()
	if err != nil {
		t.Fatal(err)
	}
	fullItem := engine.BackupItem{Name: "src", Type: "folder", Settings: map[string]any{"path": sourceDir}}
	fullManifestID, err := handler.BackupChunked(context.Background(), fullItem, repo1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo1.Flush(); err != nil {
		t.Fatal(err)
	}

	// Zero-change incremental run: all file entries are carried forward.
	repo2, err := dedup.OpenRepo(d, counting, destID, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := repo2.GetManifest(fullManifestID)
	if err != nil {
		t.Fatal(err)
	}
	incItem := engine.BackupItem{
		Name: "src",
		Type: "folder",
		Settings: map[string]any{
			"path":          sourceDir,
			"changed_since": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		},
	}
	incManifestID, err := handler.BackupChunked(context.Background(), incItem, repo2, &parent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo2.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := repo2.SessionWrittenChunks(); len(got) != 0 {
		t.Fatalf("zero-change incremental SessionWrittenChunks = %d, want 0", len(got))
	}

	counting.Reset()
	if err := r.verifyChunkedItem(context.Background(), 0, incItem, repo2, incManifestID, nil); err != nil {
		t.Fatalf("zero-change verifyChunkedItem: %v", err)
	}
	reads, ranges := counting.Counts(histPack)
	if reads != 0 || ranges != 0 {
		t.Fatalf("historical pack %s had reads=%d readRanges=%d on zero-change incremental verify, want (0, 0)", histPack, reads, ranges)
	}
}

func TestVerifyChunkedItemReportsLiveProgress(t *testing.T) {
	storageDir := t.TempDir()
	sourceDir := t.TempDir()
	for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
		body := bytes.Repeat([]byte("progress payload "+name+" "), 256)
		if err := os.WriteFile(filepath.Join(sourceDir, name), body, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	hub := ws.NewHub()
	go hub.Run()
	serverKey := bytes.Repeat([]byte{0xee}, 32)
	r := New(d, hub, serverKey)

	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-progress", Type: "local", Config: `{"path":"` + storageDir + `"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	localAdapter := storage.NewLocalAdapter(storageDir)
	repo, err := dedup.InitRepo(d, localAdapter, destID, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := engine.NewFolderHandler()
	if err != nil {
		t.Fatal(err)
	}
	item := engine.BackupItem{Name: "src", Type: "folder", Settings: map[string]any{"path": sourceDir}}
	manifestID, err := handler.BackupChunked(context.Background(), item, repo, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var details []engine.ProgressDetail
	ctx := engine.WithDetailReporter(context.Background(), func(gotItem string, d engine.ProgressDetail) {
		if gotItem != "src" {
			return
		}
		mu.Lock()
		details = append(details, d)
		mu.Unlock()
	})

	if err := r.verifyChunkedItem(ctx, 0, item, repo, manifestID, nil); err != nil {
		t.Fatalf("verifyChunkedItem: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(details) < 3 {
		t.Fatalf("expected >= 3 ProgressDetail reports, got %d (%+v)", len(details), details)
	}
	var sawPlanned bool
	var prevFiles, prevBytes int64
	for _, d := range details {
		if d.Phase != engine.PhaseVerifying {
			t.Fatalf("expected PhaseVerifying, got %q", d.Phase)
		}
		if d.FilesTotal > 0 && d.BytesTotal > 0 {
			sawPlanned = true
		}
		if d.FilesDone < prevFiles || d.BytesDone < prevBytes {
			t.Fatalf("non-monotonic progress: prev=(%d,%d) cur=(%d,%d)", prevFiles, prevBytes, d.FilesDone, d.BytesDone)
		}
		prevFiles, prevBytes = d.FilesDone, d.BytesDone
	}
	if !sawPlanned {
		t.Fatal("expected non-zero FilesTotal and BytesTotal in PhaseVerifying reports")
	}
	last := details[len(details)-1]
	if last.FilesDone != last.FilesTotal || last.BytesDone != last.BytesTotal {
		t.Fatalf("final progress = %+v, want FilesDone==FilesTotal and BytesDone==BytesTotal", last)
	}
}

func TestDedupRepoReadAndVerify(t *testing.T) {
	d, _, rp, _ := runDedupVerifyJob(t, false)
	repo, _, manifestID := openFixtureRepo(t, d, rp)

	m, err := repo.GetManifest(manifestID)
	if err != nil {
		t.Fatalf("get manifest: %v", err)
	}
	for _, entry := range m.Files {
		for _, cid := range entry.Chunks {
			body, err := repo.ReadAndVerify(cid)
			if err != nil {
				t.Fatalf("ReadAndVerify(%x): %v", cid[:8], err)
			}
			if len(body) == 0 {
				t.Errorf("ReadAndVerify(%x) returned no bytes — callers account bytes_read from this", cid[:8])
			}
		}
	}

	var missing dedup.ID
	missing[0] = 0x99
	if _, err := repo.ReadAndVerify(missing); err == nil {
		t.Error("ReadAndVerify of an unknown chunk should error")
	}
}

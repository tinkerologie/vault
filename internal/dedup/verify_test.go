package dedup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

type countingAdapter struct {
	storage.Adapter
	mu         sync.Mutex
	reads      map[string]int
	readRanges map[string]int
}

func newCountingAdapter(inner storage.Adapter) *countingAdapter {
	return &countingAdapter{
		Adapter:    inner,
		reads:      make(map[string]int),
		readRanges: make(map[string]int),
	}
}

func (c *countingAdapter) Read(path string) (io.ReadCloser, error) {
	c.mu.Lock()
	c.reads[path]++
	c.mu.Unlock()
	return c.Adapter.Read(path)
}

func (c *countingAdapter) ReadRange(path string, offset, length int64) (io.ReadCloser, error) {
	c.mu.Lock()
	c.readRanges[path]++
	c.mu.Unlock()
	return c.Adapter.ReadRange(path, offset, length)
}

func (c *countingAdapter) Reset() {
	c.mu.Lock()
	c.reads = make(map[string]int)
	c.readRanges = make(map[string]int)
	c.mu.Unlock()
}

func (c *countingAdapter) TotalReadRanges() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, n := range c.readRanges {
		total += n
	}
	return total
}

func (c *countingAdapter) ReadCount(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[path]
}

func setupVerifyTestRepo(t *testing.T) (*db.DB, *Repo, *countingAdapter, string, int64) {
	t.Helper()
	storageDir := t.TempDir()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-verify", Type: "local", Config: `{"path":"` + storageDir + `"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatalf("create dest: %v", err)
	}
	local := storage.NewLocalAdapter(storageDir)
	ca := newCountingAdapter(local)
	serverKey := bytes.Repeat([]byte{0xab}, 32)
	repo, err := InitRepo(d, ca, destID, serverKey)
	if err != nil {
		t.Fatalf("InitRepo: %v", err)
	}
	return d, repo, ca, storageDir, destID
}

func TestSessionWrittenChunksAndPackSequentialVerify(t *testing.T) {
	d, repo, ca, _, destID := setupVerifyTestRepo(t)

	// Put several chunks that stay in one pack, then flush.
	var ids []ID
	for i := 0; i < 6; i++ {
		data := bytes.Repeat([]byte{byte('a' + i)}, 4096)
		id, err := repo.Put(data)
		if err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	// Duplicate put in same session must not duplicate SessionWrittenChunks.
	if _, err := repo.Put(bytes.Repeat([]byte{'a'}, 4096)); err != nil {
		t.Fatalf("dup Put: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	written := repo.SessionWrittenChunks()
	if len(written) != len(ids) {
		t.Fatalf("SessionWrittenChunks len = %d, want %d", len(written), len(ids))
	}

	// Open a second Repo session, write one more chunk, and verify only the
	// second session's chunk appears in its SessionWrittenChunks.
	repo2, err := OpenRepo(d, ca, destID, bytes.Repeat([]byte{0xab}, 32))
	if err != nil {
		t.Fatalf("OpenRepo: %v", err)
	}
	newID, err := repo2.Put(bytes.Repeat([]byte{'z'}, 4096))
	if err != nil {
		t.Fatalf("Put repo2: %v", err)
	}
	// Putting a pre-existing chunk in repo2 is a dedup hit and must NOT enter SessionWrittenChunks.
	if _, err := repo2.Put(bytes.Repeat([]byte{'b'}, 4096)); err != nil {
		t.Fatalf("dup Put repo2: %v", err)
	}
	if err := repo2.Flush(); err != nil {
		t.Fatalf("Flush repo2: %v", err)
	}
	w2 := repo2.SessionWrittenChunks()
	if len(w2) != 1 || w2[0] != newID {
		t.Fatalf("repo2 SessionWrittenChunks = %v, want [%x]", len(w2), newID[:8])
	}

	// Verify non-contiguous subset across both packs (skipping middle chunks to
	// exercise discardWithCtx gap skipping) plus duplicate target IDs.
	ca.Reset()
	targets := []ID{ids[0], ids[2], ids[5], ids[0], newID}
	var plannedChunks, plannedBytes int64
	var verifiedCount int
	summary, err := repo2.VerifyChunks(context.Background(), targets, VerifyOptions{
		FailFast: true,
		OnPlan: func(totalChunks int64, totalStoredBytes int64) {
			plannedChunks = totalChunks
			plannedBytes = totalStoredBytes
		},
		OnChunkVerified: func(_ ID, _ int64, _ int64) {
			verifiedCount++
		},
	})
	if err != nil {
		t.Fatalf("VerifyChunks: %v", err)
	}
	if plannedChunks != 4 || plannedBytes <= 0 {
		t.Fatalf("OnPlan = (%d, %d), want (4, >0)", plannedChunks, plannedBytes)
	}
	if verifiedCount != 4 || summary.ChunksChecked != 4 || summary.PacksRead != 2 {
		t.Fatalf("summary = %+v, verifiedCount = %d, want 4 chunks across 2 packs", summary, verifiedCount)
	}
	if ca.TotalReadRanges() != 0 {
		t.Fatalf("VerifyChunks issued %d ReadRange calls, want 0", ca.TotalReadRanges())
	}
	loc0, _, _, _ := repo2.LocateForVerify(ids[0])
	locNew, _, _, _ := repo2.LocateForVerify(newID)
	if ca.ReadCount(loc0) != 1 || ca.ReadCount(locNew) != 1 {
		t.Fatalf("pack Read counts = (%d, %d), want (1, 1)", ca.ReadCount(loc0), ca.ReadCount(locNew))
	}
}

func TestVerifyChunksFailureModes(t *testing.T) {
	_, repo, _, storageDir, _ := setupVerifyTestRepo(t)

	var ids []ID
	for i := 0; i < 4; i++ {
		id, err := repo.Put(bytes.Repeat([]byte{byte(0x30 + i)}, 4096))
		if err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Corrupt chunk 1 and chunk 3 in the pack file.
	for _, idx := range []int{1, 3} {
		packRel, off, length, err := repo.LocateForVerify(ids[idx])
		if err != nil {
			t.Fatalf("locate %d: %v", idx, err)
		}
		packPath := filepath.Join(storageDir, packRel)
		raw, err := os.ReadFile(packPath) // #nosec G304 -- test-local path
		if err != nil {
			t.Fatalf("read pack: %v", err)
		}
		raw[int(off)+1+int(length)/2] ^= 0xff
		if err := os.WriteFile(packPath, raw, 0o600); err != nil {
			t.Fatalf("write pack: %v", err)
		}
	}

	var missing ID
	missing[0] = 0xfa
	targets := []ID{ids[0], ids[1], ids[2], ids[3], missing}

	// FailFast stops on the first failure (missing index entry is checked first).
	var failFastFailures int
	if _, err := repo.VerifyChunks(context.Background(), targets, VerifyOptions{
		FailFast:  true,
		OnFailure: func(ID, error) { failFastFailures++ },
	}); err == nil || failFastFailures != 1 {
		t.Fatalf("FailFast err=%v failures=%d, want error and 1 failure", err, failFastFailures)
	}

	// FailFast on corrupt chunk (without missing ID) stops at first corrupt chunk.
	failFastFailures = 0
	sumFF, err := repo.VerifyChunks(context.Background(), ids, VerifyOptions{
		FailFast:  true,
		OnFailure: func(ID, error) { failFastFailures++ },
	})
	if err == nil || failFastFailures != 1 || sumFF.ChunksChecked != 1 {
		t.Fatalf("FailFast corrupt: sum=%+v err=%v failures=%d", sumFF, err, failFastFailures)
	}

	// Collect-all-failures verifies valid chunks (0 and 2) and reports all 3 failures (1, 3, missing).
	var collected []ID
	sumAll, err := repo.VerifyChunks(context.Background(), targets, VerifyOptions{
		FailFast:  false,
		OnFailure: func(id ID, _ error) { collected = append(collected, id) },
	})
	if err != nil {
		t.Fatalf("collect-all returned unexpected top-level err: %v", err)
	}
	if sumAll.ChunksChecked != 2 || sumAll.ChunksFailed != 3 || len(collected) != 3 {
		t.Fatalf("collect-all sum=%+v collected=%d, want checked=2 failed=3", sumAll, len(collected))
	}

	// Truncate the pack file mid-stream and confirm collect-all records failure for unread chunks.
	packRel, _, _, err := repo.LocateForVerify(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	packPath := filepath.Join(storageDir, packRel)
	if err := os.WriteFile(packPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	sumTrunc, err := repo.VerifyChunks(context.Background(), ids, VerifyOptions{FailFast: false})
	if err != nil || sumTrunc.ChunksFailed != len(ids) {
		t.Fatalf("truncated pack collect-all: sum=%+v err=%v", sumTrunc, err)
	}

	// Missing pack file on storage.
	if err := os.Remove(packPath); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.VerifyChunks(context.Background(), ids, VerifyOptions{FailFast: true}); err == nil {
		t.Fatal("expected error for missing pack in FailFast mode")
	}
	sumMissPack, err := repo.VerifyChunks(context.Background(), ids, VerifyOptions{FailFast: false})
	if err != nil || sumMissPack.ChunksFailed != len(ids) {
		t.Fatalf("missing pack collect-all: sum=%+v err=%v", sumMissPack, err)
	}
}

func TestVerifyChunksCancellationAndEmpty(t *testing.T) {
	_, repo, _, _, _ := setupVerifyTestRepo(t)

	var planned bool
	sum, err := repo.VerifyChunks(context.Background(), nil, VerifyOptions{
		OnPlan: func(totalChunks, totalStoredBytes int64) {
			planned = true
			if totalChunks != 0 || totalStoredBytes != 0 {
				t.Errorf("empty plan = (%d, %d), want (0, 0)", totalChunks, totalStoredBytes)
			}
		},
	})
	if err != nil || !planned || sum.ChunksChecked != 0 {
		t.Fatalf("empty VerifyChunks = (%+v, %v, planned=%v)", sum, err, planned)
	}

	// Two large chunks in a pack; cancel during OnChunkVerified on the first
	// chunk (or while discarding the gap before the second).
	id1, err := repo.Put(bytes.Repeat([]byte{0x11}, 64*1024))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Put(bytes.Repeat([]byte{0x22}, 128*1024)); err != nil {
		t.Fatal(err)
	}
	id3, err := repo.Put(bytes.Repeat([]byte{0x33}, 64*1024))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err = repo.VerifyChunks(ctx, []ID{id1, id3}, VerifyOptions{
		FailFast: true,
		OnChunkVerified: func(_ ID, _ int64, _ int64) {
			cancel()
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyChunks cancel err = %v, want context.Canceled", err)
	}

	// Test discardWithCtx cancellation directly on an infinite reader.
	_, dErr := discardWithCtx(ctx, strings.NewReader(strings.Repeat("x", 1024)), 512)
	if !errors.Is(dErr, context.Canceled) {
		t.Fatalf("discardWithCtx cancel err = %v, want context.Canceled", dErr)
	}
}

func TestVerifyChunksEdgeCasesAndBounds(t *testing.T) {
	d, repo, _, storageDir, destID := setupVerifyTestRepo(t)

	// Empty SessionWrittenChunks returns nil; empty LocateBatchForVerify returns empty map.
	if got := repo.SessionWrittenChunks(); got != nil {
		t.Fatalf("empty SessionWrittenChunks = %v, want nil", got)
	}
	emptyLocs, err := repo.LocateBatchForVerify(context.Background(), nil)
	if err != nil || len(emptyLocs) != 0 {
		t.Fatalf("empty LocateBatchForVerify = (%v, %v), want empty", emptyLocs, err)
	}

	// Oversized chunk (> chunkScratchSize) exercises the non-pooled allocation path.
	bigData := bytes.Repeat([]byte{0x77}, ChunkMax+1024)
	bigID, err := repo.Put(bigData)
	if err != nil {
		t.Fatalf("Put oversized: %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("Flush oversized: %v", err)
	}
	sumBig, err := repo.VerifyChunks(context.Background(), []ID{bigID}, VerifyOptions{FailFast: true})
	if err != nil || sumBig.ChunksChecked != 1 {
		t.Fatalf("oversized VerifyChunks = (%+v, %v), want 1 checked", sumBig, err)
	}

	// Corrupt DB location bounds (length too small) -> FailFast and collect-all both reject.
	var badLocID ID
	badLocID[0] = 0x55
	if err := d.UpsertDedupPack(db.DedupPack{ID: "bad-pack", StorageID: destID, Path: "_vault/packs/00/bad-pack", SizeBytes: 100, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(db.DedupChunk{ChunkID: badLocID[:], StorageID: destID, PackID: "bad-pack", Offset: 0, Length: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.VerifyChunks(context.Background(), []ID{badLocID}, VerifyOptions{FailFast: true}); err == nil {
		t.Fatal("expected bounds error in FailFast mode")
	}
	sumBounds, err := repo.VerifyChunks(context.Background(), []ID{badLocID}, VerifyOptions{FailFast: false})
	if err != nil || sumBounds.ChunksFailed != 1 {
		t.Fatalf("bounds collect-all = (%+v, %v), want 1 failed", sumBounds, err)
	}

	// Overlapping offsets in the same pack -> FailFast and collect-all both report overlap.
	var ov1, ov2 ID
	ov1[0], ov2[0] = 0x61, 0x62
	ovPackRel := "_vault/packs/00/overlap-pack"
	ovPackPath := filepath.Join(storageDir, ovPackRel)
	if err := os.MkdirAll(filepath.Dir(ovPackPath), 0o755); err != nil {
		t.Fatal(err)
	}
	ct1, err := EncryptChunk(repo.master, ov1, []byte("chunk-one-plaintext"))
	if err != nil {
		t.Fatal(err)
	}
	var packBuf bytes.Buffer
	packBuf.WriteByte(0)
	packBuf.Write(ct1)
	if err := os.WriteFile(ovPackPath, packBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupPack(db.DedupPack{ID: "ov-pack", StorageID: destID, Path: ovPackRel, SizeBytes: int64(packBuf.Len()), ChunkCount: 2}); err != nil {
		t.Fatal(err)
	}
	// Chunk 1 has valid AEAD but wrong ChunkID (ov1 != ChunkID("chunk-one-plaintext"))!
	// Chunk 2 overlaps Chunk 1 at offset 0.
	if err := d.UpsertDedupChunk(db.DedupChunk{ChunkID: ov1[:], StorageID: destID, PackID: "ov-pack", Offset: 0, Length: int64(packBuf.Len())}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(db.DedupChunk{ChunkID: ov2[:], StorageID: destID, PackID: "ov-pack", Offset: 0, Length: int64(packBuf.Len())}); err != nil {
		t.Fatal(err)
	}
	sumOv, err := repo.VerifyChunks(context.Background(), []ID{ov1, ov2}, VerifyOptions{FailFast: false})
	if err != nil || sumOv.ChunksFailed != 2 {
		t.Fatalf("overlap+id-mismatch collect-all = (%+v, %v), want 2 failed", sumOv, err)
	}
	if _, err := repo.VerifyChunks(context.Background(), []ID{ov1}, VerifyOptions{FailFast: true}); err == nil || !strings.Contains(err.Error(), "chunk id mismatch") {
		t.Fatalf("expected chunk id mismatch in FailFast, got %v", err)
	}

	// Truncated pack during gap skip and mid-chunk read in FailFast mode.
	var gapID ID
	gapID[0] = 0x71
	if err := d.UpsertDedupPack(db.DedupPack{ID: "short-pack", StorageID: destID, Path: ovPackRel, SizeBytes: 10, ChunkCount: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertDedupChunk(db.DedupChunk{ChunkID: gapID[:], StorageID: destID, PackID: "short-pack", Offset: 500, Length: 32}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.VerifyChunks(context.Background(), []ID{gapID}, VerifyOptions{FailFast: true}); err == nil {
		t.Fatal("expected gap EOF error in FailFast")
	}
	sumGap, err := repo.VerifyChunks(context.Background(), []ID{gapID}, VerifyOptions{FailFast: false})
	if err != nil || sumGap.ChunksFailed != 1 {
		t.Fatalf("gap EOF collect-all = (%+v, %v)", sumGap, err)
	}
	// Replace ov1's chunk length with 9999 so io.ReadFull fails mid-chunk in FailFast mode.
	if err := d.ReplaceDedupChunk(db.DedupChunk{ChunkID: ov1[:], StorageID: destID, PackID: "ov-pack", Offset: 0, Length: 9999}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.VerifyChunks(context.Background(), []ID{ov1}, VerifyOptions{FailFast: true}); err == nil {
		t.Fatal("expected mid-chunk EOF error in FailFast")
	}

	// Direct discardWithCtx exact-EOF and short-EOF cases.
	if n, err := discardWithCtx(context.Background(), strings.NewReader("abcd"), 4); err != nil || n != 4 {
		t.Fatalf("discardWithCtx exact = (%d, %v), want (4, nil)", n, err)
	}
	if _, err := discardWithCtx(context.Background(), strings.NewReader("ab"), 4); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("discardWithCtx short = %v, want ErrUnexpectedEOF", err)
	}
}

// cancelOnReadAdapter cancels the verification while a pack is being opened.
type cancelOnReadAdapter struct {
	storage.Adapter
	cancel context.CancelFunc
}

func (c *cancelOnReadAdapter) Read(string) (io.ReadCloser, error) {
	c.cancel()
	return nil, context.Canceled
}

// TestVerifyChunksCancelledPackOpenIsNotDamage: a pack read stopped by
// shutdown must not record its unchecked chunks as failed (#752).
func TestVerifyChunksCancelledPackOpenIsNotDamage(t *testing.T) {
	_, repo, _, _, _ := setupVerifyTestRepo(t)
	id, err := repo.Put(bytes.Repeat([]byte{0x44}, 4096))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	repo.adapter = &cancelOnReadAdapter{Adapter: repo.adapter, cancel: cancel}
	failures := 0
	sum, err := repo.VerifyChunks(ctx, []ID{id}, VerifyOptions{
		OnFailure: func(ID, error) { failures++ },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if failures != 0 || sum.ChunksFailed != 0 {
		t.Fatalf("cancelled pack recorded %d failures (summary %d), want none", failures, sum.ChunksFailed)
	}
}

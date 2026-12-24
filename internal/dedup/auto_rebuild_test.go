package dedup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

type countingIndexAdapter struct {
	mu       sync.Mutex
	inner    storage.Adapter
	listHits atomic.Int64
	failRead func(path string) error
	wrote    atomic.Bool
}

func (a *countingIndexAdapter) Write(path string, r io.Reader) error {
	a.wrote.Store(true)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.Write(path, r)
}

func (a *countingIndexAdapter) Read(path string) (io.ReadCloser, error) {
	if a.failRead != nil {
		if err := a.failRead(path); err != nil {
			return nil, err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.Read(path)
}

func (a *countingIndexAdapter) ReadRange(path string, off, n int64) (io.ReadCloser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.ReadRange(path, off, n)
}

func (a *countingIndexAdapter) Delete(path string) error {
	a.wrote.Store(true)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.Delete(path)
}

func (a *countingIndexAdapter) List(prefix string) ([]storage.FileInfo, error) {
	if prefix == indexRootPath {
		a.listHits.Add(1)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.List(prefix)
}

func (a *countingIndexAdapter) Stat(path string) (storage.FileInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inner.Stat(path)
}

func (a *countingIndexAdapter) TestConnection() error { return nil }

func (a *countingIndexAdapter) GetCapacity(ctx context.Context) (storage.Capacity, error) {
	return storage.Capacity{Source: "counting"}, nil
}

func (a *countingIndexAdapter) WriteFrom(path string, open func() (io.ReadCloser, error)) error {
	a.wrote.Store(true)
	return a.inner.WriteFrom(path, open)
}

func TestOpenRepo_AutoRebuildOnEmptyCacheAndSkipsWhenPopulated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sk := bytes.Repeat([]byte{0x42}, SecretSize)
	adapter := NewFakeAdapter()
	repo, err := InitRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.EnsurePassphraseEscrow("secret-pass"); err != nil {
		t.Fatal(err)
	}

	c1 := bytes.Repeat([]byte("chunk-one-"), 512)
	c2 := bytes.Repeat([]byte("chunk-two-"), 512)
	id1, err := repo.Put(c1)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	id2, err := repo.Put(c2)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}

	// Open a brand new DB with an empty dedup.db against the same storage.
	dir2 := t.TempDir()
	d2, err := db.OpenWithOptions(filepath.Join(dir2, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir2, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()

	dest2ID, err := d2.CreateStorageDestination(db.StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}

	counting := &countingIndexAdapter{inner: adapter}
	reopened, err := OpenRepo(d2, counting, dest2ID, sk)
	if err != nil {
		t.Fatalf("OpenRepo auto-rebuild: %v", err)
	}
	if counting.wrote.Load() {
		t.Fatal("OpenRepo auto-rebuild wrote to storage; must be read-only")
	}
	if counting.listHits.Load() != 1 {
		t.Errorf("index list hits = %d, want 1", counting.listHits.Load())
	}
	if !reopened.Has(id1) || !reopened.Has(id2) {
		t.Fatal("chunks missing after OpenRepo auto-rebuild")
	}
	got1, err := reopened.ReadAndVerify(id1)
	if err != nil || !bytes.Equal(got1, c1) {
		t.Fatalf("ReadAndVerify(id1) failed: %v", err)
	}

	// Subsequent OpenRepo on populated dedup.db must NOT list _vault/index/.
	counting.listHits.Store(0)
	if _, err := OpenRepo(d2, counting, dest2ID, sk); err != nil {
		t.Fatalf("second OpenRepo: %v", err)
	}
	if counting.listHits.Load() != 0 {
		t.Errorf("second OpenRepo listed index %d times, want 0", counting.listHits.Load())
	}

	// OpenRepoWithFallbackContext also triggers auto-rebuild on an empty dedup.db.
	dir3 := t.TempDir()
	d3, err := db.OpenWithOptions(filepath.Join(dir3, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir3, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d3.Close()
	dest3ID, err := d3.CreateStorageDestination(db.StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	escrowed, err := openFromEscrow(t.Context(), d3, adapter, dest3ID, "secret-pass")
	if err != nil {
		t.Fatalf("OpenRepoWithFallbackContext auto-rebuild: %v", err)
	}
	if !escrowed.Has(id2) {
		t.Fatal("OpenRepoWithFallbackContext did not auto-rebuild chunks")
	}
}

func TestOpenRepo_EmptyInitializedRepoAndTransactionalRetry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "empty", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sk := bytes.Repeat([]byte{0x55}, SecretSize)
	adapter := NewFakeAdapter()
	r, err := InitRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatal(err)
	}

	// Empty repo (no _vault/index yet) opens cleanly without error.
	if _, err := OpenRepo(d, adapter, destID, sk); err != nil {
		t.Fatalf("OpenRepo on empty initialized repo: %v", err)
	}

	// Flush 2 packs so _vault/index has 2 blobs.
	c1 := bytes.Repeat([]byte("a-"), 2048)
	c2 := bytes.Repeat([]byte("b-"), 2048)
	id1, err := r.Put(c1)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnsurePassphraseEscrow("test-pass"); err != nil {
		t.Fatal(err)
	}
	id2, err := r.Put(c2)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnsurePassphraseEscrow("test-pass"); err != nil {
		t.Fatal(err)
	}

	// Clear dedup.db, then fail reading the second index blob mid-replay.
	if err := d.DropDedupState(destID); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	faulty := &countingIndexAdapter{
		inner: adapter,
		failRead: func(path string) error {
			if path != repoConfigPath && reads.Add(1) == 2 {
				return errors.New("transient blob read error")
			}
			return nil
		},
	}
	if _, err := OpenRepo(d, faulty, destID, sk); err == nil {
		t.Fatal("expected OpenRepo error on mid-replay read failure")
	}

	// Transactional rollback must leave 0 packs so the next retry runs and succeeds.
	has, err := d.HasDedupPacks(context.Background(), destID)
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatal("failed replay left partial pack rows in dedup.db")
	}

	// Retry without fault succeeds and recovers both chunks.
	recovered, err := OpenRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatalf("retry OpenRepo: %v", err)
	}
	if !recovered.Has(id1) || !recovered.Has(id2) {
		t.Fatal("chunks missing after retry OpenRepo")
	}

	// Missing index error vs non-NotExist error: missing _vault/index is ok,
	// whereas a hard list error must propagate.
	errAdapter := &autoRebuildListErrAdapter{FakeAdapter: adapter, listErr: errors.New("io error")}
	if err := d.DropDedupState(destID); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRepo(d, errAdapter, destID, sk); err == nil {
		t.Fatal("expected list error to propagate")
	}
	errAdapter.listErr = fs.ErrNotExist
	if _, err := OpenRepo(d, errAdapter, destID, sk); err != nil {
		t.Fatalf("expected NotExist index list to succeed as empty repo, got: %v", err)
	}
}

func TestOpenRepo_ConcurrentAutoRebuildSerializes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "conc", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sk := bytes.Repeat([]byte{0x77}, SecretSize)
	adapter := NewFakeAdapter()
	r, err := InitRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatal(err)
	}
	id1, err := r.Put(bytes.Repeat([]byte("conc-"), 1024))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnsurePassphraseEscrow("test-pass"); err != nil {
		t.Fatal(err)
	}

	// Open a fresh DB against the same storage and race 8 concurrent OpenRepo calls.
	dir2 := t.TempDir()
	d2, err := db.OpenWithOptions(filepath.Join(dir2, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir2, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	dest2ID, err := d2.CreateStorageDestination(db.StorageDestination{Name: "conc", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}

	counting := &countingIndexAdapter{inner: adapter}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			repo, err := OpenRepo(d2, counting, dest2ID, sk)
			if err != nil {
				errs <- err
				return
			}
			if !repo.Has(id1) {
				errs <- errors.New("missing chunk after concurrent OpenRepo")
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := counting.listHits.Load(); got != 1 {
		t.Errorf("concurrent OpenRepo listed index %d times, want 1", got)
	}
}

func TestOpenRepoWithoutAutoRebuild_SkipsIndexListing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sk := bytes.Repeat([]byte{0x33}, SecretSize)
	adapter := NewFakeAdapter()
	r, err := InitRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatal(err)
	}
	id1, err := r.Put(bytes.Repeat([]byte("skip-"), 1024))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnsurePassphraseEscrow("test-pass"); err != nil {
		t.Fatal(err)
	}

	// Open a fresh DB with empty dedup.db via OpenRepoWithoutAutoRebuild.
	dir2 := t.TempDir()
	d2, err := db.OpenWithOptions(filepath.Join(dir2, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir2, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	dest2ID, err := d2.CreateStorageDestination(db.StorageDestination{Name: "d1", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}

	counting := &countingIndexAdapter{inner: adapter}
	noRebuild, err := OpenRepoWithoutAutoRebuild(d2, counting, dest2ID, sk)
	if err != nil {
		t.Fatalf("OpenRepoWithoutAutoRebuild: %v", err)
	}
	if counting.listHits.Load() != 0 {
		t.Errorf("OpenRepoWithoutAutoRebuild listed index %d times, want 0", counting.listHits.Load())
	}
	if noRebuild.Has(id1) {
		t.Error("expected empty dedup.db without auto-rebuild to report Has(id1) == false")
	}

	// OpenRepoWithFallbackContext propagates ensureIndexPopulated errors cleanly (e.g. WithoutDedup).
	noDedup, err := db.OpenWithoutDedup(filepath.Join(dir2, "no-dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer noDedup.Close()
	if _, err := openFromEscrow(t.Context(), noDedup, adapter, dest2ID, "test-pass"); !errors.Is(err, db.ErrDedupDBNotConfigured) {
		t.Errorf("OpenRepoWithFallbackContext err = %v, want ErrDedupDBNotConfigured", err)
	}
}

type autoRebuildListErrAdapter struct {
	*FakeAdapter
	listErr error
}

func (f *autoRebuildListErrAdapter) List(prefix string) ([]storage.FileInfo, error) {
	if prefix == indexRootPath && f.listErr != nil {
		return nil, f.listErr
	}
	return f.FakeAdapter.List(prefix)
}

func TestOpenRepoContext_CancellationAndConcurrentPackRace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "ctx-race", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sk := bytes.Repeat([]byte{0x44}, SecretSize)
	adapter := NewFakeAdapter()
	r, err := InitRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatal(err)
	}
	id1, err := r.Put(bytes.Repeat([]byte("chunk-1-"), 1024))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnsurePassphraseEscrow("test-pass"); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-cancelled context aborts OpenRepoContext and OpenRepoWithFallbackContext cleanly.
	if err := d.DropDedupState(destID); err != nil {
		t.Fatal(err)
	}
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	if _, err := OpenRepoContext(preCtx, d, adapter, destID, sk); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled OpenRepoContext err = %v, want context.Canceled", err)
	}
	if _, err := openFromEscrow(preCtx, d, adapter, destID, "test-pass"); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled OpenRepoWithFallbackContext err = %v, want context.Canceled", err)
	}

	// 2. Mid-replay cancellation during blob read aborts and leaves dedup.db empty.
	midCtx, midCancel := context.WithCancel(t.Context())
	midAdapter := &countingIndexAdapter{
		inner: adapter,
		failRead: func(path string) error {
			if path != repoConfigPath {
				midCancel()
			}
			return nil
		},
	}
	if _, err := OpenRepoContext(midCtx, d, midAdapter, destID, sk); !errors.Is(err, context.Canceled) {
		t.Errorf("mid-replay cancel OpenRepoContext err = %v, want context.Canceled", err)
	}
	if has, err := d.HasDedupPacks(t.Context(), destID); err != nil || has {
		t.Errorf("mid-replay cancel left packs in dedup.db: has=%v err=%v", has, err)
	}

	// 3. Explicit RebuildFromStorageContext honors cancellation too.
	idx := NewIndex(d, adapter, destID)
	if err := idx.RebuildFromStorageContext(preCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled RebuildFromStorageContext err = %v, want context.Canceled", err)
	}

	// 4. Concurrent first-pack registration while ensureIndexPopulated reads blobs
	// must NOT be wiped by the auto-rebuild transaction.
	concurrentChunk := []byte("concurrent-first-pack-chunk")
	concurrentID := ChunkID(DeriveChunkHashKey(r.master), concurrentChunk)
	var injected atomic.Bool
	raceAdapter := &countingIndexAdapter{
		inner: adapter,
		failRead: func(path string) error {
			if path != repoConfigPath && injected.CompareAndSwap(false, true) {
				if err := d.UpsertDedupPack(db.DedupPack{
					ID: "p-concurrent", StorageID: destID, Path: "_vault/packs/p-concurrent",
					SizeBytes: 128, ChunkCount: 1,
				}); err != nil {
					return err
				}
				return d.UpsertDedupChunk(db.DedupChunk{
					ChunkID: concurrentID[:], StorageID: destID, PackID: "p-concurrent",
					Offset: 0, Length: int64(len(concurrentChunk)),
				})
			}
			return nil
		},
	}
	rebuilt, err := OpenRepoContext(t.Context(), d, raceAdapter, destID, sk)
	if err != nil {
		t.Fatalf("OpenRepoContext during concurrent pack registration: %v", err)
	}
	if !rebuilt.Has(concurrentID) {
		t.Fatal("auto-rebuild wiped concurrently registered first pack")
	}

	// Explicit RebuildFromStorage still performs full replacement from storage.
	if err := idx.RebuildFromStorageContext(t.Context()); err != nil {
		t.Fatalf("RebuildFromStorageContext: %v", err)
	}
	if rebuilt.Has(concurrentID) || !rebuilt.Has(id1) {
		t.Errorf("explicit RebuildFromStorageContext did not replace index with on-storage blobs (concurrent=%v id1=%v)",
			rebuilt.Has(concurrentID), rebuilt.Has(id1))
	}

	// 5. Direct rebuildFromEntries / forEachIndexEntry cancellation and error branches.
	if err := idx.rebuildFromEntries(preCtx, nil, false); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled rebuildFromEntries err = %v, want context.Canceled", err)
	}
	entries, err := adapter.List(indexRootPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.forEachIndexEntry(preCtx, entries, func(indexEntry) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled forEachIndexEntry err = %v, want context.Canceled", err)
	}

	// Mid-line scan cancellation inside forEachIndexEntry.
	lineCtx, lineCancel := context.WithCancel(t.Context())
	if err := idx.forEachIndexEntry(lineCtx, entries, func(indexEntry) error {
		lineCancel()
		return nil
	}); err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("mid-scan cancel forEachIndexEntry err = %v", err)
	}

	// ensureIndexPopulated propagates List errors when dedup.db is empty.
	if err := d.DropDedupState(destID); err != nil {
		t.Fatal(err)
	}
	listErrRepo := &Repo{
		db:        d,
		adapter:   &listFailAdapter{Adapter: adapter, err: errors.New("list boom")},
		storageID: destID,
	}
	if err := ensureIndexPopulated(t.Context(), listErrRepo); err == nil {
		t.Error("expected ensureIndexPopulated error when adapter.List fails")
	}

	// rebuildFromEntries propagates replacePack/replaceChunk callback errors on closed dedup writer.
	dClosed, err := db.OpenWithOptions(filepath.Join(t.TempDir(), "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(t.TempDir(), "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = dClosed.Close()
	if err := ensureIndexPopulated(t.Context(), &Repo{db: dClosed, adapter: adapter, storageID: destID}); err == nil {
		t.Error("expected ensureIndexPopulated error on closed DB")
	}

	// Double-check under lockAutoRebuild: if another goroutine populates dedup.db
	// before ensureIndexPopulated acquires lockAutoRebuild, it returns nil without listing.
	dRace, err := db.OpenWithOptions(filepath.Join(t.TempDir(), "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(t.TempDir(), "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dRace.Close()
	raceDestID, err := dRace.CreateStorageDestination(db.StorageDestination{Name: "r", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	unlock := lockAutoRebuild(dRace, raceDestID)
	errCh := make(chan error, 1)
	go func() {
		errCh <- ensureIndexPopulated(t.Context(), &Repo{
			db:        dRace,
			adapter:   &listFailAdapter{Adapter: adapter, err: errors.New("must not list")},
			storageID: raceDestID,
		})
	}()
	// Populate while lock is held.
	if err := dRace.UpsertDedupPack(db.DedupPack{
		ID: "p-race-winner", StorageID: raceDestID, Path: "_vault/packs/p-race", SizeBytes: 10, ChunkCount: 1,
	}); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if err := <-errCh; err != nil {
		t.Errorf("ensureIndexPopulated after concurrent populate = %v, want nil", err)
	}

	// Pre-canceled context to ensureIndexPopulated and canceled context while waiting on lockAutoRebuild.
	if err := ensureIndexPopulated(preCtx, &Repo{db: dRace, adapter: adapter, storageID: raceDestID}); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled ensureIndexPopulated = %v, want context.Canceled", err)
	}
	dWait, err := db.OpenWithOptions(filepath.Join(t.TempDir(), "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(t.TempDir(), "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dWait.Close()
	waitDestID, err := dWait.CreateStorageDestination(db.StorageDestination{Name: "w", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	unlockWait := lockAutoRebuild(dWait, waitDestID)
	wCtx, wCancel := context.WithCancel(t.Context())
	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- ensureIndexPopulated(wCtx, &Repo{db: dWait, adapter: adapter, storageID: waitDestID})
	}()
	wCancel()
	unlockWait()
	if err := <-waitErrCh; !errors.Is(err, context.Canceled) {
		t.Errorf("ensureIndexPopulated canceled while waiting on lock = %v, want context.Canceled", err)
	}

	// rebuildFromEntries replacePack and replaceChunk callback errors via triggers.
	dTrig, err := db.OpenWithOptions(filepath.Join(t.TempDir(), "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(t.TempDir(), "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dTrig.Close()
	trigDestID, err := dTrig.CreateStorageDestination(db.StorageDestination{Name: "t", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	trigIdx := NewIndex(dTrig, adapter, trigDestID)
	if _, err := dTrig.ExecDedup(`CREATE TRIGGER blk_pack_ins BEFORE INSERT ON dedup_packs BEGIN SELECT RAISE(ABORT, 'pack-blk'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := trigIdx.RebuildFromStorageContext(t.Context()); err == nil {
		t.Error("expected RebuildFromStorageContext error when dedup_packs insert trigger aborts")
	}
	if _, err := dTrig.ExecDedup(`DROP TRIGGER blk_pack_ins; CREATE TRIGGER blk_chunk_ins BEFORE INSERT ON dedup_chunks BEGIN SELECT RAISE(ABORT, 'chunk-blk'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := trigIdx.RebuildFromStorageContext(t.Context()); err == nil {
		t.Error("expected RebuildFromStorageContext error when dedup_chunks insert trigger aborts")
	}
}

type listFailAdapter struct {
	storage.Adapter
	err error
}

func (a *listFailAdapter) List(prefix string) ([]storage.FileInfo, error) {
	return nil, a.err
}

type blockingContextAdapter struct {
	storage.Adapter
	onList func(context.Context, string) ([]storage.FileInfo, error)
	onRead func(context.Context, string) (io.ReadCloser, error)
}

func (a *blockingContextAdapter) ListContext(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
	if a.onList != nil {
		return a.onList(ctx, prefix)
	}
	return storage.ListContext(ctx, a.Adapter, prefix)
}

func (a *blockingContextAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	if a.onRead != nil {
		return a.onRead(ctx, path)
	}
	return storage.ReadContext(ctx, a.Adapter, path)
}

func TestDedupContext_CancelsBlockedStorageReadAndList(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := db.OpenWithOptions(filepath.Join(dir, "vault.db"), db.OpenOptions{
		DedupPath: filepath.Join(dir, "pool", "dedup.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "blk", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sk := bytes.Repeat([]byte{0x66}, SecretSize)
	adapter := NewFakeAdapter()
	r, err := InitRepo(d, adapter, destID, sk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnsurePassphraseEscrow("pw"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Put(bytes.Repeat([]byte("blk-"), 1024)); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := d.DropDedupState(destID); err != nil {
		t.Fatal(err)
	}

	// 1. OpenRepoContext cancels while ListContext(_vault/index) blocks.
	ctxList, cancelList := context.WithCancel(t.Context())
	blkList := &blockingContextAdapter{
		Adapter: adapter,
		onList: func(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
			cancelList()
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	if _, err := OpenRepoContext(ctxList, d, blkList, destID, sk); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenRepoContext blocked ListContext = %v, want context.Canceled", err)
	}

	// 2. OpenRepoContext cancels while ReadContext(_vault/repo.json) blocks.
	ctxCfg, cancelCfg := context.WithCancel(t.Context())
	blkCfg := &blockingContextAdapter{
		Adapter: adapter,
		onRead: func(ctx context.Context, path string) (io.ReadCloser, error) {
			if path == repoConfigPath {
				cancelCfg()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return storage.ReadContext(ctx, adapter, path)
		},
	}
	if _, err := OpenRepoContext(ctxCfg, d, blkCfg, destID, sk); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenRepoContext blocked ReadContext(repo.json) = %v, want context.Canceled", err)
	}

	// 3. OpenRepoWithFallbackContext cancels while ReadContext(master.escrow.age) blocks.
	ctxEsc, cancelEsc := context.WithCancel(t.Context())
	blkEsc := &blockingContextAdapter{
		Adapter: adapter,
		onRead: func(ctx context.Context, path string) (io.ReadCloser, error) {
			if path == escrowPath {
				cancelEsc()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return storage.ReadContext(ctx, adapter, path)
		},
	}
	if _, err := openFromEscrow(ctxEsc, d, blkEsc, destID, "pw"); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenRepoWithFallbackContext blocked ReadContext(escrow) = %v, want context.Canceled", err)
	}

	// 4. RebuildFromStorageContext cancels while ReadContext(index blob) blocks.
	ctxIdx, cancelIdx := context.WithCancel(t.Context())
	blkIdx := &blockingContextAdapter{
		Adapter: adapter,
		onRead: func(ctx context.Context, path string) (io.ReadCloser, error) {
			cancelIdx()
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	if err := NewIndex(d, blkIdx, destID).RebuildFromStorageContext(ctxIdx); !errors.Is(err, context.Canceled) {
		t.Errorf("RebuildFromStorageContext blocked ReadContext = %v, want context.Canceled", err)
	}
}

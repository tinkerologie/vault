package dedup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinkerologie/vault/internal/bufpool"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/storage"
)

// RepoRoot is the top-level directory of a dedup repository on a storage
// destination. It holds repo.json, the pack store, and the index — all shared
// across every dedup job that targets the destination. Exported so cleanup code
// can remove the whole repo when the last dedup job on a destination is deleted.
const RepoRoot = "_vault"

// RepoSubpaths lists every path the dedup repo owns inside RepoRoot. The
// _vault directory is SHARED with the runner's database backups
// (vault.db.<timestamp> files live alongside the repo — see
// runner/db_backup.go), so cleanup of an orphaned repo must delete exactly
// these subpaths and never the shared root (issue #183).
func RepoSubpaths() []string {
	return []string{repoConfigPath, escrowPath, packsRoot, indexRootPath}
}

// HeaderBackups lists the repo.json copies a rewrap leaves behind when it fails
// or predates their automatic removal (_vault/repo.json.<time>.bak). They hold
// a sealed master key, so whoever removes the repository removes these too. Their names vary, hence a
// listing rather than an entry in RepoSubpaths.
func HeaderBackups(a storage.Adapter) ([]string, error) {
	entries, err := a.List(RepoRoot)
	if err != nil {
		if storage.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	prefix := path.Base(repoConfigPath) + "."
	for _, e := range entries {
		base := path.Base(filepath.ToSlash(e.Path))
		if !e.IsDir && strings.HasPrefix(base, prefix) && strings.HasSuffix(base, ".bak") {
			out = append(out, RepoRoot+"/"+base)
		}
	}
	return out, nil
}

const (
	repoConfigPath = RepoRoot + "/repo.json"
	packsRoot      = RepoRoot + "/packs"
	repoVersion    = 1
	splitterAlgo   = "kfastcdc"
	hashAlgo       = "hmac-blake2b-256"
	encryptionAlgo = "aes-256-gcm"
)

// maxChunkPlaintext bounds a single Put. Nothing legitimate reaches it —
// content chunks are bounded by ChunkMax (4 MiB) and manifest segments by
// ManifestSegmentSize (4 MiB) — so this is a guard that turns an oversized
// Put into a clear, early error instead of the packer's opaque Flush-time
// "pack size exceeds safety bound" failure.
const maxChunkPlaintext = PackTargetSize

// repoConfig is the on-disk JSON envelope at _vault/repo.json. Every
// destination has exactly one. The only secret inside is SealedMaster —
// safe to leave on untrusted storage because unsealing requires the
// daemon's serverKey.
type repoConfig struct {
	Version      int            `json:"version"`
	UUID         string         `json:"uuid"`
	Splitter     splitterConfig `json:"splitter"`
	Hash         string         `json:"hash"`
	Encryption   string         `json:"encryption"`
	SealedMaster []byte         `json:"sealed_master"`
}

type splitterConfig struct {
	Algo string `json:"algo"`
	Min  int    `json:"min"`
	Avg  int    `json:"avg"`
	Max  int    `json:"max"`
}

// Repo is the per-destination chunk repository facade. All dedup-aware
// engine handlers go through Repo — they never touch chunker / packer /
// index directly.
type Repo struct {
	db        *db.DB
	adapter   storage.Adapter
	storageID int64
	uuid      string // repository identity, binds the passphrase escrow
	// viaEscrow is set when the master key came from the passphrase escrow
	// because the server key did not match (OpenRepoWithFallbackContext).
	viaEscrow bool

	master       []byte
	chunkHashKey []byte
	splitterKey  []byte

	idx    *Index
	packer *Packer

	// mu serialises Put / Flush so the packer (which is not safe for
	// concurrent Add) sees a single writer. It also guards `pending` and
	// `sessionWritten*`.
	mu sync.Mutex
	// pending tracks chunk IDs that have been Add()'d to the packer but not
	// yet flushed to the index. Without this set, two Puts with identical
	// plaintext that happen before the first Flush would both queue into
	// the pack — inflating TotalChunks and wasting space. Cleared in the
	// onFlush callback after the index records the pack.
	pending              map[ID]struct{}
	sessionWrittenSet    map[ID]struct{}
	sessionWrittenChunks []ID
	lastFlushErr         error

	// statsMu guards the LogicalBytes session counter — written in Put(), read by SessionLogicalBytes().
	statsMu sync.RWMutex
	stats   Stats

	// Session counters for run-log diagnostics (#455), read through
	// SessionStats. Unlike Stats(), which reports index-wide aggregates,
	// these cover only this Repo instance (one backup or restore pass).
	sessionWritten    atomic.Int64 // pack bytes durably flushed
	sessionDuplicates atomic.Int64 // chunks skipped because the index had them
	sessionRead       atomic.Int64 // bytes read from the destination for Get, with read-ahead

	ahead readAhead // larger reads for chunks read in pack order (#1104)
}

// SessionStats is what one Repo instance moved: the bytes it actually
// uploaded and read, and how many chunks deduplication spared it, beside
// the logical bytes Put through it.
type SessionStats struct {
	LogicalBytes    int64
	UploadedBytes   int64
	ReadBytes       int64
	DuplicateChunks int64
}

// Stats is a snapshot of per-destination dedup metrics. Returned by Stats().
type Stats struct {
	TotalChunks         int64     `json:"total_chunks"`
	TotalPacks          int64     `json:"total_packs"`
	LogicalBytes        int64     `json:"logical_bytes"`
	PhysicalBytes       int64     `json:"physical_bytes"`
	WastedBytesEstimate int64     `json:"wasted_bytes_estimate"`
	LastGCAt            time.Time `json:"last_gc_at"`
	LastGCFreedBytes    int64     `json:"last_gc_freed_bytes"`
}

// InitRepo creates a fresh dedup repository at the destination. Refuses if
// _vault/repo.json already exists — never overwrites an existing repo
// header (Stat, not Read, so even a 0-byte stub triggers the refuse path).
func InitRepo(d *db.DB, a storage.Adapter, storageID int64, serverKey []byte) (*Repo, error) {
	if _, err := a.Stat(repoConfigPath); err == nil {
		return nil, errors.New("dedup: destination already initialised (repo.json exists)")
	}
	master := make([]byte, SecretSize)
	if _, err := rand.Read(master); err != nil {
		return nil, fmt.Errorf("dedup: rand read master: %w", err)
	}
	sealed, err := SealMaster(serverKey, master)
	if err != nil {
		return nil, err
	}
	uuidB := make([]byte, 16)
	if _, err := rand.Read(uuidB); err != nil {
		return nil, fmt.Errorf("dedup: rand read uuid: %w", err)
	}
	cfg := repoConfig{
		Version:      repoVersion,
		UUID:         hex.EncodeToString(uuidB),
		Splitter:     splitterConfig{Algo: splitterAlgo, Min: ChunkMin, Avg: ChunkAvg, Max: ChunkMax},
		Hash:         hashAlgo,
		Encryption:   encryptionAlgo,
		SealedMaster: sealed,
	}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := a.Write(repoConfigPath, bytes.NewReader(body)); err != nil {
		return nil, fmt.Errorf("dedup: write repo.json: %w", err)
	}
	return buildRepo(d, a, storageID, master, cfg.UUID), nil
}

// OpenRepo opens an existing dedup repository at the destination. Returns
// an error (and no Repo) on missing config, unsupported version, or
// unsealing failure (wrong serverKey). When dedup.db has 0 packs for this
// destination while _vault/index/ holds index blobs, it automatically
// rebuilds dedup.db from storage so Restore, Verification, and Incremental
// Backup work transparently after Disaster Recovery.
func OpenRepo(d *db.DB, a storage.Adapter, storageID int64, serverKey []byte) (*Repo, error) {
	return OpenRepoContext(context.Background(), d, a, storageID, serverKey)
}

// OpenRepoContext opens an existing dedup repository honoring ctx cancellation
// during automatic index rebuilds.
func OpenRepoContext(ctx context.Context, d *db.DB, a storage.Adapter, storageID int64, serverKey []byte) (*Repo, error) {
	return openRepoWithKey(ctx, d, a, storageID, serverKey, true)
}

// OpenRepoWithoutAutoRebuild opens an existing dedup repository without
// triggering automatic index replay. Used by explicit `vault dedup repair` so
// repair forces exactly one replay.
func OpenRepoWithoutAutoRebuild(d *db.DB, a storage.Adapter, storageID int64, serverKey []byte) (*Repo, error) {
	return openRepoWithKey(context.Background(), d, a, storageID, serverKey, false)
}

func openRepoWithKey(ctx context.Context, d *db.DB, a storage.Adapter, storageID int64, serverKey []byte, autoRebuild bool) (*Repo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, _, err := readRepoConfigContext(ctx, a)
	if err != nil {
		return nil, err
	}
	master, err := UnsealMaster(serverKey, cfg.SealedMaster)
	if err != nil {
		// Almost always a different vault.key; a damaged header looks the
		// same to AES-GCM, so callers present it as "restore your key".
		return nil, fmt.Errorf("dedup: unseal master (wrong serverKey?): %w: %w", ErrServerKeyMismatch, err)
	}
	r := buildRepo(d, a, storageID, master, cfg.UUID)
	if autoRebuild {
		if err := ensureIndexPopulated(ctx, r); err != nil {
			return nil, err
		}
	}
	return r, nil
}

type rebuildLockKey struct {
	db        *db.DB
	storageID int64
}

var rebuildLocks sync.Map // rebuildLockKey -> *sync.Mutex

func lockAutoRebuild(d *db.DB, storageID int64) func() {
	v, _ := rebuildLocks.LoadOrStore(rebuildLockKey{db: d, storageID: storageID}, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// ensureIndexPopulated automatically replays _vault/index/ into dedup.db when
// opening an initialized repository whose dedup.db currently holds 0 packs for
// the destination.
func ensureIndexPopulated(ctx context.Context, r *Repo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	hasPacks, err := r.db.HasDedupPacks(ctx, r.storageID)
	if err != nil {
		return fmt.Errorf("dedup: check index cache: %w", err)
	}
	if hasPacks {
		return nil
	}

	unlock := lockAutoRebuild(r.db, r.storageID)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	hasPacks, err = r.db.HasDedupPacks(ctx, r.storageID)
	if err != nil {
		return fmt.Errorf("dedup: check index cache: %w", err)
	}
	if hasPacks {
		return nil
	}

	entries, err := storage.ListContext(ctx, r.adapter, indexRootPath)
	if err != nil {
		if storage.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("dedup: list storage index: %w", err)
	}
	hasIndexBlob := false
	for _, e := range entries {
		if !e.IsDir {
			hasIndexBlob = true
			break
		}
	}
	if !hasIndexBlob {
		return nil
	}
	return r.idx.rebuildFromEntries(ctx, entries, true)
}

// readRepoConfig reads and validates the repository header, returning it with
// its raw bytes (kept so a rewrite can back the original up verbatim).
func readRepoConfig(a storage.Adapter) (repoConfig, []byte, error) {
	return readRepoConfigContext(context.Background(), a)
}

func readRepoConfigContext(ctx context.Context, a storage.Adapter) (repoConfig, []byte, error) {
	rc, err := storage.ReadContext(ctx, a, repoConfigPath)
	if err != nil {
		return repoConfig{}, nil, fmt.Errorf("dedup: read repo.json: %w", err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return repoConfig{}, nil, fmt.Errorf("dedup: read repo.json body: %w", err)
	}
	var cfg repoConfig
	if err := json.Unmarshal(body, &cfg); err != nil {
		return repoConfig{}, nil, fmt.Errorf("dedup: decode repo.json: %w", err)
	}
	if cfg.Version != repoVersion {
		return repoConfig{}, nil, fmt.Errorf("dedup: unsupported repo version %d", cfg.Version)
	}
	return cfg, body, nil
}

// buildRepo wires up the in-memory Repo, Index, and Packer. Defensive copies
// of every secret so the caller's buffers are independent.
func buildRepo(d *db.DB, a storage.Adapter, storageID int64, master []byte, uuid string) *Repo {
	masterCopy := append([]byte(nil), master...)
	r := &Repo{
		db:                d,
		adapter:           a,
		storageID:         storageID,
		uuid:              uuid,
		master:            masterCopy,
		chunkHashKey:      DeriveChunkHashKey(masterCopy),
		splitterKey:       DeriveSplitterSecret(masterCopy),
		pending:           make(map[ID]struct{}),
		sessionWrittenSet: make(map[ID]struct{}),
	}
	r.idx = NewIndex(d, a, storageID)
	r.packer = NewPacker(a, masterCopy, packsRoot, func(info PackInfo) {
		// onFlush is invoked synchronously inside Add() / Flush() while r.mu
		// is held, so we can mutate lastFlushErr / pending without re-locking.
		// The Index calls don't need r.mu (SQLite is concurrency-safe).
		// Storage index BEFORE SQLite. The pack blob is already on storage by
		// the time onFlush runs, and RebuildFromStorage reconstructs SQLite
		// from these index blobs — so storage is the durable record and the DB
		// is the cache of it.
		//
		// Registering first inverted that: a crash or a failed index write in
		// between left SQLite claiming chunks that had no replayable add
		// record. The backup succeeded, and only a later `vault dedup repair`
		// would silently drop those chunks and make it unrestorable.
		//
		// This way round the failure is loud and recoverable instead: the run
		// fails via lastFlushErr, HasDedupChunk does not advertise the chunks
		// (so a retry rewrites them rather than referencing a pack SQLite has
		// never heard of), and a rebuild still finds the pack on storage.
		if err := r.idx.AppendStorageIndex(info); err != nil {
			r.lastFlushErr = err
			return
		}
		if err := r.idx.Register(info); err != nil {
			r.lastFlushErr = err
			return
		}
		for _, e := range info.Entries {
			delete(r.pending, e.ID)
			if _, seen := r.sessionWrittenSet[e.ID]; !seen {
				r.sessionWrittenSet[e.ID] = struct{}{}
				r.sessionWrittenChunks = append(r.sessionWrittenChunks, e.ID)
			}
		}
		r.statsMu.Lock()
		r.stats.TotalPacks++
		r.stats.TotalChunks += int64(info.ChunkCount)
		r.stats.PhysicalBytes += info.SizeBytes
		r.statsMu.Unlock()
		r.sessionWritten.Add(info.SizeBytes)
	})
	return r
}

// Adapter returns the storage that holds the repository.
func (r *Repo) Adapter() storage.Adapter { return r.adapter }

// UUID identifies the repository. A new repository in the same place has another.
func (r *Repo) UUID() string { return r.uuid }

// SplitterSecret returns the per-repo secret used to seed the chunker's
// Gear table. Engine handlers (folder/plugin/container BackupChunked) pass
// this directly to dedup.NewChunker(). Returned as a copy so callers cannot
// mutate the Repo's internal key.
func (r *Repo) SplitterSecret() []byte { return append([]byte(nil), r.splitterKey...) }

// ChunkID computes the deterministic content ID for plaintext under this
// destination's HMAC key.
func (r *Repo) ChunkID(plaintext []byte) ID { return ChunkID(r.chunkHashKey, plaintext) }

// Has returns true if this destination already has a chunk for the given ID.
func (r *Repo) Has(id ID) bool { return r.idx.Has(id) }

// Put stores plaintext if not already present and returns its chunk ID.
// Pre-computes the ID, short-circuits on Has(); otherwise queues into the
// packer. Packs are flushed lazily inside the packer when the buffer
// crosses PackTargetSize. The caller must invoke Flush() at the end of a
// backup pass to drain any pending pack.
func (r *Repo) Put(plaintext []byte) (ID, error) {
	if len(plaintext) > maxChunkPlaintext {
		return ID{}, fmt.Errorf("dedup: chunk too large (%d bytes, limit %d) — data must be chunked before storage", len(plaintext), maxChunkPlaintext)
	}
	id := r.ChunkID(plaintext)
	// Track every Put's plaintext size on the session counter regardless of
	// dedup outcome — this is what the runner uses to populate
	// restore_points.size_bytes (the user's "would-have-cost-without-dedup"
	// total for this backup pass).
	r.statsMu.Lock()
	r.stats.LogicalBytes += int64(len(plaintext))
	r.statsMu.Unlock()
	if r.idx.Has(id) {
		r.sessionDuplicates.Add(1)
		return id, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Re-check under lock — another goroutine may have just put it.
	if r.idx.Has(id) {
		r.sessionDuplicates.Add(1)
		return id, nil
	}
	// Skip if this chunk is already buffered in the current pack — avoids
	// inflating TotalChunks / PhysicalBytes with intra-pack duplicates.
	if _, ok := r.pending[id]; ok {
		return id, nil
	}
	if _, err := r.packer.Add(id, plaintext); err != nil {
		return ID{}, err
	}
	r.pending[id] = struct{}{}
	// Surface any onFlush error that happened during the Add (if the buffer
	// crossed PackTargetSize the packer flushed and may have set lastFlushErr).
	if r.lastFlushErr != nil {
		e := r.lastFlushErr
		r.lastFlushErr = nil
		return ID{}, e
	}
	return id, nil
}

// Get retrieves plaintext for the given chunk ID via Index.Locate +
// adapter.ReadRange + DecryptChunk. The first byte of the on-disk chunk is
// the flags byte (bit0 reserved for compression, always 0 in v1); the
// ciphertext follows. Chunks read in pack order come from larger reads.
func (r *Repo) Get(id ID) ([]byte, error) {
	packPath, offset, length, err := r.idx.Locate(id)
	if err != nil {
		return nil, fmt.Errorf("dedup: locate chunk: %w", err)
	}
	if record := r.readAheadRecord(packPath, offset, length); record != nil {
		return DecryptChunk(r.master, id, record[1:])
	}
	rc, err := r.adapter.ReadRange(packPath, offset, length)
	if err != nil {
		return nil, fmt.Errorf("dedup: read chunk: %w", err)
	}
	defer rc.Close()
	r.ahead.store(packPath, offset, length, nil, 0)
	if length >= minStoredChunkLen && length <= chunkScratchSize {
		return r.getPooled(id, rc, int(length))
	}
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("dedup: read chunk body: %w", err)
	}
	r.sessionRead.Add(int64(len(raw)))
	if len(raw) < 1 {
		return nil, errors.New("dedup: chunk too short (missing flags byte)")
	}
	// flags := raw[0] — bit0 reserved for compression; ignored in v1.
	return DecryptChunk(r.master, id, raw[1:])
}

// minStoredChunkLen is the smallest valid on-disk chunk: the flags byte plus
// the AEAD tag of an empty plaintext.
const minStoredChunkLen = 1 + chunkTagSize

// chunkScratchSize fits the on-disk form of the largest chunk the chunker
// emits (and of a manifest segment, also ChunkMax): flags + ChunkMax +
// tag. Larger records (oversized Put calls up to PackTargetSize) are rare
// and keep the io.ReadAll path.
const chunkScratchSize = 1 + ChunkMax + chunkTagSize

// chunkScratch pools ciphertext read buffers for Get (#500). Only the
// ciphertext is pooled: DecryptChunk returns a fresh plaintext slice that the
// caller owns, and the scratch is cleared before reuse.
var chunkScratch = bufpool.New(chunkScratchSize)

// getPooled is the read path Get uses for normal-sized chunks. It reads up to
// length bytes into pooled scratch, accepting a short read at EOF the way
// io.ReadAll did, then decrypts.
func (r *Repo) getPooled(id ID, rc io.Reader, length int) ([]byte, error) {
	buf := chunkScratch.Get()
	// ReadFull writes at most length bytes, so clearing that prefix is
	// enough; clearing the whole 4 MiB scratch for every small chunk cost
	// more than the read.
	defer chunkScratch.PutUsed(buf, length)
	n, err := io.ReadFull(rc, (*buf)[:length])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("dedup: read chunk body: %w", err)
	}
	r.sessionRead.Add(int64(n))
	if n < 1 {
		return nil, errors.New("dedup: chunk too short (missing flags byte)")
	}
	// flags := raw[0] — bit0 reserved for compression; ignored in v1.
	return DecryptChunk(r.master, id, (*buf)[1:n])
}

// ReadAndVerify reads a chunk back and proves it is still the chunk it
// claims to be: the AEAD tag Get checks catches tampering and bit-rot at the
// crypto layer, and recomputing the content ID catches an index entry that points at
// the wrong bytes. It returns the plaintext so callers can account for the
// bytes read.
//
// Both the scheduled deep verify and the immediate post-backup check
// (issue #382) go through here, so there is one definition of what
// "this chunk is intact" means.
func (r *Repo) ReadAndVerify(id ID) ([]byte, error) {
	body, err := r.Get(id)
	if err != nil {
		return nil, err
	}
	if got := r.ChunkID(body); got != id {
		return nil, fmt.Errorf("dedup: chunk id mismatch: want %x got %x", id[:8], got[:8])
	}
	return body, nil
}

// LocateForVerify exposes Index.Locate so the verify path (Task 12) can
// Stat packs without decrypting chunk bodies.
func (r *Repo) LocateForVerify(id ID) (packPath string, offset, length int64, err error) {
	return r.idx.Locate(id)
}

// LocateBatchForVerify resolves pack locations for a set of chunk IDs in
// batched SQLite queries so verify paths avoid per-chunk DB round-trips.
func (r *Repo) LocateBatchForVerify(ctx context.Context, ids []ID) (map[ID]ChunkLocation, error) {
	return r.idx.LocateBatch(ctx, ids)
}

// SessionWrittenChunks returns a copy of the chunk IDs durably flushed to
// storage during this Repo instance's lifetime.
func (r *Repo) SessionWrittenChunks() []ID {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sessionWrittenChunks) == 0 {
		return nil
	}
	out := make([]ID, len(r.sessionWrittenChunks))
	copy(out, r.sessionWrittenChunks)
	return out
}

// Flush forces any pending pack to upload, then surfaces any deferred
// onFlush error (the packer's callback can only signal failure through
// lastFlushErr because Packer.Add / Flush don't propagate callback errors).
func (r *Repo) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.packer.Flush(); err != nil {
		return err
	}
	if r.lastFlushErr != nil {
		e := r.lastFlushErr
		r.lastFlushErr = nil
		return e
	}
	return nil
}

// PutManifest serialises m and stores it as a chunk. Returns the manifest's
// chunk ID — callers persist this as restore_point.manifest_id via
// db.SetRestorePointManifestID. The item argument is informational; the
// canonical name lives inside m.Item.
//
// Manifests at or below ManifestSegmentSize are stored as a single chunk (v1
// layout). Larger manifests are split via the same content-defined chunker
// used for file data, each chunk stored as a normal dedup'd chunk, with a small
// SegmentedManifest envelope stored as the root — keeping every chunk well under
// the packer's safety bound regardless of how many files the item contains, and
// letting near-identical manifests dedup across snapshots. The approach matches
// restic and borg's handling of large metadata.
func (r *Repo) PutManifest(item string, m Manifest) (ID, error) {
	body, err := m.EncodeJSON()
	if err != nil {
		return ID{}, fmt.Errorf("dedup: encode manifest: %w", err)
	}
	if len(body) <= ManifestSegmentSize {
		return r.Put(body)
	}
	chunker, err := NewChunker(r.splitterKey)
	if err != nil {
		return ID{}, fmt.Errorf("dedup: manifest chunker: %w", err)
	}
	var segments []ID
	if err := chunker.Split(bytes.NewReader(body), func(chunk []byte) error {
		segID, err := r.Put(chunk)
		if err != nil {
			return fmt.Errorf("dedup: put manifest segment: %w", err)
		}
		segments = append(segments, segID)
		return nil
	}); err != nil {
		return ID{}, err
	}
	envelope, err := json.Marshal(SegmentedManifest{Type: segmentedManifestType, Segments: segments})
	if err != nil {
		return ID{}, fmt.Errorf("dedup: encode manifest envelope: %w", err)
	}
	return r.Put(envelope)
}

// ErrNotManifest marks a chunk that was read intact but does not decode as a
// manifest. Any other GetManifest error means the chunk could not be read, so
// nothing is known about what it references.
var ErrNotManifest = errors.New("chunk is not a manifest")

// GetManifest fetches and parses a manifest stored via PutManifest. It
// transparently handles both layouts: a v1 single-chunk manifest, and a
// SegmentedManifest envelope whose segments are reassembled before decoding.
func (r *Repo) GetManifest(id ID) (Manifest, error) {
	m, _, err := r.GetManifestWithSegments(id)
	return m, err
}

// GetManifestWithSegments fetches and parses a manifest like GetManifest and
// additionally returns the chunk IDs of any SegmentedManifest segments that
// were reassembled to produce it (nil for a v1 single-chunk manifest).
//
// Callers that track chunk reachability or verify chunk closures (RunGC,
// WalkManifestClosure) must use this so manifest segment chunks are protected
// alongside the root envelope and data chunks.
func (r *Repo) GetManifestWithSegments(id ID) (Manifest, []ID, error) {
	body, err := r.Get(id)
	if err != nil {
		return Manifest{}, nil, err
	}
	if !isSegmentedManifest(body) {
		m, err := DecodeManifest(body)
		if err != nil {
			return Manifest{}, nil, fmt.Errorf("dedup: decode manifest: %w: %w", ErrNotManifest, err)
		}
		return m, nil, nil
	}
	var env SegmentedManifest
	if err := json.Unmarshal(body, &env); err != nil {
		return Manifest{}, nil, fmt.Errorf("dedup: decode manifest envelope: %w: %w", ErrNotManifest, err)
	}
	// PutManifest only segments a manifest too big for one chunk, so an envelope
	// with no segments is file data that happens to look like one.
	if len(env.Segments) == 0 {
		return Manifest{}, nil, fmt.Errorf("dedup: manifest envelope has no segments: %w", ErrNotManifest)
	}
	var buf bytes.Buffer
	for i, segID := range env.Segments {
		seg, err := r.Get(segID)
		if err != nil {
			return Manifest{}, nil, fmt.Errorf("dedup: get manifest segment %d/%d: %w", i+1, len(env.Segments), err)
		}
		buf.Write(seg)
	}
	m, err := DecodeManifest(buf.Bytes())
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("dedup: decode reassembled manifest: %w", err)
	}
	return m, env.Segments, nil
}

// Stats returns a snapshot of dedup metrics for this destination. Cheap;
// safe to call from request handlers.
//
// TotalChunks / TotalPacks / PhysicalBytes / LogicalBytes are read from
// SQL aggregates (db.DedupAggregates) so the values are correct across
// daemon restarts and from any goroutine — not just the one that wrote
// them. WastedBytesEstimate / LastGCAt / LastGCFreedBytes are sourced
// from the latest dedup_gc_runs row (durable across restarts), so these
// fields are visible from any Repo instance — including freshly-opened
// ones on the stats-poll path — not just the instance that ran GC.
func (r *Repo) Stats() Stats {
	out := Stats{}
	if agg, err := r.db.DedupAggregates(r.storageID); err == nil {
		out.TotalChunks = agg.TotalChunks
		out.TotalPacks = agg.TotalPacks
		out.PhysicalBytes = agg.PhysicalBytes
		out.LogicalBytes = agg.LogicalBytes
	}
	if run, found, err := r.db.LatestDedupGCRun(r.storageID); err == nil && found {
		out.WastedBytesEstimate = run.RewritableBytes
		out.LastGCAt = run.CompletedAt
		out.LastGCFreedBytes = run.FreedBytes
	}
	return out
}

// SessionLogicalBytes returns the number of plaintext bytes Put through
// this Repo instance since it was opened. Counts both newly-stored AND
// already-present chunks — so the value reflects the user's
// "would-have-cost-without-dedup" footprint for the current backup pass.
// The runner persists this on restore_points.size_bytes so the API's
// dedup_ratio can compare cumulative logical bytes (sum across snapshots)
// to physical bytes (single shared chunk store).
func (r *Repo) SessionLogicalBytes() int64 {
	r.statsMu.RLock()
	defer r.statsMu.RUnlock()
	return r.stats.LogicalBytes
}

// SessionStats returns what this Repo instance has moved since it was
// opened. UploadedBytes counts only packs that flushed successfully.
func (r *Repo) SessionStats() SessionStats {
	return SessionStats{
		LogicalBytes:    r.SessionLogicalBytes(),
		UploadedBytes:   r.sessionWritten.Load(),
		ReadBytes:       r.sessionRead.Load(),
		DuplicateChunks: r.sessionDuplicates.Load(),
	}
}

// EncryptManifest encrypts manifest plaintext with the repo's master key.
func (r *Repo) EncryptManifest(plaintext []byte) ([]byte, error) {
	return EncryptManifestBlob(r.master, plaintext)
}

// DecryptManifest decrypts manifest ciphertext with the repo's master key.
func (r *Repo) DecryptManifest(ciphertext []byte) ([]byte, error) {
	return DecryptManifestBlob(r.master, ciphertext)
}

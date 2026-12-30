package pbs

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/pbs-plus/pxar/buzhash"
	"github.com/pbs-plus/pxar/datastore"

	"github.com/tinkerologie/vault/internal/bounded"
)

const (
	// maxChunksInFlight bounds the chunks of a session that are in memory. A
	// chunk is 4 MiB on average and 16 MiB at most.
	maxChunksInFlight = 8
	// appendBatch is how many chunks one index update names, as in the official
	// client.
	appendBatch = 1024
	// maxIndexSize bounds a downloaded index: 40 bytes for each 4 MiB of data.
	maxIndexSize = 1 << 30

	manifestName  = "index.json.blob"
	metaSuffix    = ".mpxar.didx"
	payloadSuffix = ".ppxar.didx"
	v1Suffix      = ".pxar.didx"
	blobSuffix    = ".blob"
)

// Backup is a session that writes one snapshot. The snapshot exists only after
// [Backup.Commit]. PBS removes everything else when the session closes.
//
// AddArchive and AddBlob can run at the same time. Commit and Close must come
// after them.
type Backup struct {
	conn  *session
	ref   Ref
	key   *key // nil without encryption
	slots chan struct{}

	mu     sync.Mutex
	chunks map[digest]*chunkState
	names  map[string]bool
	files  []datastore.BackupFileInfo
	added  int   // archives delivered
	active int   // archives and blobs being sent
	broken error // set when an index may still be open on the server
	closed bool
}

// settleTimeout is how long a cancel waits for a request that must be answered.
// It is a variable for the tests.
var settleTimeout = 30 * time.Second

// outlive returns a context that ends settleTimeout after ctx. While ctx is
// live, only the idle limit of the session ends a request.
func outlive(ctx context.Context) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-out.Done():
		case <-time.After(settleTimeout):
			cancel(fmt.Errorf("Proxmox Backup Server did not answer within %s after a cancel", settleTimeout)) //nolint:staticcheck // a name
		}
	})
	return out, func() { stop(); cancel(nil) }
}

type digest = [sha256.Size]byte

// chunkState tells whether PBS has a chunk. err is valid after done closes.
type chunkState struct {
	done chan struct{}
	err  error
}

var chunkKnown = func() *chunkState {
	s := &chunkState{done: make(chan struct{})}
	close(s.done)
	return s
}()

// StartBackup opens a session for a new snapshot. ref.Time must be later than
// the newest snapshot of the group.
//
// ctx covers the start only. Each later call takes its own, so that a caller
// can cancel one archive and still commit the others.
func (c *Client) StartBackup(ctx context.Context, ref Ref) (*Backup, error) {
	if err := ref.check(); err != nil {
		return nil, err
	}
	key, err := c.key()
	if err != nil {
		return nil, err
	}
	conn, err := c.openSession(ctx, "backup", "proxmox-backup-protocol-v1", ref, ErrNamespaceMissing)
	if err != nil {
		return nil, err
	}
	return &Backup{
		conn:   conn,
		ref:    ref,
		key:    key,
		slots:  make(chan struct{}, maxChunksInFlight),
		chunks: map[digest]*chunkState{},
		names:  map[string]bool{manifestName: true},
	}, nil
}

// ArchiveStats describes a delivered archive.
type ArchiveStats struct {
	Size    int64    // before deduplication and compression
	Sent    int64    // chunk bytes sent to PBS
	Skipped []string // sockets, devices and pipes that the source left out
	// Checksum identifies the content, see [Snapshot.ArchiveChecksum].
	Checksum string
}

// begin reserves names and registers a running delivery.
func (b *Backup) begin(names ...string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed:
		return errors.New("the backup session is closed")
	case b.broken != nil:
		return b.broken
	}
	for _, n := range names {
		if !safeID.MatchString(n) {
			return fmt.Errorf("%q is not a valid name in a PBS snapshot", n)
		}
		if b.names[n] {
			return fmt.Errorf("the snapshot already has a file named %q", n)
		}
	}
	for _, n := range names {
		b.names[n] = true
	}
	b.active++
	return nil
}

func (b *Backup) end() {
	b.mu.Lock()
	b.active--
	b.mu.Unlock()
}

// AddArchive delivers one folder tree as a PXAR v2 archive. The name may hold
// letters, digits, dots, underscores and hyphens.
//
// When src fails or ctx is cancelled, the archive is left out of the snapshot
// and the session stays usable. The name stays taken.
func (b *Backup) AddArchive(ctx context.Context, name string, src Tree) (ArchiveStats, error) {
	metaName, payloadName := name+metaSuffix, name+payloadSuffix
	if err := b.begin(metaName, payloadName); err != nil {
		return ArchiveStats{}, err
	}
	defer b.end()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	meta, err := b.openIndex(ctx, cancel, metaName)
	if err != nil {
		return ArchiveStats{}, err
	}
	payload, err := b.openIndex(ctx, cancel, payloadName)
	if err != nil {
		cancel(err)
		_ = meta.close(false)
		return ArchiveStats{}, err
	}

	w := &TreeWriter{meta: meta, payload: payload}
	err = src(ctx, w)
	if err == nil {
		err = w.finish()
	}
	if err != nil {
		// A failed chunk cancels ctx, and is the reason that the source failed.
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		cancel(err)
	}
	complete := err == nil
	metaErr, payloadErr := meta.close(complete), payload.close(complete)
	if err = cmp.Or(err, metaErr, payloadErr); err != nil {
		return ArchiveStats{}, fmt.Errorf("archive %s: %w", name, err)
	}

	metaInfo, payloadInfo := meta.info(), payload.info()
	b.mu.Lock()
	b.files = append(b.files, metaInfo, payloadInfo)
	b.added++
	b.mu.Unlock()
	return ArchiveStats{
		Size: meta.size + payload.size, Sent: meta.sent + payload.sent, Skipped: w.skipped,
		Checksum: joinChecksums(metaInfo.CSum, payloadInfo.CSum),
	}, nil
}

// AddBlob stores one small file, up to 128 MiB, for [Snapshot.ReadBlob].
func (b *Backup) AddBlob(ctx context.Context, name string, data []byte) error {
	if err := b.begin(name + blobSuffix); err != nil {
		return err
	}
	defer b.end()
	info, err := b.putBlob(ctx, name+blobSuffix, data, b.key)
	if err != nil {
		return fmt.Errorf("file %s: %w", name, err)
	}
	b.mu.Lock()
	b.files = append(b.files, info)
	b.mu.Unlock()
	return nil
}

func (b *Backup) putBlob(ctx context.Context, file string, data []byte, k *key) (datastore.BackupFileInfo, error) {
	raw, err := k.encode(nil, data)
	if err != nil {
		return datastore.BackupFileInfo{}, err
	}
	q := url.Values{"file-name": {file}, "encoded-size": {strconv.Itoa(len(raw))}}
	if err := b.conn.post(ctx, http.MethodPost, "blob", q, raw, "application/octet-stream", nil); err != nil {
		return datastore.BackupFileInfo{}, err
	}
	return b.fileInfo(file, int64(len(raw)), sha256.Sum256(raw)), nil
}

func (b *Backup) fileInfo(name string, size int64, sum digest) datastore.BackupFileInfo {
	return datastore.BackupFileInfo{
		Filename:  name,
		CryptMode: string(b.key.mode()),
		CSum:      hex.EncodeToString(sum[:]),
		Size:      uint64(size),
	}
}

// Commit makes the snapshot visible with everything that was delivered, and
// closes the session. It returns ErrNoArchive when no archive was delivered.
// After any error the snapshot does not exist, except after ErrCommitUnclear:
// then [Client.Committed] can tell.
func (b *Backup) Commit(ctx context.Context) error {
	defer b.Close()
	b.mu.Lock()
	var err error
	switch {
	case b.closed:
		err = errors.New("the backup session is closed")
	case b.active > 0:
		err = errors.New("an archive is still being delivered")
	case b.broken != nil:
		err = b.broken
	case b.added == 0:
		err = ErrNoArchive
	}
	manifest := datastore.Manifest{
		BackupType:  cmp.Or(b.ref.Type, "host"),
		BackupID:    b.ref.ID,
		BackupTime:  b.ref.Time,
		Files:       b.files,
		Unprotected: json.RawMessage("{}"),
	}
	b.mu.Unlock()
	if err != nil {
		return err
	}
	if b.key != nil {
		if err := datastore.SignManifest(&manifest, b.key.crypt); err != nil {
			return fmt.Errorf("signing the PBS manifest: %w", err)
		}
	}
	raw, err := manifest.Marshal()
	if err != nil {
		return fmt.Errorf("encoding the PBS manifest: %w", err)
	}
	if err := bounded.CheckJSON(raw, maxIndexValues); err != nil || len(raw) > maxIndex {
		return errors.New("the backup has too many items for one snapshot: use more than one Job") // nobody could read it
	}
	// PBS reads the manifest, so it is signed but never encrypted.
	if _, err := b.putBlob(ctx, manifestName, raw, nil); err != nil {
		return fmt.Errorf("storing the PBS manifest: %w", err)
	}
	if err := b.conn.post(ctx, http.MethodPost, "finish", nil, nil, "", nil); err != nil {
		if refused := (*ServerError)(nil); !errors.As(err, &refused) {
			err = fmt.Errorf("%w: %w", ErrCommitUnclear, err)
		}
		return fmt.Errorf("committing the snapshot: %w", err)
	}
	return nil
}

// Committed reports whether the snapshot of a backup session exists, after a
// Commit that ended with ErrCommitUnclear. It asks until the server has ended
// that session, or ctx ends: PBS refuses to open a snapshot whose session runs,
// and removes it when that session ends without a commit.
func (c *Client) Committed(ctx context.Context, ref Ref) (bool, error) {
	for {
		s, err := c.OpenSnapshot(ctx, ref)
		if err == nil {
			s.Close()
			return true, nil
		}
		if errors.Is(err, ErrSnapshotMissing) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(time.Second):
		}
	}
}

// Close ends the session. Without a Commit, PBS removes the snapshot. It is
// safe to call Close more than once.
func (b *Backup) Close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.conn.close()
}

// indexWriter cuts a stream into chunks, sends the ones PBS lacks, and lists
// all of them in a dynamic index on the server.
//
// Write cuts. One goroutine for each chunk hashes, compresses and sends it.
// record appends the chunks to the index in stream order, because PBS accepts
// only chunks that it already has.
type indexWriter struct {
	b      *Backup
	ctx    context.Context // ends with the archive
	cancel context.CancelCauseFunc
	name   string
	wid    uint64

	scan *buzhash.Scanner
	buf  *[]byte
	jobs chan *chunkJob
	done chan struct{} // closed when record has returned

	// Owned by record until done closes.
	digests []string // chunks that the server's index does not list yet
	offsets []int64
	count   int // chunks that it does list
	size    int64
	sent    int64
	csum    hash.Hash
	lost    bool // an update failed, so the server's state is unknown
	err     error
}

type chunkJob struct {
	digest digest
	size   int
	sent   int
	err    error
	done   chan struct{}
}

// Buffers of up to 16 MiB. The HTTP client can still hold the body of a request
// for a moment after its answer, so an encoded chunk never becomes a buffer for
// readable data.
var (
	plainBuffers   = sync.Pool{New: func() any { return new([]byte) }}
	encodedBuffers = sync.Pool{New: func() any { return new([]byte) }}
)

func emptyBuffer(from *sync.Pool) *[]byte {
	buf := from.Get().(*[]byte)
	*buf = (*buf)[:0]
	return buf
}

func (b *Backup) openIndex(ctx context.Context, cancel context.CancelCauseFunc, file string) (*indexWriter, error) {
	if err := b.loadPrevious(ctx, file); err != nil {
		return nil, err
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	w := &indexWriter{
		b: b, ctx: ctx, cancel: cancel, name: file,
		scan: buzhash.NewScanner(buzhash.DefaultConfig()),
		buf:  emptyBuffer(&plainBuffers),
		jobs: make(chan *chunkJob, appendBatch),
		done: make(chan struct{}),
		csum: sha256.New(),
	}
	// A cancelled request could leave an index open that Vault does not know.
	err := b.settle(ctx, http.MethodPost, "dynamic_index", url.Values{"archive-name": {file}}, nil, &w.wid)
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", file, err)
	}
	go w.record()
	return w, nil
}

// settle sends a request that changes an index. A cancel does not stop it,
// because Vault must know the state of each index to commit the session. When
// no answer comes, the session is lost, and later calls fail at once.
func (b *Backup) settle(ctx context.Context, method, path string, q url.Values, body []byte, out any) error {
	if err := b.failure(); err != nil {
		return err
	}
	ctx, stop := outlive(ctx)
	defer stop()
	contentType := ""
	if body != nil {
		contentType = jsonContent
	}
	err := b.conn.post(ctx, method, path, q, body, contentType, out)
	if refused := (*ServerError)(nil); err != nil && !errors.As(err, &refused) {
		b.fail(err)
	}
	return err
}

// fail marks a session that cannot be committed any more.
func (b *Backup) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.broken == nil {
		b.broken = fmt.Errorf("the backup session is no longer usable: %w", err)
	}
}

// failure returns the reason that the session is lost, if it is.
func (b *Backup) failure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.broken
}

// loadPrevious learns which chunks the previous snapshot has in this file. The
// request also makes PBS accept those chunks in this session, so it is needed
// for every file. A snapshot without the file is normal.
func (b *Backup) loadPrevious(ctx context.Context, file string) error {
	raw, err := b.conn.get(ctx, "previous", url.Values{"archive-name": {file}}, maxIndexSize, nil)
	if err != nil {
		if refused := (*ServerError)(nil); errors.As(err, &refused) {
			return nil
		}
		return fmt.Errorf("reading the previous %s: %w", file, err)
	}
	idx, err := datastore.ParseDynamicIndex(raw)
	if err != nil {
		return nil // Vault then sends every chunk.
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range idx.Count() {
		if d, _ := idx.IndexDigest(i); b.chunks[d] == nil {
			b.chunks[d] = chunkKnown
		}
	}
	return nil
}

// Write implements io.Writer for the PXAR encoder.
func (w *indexWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		cut := w.scan.Scan(p)
		if cut == 0 {
			*w.buf = append(*w.buf, p...)
			break
		}
		*w.buf = append(*w.buf, p[:cut]...)
		p = p[cut:]
		if err := w.emit(); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// emit hands the collected chunk over, and waits while too many are in flight.
func (w *indexWriter) emit() error {
	select {
	case w.b.slots <- struct{}{}:
	case <-w.ctx.Done():
		return context.Cause(w.ctx)
	}
	job := &chunkJob{size: len(*w.buf), done: make(chan struct{})}
	raw := w.buf
	w.buf = emptyBuffer(&plainBuffers)
	go func() {
		defer close(job.done)
		defer func() { <-w.b.slots }()
		defer plainBuffers.Put(raw)
		if job.err = w.deliver(job, *raw); job.err != nil {
			w.cancel(job.err)
		}
	}()
	w.jobs <- job // record always drains it
	return nil
}

// deliver makes sure that PBS has the chunk.
func (w *indexWriter) deliver(job *chunkJob, raw []byte) error {
	job.digest = w.b.key.digest(raw)
	for {
		w.b.mu.Lock()
		state := w.b.chunks[job.digest]
		if state == nil {
			state = &chunkState{done: make(chan struct{})}
			w.b.chunks[job.digest] = state
			w.b.mu.Unlock()
			state.err = w.send(job, raw)
			w.b.mu.Lock()
			if state.err == nil {
				w.b.chunks[job.digest] = chunkKnown
			} else {
				delete(w.b.chunks, job.digest)
			}
			w.b.mu.Unlock()
			close(state.done)
			return state.err
		}
		w.b.mu.Unlock()
		// Another archive may be sending the same chunk. When that fails, for
		// example because it was cancelled, this one sends it.
		select {
		case <-state.done:
			if state.err == nil {
				return nil
			}
		case <-w.ctx.Done():
			return context.Cause(w.ctx)
		}
	}
}

// send uploads one chunk.
func (w *indexWriter) send(job *chunkJob, raw []byte) error {
	buf := emptyBuffer(&encodedBuffers)
	defer encodedBuffers.Put(buf)
	blob, err := w.b.key.encode(*buf, raw)
	if err != nil {
		return err
	}
	*buf = blob
	q := url.Values{
		"wid":          {strconv.FormatUint(w.wid, 10)},
		"digest":       {hex.EncodeToString(job.digest[:])},
		"size":         {strconv.Itoa(len(raw))},
		"encoded-size": {strconv.Itoa(len(blob))},
	}
	if err := w.b.conn.post(w.ctx, http.MethodPost, "dynamic_chunk", q, blob, "application/octet-stream", nil); err != nil {
		return err
	}
	job.sent = len(blob)
	return nil
}

// record appends finished chunks to the index until jobs closes.
func (w *indexWriter) record() {
	defer close(w.done)
	for job := range w.jobs {
		<-job.done
		if w.err = cmp.Or(w.err, job.err); w.err != nil {
			continue
		}
		w.list(job)
		if len(w.digests) == appendBatch {
			w.flush()
		}
	}
	// Also after a failure: close must report exactly what the index lists.
	w.flush()
}

// list adds one delivered chunk to the next update.
func (w *indexWriter) list(job *chunkJob) {
	// PBS wants the start of each chunk here, but its checksum covers the end.
	w.digests = append(w.digests, hex.EncodeToString(job.digest[:]))
	w.offsets = append(w.offsets, w.size)
	w.size += int64(job.size)
	w.sent += int64(job.sent)
	var entry [8 + sha256.Size]byte
	binary.LittleEndian.PutUint64(entry[:], uint64(w.size))
	copy(entry[8:], job.digest[:])
	w.csum.Write(entry[:])
}

// flush sends the update, also after a cancel.
func (w *indexWriter) flush() {
	if len(w.digests) == 0 || w.lost {
		return
	}
	body, err := json.Marshal(map[string]any{"wid": w.wid, "digest-list": w.digests, "offset-list": w.offsets})
	if err == nil {
		err = w.b.settle(w.ctx, http.MethodPut, "dynamic_index", nil, body, nil)
	}
	if err != nil {
		w.lost = true
		w.err = cmp.Or(w.err, fmt.Errorf("updating %s: %w", w.name, err))
		w.cancel(w.err)
		return
	}
	w.count += len(w.digests)
	w.digests, w.offsets = w.digests[:0], w.offsets[:0]
}

// close ends the index. PBS refuses to commit a session with an open index, so
// an incomplete one is closed too, with the chunks that it has.
func (w *indexWriter) close(complete bool) error {
	var err error
	if complete && len(*w.buf) > 0 {
		err = w.emit()
	}
	close(w.jobs)
	<-w.done
	plainBuffers.Put(w.buf)
	if w.count == 0 && w.b.failure() == nil {
		// PBS does not close an index without chunks either. The archive has
		// failed, so any chunk will do.
		ctx, stop := outlive(w.ctx)
		defer stop()
		w.ctx = ctx
		job := &chunkJob{size: 1}
		if fillErr := w.deliver(job, []byte{0}); fillErr == nil {
			w.list(job)
			w.flush()
		} else {
			w.b.fail(fillErr)
		}
	}
	q := url.Values{
		"wid":         {strconv.FormatUint(w.wid, 10)},
		"chunk-count": {strconv.Itoa(w.count)},
		"size":        {strconv.FormatInt(w.size, 10)},
		"csum":        {hex.EncodeToString(w.csum.Sum(nil))},
	}
	closeErr := w.b.settle(w.ctx, http.MethodPost, "dynamic_close", q, nil, nil)
	if closeErr != nil {
		closeErr = fmt.Errorf("closing %s: %w", w.name, closeErr)
		w.b.fail(closeErr)
	}
	return cmp.Or(err, w.err, closeErr)
}

func (w *indexWriter) info() datastore.BackupFileInfo {
	return w.b.fileInfo(w.name, w.size, digest(w.csum.Sum(nil)))
}

package pbs

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"

	pxar "github.com/pbs-plus/pxar"
	"github.com/pbs-plus/pxar/datastore"
	"github.com/pbs-plus/pxar/decoder"
	"github.com/pbs-plus/pxar/format"

	"github.com/tinkerologie/vault/internal/bounded"
)

// The limits of index.json, which can come from anybody who may write to the
// datastore. A snapshot of 5,000 items stays below them.
const (
	maxIndex       = 4 << 20
	maxIndexValues = 100_000
)

// maxChunk is the largest chunk that PBS accepts.
const maxChunk = 16 << 20

// maxPath bounds a path in an archive. Linux programs open paths up to 4096 bytes.
// Folders nested without end would make each path longer than the one before.
const maxPath = 64 << 10

// source is where the files of a snapshot come from: a reader session, or the
// REST API for Look.
type source interface {
	get(ctx context.Context, path string, query url.Values, limit int64, missing error) ([]byte, error)
	close()
}

// Snapshot is a session that reads one snapshot. It is safe for concurrent use.
type Snapshot struct {
	conn  source
	files map[string]datastore.BackupFileInfo
	key   *key // set only when it has verified the signature
}

// OpenSnapshot opens a snapshot for reading. ctx covers the start only.
//
// With a keyfile it verifies the signature of an encrypted or signed snapshot.
// Everything that is read later is then checked against what was signed. An
// unencrypted snapshot opens too: a caller that expects encryption must compare
// [Snapshot.KeyFingerprint], because the server can swap a snapshot for one.
func (c *Client) OpenSnapshot(ctx context.Context, ref Ref) (*Snapshot, error) {
	if err := ref.check(); err != nil {
		return nil, err
	}
	key, err := c.key()
	if err != nil {
		return nil, err
	}
	conn, err := c.openSession(ctx, "reader", "proxmox-backup-reader-protocol-v1", ref, ErrSnapshotMissing)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{conn: conn}
	if err := s.loadManifest(ctx, ref, key); err != nil {
		s.Close()
		return nil, fmt.Errorf("reading the PBS manifest: %w", err)
	}
	return s, nil
}

func (s *Snapshot) loadManifest(ctx context.Context, ref Ref, k *key) error {
	raw, err := s.download(ctx, manifestName, maxIndex+datastore.EncryptedBlobHeaderSize)
	if err != nil {
		return err
	}
	data, err := (*key)(nil).decode(raw, maxIndex)
	if err != nil {
		return err
	}
	if err := bounded.CheckJSON(data, maxIndexValues); err != nil {
		return err
	}
	manifest, err := datastore.UnmarshalManifest(data)
	if err != nil {
		return err
	}
	encrypted := slices.ContainsFunc(manifest.Files, isEncrypted)
	switch {
	case k == nil && encrypted:
		return &KeyError{Needed: keyHint(manifest)}
	case k != nil && (encrypted || manifest.Signature != ""):
		if manifest, err = verify(data, manifest, ref, k); err != nil {
			return err
		}
		s.key = k
	}
	s.files = make(map[string]datastore.BackupFileInfo, len(manifest.Files))
	for _, f := range manifest.Files {
		s.files[f.Filename] = f
	}
	return nil
}

// verify returns the signed part of a manifest. claimed is the same manifest
// without a check.
func verify(data []byte, claimed *datastore.Manifest, ref Ref, k *key) (*datastore.Manifest, error) {
	signed, err := datastore.VerifyManifest(data, k.crypt)
	if err != nil {
		if hint := keyHint(claimed); hint != "" && hint != k.fingerprint {
			return nil, &KeyError{Needed: hint, Have: k.fingerprint}
		}
		return nil, fmt.Errorf("%w: %w", ErrTampered, err)
	}
	// Another snapshot of the same key has a valid signature too.
	if signed.BackupType != cmp.Or(ref.Type, "host") || signed.BackupID != ref.ID || signed.BackupTime != ref.Time {
		return nil, fmt.Errorf("%w: its signature is for the snapshot %s", ErrTampered,
			Ref{Group: Group{Type: signed.BackupType, ID: signed.BackupID}, Time: signed.BackupTime})
	}
	return signed, nil
}

// keyHint returns the key fingerprint that a manifest names without protection.
func keyHint(m *datastore.Manifest) string {
	var info datastore.UnprotectedInfo
	_ = json.Unmarshal(m.Unprotected, &info)
	return normalFingerprint(info.KeyFingerprint)
}

func isEncrypted(f datastore.BackupFileInfo) bool {
	return f.CryptMode == string(datastore.CryptModeEncrypt)
}

// escrowBlob is the key itself, for the owner of an RSA master key. The official
// client adds it. It is encrypted in its own way.
const escrowBlob = "rsa-encrypted.key" + blobSuffix

// KeyFingerprint returns the fingerprint of the key that encrypted every file
// and signed the snapshot. It is empty when that is not proved.
func (s *Snapshot) KeyFingerprint() string {
	if s.key == nil {
		return ""
	}
	for name, f := range s.files {
		if !isEncrypted(f) && name != escrowBlob {
			return ""
		}
	}
	return s.key.fingerprint
}

// Close ends the session. It is safe to call it more than once.
func (s *Snapshot) Close() { s.conn.close() }

// Archives lists the names of the PXAR archives, sorted.
func (s *Snapshot) Archives() []string {
	var names []string
	for file := range s.files {
		for _, suffix := range []string{metaSuffix, v1Suffix} {
			if name, ok := strings.CutSuffix(file, suffix); ok {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// download fetches one file. For an index, PBS then also allows its chunks.
func (s *Snapshot) download(ctx context.Context, file string, limit int64) ([]byte, error) {
	return s.conn.get(ctx, "download", url.Values{"file-name": {file}}, limit, errFileMissing)
}

// lookup finds a file in the manifest, and the key for its content. The key is
// nil when the manifest says that the file is not encrypted.
func (s *Snapshot) lookup(file string) (info datastore.BackupFileInfo, k *key, err error) {
	info, ok := s.files[file]
	switch {
	case !ok:
		return info, nil, fmt.Errorf("%s: %w", file, errFileMissing)
	case !isEncrypted(info):
		return info, nil, nil
	case s.key == nil: // loadManifest has refused it already
		return info, nil, fmt.Errorf("%s: %w", file, ErrEncrypted)
	}
	return info, s.key, nil
}

// ReadBlob returns a file that was stored with [Backup.AddBlob]. A missing file
// is fs.ErrNotExist, and one that holds more than max bytes is [bounded.ErrTooLarge].
func (s *Snapshot) ReadBlob(ctx context.Context, name string, max int) ([]byte, error) {
	info, k, err := s.lookup(name + blobSuffix)
	if err != nil {
		return nil, err
	}
	raw, err := s.download(ctx, info.Filename, int64(max)+datastore.EncryptedBlobHeaderSize)
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != info.CSum {
		return nil, fmt.Errorf("%w: %s does not match the PBS manifest", ErrDamaged, info.Filename)
	}
	data, err := k.decode(raw, max)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrDamaged, info.Filename, err)
	}
	return data, nil
}

// index lists the chunks of a stream. key opens them.
type index struct {
	*datastore.DynamicIndexReader
	key *key
}

// openIndex downloads an index and checks it against the manifest.
func (s *Snapshot) openIndex(ctx context.Context, file string) (*index, error) {
	info, k, err := s.lookup(file)
	if err != nil {
		return nil, err
	}
	raw, err := s.download(ctx, file, maxIndexSize)
	if err != nil {
		return nil, err
	}
	idx, err := datastore.ParseDynamicIndex(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if sum, size := idx.ComputeCsum(); size != info.Size || hex.EncodeToString(sum[:]) != info.CSum || size > math.MaxInt64 {
		return nil, fmt.Errorf("%s does not match the PBS manifest", file)
	}
	for i := range idx.Count() {
		if c, _ := idx.ChunkInfo(i); c.End <= c.Start || c.End-c.Start > maxChunk {
			return nil, fmt.Errorf("%s is damaged", file)
		}
	}
	return &index{idx, k}, nil
}

// Archive is one folder tree in a snapshot.
type Archive struct {
	s *Snapshot
	// main holds the entries. In PXAR v1 it also holds the file contents. In v2
	// they are in payload, which is the name of another index.
	main    *index
	payload string

	mu           sync.Mutex
	payloadIndex *index // once it is needed
}

// OpenArchive finds a PXAR archive of version 2 or 1. A missing archive is
// fs.ErrNotExist. The archive is valid until the snapshot closes.
func (s *Snapshot) OpenArchive(ctx context.Context, name string) (*Archive, error) {
	a := &Archive{s: s}
	var err error
	if _, v2 := s.files[name+metaSuffix]; !v2 {
		a.main, err = s.openIndex(ctx, name+v1Suffix)
		return a, err
	}
	if a.main, err = s.openIndex(ctx, name+metaSuffix); err != nil {
		return nil, err
	}
	a.payload = name + payloadSuffix
	if _, _, err := s.lookup(a.payload); err != nil {
		return nil, err
	}
	return a, nil
}

// ArchiveFile is one of the files in a snapshot that make up an archive.
type ArchiveFile struct {
	Name     string
	Size     int64
	Checksum string // SHA-256 that covers the content, in hexadecimal digits
}

// ArchiveFiles returns the files of an archive, as the PBS manifest lists them.
// Two archives with equal files have the same content. It downloads nothing. A
// missing archive is fs.ErrNotExist.
func (s *Snapshot) ArchiveFiles(name string) ([]ArchiveFile, error) {
	parts := []string{name + v1Suffix}
	if _, v2 := s.files[name+metaSuffix]; v2 {
		parts = []string{name + metaSuffix, name + payloadSuffix}
	}
	files := make([]ArchiveFile, len(parts))
	for i, part := range parts {
		info, _, err := s.lookup(part)
		if err != nil {
			return nil, err
		}
		files[i] = ArchiveFile{Name: part, Size: int64(min(info.Size, math.MaxInt64)), Checksum: info.CSum} // #nosec G115 -- bounded by min
	}
	return files, nil
}

// joinChecksums names the content of an archive by the checksums of its indexes.
// An index lists the digest of every chunk, and both are checked on reading.
func joinChecksums(sums ...string) string { return strings.Join(sums, "+") }

// ArchiveChecksum returns what [ArchiveStats].Checksum was when the archive was
// stored. Only the same content has the same checksum.
func (s *Snapshot) ArchiveChecksum(name string) (string, error) {
	files, err := s.ArchiveFiles(name)
	if err != nil {
		return "", err
	}
	sums := make([]string, len(files))
	for i, f := range files {
		sums[i] = f.Checksum
	}
	return joinChecksums(sums...), nil
}

// contents opens the stream with the file contents of a v2 archive.
func (a *Archive) contents(ctx context.Context) (*chunkReader, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.payloadIndex == nil {
		idx, err := a.s.openIndex(ctx, a.payload)
		if err != nil {
			return nil, err
		}
		a.payloadIndex = idx
	}
	return newChunkReader(ctx, a.s, a.payloadIndex), nil
}

// Walk calls fn for each entry: the root first, and each folder before its
// contents. content is nil except for regular files, and is valid only during
// the call. In a v2 archive, content that fn does not read is not downloaded.
//
// Paths and hard link targets are safe to join to a folder. Symbolic link
// targets are not checked.
func (a *Archive) Walk(ctx context.Context, fn func(e Entry, content io.Reader) error) error {
	return a.walk(ctx, false, fn)
}

// WalkSome is Walk for a caller that reads few of the files or none. It does not
// download contents beyond the end of a file that fn reads.
func (a *Archive) WalkSome(ctx context.Context, fn func(e Entry, content io.Reader) error) error {
	return a.walk(ctx, true, fn)
}

func (a *Archive) walk(ctx context.Context, some bool, fn func(e Entry, content io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	main := newChunkReader(ctx, a.s, a.main)
	dec := decoder.NewDecoder(bufio.NewReaderSize(io.NewSectionReader(main, 0, main.size()), 64<<10), nil)
	payload := &payloadStream{open: func() (*chunkReader, error) { return a.contents(ctx) }, some: some}
	for {
		raw, err := dec.Next()
		if err == io.EOF { //nolint:errorlint // only the end of the root folder gives it unwrapped; a cut stream does not
			return nil
		}
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil {
			return fmt.Errorf("reading the archive: %w", err)
		}
		if raw.Kind == pxar.KindVersion || raw.Kind == pxar.KindPrelude {
			continue
		}
		e, err := entryFrom(raw)
		if err != nil {
			return err
		}
		var content io.Reader
		if raw.Kind == pxar.KindFile {
			inline := dec.Contents()
			switch {
			case inline != nil:
				content = &exactReader{r: inline, left: e.Size}
			case a.payload == "":
				return fmt.Errorf("the archive has no content for %q", e.Path)
			default:
				content = &exactReader{r: &payloadFile{stream: payload, at: raw.PayloadOffset, size: raw.FileSize}, left: e.Size}
			}
		}
		if err := fn(e, content); err != nil {
			return err
		}
	}
}

func entryFrom(raw *pxar.Entry) (Entry, error) {
	if len(raw.Path) > maxPath {
		return Entry{}, fmt.Errorf("the archive has a path of more than %d bytes", maxPath)
	}
	e := Entry{Path: strings.TrimPrefix(raw.Path, "/")}
	if e.Path == "" {
		e.Path = "."
	}
	if err := checkPath(e.Path); err != nil {
		return e, err
	}
	if raw.Kind == pxar.KindHardlink {
		e.HardLink = true
		e.LinkTarget = strings.TrimPrefix(raw.LinkTarget, "/")
		return e, checkPath(e.LinkTarget)
	}
	st := raw.Metadata.Stat
	e.UID, e.GID, e.ModTime = st.UID, st.GID, st.Mtime.Time()
	e.Mode = fs.FileMode(st.Mode & 0o777)
	for _, b := range specialBits {
		if st.Mode&b.unix != 0 {
			e.Mode |= b.mode
		}
	}
	switch raw.Kind {
	case pxar.KindFile:
		if raw.FileSize > math.MaxInt64 {
			return e, fmt.Errorf("%q has an impossible size", e.Path)
		}
		e.Size = int64(raw.FileSize)
	case pxar.KindDirectory:
		e.Mode |= fs.ModeDir
	case pxar.KindSymlink:
		e.Mode |= fs.ModeSymlink
		e.LinkTarget = raw.LinkTarget
	case pxar.KindFIFO:
		e.Mode |= fs.ModeNamedPipe
	case pxar.KindSocket:
		e.Mode |= fs.ModeSocket
	default:
		e.Mode |= fs.ModeDevice
	}
	return e, nil
}

// exactReader fails when a file ends early.
type exactReader struct {
	r    io.Reader
	left int64
}

func (x *exactReader) Read(p []byte) (int, error) {
	if x.left == 0 {
		return 0, io.EOF
	}
	n, err := x.r.Read(p[:min(int64(len(p)), x.left)])
	x.left -= int64(n)
	if errors.Is(err, io.EOF) {
		if err = nil; x.left > 0 && n == 0 {
			err = io.ErrUnexpectedEOF
		}
	}
	return n, err
}

// payloadStream is the v2 payload stream of one walk. Nothing of it is
// downloaded before the first read.
type payloadStream struct {
	open func() (*chunkReader, error)
	src  *chunkReader
	some bool // see WalkSome
}

// payloadFile reads one file from a v2 payload stream, on the first Read.
type payloadFile struct {
	stream   *payloadStream
	at, size uint64
	r        io.Reader
}

func (f *payloadFile) Read(p []byte) (int, error) {
	if f.r == nil {
		if f.stream.src == nil {
			src, err := f.stream.open()
			if err != nil {
				return 0, err
			}
			f.stream.src = src
		}
		src := f.stream.src
		var head [format.HeaderSize]byte
		total := uint64(src.size())
		if f.at > total || total-f.at < format.HeaderSize || total-f.at-format.HeaderSize < f.size {
			return 0, errors.New("the archive points past the end of its contents")
		}
		if f.stream.some {
			src.stopAfter(f.at + format.HeaderSize + f.size - 1)
		}
		if _, err := src.ReadAt(head[:], int64(f.at)); err != nil {
			return 0, err
		}
		h := format.Header{Type: binary.LittleEndian.Uint64(head[:8]), Size: binary.LittleEndian.Uint64(head[8:])}
		if h.Type != format.PXARPayload || h.ContentSize() != f.size {
			return 0, errors.New("the archive contents do not match its entries")
		}
		f.r = io.NewSectionReader(src, int64(f.at)+format.HeaderSize, int64(f.size))
	}
	return f.r.Read(p)
}

// readAhead is how many chunks a sequential read fetches in advance.
const readAhead = 2

// chunkReader reads a stream that is stored as chunks. It keeps only the
// chunks around the last read. It lives as long as one operation, whose
// context it uses.
type chunkReader struct {
	ctx context.Context
	s   *Snapshot
	idx *index

	mu     sync.Mutex
	last   int
	end    int             // no read ahead from this chunk on
	recent []*fetchedChunk // most recently used last
}

type fetchedChunk struct {
	index int
	done  chan struct{}
	data  []byte
	err   error
}

func newChunkReader(ctx context.Context, s *Snapshot, idx *index) *chunkReader {
	return &chunkReader{ctx: ctx, s: s, idx: idx, last: -1, end: idx.Count()}
}

// stopAfter ends the read ahead with the chunk that holds the byte at off.
func (r *chunkReader) stopAfter(off uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end = r.idx.Count()
	if i, ok := r.idx.ChunkFromOffset(off); ok {
		r.end = i + 1
	}
}

func (r *chunkReader) size() int64 { return int64(r.idx.IndexBytes()) }

// ReadAt implements io.ReaderAt.
func (r *chunkReader) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		i, ok := r.idx.ChunkFromOffset(uint64(off) + uint64(n))
		if !ok {
			return n, io.EOF
		}
		data, err := r.chunk(i)
		if err != nil {
			return n, err
		}
		c, _ := r.idx.ChunkInfo(i)
		n += copy(p[n:], data[uint64(off)+uint64(n)-c.Start:])
	}
	return n, nil
}

func (r *chunkReader) chunk(i int) ([]byte, error) {
	r.mu.Lock()
	want := r.use(i)
	if i == r.last+1 || i == r.last {
		for next := i + 1; next <= i+readAhead && next < r.end; next++ {
			r.use(next)
		}
	}
	r.last = i
	if extra := len(r.recent) - (readAhead + 2); extra > 0 {
		r.recent = slices.Delete(r.recent, 0, extra)
	}
	r.mu.Unlock()
	<-want.done
	return want.data, want.err
}

// use returns a chunk and starts its download when needed. The caller holds mu.
func (r *chunkReader) use(i int) *fetchedChunk {
	at := slices.IndexFunc(r.recent, func(c *fetchedChunk) bool { return c.index == i })
	if at >= 0 {
		c := r.recent[at]
		r.recent = append(slices.Delete(r.recent, at, at+1), c)
		return c
	}
	c := &fetchedChunk{index: i, done: make(chan struct{})}
	r.recent = append(r.recent, c)
	go func() {
		defer close(c.done)
		// A panic here would end the daemon, and the content is untrusted.
		defer func() {
			if rec := recover(); rec != nil {
				c.data, c.err = nil, fmt.Errorf("reading a chunk crashed: %v", rec)
			}
		}()
		info, _ := r.idx.ChunkInfo(i)
		c.data, c.err = r.s.fetchChunk(r.ctx, info, r.idx.key)
	}()
	return c
}

// fetchChunk downloads one chunk and proves that it is the right one.
func (s *Snapshot) fetchChunk(ctx context.Context, info datastore.ChunkInfo, k *key) ([]byte, error) {
	name := hex.EncodeToString(info.Digest[:])
	raw, err := s.conn.get(ctx, "chunk", url.Values{"digest": {name}}, maxChunk+datastore.EncryptedBlobHeaderSize, nil)
	if err != nil {
		return nil, fmt.Errorf("chunk %s: %w", name, err)
	}
	data, err := k.decodeChunk(raw, int(info.End-info.Start)) // openIndex has checked the size
	if err != nil {
		return nil, fmt.Errorf("chunk %s: %w", name, err)
	}
	if k.digest(data) != info.Digest {
		return nil, fmt.Errorf("chunk %s is damaged", name)
	}
	return data, nil
}

// Extract restores the tree into dir, which must be empty or not exist yet. It
// restores modes and times, and owners when Vault runs as root. It returns the
// paths of sockets, devices and pipes, which it leaves out.
//
// Nothing is written outside dir: every item is created new, below an opened
// root folder, so a link in the archive is never followed.
func (a *Archive) Extract(ctx context.Context, dir string) (skipped []string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the folder: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening the folder: %w", err)
	}
	defer root.Close()
	if list, err := fs.ReadDir(root.FS(), "."); err != nil {
		return nil, fmt.Errorf("listing the folder: %w", err)
	} else if len(list) > 0 {
		return nil, fmt.Errorf("the folder %s is not empty", dir)
	}

	var folders []Entry
	err = a.Walk(ctx, func(e Entry, content io.Reader) error {
		switch {
		case e.HardLink:
			target, err := root.Lstat(e.LinkTarget)
			if err != nil {
				return fmt.Errorf("linking %q: %w", e.Path, err)
			}
			if !target.Mode().IsRegular() {
				return fmt.Errorf("the target of hard link %q is not a file", e.Path)
			}
			return root.Link(e.LinkTarget, e.Path)
		case e.Mode.IsDir():
			// The final mode and time come last, because writing below changes
			// the time and may need more rights.
			folders = append(folders, e)
			if e.Path == "." {
				return nil
			}
			return root.Mkdir(e.Path, 0o700)
		case e.Mode.Type() == fs.ModeSymlink:
			if err := root.Symlink(e.LinkTarget, e.Path); err != nil {
				return err
			}
			if canChown() {
				if err := root.Lchown(e.Path, int(e.UID), int(e.GID)); err != nil {
					return err
				}
			}
			return setLinkTime(root, e.Path, e.ModTime)
		case e.Mode.IsRegular():
			if err := writeFile(root, e.Path, content); err != nil {
				return err
			}
			return applyMeta(root, e)
		default:
			skipped = append(skipped, path.Clean(e.Path))
			return nil
		}
	})
	if err != nil {
		return skipped, err
	}
	for _, e := range slices.Backward(folders) {
		if err := applyMeta(root, e); err != nil {
			return skipped, err
		}
	}
	return skipped, nil
}

func writeFile(root *os.Root, p string, content io.Reader) error {
	f, err := root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, content)
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("writing %q: %w", p, err)
	}
	return nil
}

// applyMeta sets the owner before the mode, because a new owner clears setuid.
func applyMeta(root *os.Root, e Entry) error {
	if canChown() {
		if err := root.Chown(e.Path, int(e.UID), int(e.GID)); err != nil {
			return err
		}
	}
	if err := root.Chmod(e.Path, e.Mode); err != nil {
		return err
	}
	return root.Chtimes(e.Path, e.ModTime, e.ModTime)
}

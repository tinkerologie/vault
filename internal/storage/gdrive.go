package storage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- the checksum Google Drive reports
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/safepath"
)

const (
	// DefaultGDriveFolder is the folder in My Drive used when a Destination
	// names none.
	DefaultGDriveFolder = "Vault"

	gdriveFolderType = "application/vnd.google-apps.folder"
	gdriveFields     = "id,name,mimeType,size,md5Checksum,createdTime,modifiedTime,trashed"
	// gdriveChunkSize is how much of an upload is held in memory, so that a
	// dropped connection resends only that. Google needs a multiple of 256 KiB.
	gdriveChunkSize = 16 << 20
	// gdriveChunkTimeout ends one chunk on a connection that has stalled.
	gdriveChunkTimeout = 30 * time.Minute
	gdriveCacheLimit   = 10000
	// gdrivePrepareAttempts is how often Write tries to open an upload.
	gdrivePrepareAttempts = 4
)

// GDriveConfig holds the configuration of a Google Drive storage adapter.
// ClientID and ClientSecret are empty unless the user has an OAuth client of
// their own.
type GDriveConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	BasePath     string `json:"base_path"` // Folder in My Drive; "" means DefaultGDriveFolder.
}

// GDriveAdapter stores files in the My Drive of a Google account.
//
// Drive finds files by ID, and one folder can hold several of the same name. So
// folders of the same name are read as one, of several files the newest counts,
// and a write leaves one. The adapter sees only what its OAuth client created
// (the drive.file scope).
type GDriveAdapter struct {
	config  GDriveConfig
	base    []string // the segments of BasePath
	client  *http.Client
	chunk   int64
	backoff func(attempt int) time.Duration

	// ctx ends with Close, which is how a cancelled run stops its transfers.
	ctx    context.Context
	cancel context.CancelFunc

	tokenMu     sync.Mutex
	token       string
	tokenExpiry time.Time

	cacheMu sync.Mutex
	dirIDs  map[string][]string // by full path, base included
	fileIDs map[string]string   // by full path, base included
	writing map[string]bool     // IDs of the folders that this adapter claimed
}

type gdriveFile struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	MimeType     string    `json:"mimeType"`
	Size         int64     `json:"size,string"`
	MD5          string    `json:"md5Checksum"`
	CreatedTime  time.Time `json:"createdTime"`
	ModifiedTime time.Time `json:"modifiedTime"`
	Trashed      bool      `json:"trashed"`
}

func (f gdriveFile) isDir() bool { return f.MimeType == gdriveFolderType }

func (f gdriveFile) info(p string) FileInfo {
	return FileInfo{Path: p, Size: f.Size, ModTime: f.ModifiedTime, IsDir: f.isDir()}
}

// gdriveFolders makes a check of a folder and the change that follows one step,
// for every adapter in this process: Drive would accept a second folder of the
// same name. It also keeps one adapter from trashing the folder that another one
// writes to. The answers of Google do not prevent that: a file that was uploaded
// into a folder in the trash is not always marked as trashed.
//
// step is held during calls to Google. mu guards the maps and never is, so that
// Close does not wait for the calls of another adapter.
var gdriveFolders = struct {
	step    chan struct{}
	mu      sync.Mutex
	writers map[string]map[*GDriveAdapter]bool // by folder ID
	trashed map[string]time.Time               // by folder ID, for searches that lag behind
}{step: make(chan struct{}, 1), writers: map[string]map[*GDriveAdapter]bool{}, trashed: map[string]time.Time{}}

// gdriveTrashedFor is how long a folder that Vault trashed is not written to,
// although a search still finds it.
const gdriveTrashedFor = 10 * time.Minute

// NewGDriveAdapter validates the config. It does not connect.
func NewGDriveAdapter(cfg GDriveConfig) (*GDriveAdapter, error) {
	var err error
	if cfg.ClientID, cfg.ClientSecret, err = cfg.client(); err != nil {
		return nil, err
	}
	cfg.RefreshToken = strings.TrimSpace(cfg.RefreshToken)
	if cfg.RefreshToken == "" {
		return nil, errors.New("google drive: connect to Google first (refresh_token is required)")
	}
	base, err := gdriveBase(cfg.BasePath)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &GDriveAdapter{
		config: cfg, base: base, client: gdriveHTTPClient(), chunk: gdriveChunkSize,
		backoff: func(attempt int) time.Duration {
			d := time.Second << attempt // 2 s to 32 s, together about a minute
			return d + jitteredBackoff(RetryPolicy{BaseDelay: time.Second}, 1)
		},
		ctx: ctx, cancel: cancel,
		dirIDs: map[string][]string{}, fileIDs: map[string]string{}, writing: map[string]bool{},
	}, nil
}

// Close stops every transfer of this adapter.
func (g *GDriveAdapter) Close() error {
	g.cancel()
	gdriveFolders.mu.Lock()
	defer gdriveFolders.mu.Unlock()
	g.cacheMu.Lock()
	defer g.cacheMu.Unlock()
	for id := range g.writing {
		g.release(id)
	}
	return nil
}

// lockFolders starts a step on folders, unless ctx or the adapter ends first.
func (g *GDriveAdapter) lockFolders(ctx context.Context) (unlock func(), err error) {
	select {
	case gdriveFolders.step <- struct{}{}:
		return func() { <-gdriveFolders.step }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-g.ctx.Done():
		return nil, g.ctx.Err()
	}
}

// release gives up the claim on a folder. The caller holds gdriveFolders.mu and
// cacheMu.
func (g *GDriveAdapter) release(id string) {
	delete(g.writing, id)
	delete(gdriveFolders.writers[id], g)
	if len(gdriveFolders.writers[id]) == 0 {
		delete(gdriveFolders.writers, id)
	}
}

// gdriveSegments cleans p and splits it. The rules are the same on every
// system, because the names are Drive's: a folder made on Unraid must open in
// `vault recover` on Windows, which the rules for local paths would prevent.
func gdriveSegments(p string) ([]string, error) {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" {
		return nil, nil
	}
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return nil, fmt.Errorf("google drive: the path %q is not valid text", p)
	}
	clean, err := safepath.JoinRemote(".", p, true)
	if err != nil {
		return nil, fmt.Errorf("google drive: invalid path %q: %w", p, err)
	}
	if clean == "." {
		return nil, nil
	}
	return strings.Split(clean, "/"), nil
}

func gdriveBase(basePath string) ([]string, error) {
	// Windows would read it as a separator, so `vault recover` there would open
	// another folder.
	if strings.Contains(basePath, `\`) {
		return nil, fmt.Errorf("google drive: the folder %q contains a backslash; separate folders with /", basePath)
	}
	base, err := gdriveSegments(basePath)
	if err == nil && len(base) == 0 {
		base = []string{DefaultGDriveFolder}
	}
	return base, err
}

// GDriveFolder returns the folder in My Drive that the base_path of a
// Destination means, so that two spellings of one folder compare as equal.
func GDriveFolder(basePath string) string {
	base, err := gdriveBase(basePath)
	if err != nil {
		return basePath // no adapter opens it
	}
	return strings.Join(base, "/")
}

// split returns the folder and the name of p, base included. p must not be the
// root.
func (g *GDriveAdapter) split(p string) (dir []string, name string, err error) {
	segments, err := gdriveSegments(p)
	if err != nil {
		return nil, "", err
	}
	if len(segments) == 0 {
		return nil, "", errors.New("google drive: path is required")
	}
	full := slices.Concat(g.base, segments)
	return full[:len(full)-1], full[len(full)-1], nil
}

func (g *GDriveAdapter) cachedFile(key string) string {
	g.cacheMu.Lock()
	defer g.cacheMu.Unlock()
	return g.fileIDs[key]
}

func (g *GDriveAdapter) cacheFile(key, id string) {
	g.cacheMu.Lock()
	defer g.cacheMu.Unlock()
	if len(g.fileIDs) >= gdriveCacheLimit {
		clear(g.fileIDs)
	}
	g.fileIDs[key] = id
}

func (g *GDriveAdapter) dropCache() {
	g.cacheMu.Lock()
	defer g.cacheMu.Unlock()
	clear(g.dirIDs)
	clear(g.fileIDs)
}

// fresh runs fn, and once more without remembered IDs when Google does not know
// one of them: another adapter can have deleted that file or folder.
func (g *GDriveAdapter) fresh(fn func() error) error {
	err := fn()
	if answer, ok := errors.AsType[*gdriveError](err); ok && answer.code == http.StatusNotFound {
		g.dropCache()
		err = fn()
	}
	return err
}

func gdriveQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// children returns what the folders hold, newest first: everything, or what is
// called name. It stops once it has most entries, unless that is 0.
func (g *GDriveAdapter) children(ctx context.Context, folders []string, name string, most int) ([]gdriveFile, error) {
	in := make([]string, len(folders))
	for i, id := range folders {
		in[i] = gdriveQuote(id) + " in parents"
	}
	q := "trashed = false and (" + strings.Join(in, " or ") + ")"
	if name != "" {
		q += " and name = " + gdriveQuote(name)
	}
	size := 1000
	if most > 0 && most < size {
		size = most
	}
	params := url.Values{
		"q": {q}, "pageSize": {strconv.Itoa(size)}, "spaces": {"drive"},
		"fields": {"nextPageToken,files(" + gdriveFields + ")"},
	}
	var out []gdriveFile
	for {
		var page struct {
			NextPageToken string       `json:"nextPageToken"`
			Files         []gdriveFile `json:"files"`
		}
		if err := g.call(ctx, http.MethodGet, gdriveAPI+"/files?"+params.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, f := range page.Files {
			// The search is not documented to respect case.
			if name == "" || f.Name == name {
				out = append(out, f)
			}
		}
		if page.NextPageToken == "" || (most > 0 && len(out) >= most) {
			break
		}
		params.Set("pageToken", page.NextPageToken)
	}
	slices.SortStableFunc(out, func(a, b gdriveFile) int {
		if c := b.CreatedTime.Compare(a.CreatedTime); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	return out, nil
}

func (g *GDriveAdapter) foldersNamed(ctx context.Context, parents []string, name string) ([]string, error) {
	found, err := g.children(ctx, parents, name, 0)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, f := range slices.Backward(found) { // oldest first, so that writes agree on one
		if f.isDir() {
			ids = append(ids, f.ID)
		}
	}
	return ids, nil
}

// folder returns the IDs of the folders at dir, which holds the base. A missing
// one is made when create is set, and is fs.ErrNotExist otherwise. With create,
// the adapter also claims the folders until it closes.
func (g *GDriveAdapter) folder(ctx context.Context, dir []string, create bool) ([]string, error) {
	ids := []string{"root"}
	for i, name := range dir {
		key := strings.Join(dir[:i+1], "/")
		g.cacheMu.Lock()
		known := g.dirIDs[key]
		if create && known != nil && !g.writing[known[0]] {
			known = nil // remembered from a read, and maybe trashed since
		}
		g.cacheMu.Unlock()
		if known != nil {
			ids = known
			continue
		}
		search := g.foldersNamed
		if create {
			search = g.claimFolder
		}
		found, err := search(ctx, ids, name)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("google drive: folder %s: %w", key, fs.ErrNotExist)
		}
		ids = found
		g.cacheMu.Lock()
		g.dirIDs[key] = ids
		g.cacheMu.Unlock()
	}
	return ids, nil
}

// claimFolder finds or makes a folder to write to, and claims it.
func (g *GDriveAdapter) claimFolder(ctx context.Context, parents []string, name string) ([]string, error) {
	unlock, err := g.lockFolders(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	found, err := g.foldersNamed(ctx, parents, name)
	if err != nil {
		return nil, err
	}
	gdriveFolders.mu.Lock()
	found = slices.DeleteFunc(found, func(id string) bool {
		return time.Since(gdriveFolders.trashed[id]) < gdriveTrashedFor
	})
	gdriveFolders.mu.Unlock()
	if len(found) == 0 {
		if found, err = g.makeFolder(ctx, parents, name); err != nil {
			return nil, err
		}
	}
	gdriveFolders.mu.Lock()
	defer gdriveFolders.mu.Unlock()
	g.cacheMu.Lock()
	defer g.cacheMu.Unlock()
	if ctx.Err() != nil || g.ctx.Err() != nil {
		return nil, context.Canceled // Close has given up the claims
	}
	for _, id := range found {
		g.writing[id] = true
		if gdriveFolders.writers[id] == nil {
			gdriveFolders.writers[id] = map[*GDriveAdapter]bool{}
		}
		gdriveFolders.writers[id][g] = true
	}
	return found, nil
}

func (g *GDriveAdapter) makeFolder(ctx context.Context, parents []string, name string) ([]string, error) {
	var made gdriveFile
	err := g.call(ctx, http.MethodPost, gdriveAPI+"/files?fields="+url.QueryEscape(gdriveFields),
		map[string]any{"name": name, "mimeType": gdriveFolderType, "parents": parents[:1]}, &made)
	if err != nil {
		return nil, fmt.Errorf("create folder %s: %w", name, err)
	}
	return []string{made.ID}, nil
}

// find returns everything at p, newest first, or fs.ErrNotExist.
func (g *GDriveAdapter) find(ctx context.Context, p string) ([]gdriveFile, error) {
	dir, name, err := g.split(p)
	if err != nil {
		return nil, err
	}
	var found []gdriveFile
	err = g.fresh(func() error {
		folders, err := g.folder(ctx, dir, false)
		if err != nil {
			return err
		}
		found, err = g.children(ctx, folders, name, 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("google drive: %s: %w", p, fs.ErrNotExist)
	}
	return found, nil
}

func gdriveFilesOnly(found []gdriveFile) []gdriveFile {
	return slices.DeleteFunc(slices.Clone(found), gdriveFile.isDir)
}

// Write uploads reader to p. The file appears, or replaces the old content, only
// when Google has all of it.
func (g *GDriveAdapter) Write(p string, reader io.Reader) error {
	dir, name, err := g.split(p)
	if err != nil {
		return err
	}
	key := strings.Join(append(slices.Clone(dir), name), "/")
	var folders []string
	var existing []gdriveFile
	var session string
	// reader can be read only once, so a remembered folder that is gone has to
	// show up before that. For the same reason the retry middleware leaves Write
	// alone, so this waits out a transient failure itself.
	for attempt := 1; ; attempt++ {
		err = g.fresh(func() error {
			if folders, err = g.folder(g.ctx, dir, true); err != nil {
				return err
			}
			if existing, err = g.children(g.ctx, folders, name, 0); err != nil {
				return err
			}
			existing = gdriveFilesOnly(existing)
			session, err = g.startUpload(g.ctx, folders[0], name, existing)
			return err
		})
		if err == nil || !classify(err) || attempt >= gdrivePrepareAttempts {
			break
		}
		if waitErr := g.wait(g.ctx, attempt); waitErr != nil {
			err = waitErr
			break
		}
	}
	if err != nil {
		return fmt.Errorf("upload %s: %w", p, err)
	}
	file, size, sum, err := g.sendUpload(g.ctx, session, reader)
	if err != nil {
		return fmt.Errorf("upload %s: %w", p, err)
	}
	if file.Size != size || (file.MD5 != "" && file.MD5 != sum) {
		g.dropCache()
		if err := g.deleteID(g.ctx, file.ID); err != nil {
			log.Printf("google drive: could not delete the damaged upload of %s: %v", p, err)
		}
		return &retryableError{fmt.Errorf("upload %s: Google Drive stored %d bytes that differ from the %d bytes sent", p, file.Size, size)}
	}
	if file.Trashed {
		// The folder went to the trash meanwhile, and took the file with it.
		g.dropCache()
		return &retryableError{fmt.Errorf("upload %s: its folder in Google Drive was moved to the trash", p)}
	}
	g.cacheFile(key, file.ID)
	for _, old := range existing {
		if old.ID == file.ID {
			continue
		}
		if err := g.deleteID(g.ctx, old.ID); err != nil {
			log.Printf("google drive: could not delete an older copy of %s: %v", p, err)
		}
	}
	return nil
}

// startUpload opens a resumable upload and returns its URL. It replaces the
// content of the newest existing file, if there is one.
func (g *GDriveAdapter) startUpload(ctx context.Context, folder, name string, existing []gdriveFile) (string, error) {
	method, target := http.MethodPost, gdriveUploadAPI+"/files"
	meta := map[string]any{"name": name, "parents": []string{folder}}
	if len(existing) > 0 {
		method, target = http.MethodPatch, target+"/"+url.PathEscape(existing[0].ID)
		meta = map[string]any{}
	}
	body, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	resp, err := g.do(ctx, method, target+"?uploadType=resumable&fields="+url.QueryEscape(gdriveFields), http.Header{
		"Content-Type":          {"application/json; charset=UTF-8"},
		"X-Upload-Content-Type": {"application/octet-stream"},
	}, body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	session := resp.Header.Get("Location")
	if session == "" {
		return "", errors.New("google drive: no upload session in the answer")
	}
	return session, nil
}

// sendUpload sends reader to an upload session and returns the stored file,
// with the size and the MD5 of what was sent.
func (g *GDriveAdapter) sendUpload(ctx context.Context, session string, reader io.Reader) (gdriveFile, int64, string, error) {
	source := bufio.NewReaderSize(reader, 64<<10)
	sum := md5.New() // #nosec G401 -- compared with the checksum Google Drive reports
	var chunk bytes.Buffer
	var offset int64
	for {
		chunk.Reset()
		n, err := io.CopyN(&chunk, source, g.chunk)
		last := errors.Is(err, io.EOF)
		if err == nil {
			// Google must be told which chunk is the last one.
			_, err = source.Peek(1)
			last = errors.Is(err, io.EOF)
		}
		if err != nil && !last {
			// The session is left unfinished, so no file appears.
			return gdriveFile{}, 0, "", fmt.Errorf("read the data to upload: %w", err)
		}
		_, _ = sum.Write(chunk.Bytes())
		file, err := g.sendChunk(ctx, session, chunk.Bytes(), offset, last)
		if err != nil {
			return gdriveFile{}, 0, "", err
		}
		offset += n
		if last {
			return file, offset, hex.EncodeToString(sum.Sum(nil)), nil
		}
	}
}

// sendChunk sends data, which starts at offset start of the file. After a
// failure it asks how much arrived and goes on from there.
func (g *GDriveAdapter) sendChunk(ctx context.Context, session string, data []byte, start int64, last bool) (gdriveFile, error) {
	total := "*"
	if last {
		total = strconv.FormatInt(start+int64(len(data)), 10)
	}
	sent, failures, ask := 0, 0, false
	for {
		body := data[sent:]
		if ask {
			body = nil
		}
		span := "*"
		if len(body) > 0 {
			from := start + int64(sent)
			span = fmt.Sprintf("%d-%d", from, from+int64(len(body))-1)
		}
		file, received, err := g.putChunk(ctx, session, body, "bytes "+span+"/"+total)
		progress := false
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return gdriveFile{}, ctx.Err()
			}
			if !classify(err) {
				return gdriveFile{}, err
			}
			ask = true
		case file != nil:
			if !last {
				return gdriveFile{}, errors.New("google drive: the upload ended early")
			}
			return *file, nil
		default: // Google wants more
			now := received - start
			if now < int64(sent) || now > int64(len(data)) {
				return gdriveFile{}, &retryableError{errors.New("google drive: the upload session lost data")}
			}
			progress = now > int64(sent)
			sent, ask = int(now), false
			if sent == len(data) && !last {
				return gdriveFile{}, nil
			}
		}
		if progress {
			failures = 0
			continue
		}
		if failures++; failures >= gdriveMaxAttempts {
			if err == nil {
				err = &retryableError{errors.New("google drive: the upload makes no progress")}
			}
			return gdriveFile{}, err
		}
		if err := g.wait(ctx, failures); err != nil {
			return gdriveFile{}, err
		}
	}
}

// putChunk sends one request of an upload session. The answer is the stored
// file, or how many bytes of it Google has. The session URL is authorization
// enough, so an access token that expires does not matter.
func (g *GDriveAdapter) putChunk(ctx context.Context, session string, body []byte, contentRange string) (*gdriveFile, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, gdriveChunkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, session, bytes.NewReader(body))
	if err != nil {
		return nil, 0, gdriveTransportError(err)
	}
	req.Header.Set("Content-Range", contentRange)
	resp, err := g.client.Do(req)
	if err != nil {
		// Whatever broke the connection, the session can go on.
		return nil, 0, &retryableError{gdriveTransportError(err)}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var file gdriveFile
		if err := json.NewDecoder(io.LimitReader(resp.Body, gdriveMaxJSON)).Decode(&file); err != nil {
			return nil, 0, &retryableError{fmt.Errorf("google drive: read answer: %w", err)}
		}
		return &file, 0, nil
	case http.StatusPermanentRedirect: // "Resume Incomplete" here
		held := resp.Header.Get("Range")
		if held == "" {
			return nil, 0, nil
		}
		_, end, _ := strings.Cut(held, "-")
		n, err := strconv.ParseInt(end, 10, 64)
		if err != nil {
			return nil, 0, fmt.Errorf("google drive: unexpected upload range %q", held)
		}
		return nil, n + 1, nil
	case http.StatusNotFound, http.StatusGone:
		// The session is over. Only a new upload can go on, so this is no
		// missing file and must not be asked about again.
		return nil, 0, errGDriveSessionLost
	}
	return nil, 0, gdriveResponseError(resp)
}

// errGDriveSessionLost is not retryable for sendChunk. WriteFrom starts again.
var errGDriveSessionLost = errors.New("google drive: the upload session has expired")

// WriteFrom is streamWriteFrom, and tells the retry middleware that a lost
// upload session is worth a new upload.
func (g *GDriveAdapter) WriteFrom(p string, open func() (io.ReadCloser, error)) error {
	err := streamWriteFrom(g, p, open)
	if errors.Is(err, errGDriveSessionLost) {
		return &retryableError{err}
	}
	return err
}

// Read streams the file at p.
func (g *GDriveAdapter) Read(p string) (io.ReadCloser, error) {
	return g.ReadContext(context.Background(), p)
}

// ReadContext streams the file at p until ctx ends.
func (g *GDriveAdapter) ReadContext(ctx context.Context, p string) (io.ReadCloser, error) {
	return g.download(ctx, p, "")
}

// ReadRange streams part of the file at p.
func (g *GDriveAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("google drive: invalid range offset=%d, length=%d", offset, length)
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return g.download(context.Background(), p, fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
}

func (g *GDriveAdapter) download(ctx context.Context, p, byteRange string) (io.ReadCloser, error) {
	ctx, cleanup := mergeContext(ctx, g.ctx)
	ctx, cancel := context.WithCancel(ctx)
	stop := func() {
		cancel()
		if cleanup != nil {
			cleanup()
		}
	}
	dir, name, err := g.split(p)
	if err != nil {
		stop()
		return nil, err
	}
	key := strings.Join(append(slices.Clone(dir), name), "/")
	header := http.Header{"Accept-Encoding": {"identity"}}
	if byteRange != "" {
		header.Set("Range", byteRange)
	}
	var resp *http.Response
	err = g.fresh(func() error {
		id := g.cachedFile(key)
		if id == "" {
			found, err := g.find(ctx, p)
			if err != nil {
				return err
			}
			files := gdriveFilesOnly(found)
			if len(files) == 0 {
				return fmt.Errorf("google drive: %s is a folder", p)
			}
			id = files[0].ID
			g.cacheFile(key, id)
		}
		target := gdriveAPI + "/files/" + url.PathEscape(id) + "?alt=media"
		var err error
		resp, err = g.do(ctx, http.MethodGet, target, header, nil)
		if answer, ok := errors.AsType[*gdriveError](err); ok && answer.reason == "cannotDownloadAbusiveFile" {
			// Google takes some archives for malware, and gives them only to an
			// owner who says to know that.
			resp, err = g.do(ctx, http.MethodGet, target+"&acknowledgeAbuse=true", header, nil)
		}
		return err
	})
	if err != nil {
		stop()
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	if byteRange != "" && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		stop()
		return nil, fmt.Errorf("read %s: Google Drive ignored the byte range", p)
	}
	return &cancelOnCloseReader{ReadCloser: gdriveBody{resp.Body, ctx}, cancel: stop}, nil
}

func (g *GDriveAdapter) deleteID(ctx context.Context, id string) error {
	err := g.call(ctx, http.MethodDelete, gdriveAPI+"/files/"+url.PathEscape(id), nil, nil)
	if IsNotExist(err) {
		return nil
	}
	return err
}

// Delete deletes the file at p for good, without the trash, which would still
// use the quota. A folder is removed only when it is empty.
func (g *GDriveAdapter) Delete(p string) error {
	found, err := g.find(g.ctx, p)
	if err != nil {
		return err
	}
	files := gdriveFilesOnly(found)
	if len(files) == 0 {
		return g.RemoveEmptyDir(p)
	}
	dir, name, err := g.split(p)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := g.deleteID(g.ctx, f.ID); err != nil {
			return fmt.Errorf("delete %s: %w", p, err)
		}
	}
	g.cacheMu.Lock()
	delete(g.fileIDs, strings.Join(append(slices.Clone(dir), name), "/"))
	g.cacheMu.Unlock()
	return nil
}

// RemoveEmptyDir removes the folder at p when it holds nothing that Vault can
// see. Drive deletes a folder with its content, and the drive.file scope hides
// files that the user put there. So the folder goes to the trash, where it can
// be restored from. A folder that another adapter writes to counts as not empty.
func (g *GDriveAdapter) RemoveEmptyDir(p string) error {
	dir, name, err := g.split(p)
	if err != nil {
		return err
	}
	unlock, err := g.lockFolders(g.ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return g.fresh(func() error {
		folders, err := g.folder(g.ctx, append(slices.Clone(dir), name), false)
		if err != nil {
			return err
		}
		inside, err := g.children(g.ctx, folders, "", 1)
		if err != nil {
			return err
		}
		gdriveFolders.mu.Lock()
		used := slices.ContainsFunc(folders, func(id string) bool {
			writers := gdriveFolders.writers[id]
			return len(writers) > 1 || (len(writers) == 1 && !writers[g])
		})
		gdriveFolders.mu.Unlock()
		if len(inside) > 0 || used {
			return fmt.Errorf("google drive: remove %s: %w", p, syscall.ENOTEMPTY)
		}
		g.dropCache()
		gdriveFolders.mu.Lock()
		maps.DeleteFunc(gdriveFolders.trashed, func(_ string, at time.Time) bool { return time.Since(at) >= gdriveTrashedFor })
		g.cacheMu.Lock()
		for _, id := range folders {
			gdriveFolders.trashed[id] = time.Now()
			g.release(id)
		}
		g.cacheMu.Unlock()
		gdriveFolders.mu.Unlock()
		for _, id := range folders {
			if err := g.call(g.ctx, http.MethodPatch, gdriveAPI+"/files/"+url.PathEscape(id), map[string]any{"trashed": true}, nil); err != nil && !IsNotExist(err) {
				return fmt.Errorf("remove %s: %w", p, err)
			}
		}
		return nil
	})
}

// List returns what the folder prefix holds.
func (g *GDriveAdapter) List(prefix string) ([]FileInfo, error) {
	return g.ListContext(context.Background(), prefix)
}

// ListContext is List until ctx ends.
func (g *GDriveAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	return g.list(ctx, prefix, 0)
}

// listBounded fails when the folder holds more than limit entries.
func (g *GDriveAdapter) listBounded(ctx context.Context, prefix string, limit int) ([]FileInfo, error) {
	return g.list(ctx, prefix, limit)
}

func (g *GDriveAdapter) list(ctx context.Context, prefix string, limit int) ([]FileInfo, error) {
	ctx, cleanup := mergeContext(ctx, g.ctx)
	if cleanup != nil {
		defer cleanup()
	}
	segments, err := gdriveSegments(prefix)
	if err != nil {
		return nil, err
	}
	dir := slices.Concat(g.base, segments)
	most := 0
	if limit > 0 {
		most = limit + 1
	}
	var found []gdriveFile
	err = g.fresh(func() error {
		folders, err := g.folder(ctx, dir, false)
		if err != nil {
			return err
		}
		found, err = g.children(ctx, folders, "", most)
		return err
	})
	if len(segments) == 0 && IsNotExist(err) {
		return nil, nil // nothing was stored yet
	}
	if err != nil {
		return nil, fmt.Errorf("list %q: %w", prefix, err)
	}
	if limit > 0 && len(found) > limit {
		return nil, errBoundedMetadataUnavailable
	}
	parent := strings.Join(segments, "/")
	seen := make(map[string]bool, len(found))
	out := make([]FileInfo, 0, len(found))
	for _, f := range found {
		// Drive allows names that are no path segment. Vault makes none.
		if seen[f.Name] || f.Name == "" || f.Name == "." || f.Name == ".." || strings.Contains(f.Name, "/") {
			continue
		}
		seen[f.Name] = true
		if !f.isDir() {
			g.cacheFile(strings.Join(append(slices.Clone(dir), f.Name), "/"), f.ID)
		}
		out = append(out, f.info(path.Join(parent, f.Name)))
	}
	slices.SortFunc(out, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// Stat describes the file or folder at p.
func (g *GDriveAdapter) Stat(p string) (FileInfo, error) {
	return g.statContext(context.Background(), p)
}

func (g *GDriveAdapter) statContext(ctx context.Context, p string) (FileInfo, error) {
	ctx, cleanup := mergeContext(ctx, g.ctx)
	if cleanup != nil {
		defer cleanup()
	}
	found, err := g.find(ctx, p)
	if err != nil {
		return FileInfo{}, err
	}
	if files := gdriveFilesOnly(found); len(files) > 0 {
		found = files
	}
	return found[0].info(p), nil
}

// TestConnection writes, reads and deletes a small file.
func (g *GDriveAdapter) TestConnection() (err error) {
	name := ".vault_test-" + strings.ToLower(rand.Text())
	content := []byte("vault")
	if err := g.Write(name, bytes.NewReader(content)); err != nil {
		return err
	}
	defer func() {
		if delErr := g.Delete(name); delErr != nil && err == nil {
			err = fmt.Errorf("delete the test file: %w", delErr)
		}
	}()
	rc, err := g.Read(name)
	if err != nil {
		return err
	}
	defer rc.Close()
	got, err := io.ReadAll(io.LimitReader(rc, 64))
	if err != nil {
		return fmt.Errorf("read the test file: %w", err)
	}
	if !bytes.Equal(got, content) {
		return errors.New("google drive: the test file came back with other content")
	}
	return nil
}

// GetCapacity reports the storage of the whole Google account, which Drive
// shares with Gmail and Google Photos. An account without a limit has none.
func (g *GDriveAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	ctx, cleanup := mergeContext(ctx, g.ctx)
	if cleanup != nil {
		defer cleanup()
	}
	out := Capacity{ProbedAt: time.Now().UTC(), Source: "gdrive-about"}
	var about struct {
		StorageQuota struct {
			Limit int64 `json:"limit,string"`
			Usage int64 `json:"usage,string"`
		} `json:"storageQuota"`
	}
	if err := g.call(ctx, http.MethodGet, gdriveAPI+"/about?fields=storageQuota", nil, &about); err != nil {
		return Capacity{}, err
	}
	out.TotalBytes, out.UsedBytes = about.StorageQuota.Limit, about.StorageQuota.Usage
	out.FreeBytes = max(out.TotalBytes-out.UsedBytes, 0)
	return out, nil
}

var (
	_ Adapter       = (*GDriveAdapter)(nil)
	_ ContextReader = (*GDriveAdapter)(nil)
	_ dirRemover    = (*GDriveAdapter)(nil)
)

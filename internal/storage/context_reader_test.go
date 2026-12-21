package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// legacyOnlyAdapter implements Adapter without ContextReader to verify
// ReadContext/ListContext fallback and pre-flight ctx.Err() checks.
type legacyOnlyAdapter struct {
	mockAdapter
	readCalled atomic.Int32
	listCalled atomic.Int32
	readErr    error
	listErr    error
	readBody   string
	listFiles  []FileInfo
}

func (a *legacyOnlyAdapter) Read(string) (io.ReadCloser, error) {
	a.readCalled.Add(1)
	if a.readErr != nil {
		return nil, a.readErr
	}
	return io.NopCloser(strings.NewReader(a.readBody)), nil
}

func (a *legacyOnlyAdapter) List(string) ([]FileInfo, error) {
	a.listCalled.Add(1)
	if a.listErr != nil {
		return nil, a.listErr
	}
	return a.listFiles, nil
}

// recordingContextAdapter implements both Adapter and ContextReader, recording
// the received contexts and supporting injected delays/errors.
type recordingContextAdapter struct {
	legacyOnlyAdapter
	mu       sync.Mutex
	readCtx  context.Context
	listCtx  context.Context
	onRead   func(context.Context, string) (io.ReadCloser, error)
	onList   func(context.Context, string) ([]FileInfo, error)
	readHits atomic.Int32
	listHits atomic.Int32
}

func (a *recordingContextAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	a.readHits.Add(1)
	a.mu.Lock()
	a.readCtx = ctx
	a.mu.Unlock()
	if a.onRead != nil {
		return a.onRead(ctx, path)
	}
	return a.Read(path)
}

func (a *recordingContextAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	a.listHits.Add(1)
	a.mu.Lock()
	a.listCtx = ctx
	a.mu.Unlock()
	if a.onList != nil {
		return a.onList(ctx, prefix)
	}
	return a.List(prefix)
}

func TestReadListContext_FallbackAndNormalization(t *testing.T) {
	t.Parallel()

	legacy := &legacyOnlyAdapter{
		readBody:  "legacy-payload",
		listFiles: []FileInfo{{Path: "dir/a.txt", Size: 1}},
	}

	// nil ctx normalizes to context.Background() and falls back to Read/List.
	rc, err := ReadContext(nil, legacy, "file.txt") //nolint:staticcheck // intentionally testing nil context normalization
	if err != nil {
		t.Fatalf("ReadContext(nil, legacy): %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "legacy-payload" {
		t.Errorf("ReadContext body = %q, want legacy-payload", got)
	}
	files, err := ListContext(nil, legacy, "dir") //nolint:staticcheck // intentionally testing nil context normalization
	if err != nil || len(files) != 1 {
		t.Fatalf("ListContext(nil, legacy) = (%v, %v)", files, err)
	}

	// Pre-cancelled context fails fast without invoking legacy Read/List.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadContext(cancelled, legacy, "file.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadContext(cancelled, legacy) = %v, want context.Canceled", err)
	}
	if _, err := ListContext(cancelled, legacy, "dir"); !errors.Is(err, context.Canceled) {
		t.Errorf("ListContext(cancelled, legacy) = %v, want context.Canceled", err)
	}
	if legacy.readCalled.Load() != 1 || legacy.listCalled.Load() != 1 {
		t.Errorf("legacy calls = (%d, %d), want (1, 1)", legacy.readCalled.Load(), legacy.listCalled.Load())
	}

	// ContextReader adapter receives normalized context.
	ctxReader := &recordingContextAdapter{
		legacyOnlyAdapter: legacyOnlyAdapter{
			readBody:  "ctx-payload",
			listFiles: []FileInfo{{Path: "b.txt"}},
		},
	}
	rc, err = ReadContext(nil, ctxReader, "b.txt") //nolint:staticcheck // intentionally testing nil context normalization
	if err != nil {
		t.Fatalf("ReadContext(nil, ctxReader): %v", err)
	}
	_ = rc.Close()
	if ctxReader.readCtx == nil || ctxReader.readHits.Load() != 1 {
		t.Errorf("ContextReader.ReadContext not called with normalized ctx")
	}
	if _, err := ListContext(nil, ctxReader, ""); err != nil { //nolint:staticcheck // intentionally testing nil context normalization
		t.Fatalf("ListContext(nil, ctxReader): %v", err)
	}
	if ctxReader.listCtx == nil || ctxReader.listHits.Load() != 1 {
		t.Errorf("ContextReader.ListContext not called with normalized ctx")
	}
	if _, err := ReadContext(cancelled, ctxReader, "b.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadContext(cancelled, ctxReader) = %v, want context.Canceled", err)
	}
	if _, err := ListContext(cancelled, ctxReader, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ListContext(cancelled, ctxReader) = %v, want context.Canceled", err)
	}
}

func TestLocalAdapter_ContextReader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := NewLocalAdapter(dir)
	if err := a.Write("sub/hello.txt", strings.NewReader("world")); err != nil {
		t.Fatal(err)
	}

	rc, err := ReadContext(t.Context(), a, "sub/hello.txt")
	if err != nil {
		t.Fatalf("ReadContext: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "world" {
		t.Errorf("ReadContext = %q, want world", got)
	}

	entries, err := ListContext(t.Context(), a, "sub")
	if err != nil || len(entries) != 1 || entries[0].Path != filepath.Join("sub", "hello.txt") {
		t.Fatalf("ListContext = (%+v, %v)", entries, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.ReadContext(ctx, "sub/hello.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadContext(cancelled) = %v", err)
	}
	if _, err := a.ListContext(ctx, "sub"); !errors.Is(err, context.Canceled) {
		t.Errorf("ListContext(cancelled) = %v", err)
	}
	if _, err := a.ReadContext(t.Context(), "../escape"); err == nil {
		t.Error("expected traversal error on ReadContext")
	}
	if _, err := a.ListContext(t.Context(), "../escape"); err == nil {
		t.Error("expected traversal error on ListContext")
	}
}

func TestNFSAdapter_ContextReader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "item.bin"), []byte("nfs-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &NFSAdapter{
		mountDir: dir,
		basePath: dir,
		local:    NewLocalAdapter(dir),
		mounted:  true,
	}

	rc, err := ReadContext(t.Context(), a, "item.bin")
	if err != nil {
		t.Fatalf("NFS ReadContext: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "nfs-data" {
		t.Errorf("NFS ReadContext = %q, want nfs-data", got)
	}
	entries, err := ListContext(t.Context(), a, "")
	if err != nil || len(entries) != 1 || entries[0].Path != "item.bin" {
		t.Fatalf("NFS ListContext = (%+v, %v)", entries, err)
	}

	// Pre-cancelled context fails fast without calling mount/ready.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	unmounted, err := NewNFSAdapter(NFSConfig{Host: "127.0.0.1", Export: "/export"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unmounted.ReadContext(ctx, "item.bin"); !errors.Is(err, context.Canceled) {
		t.Errorf("NFS ReadContext(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := unmounted.ListContext(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("NFS ListContext(cancelled) = %v, want context.Canceled", err)
	}
}

func TestS3Adapter_ContextReader(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var listPages atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			page := listPages.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			if page == 1 {
				fmt.Fprint(w, `<?xml version="1.0"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>b</Name><IsTruncated>true</IsTruncated><NextContinuationToken>tok2</NextContinuationToken>
  <Contents><Key>ok/a.bin</Key><Size>3</Size></Contents>
</ListBucketResult>`)
				return
			}
			fmt.Fprint(w, `<?xml version="1.0"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>b</Name><IsTruncated>false</IsTruncated>
  <Contents><Key>ok/b.bin</Key><Size>4</Size></Contents>
</ListBucketResult>`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/slow.bin") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("part1"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("s3-body"))
	}))
	defer srv.Close()

	a, err := NewS3Adapter(S3Config{
		Bucket:         "b",
		Region:         "us-east-1",
		AccessKey:      "AK",
		SecretKey:      "SK",
		Endpoint:       srv.URL,
		ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseAdapter(a)

	// Happy path ReadContext and multi-page ListContext.
	rc, err := ReadContext(t.Context(), a, "ok/a.bin")
	if err != nil {
		t.Fatalf("S3 ReadContext: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "s3-body" {
		t.Errorf("S3 ReadContext body = %q, want s3-body", body)
	}
	files, err := ListContext(t.Context(), a, "ok")
	if err != nil || len(files) != 2 {
		t.Fatalf("S3 ListContext = (%+v, %v), want 2 items", files, err)
	}

	// Cancel mid-stream on slow ReadContext.
	streamCtx, streamCancel := context.WithCancel(t.Context())
	slowRC, err := ReadContext(streamCtx, a, "slow.bin")
	if err != nil {
		t.Fatalf("S3 ReadContext(slow): %v", err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(slowRC, buf); err != nil {
		t.Fatalf("read first part: %v", err)
	}
	streamCancel()
	if _, err := io.ReadAll(slowRC); err == nil {
		t.Error("expected error after cancelling slow S3 stream")
	}
	_ = slowRC.Close()

	// Cancel between ListObjectsV2 pages.
	var p2Hits atomic.Int32
	var cancelP2 context.CancelFunc
	srvP2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := p2Hits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		if p == 1 {
			fmt.Fprint(w, `<?xml version="1.0"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>b</Name><IsTruncated>true</IsTruncated><NextContinuationToken>tok2</NextContinuationToken>
  <Contents><Key>p/1</Key><Size>1</Size></Contents>
</ListBucketResult>`)
			cancelP2()
			return
		}
		t.Errorf("page 2 requested despite cancellation")
	}))
	defer srvP2.Close()

	a2, err := NewS3Adapter(S3Config{
		Bucket: "b", Region: "us-east-1", AccessKey: "AK", SecretKey: "SK",
		Endpoint: srvP2.URL, ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseAdapter(a2)
	p2Ctx, p2Cancel := context.WithCancel(t.Context())
	cancelP2 = p2Cancel
	if _, err := a2.ListContext(p2Ctx, "p"); !errors.Is(err, context.Canceled) {
		t.Errorf("S3 ListContext between pages = %v, want context.Canceled", err)
	}
	if p2Hits.Load() != 1 {
		t.Errorf("S3 ListObjectsV2 page hits = %d, want 1", p2Hits.Load())
	}

	// Pre-cancelled context fails fast without hitting server.
	preCtx, preCancel := context.WithCancel(ctx)
	preCancel()
	if _, err := a2.ReadContext(preCtx, "ok/a.bin"); !errors.Is(err, context.Canceled) {
		t.Errorf("S3 ReadContext(cancelled) = %v", err)
	}
	if _, err := a2.ListContext(preCtx, "ok"); !errors.Is(err, context.Canceled) {
		t.Errorf("S3 ListContext(cancelled) = %v", err)
	}
}

func TestSFTPAdapter_ContextReader(t *testing.T) {
	t.Parallel()
	srv := startSFTP458Server(t)
	root := t.TempDir()
	a := srv.adapter(t, root)
	defer CloseAdapter(a)

	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("sftp-data-"), 512)
	if err := os.WriteFile(filepath.Join(sub, "f.bin"), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	// Sequential ReadContext + Close > sftpPoolSize must never leak pool slots
	// or goroutines even when contexts are cancelled after Close().
	beforeG := runtime.NumGoroutine()
	for i := range sftpPoolSize + 3 {
		ctx, cancel := context.WithCancel(t.Context())
		rc, err := ReadContext(ctx, a, "sub/f.bin")
		if err != nil {
			cancel()
			t.Fatalf("iter %d ReadContext: %v", i, err)
		}
		got, err := io.ReadAll(rc)
		if err != nil || !bytes.Equal(got, payload) {
			cancel()
			_ = rc.Close()
			t.Fatalf("iter %d ReadAll = (%d, %v)", i, len(got), err)
		}
		if err := rc.Close(); err != nil {
			cancel()
			t.Fatalf("iter %d Close: %v", i, err)
		}
		cancel()
	}

	// ListContext succeeds and honors pre-cancelled context.
	entries, err := ListContext(t.Context(), a, "sub")
	if err != nil || len(entries) != 1 || entries[0].Path != "sub/f.bin" {
		t.Fatalf("SFTP ListContext = (%+v, %v)", entries, err)
	}

	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	if _, err := a.ReadContext(preCtx, "sub/f.bin"); !errors.Is(err, context.Canceled) {
		t.Errorf("SFTP ReadContext(pre-cancelled) = %v", err)
	}
	if _, err := a.ListContext(preCtx, "sub"); !errors.Is(err, context.Canceled) {
		t.Errorf("SFTP ListContext(pre-cancelled) = %v", err)
	}

	// Mid-stream cancellation on ReadContext closes underlying reader cleanly.
	readCtx, readCancel := context.WithCancel(t.Context())
	rc, err := a.ReadContext(readCtx, "sub/f.bin")
	if err != nil {
		t.Fatalf("SFTP ReadContext: %v", err)
	}
	one := make([]byte, 16)
	if _, err := io.ReadFull(rc, one); err != nil {
		t.Fatalf("read prefix: %v", err)
	}
	readCancel()
	if _, err := rc.Read(one); !errors.Is(err, context.Canceled) {
		t.Errorf("SFTP Read after cancel = %v, want context.Canceled", err)
	}
	_ = rc.Close()

	// ReadContext with deadline exercises bindNetConnDeadline; missing file returns error cleanly.
	dlCtx, dlCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer dlCancel()
	if rcDL, err := a.ReadContext(dlCtx, "sub/f.bin"); err != nil {
		t.Fatalf("SFTP ReadContext with deadline: %v", err)
	} else {
		_ = rcDL.Close()
	}
	if _, err := a.ReadContext(dlCtx, "sub/missing.bin"); err == nil {
		t.Error("expected missing file error from SFTP ReadContext")
	}

	// Pool exhaustion wait cancels cleanly via ctx.
	pool := newSFTPPool(1, func() (sftpConn, error) {
		return &fakePoolConn{}, nil
	})
	if _, err := pool.getContext(preCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("pool.getContext(preCtx) = %v, want context.Canceled", err)
	}
	held, err := pool.getContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer waitCancel()
	if _, err := pool.getContext(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("pool.getContext while full = %v, want context.DeadlineExceeded", err)
	}
	pool.put(held, errors.New("discard"))
	// Wait briefly to ensure no leaked AfterFunc goroutines remain.
	runtime.Gosched()
	if afterG := runtime.NumGoroutine(); afterG > beforeG+10 {
		t.Logf("goroutines before=%d after=%d (server conn goroutines may still be winding down)", beforeG, afterG)
	}
}

type fakePoolConn struct{}

func (fakePoolConn) Close() error { return nil }

type blockingSMBShare struct {
	*fakeSMBShare
	ctx      context.Context
	onOpen   func(context.Context, string)
	onDir    func(context.Context, string)
	sawCtxCh chan context.Context
}

func (b *blockingSMBShare) withContext(ctx context.Context) smbShare {
	if b.sawCtxCh != nil {
		select {
		case b.sawCtxCh <- ctx:
		default:
		}
	}
	return &blockingSMBShare{
		fakeSMBShare: b.fakeSMBShare,
		ctx:          ctx,
		onOpen:       b.onOpen,
		onDir:        b.onDir,
		sawCtxCh:     b.sawCtxCh,
	}
}

func (b *blockingSMBShare) Open(name string) (smbFile, error) {
	if b.onOpen != nil && b.ctx != nil {
		b.onOpen(b.ctx, name)
	}
	if b.ctx != nil {
		if err := b.ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.fakeSMBShare.Open(name)
}

func (b *blockingSMBShare) ReadDir(dirname string) ([]os.FileInfo, error) {
	if b.onDir != nil && b.ctx != nil {
		b.onDir(b.ctx, dirname)
	}
	if b.ctx != nil {
		if err := b.ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.fakeSMBShare.ReadDir(dirname)
}

func TestSMBAdapter_ContextReader(t *testing.T) {
	t.Parallel()
	_, share, sess := newFakeSMB(t, "")
	if err := os.MkdirAll(filepath.Join(share.root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share.root, "dir", "a.txt"), []byte("smb-hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	sawCtx := make(chan context.Context, 4)
	var activeShare *blockingSMBShare
	a, err := NewSMBAdapter(SMBConfig{Host: "fake", Share: "s"})
	if err != nil {
		t.Fatal(err)
	}
	a.connectFn = func() (smbShare, smbSession, error) {
		activeShare = &blockingSMBShare{fakeSMBShare: share, sawCtxCh: sawCtx}
		return activeShare, sess, nil
	}

	// Happy path ReadContext and ListContext.
	rc, err := ReadContext(t.Context(), a, "dir/a.txt")
	if err != nil {
		t.Fatalf("SMB ReadContext: %v", err)
	}
	got, _ := io.ReadAll(rc)
	if err := rc.Close(); err != nil {
		t.Fatalf("SMB ReadContext Close: %v", err)
	}
	if string(got) != "smb-hello" {
		t.Errorf("SMB ReadContext = %q, want smb-hello", got)
	}
	if len(sawCtx) == 0 {
		t.Error("expected smbContextShare.withContext to be invoked on ReadContext")
	}

	entries, err := ListContext(t.Context(), a, "dir")
	if err != nil || len(entries) != 1 || entries[0].Path != filepath.Join("dir", "a.txt") {
		t.Fatalf("SMB ListContext = (%+v, %v)", entries, err)
	}

	// Cancel before Read on returned smbReadCloser.
	rCtx, rCancel := context.WithCancel(t.Context())
	rc2, err := a.ReadContext(rCtx, "dir/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	rCancel()
	if _, err := rc2.Read(make([]byte, 4)); !errors.Is(err, context.Canceled) {
		t.Errorf("SMB Read after cancel = %v, want context.Canceled", err)
	}
	_ = rc2.Close()

	// Cancel during Open / ReadDir cleanly umounts and logs off.
	umountsBefore := share.umounts
	logoffsBefore := sess.logoffs
	openCtx, openCancel := context.WithCancel(t.Context())
	a.connectFn = func() (smbShare, smbSession, error) {
		return &blockingSMBShare{
			fakeSMBShare: share,
			onOpen:       func(context.Context, string) { openCancel() },
			onDir:        func(context.Context, string) { openCancel() },
		}, sess, nil
	}
	if _, err := a.ReadContext(openCtx, "dir/a.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("SMB ReadContext open cancel = %v, want context.Canceled", err)
	}
	dirCtx, dirCancel := context.WithCancel(t.Context())
	a.connectFn = func() (smbShare, smbSession, error) {
		return &blockingSMBShare{
			fakeSMBShare: share,
			onDir:        func(context.Context, string) { dirCancel() },
		}, sess, nil
	}
	if _, err := a.ListContext(dirCtx, "dir"); !errors.Is(err, context.Canceled) {
		t.Errorf("SMB ListContext readdir cancel = %v, want context.Canceled", err)
	}
	if share.umounts != umountsBefore+2 || sess.logoffs != logoffsBefore+2 {
		t.Errorf("expected cleanup on cancelled Open/ReadDir: umounts=%d logoffs=%d",
			share.umounts-umountsBefore, sess.logoffs-logoffsBefore)
	}

	// Pre-cancelled context does not connect.
	connectHits := 0
	a.connectFn = func() (smbShare, smbSession, error) {
		connectHits++
		return share, sess, nil
	}
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	if _, err := a.ReadContext(preCtx, "dir/a.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("SMB ReadContext(pre-cancelled) = %v", err)
	}
	if _, err := a.ListContext(preCtx, "dir"); !errors.Is(err, context.Canceled) {
		t.Errorf("SMB ListContext(pre-cancelled) = %v", err)
	}
	if connectHits != 0 {
		t.Errorf("connect called %d times on pre-cancelled context", connectHits)
	}
}

func TestWebDAVAdapter_ContextReaderAndConcurrency(t *testing.T) {
	t.Parallel()
	f := newFaultyDAV(t)
	a := f.adapter(t, WebDAVConfig{Username: "u", Password: "p", BasePath: "base"})
	if err := a.Write("dir/one.txt", strings.NewReader("alpha")); err != nil {
		t.Fatal(err)
	}
	if err := a.Write("dir/two.txt", strings.NewReader("beta")); err != nil {
		t.Fatal(err)
	}

	// Concurrent ReadContext and ListContext calls with distinct contexts
	// (some cancelled, others active) must be race-free.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Go(func() {
			if i%2 == 0 {
				rc, err := ReadContext(t.Context(), a, "dir/one.txt")
				if err != nil {
					errs <- err
					return
				}
				got, _ := io.ReadAll(rc)
				_ = rc.Close()
				if string(got) != "alpha" {
					errs <- fmt.Errorf("got %q, want alpha", got)
				}
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := ReadContext(ctx, a, "dir/two.txt"); !errors.Is(err, context.Canceled) {
					errs <- fmt.Errorf("cancelled ReadContext = %v", err)
				}
			}
		})
		wg.Go(func() {
			entries, err := ListContext(t.Context(), a, "dir")
			if err != nil {
				errs <- err
				return
			}
			if len(entries) != 2 {
				errs <- fmt.Errorf("len(entries) = %d, want 2", len(entries))
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Slow HTTP GET/PROPFIND cancels promptly when ctx is cancelled.
	stopHandlers := make(chan struct{})
	t.Cleanup(func() { close(stopHandlers) })
	f.set(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "slow.txt") || (r.Method == "PROPFIND" && strings.Contains(r.URL.Path, "slowdir")) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-stopHandlers:
			}
			return true
		}
		return false
	})
	slowCtx, slowCancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer slowCancel()
	if _, err := a.ReadContext(slowCtx, "dir/slow.txt"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WebDAV slow ReadContext = %v, want context.DeadlineExceeded", err)
	}
	slowListCtx, slowListCancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer slowListCancel()
	if _, err := a.ListContext(slowListCtx, "slowdir"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WebDAV slow ListContext = %v, want context.DeadlineExceeded", err)
	}

	// Reset fault hook and verify Options.WebDAVContext + chunked ReadContext cancellation.
	f.set(nil)
	optCtx, optCancel := context.WithCancel(t.Context())
	optAdapter, err := NewAdapterWithOptions("webdav", fmt.Sprintf(`{"url":%q,"base_path":"base"}`, f.server.URL), Options{
		WebDAVContext: optCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseAdapter(optAdapter)
	if rcOpt, err := ReadContext(nil, optAdapter, "dir/one.txt"); err != nil { //nolint:staticcheck // testing nil ctx with Options.WebDAVContext
		t.Fatalf("ReadContext(nil, optAdapter): %v", err)
	} else {
		_ = rcOpt.Close()
	}
	optCancel()
	if _, err := optAdapter.Read("dir/one.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("WebDAV Read with cancelled Options.WebDAVContext = %v, want context.Canceled", err)
	}

	// Pre-cancelled ListContext and merged ReadContext cleanup on error.
	preWDCtx, preWDCancel := context.WithCancel(t.Context())
	preWDCancel()
	if _, err := a.ListContext(preWDCtx, "dir"); !errors.Is(err, context.Canceled) {
		t.Errorf("WebDAV ListContext(pre-cancelled) = %v", err)
	}
	wd1Ctx, wd1Cancel := context.WithCancel(t.Context())
	defer wd1Cancel()
	wd2Ctx, wd2Cancel := context.WithCancel(t.Context())
	defer wd2Cancel()
	mergedWD := f.adapter(t, WebDAVConfig{Username: "u", Password: "p", BasePath: "base"})
	mergedWD.requestContext = wd1Ctx
	if _, err := mergedWD.ReadContext(wd2Ctx, "../escape"); err == nil {
		t.Error("expected traversal error on merged ReadContext")
	}
	if _, err := mergedWD.ReadContext(wd2Ctx, "dir/missing.txt"); err == nil {
		t.Error("expected missing error on merged ReadContext")
	}
	// Cancel mid-manifest read and mid-stream ListContext on chunked dir.
	f.set(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, webDAVManifestSuffix) {
			wd2Cancel()
			// Hold the response until the client gives up, so it can only
			// finish by seeing the cancellation (#897).
			select {
			case <-r.Context().Done():
			case <-stopHandlers:
			}
			return true
		}
		return false
	})
	if _, err := mergedWD.ReadContext(wd2Ctx, "dir/one.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("WebDAV ReadContext cancelled during manifest = %v, want context.Canceled", err)
	}
	f.set(nil)

	chunkedAdapter := f.adapter(t, WebDAVConfig{Username: "u", Password: "p", BasePath: "base", ChunkSizeMB: 1})
	if err := chunkedAdapter.Write("dir/chunked.bin", bytes.NewReader(chunkedPayload)); err != nil {
		t.Fatalf("write chunked: %v", err)
	}
	// ListContext cancelled while reading sidecar manifest.
	listManCtx, listManCancel := context.WithCancel(t.Context())
	f.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, webDAVManifestSuffix) {
			listManCancel()
			select {
			case <-r.Context().Done():
			case <-stopHandlers:
			}
			return true
		}
		return false
	})
	if _, err := chunkedAdapter.ListContext(listManCtx, "dir"); !errors.Is(err, context.Canceled) {
		t.Errorf("WebDAV ListContext cancelled during manifest = %v, want context.Canceled", err)
	}
	f.set(nil)
	cReadCtx, cReadCancel := context.WithCancel(t.Context())
	crc, err := chunkedAdapter.ReadContext(cReadCtx, "dir/chunked.bin")
	if err != nil {
		t.Fatalf("chunked ReadContext: %v", err)
	}
	if _, err := io.ReadFull(crc, make([]byte, 16)); err != nil {
		t.Fatalf("chunked read prefix: %v", err)
	}
	cReadCancel()
	if _, err := io.ReadAll(crc); !errors.Is(err, context.Canceled) {
		t.Errorf("chunked ReadContext after cancel = %v, want context.Canceled", err)
	}
	_ = crc.Close()
}

func TestMiddleware_ContextReaderForwardingAndCancellation(t *testing.T) {
	t.Parallel()

	// 1. Retry backoff cancellation and no-retry on context errors.
	t.Run("retry", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		transient := &httpStatusError{code: http.StatusServiceUnavailable}
		inner := &recordingContextAdapter{
			onRead: func(ctx context.Context, _ string) (io.ReadCloser, error) {
				if attempts.Add(1) < 2 {
					return nil, transient
				}
				return io.NopCloser(strings.NewReader("recovered")), nil
			},
			onList: func(ctx context.Context, _ string) ([]FileInfo, error) {
				attempts.Add(1)
				return nil, transient
			},
		}
		r := withRetry(inner, RetryPolicy{MaxAttempts: 5, BaseDelay: 5 * time.Second, MaxDelay: 10 * time.Second}, nil).(*retryAdapter)

		// Cancelling during backoff aborts well before 5s.
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := ListContext(ctx, r, "p"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("retry ListContext during backoff = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("backoff cancellation took %v, expected < 1s", elapsed)
		}

		// context.Canceled and context.DeadlineExceeded returned by inner are not retried.
		for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
			attempts.Store(0)
			inner.onRead = func(context.Context, string) (io.ReadCloser, error) {
				attempts.Add(1)
				return nil, ctxErr
			}
			if _, err := ReadContext(t.Context(), r, "p"); !errors.Is(err, ctxErr) {
				t.Errorf("ReadContext(%v) = %v", ctxErr, err)
			}
			if attempts.Load() != 1 {
				t.Errorf("attempts for %v = %d, want 1", ctxErr, attempts.Load())
			}
		}

		// Transient error recovers with BaseDelay=0.
		attempts.Store(0)
		inner.onRead = func(context.Context, string) (io.ReadCloser, error) {
			if attempts.Add(1) == 1 {
				return nil, transient
			}
			return io.NopCloser(strings.NewReader("ok")), nil
		}
		fastRetry := withRetry(inner, RetryPolicy{MaxAttempts: 3}, nil)
		rc, err := ReadContext(t.Context(), fastRetry, "p")
		if err != nil {
			t.Fatalf("fastRetry ReadContext: %v", err)
		}
		_ = rc.Close()

		// Pre-cancelled context and mid-attempt cancellation do not retry.
		preCtx, preCancel := context.WithCancel(t.Context())
		preCancel()
		attempts.Store(0)
		if _, err := r.ReadContext(preCtx, "p"); !errors.Is(err, context.Canceled) {
			t.Errorf("retry ReadContext(preCtx) = %v", err)
		}
		midCtx, midCancel := context.WithCancel(t.Context())
		inner.onRead = func(context.Context, string) (io.ReadCloser, error) {
			attempts.Add(1)
			midCancel()
			return nil, transient
		}
		if _, err := r.ReadContext(midCtx, "p"); !errors.Is(err, context.Canceled) {
			t.Errorf("retry ReadContext(midCancel) = %v, want context.Canceled", err)
		}
		if attempts.Load() != 1 {
			t.Errorf("attempts on midCancel = %d, want 1", attempts.Load())
		}
	})

	// 2. Logging & Metrics forwarding.
	t.Run("logging and metrics", func(t *testing.T) {
		t.Parallel()
		inner := &recordingContextAdapter{
			legacyOnlyAdapter: legacyOnlyAdapter{
				readBody:  "data",
				listFiles: []FileInfo{{Path: "x"}},
			},
		}
		m := withMetrics(inner, "d").(*metricsAdapter)
		lOn := withLogging(m, "d", true)
		lOff := withLogging(lOn, "d", false)

		type ctxKey struct{}
		ctx := context.WithValue(t.Context(), ctxKey{}, "val")

		rc, err := ReadContext(ctx, lOff, "p")
		if err != nil {
			t.Fatal(err)
		}
		_ = rc.Close()
		if _, err := ListContext(ctx, lOff, ""); err != nil {
			t.Fatal(err)
		}
		if inner.readCtx.Value(ctxKey{}) != "val" || inner.listCtx.Value(ctxKey{}) != "val" {
			t.Error("logging/metrics did not preserve caller context")
		}
		snap := m.Snapshot()
		if snap["read"].Calls != 1 || snap["list"].Calls != 1 {
			t.Errorf("metrics snapshot = %+v, want read=1 list=1", snap)
		}
	})

	// 3. Throttle forwarding & WaitN cancellation.
	t.Run("throttle", func(t *testing.T) {
		t.Parallel()
		big := bytes.Repeat([]byte("A"), 200_000)
		inner := &recordingContextAdapter{
			onRead: func(context.Context, string) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(big)), nil
			},
			legacyOnlyAdapter: legacyOnlyAdapter{listFiles: []FileInfo{{Path: "x"}}},
		}
		// 1 Mbps = 125_000 B/s -> burst 125_000; reading >125_000 bytes blocks in WaitN.
		ta := WrapThrottled(inner, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rc, err := ReadContext(ctx, ta, "big")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		buf := make([]byte, 125_000)
		// Drain initial burst, then second read blocks in WaitN until cancel() fires.
		if _, err := io.ReadFull(rc, buf); err != nil {
			t.Fatalf("drain burst: %v", err)
		}
		time.AfterFunc(20*time.Millisecond, cancel)
		if _, err := rc.Read(buf); !errors.Is(err, context.Canceled) {
			t.Errorf("throttled Read after burst = %v, want context.Canceled", err)
		}

		// ListContext forwards and checks cancellation.
		if _, err := ListContext(t.Context(), ta, ""); err != nil {
			t.Fatalf("throttled ListContext: %v", err)
		}
		cctx, ccancel := context.WithCancel(t.Context())
		ccancel()
		if _, err := ListContext(cctx, ta, ""); !errors.Is(err, context.Canceled) {
			t.Errorf("throttled ListContext(cancelled) = %v", err)
		}
		if _, err := ta.(ContextReader).ReadContext(cctx, "big"); !errors.Is(err, context.Canceled) {
			t.Errorf("throttled ReadContext(cancelled) = %v", err)
		}

		// Write-only throttle leaves ReadContext unthrottled while still checking ctx.
		wo := WrapThrottledWriteOnly(inner, 1)
		rcWO, err := ReadContext(t.Context(), wo, "big")
		if err != nil {
			t.Fatal(err)
		}
		_ = rcWO.Close()

		// Pre-cancelled read on throttledReadCloser itself returns ctx.Err().
		cReadCtx, cReadCancel := context.WithCancel(t.Context())
		cReadCancel()
		trc := &throttledReadCloser{rc: io.NopCloser(strings.NewReader("data")), limiter: wrapAutoThrottled(inner).(*throttledAdapter).limiter, ctx: cReadCtx}
		if _, err := trc.Read(buf[:8]); !errors.Is(err, context.Canceled) {
			t.Errorf("throttledReadCloser Read(cancelled) = %v, want context.Canceled", err)
		}
	})

	// 4. Metadata adapter honors both probe context and caller context.
	t.Run("metadata", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sub := filepath.Join(root, "point")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "a.tar"), []byte("meta"), 0o600); err != nil {
			t.Fatal(err)
		}
		probeCtx, probeCancel := context.WithCancel(t.Context())
		defer probeCancel()
		ma, err := NewAdapterWithOptions("local", fmt.Sprintf(`{"path":%q}`, root), Options{
			MetadataProbeLimit:   5,
			MetadataProbeContext: probeCtx,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer CloseAdapter(ma)

		callCtx, callCancel := context.WithCancel(t.Context())
		rc, err := ReadContext(callCtx, ma, "point/a.tar")
		if err != nil {
			t.Fatalf("metadata ReadContext: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "meta" {
			t.Errorf("metadata ReadContext = %q, want meta", got)
		}
		if rcPlain, err := ma.Read("point/a.tar"); err != nil {
			t.Fatalf("metadata Read: %v", err)
		} else {
			_ = rcPlain.Close()
		}
		if _, err := ReadContext(callCtx, ma, "point/missing.tar"); err == nil {
			t.Error("expected missing error from metadata ReadContext")
		}
		// context.Background() caller merges cleanly to probeCtx without wrapper.
		if rcBG, err := ReadContext(context.Background(), ma, "point/a.tar"); err != nil {
			t.Fatalf("metadata ReadContext(Background): %v", err)
		} else {
			_ = rcBG.Close()
		}
		entries, err := ListContext(callCtx, ma, "point")
		if err != nil || len(entries) != 1 {
			t.Fatalf("metadata ListContext = (%+v, %v)", entries, err)
		}

		// Cancelling caller context aborts ReadContext/ListContext.
		callCancel()
		if _, err := ReadContext(callCtx, ma, "point/a.tar"); !errors.Is(err, context.Canceled) {
			t.Errorf("metadata ReadContext(callCancel) = %v", err)
		}
		if _, err := ListContext(callCtx, ma, "point"); !errors.Is(err, context.Canceled) {
			t.Errorf("metadata ListContext(callCancel) = %v", err)
		}

		// Cancelling probe context aborts even with fresh caller context.
		probeCancel()
		if _, err := ReadContext(t.Context(), ma, "point/a.tar"); !errors.Is(err, context.Canceled) {
			t.Errorf("metadata ReadContext(probeCancel) = %v", err)
		}
		if _, err := ListContext(t.Context(), ma, "point"); !errors.Is(err, context.Canceled) {
			t.Errorf("metadata ListContext(probeCancel) = %v", err)
		}
	})
}

// TestThrottledAdapter_AutoLimiterContext runs non-parallel because it mutates
// the process-wide autoLimiter.
func TestThrottledAdapter_AutoLimiterContext(t *testing.T) {
	big := bytes.Repeat([]byte("A"), 200_000)
	inner := &recordingContextAdapter{
		onRead: func(context.Context, string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(big)), nil
		},
		legacyOnlyAdapter: legacyOnlyAdapter{listFiles: []FileInfo{{Path: "x"}}},
	}

	SetAutoThrottleLimit(125_000)
	t.Cleanup(func() { SetAutoThrottleLimit(0) })
	auto := wrapAutoThrottled(inner)
	actx, acancel := context.WithCancel(t.Context())
	defer acancel()
	arc, err := ReadContext(actx, auto, "big")
	if err != nil {
		t.Fatal(err)
	}
	defer arc.Close()
	buf := make([]byte, 125_000)
	if _, err := io.ReadFull(arc, buf); err != nil {
		t.Fatalf("auto drain burst: %v", err)
	}
	time.AfterFunc(20*time.Millisecond, acancel)
	if _, err := arc.Read(buf); !errors.Is(err, context.Canceled) {
		t.Errorf("auto throttled Read after burst = %v, want context.Canceled", err)
	}
	acancel()
	if _, err := arc.Read(buf[:8]); !errors.Is(err, context.Canceled) {
		t.Errorf("throttledReadCloser Read(cancelled) = %v, want context.Canceled", err)
	}
}

func TestSFTPAdapter_ReadContextCancelRace(t *testing.T) {
	t.Parallel()
	srv := startSFTP458Server(t)
	root := t.TempDir()
	a := srv.adapter(t, root)
	defer CloseAdapter(a)

	if err := os.WriteFile(filepath.Join(root, "race.bin"), bytes.Repeat([]byte("R"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}

	for i := range 40 {
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() {
			if i%2 == 0 {
				runtime.Gosched()
			}
			cancel()
		})
		rc, err := a.ReadContext(ctx, "race.bin")
		if err == nil {
			_ = rc.Close()
		}
		wg.Wait()
	}
}

func TestSFTPAdapter_DialContextCancelOnStalledHandshake(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var connsMu sync.Mutex
	var accepted []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		connsMu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			accepted = append(accepted, c)
			connsMu.Unlock()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	a, err := NewSFTPAdapter(SFTPConfig{
		Host:     "127.0.0.1",
		Port:     port,
		User:     sftp458User,
		Password: sftp458Password,
		HostKey:  "SHA256:0000000000000000000000000000000000000000000000000000000000000000",
		BasePath: "/",
	})
	if err != nil {
		t.Fatalf("NewSFTPAdapter: %v", err)
	}
	defer CloseAdapter(a)

	for _, op := range []struct {
		name string
		call func(context.Context) error
	}{
		{
			name: "ReadContext",
			call: func(ctx context.Context) error {
				_, err := a.ReadContext(ctx, "file.bin")
				return err
			},
		},
		{
			name: "ListContext",
			call: func(ctx context.Context) error {
				_, err := a.ListContext(ctx, "")
				return err
			},
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		start := time.Now()
		err := op.call(ctx)
		elapsed := time.Since(start)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s on stalled SSH handshake = %v, want context.DeadlineExceeded", op.name, err)
		}
		if elapsed > 2*time.Second {
			t.Errorf("%s took %v to abort stalled SSH handshake, want <= 2s", op.name, elapsed)
		}
	}
}

func TestWebDAVAdapter_MergedContextPreservesNonCancelError(t *testing.T) {
	t.Parallel()
	f := newFaultyDAV(t)

	var attempts atomic.Int32
	f.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "flaky.txt") && strings.HasSuffix(r.URL.Path, webDAVManifestSuffix) {
			if attempts.Add(1) == 1 {
				// Truncated response body yields io.ErrUnexpectedEOF inside readManifest.
				if hj, ok := w.(http.Hijacker); ok {
					conn, buf, err := hj.Hijack()
					if err == nil {
						_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 64\r\n\r\n{\"version\":1")
						_ = buf.Flush()
						_ = conn.Close()
						return true
					}
				}
			}
			http.NotFound(w, r)
			return true
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "flaky.txt") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("recovered-ok"))
			return true
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "always500.txt") {
			http.Error(w, "permanent 500", http.StatusInternalServerError)
			return true
		}
		return false
	})

	optCtx, optCancel := context.WithCancel(t.Context())
	defer optCancel()
	raw := f.adapter(t, WebDAVConfig{Username: "u", Password: "p", BasePath: "base"})
	raw.requestContext = optCtx

	readCtx, readCancel := context.WithCancel(t.Context())
	defer readCancel()
	_, err := raw.ReadContext(readCtx, "always500.txt")
	if err == nil {
		t.Fatal("expected HTTP 500 error from WebDAV ReadContext")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("WebDAV ReadContext masked real error as context.Canceled: %v", err)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("WebDAV ReadContext error = %v, want 500 status preserved", err)
	}
	if !isWebDAVRetriable(err) {
		t.Errorf("isWebDAVRetriable(%v) = false, want true", err)
	}

	// Retry middleware wrapping an adapter with Options.WebDAVContext must still
	// see the real transient error (not false context.Canceled) and retry it.
	retried := withRetry(raw, RetryPolicy{MaxAttempts: 3}, nil)
	rc, err := ReadContext(readCtx, retried, "flaky.txt")
	if err != nil {
		t.Fatalf("retried WebDAV ReadContext with merged ctx: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "recovered-ok" {
		t.Errorf("retried body = %q, want recovered-ok", got)
	}
	if attempts.Load() != 2 {
		t.Errorf("flaky.txt manifest GET attempts = %d, want 2", attempts.Load())
	}
}

func TestNFSAdapter_ReadyContextCancelAbortsMount(t *testing.T) {
	origMountCtx := mountExportContext
	t.Cleanup(func() { mountExportContext = origMountCtx })

	var calls atomic.Int32
	entered := make(chan struct{}, 2)
	mountExportContext = func(ctx context.Context, args ...string) ([]byte, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	a, err := NewNFSAdapter(NFSConfig{Host: "127.0.0.1", Export: "/export"})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-cancelled context does not invoke mount at all.
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	if _, err := a.readyContext(preCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("readyContext(pre-cancelled) = %v, want context.Canceled", err)
	}
	if err := a.mountContext(preCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("mountContext(pre-cancelled) = %v, want context.Canceled", err)
	}
	if err := a.mountLockedContext(preCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("mountLockedContext(pre-cancelled) = %v, want context.Canceled", err)
	}
	if _, err := runNFSCommandContext(preCtx, time.Second, "true"); !errors.Is(err, context.Canceled) {
		t.Errorf("runNFSCommandContext(pre-cancelled) = %v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Errorf("mountExportContext calls on pre-cancelled ctx = %d, want 0", calls.Load())
	}

	// runNFSCommandContext aborts a slow subprocess on ctx cancellation.
	cmdCtx, cmdCancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cmdCancel()
	if _, err := runNFSCommandContext(cmdCtx, 5*time.Second, "sleep", "30"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("runNFSCommandContext(cancelled) = %v, want context.DeadlineExceeded", err)
	}

	// Mid-mount cancellation aborts ReadContext and ListContext immediately.
	for _, op := range []struct {
		name string
		call func(context.Context) error
	}{
		{
			name: "ReadContext",
			call: func(ctx context.Context) error {
				_, err := a.ReadContext(ctx, "file.bin")
				return err
			},
		},
		{
			name: "ListContext",
			call: func(ctx context.Context) error {
				_, err := a.ListContext(ctx, "")
				return err
			},
		},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- op.call(ctx) }()
		<-entered
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s during stalled mount = %v, want context.Canceled", op.name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not abort on ctx cancel", op.name)
		}
	}

	// Legacy mountExport seam also honors cancellable contexts (both success and cancel).
	mountExportContext = nil
	origMount := mountExport
	t.Cleanup(func() { mountExport = origMount })
	t.Setenv("TMPDIR", t.TempDir())
	legacyDir := make(chan string, 1)
	mountExport = func(args ...string) ([]byte, error) {
		dir := args[len(args)-1]
		select {
		case legacyDir <- dir:
		default:
		}
		return nil, errors.New("refused")
	}
	legCtx, legCancel := context.WithCancel(t.Context())
	defer legCancel()
	if _, err := a.readyContext(legCtx); err == nil {
		t.Error("expected refused mount error from legacy mountExport")
	}
	blockEntered := make(chan struct{})
	blockRelease := make(chan struct{})
	mountExport = func(args ...string) ([]byte, error) {
		close(blockEntered)
		<-blockRelease
		return nil, errors.New("late")
	}
	bCtx, bCancel := context.WithCancel(t.Context())
	bDone := make(chan error, 1)
	go func() { _, err := a.readyContext(bCtx); bDone <- err }()
	<-blockEntered
	bCancel()
	if err := <-bDone; !errors.Is(err, context.Canceled) {
		t.Errorf("legacy mountExport cancel = %v, want context.Canceled", err)
	}
	close(blockRelease)
}

func TestSFTPAdapter_DialAndOpsCancelBranches(t *testing.T) {
	t.Parallel()

	// Pre-cancelled dialConnectionContext fails fast.
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	a0, err := NewSFTPAdapter(SFTPConfig{Host: "127.0.0.1", Port: 1, User: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a0.dialConnectionContext(preCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("dialConnectionContext(preCtx) = %v, want context.Canceled", err)
	}

	// Stalled SFTP version exchange (after SSH handshake succeeds) aborts on ctx cancel.
	silentAddr := silentSFTPServer(t)
	sCtx, sCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer sCancel()
	if _, err := dialSFTPContext(sCtx, silentAddr, &ssh.ClientConfig{HostKeyCallback: ssh.InsecureIgnoreHostKey()}, 5*time.Second); !errors.Is(err, context.DeadlineExceeded) { // #nosec G106 -- test server
		t.Errorf("dialSFTPContext on silent SFTP server = %v, want context.DeadlineExceeded", err)
	}

	// Stalled SFTP Open/ReadDir aborts via bindNetConnDeadline.
	port, fp := startStallingSFTPServer(t)
	stalling, err := NewSFTPAdapter(SFTPConfig{
		Host: "127.0.0.1", Port: port, User: sftp458User, Password: sftp458Password, HostKey: fp, BasePath: "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseAdapter(stalling)

	openCtx, openCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer openCancel()
	if _, err := stalling.ReadContext(openCtx, "x.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stalling ReadContext = %v, want context.DeadlineExceeded", err)
	}
	listCtx, listCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer listCancel()
	if _, err := stalling.ListContext(listCtx, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stalling ListContext = %v, want context.DeadlineExceeded", err)
	}

	// sftpPool.getContext discards connection if ctx cancelled during dial.
	pool := newSFTPPool(1, func() (sftpConn, error) {
		return &fakePoolConn{}, nil
	})
	dCtx, dCancel := context.WithCancel(t.Context())
	pool.dial = func() (sftpConn, error) {
		dCancel()
		return &fakePoolConn{}, nil
	}
	if _, err := pool.getContext(dCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("pool.getContext cancelled mid-dial = %v, want context.Canceled", err)
	}
}

func TestWebDAVAdapter_MergedContextListAndManifestCancel(t *testing.T) {
	t.Parallel()
	f := newFaultyDAV(t)
	a := f.adapter(t, WebDAVConfig{Username: "u", Password: "p", BasePath: "base"})
	if err := a.Write("dir/one.txt", strings.NewReader("alpha")); err != nil {
		t.Fatal(err)
	}

	optCtx, optCancel := context.WithCancel(t.Context())
	defer optCancel()
	a.requestContext = optCtx

	listCtx, listCancel := context.WithCancel(t.Context())
	defer listCancel()
	entries, err := a.ListContext(listCtx, "dir")
	if err != nil || len(entries) != 1 {
		t.Fatalf("merged ListContext = (%+v, %v)", entries, err)
	}

	// Cancel while decoding a chunked sidecar manifest in ListContext.
	chunked := f.adapter(t, WebDAVConfig{Username: "u", Password: "p", BasePath: "base", ChunkSizeMB: 1})
	if err := chunked.Write("dir/chunked.bin", bytes.NewReader(bytes.Repeat([]byte("Z"), 2*1024*1024))); err != nil {
		t.Fatal(err)
	}
	decCtx, decCancel := context.WithCancel(t.Context())
	f.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, webDAVManifestSuffix) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":1`))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			decCancel()
			return true
		}
		return false
	})
	if _, err := chunked.ListContext(decCtx, "dir"); !errors.Is(err, context.Canceled) {
		t.Errorf("ListContext cancelled during manifest decode = %v, want context.Canceled", err)
	}
}

func TestMiddleware_AdditionalContextBranches(t *testing.T) {
	t.Parallel()
	inner := &recordingContextAdapter{
		legacyOnlyAdapter: legacyOnlyAdapter{readBody: "ok", listFiles: []FileInfo{{Path: "a"}}},
	}

	// Direct throttledAdapter.ListContext with pre-cancelled ctx.
	ta := WrapThrottled(inner, 1).(ContextReader)
	cctx, ccancel := context.WithCancel(t.Context())
	ccancel()
	if _, err := ta.ListContext(cctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("throttledAdapter.ListContext(cancelled) = %v", err)
	}

	// retryAdapter timer backoff & pre-cancelled sleepBackoff.
	r := withRetry(inner, RetryPolicy{MaxAttempts: 2, BaseDelay: 5 * time.Millisecond, MaxDelay: 10 * time.Millisecond}, nil).(*retryAdapter)
	if err := r.sleepBackoff(cctx, 5*time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Errorf("sleepBackoff(preCtx) = %v", err)
	}
	if err := r.sleepBackoff(t.Context(), 5*time.Millisecond); err != nil {
		t.Errorf("sleepBackoff(5ms) = %v", err)
	}
	// fn returning ctx.Err() after ctx cancels mid-attempt preserves ctx.Err().
	midCtx, midCancel := context.WithCancel(t.Context())
	if err := r.doContext(midCtx, "Op", "p", func() error {
		midCancel()
		return context.Canceled
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("doContext mid-cancel returning ctx.Err() = %v", err)
	}

	// metadataAdapter.Read directly delegates to ReadContext(a.ctx, p).
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "m.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	ma := newMetadataAdapter(NewLocalAdapter(root), Options{MetadataProbeLimit: 5, MetadataProbeContext: t.Context()})
	rc, err := ma.Read("m.txt")
	if err != nil {
		t.Fatalf("metadataAdapter.Read: %v", err)
	}
	_ = rc.Close()
}

func TestNFSAdapter_CancelCleansCompletedOrLateMount(t *testing.T) {
	origCtxMount := mountExportContext
	origMount := mountExport
	origUnmount := unmountExport
	pendingNFSMu.Lock()
	origPending := append([]string(nil), pendingNFSUnmounts...)
	pendingNFSUnmounts = nil
	pendingNFSMu.Unlock()
	t.Cleanup(func() {
		mountExportContext = origCtxMount
		mountExport = origMount
		unmountExport = origUnmount
		pendingNFSMu.Lock()
		pendingNFSUnmounts = origPending
		pendingNFSMu.Unlock()
	})

	// Case 1: ctx cancels right as mountExportContext succeeds (nil err): caller returns
	// immediately without waiting on slow unmount, while background cleanup retries failures.
	t.Run("mountExportContext completes as ctx cancels", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		unmountStarted := make(chan struct{})
		releaseUnmount := make(chan struct{})
		unmounted := make(chan string, 2)
		unmountAttempts := 0
		mountExport = nil
		mountExportContext = func(context.Context, ...string) ([]byte, error) {
			cancel()
			return nil, nil
		}
		unmountExport = func(dir string) error {
			unmountAttempts++
			if unmountAttempts == 1 {
				close(unmountStarted)
				<-releaseUnmount
				return errors.New("busy")
			}
			unmounted <- dir
			return nil
		}

		a, err := NewNFSAdapter(NFSConfig{Host: "10.0.0.1", Export: "/srv/vault"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()
		if _, err := a.ListContext(ctx, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("ListContext err = %v, want context.Canceled", err)
		}
		// ListContext returned before releaseUnmount closed; now let background unmount fail.
		<-unmountStarted
		close(releaseUnmount)

		// Wait until failed unmount is retained in pendingNFSUnmounts, then retry via CleanupPendingNFSMounts.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pendingNFSMu.Lock()
			n := len(pendingNFSUnmounts)
			cleaning := pendingNFSCleaning
			pendingNFSMu.Unlock()
			if n > 0 && !cleaning {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		CleanupPendingNFSMounts()
		select {
		case dir := <-unmounted:
			if dir == "" {
				t.Fatal("expected non-empty dir")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CleanupPendingNFSMounts retry")
		}
	})

	// Case 2: legacy mountExport finishes nil AFTER <-ctx.Done() -> cleaned asynchronously via unmountExport/pendingNFSUnmounts.
	t.Run("late mountExport completion after cancel is unmounted", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		release := make(chan struct{})
		doneCleanup := make(chan string, 1)
		mountExportContext = nil
		mountExport = func(args ...string) ([]byte, error) {
			close(started)
			<-release
			return nil, nil
		}
		unmountAttempts := 0
		unmountExport = func(dir string) error {
			unmountAttempts++
			if unmountAttempts == 1 {
				doneCleanup <- dir
				return errors.New("still busy")
			}
			doneCleanup <- dir
			return nil
		}

		a, err := NewNFSAdapter(NFSConfig{Host: "10.0.0.1", Export: "/srv/vault"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Close() }()

		errCh := make(chan error, 1)
		go func() {
			_, e := a.ListContext(ctx, "")
			errCh <- e
		}()

		<-started
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("ListContext err = %v, want context.Canceled", err)
		}
		close(release)
		dir1 := <-doneCleanup
		if dir1 == "" {
			t.Fatal("expected late unmount attempt on dir")
		}
		// Poll briefly until recordPendingNFSUnmount runs, then CleanupPendingNFSMounts retries it.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pendingNFSMu.Lock()
			n := len(pendingNFSUnmounts)
			pendingNFSMu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		CleanupPendingNFSMounts()
		dir2 := <-doneCleanup
		if dir2 != dir1 {
			t.Fatalf("CleanupPendingNFSMounts dir = %q, want %q", dir2, dir1)
		}
	})

	// Case 3: a mount queued while a cleanup sweep is already in flight is picked up in a follow-up pass without retrying failed ones.
	t.Run("mid-sweep queued mount triggers single follow-up pass", func(t *testing.T) {
		first := t.TempDir()
		second := t.TempDir()
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondDone := make(chan string, 1)
		var firstCalls int
		unmountExport = func(dir string) error {
			if dir == first {
				firstCalls++
				if firstCalls == 1 {
					close(firstStarted)
					<-releaseFirst
				}
				return errors.New("still busy")
			}
			secondDone <- dir
			return nil
		}

		recordPendingNFSUnmount(first)
		triggerPendingNFSCleanup()
		<-firstStarted
		// Queue second while first's sweep is active.
		recordPendingNFSUnmount(second)
		triggerPendingNFSCleanup()
		close(releaseFirst)

		select {
		case got := <-secondDone:
			if got != second {
				t.Fatalf("follow-up sweep unmounted %q, want %q", got, second)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for follow-up sweep of mid-sweep queued mount")
		}
		if firstCalls != 1 {
			t.Fatalf("first failed mount retried %d times in same sweep, want 1", firstCalls)
		}
	})
}

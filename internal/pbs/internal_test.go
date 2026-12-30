package pbs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pxar "github.com/pbs-plus/pxar"
	"github.com/pbs-plus/pxar/encoder"
	"github.com/pbs-plus/pxar/format"

	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

func newTestClient(t *testing.T, srv *pbstest.Server) *Client {
	t.Helper()
	c, err := New(Config{
		Host: srv.Host, Port: srv.Port, Datastore: srv.Datastore,
		TokenID: srv.TokenID, TokenSecret: srv.TokenSecret, Fingerprint: srv.Fingerprint,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// A cancel must not wait for each open request of a server that hangs.
func TestCancelWithHangingServer(t *testing.T) {
	defer func(d time.Duration) { settleTimeout = d }(settleTimeout)
	settleTimeout = time.Second
	srv := pbstest.New(t)
	b, err := newTestClient(t, srv).StartBackup(t.Context(), Ref{Group: Group{ID: "x"}, Time: 1_700_000_000})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx, cancel := context.WithCancel(t.Context())
	var start time.Time
	_, err = b.AddArchive(ctx, "a", func(_ context.Context, w *TreeWriter) error {
		if err := w.Add(Entry{Path: ".", Mode: fs.ModeDir}, nil); err != nil {
			return err
		}
		srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
			<-r.Context().Done()
			return true
		})
		start = time.Now()
		cancel()
		return nil
	})
	if took := time.Since(start); !errors.Is(err, context.Canceled) || took > 1800*time.Millisecond {
		t.Errorf("got %v after %v", err, took)
	}
	if err := b.Commit(t.Context()); err == nil {
		t.Error("the session was committed")
	}
}

// A server that answers pings but not a request must not hold a backup for ever.
// Only the archive that waits is lost, when the server works again after it.
func TestRequestWithoutAnAnswer(t *testing.T) {
	defer func(d time.Duration) { IdleTimeout = d }(IdleTimeout)
	IdleTimeout = 300 * time.Millisecond
	srv := pbstest.New(t)
	c := newTestClient(t, srv)
	ref := Ref{Group: Group{ID: "x"}, Time: 1_700_000_000}
	b, err := c.StartBackup(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	source := func(_ context.Context, w *TreeWriter) error {
		return errors.Join(w.Add(Entry{Path: ".", Mode: fs.ModeDir}, nil), w.Add(Entry{Path: "f", Mode: 0o600}, strings.NewReader("content")))
	}
	hang := func(path string, started bool) { // once
		var seen atomic.Bool
		srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != path || seen.Swap(true) {
				return false
			}
			if started {
				w.Header().Set("Content-Length", "1000")
				_, _ = w.Write([]byte("x"))
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
			return true
		})
	}
	hang("/dynamic_chunk", false)
	start := time.Now()
	if _, err := b.AddArchive(t.Context(), "stuck", source); err == nil || !strings.Contains(err.Error(), "did not respond for 300ms") {
		t.Errorf("error = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
	if _, err := b.AddArchive(t.Context(), "good", source); err != nil {
		t.Errorf("the next archive: %v", err)
	}
	if err := b.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	hang("/download", true)
	if _, err := c.OpenSnapshot(t.Context(), ref); err == nil || !strings.Contains(err.Error(), "did not respond for") {
		t.Errorf("a download that stops: %v", err)
	}
}

// Vault writes PXAR version 2 only. This builds what an older official client
// writes: version 1, with the contents in one stream, and special files.
func TestReadVersion1(t *testing.T) {
	srv := pbstest.New(t)
	c := newTestClient(t, srv)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ref := Ref{Group: Group{ID: "v1"}, Time: 1_700_000_000}
	b, err := c.StartBackup(t.Context(), ref)
	check(err)
	defer b.Close()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	w, err := b.openIndex(ctx, cancel, "old"+v1Suffix)
	check(err)
	now := time.Unix(1_600_000_000, 5)
	dir, file := pxar.DirMetadata(0o755).MtimeTime(now).Build(), pxar.FileMetadata(0o640).MtimeTime(now).Build()
	fifo, sock, dev := pxar.FIFOMetadata(0o600).Build(), pxar.SocketMetadata(0o600).Build(), pxar.DeviceMetadata(format.ModeIFCHR|0o600).Build()
	enc := encoder.NewEncoder(w, nil, &dir, nil)
	_, err = enc.AddFile(&file, "file", []byte("version one"))
	check(err)
	check(enc.AddFIFO(&fifo, "fifo"))
	check(enc.AddSocket(&sock, "sock"))
	check(enc.AddDevice(&dev, "null", format.Device{Major: 1, Minor: 3}))
	check(enc.Close())
	check(w.close(true))
	b.files, b.added = append(b.files, w.info()), 1
	check(b.Commit(t.Context()))

	s, err := c.OpenSnapshot(t.Context(), ref)
	check(err)
	defer s.Close()
	if got := s.Archives(); !slices.Equal(got, []string{"old"}) {
		t.Errorf("archives %q", got)
	}
	a, err := s.OpenArchive(t.Context(), "old")
	check(err)
	var modes []string
	check(a.Walk(t.Context(), func(e Entry, content io.Reader) error {
		modes = append(modes, e.Mode.String())
		if (content != nil) != (e.Path == "file") {
			t.Errorf("content of %q: %v", e.Path, content)
		}
		return nil
	}))
	if got := strings.Join(modes, " "); got != "drwxr-xr-x -rw-r----- prw------- Srw------- Drw-------" {
		t.Errorf("modes %s", got)
	}
	out := filepath.Join(t.TempDir(), "out")
	skipped, err := a.Extract(t.Context(), out)
	check(err)
	if !slices.Equal(skipped, []string{"fifo", "sock", "null"}) {
		t.Errorf("skipped %q", skipped)
	}
	info, err := os.Stat(filepath.Join(out, "file"))
	check(err)
	if raw, _ := os.ReadFile(filepath.Join(out, "file")); string(raw) != "version one" || !info.ModTime().Equal(now) {
		t.Errorf("file %q, %v", raw, info.ModTime())
	}
}

// PBS can be slow, for example during a garbage collection. Only after a cancel
// does Vault wait less than IdleTimeout for the answer to an index request.
func TestSlowIndexRequests(t *testing.T) {
	defer func(d time.Duration) { settleTimeout = d }(settleTimeout)
	settleTimeout = 50 * time.Millisecond
	srv := pbstest.New(t)
	b, err := newTestClient(t, srv).StartBackup(t.Context(), Ref{Group: Group{ID: "x"}, Time: 1_700_000_000})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/dynamic_") {
			time.Sleep(4 * settleTimeout)
		}
		return false
	})
	_, err = b.AddArchive(t.Context(), "a", func(_ context.Context, w *TreeWriter) error {
		return w.Add(Entry{Path: ".", Mode: fs.ModeDir}, nil)
	})
	if err != nil {
		t.Errorf("archive: %v", err)
	}
	if err := b.Commit(t.Context()); err != nil {
		t.Errorf("commit: %v", err)
	}
}

// The index says how much a chunk holds, so a small answer cannot become a lot
// of memory.
func TestChunkSizeIsChecked(t *testing.T) {
	zeros := make([]byte, 100<<20)
	raw, err := (*key)(nil).encode(nil, zeros)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := (*key)(nil).decodeChunk(raw, 1000); err == nil {
		t.Error("100 MiB were accepted for a chunk of 1000 bytes")
	}
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 32<<20 {
		t.Errorf("it used %d MiB", used>>20)
	}
	if _, err := (*key)(nil).decodeChunk(raw, len(zeros)+1); err == nil {
		t.Error("a chunk with fewer bytes than the index says was accepted")
	}
	if data, err := (*key)(nil).decodeChunk(raw, len(zeros)); err != nil || len(data) != len(zeros) {
		t.Errorf("%d bytes, %v", len(data), err)
	}
}

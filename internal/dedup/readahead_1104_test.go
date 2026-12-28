package dedup

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/tinkerologie/vault/internal/storage"
)

type rangeRead struct {
	path           string
	offset, length int64
}

// rangeRecorder records range reads, and can refuse or cut the larger ones.
type rangeRecorder struct {
	storage.Adapter
	reads []rangeRead
	large func(rc io.ReadCloser) (io.ReadCloser, error)
}

func (c *rangeRecorder) ReadRange(p string, off, length int64) (io.ReadCloser, error) {
	c.reads = append(c.reads, rangeRead{p, off, length})
	rc, err := c.Adapter.ReadRange(p, off, length)
	if err == nil && length >= readAheadMin && c.large != nil {
		return c.large(rc)
	}
	return rc, err
}

// readAheadRepo stores 150 chunks of 300 KB, 45 MB in two packs, and then five
// chunks in a pack each.
func readAheadRepo(t *testing.T) (*Repo, *rangeRecorder, []ID, [][]byte) {
	t.Helper()
	r, a, cleanup := NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	var ids []ID
	var plains [][]byte
	for i := range 155 {
		p := benchChunk(300<<10, i)
		id, err := r.Put(p)
		if err != nil {
			t.Fatal(err)
		}
		ids, plains = append(ids, id), append(plains, p)
		if i >= 149 {
			if err := r.Flush(); err != nil {
				t.Fatal(err)
			}
		}
	}
	c := &rangeRecorder{Adapter: a}
	r.adapter = c
	return r, c, ids, plains
}

type readAheadCheck func(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte)

// The checks share one repository: setting one up takes seconds on Windows.
func TestReadAhead(t *testing.T) {
	boom := errors.New("connection reset")
	r, c, ids, plains := readAheadRepo(t)
	for _, tc := range []struct {
		name  string
		check readAheadCheck
	}{
		{"in pack order needs few requests", readAheadInPackOrderNeedsFewRequests},
		{"out of order reads one chunk", readAheadOutOfOrderReadsOneChunk},
		{"skips unneeded chunks once in order", readAheadSkipsUnneededChunksOnceInOrder},
		{"follows several packs", readAheadFollowsSeveralPacks},
		{"keeps few packs", readAheadKeepsFewPacks},
		{"larger read refused", readAheadFails(func(rc io.ReadCloser) (io.ReadCloser, error) {
			_ = rc.Close()
			return nil, boom
		})},
		{"larger read cut off", readAheadFails(func(rc io.ReadCloser) (io.ReadCloser, error) {
			return io.NopCloser(io.LimitReader(rc, 100)), nil
		})},
		{"larger read broken", readAheadFails(func(rc io.ReadCloser) (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(io.LimitReader(rc, 1<<20), errReader{boom})), nil
		})},
		{"still finds a damaged chunk", readAheadStillFindsADamagedChunk}, // last: it damages a pack
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.ahead.packs, c.reads, c.large = nil, nil, nil
			r.sessionRead.Store(0)
			tc.check(t, r, c, ids, plains)
		})
	}
}

func wantChunk(t *testing.T, r *Repo, id ID, want []byte) {
	t.Helper()
	got, err := r.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("chunk content differs")
	}
}

func readAheadInPackOrderNeedsFewRequests(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte) {
	for i := range 150 {
		wantChunk(t, r, ids[i], plains[i])
	}
	if len(c.reads) > 12 {
		t.Fatalf("%d requests for 150 chunks", len(c.reads))
	}
	for _, read := range c.reads {
		if read.length > readAheadMax {
			t.Fatalf("read of %d bytes is over the limit", read.length)
		}
	}
	// Every byte that came from the destination counts. A chunk that a larger read
	// cut off is read again, so allow one chunk for each read.
	chunks := int64(150 * (300<<10 + minStoredChunkLen))
	if got := r.sessionRead.Load(); got < chunks || got > chunks+int64(len(c.reads))*(300<<10) {
		t.Fatalf("session read %d bytes for %d bytes of chunks", got, chunks)
	}
}

func readAheadOutOfOrderReadsOneChunk(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte) {
	for _, i := range []int{59, 40, 20, 22, 21, 23, 30, 25, 35, 5, 7, 6, 8} {
		wantChunk(t, r, ids[i], plains[i])
	}
	for _, read := range c.reads {
		if read.length > 300<<10+minStoredChunkLen {
			t.Fatalf("a random read fetched %d bytes", read.length)
		}
	}
}

func readAheadSkipsUnneededChunksOnceInOrder(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte) {
	for i := range 70 {
		if i > 2 && i%5 == 0 {
			continue // another file's chunk
		}
		wantChunk(t, r, ids[i], plains[i])
	}
	if len(c.reads) > 6 {
		t.Fatalf("%d requests", len(c.reads))
	}
}

func readAheadFollowsSeveralPacks(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte) {
	for i := range 30 {
		wantChunk(t, r, ids[i], plains[i])
		wantChunk(t, r, ids[100+i], plains[100+i])
	}
	if len(c.reads) > 10 {
		t.Fatalf("%d requests for 60 chunks in two packs", len(c.reads))
	}
}

func readAheadKeepsFewPacks(t *testing.T, r *Repo, _ *rangeRecorder, ids []ID, plains [][]byte) {
	for i := range ids {
		wantChunk(t, r, ids[i], plains[i])
	}
	if got := len(r.ahead.packs); got != readAheadPacks {
		t.Fatalf("%d packs in memory, want %d", got, readAheadPacks)
	}
}

// readAheadFails returns a check that reads 20 chunks while larger reads fail.
func readAheadFails(large func(rc io.ReadCloser) (io.ReadCloser, error)) readAheadCheck {
	return func(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte) {
		c.large = large
		for i := range 20 {
			wantChunk(t, r, ids[i], plains[i])
		}
		if len(c.reads) != 21 {
			t.Fatalf("%d requests for 20 chunks: the larger read was tried again", len(c.reads))
		}
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func readAheadStillFindsADamagedChunk(t *testing.T, r *Repo, c *rangeRecorder, ids []ID, plains [][]byte) {
	path, offset, _, err := r.idx.Locate(ids[10])
	if err != nil {
		t.Fatal(err)
	}
	c.Adapter.(*FakeAdapter).files[path][offset+50] ^= 1
	for i := range 20 {
		if i == 10 {
			if _, err := r.Get(ids[i]); err == nil {
				t.Fatal("a damaged chunk was returned")
			}
			continue
		}
		wantChunk(t, r, ids[i], plains[i])
	}
}

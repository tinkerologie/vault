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

// readAheadRepo stores n chunks of 300 KB, flushing after each of the splits.
func readAheadRepo(t *testing.T, n int, splits ...int) (*Repo, *rangeRecorder, []ID, [][]byte) {
	t.Helper()
	r, a, cleanup := NewTestRepoForEngine(t)
	t.Cleanup(cleanup)
	var ids []ID
	var plains [][]byte
	for i := range n {
		p := benchChunk(300<<10, i)
		id, err := r.Put(p)
		if err != nil {
			t.Fatal(err)
		}
		ids, plains = append(ids, id), append(plains, p)
		for _, s := range splits {
			if s == i {
				if err := r.Flush(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	c := &rangeRecorder{Adapter: a}
	r.adapter = c
	return r, c, ids, plains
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

func TestGetInPackOrderNeedsFewRequests(t *testing.T) {
	r, c, ids, plains := readAheadRepo(t, 150) // 45 MB in two packs
	for i := range ids {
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
	if got := r.sessionRead.Load(); got != int64(150*(300<<10+minStoredChunkLen)) {
		t.Fatalf("session read %d bytes", got)
	}
}

func TestGetOutOfOrderReadsOneChunk(t *testing.T) {
	r, c, ids, plains := readAheadRepo(t, 60)
	for i := len(ids) - 1; i >= 0; i -= 7 {
		wantChunk(t, r, ids[i], plains[i])
	}
	for _, read := range c.reads {
		if read.length > 300<<10+minStoredChunkLen {
			t.Fatalf("a random read fetched %d bytes", read.length)
		}
	}
}

func TestGetFollowsSeveralPacks(t *testing.T) {
	r, c, ids, plains := readAheadRepo(t, 60, 29)
	for i := range 30 {
		wantChunk(t, r, ids[i], plains[i])
		wantChunk(t, r, ids[30+i], plains[30+i])
	}
	if len(c.reads) > 10 {
		t.Fatalf("%d requests for 60 chunks in two packs", len(c.reads))
	}
}

func TestReadAheadKeepsFewPacks(t *testing.T) {
	r, _, ids, plains := readAheadRepo(t, 6, 0, 1, 2, 3, 4)
	for i := range ids {
		wantChunk(t, r, ids[i], plains[i])
	}
	if got := len(r.ahead.packs); got != readAheadPacks {
		t.Fatalf("%d packs in memory, want %d", got, readAheadPacks)
	}
}

func TestGetReadsTheChunkAloneWhenALargerReadFails(t *testing.T) {
	boom := errors.New("connection reset")
	for name, large := range map[string]func(io.ReadCloser) (io.ReadCloser, error){
		"refused": func(rc io.ReadCloser) (io.ReadCloser, error) { _ = rc.Close(); return nil, boom },
		"cut off": func(rc io.ReadCloser) (io.ReadCloser, error) {
			return io.NopCloser(io.LimitReader(rc, 100)), nil
		},
		"broken": func(rc io.ReadCloser) (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(io.LimitReader(rc, 1<<20), errReader{boom})), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c, ids, plains := readAheadRepo(t, 20)
			c.large = large
			for i := range ids {
				wantChunk(t, r, ids[i], plains[i])
			}
			if len(c.reads) != len(ids)+1 {
				t.Fatalf("%d requests for %d chunks: the larger read was tried again", len(c.reads), len(ids))
			}
		})
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestReadAheadStillFindsADamagedChunk(t *testing.T) {
	r, c, ids, plains := readAheadRepo(t, 20)
	path, offset, _, err := r.idx.Locate(ids[10])
	if err != nil {
		t.Fatal(err)
	}
	c.Adapter.(*FakeAdapter).files[path][offset+50] ^= 1
	for i := range ids {
		if i == 10 {
			if _, err := r.Get(ids[i]); err == nil {
				t.Fatal("a damaged chunk was returned")
			}
			continue
		}
		wantChunk(t, r, ids[i], plains[i])
	}
}

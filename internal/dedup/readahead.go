package dedup

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
)

// A remote destination answers each request after a delay, which can be longer
// than a second (#1104). A restore reads the chunks of a pack mostly in order,
// so Get reads further into a pack once it sees that happen.
const (
	// readAheadMin is the first larger read, and the longest gap between two
	// chunks that a restore may skip once it reads in order.
	readAheadMin = 4 << 20
	// readAheadMax bounds one read. With readAheadPacks it bounds the memory.
	readAheadMax = 8 << 20
	// readAheadPacks is how many packs are followed at once. Chunks of a file
	// that changed since the last backup alternate between an old and a new pack.
	readAheadPacks = 3
	// readAheadOff stops larger reads from a pack after one failed.
	readAheadOff = -1
)

// packWindow is the last read from one pack. data is never written to again,
// so a slice of it stays valid after the lock is gone.
type packWindow struct {
	path   string
	start  int64
	data   []byte
	next   int64 // where the last chunk ended
	window int64 // size of the last larger read; 0 before the first, readAheadOff after a failed one
}

// readAhead remembers where the last reads ended, newest pack first.
type readAhead struct {
	mu    sync.Mutex
	packs []*packWindow
}

// lookup returns the stored record at offset if an earlier read covers it.
// Otherwise it returns how much to read: 0 for the record alone.
func (a *readAhead) lookup(path string, offset, length int64) (record []byte, window int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.packs, func(w *packWindow) bool { return w.path == path })
	if i < 0 {
		return nil, 0
	}
	w := a.packs[i]
	a.packs = slices.Insert(slices.Delete(a.packs, i, i+1), 0, w)
	if from := offset - w.start; from >= 0 && from+length <= int64(len(w.data)) {
		w.next = offset + length
		return w.data[from : from+length : from+length], 0
	}
	// The first larger read needs a chunk that directly follows the last one, so
	// that the scattered reads of a mounted backup stay small. After that, chunks
	// that this restore does not need may lie in between.
	allowed := int64(0)
	if w.window > 0 {
		allowed = readAheadMin
	}
	if gap := offset - w.next; w.window == readAheadOff || gap < 0 || gap > allowed {
		return nil, 0
	}
	window = min(max(2*w.window, readAheadMin), readAheadMax)
	if window <= length {
		return nil, 0
	}
	return nil, window
}

// store remembers a read that ended with the record at offset. data is what a
// larger read returned, or nil.
func (a *readAhead) store(path string, offset, length int64, data []byte, window int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.packs = slices.DeleteFunc(a.packs, func(w *packWindow) bool {
		if w.path == path && w.window == readAheadOff {
			window = readAheadOff
		}
		return w.path == path
	})
	a.packs = slices.Insert(a.packs, 0, &packWindow{path: path, start: offset, data: data, next: offset + length, window: window})
	if len(a.packs) > readAheadPacks {
		a.packs[readAheadPacks] = nil
		a.packs = a.packs[:readAheadPacks]
	}
}

// readAheadRecord returns the stored record at offset from an earlier or a new
// larger read. It returns nil when the record should be read on its own, also
// after a larger read failed: damage elsewhere in the pack must not matter.
func (r *Repo) readAheadRecord(path string, offset, length int64) []byte {
	if length < minStoredChunkLen {
		return nil
	}
	record, window := r.ahead.lookup(path, offset, length)
	if record != nil || window == 0 {
		return record
	}
	data, err := r.readWindow(path, offset, window)
	if err != nil || int64(len(data)) < length {
		r.ahead.store(path, offset, length, nil, readAheadOff)
		return nil
	}
	r.ahead.store(path, offset, length, data, window)
	return data[:length:length]
}

// readWindow reads up to window bytes. A pack that ends earlier is no error.
func (r *Repo) readWindow(path string, offset, window int64) ([]byte, error) {
	rc, err := r.adapter.ReadRange(path, offset, window)
	if err != nil {
		return nil, fmt.Errorf("dedup: read ahead: %w", err)
	}
	defer rc.Close()
	data := make([]byte, window)
	n, err := io.ReadFull(rc, data)
	r.sessionRead.Add(int64(n))
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("dedup: read ahead: %w", err)
	}
	return data[:n], nil
}

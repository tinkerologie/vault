package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingAdapter is a minimal in-memory Adapter for tests. It accepts
// writes into a map and replays them on Read.
type recordingAdapter struct {
	data map[string][]byte
}

func newRecordingAdapter() *recordingAdapter {
	return &recordingAdapter{data: map[string][]byte{}}
}

func (r *recordingAdapter) Write(p string, body io.Reader) error {
	buf, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	r.data[p] = buf
	return nil
}
func (r *recordingAdapter) Read(p string) (io.ReadCloser, error) {
	b, ok := r.data[p]
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (r *recordingAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	b, ok := r.data[p]
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	if offset >= int64(len(b)) {
		return nil, io.EOF
	}
	end := min(offset+length, int64(len(b)))
	return io.NopCloser(bytes.NewReader(b[offset:end])), nil
}
func (r *recordingAdapter) Delete(p string) error                  { delete(r.data, p); return nil }
func (r *recordingAdapter) List(prefix string) ([]FileInfo, error) { return nil, nil }
func (r *recordingAdapter) Stat(p string) (FileInfo, error)        { return FileInfo{}, nil }
func (r *recordingAdapter) TestConnection() error                  { return nil }
func (r *recordingAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	return Capacity{}, errors.New("recordingAdapter: GetCapacity not used in throttle tests")
}
func (r *recordingAdapter) WriteFrom(p string, open func() (io.ReadCloser, error)) error {
	return streamWriteFrom(r, p, open)
}

func TestWrapThrottled_ZeroPassThrough(t *testing.T) {
	inner := newRecordingAdapter()
	got := WrapThrottled(inner, 0)
	if got != inner {
		t.Errorf("mbps=0 should return the same adapter, got wrapper")
	}
}

func TestWrapThrottled_NegativePassThrough(t *testing.T) {
	inner := newRecordingAdapter()
	got := WrapThrottled(inner, -5)
	if got != inner {
		t.Errorf("negative mbps should pass through, got wrapper")
	}
}

func TestWrapThrottled_NilAdapter(t *testing.T) {
	if got := WrapThrottled(nil, 10); got != nil {
		t.Errorf("nil inner must stay nil, got %T", got)
	}
}

// TestThrottled_Enforces16MbpsCap writes roughly 4 MB through a 16 Mbps cap
// (= 2 MB/s) and asserts wall time is at least ~1.5 s. We don't check an
// upper bound because CI runners vary; the lower bound is the cap working.
func TestThrottled_Enforces16MbpsCap(t *testing.T) {
	const sizeBytes = 4 * 1024 * 1024 // 4 MiB
	const mbps = 16                   // 2 MiB/s
	inner := newRecordingAdapter()
	throttled := WrapThrottled(inner, mbps)
	payload := strings.NewReader(strings.Repeat("x", sizeBytes))

	start := time.Now()
	if err := throttled.Write("k", payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	elapsed := time.Since(start)
	// 4 MiB at 2 MiB/s = ~2 s nominal. Burst capacity drains the first
	// 1 s of bytes without waiting, so we expect ~1 s real wait. Use
	// 0.8 s lower bound for CI slack.
	if elapsed < 800*time.Millisecond {
		t.Errorf("throttled write completed too fast (%s) for cap=%d Mbps over %d bytes", elapsed, mbps, sizeBytes)
	}
}

func TestThrottled_MetadataNotThrottled(t *testing.T) {
	// List/Stat/Delete/TestConnection should never block on the limiter.
	// We can't directly assert "no token consumed" but we can confirm
	// they complete in essentially zero time even with a tiny cap.
	inner := newRecordingAdapter()
	throttled := WrapThrottled(inner, 1) // 1 Mbps = 125 KB/s

	start := time.Now()
	for range 100 {
		_, _ = throttled.List("/")
		_, _ = throttled.Stat("/")
		_ = throttled.Delete("/missing")
		_ = throttled.TestConnection()
	}
	elapsed := time.Since(start)
	if elapsed > 100*time.Millisecond {
		t.Errorf("metadata ops should not be throttled; took %s for 400 calls", elapsed)
	}
}

// capacityStubAdapter is a minimal Adapter that returns a pre-configured
// Capacity from GetCapacity. Used only by the throttle passthrough test;
// recordingAdapter intentionally errors from GetCapacity to make any
// accidental "throttle returns garbage" bug loud, which would mask the
// pure passthrough property this test wants to assert.
type capacityStubAdapter struct {
	recordingAdapter
	cap Capacity
}

func (s *capacityStubAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	return s.cap, nil
}

func TestThrottled_GetCapacityPassthrough(t *testing.T) {
	// Capacity is a metadata operation: it must propagate the inner
	// adapter's value byte-for-byte without consuming the byte bucket
	// or mutating the result. A bandwidth cap of 5 Mbps would otherwise
	// be tempted to "scale" or transform the number — that's the bug
	// this test exists to catch.
	want := Capacity{
		TotalBytes: 1 << 40, // 1 TiB
		UsedBytes:  1 << 30, // 1 GiB
		FreeBytes:  (1 << 40) - (1 << 30),
		Source:     "stub",
		// ProbedAt left zero — equality compares the time-zero literal
	}
	inner := &capacityStubAdapter{
		recordingAdapter: *newRecordingAdapter(),
		cap:              want,
	}
	throttled := WrapThrottled(inner, 5) // 5 Mbps; should not affect Capacity
	got, err := throttled.GetCapacity(context.Background())
	if err != nil {
		t.Fatalf("GetCapacity: %v", err)
	}
	if got != want {
		t.Errorf("Capacity mutated by throttle:\n got:  %+v\n want: %+v", got, want)
	}
}

func TestThrottleForOtherClients(t *testing.T) {
	SetAutoThrottleLimit(0)
	t.Cleanup(func() { SetAutoThrottleLimit(0) })
	if NewThrottle(0).Rate() != 0 || NewThrottle(-1).Rate() != 0 || NewThrottle(8).Rate() != 1_000_000 {
		t.Error("Rate")
	}
	// The fixed limit is shared by all callers: 1.5 MB at 1 MB/s with a burst of
	// one second.
	fixed, counted := NewThrottle(8), AutoThrottleUploadedBytes()
	start := time.Now()
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Go(func() {
			for range 5 {
				if err := fixed.WaitN(t.Context(), 100_000, i > 0); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if took := time.Since(start); took < 450*time.Millisecond {
		t.Errorf("1.5 MB took %s", took)
	}
	if n := AutoThrottleUploadedBytes() - counted; n != 1_000_000 {
		t.Errorf("%d bytes counted as uploads, want only those of the two uploads", n)
	}

	// A client without a fixed limit follows the adaptive one, also when it
	// changes while the client is open.
	open := NewThrottle(0)
	SetAutoThrottleLimit(1_000_000)
	start = time.Now()
	if err := open.WaitN(t.Context(), 1_300_000, false); err != nil {
		t.Error(err)
	}
	if took := time.Since(start); took < 250*time.Millisecond {
		t.Errorf("the adaptive limit did not apply: %s", took)
	}

	// Neither a deadline nor a lower limit shows an error of the limiter.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := open.WaitN(ctx, 5_000_000, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want the deadline", err)
	}
	SetAutoThrottleLimit(4_000_000)
	lowered := time.AfterFunc(20*time.Millisecond, func() { SetAutoThrottleLimit(3_000_000) })
	defer lowered.Stop()
	if err := open.WaitN(t.Context(), 9_000_000, true); err != nil {
		t.Errorf("after a lower limit: %v", err)
	}
}

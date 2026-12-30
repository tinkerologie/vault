package pbs_test

import (
	"context"
	"io/fs"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/tinkerologie/vault/internal/pbs"
)

// testLimiter allows perSecond bytes, with a small burst, and counts them.
type testLimiter struct {
	*rate.Limiter
	up, down atomic.Int64
}

func newTestLimiter(perSecond int) *testLimiter {
	return &testLimiter{Limiter: rate.NewLimiter(rate.Limit(perSecond), 512<<10)}
}

func (l *testLimiter) Rate() float64 { return float64(l.Limit()) }

func (l *testLimiter) WaitN(ctx context.Context, n int, upload bool) error {
	if upload {
		l.up.Add(int64(n))
	} else {
		l.down.Add(int64(n))
	}
	return l.Limiter.WaitN(ctx, n)
}

// All chunks of a session share one limit, in both directions, and none of them
// waits so long that the server seems to hang (#1130).
func TestBandwidthLimit(t *testing.T) {
	const perSecond, size = 4 << 20, 12 << 20
	old := pbs.IdleTimeout
	pbs.IdleTimeout = 700 * time.Millisecond
	t.Cleanup(func() { pbs.IdleTimeout = old })
	_, tgt := newFake(t)
	limiter := newTestLimiter(perSecond)
	tgt.cfg.Limiter = limiter
	c, ref := connect(t, tgt.cfg), newRef(t)

	timed := func(direction string, moved *atomic.Int64, do func()) {
		t.Helper()
		start := time.Now()
		do()
		took := time.Since(start)
		if n := moved.Load(); n < size || n > size*11/10 {
			t.Errorf("%s: %d bytes counted, want about %d", direction, n, size)
		}
		// Only the lower bound is sure on a busy machine.
		if least := time.Duration(float64(size-1<<20) / perSecond * float64(time.Second)); took < least {
			t.Errorf("%s: %s for %d bytes, faster than the limit allows (%s)", direction, took, size, least)
		}
		t.Logf("%s: %.1f of %.1f MB/s", direction, float64(size)/took.Seconds()/1e6, float64(perSecond)/1e6)
	}
	b := begin(t, c, ref)
	timed("up", &limiter.up, func() {
		_, err := b.AddArchive(t.Context(), "big", oneFile(size))
		must(t, err)
	})
	must(t, b.Commit(t.Context()))
	s := open(t, c, ref)
	limiter.down.Store(0)
	timed("down", &limiter.down, func() { extract(t, s, "big") })
}

// A cancel does not wait for the limit.
func TestCancelAtTheLimit(t *testing.T) {
	_, tgt := newFake(t)
	tgt.cfg.Limiter = newTestLimiter(64 << 10)
	b := begin(t, connect(t, tgt.cfg), newRef(t))
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err := b.AddArchive(ctx, "big", oneFile(8<<20))
	wantErr(t, err, context.Canceled)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the cancel took %s", took)
	}
}

// oneFile has one file of data that does not compress.
func oneFile(size int64) pbs.Tree {
	return func(_ context.Context, w *pbs.TreeWriter) error {
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
			return err
		}
		return w.Add(pbs.Entry{Path: "big", Mode: 0o644, Size: size}, rand.NewChaCha8([32]byte{7}))
	}
}

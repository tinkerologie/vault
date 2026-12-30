package storage

import (
	"context"
	"io"

	"golang.org/x/time/rate"
)

// throttledAdapter wraps another Adapter and limits the bytes-per-second of
// every Read() body and Write() body to a shared token bucket. List, Stat,
// Delete, and TestConnection are pass-through — they're metadata operations
// and shouldn't count toward the bandwidth cap.
//
// The limit is symmetric (one bucket shared between upload and download)
// because users typically want a single "don't saturate my uplink" knob and
// most home backups push far more bytes than they pull. A per-direction cap
// would be useful for restic-style mirrored repositories but not for Vault's
// current backup/restore workflow.
type throttledAdapter struct {
	inner   Adapter
	limiter *rate.Limiter
	// dynamic marks the process-wide adaptive throttle wrapper (issue #237):
	// readers consult the runtime-tunable global limiter on every read and
	// count upload bytes for the control loop's external-traffic estimate.
	dynamic bool
	// writeOnly limits only Write/WriteFrom, leaving Read/ReadRange at full
	// speed. Used for local destinations, where the cap exists to leave
	// disk I/O headroom during backups — an urgent restore or verification
	// must never be slowed by a backup-time setting.
	writeOnly bool
}

// WrapThrottled returns adapter unchanged when mbps <= 0; otherwise wraps it
// in a throttled adapter capped at the requested rate in megabits per second.
//
// We use Mbits (not MiB) because that's the unit ISPs quote uplinks in, so
// "5" maps directly to "5 Mbps of my 50 Mbps connection". One token = one
// byte; the bucket holds 1 second of bytes (capacity = burst) so a slow read
// loop never starves on token underflow.
func WrapThrottled(adapter Adapter, mbps int) Adapter {
	if mbps <= 0 || adapter == nil {
		return adapter
	}
	return &throttledAdapter{inner: adapter, limiter: newLimiter(mbps)}
}

// WrapThrottledWriteOnly caps only writes, leaving reads (restores,
// verification, disaster recovery) at full speed. Used for local
// destinations (issue #237 follow-up).
func WrapThrottledWriteOnly(adapter Adapter, mbps int) Adapter {
	if mbps <= 0 || adapter == nil {
		return adapter
	}
	return &throttledAdapter{inner: adapter, limiter: newLimiter(mbps), writeOnly: true}
}

// newLimiter allows mbps megabits per second, with a burst of one second.
func newLimiter(mbps int) *rate.Limiter {
	bytesPerSec := float64(mbps) * 1_000_000 / 8
	return rate.NewLimiter(rate.Limit(bytesPerSec), int(bytesPerSec))
}

func (t *throttledAdapter) Write(p string, reader io.Reader) error {
	return t.inner.Write(p, &throttledReader{r: reader, limiter: t.limiter, dynamic: t.dynamic, countUpload: t.dynamic})
}

func (t *throttledAdapter) WriteFrom(p string, open func() (io.ReadCloser, error)) error {
	return t.inner.WriteFrom(p, func() (io.ReadCloser, error) {
		rc, err := open()
		if err != nil {
			return nil, err
		}
		return &throttledReadCloser{rc: rc, limiter: t.limiter, dynamic: t.dynamic, countUpload: t.dynamic}, nil
	})
}

func (t *throttledAdapter) Read(p string) (io.ReadCloser, error) {
	return t.ReadContext(context.Background(), p)
}

func (t *throttledAdapter) ReadContext(ctx context.Context, p string) (io.ReadCloser, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rc, err := ReadContext(ctx, t.inner, p)
	if err != nil {
		return nil, err
	}
	if t.writeOnly {
		return rc, nil
	}
	return &throttledReadCloser{rc: rc, limiter: t.limiter, dynamic: t.dynamic, ctx: ctx}, nil
}

func (t *throttledAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	rc, err := t.inner.ReadRange(p, offset, length)
	if err != nil {
		return nil, err
	}
	if t.writeOnly {
		return rc, nil
	}
	return &throttledReadCloser{rc: rc, limiter: t.limiter, dynamic: t.dynamic}, nil
}

func (t *throttledAdapter) Delete(p string) error { return t.inner.Delete(p) }
func (t *throttledAdapter) List(prefix string) ([]FileInfo, error) {
	return t.ListContext(context.Background(), prefix)
}

func (t *throttledAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ListContext(ctx, t.inner, prefix)
}
func (t *throttledAdapter) Stat(p string) (FileInfo, error) { return t.inner.Stat(p) }
func (t *throttledAdapter) TestConnection() error           { return t.inner.TestConnection() }

// throttledReader wraps an io.Reader and waits at the limiter before
// returning each chunk. The wait is sized to the actual bytes read so a
// reader that returns 4 KiB on a 5 Mbps cap (= ~625 KB/s) waits ~6.4 ms
// per read \xe2\x80\x94 imperceptible to the caller but enforces the cap.
type throttledReader struct {
	r           io.Reader
	limiter     *rate.Limiter
	dynamic     bool
	countUpload bool
}

// throttleChunk applies static and/or adaptive limiting to one read's bytes.
func throttleChunk(ctx context.Context, n int, limiter *rate.Limiter, dynamic, countUpload bool) error {
	if countUpload {
		autoUploaded.Add(int64(n))
	}
	if err := waitPaced(ctx, limiter, n); err != nil {
		return err
	}
	if dynamic {
		if err := waitPaced(ctx, currentAutoLimiter(), n); err != nil {
			return err
		}
	}
	return nil
}

// waitPaced blocks until the limiter has released n tokens. Reads larger
// than the burst (e.g. S3's multi-MiB part buffers) are paced in
// burst-sized chunks — a single WaitN(n > burst) errors immediately in
// x/time/rate, which would silently let the whole read through unthrottled.
func waitPaced(ctx context.Context, lim *rate.Limiter, n int) error {
	if lim == nil || n <= 0 {
		return nil
	}
	ctx = normalizeContext(ctx)
	for n > 0 {
		burst := lim.Burst()
		if burst < 1 {
			return nil
		}
		c := min(n, burst)
		// WaitN blocks until enough tokens accumulate. Burst capacity
		// equals one second of bytes so the very first read after a
		// quiet period drains the bucket without blocking; sustained
		// throughput is then capped at the configured rate.
		if err := lim.WaitN(ctx, c); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if c > lim.Burst() {
				continue // the adaptive limit was lowered meanwhile
			}
			// The limiter does not wait when the deadline comes first.
			if _, limited := ctx.Deadline(); limited {
				return context.DeadlineExceeded
			}
			return err
		}
		n -= c
	}
	return nil
}

// Throttle is the bandwidth limit of one Destination for a client that is no
// Adapter, such as the one for Proxmox Backup Server. Like the adapters of
// network storage it has the fixed limit of the Destination and the adaptive
// limit of the whole daemon, and it counts uploads for the adaptive one.
type Throttle struct{ limiter *rate.Limiter }

// NewThrottle returns a Throttle. Without a positive mbps, only the adaptive
// limit applies.
func NewThrottle(mbps int) *Throttle {
	if mbps <= 0 {
		return &Throttle{}
	}
	return &Throttle{limiter: newLimiter(mbps)}
}

// Rate is the fixed limit in bytes per second, or 0 without one.
func (t *Throttle) Rate() float64 {
	if t.limiter == nil {
		return 0
	}
	return float64(t.limiter.Limit())
}

// WaitN returns when n more bytes may move, or with the error of ctx. Callers
// that run at the same time share the limit.
func (t *Throttle) WaitN(ctx context.Context, n int, upload bool) error {
	return throttleChunk(ctx, n, t.limiter, true, upload)
}

func (tr *throttledReader) Read(p []byte) (int, error) {
	n, err := tr.r.Read(p)
	if n > 0 {
		_ = throttleChunk(context.Background(), n, tr.limiter, tr.dynamic, tr.countUpload)
	}
	return n, err
}

type throttledReadCloser struct {
	rc          io.ReadCloser
	limiter     *rate.Limiter
	dynamic     bool
	countUpload bool
	ctx         context.Context
}

func (trc *throttledReadCloser) Read(p []byte) (int, error) {
	if trc.ctx != nil {
		if err := trc.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := trc.rc.Read(p)
	if n > 0 {
		if waitErr := throttleChunk(trc.ctx, n, trc.limiter, trc.dynamic, trc.countUpload); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}

func (trc *throttledReadCloser) Close() error { return trc.rc.Close() }

// GetCapacity delegates to the inner adapter unchanged. Capacity is a
// metadata operation and is not subject to the throttle's byte budget.
//
// This is the final form (no further changes in Task 7).
func (t *throttledAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	return t.inner.GetCapacity(ctx)
}

// Close forwards to the wrapped adapter so CloseAdapter on the chain reaches a
// provider that holds resources (e.g. the SFTP connection pool).
func (t *throttledAdapter) Close() error {
	if c, ok := t.inner.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// RemoveEmptyDir forwards the optional dir-removal capability down the chain
// so the wrapped adapter returned by NewAdapter still satisfies the runner's
// empty-directory sweep assertion (#168).
func (t *throttledAdapter) RemoveEmptyDir(dir string) error {
	return forwardRemoveEmptyDir(t.inner, dir)
}

var _ ContextReader = (*throttledAdapter)(nil)

package storage

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"math/rand"
	"time"
)

// RetryPolicy controls the retry middleware. MaxAttempts<=1 means a single
// attempt. BaseDelay/MaxDelay of 0 make backoff instant (tests).
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// DefaultRetryPolicy is applied to network backends.
var DefaultRetryPolicy = RetryPolicy{MaxAttempts: 5, BaseDelay: time.Second, MaxDelay: 30 * time.Second}

type retryAdapter struct {
	inner  Adapter
	policy RetryPolicy
	sleep  func(time.Duration)
	diag   *DiagStats // optional; nil records nothing
}

// withRetry wraps inner with a retrying adapter that uses the given policy.
// Transient errors (as determined by classify) are retried with jittered
// exponential backoff; fatal errors fail immediately. Transient failures and
// retry attempts are recorded into diag, which may be nil.
func withRetry(inner Adapter, p RetryPolicy, diag *DiagStats) Adapter {
	if p.MaxAttempts <= 1 {
		p.MaxAttempts = 1
	}
	return &retryAdapter{inner: inner, policy: p, diag: diag}
}

// do executes fn, retrying on transient errors up to policy.MaxAttempts
// times. name is the operation ("Read") and object its path ("" for none).
func (r *retryAdapter) do(name, object string, fn func() error) error {
	return r.doContext(context.Background(), name, object, fn)
}

func (r *retryAdapter) doContext(ctx context.Context, name, object string, fn func() error) error {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	label := name
	if object != "" {
		label += " " + object
	}
	var err error
	for attempt := 1; attempt <= r.policy.MaxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		err = fn()
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return err
			}
			return ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !classify(err) {
			return err
		}
		retrying := attempt < r.policy.MaxAttempts
		r.diag.recordTransient(name, object, attempt, r.policy.MaxAttempts, err, retrying)
		if !retrying {
			if r.diag != nil {
				return &recordedError{err}
			}
			return err
		}
		d := r.backoff(attempt)
		log.Printf("storage: %s failed (attempt %d/%d), retrying in %v: %v",
			label, attempt, r.policy.MaxAttempts, d.Truncate(time.Millisecond), err)
		if sleepErr := r.sleepBackoff(ctx, d); sleepErr != nil {
			return sleepErr
		}
	}
	return err
}

func (r *retryAdapter) sleepBackoff(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.sleep != nil {
		r.sleep(d)
		return ctx.Err()
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// jitteredBackoff computes the jittered exponential delay for the given
// 1-based attempt. Returns 0 when BaseDelay is unset so tests run instantly.
func jitteredBackoff(p RetryPolicy, attempt int) time.Duration {
	if p.BaseDelay <= 0 {
		return 0
	}
	maxDelay := p.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 30 * time.Second
	}
	expF := float64(p.BaseDelay) * math.Pow(2, float64(attempt-1))
	if expF > float64(maxDelay) {
		expF = float64(maxDelay)
	}
	exp := int64(expF)
	if exp <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(exp + 1)) // #nosec G404 //nolint:gosec // jitter, not security
}

// backoff is a convenience wrapper around jitteredBackoff for retryAdapter.
func (r *retryAdapter) backoff(attempt int) time.Duration {
	return jitteredBackoff(r.policy, attempt)
}

// Write passes through directly without retry: the caller supplies a
// one-shot io.Reader that cannot be rewound after a partial read.
func (r *retryAdapter) Write(p string, reader io.Reader) error {
	return r.inner.Write(p, reader)
}

// WriteFrom retries the write on transient failures. open() is invoked once
// per attempt so each attempt starts with a fresh stream from the beginning.
func (r *retryAdapter) WriteFrom(p string, open func() (io.ReadCloser, error)) error {
	return r.do("WriteFrom", p, func() error { return r.inner.WriteFrom(p, open) })
}

func (r *retryAdapter) Read(p string) (io.ReadCloser, error) {
	return r.ReadContext(context.Background(), p)
}

func (r *retryAdapter) ReadContext(ctx context.Context, p string) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := r.doContext(ctx, "Read", p, func() error {
		var e error
		rc, e = ReadContext(ctx, r.inner, p)
		return e
	})
	return rc, err
}

func (r *retryAdapter) ReadRange(p string, off, length int64) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := r.do("ReadRange", p, func() error {
		var e error
		rc, e = r.inner.ReadRange(p, off, length)
		return e
	})
	return rc, err
}

func (r *retryAdapter) Delete(p string) error {
	return r.do("Delete", p, func() error { return r.inner.Delete(p) })
}

func (r *retryAdapter) List(prefix string) ([]FileInfo, error) {
	return r.ListContext(context.Background(), prefix)
}

func (r *retryAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	var out []FileInfo
	err := r.doContext(ctx, "List", prefix, func() error {
		var e error
		out, e = ListContext(ctx, r.inner, prefix)
		return e
	})
	return out, err
}

func (r *retryAdapter) Stat(p string) (FileInfo, error) {
	var fi FileInfo
	err := r.do("Stat", p, func() error { var e error; fi, e = r.inner.Stat(p); return e })
	return fi, err
}

func (r *retryAdapter) TestConnection() error {
	return r.do("TestConnection", "", func() error { return r.inner.TestConnection() })
}

// GetCapacity passes through without retry; callers control deadline via ctx.
func (r *retryAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	return r.inner.GetCapacity(ctx)
}

// Close forwards to the wrapped adapter so CloseAdapter on the chain reaches a
// provider that holds resources (e.g. the SFTP connection pool).
func (r *retryAdapter) Close() error {
	if c, ok := r.inner.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// RemoveEmptyDir forwards the optional dir-removal capability down the chain
// (#168). No retry: a non-empty directory is the expected stop condition for
// the sweep, not a transient fault.
func (r *retryAdapter) RemoveEmptyDir(dir string) error {
	return forwardRemoveEmptyDir(r.inner, dir)
}

var _ ContextReader = (*retryAdapter)(nil)

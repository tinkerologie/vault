package storage

import (
	"context"
	"io"
	"time"
)

type FileInfo struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	IsDir   bool      `json:"is_dir"`
}

type Adapter interface {
	Write(path string, reader io.Reader) error
	// WriteFrom writes the object at path, obtaining its content from open().
	// open() MUST return a fresh stream on every call so a wrapper (the retry
	// layer) can re-issue a failed write from the beginning. Used by the
	// backup upload path, where the source is a staged local file.
	WriteFrom(path string, open func() (io.ReadCloser, error)) error
	Read(path string) (io.ReadCloser, error)
	// ReadRange returns a stream limited to `length` bytes starting at
	// `offset`. Used by the dedup layer to fetch small slices of multi-MiB
	// pack files without downloading the whole object.
	//
	// Semantics:
	//   - offset >= file size MUST return an error.
	//   - A range that straddles EOF returns the bytes that exist; the
	//     reader surfaces io.EOF when exhausted (idiomatic io.Reader).
	//   - Closing the returned ReadCloser releases the underlying file
	//     handle / HTTP response body / context cancellation.
	ReadRange(path string, offset, length int64) (io.ReadCloser, error)
	Delete(path string) error
	List(prefix string) ([]FileInfo, error)
	Stat(path string) (FileInfo, error)
	TestConnection() error
	// GetCapacity returns the destination's space accounting. The
	// implementation MUST use the cheapest native API available to the
	// provider (statfs / RFC 4331 PROPFIND / SFTP statvfs / etc.).
	// Adapters whose protocol has no quota concept return a Capacity
	// with TotalBytes == 0; UsedBytes MAY still be populated via a
	// fallback (S3 sums object sizes via ListObjectsV2 pagination).
	//
	// The context honours the caller's deadline so callers can cap the
	// probe (the scheduler uses 60 s; ad-hoc UI refreshes use 30 s).
	GetCapacity(ctx context.Context) (Capacity, error)
}

// rangeReader pairs a length-limited reader with the closer for the
// underlying resource (file handle, HTTP response body, …). Shared by every
// adapter that exposes a `ReadAt`-style primitive so the Close on the
// returned ReadCloser actually releases the source.
type rangeReader struct {
	io.Reader
	closer io.Closer
}

func (r *rangeReader) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

// ContextReader is an optional interface implemented by adapters and middleware
// wrappers that support context-aware Read and List operations. Callers should
// use storage.ReadContext and storage.ListContext instead of type-asserting
// directly.
type ContextReader interface {
	ReadContext(ctx context.Context, path string) (io.ReadCloser, error)
	ListContext(ctx context.Context, prefix string) ([]FileInfo, error)
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// ReadContext opens path for reading while honoring ctx cancellation. When a
// implements ContextReader, it delegates to a.ReadContext; otherwise it checks
// ctx.Err() and falls back to a.Read.
func ReadContext(ctx context.Context, a Adapter, path string) (io.ReadCloser, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cr, ok := a.(ContextReader); ok {
		return cr.ReadContext(ctx, path)
	}
	return a.Read(path)
}

// ListContext lists entries under prefix while honoring ctx cancellation. When
// a implements ContextReader, it delegates to a.ListContext; otherwise it
// checks ctx.Err() and falls back to a.List.
func ListContext(ctx context.Context, a Adapter, prefix string) ([]FileInfo, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cr, ok := a.(ContextReader); ok {
		return cr.ListContext(ctx, prefix)
	}
	return a.List(prefix)
}

// CloseAdapter closes an adapter if it implements io.Closer.
// Safe to call on any Adapter; adapters without resources are no-ops.
func CloseAdapter(a Adapter) {
	if closer, ok := a.(io.Closer); ok {
		_ = closer.Close()
	}
}

// streamWriteFrom is the default WriteFrom for providers that have no native
// retry: open the source once and stream it through Write. Wrappers that add
// retry override WriteFrom instead of using this helper.
func streamWriteFrom(a Adapter, path string, open func() (io.ReadCloser, error)) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck
	return a.Write(path, rc)
}

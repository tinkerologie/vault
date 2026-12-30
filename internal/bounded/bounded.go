// Package bounded reads data Vault does not control, such as files on backup
// storage and replication peer responses, without letting it use unlimited
// memory. The limits sit far above anything a real backup produces, because a
// limit that refuses a real restore is worse than the problem it prevents.
package bounded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// ManifestBytes limits a run manifest or similar small JSON file. Manifests
	// hold per-item metadata, not per-file lists, and are normally kilobytes.
	ManifestBytes int64 = 256 << 20
	// IndexBytes limits a tar index sidecar, which has one entry per file at
	// roughly 200 bytes: about 20 million files per archive.
	IndexBytes int64 = 4 << 30
)

// ErrTooLarge means the input exceeded its limit.
var ErrTooLarge = errors.New("input exceeds the size limit")

// ReadAll is io.ReadAll that fails with ErrTooLarge past limit bytes.
func ReadAll(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}
	return data, nil
}

// DecodeJSON decodes one JSON value from r, failing with ErrTooLarge if the
// value runs past limit bytes. It streams, so nothing is buffered beyond what
// decoding the value needs.
func DecodeJSON(r io.Reader, limit int64, v any) error {
	lr := &io.LimitedReader{R: r, N: limit + 1}
	dec := json.NewDecoder(lr)
	err := dec.Decode(v)
	if (err != nil && lr.N <= 0) || dec.InputOffset() > limit {
		return fmt.Errorf("%w of %d bytes", ErrTooLarge, limit)
	}
	return err
}

// CheckJSON refuses a document with more than limit values with ErrTooLarge. A
// decoded value can need 50 times the memory of its text, such as an empty
// object, so a limit of the size alone does not bound the memory.
func CheckJSON(data []byte, limit int) error {
	values, quoted := 1, false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == '{' || c == '['):
			values++
		}
	}
	if values > limit {
		return fmt.Errorf("%w: more than %d values", ErrTooLarge, limit)
	}
	return nil
}

// WithContext returns a reader that fails with the cause of ctx once ctx ends, so
// that a long copy stops.
func WithContext(ctx context.Context, r io.Reader) io.Reader { return contextReader{ctx, r} }

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := context.Cause(c.ctx); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

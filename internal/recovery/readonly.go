package recovery

import (
	"context"
	"errors"
	"io"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// ErrReadOnly is returned by every mutating call on the recovery adapter.
// Recovery must never change the backup storage it reads from.
var ErrReadOnly = errors.New("recovery: backup storage is opened read-only")

// readOnlyAdapter forwards reads to a storage adapter and refuses writes and
// deletes, so no recovery code path — including shared runner and dedup code
// — can modify the backups being recovered.
type readOnlyAdapter struct {
	inner storage.Adapter
}

var (
	_ storage.Adapter       = readOnlyAdapter{}
	_ storage.ContextReader = readOnlyAdapter{}
	_ storage.ContextReader = metadataReadOnlyAdapter{}
)

func (a readOnlyAdapter) Write(string, io.Reader) error { return ErrReadOnly }

func (a readOnlyAdapter) WriteFrom(string, func() (io.ReadCloser, error)) error {
	return ErrReadOnly
}

func (a readOnlyAdapter) Delete(string) error { return ErrReadOnly }

func (a readOnlyAdapter) Read(p string) (io.ReadCloser, error) { return a.inner.Read(p) }

func (a readOnlyAdapter) ReadContext(ctx context.Context, p string) (io.ReadCloser, error) {
	return storage.ReadContext(ctx, a.inner, p)
}

func (a readOnlyAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	return a.inner.ReadRange(p, offset, length)
}

func (a readOnlyAdapter) List(prefix string) ([]storage.FileInfo, error) {
	return a.inner.List(prefix)
}

func (a readOnlyAdapter) ListContext(ctx context.Context, prefix string) ([]storage.FileInfo, error) {
	return storage.ListContext(ctx, a.inner, prefix)
}

func (a readOnlyAdapter) Stat(p string) (storage.FileInfo, error) { return a.inner.Stat(p) }

func (a readOnlyAdapter) TestConnection() error { return a.inner.TestConnection() }

func (a readOnlyAdapter) GetCapacity(ctx context.Context) (storage.Capacity, error) {
	return a.inner.GetCapacity(ctx)
}

// Close releases the wrapped adapter's connections, if it holds any.
func (a readOnlyAdapter) Close() error {
	storage.CloseAdapter(a.inner)
	return nil
}

type metadataReadOnlyAdapter struct {
	readOnlyAdapter
}

func (metadataReadOnlyAdapter) TestConnection() error { return ErrReadOnly }

func (metadataReadOnlyAdapter) Read(string) (io.ReadCloser, error) {
	return nil, ErrReadOnly
}

func (metadataReadOnlyAdapter) ReadContext(context.Context, string) (io.ReadCloser, error) {
	return nil, ErrReadOnly
}

func (metadataReadOnlyAdapter) ReadRange(string, int64, int64) (io.ReadCloser, error) {
	return nil, ErrReadOnly
}

// GetEvidence checks only recorded data and storage metadata.
func GetEvidence(ctx context.Context, database *db.DB, pointID int64, item runner.ItemSelection) (runner.RecoveryEvidence, error) {
	return runner.InspectRecovery(ctx, database, pointID, item, func(adapter storage.Adapter) runner.RecoveryMetadata {
		return metadataReadOnlyAdapter{readOnlyAdapter{inner: adapter}}
	})
}

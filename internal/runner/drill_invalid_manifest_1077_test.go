package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// An item whose manifest ID cannot be read may be deduplicated. A Restore
// Drill must fail it, not test whatever classic files lie beside it (#1077).
func TestDrillFailsOnInvalidManifestID(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	f.sidecar("p", "data", "data.tar"+engine.ListingSuffix, engine.TarIndexEntry{Path: "app.db"})
	f.raw("p", "pg", "database.sql", []byte("-- dump"))
	rp := f.point("p", "full", 0, `{"item_manifests":{"data":"not-an-id","pg":"not-an-id"}}`)

	if l, err := f.r.ListForDrill(ctx, rp, "data", "folder"); !errors.Is(err, db.ErrInvalidItemManifest) {
		t.Errorf("file list = %+v, %v; want ErrInvalidItemManifest", l, err)
	}
	if file, err := f.r.ExtractDumpForDrill(ctx, rp, "pg", t.TempDir()); !errors.Is(err, db.ErrInvalidItemManifest) {
		t.Errorf("dump = %q, %v; want ErrInvalidItemManifest", file, err)
	}
}

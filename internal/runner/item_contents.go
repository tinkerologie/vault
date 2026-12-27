package runner

import (
	"context"
	"fmt"
	"path"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

// ItemContents lists what one Backup Item holds at the last Restore Point of
// chain, which BuildRestoreChain returns, or the point alone when it is a full
// backup or holds the item deduplicated. It fills in q.Chain. The restore file
// picker and Restore Drills both list through it.
func (r *Runner) ItemContents(ctx context.Context, dest db.StorageDestination, chain []db.RestorePoint, q contents.Query) (contents.Listing, error) {
	classic := false
	q.Chain = make([]contents.Step, 0, len(chain))
	for _, rp := range chain {
		step := contents.Step{Dir: path.Join(rp.StoragePath, q.Name), Absent: !rpContainsItem(rp, q.Name)}
		if !step.Absent {
			id, deduplicated, err := rp.ItemManifest(q.Name)
			step.Err = err
			if deduplicated {
				manifest := dedup.ID(id)
				step.Manifest = &manifest
			}
			classic = classic || err == nil && !deduplicated
		}
		q.Chain = append(q.Chain, step)
	}

	reader := contents.Reader{Passphrase: r.ResolvePassphrase()}
	if classic {
		adapter, err := storage.NewAdapter(dest.Type, dest.Config)
		if err != nil {
			return contents.Listing{}, fmt.Errorf("adapter: %w", err)
		}
		defer storage.CloseAdapter(adapter)
		reader.Adapter = adapter
	}
	closeRepo := func() {}
	defer func() { closeRepo() }()
	reader.Manifests = func() (contents.Manifests, error) {
		get, closeFn, err := r.OpenDedupManifestsContext(ctx, dest)
		if err != nil {
			return nil, err
		}
		closeRepo = closeFn
		return get, nil
	}
	return reader.List(ctx, q)
}

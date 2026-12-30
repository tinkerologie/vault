package runner

import (
	"context"
	"fmt"
	"path"
	"slices"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/storage"
)

// itemReader reads what one Destination holds of Backup Items during one
// operation. It connects at most once, and reads nothing twice.
type itemReader struct {
	contents.Reader
	r    *Runner
	dest db.StorageDestination
	repo *dedup.Repo
}

// newItemReader makes a reader that opens the Destination when it is needed.
// The caller closes it.
func (r *Runner) newItemReader(ctx context.Context, dest db.StorageDestination) *itemReader {
	d := &itemReader{r: r, dest: dest}
	d.Passphrase = r.ResolvePassphrase()
	d.Manifests = func() (contents.Manifests, error) {
		repo, err := d.repository(ctx)
		if err != nil {
			return nil, err
		}
		return repo.GetManifest, nil
	}
	return d
}

func (d *itemReader) connect() error {
	if d.Adapter != nil {
		return nil
	}
	adapter, err := deststore.Open(d.dest, destsupport.Browse)
	if err != nil {
		return fmt.Errorf("adapter: %w", err)
	}
	d.Adapter = adapter
	return nil
}

func (d *itemReader) repository(ctx context.Context) (*dedup.Repo, error) {
	if d.repo != nil {
		return d.repo, nil
	}
	if err := d.dest.Check(destsupport.Deduplication); err != nil {
		return nil, fmt.Errorf("destination %q is not dedup-enabled: %w", d.dest.Name, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.connect(); err != nil {
		return nil, err
	}
	repo, err := d.r.openExistingDedupRepoContext(ctx, d.Adapter, d.dest)
	if err != nil {
		return nil, fmt.Errorf("open dedup repo: %w", err)
	}
	d.repo = repo
	return repo, nil
}

func (d *itemReader) close() {
	if d.Adapter != nil {
		storage.CloseAdapter(d.Adapter)
	}
}

// ItemContents lists what one Backup Item holds at the last Restore Point of
// chain, which BuildRestoreChain returns, or the point alone when it is a full
// backup or holds the item deduplicated. It fills in q.Chain. The restore file
// picker and Restore Drills both list through it.
func (r *Runner) ItemContents(ctx context.Context, dest db.StorageDestination, chain []db.RestorePoint, q contents.Query) (contents.Listing, error) {
	if isPBS(dest) {
		return pbsItemContents(ctx, dest, chain[len(chain)-1], q)
	}
	d := r.newItemReader(ctx, dest)
	defer d.close()
	return d.list(ctx, itemSteps(chain, q))
}

// itemSteps fills in q.Chain.
func itemSteps(chain []db.RestorePoint, q contents.Query) contents.Query {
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
		}
		q.Chain = append(q.Chain, step)
	}
	if q.Type == "container" {
		// A restore of a container's classic chain merges the archives of its
		// steps (stageContainerChainMerged). A deduplicated step has none, so
		// it adds nothing. The first classic run after one stores everything.
		for i := range q.Chain[:len(q.Chain)-1] {
			q.Chain[i].Unused = q.Chain[i].Manifest != nil
		}
	}
	return q
}

func (d *itemReader) list(ctx context.Context, q contents.Query) (contents.Listing, error) {
	if slices.ContainsFunc(q.Chain, func(s contents.Step) bool { return !s.Absent && s.Err == nil && s.Manifest == nil }) {
		if err := d.connect(); err != nil {
			return contents.Listing{}, err
		}
	}
	return d.List(ctx, q)
}

package runner

import (
	"log"
	"sync"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
)

// importedPathLookup returns a function that tells whether the Destination has
// a Restore Point at a storage path. It reads the database on first use.
func (r *Runner) importedPathLookup(destID int64) func(storagePath string) bool {
	paths := sync.OnceValue(func() map[string]bool {
		known := map[string]bool{}
		stored, err := r.db.ListRestorePointPathsForDest(destID)
		if err != nil {
			log.Printf("runner: import: list the restore points of destination %d: %v", destID, err)
		}
		for _, p := range stored {
			if norm, err := safepath.NormalizeRestorePointPath(p); err == nil {
				known[norm] = true
			}
		}
		return known
	})
	return func(storagePath string) bool { return paths()[storagePath] }
}

func jobItemKey(item db.JobItem) [2]string { return [2]string{item.ItemType, item.ItemName} }

// importedJobItems returns the items an import must not add to an existing Job:
// those it has, and those an earlier import brought, because a person has
// removed them since. ok is false when an import may add nothing at all: no
// import created the Job, or a person has saved it since.
func (r *Runner) importedJobItems(job db.Job, notes []db.ImportNote) (known map[[2]string]bool, ok bool) {
	known = map[[2]string]bool{}
	for _, p := range notes {
		ok = ok || p.CreatedJob
		for _, item := range buildImportJobItems(map[string]any{"items": p.ManifestItems, "item_sizes": p.ItemSizes}) {
			known[jobItemKey(item)] = true
		}
	}
	if !ok || !job.Unsaved() {
		return nil, false
	}
	items, err := r.db.GetJobItems(job.ID)
	if err != nil {
		log.Printf("runner: import: no items added to job %q: list its items: %v", job.Name, err)
		return nil, false
	}
	for _, item := range items {
		known[jobItemKey(item)] = true
	}
	return known, true
}

// addImportedJobItems adds the items of an import manifest that known does not
// hold to the Job, and to known.
func (r *Runner) addImportedJobItems(job db.Job, manifest map[string]any, known map[[2]string]bool) {
	for _, item := range buildImportJobItems(manifest) {
		if known[jobItemKey(item)] {
			continue
		}
		known[jobItemKey(item)] = true
		item.JobID = job.ID
		if _, err := r.db.AddJobItem(item); err != nil {
			log.Printf("runner: import: failed to add item %q for job %q: %v", item.ItemName, job.Name, err)
		}
	}
}

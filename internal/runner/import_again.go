package runner

import (
	"encoding/json"
	"log"

	"github.com/tinkerologie/vault/internal/db"
)

// A Backup Chain or Job can arrive in several imports: a backup that was
// locked or unreadable the first time is submitted again later (#1014). Every
// imported Restore Point therefore notes what a later import needs to
// complete the records.
const (
	// importMetaParentPath is the storage path of the parent a Restore Point
	// depends on.
	importMetaParentPath = "parent_storage_path"
	// importMetaCreatedJob is set when an import created the Job.
	importMetaCreatedJob = "import_created_job"
)

// importedPoint is what an import noted on a Restore Point.
type importedPoint struct {
	Imported      bool           `json:"imported"`
	ParentPath    string         `json:"parent_storage_path"`
	CreatedJob    bool           `json:"import_created_job"`
	ManifestItems []any          `json:"manifest_items"`
	ItemSizes     map[string]any `json:"item_sizes"`
}

func importedPointFrom(rp db.RestorePoint) importedPoint {
	var p importedPoint
	if json.Unmarshal([]byte(rp.Metadata), &p) != nil || !p.Imported {
		return importedPoint{}
	}
	return p
}

func jobItemKey(item db.JobItem) [2]string { return [2]string{item.ItemType, item.ItemName} }

// importedJobItems returns the items an import must not add to an existing Job:
// those it has, and those an earlier import brought, because a person has
// removed them since. ok is false when an import may add nothing at all: no
// import created the Job, or a person has saved it since.
func (r *Runner) importedJobItems(job db.Job, points []importedPoint) (known map[[2]string]bool, ok bool) {
	known = map[[2]string]bool{}
	for _, p := range points {
		ok = ok || p.CreatedJob
		for _, item := range buildImportJobItems(map[string]any{"items": p.ManifestItems, "item_sizes": p.ItemSizes}) {
			known[jobItemKey(item)] = true
		}
	}
	if !ok || !job.UpdatedAt.Equal(job.CreatedAt) {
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

package runner

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
)

// ErrAmbiguousRestoreItem refuses a restore to the original location when the
// Job holds that name more than once: the backup does not say which one it is.
var ErrAmbiguousRestoreItem = errors.New("more than one item of this Job has this name, so Vault cannot tell which original location this backup belongs to; choose a custom location")

// RestoreDestinations returns where each named item of one restore goes when
// the user chose destination. One item goes to it directly. Several get a
// folder each inside it, because the items would replace each other's files
// (#1037). The same names in the same order always give the same folders.
func RestoreDestinations(destination string, names []string) map[string]string {
	folders := make(map[string]string, len(names))
	for _, name := range names {
		folders[name] = destination
	}
	if destination == "" || len(folders) < 2 {
		return folders
	}
	used := make(map[string]bool, len(folders))
	for _, name := range names {
		if folders[name] != destination {
			continue
		}
		base, err := safepath.NormalizeComponent(filepath.Base(name))
		if err != nil {
			base = "item"
		}
		folder := base
		// An SMB share does not tell names apart by their case.
		for n := 2; used[strings.ToLower(folder)]; n++ {
			folder = fmt.Sprintf("%s (%d)", base, n)
		}
		used[strings.ToLower(folder)] = true
		folders[name] = filepath.Join(destination, folder)
	}
	return folders
}

// AmbiguousOriginalLocation reports whether items holds several items of this
// name and type that each take their original location from the Job.
func AmbiguousOriginalLocation(items []db.JobItem, name, itemType string) bool {
	if itemType != "folder" && itemType != "zfs" {
		return false
	}
	found := 0
	for _, item := range items {
		if item.ItemName == name && item.ItemType == itemType {
			found++
		}
	}
	return found > 1
}

// CheckOriginalLocation refuses an item whose original location the Job does
// not settle. A custom destination needs no original location.
func (r *Runner) CheckOriginalLocation(jobID int64, itemName, itemType, destination string) error {
	if destination != "" {
		return nil
	}
	items, err := r.db.GetJobItems(jobID)
	if err != nil {
		return fmt.Errorf("loading job items: %w", err)
	}
	if AmbiguousOriginalLocation(items, itemName, itemType) {
		return fmt.Errorf("%s: %w", itemName, ErrAmbiguousRestoreItem)
	}
	return nil
}

// checkLocationsPreflight reports a name that stands for several items, and
// the folder of each item when several go to one custom location.
func (r *Runner) checkLocationsPreflight(rp db.RestorePoint, opts PreflightRestoreOptions) (PreflightCheck, bool) {
	c := PreflightCheck{ID: "locations", Label: "Restore locations", Status: "ok"}
	for _, name := range opts.Items {
		if err := r.CheckOriginalLocation(rp.JobID, name, opts.ItemTypes[name], opts.Destination); err != nil {
			c.Status, c.Detail = "fail", err.Error()
			return c, true
		}
	}
	folders := RestoreDestinations(opts.Destination, opts.Items)
	if opts.Destination == "" || len(folders) < 2 {
		return PreflightCheck{}, false
	}
	lines := make([]string, 0, len(opts.Items))
	for _, name := range opts.Items {
		lines = append(lines, fmt.Sprintf("%s: %s", name, folders[name]))
	}
	c.Detail = "Each item gets its own folder. " + strings.Join(lines, ", ")
	return c, true
}

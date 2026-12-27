package runner

import (
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
)

// forwardFlashSettings copies a Flash Drive item's resolved scope settings
// into the engine item settings dst. It reports false, and leaves dst alone,
// for any other item, including custom folder items that point at /boot.
func forwardFlashSettings(dst map[string]any, itemType string, saved map[string]any) (flash.Options, bool) {
	if !flash.IsItem(itemType, saved) {
		return flash.Options{}, false
	}
	opts := flash.OptionsFrom(saved)
	dst[flash.SettingScope] = opts.Scope
	dst[flash.SettingIncludeLogs] = opts.IncludeLogs
	return opts, true
}

// flashScopeChanged reports whether parent captured item with a different
// Flash Drive scope than opts. Parents written before scopes existed were
// full-drive backups.
func flashScopeChanged(parent *db.RestorePoint, item db.JobItem, opts flash.Options) bool {
	if parent == nil {
		return false
	}
	prev, ok := flash.FromRestorePoint(*parent, item.ItemName, []db.JobItem{item})
	return ok && prev.Scope != opts.Scope
}

// flashItemsMeta returns the Flash Drive items of this run that were backed
// up successfully. succeeded is the Restore Point's item_types map, which
// holds only items that finished.
func flashItemsMeta(runs map[string]flash.Options, succeeded map[string]string) map[string]db.FlashItem {
	out := make(map[string]db.FlashItem, len(runs))
	for name, opts := range runs {
		if succeeded[name] == "folder" {
			out[name] = db.FlashItem(opts)
		}
	}
	return out
}

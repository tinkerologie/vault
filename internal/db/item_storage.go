package db

import (
	"path/filepath"
	"slices"
)

// StorageFolder is the folder below a Backup Run that holds the item's
// backup. The item type is not part of it, so a folder and a container with
// one name share it (#1045). Empty for an item that stores nothing.
func (i JobItem) StorageFolder() string {
	if i.IsCoordinateOnly() {
		return ""
	}
	return filepath.Join("/", i.ItemName)
}

// SplitSharedStorageFolders separates the items that keep a storage folder
// for themselves, the first of each folder, from those that would write into
// a folder an earlier item uses. owners[n] is the earlier item of shared[n].
// storedAs gives, for each Destination, the form in which it stores a folder:
// two folders that are one on any of them are shared.
func SplitSharedStorageFolders(items []JobItem, storedAs ...func(folder string) string) (kept, shared, owners []JobItem) {
	type place struct {
		destination int
		folder      string
	}
	owner := make(map[place]JobItem, len(items))
	for _, item := range items {
		folder := item.StorageFolder()
		if folder == "" {
			kept = append(kept, item)
			continue
		}
		places := []place{{-1, folder}}
		for n, form := range storedAs {
			places = append(places, place{n, form(folder)})
		}
		taken := slices.IndexFunc(places, func(p place) bool { _, ok := owner[p]; return ok })
		if taken >= 0 {
			shared = append(shared, item)
			owners = append(owners, owner[places[taken]])
			continue
		}
		for _, p := range places {
			owner[p] = item
		}
		kept = append(kept, item)
	}
	return kept, shared, owners
}

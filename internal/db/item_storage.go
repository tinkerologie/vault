package db

import "path/filepath"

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
func SplitSharedStorageFolders(items []JobItem) (kept, shared, owners []JobItem) {
	owner := make(map[string]JobItem, len(items))
	for _, item := range items {
		folder := item.StorageFolder()
		if folder == "" {
			kept = append(kept, item)
			continue
		}
		if first, taken := owner[folder]; taken {
			shared = append(shared, item)
			owners = append(owners, first)
			continue
		}
		owner[folder] = item
		kept = append(kept, item)
	}
	return kept, shared, owners
}

package db

import (
	"slices"
	"testing"
)

func TestUnconfirmedItems(t *testing.T) {
	t.Parallel()
	const items = `"manifest_items":[{"name":"b"},{"name":"a"},{"name":"b"},{"name":"known"},{}]`
	for metadata, want := range map[string][]string{
		`{"item_manifests":{"known":""},` + items + `}`: {"a", "b"},
		`{"item_sizes":{"known":1},` + items + `}`:      nil, // the sizes name every item that succeeded
		`{bad`: nil,
	} {
		if got := (RestorePoint{Metadata: metadata}).UnconfirmedItems(); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", metadata, got, want)
		}
	}
}

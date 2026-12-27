package runner

import (
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// Two deduplicated Destinations must not share a repository, so every spelling
// of the default folder is one location.
func TestStorageLocationOfGoogleDrive(t *testing.T) {
	at := func(config string) string {
		return StorageLocation(db.StorageDestination{Type: "gdrive", Config: config})
	}
	want := at(`{"base_path":"Vault"}`)
	for _, same := range []string{`{}`, `{"base_path":""}`, `{"base_path":" /Vault/ "}`, `{"base_path":"."}`, `{"base_path":"./Vault"}`, `{"base_path":"a//../Vault/."}`, `{"path":"ignored"}`, `{"refresh_token":"another"}`} {
		if at(same) != want {
			t.Errorf("%s is another location than the default folder", same)
		}
	}
	for _, other := range []string{`{"base_path":"Other"}`, `{"client_id":"mine"}`} {
		if at(other) == want {
			t.Errorf("%s is the same location as the default folder", other)
		}
	}
}

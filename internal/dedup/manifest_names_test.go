package dedup

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// Names that are not valid UTF-8 stay apart and come back byte for byte (#1034).
func TestManifestKeepsNamesThatAreNotUTF8(t *testing.T) {
	uid := 99
	m := Manifest{
		Version: ManifestVersion,
		Item:    "item",
		Files: map[string]ManifestEntry{
			"caf\xe9":             {IsDir: true},
			"caf\xe9/a.txt":       {Size: 1, UID: &uid, GID: &uid},
			"caf\xe8/a.txt":       {Size: 2},
			"caf\uFFFDE9/a.txt":   {Size: 3}, // the readable form of the first
			"caf\u00e9/plain.txt": {Size: 4},
		},
		Links: map[string]ManifestLink{"l\xff": {Target: "t\xfe"}, "l\xfe": {Target: "u"}},
		Root:  &ManifestEntry{Mode: 0o750, UID: &uid, GID: &uid},
	}
	body, err := m.EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(body) {
		t.Fatal("stored manifest is not valid UTF-8")
	}
	got, err := DecodeManifest(body)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, m) {
		t.Fatalf("decoded manifest differs:\n got %+v\nwant %+v", got, m)
	}
	if again, _ := m.EncodeJSON(); string(again) != string(body) {
		t.Fatal("the same tree gave two different manifests")
	}

	// A release that does not know name_raw still sees every file.
	var older struct {
		Files map[string]struct {
			Size int64 `json:"size"`
		} `json:"files"`
		Links map[string]any `json:"links"`
	}
	if err := json.Unmarshal(body, &older); err != nil || len(older.Files) != len(m.Files) || len(older.Links) != len(m.Links) {
		t.Fatalf("older release sees %d files and %d links, %v", len(older.Files), len(older.Links), err)
	}
}

func TestManifestWithValidNamesIsStoredAsBefore(t *testing.T) {
	body, err := Manifest{Version: 1, Item: "i", Files: map[string]ManifestEntry{"a": {Mode: 420, ModTime: "t", Size: 1}}}.EncodeJSON()
	if want := `{"version":1,"item":"i","files":{"a":{"mode":420,"modtime":"t","size":1}}}`; err != nil || string(body) != want {
		t.Fatalf("got %s, %v; want %s", body, err, want)
	}
}

func TestManifestRefusesTwoEntriesForOneName(t *testing.T) {
	for _, files := range []string{
		`{"a":{"name_raw":"eA=="},"b":{"name_raw":"eA=="}}`,
		`{"x":{},"b":{"name_raw":"eA=="}}`,
	} {
		if _, err := DecodeManifest([]byte(`{"version":1,"files":` + files + `}`)); err == nil || !strings.Contains(err.Error(), "two entries") {
			t.Errorf("%s: %v", files, err)
		}
	}
}

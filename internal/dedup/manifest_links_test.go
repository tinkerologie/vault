package dedup

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"
)

// manifestBeforeLinks is the manifest as releases before the link record
// decode it.
type manifestBeforeLinks struct {
	Version   int                      `json:"version"`
	Item      string                   `json:"item"`
	Files     map[string]ManifestEntry `json:"files"`
	Installer *ManifestEntry           `json:"installer,omitempty"`
}

func TestManifestLinksAreInvisibleToEarlierReleases(t *testing.T) {
	uid, gid := 99, 100
	m := Manifest{
		Version: ManifestVersion,
		Item:    "appdata",
		Files: map[string]ManifestEntry{
			"dir":     {IsDir: true, Mode: 0o755},
			"dir/a":   {Size: 3, Mode: 0o644, Chunks: []ID{{1}}},
			"empty":   {Mode: 0o600},
			"another": {Size: 1, Chunks: []ID{{2}}},
		},
		Links: map[string]ManifestLink{
			"dir/link": {Target: "a", ModTime: "2026-01-02T03:04:05Z", UID: &uid, GID: &gid},
			"dangling": {Target: "/config/gone"},
		},
	}
	encoded, err := m.EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}
	var old manifestBeforeLinks
	if err := json.Unmarshal(encoded, &old); err != nil {
		t.Fatalf("an earlier release cannot decode the manifest: %v", err)
	}
	// An unraised version is what lets every release read the manifest.
	if old.Version != 1 || !reflect.DeepEqual(old.Files, m.Files) {
		t.Errorf("earlier release reads version %d and files %+v, want version 1 and %+v", old.Version, old.Files, m.Files)
	}
	for link := range m.Links {
		if _, ok := old.Files[link]; ok {
			t.Errorf("earlier release would restore link %q as a file", link)
		}
	}

	now, err := DecodeManifest(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(now, m) {
		t.Errorf("round trip = %+v, want %+v", now, m)
	}
	if u, g := now.Links["dir/link"].Owner(); u != 99 || g != 100 {
		t.Errorf("owner = %d:%d, want 99:100", u, g)
	}
	if u, g := now.Links["dangling"].Owner(); u != -1 || g != -1 {
		t.Errorf("unknown owner = %d:%d, want -1:-1", u, g)
	}
}

// Linux file names are bytes. A target in another encoding must not be
// altered by the JSON form.
func TestManifestLinkKeepsTargetBytes(t *testing.T) {
	for _, target := range []string{"plain", "unic\u00f6de", "latin1-\xf6\xff", "\ufffd"} {
		encoded, err := Manifest{Links: map[string]ManifestLink{"l": {Target: target}}}.EncodeJSON()
		if err != nil {
			t.Fatal(err)
		}
		m, err := DecodeManifest(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Links["l"].Target; got != target {
			t.Errorf("target = %q, want %q", got, target)
		}
	}
	if _, err := DecodeManifest([]byte(`{"links":{"l":{"target":7}}}`)); err == nil {
		t.Error("a link with a numeric target was accepted")
	}
}

func TestValidateLinks(t *testing.T) {
	for name, tc := range map[string]struct {
		links []string
		files []string
		ok    bool
	}{
		"no links":                {files: []string{"a", "../odd"}, ok: true},
		"valid":                   {links: []string{"l", "d/l", "..name", "c:", ` spaced `, `back\slash`}, files: []string{"d", "d/f", "l2", "link/x"}, ok: true},
		"empty path":              {links: []string{""}},
		"the root":                {links: []string{"."}},
		"parent":                  {links: []string{"../l"}},
		"absolute":                {links: []string{"/etc/l"}},
		"not clean":               {links: []string{"d//l"}},
		"dot segment":             {links: []string{"./l"}},
		"inner parent":            {links: []string{"d/../l"}},
		"NUL":                     {links: []string{"a\x00b"}},
		"also a file":             {links: []string{"d/x"}, files: []string{"d/x"}},
		"also a file, not clean":  {links: []string{"d/x"}, files: []string{"d/./x"}},
		"file below a link":       {links: []string{"d"}, files: []string{"d/sub/f"}},
		"link below a link":       {links: []string{"d", "d/sub/l"}},
		"file below, not clean":   {links: []string{"d"}, files: []string{"./d/f"}},
		"absolute file unrelated": {links: []string{"d"}, files: []string{"/d/f"}, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := Manifest{Links: map[string]ManifestLink{}, Files: map[string]ManifestEntry{}}
			for _, l := range tc.links {
				m.Links[l] = ManifestLink{Target: "x"}
			}
			for _, f := range tc.files {
				m.Files[f] = ManifestEntry{}
			}
			err := m.ValidateLinks()
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrInvalidLinks) {
				t.Errorf("ValidateLinks(links %q, files %q) = %v, want ok = %v",
					slices.Collect(maps.Keys(m.Links)), slices.Collect(maps.Keys(m.Files)), err, tc.ok)
			}
		})
	}
}

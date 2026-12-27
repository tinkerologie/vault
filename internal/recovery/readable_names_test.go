package recovery

import (
	"testing"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/dedup"
)

// Two names that read the same stay two files, and links follow the files to
// their recovered names (#1034).
func TestWalkDedupKeepsReadableNamesApart(t *testing.T) {
	m := dedup.Manifest{
		Version: dedup.ManifestVersion,
		Files: map[string]dedup.ManifestEntry{
			"r\xe9.txt":            {Size: 1},
			"r\uFFFDE9.txt":        {Size: 2},
			"d\xff/in":             {Size: 3},
			"d\uFFFDFF/in":         {Size: 4},
			"plain":                {Size: 5},
			"\uFFFDE9\xff":         {Size: 6},
			"\xe9\uFFFDFF":         {Size: 7},
			"r\uFFFDE9.txt~/below": {Size: 8},
		},
		Links: map[string]dedup.ManifestLink{
			"to-raw":     {Target: "r\xe9.txt"},
			"to-literal": {Target: "r\uFFFDE9.txt"},
			"d\xff/up":   {Target: "../plain"},
			"d\xff/side": {Target: "in"},
			"to-plain":   {Target: "./plain"},
			"outside":    {Target: "../\xe9"},
			"absolute":   {Target: "/x\xe9"},
		},
	}
	files, links := map[string]int64{}, map[string]string{}
	err := walkDedup(nil, "folder", m, dedupVisitor{entry: func(_, p string, e dedup.ManifestEntry) error {
		if _, twice := files[p]; twice {
			t.Errorf("%q is written twice", p)
		}
		files[p] = e.Size
		return nil
	}, link: func(_, p string, l dedup.ManifestLink) error {
		links[p] = l.Target
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(m.Files) {
		t.Fatalf("%d files came back of %d: %v", len(files), len(m.Files), files)
	}
	for p := range files {
		if !utf8.ValidString(p) {
			t.Errorf("%q is not readable", p)
		}
	}
	if files["r\uFFFDE9.txt"] != 2 || files["d\uFFFDFF/in"] != 4 || files["plain"] != 5 {
		t.Errorf("a valid name did not keep its file: %v", files)
	}
	if got := files[links["to-raw"]]; got != 1 {
		t.Errorf("to-raw leads to %q (%d)", links["to-raw"], got)
	}
	if got := files[links["to-literal"]]; got != 2 {
		t.Errorf("to-literal leads to %q (%d)", links["to-literal"], got)
	}
	for link, want := range map[string]string{"to-plain": "./plain", "outside": "../\xe9", "absolute": "/x\xe9"} {
		if links[link] != want {
			t.Errorf("%s = %q, want %q", link, links[link], want)
		}
	}
	dir := ""
	for p, size := range files {
		if size == 3 {
			dir = p[:len(p)-len("in")]
		}
	}
	if links[dir+"up"] != "../plain" || links[dir+"side"] != "in" {
		t.Errorf("links in %q: %v", dir, links)
	}
}

func TestReadableNamesLinkBetweenRenamedFolders(t *testing.T) {
	n := newReadableNames()
	n.add([]string{"a\xff/link", "b\xfe/file", "a\uFFFDFF"})
	if got := n.target("a\xff/link", "../b\xfe/file"); got != "../b\uFFFDFE/file" {
		t.Errorf("target = %q", got)
	}
	if got := n.target("a\xff/link", "sub/../file"); got != "sub/../file" {
		t.Errorf("target through a folder that may be a link = %q", got)
	}
	if got := n.target("a\xff/link", "."); got != "." {
		t.Errorf("own folder = %q", got)
	}
	n.add([]string{"b\uFFFDFE/file"})
	if n.show("b\uFFFDFE/file") == n.show("b\xfe/file") {
		t.Error("a later manifest reuses a name")
	}
}

// An older step does not write a path that the chosen point has as another
// kind of entry (#1032).
func TestStaleComparesTheKindOfEntry(t *testing.T) {
	x := &extractor{older: true, covered: map[string]bool{"": true}, listed: map[string]listedKind{
		"file": {linkKnown: true}, "dir": {dir: true, linkKnown: true}, "link": {link: true, linkKnown: true}, "unknown": {},
	}}
	for _, tt := range []struct {
		name        string
		dir, link   bool
		mustNotCome bool
	}{
		{"file", false, false, false},
		{"file", false, true, true},
		{"file", true, false, true},
		{"link", false, true, false},
		{"link", false, false, true},
		{"dir", true, false, false},
		{"dir", false, true, true},
		{"unknown", false, true, false},
		{"unknown", false, false, false},
		{"gone", false, false, true},
	} {
		if got := x.stale("", tt.name, tt.dir, tt.link); got != tt.mustNotCome {
			t.Errorf("stale(%s, dir %v, link %v) = %v", tt.name, tt.dir, tt.link, got)
		}
	}
}

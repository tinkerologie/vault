package recovery

import (
	"archive/tar"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/engine"
)

// One run can hold some volumes in full and only the changes of others. Recovery
// gives back what each held at that run: nothing that was deleted, and nothing of
// what an older run held under a mount that has changed its kind since (#1084).
func TestExtractStepWithFullAndIncrementalVolumes(t *testing.T) {
	t.Parallel()
	c := Item{Name: "app", Type: "container"}
	body := func(files ...string) string {
		var entries []tarEntry
		for _, f := range files {
			name, content, _ := strings.Cut(f, "=")
			entries = append(entries, tarEntry{name: name, body: content, typ: tar.TypeReg})
		}
		return buildTar(t, entries)
	}
	list := func(names ...string) string {
		var files []string
		for _, n := range names {
			files = append(files, `{"path":"`+n+`","size":1,"mode":"0644"}`)
		}
		return `{"version":1,"links_marked":true,"files":[` + strings.Join(files, ",") + `]}`
	}
	volume := func(dest, rest string) string {
		return `{"source":"/src` + dest + `","destination":"` + dest + `",` + rest + `}`
	}
	stored := func(archive string) string { return `"backed_up":true,"archive":"` + archive + `"` }
	file := func(archive string) string { return stored(archive) + `,"is_file":true` }
	const unchanged = `"backed_up":false,"skip_reason":"` + engine.SkipReasonUnchanged + `"`

	root := t.TempDir()
	writeClassicRun(t, root, "C", "2026-10-01_020000", "full", "2026-10-01T02:00:00Z", c, map[string]string{
		"volumes.json": `[` + strings.Join([]string{volume("/config", stored("a.tar")), volume("/media", stored("b.tar")), volume("/data", stored("c.tar")),
			volume("/etc/app.conf", file("d.tar")), volume("/was-folder", stored("e.tar")), volume("/was-file", file("f.tar"))}, ",") + `]`,
		// /config lost its listing, which is why the next run holds all of it.
		"a.tar": body("gone.txt=gone", "keep.txt=keep"), "a.tar.index.json": list("gone.txt", "keep.txt"),
		"b.tar": body("film.bin=film"), "b.tar.index.json": list("film.bin"), "b.tar.listing.json": list("film.bin"),
		"c.tar": body("old.txt=old", "same.txt=same"), "c.tar.index.json": list("old.txt", "same.txt"), "c.tar.listing.json": list("old.txt", "same.txt"),
		"d.tar": body("app.conf=first"), "d.tar.index.json": list("app.conf"),
		"e.tar": body("a.txt=folder"), "e.tar.index.json": list("a.txt"), "e.tar.listing.json": list("a.txt"),
		"f.tar": body("was-file=file"), "f.tar.index.json": list("was-file"),
	})
	writeClassicRun(t, root, "C", "2026-10-02_020000", "incremental", "2026-10-02T02:00:00Z", c, map[string]string{
		"volumes.json": `[` + strings.Join([]string{volume("/config", stored("a.tar")), volume("/media", unchanged), volume("/data", stored("c.tar")),
			volume("/etc/app.conf", file("d.tar")), volume("/was-folder", file("e.tar")), volume("/was-file", stored("f.tar"))}, ",") + `]`,
		"a.tar": body("keep.txt=keep", "new.txt=new"), "a.tar.index.json": list("keep.txt", "new.txt"), "a.tar.listing.json": list("keep.txt", "new.txt"),
		"c.tar": body("new.txt=new"), "c.tar.index.json": list("new.txt"), "c.tar.listing.json": list("new.txt", "same.txt"),
		"d.tar": body("app.conf=second"), "d.tar.index.json": list("app.conf"),
		"e.tar": body("was-folder=file"), "e.tar.index.json": list("was-folder"),
		"f.tar": body("b.txt=folder"), "f.tar.index.json": list("b.txt"), "f.tar.listing.json": list("b.txt"),
	})
	want := map[string]string{
		"config/keep.txt": "keep", "config/new.txt": "new", "media/film.bin": "film", "data/new.txt": "new", "data/same.txt": "same",
		"etc/app.conf": "second", "was-folder": "file", "was-file/b.txt": "folder",
	}

	s := openPlain(t, root, nil)
	p, err := s.FindPoint("C/latest")
	if err != nil {
		t.Fatal(err)
	}
	listing, err := s.Contents(t.Context(), p, "app")
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, e := range listing.Entries {
		if !strings.HasPrefix(e.Path, metadataDir+"/") {
			listed = append(listed, e.Path)
		}
	}
	slices.Sort(listed)
	if names := slices.Sorted(maps.Keys(want)); !slices.Equal(listed, names) {
		t.Errorf("listed %v, want %v", listed, names)
	}
	rep, err := s.Extract(t.Context(), p, ExtractOptions{Dest: t.TempDir()})
	if err != nil || rep.Failed() {
		t.Fatalf("Extract: %+v, %v", rep, err)
	}
	dir := rep.Items[0].Dir
	got := map[string]string{}
	if err := filepath.WalkDir(dir, func(name string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		content, err := os.ReadFile(name)
		rel, _ := filepath.Rel(dir, name)
		if rel = filepath.ToSlash(rel); !strings.HasPrefix(rel, metadataDir+"/") {
			got[rel] = string(content)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("recovered %v, want %v", got, want)
	}
}

package recovery

import (
	"archive/tar"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
)

// A volume that a run skipped as unchanged is recovered from the run that
// stored it, with what was deleted before that run left out, also when the
// volumes nest, change their order or come from a deduplicated run (#1082).
func TestExtractUnchangedVolumes(t *testing.T) {
	t.Parallel()
	c := Item{Name: "app", Type: "container"}
	body := func(files map[string]string) string {
		var entries []tarEntry
		for name, content := range files {
			entries = append(entries, tarEntry{name: name, body: content, typ: tar.TypeReg})
		}
		return buildTar(t, entries)
	}
	lists := func(names ...string) string {
		var files []string
		for _, n := range names {
			files = append(files, `{"path":"`+n+`","size":1,"mode":"0644"}`)
		}
		return `{"version":1,"links_marked":true,"files":[` + strings.Join(files, ",") + `]}`
	}
	volume := func(dest, rest string) string {
		return `{"source":"/src` + dest + `","destination":"` + dest + `",` + rest + `}`
	}
	const (
		first, second = `"backed_up":true,"archive":"volume_0.tar"`, `"backed_up":true,"archive":"volume_1.tar"`
		unchanged     = `"backed_up":false,"skip_reason":"` + engine.SkipReasonUnchanged + `"`
	)
	conf := volume("/etc/app.conf", `"backed_up":true,"is_file":true,"archive":"volume_2.tar"`)
	last := map[string]string{
		// The volumes changed their order, so volume_0 is now another one.
		"volumes.json": `[` + volume("/config/cache", unchanged) + `,` + volume("/config", first) + `,` + volume("/etc/app.conf", unchanged) + `]`,
		"volume_0.tar": body(map[string]string{"new.txt": "new"}), "volume_0.tar.index.json": lists("new.txt"),
		"volume_0.tar.listing.json": lists("keep.txt", "new.txt"),
	}
	want := map[string]string{"config/keep.txt": "keep", "config/new.txt": "new", "config/cache/c.db": "cache", "etc/app.conf": "listen 80"}

	check := func(t *testing.T, s *Session, p Point) {
		t.Helper()
		entries, err := s.Contents(t.Context(), p, "app")
		if err != nil {
			t.Fatal(err)
		}
		listed := map[string]bool{}
		for _, e := range entries.Entries {
			listed[e.Path] = true
		}
		rep, err := s.Extract(t.Context(), p, ExtractOptions{Dest: t.TempDir()})
		if err != nil || rep.Failed() {
			t.Fatalf("Extract: %+v, %v", rep, err)
		}
		for name, content := range want {
			got, err := os.ReadFile(filepath.Join(rep.Items[0].Dir, filepath.FromSlash(name)))
			if err != nil || string(got) != content || !listed[name] {
				t.Errorf("%s = %q, %v, listed %v; want %q", name, got, err, listed[name], content)
			}
		}
		if _, err := os.Stat(filepath.Join(rep.Items[0].Dir, "config", "gone.txt")); !os.IsNotExist(err) || listed["config/gone.txt"] {
			t.Errorf("the deleted file is back: %v, listed %v", err, listed["config/gone.txt"])
		}
	}

	t.Run("classic", func(t *testing.T) {
		root := t.TempDir()
		writeClassicRun(t, root, "C", "2026-10-01_020000", "full", "2026-10-01T02:00:00Z", c, map[string]string{
			"volumes.json": `[` + volume("/config/cache", first) + `,` + volume("/config", second) + `,` + conf + `]`,
			"volume_0.tar": body(map[string]string{"c.db": "cache"}), "volume_0.tar.index.json": lists("c.db"), "volume_0.tar.listing.json": lists("c.db"),
			"volume_1.tar": body(map[string]string{"keep.txt": "keep", "gone.txt": "gone"}), "volume_1.tar.index.json": lists("keep.txt", "gone.txt"),
			"volume_1.tar.listing.json": lists("keep.txt", "gone.txt"),
			"volume_2.tar":              body(map[string]string{"app.conf": "listen 80"}), "volume_2.tar.index.json": lists("app.conf"),
		})
		writeClassicRun(t, root, "C", "2026-10-02_020000", "incremental", "2026-10-02T02:00:00Z", c, last)
		s := openPlain(t, root, nil)
		p, err := s.FindPoint("C/latest")
		if err != nil {
			t.Fatal(err)
		}
		check(t, s, p)
	})

	t.Run("deduplicated full", func(t *testing.T) {
		root := t.TempDir()
		writeClassicRun(t, root, "C", "2026-10-01_020000", "full", "2026-10-01T02:00:00Z", c, nil)
		writeClassicRun(t, root, "C", "2026-10-02_020000", "incremental", "2026-10-02T02:00:00Z", c, last)
		d := newDedupPoint(t)
		config := d.put("config", d.files(map[string]string{"keep.txt": "keep", "gone.txt": "gone"}), nil)
		cache := d.put("cache", d.files(map[string]string{"c.db": "cache"}), nil)
		files := d.files(map[string]string{"__volfile__/etc/app.conf": "listen 80"})
		files["__vol__/config"] = dedup.ManifestEntry{IsDir: true, Mode: 0o755, Chunks: []dedup.ID{config}}
		files["__vol__/config/cache"] = dedup.ManifestEntry{IsDir: true, Mode: 0o755, Chunks: []dedup.ID{cache}}
		top := d.put("app", files, nil)

		s := openPlain(t, root, nil)
		s.repo = d.repo
		p, err := s.FindPoint("C/latest")
		if err != nil {
			t.Fatal(err)
		}
		points, err := s.Points()
		if err != nil {
			t.Fatal(err)
		}
		for i := range points {
			if points[i].BackupType == "full" {
				points[i].manifestIDs = db.ManifestIDs{Items: map[string]db.ManifestID{"app": top}}
			}
		}
		check(t, s, p)
	})
}

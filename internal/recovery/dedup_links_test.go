package recovery

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

// dedupPoint stores manifests in a new deduplicated repository and returns a
// session and a Restore Point whose items are exactly those manifests.
type dedupPoint struct {
	t       *testing.T
	repo    *dedup.Repo
	session *Session
	point   Point
}

func newDedupPoint(t *testing.T) *dedupPoint {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	adapter, err := storage.NewAdapter("local", `{"path":`+jsonString(t.TempDir())+`}`)
	if err != nil {
		t.Fatal(err)
	}
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "t", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := dedup.InitRepo(d, adapter, destID, fixtureServerKey())
	if err != nil {
		t.Fatal(err)
	}
	return &dedupPoint{t: t, repo: repo, session: &Session{repo: repo}, point: Point{StoragePath: "Job/run", manifestIDs: db.ManifestIDs{Items: map[string]db.ManifestID{}}}}
}

func (d *dedupPoint) files(contents map[string]string) map[string]dedup.ManifestEntry {
	d.t.Helper()
	out := map[string]dedup.ManifestEntry{}
	for p, body := range contents {
		id, err := d.repo.Put([]byte(body))
		if err != nil {
			d.t.Fatal(err)
		}
		out[p] = dedup.ManifestEntry{Size: int64(len(body)), Mode: 0o644, Chunks: []dedup.ID{id}}
	}
	return out
}

func (d *dedupPoint) put(name string, files map[string]dedup.ManifestEntry, links map[string]string) dedup.ID {
	d.t.Helper()
	m := dedup.Manifest{Version: 1, Item: name, Files: files, Links: map[string]dedup.ManifestLink{}}
	for p, target := range links {
		m.Links[p] = dedup.ManifestLink{Target: target}
	}
	id, err := d.repo.PutManifest(name, m)
	if err != nil {
		d.t.Fatal(err)
	}
	if err := d.repo.Flush(); err != nil {
		d.t.Fatal(err)
	}
	return id
}

func (d *dedupPoint) addItem(name, itemType string, id dedup.ID) {
	d.point.Items = append(d.point.Items, Item{Name: name, Type: itemType})
	d.point.manifestIDs.Items[name] = id
}

func (d *dedupPoint) extract(opts ExtractOptions) ItemReport {
	d.t.Helper()
	if opts.Dest == "" {
		opts.Dest = d.t.TempDir()
	}
	rep, err := d.session.Extract(context.Background(), d.point, opts)
	if err != nil {
		d.t.Fatal(err)
	}
	return rep.Items[0]
}

// checkLink checks a relative link was recreated, or reported on Windows.
func checkLink(t *testing.T, ir ItemReport, link, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if !strings.Contains(skippedPaths(ir)[link], "not recreated on Windows") {
			t.Errorf("%s: skipped = %+v, want it reported on Windows", link, ir.Skipped)
		}
		return
	}
	if got, err := os.Readlink(filepath.Join(ir.Dir, filepath.FromSlash(link))); err != nil || got != target {
		t.Errorf("%s -> %q, %v; want %q", link, got, err, target)
	}
}

// An item whose manifest ID cannot be read is an error that names it, not a
// classic item without files. The other items still work (#1075).
func TestInvalidManifestIDIsReported(t *testing.T) {
	d := newDedupPoint(t)
	id := d.put("good", d.files(map[string]string{"a.cfg": "a"}), nil)
	items := []any{map[string]any{"name": "good", "type": "folder"}, map[string]any{"name": "bad", "type": "folder"}, map[string]any{"name": "vm", "type": "vm"}}
	d.point = pointFromManifest(map[string]any{"job_name": "Job", "storage_path": "Job/run", "items": items,
		"item_manifests": map[string]any{"good": hex.EncodeToString(id[:]), "bad": "zz", "vm": ""}})

	if entries, err := d.session.Contents(t.Context(), d.point, "good"); err != nil || len(entries.Entries) != 1 {
		t.Errorf("good = %+v, %v", entries, err)
	}
	if _, err := d.session.Contents(t.Context(), d.point, "bad"); err == nil || !strings.Contains(err.Error(), `invalid manifest ID for item "bad"`) {
		t.Errorf("contents of bad: %v", err)
	}
	if _, ok, err := d.point.manifestID("vm"); ok || err != nil {
		t.Errorf("placeholder = %t, %v; want a classic item", ok, err)
	}
	rep, err := d.session.Extract(t.Context(), d.point, ExtractOptions{Dest: t.TempDir(), Items: []string{"bad"}})
	if err == nil && (len(rep.Items) != 1 || !strings.Contains(rep.Items[0].Error, `"bad"`)) {
		t.Errorf("extract of bad = %+v, want an error that names it", rep)
	}

	d.point = pointFromManifest(map[string]any{"storage_path": "Job/run", "items": items, "item_manifests": []any{"x"}})
	if _, err := d.session.Contents(t.Context(), d.point, "good"); err == nil || !d.point.IsDedup() {
		t.Errorf("unreadable item_manifests: %v, dedup %t", err, d.point.IsDedup())
	}
}

func TestDedupPluginLinks(t *testing.T) {
	d := newDedupPoint(t)
	d.addItem("plug", "plugin", d.put("plug", d.files(map[string]string{"a.cfg": "a", "sub/b.cfg": "b"}),
		map[string]string{"current.cfg": "a.cfg", "sub/up": "../a.cfg", "abs": "/etc/hosts"}))

	entries, err := d.session.Contents(t.Context(), d.point, "plug")
	if err != nil {
		t.Fatal(err)
	}
	links := 0
	for _, e := range entries.Entries {
		if e.IsSymlink {
			links++
		}
	}
	if links != 3 || len(entries.Entries) != 5 {
		t.Errorf("Contents = %+v, want 2 files and 3 links", entries)
	}

	ir := d.extract(ExtractOptions{})
	if ir.Error != "" || ir.Files != 2 {
		t.Fatalf("report = %+v", ir)
	}
	checkLink(t, ir, "current.cfg", "a.cfg")
	checkLink(t, ir, "sub/up", "../a.cfg")
	if skippedPaths(ir)["abs"] == "" {
		t.Error("the absolute link was not reported")
	}

	// Only the links below an included path are considered.
	ir = d.extract(ExtractOptions{Include: []string{"sub"}})
	checkLink(t, ir, "sub/up", "../a.cfg")
	if _, err := os.Lstat(filepath.Join(ir.Dir, "current.cfg")); err == nil || skippedPaths(ir)["abs"] != "" {
		t.Errorf("a link outside --include was handled: %+v", ir)
	}

	// Extracting again over the same folder replaces the links.
	dest := t.TempDir()
	for range 2 {
		ir = d.extract(ExtractOptions{Dest: dest, Overwrite: true})
		if ir.Error != "" {
			t.Fatalf("overwrite: %s", ir.Error)
		}
		checkLink(t, ir, "current.cfg", "a.cfg")
	}
}

// A volume can hold a link at the path of another mount of the container. The
// data of that mount must not be written through the link.
func TestDedupContainerNeverWritesThroughLink(t *testing.T) {
	d := newDedupPoint(t)
	config := d.put("config", d.files(map[string]string{"real/app.conf": "original"}),
		map[string]string{"etc": "real", "data": "real", "good": "real/app.conf"})
	data := d.put("data", d.files(map[string]string{"app.conf": "from the data mount"}), nil)
	files := d.files(map[string]string{"__volfile__/config/etc/app.conf": "from the file mount"})
	files["__vol__/config"] = dedup.ManifestEntry{IsDir: true, Mode: 0o755, Chunks: []dedup.ID{config}}
	files["__vol__/config/data"] = dedup.ManifestEntry{IsDir: true, Mode: 0o755, Chunks: []dedup.ID{data}}
	d.addItem("app", "container", d.put("app", files, nil))

	ir := d.extract(ExtractOptions{})
	if ir.Error != "" {
		t.Fatal(ir.Error)
	}
	for p, want := range map[string]string{
		"config/real/app.conf": "original",
		"config/etc/app.conf":  "from the file mount",
		"config/data/app.conf": "from the data mount",
	} {
		if got, err := os.ReadFile(filepath.Join(ir.Dir, filepath.FromSlash(p))); string(got) != want {
			t.Errorf("%s = %q, %v; want %q", p, got, err, want)
		}
	}
	checkLink(t, ir, "config/good", "real/app.conf")
	for _, link := range []string{"config/etc", "config/data"} {
		if skippedPaths(ir)[link] == "" {
			t.Errorf("%s gave way to a mount but was not reported", link)
		}
	}
}

// Vault never writes such records, so the backup is damaged or hostile.
func TestDedupHostileLinkRecordsAreRefused(t *testing.T) {
	for name, links := range map[string]map[string]string{
		"file below a link":  {"dir": "elsewhere"},
		"also a file":        {"dir/f": "elsewhere"},
		"path outside":       {"../evil": "x"},
		"absolute path":      {"/evil": "x"},
		"parent in the path": {"dir/../../evil": "x"},
	} {
		for _, itemType := range []string{"folder", "container"} {
			t.Run(name+" in a "+itemType, func(t *testing.T) {
				d := newDedupPoint(t)
				id := d.put("m", d.files(map[string]string{"dir/f": "x"}), links)
				if itemType == "container" {
					id = d.put("c", map[string]dedup.ManifestEntry{"__vol__/v": {IsDir: true, Chunks: []dedup.ID{id}}}, nil)
				}
				d.addItem("item", itemType, id)
				dest := t.TempDir()
				ir := d.extract(ExtractOptions{Dest: dest})
				if !strings.Contains(ir.Error, "invalid symbolic link record") {
					t.Errorf("error = %q, want the link record refused", ir.Error)
				}
				left, _ := os.ReadDir(ir.Dir)
				outside, _ := os.ReadDir(dest)
				if len(left) != 0 || len(outside) != 1 {
					t.Errorf("something was written: %v, %v", left, outside)
				}
				if _, err := d.session.Contents(t.Context(), d.point, "item"); err == nil {
					t.Error("Contents listed a refused manifest")
				}
			})
		}
	}
}

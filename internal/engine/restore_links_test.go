package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/safepath"
)

// linkTree lists every path below root as "dir", "file <content>" or
// "link <target>", without following links.
func linkTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link " + target
		case d.IsDir():
			out[rel] = "dir"
		default:
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = "file " + string(body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func requireLinkTree(t *testing.T, root string, want map[string]string) {
	t.Helper()
	if got := linkTree(t, root); !maps.Equal(got, want) {
		t.Fatalf("tree = %v\nwant %v", got, want)
	}
}

func linkFixture(t *testing.T, root string, tree map[string]string) {
	t.Helper()
	for p, what := range tree {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		kind, value, _ := strings.Cut(what, " ")
		var err error
		switch kind {
		case "dir":
			err = os.MkdirAll(full, 0o755)
		case "link":
			err = os.Symlink(value, full)
		default:
			err = os.WriteFile(full, []byte(value), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// linkManifest stores a manifest described like linkTree describes a tree.
func linkManifest(t *testing.T, repo *dedup.Repo, tree map[string]string) (dedup.Manifest, dedup.ID) {
	t.Helper()
	m := dedup.Manifest{Version: 1, Item: "links", Files: map[string]dedup.ManifestEntry{}, Links: map[string]dedup.ManifestLink{}}
	for p, what := range tree {
		kind, value, _ := strings.Cut(what, " ")
		switch kind {
		case "dir":
			m.Files[p] = dedup.ManifestEntry{IsDir: true, Mode: 0o755}
		case "link":
			m.Links[p] = dedup.ManifestLink{Target: value}
		default:
			id, err := repo.Put([]byte(value))
			if err != nil {
				t.Fatal(err)
			}
			m.Files[p] = dedup.ManifestEntry{Mode: 0o644, Size: int64(len(value)), Chunks: []dedup.ID{id}}
		}
	}
	id, err := repo.PutManifest("links", m)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	return m, id
}

func restoreLinkManifest(ctx context.Context, repo *dedup.Repo, id dedup.ID, dest string, settings map[string]any) error {
	item := BackupItem{Name: "links", Type: "folder", Settings: map[string]any{"path": dest}}
	maps.Copy(item.Settings, settings)
	return (&FolderHandler{}).RestoreChunked(ctx, item, repo, id, dest, nil)
}

var linkSource = map[string]string{
	"data":          "dir",
	"data/real.txt": "file real",
	"data/up":       "link ../rel",
	"rel":           "link data/real.txt",
	"rel-dir":       "link data",
	"abs":           "link /config/real.txt",
	"dangling":      "link not/there",
}

func TestContainerVolumeKeepsLinks(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	src := t.TempDir()
	linkFixture(t, src, linkSource)
	old := time.Now().Add(-3 * time.Hour)
	age := func() {
		t.Helper()
		for _, p := range []string{"data/real.txt", "data", "."} {
			if err := os.Chtimes(filepath.Join(src, p), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	age()

	mock := chunkedMockWithVolume(t, src)
	backup := func(parent *dedup.Manifest, exclude ...any) *dedup.Manifest {
		t.Helper()
		settings := map[string]any{"appdata_only": false, "id": "abc123", "exclude_paths": exclude}
		if parent != nil {
			// Links are as new as the test, so the reference is now.
			settings["changed_since"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
		}
		id, err := (&ContainerHandler{cli: mock}).BackupChunked(t.Context(), BackupItem{Name: "test", Type: "container", Settings: settings}, repo, parent, noopProgress)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.Flush(); err != nil {
			t.Fatal(err)
		}
		m, err := repo.GetManifest(id)
		if err != nil {
			t.Fatal(err)
		}
		return &m
	}
	restore := func(m *dedup.Manifest) map[string]string {
		t.Helper()
		target := filepath.Join(t.TempDir(), "volume")
		inspect := inspectFromJSON(t, fmt.Sprintf(`{"Mounts":[{"Type":"bind","Source":%q,"Destination":"/data"}]}`, target))
		if err := restoreChunkedVolumes(t.Context(), *m, repo, inspect, "", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		return linkTree(t, target)
	}

	want := maps.Clone(linkSource)
	delete(want, "dangling")
	if got := restore(backup(nil, "/data/dangling")); !maps.Equal(got, want) {
		t.Fatalf("restored volume with an excluded link = %v\nwant %v", got, want)
	}
	full := backup(nil)
	want = maps.Clone(linkSource)
	if got := restore(full); !maps.Equal(got, want) {
		t.Fatalf("restored volume = %v\nwant %v", got, want)
	}

	// Known links are no reason to stop a container whose data is unchanged.
	mock.inspectResp.Container.State.Running = true
	same := backup(full)
	if !ChunkedManifestUnchanged(same, full) {
		t.Error("a volume with the same links was reported as changed")
	}
	if mock.stopCalled {
		t.Error("container was stopped although its volume did not change")
	}

	if err := os.Remove(filepath.Join(src, "rel")); err != nil {
		t.Fatal(err)
	}
	linkFixture(t, src, map[string]string{"rel": "link data"})
	age()
	changed := backup(same)
	if ChunkedManifestUnchanged(changed, same) {
		t.Error("a volume in which only a link changed was reported as unchanged")
	}
	want["rel"] = "link data"
	if got := restore(changed); !maps.Equal(got, want) {
		t.Fatalf("restored volume = %v\nwant %v", got, want)
	}
}

func TestChunkedBackupRecordsLinksWithoutFollowingThem(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	outside, src := t.TempDir(), t.TempDir()
	linkFixture(t, outside, map[string]string{"secret.txt": "file secret"})
	linkFixture(t, src, map[string]string{"a.txt": "file a", "out": "link " + outside, "unreadable": "link a.txt"})
	if err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	read := readSourceLink
	t.Cleanup(func() { readSourceLink = read })
	readSourceLink = func(root *os.Root, name string) (string, error) {
		if name == "unreadable" {
			return "", errors.New("input/output error")
		}
		return read(root, name)
	}

	id := backupTestVolume(t, repo, src)
	dest := t.TempDir()
	if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
		t.Fatal(err)
	}
	requireLinkTree(t, dest, map[string]string{"a.txt": "file a", "out": "link " + outside})
}

func TestChunkedRestoreOverExistingData(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	outside := t.TempDir()
	linkFixture(t, outside, map[string]string{"f": "file keep", "d": "dir", "d/f": "file keep"})
	outsideTree := linkTree(t, outside)

	t.Run("old links and files are replaced", func(t *testing.T) {
		dest := t.TempDir()
		linkFixture(t, dest, map[string]string{
			"file":      "link " + filepath.Join(outside, "f"),
			"to-file":   "link " + filepath.Join(outside, "f"),
			"to-dir":    "link " + filepath.Join(outside, "d"),
			"was-file":  "file old",
			"unrelated": "file mine",
			// The new link "a" leads through "to-dir", whose old target must
			// not make it look unsafe.
			"a": "link nowhere",
		})
		_, id := linkManifest(t, repo, map[string]string{
			"file": "file new", "to-file": "link file", "to-dir": "link file", "was-file": "link file", "a": "link to-dir",
		})
		if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
			t.Fatal(err)
		}
		requireLinkTree(t, dest, map[string]string{
			"file": "file new", "to-file": "link file", "to-dir": "link file", "was-file": "link file", "a": "link to-dir", "unrelated": "file mine",
		})
	})

	t.Run("an existing directory stays", func(t *testing.T) {
		dest := t.TempDir()
		linkFixture(t, dest, map[string]string{"b/keep": "file mine"})
		_, id := linkManifest(t, repo, map[string]string{"a": "link f", "b": "link f", "c": "link f", "f": "file f"})
		err := restoreLinkManifest(t.Context(), repo, id, dest, nil)
		if err == nil || !strings.Contains(err.Error(), "1 symbolic link(s) not restored") {
			t.Errorf("err = %v, want the missing link reported", err)
		}
		requireLinkTree(t, dest, map[string]string{"a": "link f", "b": "dir", "b/keep": "file mine", "c": "link f", "f": "file f"})
	})

	if got := linkTree(t, outside); !maps.Equal(got, outsideTree) {
		t.Errorf("tree outside the restore = %v, want %v", got, outsideTree)
	}
}

func TestChunkedRestoreSkipsUnsafeLinks(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	_, id := linkManifest(t, repo, map[string]string{
		"d": "dir", "d/f": "file f",
		"escape":     "link ../../outside",
		"d/escape":   "link ../../outside",
		"through":    "link abs/../../x",
		"abs":        "link /config",
		"empty":      "link ",
		"nul":        "link a\x00b",
		"long":       "link " + strings.Repeat("x", 5000),
		"d/ok":       "link f",
		"dots-in-it": "link d/../d/f",
	})
	parent := t.TempDir()
	dest := filepath.Join(parent, "restore")
	if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
		t.Fatalf("one unsafe link stopped the restore: %v", err)
	}
	requireLinkTree(t, parent, map[string]string{
		"restore": "dir", "restore/d": "dir", "restore/d/f": "file f", "restore/d/ok": "link f",
		"restore/abs": "link /config", "restore/dots-in-it": "link d/../d/f",
	})
}

// A link that is not replaced, for whatever reason, is left as it was.
func TestRestoreKeepsOldLinkItCannotReplace(t *testing.T) {
	before := map[string]string{
		"f": "file f", "conf": "link ../shared/c", "abs": "link /shared", "via": "link abs/c", "ok": "link f",
	}

	t.Run("refused", func(t *testing.T) {
		repo, _, cleanup := dedup.NewTestRepoForEngine(t)
		defer cleanup()
		dest := t.TempDir()
		linkFixture(t, dest, before)
		oldTime, err := os.Lstat(filepath.Join(dest, "conf"))
		if err != nil {
			t.Fatal(err)
		}
		backup := maps.Clone(before)
		backup["ok"] = "link ./f"
		_, id := linkManifest(t, repo, backup)
		if err := restoreLinkManifest(t.Context(), repo, id, dest, nil); err != nil {
			t.Fatal(err)
		}
		requireLinkTree(t, dest, backup)
		if got, err := os.Lstat(filepath.Join(dest, "conf")); err != nil || !got.ModTime().Equal(oldTime.ModTime()) {
			t.Errorf("the refused link was changed: %v, %v", got, err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		dest := t.TempDir()
		linkFixture(t, dest, before)
		tree := &chunkedTree{base: dest, manifest: dedup.Manifest{Links: map[string]dedup.ManifestLink{}}}
		for _, p := range []string{"abs", "conf", "ok", "via"} {
			tree.links = append(tree.links, p)
			tree.manifest.Links[p] = dedup.ManifestLink{Target: "f"}
		}
		for calls := range 2 * len(tree.links) {
			// Cancelled at each check of the two passes in turn.
			err := tree.finish(&cancelAfter{Context: t.Context(), calls: calls})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled at check %d: err = %v", calls, err)
			}
			got := linkTree(t, dest)
			for p, old := range before {
				if got[p] != old && got[p] != "link f" {
					t.Errorf("cancelled at check %d: %s = %q, want the old or the new link", calls, p, got[p])
				}
			}
			if len(got) != len(before) {
				t.Errorf("cancelled at check %d: tree = %v", calls, got)
			}
		}
	})

	t.Run("file cancelled while it is written", func(t *testing.T) {
		repo, _, cleanup := dedup.NewTestRepoForEngine(t)
		defer cleanup()
		_, id := linkManifest(t, repo, map[string]string{"x": "file new"})
		for calls := range 100 {
			dest := t.TempDir()
			linkFixture(t, dest, map[string]string{"x": "link ../shared/x"})
			err := restoreLinkManifest(&cancelAfter{Context: t.Context(), calls: calls}, repo, id, dest, nil)
			if err == nil {
				requireLinkTree(t, dest, map[string]string{"x": "file new"})
				return
			}
			if got := linkTree(t, dest); len(got) != 1 || got["x"] != "link ../shared/x" && got["x"] != "file new" {
				t.Errorf("cancelled at check %d: tree = %v, want the old link or the whole file", calls, got)
			}
		}
		t.Error("the restore never finished")
	})

	t.Run("archive that ends early", func(t *testing.T) {
		dest := t.TempDir()
		linkFixture(t, dest, map[string]string{"x": "link ../shared/x"})
		var archive bytes.Buffer
		tw := tar.NewWriter(&archive)
		if err := tw.WriteHeader(&tar.Header{Name: "x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 100}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("only a part")); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "short.tar")
		if err := os.WriteFile(file, archive.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := untarDirectoryFiltered(t.Context(), file, dest, nil); err == nil {
			t.Fatal("a short archive was not reported")
		}
		requireLinkTree(t, dest, map[string]string{"x": "link ../shared/x"})
	})

	for _, kind := range []string{"link", "file"} {
		t.Run("failed over a "+kind, func(t *testing.T) {
			dest := t.TempDir()
			linkFixture(t, dest, map[string]string{"x": kind + " old"})
			// Too long for one path component on some systems and for a link on
			// all: the create call fails after every check has passed.
			if err := symlinkPinned(dest, strings.Repeat("x/", 9000), filepath.Join(dest, "x")); err == nil {
				t.Fatal("a link with an impossible target was created")
			}
			requireLinkTree(t, dest, map[string]string{"x": kind + " old"})
		})
	}
}

func TestHardLinkOver(t *testing.T) {
	for name, tc := range map[string]struct {
		source  string
		wantErr bool
		want    map[string]string
	}{
		"replaces a link":            {source: "f", want: map[string]string{"f": "file f", "x": "file f"}},
		"keeps a link when it fails": {source: "missing", wantErr: true, want: map[string]string{"f": "file f", "x": "link old"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			linkFixture(t, dir, map[string]string{"f": "file f", "x": "link old"})
			// The second time, a replaced target already is the same file.
			for range 2 {
				if err := hardLinkOver(filepath.Join(dir, tc.source), filepath.Join(dir, "x")); (err != nil) != tc.wantErr {
					t.Fatalf("err = %v", err)
				}
				requireLinkTree(t, dir, tc.want)
			}
		})
	}

	dir := t.TempDir()
	linkFixture(t, dir, map[string]string{"f": "file f", "d/keep": "file keep"})
	if err := hardLinkOver(filepath.Join(dir, "f"), filepath.Join(dir, "d")); !errors.Is(err, fs.ErrExist) {
		t.Errorf("err = %v, want the directory in the way reported", err)
	}
	if err := hardLinkOver(filepath.Join(dir, "f"), filepath.Join(dir, "new")); err != nil {
		t.Error(err)
	}
	requireLinkTree(t, dir, map[string]string{"f": "file f", "new": "file f", "d": "dir", "d/keep": "file keep"})
}

// Another mount's data is reached through the old link. A directory in its
// place would hide that data from the container.
func TestDirectoryDoesNotReplaceLinkToAnotherMount(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	_, outer := linkManifest(t, repo, map[string]string{"inner": "dir"})
	_, inner := linkManifest(t, repo, map[string]string{"i.txt": "file inner"})
	m := dedup.Manifest{Item: "app", Files: map[string]dedup.ManifestEntry{
		containerVolPrefix + "/outer": {Mode: 0o755, Chunks: []dedup.ID{outer}},
		containerVolPrefix + "/inner": {Mode: 0o755, Chunks: []dedup.ID{inner}},
	}}
	// Volumes are restored in map order, so try more than one.
	for range 8 {
		host, moved := t.TempDir(), t.TempDir()
		linkFixture(t, host, map[string]string{"x/inner": "link " + moved})
		inspect := inspectFromJSON(t, fmt.Sprintf(`{"Mounts":[
			{"Type":"bind","Source":%q,"Destination":"/outer"},
			{"Type":"bind","Source":%q,"Destination":"/inner"}]}`, filepath.Join(host, "x"), filepath.Join(host, "x", "inner")))
		err := restoreChunkedVolumes(t.Context(), m, repo, inspect, "", nil, false, nil)
		if err == nil || !strings.Contains(err.Error(), "another mount") {
			t.Fatalf("err = %v, want a refusal that names the mount", err)
		}
		requireLinkTree(t, host, map[string]string{"x": "dir", "x/inner": "link " + moved})
	}
}

// cancelAfter reports cancellation from the calls+1st check on.
type cancelAfter struct {
	context.Context
	calls int
}

func (c *cancelAfter) Err() error {
	if c.calls--; c.calls < 0 {
		return context.Canceled
	}
	return nil
}

// A directory in the backup replaces an old link in a full restore, and never
// touches what the link leads to. A partial restore refuses: the rest of the
// directory would be missing.
func TestRestoreDirectoryOverOldLink(t *testing.T) {
	want := map[string]string{"data": "dir", "data/sub": "dir", "data/sub/f": "file new", "other": "file other"}
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	_, id := linkManifest(t, repo, want)
	source := t.TempDir()
	linkFixture(t, source, want)
	archive := filepath.Join(t.TempDir(), "a.tar")
	if err := tarDirectory(t.Context(), source, archive, nil, CompressionNone); err != nil {
		t.Fatal(err)
	}

	for name, restore := range map[string]func(dest string, include []string) error{
		"dedup": func(dest string, include []string) error {
			return restoreLinkManifest(t.Context(), repo, id, dest, map[string]any{"restore_file_paths": include})
		},
		"classic": func(dest string, include []string) error {
			return untarDirectoryFiltered(t.Context(), archive, dest, include)
		},
	} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/partial=%v", name, partial), func(t *testing.T) {
				outside, dest := t.TempDir(), t.TempDir()
				linkFixture(t, outside, map[string]string{"sub/f": "file keep"})
				outsideTree := linkTree(t, outside)
				linkFixture(t, dest, map[string]string{"data": "link " + outside, "mine": "file mine"})
				var include []string
				if partial {
					include = []string{"data/sub/f"}
				}
				err := restore(dest, include)
				if partial {
					if err == nil || !strings.Contains(err.Error(), "partial restore") {
						t.Errorf("err = %v, want a refusal that says why", err)
					}
					requireLinkTree(t, dest, map[string]string{"data": "link " + outside, "mine": "file mine"})
				} else {
					if err != nil {
						t.Fatal(err)
					}
					full := maps.Clone(want)
					full["mine"] = "file mine"
					requireLinkTree(t, dest, full)
				}
				if got := linkTree(t, outside); !maps.Equal(got, outsideTree) {
					t.Errorf("tree the link leads to = %v, want %v", got, outsideTree)
				}
			})
		}
	}
}

func TestChunkedRestoreRefusesHostileLinkRecords(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	linkFixture(t, parent, map[string]string{"outside": "dir", "restore/existing": "file mine", "restore/planted": "link " + outside})
	before := linkTree(t, parent)

	for name, tree := range map[string]map[string]string{
		"path outside the root":      {"ok": "file ok", "../outside/l": "link x"},
		"absolute path":              {"ok": "file ok", outside + "/l": "link x"},
		"both a link and a file":     {"x": "file ok", "x/": "link " + outside, "./x": "link " + outside},
		"file below a link":          {"l": "link " + outside, "l/f": "file evil"},
		"directory below a link":     {"l": "link " + outside, "l/d": "dir"},
		"link below a link":          {"l": "link " + outside, "l/l": "link x"},
		"link through existing link": {"planted/sub/l": "link x"},
	} {
		t.Run(name, func(t *testing.T) {
			manifest, id := linkManifest(t, repo, tree)
			dest := filepath.Join(parent, "restore")
			settings := map[string]any{SettingCleanDestination: name != "link through existing link"}
			if err := restoreLinkManifest(t.Context(), repo, id, dest, settings); err == nil {
				t.Error("hostile manifest was restored")
			}
			requireLinkTree(t, parent, before)

			// The Operator-approved path has its own entry point.
			resolved, err := ResolveFolderRestoreTarget(dest, true)
			if err != nil {
				t.Fatal(err)
			}
			target := ReviewedFolderTarget{Configured: dest, Resolved: resolved, Original: true, Clean: settings[SettingCleanDestination].(bool)}
			if err := (&FolderHandler{}).RestorePreparedChunked(t.Context(), BackupItem{Name: "links", Settings: map[string]any{}}, target, manifest, repo.Get, nil); err == nil {
				t.Error("hostile manifest was restored by an approved restore")
			}
			requireLinkTree(t, parent, before)
		})
	}

	// A path that is both, spelled the same way in the two records.
	id, err := repo.PutManifest("links", dedup.Manifest{
		Files: map[string]dedup.ManifestEntry{"x": {}},
		Links: map[string]dedup.ManifestLink{"x": {Target: outside}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := restoreLinkManifest(t.Context(), repo, id, filepath.Join(parent, "restore"), nil); !errors.Is(err, dedup.ErrInvalidLinks) {
		t.Errorf("err = %v, want ErrInvalidLinks", err)
	}
	requireLinkTree(t, parent, before)
}

func TestChunkedRestoreLinksStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dest := t.TempDir()
	tree := &chunkedTree{base: dest, links: []string{"l"}, manifest: dedup.Manifest{Links: map[string]dedup.ManifestLink{"l": {Target: "x"}}}}
	if err := tree.finish(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want cancellation", err)
	}
	requireLinkTree(t, dest, map[string]string{})
}

// nestedVolumes is a container whose second volume and file mount lie inside
// the first volume's directory, where the first volume has links.
func nestedVolumes(t *testing.T, repo *dedup.Repo, host, outside string) (dedup.Manifest, restoreInspect) {
	t.Helper()
	_, outer := linkManifest(t, repo, map[string]string{
		"o.txt": "file outer", "inner": "link " + outside, "conf": "link " + outside, "last": "link o.txt",
	})
	_, inner := linkManifest(t, repo, map[string]string{"i.txt": "file inner", "l": "link i.txt"})
	chunk, err := repo.Put([]byte("conf"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m := dedup.Manifest{Item: "app", Files: map[string]dedup.ManifestEntry{
		containerVolPrefix + "/outer":        {Mode: 0o755, Chunks: []dedup.ID{outer}},
		containerVolPrefix + "/inner":        {Mode: 0o755, Chunks: []dedup.ID{inner}},
		containerVolFilePrefix + "/app.conf": {Mode: 0o644, Size: 4, Chunks: []dedup.ID{chunk}},
	}}
	inspect := inspectFromJSON(t, fmt.Sprintf(`{"Mounts":[
		{"Type":"bind","Source":%q,"Destination":"/outer"},
		{"Type":"bind","Source":%q,"Destination":"/inner"},
		{"Type":"bind","Source":%q,"Destination":"/app.conf"}]}`,
		filepath.Join(host, "x"), filepath.Join(host, "x", "inner"), filepath.Join(host, "x", "conf", "app.conf")))
	return m, inspect
}

func TestContainerLinksNeverRedirectAnotherMount(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	outside := t.TempDir()
	// Volumes are restored in map order, so try more than one.
	for range 8 {
		host := t.TempDir()
		m, inspect := nestedVolumes(t, repo, host, outside)
		if err := restoreChunkedVolumes(t.Context(), m, repo, inspect, "", nil, false, nil); err != nil {
			t.Fatal(err)
		}
		requireLinkTree(t, host, map[string]string{
			"x": "dir", "x/o.txt": "file outer", "x/last": "link o.txt",
			"x/inner": "dir", "x/inner/i.txt": "file inner", "x/inner/l": "link i.txt",
			"x/conf": "dir", "x/conf/app.conf": "file conf",
		})
		requireLinkTree(t, outside, map[string]string{})
	}
}

// The file picker sends container paths. A picked link brings back only itself.
func TestContainerPartialRestoreBringsBackSelectedLink(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	host := t.TempDir()
	m, inspect := nestedVolumes(t, repo, host, t.TempDir())
	if err := restoreChunkedVolumes(t.Context(), m, repo, inspect, "", []string{"inner/l"}, false, nil); err != nil {
		t.Fatal(err)
	}
	requireLinkTree(t, host, map[string]string{"x": "dir", "x/inner": "dir", "x/inner/l": "link i.txt"})
}

func TestContainerVolumeLinkConflictIsReported(t *testing.T) {
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	_, vol := linkManifest(t, repo, map[string]string{"l": "link f", "f": "file f"})
	host := t.TempDir()
	linkFixture(t, host, map[string]string{"x/l/keep": "file mine"})
	m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{containerVolPrefix + "/data": {Chunks: []dedup.ID{vol}}}}
	inspect := inspectFromJSON(t, fmt.Sprintf(`{"Mounts":[{"Type":"bind","Source":%q,"Destination":"/data"}]}`, filepath.Join(host, "x")))
	if err := restoreChunkedVolumes(t.Context(), m, repo, inspect, "", nil, false, nil); err == nil || !strings.Contains(err.Error(), "restore volume /data") {
		t.Errorf("err = %v, want the volume named", err)
	}
	requireLinkTree(t, host, map[string]string{"x": "dir", "x/f": "file f", "x/l": "dir", "x/l/keep": "file mine"})
}

// A backup from elsewhere must not gain host access by putting a link where
// the container binds an ordinary path: the first privilege check runs before
// the link exists.
func TestContainerLinkCannotRedirectBindToHost(t *testing.T) {
	for name, tc := range map[string]struct {
		target  string // "" means a folder within the shares
		trust   RestoreTrust
		refused bool
	}{
		"to a host path":             {target: "/etc", refused: true},
		"approved":                   {target: "/etc", trust: RestoreTrust{AllowHostPrivileges: true}},
		"backup made by this server": {target: "/etc", trust: RestoreTrust{ArtifactTrusted: true}},
		"within the shares":          {},
	} {
		for _, classic := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/classic=%v", name, classic), func(t *testing.T) {
				tc := tc
				share, err := safepath.ResolveExistingPrefix(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				old := hostDataRoot
				hostDataRoot = share + "/"
				t.Cleanup(func() { hostDataRoot = old })
				if tc.target == "" {
					tc.target = filepath.Join(share, "media")
				}

				data := filepath.Join(share, "appdata")
				repo := newCtrcovRepo()
				repo.manifests[dedup.ID{30}] = dedup.Manifest{Links: map[string]dedup.ManifestLink{"evil": {Target: tc.target}}}
				repo.manifests[dedup.ID{40}] = dedup.Manifest{Item: "app", Files: map[string]dedup.ManifestEntry{
					containerInspectKey: repo.blob(1, ctrcovConfig(t, "/app", "nginx:1", true,
						[]string{data + ":/data", filepath.Join(data, "evil") + ":/evil"},
						ctrcovMount{Type: "bind", Source: data, Destination: "/data"})),
					containerImageMetaKey:        repo.blob(2, ctrcovJSON(t, imageMeta{RepoDigests: []string{"nginx@" + pinDigest}})),
					containerVolPrefix + "/data": {Chunks: []dedup.ID{{30}}},
				}}
				live := &ctrcovLiveContainer{}
				ctx := WithRestoreTrust(t.Context(), tc.trust)
				h := &ContainerHandler{cli: newCtrcovChunkedDaemon(live)}
				if classic {
					err = h.Restore(ctx, ctrcovItem(), classicLinkBackup(t, repo.chunks[dedup.ID{1}], data, tc.target), noopProgress)
				} else {
					err = h.RestorePreparedChunked(ctx, ctrcovItem(), repo, dedup.ID{40}, "", noopProgress)
				}
				if tc.refused {
					if !errors.Is(err, ErrRestoreNeedsApproval) || len(live.removed) != 0 || live.created != 0 {
						t.Errorf("err = %v, removed = %v, created = %d; want a refusal before the container is replaced", err, live.removed, live.created)
					}
					return
				}
				if err != nil || live.created != 1 {
					t.Errorf("err = %v, created = %d; want the container recreated", err, live.created)
				}
			})
		}
	}
}

// classicLinkBackup stages a classic container backup whose only volume, at
// source, holds the link evil.
func classicLinkBackup(t *testing.T, config []byte, source, target string) string {
	t.Helper()
	dir, volume := t.TempDir(), t.TempDir()
	if err := os.Symlink(target, filepath.Join(volume, "evil")); err != nil {
		t.Fatal(err)
	}
	archive := volumeArchiveBase(source)
	if err := tarDirectory(t.Context(), volume, filepath.Join(dir, archive), nil, CompressionNone); err != nil {
		t.Fatal(err)
	}
	writeFile458(t, filepath.Join(dir, "config.json"), string(config))
	writeFile458(t, filepath.Join(dir, "image.tar"), "image")
	writeFile458(t, filepath.Join(dir, "volumes.json"), string(ctrcovJSON(t, []map[string]any{
		{"source": source, "destination": "/data", "backed_up": true, "archive": archive},
	})))
	return dir
}

// Every way the file part of a restore can be refused or stopped ends it with
// an error, before any link is created and with nothing written outside.
func TestChunkedRestoreStopsBeforeLinks(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	linkFixture(t, outside, map[string]string{"keep": "file keep"})
	outsideTree := linkTree(t, outside)
	chunk := dedup.ID{1}
	file := dedup.ManifestEntry{Size: 4, Mode: 0o600, Chunks: []dedup.ID{chunk}}
	dir := dedup.ManifestEntry{IsDir: true, Mode: 0o755}

	for name, tc := range map[string]struct {
		existing map[string]string
		files    map[string]dedup.ManifestEntry
		get      func(cancel context.CancelFunc) ([]byte, error)
		canceled bool
		is       error
	}{
		"directory outside the root":       {files: map[string]dedup.ManifestEntry{"../outside/new": dir}},
		"file outside the root":            {files: map[string]dedup.ManifestEntry{"../outside/keep": file}},
		"directory through an old link":    {existing: map[string]string{"old": "link " + outside}, files: map[string]dedup.ManifestEntry{"old/new": dir}},
		"file through an old link":         {existing: map[string]string{"old": "link " + outside}, files: map[string]dedup.ManifestEntry{"old/keep": file}},
		"directory where a file is":        {existing: map[string]string{"x": "file mine"}, files: map[string]dedup.ManifestEntry{"x": dir}},
		"file where a directory is":        {existing: map[string]string{"x/y": "file mine"}, files: map[string]dedup.ManifestEntry{"x": file}},
		"chunk that cannot be read":        {files: map[string]dedup.ManifestEntry{"x": file}, get: func(context.CancelFunc) ([]byte, error) { return nil, fs.ErrNotExist }, is: fs.ErrNotExist},
		"canceled while reading a chunk":   {files: map[string]dedup.ManifestEntry{"x": file}, get: func(cancel context.CancelFunc) ([]byte, error) { cancel(); return []byte("evil"), nil }, is: context.Canceled},
		"canceled before the directories":  {files: map[string]dedup.ManifestEntry{"d": dir}, canceled: true, is: context.Canceled},
		"canceled before the first file":   {files: map[string]dedup.ManifestEntry{"x": file}, canceled: true, is: context.Canceled},
		"canceled with only links to make": {canceled: true, is: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "restore")
			linkFixture(t, dest, tc.existing)
			if strings.HasPrefix(name, "directory outside") || strings.HasPrefix(name, "file outside") {
				dest = filepath.Join(parent, "restore")
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			resolved, err := ResolveFolderRestoreTarget(dest, true)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			get := func(dedup.ID) ([]byte, error) {
				if tc.get != nil {
					return tc.get(cancel)
				}
				return []byte("evil"), nil
			}
			m := dedup.Manifest{Files: tc.files, Links: map[string]dedup.ManifestLink{"new-link": {Target: "x"}}}
			err = (&FolderHandler{}).RestorePreparedChunked(ctx, BackupItem{Name: "links", Settings: map[string]any{}},
				ReviewedFolderTarget{Configured: dest, Resolved: resolved, Original: true}, m, get, nil)
			if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Errorf("err = %v, want %v", err, tc.is)
			}
			if _, err := os.Lstat(filepath.Join(dest, "new-link")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a link was created after the restore stopped: %v", err)
			}
			if got := linkTree(t, outside); !maps.Equal(got, outsideTree) {
				t.Errorf("tree outside the restore = %v, want %v", got, outsideTree)
			}
		})
	}
}

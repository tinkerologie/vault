//go:build unix

package engine

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
)

// staged describes what a capture stored: the files, the entries of each archive
// and what volumes.json says.
func staged(t *testing.T, dir string) string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, f := range files {
		p := filepath.Join(dir, f.Name())
		fmt.Fprintln(&out, f.Name())
		switch {
		case f.Name() == volumesFile:
			body, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s\n", body)
		case strings.HasSuffix(f.Name(), IndexSuffix):
			idx, err := readStagedList(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range idx.Files {
				fmt.Fprintf(&out, "  index %s %d\n", e.Path, e.Size)
			}
		case strings.Contains(f.Name(), ".tar") && !strings.HasSuffix(f.Name(), ListingSuffix) && !strings.HasPrefix(f.Name(), "image"):
			for _, e := range archived(t, p) {
				fmt.Fprintf(&out, "  %s\n", e)
			}
		}
	}
	return out.String()
}

func archived(t *testing.T, archive string) []string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dr, done, err := detectingReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = done() }()
	var out []string
	for tr := NewTarReader(dr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%c %s->%s %o %d:%d %d %q", h.Typeflag, h.Name, h.Linkname, h.Mode, h.Uid, h.Gid, h.ModTime.Unix(), body))
	}
}

var treeChanges = map[string]func(t *testing.T, root string){
	"nothing": func(*testing.T, string) {},
	"content": func(t *testing.T, root string) { writeTest(t, root, "dir/file", "changed") },
	"new with an old time": func(t *testing.T, root string) {
		writeTest(t, root, "dir/copied", "copied")
		ageTree(t, filepath.Join(root, "dir"), time.Now().Add(-9*time.Hour))
	},
	"deleted": func(t *testing.T, root string) {
		if err := os.Remove(filepath.Join(root, "dir/file")); err != nil {
			t.Fatal(err)
		}
	},
	"mode":        func(t *testing.T, root string) { chmodTest(t, filepath.Join(root, "dir/file"), 0o600) },
	"folder mode": func(t *testing.T, root string) { chmodTest(t, filepath.Join(root, "dir"), 0o700) },
	"root mode":   func(t *testing.T, root string) { chmodTest(t, root, 0o700) },
	"empty folder": func(t *testing.T, root string) {
		if err := os.Mkdir(filepath.Join(root, "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
	},
	"file for a link": func(t *testing.T, root string) {
		link := filepath.Join(root, "link")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		writeTest(t, root, "link", "a file now")
		ageTree(t, link, time.Now().Add(-9*time.Hour))
	},
}

func writeTest(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func oldTree(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, root, "first", "first")
	writeTest(t, root, "dir/file", "file")
	writeTest(t, root, "dir/deep/other", strings.Repeat("other", 1000))
	if err := os.Symlink("first", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	ageTree(t, root, time.Now().Add(-9*time.Hour))
	return root
}

// deriveNextTo makes the next step in both ways: as the capture itself, and from
// a full capture.
func deriveNextTo(t *testing.T, h Handler, item BackupItem, baseline map[string]any) (direct, derived *BackupResult, directDir, derivedDir string) {
	t.Helper()
	full, incremental := item, item
	full.Settings, incremental.Settings = map[string]any{}, map[string]any{}
	for k, v := range item.Settings {
		full.Settings[k], incremental.Settings[k] = v, v
	}
	for k, v := range baseline {
		incremental.Settings[k] = v
	}
	fullDir, directDir, derivedDir := t.TempDir(), t.TempDir(), t.TempDir()
	fullResult, err := h.Backup(t.Context(), full, fullDir, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if direct, err = h.Backup(t.Context(), incremental, directDir, noopProgress); err != nil {
		t.Fatal(err)
	}
	before := staged(t, fullDir)
	beats := 0
	if derived, err = DeriveIncremental(t.Context(), incremental, fullResult, fullDir, derivedDir, func() { beats++ }); err != nil {
		t.Fatal(err)
	}
	if beats == 0 {
		t.Error("no sign of life")
	}
	if after := staged(t, fullDir); after != before {
		t.Errorf("the full capture was changed to\n%s", after)
	}
	return direct, derived, directDir, derivedDir
}

func resultFiles(r *BackupResult) string {
	var names []string
	for _, f := range r.Files {
		names = append(names, fmt.Sprintf("%s:%t", f.Name, f.Size > 0))
	}
	slices.Sort(names)
	return fmt.Sprint(names, r.Meta[MetaUnchanged])
}

// The step made from a full capture is the one that the capture itself makes.
func TestDeriveIncrementalMatchesAnIncrementalBackup(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	for name, change := range treeChanges {
		for _, compression := range []string{CompressionNone, CompressionZstd} {
			t.Run("folder/"+name+"/"+compression, func(t *testing.T) {
				root := oldTree(t)
				baseline := map[string]any{"changed_since": since.UTC().Format(time.RFC3339), "prev_listing_paths": parentListing(t, root, false)}
				change(t, root)
				item := BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": root}, Compression: compression}
				direct, derived, a, b := deriveNextTo(t, &FolderHandler{}, item, baseline)
				if got, want := staged(t, b), staged(t, a); got != want {
					t.Errorf("derived\n%swant\n%s", got, want)
				}
				if got, want := resultFiles(derived), resultFiles(direct); got != want {
					t.Errorf("result = %s, want %s", got, want)
				}
			})
		}
		t.Run("container/"+name, func(t *testing.T) {
			root, idle := oldTree(t), oldTree(t)
			file := filepath.Join(t.TempDir(), "app.conf")
			if err := os.WriteFile(file, []byte("conf"), 0o644); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(root)
			if err != nil {
				t.Fatal(err)
			}
			uid, gid := fileOwner(info)
			access := VolumeRootAccess(recordedMode(info), uid, gid)
			baseline := map[string]any{
				"changed_since": since.UTC().Format(time.RFC3339),
				"prev_volume_listing_paths": map[string][]string{
					root: append(parentListing(t, root, false), access...),
					idle: append(parentListing(t, idle, false), access...),
				},
				"prev_volume_resolved_sources": map[string]string{root: root, idle: idle},
			}
			change(t, root)
			mock := newClassicMock(t, false, root, since.Add(-time.Hour).UTC().Format(time.RFC3339Nano))
			mounts := &mock.inspectResp.Container.Mounts
			for _, m := range []string{idle, file} {
				*mounts = append(*mounts, containertypes.MountPoint{Type: mounttypes.TypeBind, Source: m, Destination: "/" + filepath.Base(m)})
			}
			item := BackupItem{Name: "test", Type: "container", Settings: map[string]any{"appdata_only": false, "id": "abc123"}, Compression: CompressionNone}
			direct, derived, a, b := deriveNextTo(t, &ContainerHandler{cli: mock}, item, baseline)
			if got, want := staged(t, b), staged(t, a); got != want {
				t.Errorf("derived\n%swant\n%s", got, want)
			}
			if got, want := resultFiles(derived), resultFiles(direct); got != want {
				t.Errorf("result = %s, want %s", got, want)
			}
			if name == "nothing" && strings.Count(staged(t, b), SkipReasonUnchanged) != 2 {
				t.Errorf("unchanged volumes were stored:\n%s", staged(t, b))
			}
		})
	}
}

func TestDeriveIncrementalOfAContainerWithoutChanges(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	digest := "sha256:" + strings.Repeat("a", 64)
	templates := t.TempDir()
	previous := dockerTemplatesDir
	dockerTemplatesDir = templates
	t.Cleanup(func() { dockerTemplatesDir = previous })
	template := filepath.Join(templates, "my-test.xml")
	for name, tc := range map[string]struct {
		created     time.Duration // before the reference
		templateAge time.Duration
		digestOnly  bool
		prevDigest  string
		noVolumes   bool
		changed     bool
	}{
		"idle":              {created: time.Hour, templateAge: 9 * time.Hour},
		"without volumes":   {created: time.Hour, templateAge: 9 * time.Hour, noVolumes: true},
		"created again":     {created: -time.Minute, templateAge: 9 * time.Hour, changed: true},
		"new template":      {created: time.Hour, changed: true},
		"same digest":       {created: time.Hour, templateAge: 9 * time.Hour, digestOnly: true, prevDigest: "docker.io/library/nginx@" + digest},
		"no earlier digest": {created: time.Hour, templateAge: 9 * time.Hour, digestOnly: true, changed: true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(template, []byte("<Container/>"), 0o600); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-tc.templateAge)
			if err := os.Chtimes(template, at, at); err != nil {
				t.Fatal(err)
			}
			root := oldTree(t)
			mock := newClassicMock(t, false, root, since.Add(-tc.created).UTC().Format(time.RFC3339Nano))
			mock.inspectResp.Container.Image = "sha256:" + strings.Repeat("b", 64)
			mock.imageResp.ID = mock.inspectResp.Container.Image
			mock.imageResp.RepoDigests = []string{"nginx@" + digest}
			if tc.noVolumes {
				mock.inspectResp.Container.Mounts = nil
			}
			item := BackupItem{Name: "test", Type: "container", Settings: map[string]any{"appdata_only": false, "id": "abc123", SettingContainerImageDigestOnly: tc.digestOnly}}
			direct, derived, a, b := deriveNextTo(t, &ContainerHandler{cli: mock}, item, map[string]any{
				"changed_since":             since.UTC().Format(time.RFC3339),
				"prev_volume_listing_paths": map[string][]string{root: parentListing(t, root, false)},
				SettingPrevImageDigest:      tc.prevDigest,
			})
			if got, want := staged(t, b), staged(t, a); got != want {
				t.Errorf("derived\n%swant\n%s", got, want)
			}
			if got, want := resultFiles(derived), resultFiles(direct); got != want {
				t.Errorf("result = %s, want %s", got, want)
			}
			if got, _ := derived.Meta[MetaUnchanged].(bool); got == tc.changed {
				t.Errorf("unchanged = %t", got)
			}
		})
	}
}

// What the listing cannot vouch for is stored again.
func TestDeriveIncrementalInDoubt(t *testing.T) {
	since := time.Now().Add(-time.Hour).Truncate(time.Second)
	root := oldTree(t)
	fullDir := t.TempDir()
	item := BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": root}}
	full, err := (&FolderHandler{}).Backup(t.Context(), item, fullDir, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	listing, ok := readStagedListing(filepath.Join(fullDir, "data.tar"))
	if !ok {
		t.Fatal("no listing")
	}
	parent := ListingPaths(listing)
	for name, tc := range map[string]struct {
		parent []string
		edit   func(*TarIndex)
		want   []string
	}{
		"nothing": {want: nil},
		"snapshot now": {edit: func(l *TarIndex) {
			for i := range l.Files {
				l.Files[i].SQLiteSnapshot = l.Files[i].Path == "first"
			}
		}, want: []string{"first"}},
		"snapshot before": {parent: append(slices.Clone(parent), sqliteSnapshotListingMark+"first"), want: []string{"first"}},
		"same second": {edit: func(l *TarIndex) {
			for i := range l.Files {
				if l.Files[i].Path == "first" {
					l.Files[i].ModTime = since.UTC().Format(time.RFC3339)
				}
			}
		}, want: []string{"first"}},
		"not in the listing": {edit: func(l *TarIndex) {
			l.Files = slices.DeleteFunc(l.Files, func(e TarIndexEntry) bool { return e.Path == "first" })
		}, want: []string{"first"}},
		"listed twice": {edit: func(l *TarIndex) { l.Files = append(l.Files, l.Files...) }, want: []string{"dir/deep/other", "dir/file", "first"}},
		"old parent listing": {parent: func() []string {
			old := listing
			old.LinksMarked, old.Files = false, slices.Clone(old.Files)
			for i := range old.Files {
				old.Files[i].UID, old.Files[i].GID = nil, nil
				if old.Files[i].Path == "first" {
					old.Files[i].Mode = "0600"
				}
			}
			return ListingPaths(old)
		}(), want: []string{"first"}},
	} {
		t.Run(name, func(t *testing.T) {
			from := t.TempDir()
			if err := os.CopyFS(from, os.DirFS(fullDir)); err != nil {
				t.Fatal(err)
			}
			edited := listing
			edited.Files = slices.Clone(listing.Files)
			if tc.edit != nil {
				tc.edit(&edited)
			}
			raw, err := json.Marshal(edited)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(from, "data.tar"+ListingSuffix), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			prev := tc.parent
			if prev == nil {
				prev = parent
			}
			step := item
			step.Settings = map[string]any{"changed_since": since.UTC().Format(time.RFC3339), "prev_listing_paths": prev}
			to := t.TempDir()
			if _, err := DeriveIncremental(t.Context(), step, full, from, to, func() {}); err != nil {
				t.Fatal(err)
			}
			var files []string
			for _, e := range archived(t, filepath.Join(to, "data.tar")) {
				if e[0] == tar.TypeReg {
					files = append(files, strings.Fields(strings.ReplaceAll(e, "->", " "))[1])
				}
			}
			slices.Sort(files)
			if !slices.Equal(files, tc.want) {
				t.Errorf("stored %v, want %v", files, tc.want)
			}
		})
	}
}

func TestDeriveIncrementalRefusals(t *testing.T) {
	root := oldTree(t)
	fullDir := t.TempDir()
	settings := map[string]any{"path": root, "changed_since": time.Now().UTC().Format(time.RFC3339), "prev_listing_paths": parentListing(t, root, false)}
	full, err := (&FolderHandler{}).Backup(t.Context(), BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": root}}, fullDir, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	broken := func(name, body string) string {
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(fullDir)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	whole, err := os.ReadFile(filepath.Join(fullDir, "data.tar"))
	if err != nil {
		t.Fatal(err)
	}
	container := map[string]any{"changed_since": settings["changed_since"]}
	created := `{"Created":"2020-01-01T00:00:00Z"}`
	for name, tc := range map[string]struct {
		ctx      context.Context
		itemType string
		settings map[string]any
		from     string
		want     string
	}{
		"no reference":      {t.Context(), "folder", map[string]any{}, fullDir, "no reference time"},
		"no baseline":       {t.Context(), "folder", map[string]any{"changed_since": settings["changed_since"]}, fullDir, "no list of files"},
		"cancelled":         {cancelled, "folder", settings, fullDir, "canceled"},
		"another type":      {t.Context(), "vm", settings, fullDir, "no files to compare"},
		"broken listing":    {t.Context(), "folder", settings, broken("data.tar"+ListingSuffix, "{"), "reading the list of files"},
		"cut off":           {t.Context(), "folder", settings, broken("data.tar", string(whole[:len(whole)/2])), "reading the full capture"},
		"no capture":        {t.Context(), "folder", settings, filepath.Join(fullDir, "missing"), "reading the full capture"},
		"no container file": {t.Context(), "container", container, fullDir, "container settings"},
		"bad container":     {t.Context(), "container", container, broken("config.json", "{"), "container settings"},
		"bad volumes": {t.Context(), "container", container, func() string {
			dir := broken("config.json", created)
			if err := os.WriteFile(filepath.Join(dir, volumesFile), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}(), "volume list"},
		"volume without a listing": {t.Context(), "container", map[string]any{
			"changed_since": settings["changed_since"], "prev_volume_listing_paths": map[string][]string{"/data": {"."}},
		}, func() string {
			dir := broken("config.json", created)
			if err := os.WriteFile(filepath.Join(dir, volumesFile), []byte(`[{"source":"/data","archive":"volume_0.tar","backed_up":true}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}(), "volume /data"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DeriveIncremental(tc.ctx, BackupItem{Name: "docs", Type: tc.itemType, Settings: tc.settings}, full, tc.from, t.TempDir(), func() {})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// What the capture says about a container without volumes decides alone.
func TestDeriveIncrementalOfAContainerWithoutVolumes(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		created, prevDigest string
		meta                map[string]any
		unchanged           bool
	}{
		"nothing changed":    {created: "2020-01-01T00:00:00Z", unchanged: true},
		"created again":      {created: "2999-01-01T00:00:00Z"},
		"no creation time":   {},
		"same image digest":  {created: "2020-01-01T00:00:00Z", prevDigest: "nginx@" + digest, meta: map[string]any{MetaContainerImageDigest: "docker.io/library/nginx@" + digest}, unchanged: true},
		"other image digest": {created: "2020-01-01T00:00:00Z", prevDigest: "sha256:" + strings.Repeat("b", 64), meta: map[string]any{MetaContainerImageDigest: "docker.io/library/nginx@" + digest}},
		"dump":               {created: "2020-01-01T00:00:00Z", meta: map[string]any{MetaDatabaseDump: DatabaseDumpReport{Captured: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := t.TempDir(), t.TempDir()
			writeTest(t, from, "config.json", `{"Created":"`+tc.created+`"}`)
			writeTest(t, from, "image.tar", "image")
			got, err := DeriveIncremental(t.Context(), BackupItem{Name: "web", Type: "container", Settings: map[string]any{
				"changed_since": time.Now().UTC().Format(time.RFC3339), SettingPrevImageDigest: tc.prevDigest,
			}}, &BackupResult{Meta: tc.meta}, from, to, func() {})
			if err != nil {
				t.Fatal(err)
			}
			if unchanged, _ := got.Meta[MetaUnchanged].(bool); unchanged != tc.unchanged {
				t.Errorf("unchanged = %v, want %v", unchanged, tc.unchanged)
			}
			if _, err := os.Stat(filepath.Join(to, "config.json")); err != nil {
				t.Error(err)
			}
		})
	}
}

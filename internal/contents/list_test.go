package contents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// stepFiles is what one step of a Backup Chain stores of the item, by name.
type stepFiles map[string][]byte

func tree(names ...string) []byte {
	files := make([]engine.TarIndexEntry, len(names))
	for i, n := range names {
		files[i] = file(n)
	}
	return sidecar(files...)
}

func volumesJSON(volumes ...map[string]any) []byte {
	b, err := json.Marshal(volumes)
	if err != nil {
		panic(err)
	}
	return b
}

func stored(dest, archive string) map[string]any {
	return map[string]any{"source": "/src" + dest, "destination": dest, "backed_up": true, "archive": archive}
}

func skipped(dest, reason string) map[string]any {
	return map[string]any{"source": "/src" + dest, "destination": dest, "backed_up": false, "skip_reason": reason}
}

func with(v map[string]any, key string, value any) map[string]any {
	v = maps.Clone(v)
	v[key] = value
	return v
}

func unchanged(dest string) map[string]any { return skipped(dest, engine.SkipReasonUnchanged) }

func (s *store) chain(itemType string, steps ...stepFiles) contents.Query {
	s.t.Helper()
	q := contents.Query{Name: "plex", Type: itemType}
	for i, files := range steps {
		at := "job/" + string(rune('a'+i)) + "/plex"
		for name, body := range files {
			if err := s.Write(at+"/"+name, strings.NewReader(string(body))); err != nil {
				s.t.Fatal(err)
			}
		}
		q.Chain = append(q.Chain, contents.Step{Dir: at})
	}
	return q
}

func (s *store) list(q contents.Query) (contents.Listing, error) {
	return (&contents.Reader{Adapter: s, Passphrase: passphrase}).List(context.Background(), q)
}

func gaps(l contents.Listing) string {
	var out []string
	for _, g := range l.Gaps {
		out = append(out, string(rune('0'+g.Step))+":"+g.Volume)
	}
	return strings.Join(out, ",")
}

// dataArchive is the name that Vault gives the archive of the volume with the
// source /src/data.
const dataArchive = "volume_611bcbc9c3d929c0.tar"

func TestListChains(t *testing.T) {
	const idx, eff = engine.IndexSuffix, engine.ListingSuffix
	appConf := with(stored("/etc/app.conf", "f.tar"), "is_file", true)
	tests := []struct {
		name     string
		itemType string
		steps    []stepFiles
		archives string // from the archives
		recorded string // from the recorded listing; "=" when it is the same
		gaps     string // of recorded
	}{
		{"deleted file is left out", "folder", []stepFiles{
			{"data.tar" + idx: tree("gone", "keep"), "data.tar" + eff: tree("gone", "keep")},
			{"data.tar" + idx: tree("new"), "data.tar" + eff: tree("keep", "new")},
		}, "keep,new", "=", ""},
		{"no listing brings deleted files back", "folder", []stepFiles{
			{"data.tar" + idx: tree("gone", "keep")},
			{"data.tar" + idx: tree("new")},
		}, "gone,keep,new", "=", ""},
		{"unchanged volume comes from the step that stored it", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/data", "b.tar")),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "b.tar" + idx: tree("old", "d"), "b.tar" + eff: tree("old", "d")},
			{"volumes.json": volumesJSON(unchanged("/config"), stored("/data", "b.tar")),
				"b.tar" + idx: tree("e"), "b.tar" + eff: tree("d", "e")},
			{"volumes.json": volumesJSON(unchanged("/config"), unchanged("/data"))},
		}, "/config/c,/data/d,/data/e", "=", ""},
		{"volume that the Job leaves out", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/media", "b.tar")),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "b.tar" + idx: tree("film"), "b.tar" + eff: tree("film")},
			{"volumes.json": volumesJSON(unchanged("/config"), skipped("/media", "excluded"))},
		}, "/config/c", "=", ""},
		{"volume that the container no longer has", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/old", "b.tar")),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "b.tar" + idx: tree("o"), "b.tar" + eff: tree("o")},
			{"volumes.json": volumesJSON(unchanged("/config"))},
		}, "/config/c", "=", ""},
		{"volume mounted elsewhere since", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar")), "a.tar" + idx: tree("c"), "a.tar" + eff: tree("c")},
			{"volumes.json": volumesJSON(with(unchanged("/moved"), "source", "/src/config"))},
		}, "/moved/c", "=", ""},
		{"source mounted twice", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/one", "a.tar"), with(stored("/two", "b.tar"), "source", "/src/one")),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "b.tar" + idx: tree("c"), "b.tar" + eff: tree("c")},
			{"volumes.json": volumesJSON(unchanged("/one"), with(unchanged("/two"), "source", "/src/one"))},
		}, "/one/c,/two/c", "=", ""},
		{"no recorded source", "container", []stepFiles{
			{"volumes.json": volumesJSON(with(stored("/config", "a.tar"), "source", "")), "a.tar" + idx: tree("c"), "a.tar" + eff: tree("c")},
			{"volumes.json": volumesJSON(unchanged("/config"))},
		}, "/config/c", "=", ""},
		{"single file has no listing and is not a gap", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), appConf),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "f.tar" + idx: tree("app.conf")},
			{"volumes.json": volumesJSON(unchanged("/config"), unchanged("/etc/app.conf"))},
		}, "/config/c,/etc/app.conf", "=", ""},
		{"unchanged volume that no step holds", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar")), "a.tar" + idx: tree("c"), "a.tar" + eff: tree("c")},
			{"volumes.json": volumesJSON(unchanged("/config"), unchanged("/data"))},
		}, "/config/c", "=", "1:/data"},
		{"one volume lost its listing", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/data", "b.tar")),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "b.tar" + idx: tree("d")},
		}, "/config/c,/data/d", "=", "0:/data"},
		{"damaged listing", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/data", "b.tar")),
				"a.tar" + idx: tree("c"), "a.tar" + eff: tree("c"), "b.tar" + idx: tree("d"), "b.tar" + eff: []byte("{")},
		}, "/config/c,/data/d", "/config/c", "0:/data"},
		{"no volume map in the last step", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), skipped("/media", "excluded")), "a.tar" + idx: tree("c")},
			{"x.tar" + idx: tree("bare")},
		}, "/config/c,bare", "=", ""},
		{"no volume map, and an earlier volume without a list", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"))},
			{"x.tar" + idx: tree("bare")},
		}, "bare", "=", "0:"},
		{"step with only the plugin's installer", "plugin", []stepFiles{
			{"app.plg": []byte("x")},
			{"app.plg": []byte("x"), "config.tar" + idx: tree("app.cfg")},
		}, "app.cfg", "=", ""},
		{"step that lost its list", "plugin", []stepFiles{
			{"app.plg": []byte("x"), "config.tar": []byte("x")},
			{"config.tar" + idx: tree("app.cfg")},
		}, "app.cfg", "=", "0:"},
		{"more lists than archives", "folder", []stepFiles{
			{"data.tar" + idx: tree("a"), "other.tar" + idx: tree("b")},
		}, "a", "=", "0:"},
		{"ambiguous recorded listing", "folder", []stepFiles{
			{"data.tar" + idx: tree("a"), "data.tar" + eff: tree("a"), "other.tar" + eff: tree("b")},
		}, "a", "=", "0:"},
		{"mounts inside a mount own what is below them", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/config/cache", "b.tar"), with(stored("/config/app.conf", "f.tar"), "is_file", true)),
				"a.tar" + idx: tree("a", "app.conf", "cache/only", "cache/x.db", "cached"), "a.tar" + eff: tree("a", "app.conf", "cache/only", "cache/x.db", "cached"),
				"b.tar" + idx: tree("x.db"), "b.tar" + eff: tree("x.db"), "f.tar" + idx: tree("app.conf")},
		}, "/config/a,/config/app.conf,/config/cache/x.db,/config/cached", "=", ""},
		{"mounts inside a mount in a chain", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/config/cache", "b.tar")),
				"a.tar" + idx: tree("a", "cache/x.db"), "a.tar" + eff: tree("a", "cache/x.db"), "b.tar" + idx: tree("x.db"), "b.tar" + eff: tree("x.db")},
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), unchanged("/config/cache")),
				"a.tar" + idx: tree("cache/x.db"), "a.tar" + eff: tree("a", "cache/x.db")},
		}, "/config/a,/config/cache/x.db", "=", ""},
		{"stored volume without an archive", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/config", "a.tar"), stored("/data", "")), "a.tar" + idx: tree("c"), "a.tar" + eff: tree("c")},
		}, "/config/c", "=", "0:/data"},
		{"stored volume without an archive, and an older one", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/data", "b.tar")), "b.tar" + idx: tree("old"), "b.tar" + eff: tree("old")},
			{"volumes.json": volumesJSON(stored("/data", ""))},
		}, "/data/old", "=", "1:/data"},
		{"archive under the name a restore falls back to", "container", []stepFiles{
			{"volumes.json": volumesJSON(stored("/data", ""), with(stored("/old", ""), "index", 7)),
				dataArchive + ".zst": []byte("x"), dataArchive + ".zst" + idx: tree("d"), dataArchive + ".zst" + eff: tree("d"),
				"volume_7.tar": []byte("x"), "volume_7.tar" + idx: tree("o"), "volume_7.tar" + eff: tree("o")},
		}, "/data/d,/old/o", "=", ""},
		{"path that leaves the folder", "folder", []stepFiles{
			{"data.tar" + idx: tree("a", "../../etc/shadow"), "data.tar" + eff: tree("a", "../../etc/shadow")},
		}, "a", "=", "0:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStore(t)
			q := s.chain(tt.itemType, tt.steps...)
			want := tt.recorded
			if want == "=" {
				want = tt.archives
			}
			l, err := s.list(q)
			if err != nil || paths(l.Files) != want || gaps(l) != tt.gaps {
				t.Errorf("recorded = %s, gaps %q, %v; want %s, gaps %q", paths(l.Files), gaps(l), err, want, tt.gaps)
			}
			if (l.Incomplete() == nil) != (tt.gaps == "") || tt.gaps != "" && !errors.Is(l.Incomplete(), contents.ErrIncomplete) {
				t.Errorf("Incomplete() = %v with gaps %q", l.Incomplete(), gaps(l))
			}
			q.FromArchives = true
			if l, err = s.list(q); err != nil || paths(l.Files) != tt.archives {
				t.Errorf("from archives = %s, %v; want %s", paths(l.Files), err, tt.archives)
			}
			s.checkClosed()
		})
	}
}

func TestListWithoutAnyList(t *testing.T) {
	s := newStore(t)
	for name, q := range map[string]contents.Query{
		"no steps":      {Name: "plex", Type: "folder"},
		"only archives": s.chain("folder", stepFiles{"data.tar": []byte("x")}, stepFiles{"data.tar": []byte("x")}),
		"not in it":     {Name: "plex", Type: "folder", Chain: []contents.Step{{Absent: true}}},
	} {
		if l, err := s.list(q); !errors.Is(err, contents.ErrNoListing) {
			t.Errorf("%s = %+v, %v; want ErrNoListing", name, l, err)
		}
	}
	// A backup that is there and empty is not one without a list.
	l, err := s.list(s.chain("container", stepFiles{"volumes.json": volumesJSON()}))
	if err != nil || l.Files == nil || len(l.Files) != 0 || l.Incomplete() != nil {
		t.Errorf("container without volumes = %+v, %v", l, err)
	}
}

// The recorded listing of the last step is enough by itself. The archives'
// lists are needed from every step.
func TestListReadsEarlierStepsOnlyWhenNeeded(t *testing.T) {
	s := newStore(t)
	q := s.chain("folder", stepFiles{}, stepFiles{"data.tar" + index: tree("b"), "data.tar" + listing: tree("a", "b")})
	if l, err := s.list(q); err != nil || paths(l.Files) != "a,b" || l.Incomplete() != nil {
		t.Errorf("recorded = %+v, %v", l, err)
	}
	q.FromArchives = true
	l, err := s.list(q)
	if err != nil || gaps(l) != "0:" || !storage.IsNotExist(l.Gaps[0].Err) {
		t.Errorf("from archives = %+v, %v; want a gap at the missing step", l, err)
	}
	// So is a step whose kind is unknown.
	invalid := errors.New("invalid manifest ID")
	q.Chain[1] = contents.Step{Err: invalid}
	for _, q.FromArchives = range []bool{true, false} {
		if l, err := s.list(q); err != nil || !errors.Is(l.Incomplete(), invalid) {
			t.Errorf("from archives %v: step of unknown kind = %+v, %v", q.FromArchives, l, err)
		}
	}
	// Without a listing in the last step the missing one matters.
	s = newStore(t)
	q = s.chain("folder", stepFiles{"data.tar" + index: tree("a")}, stepFiles{"data.tar" + index: tree("b")})
	q.Chain[0].Dir = "job/lost/plex"
	if l, err := s.list(q); err != nil || gaps(l) != "0:" {
		t.Errorf("lost step = %+v, %v", l, err)
	}
}

// Object storage has no directories, so a step that was lost lists as empty. A
// step without a volume map cannot say that it does not hold a volume.
func TestListContainerStepWithoutVolumeMap(t *testing.T) {
	newest := stepFiles{"volumes.json": volumesJSON(stored("/config", "a.tar")), "a.tar" + index: tree("c")}
	for name, lost := range map[string]stepFiles{"nothing left": {"other.txt": []byte("x")}, "map lost": {"a.tar" + index: tree("old")}} {
		s := newStore(t)
		q := s.chain("container", lost, newest)
		if l, err := s.list(q); err != nil || gaps(l) != "0:/config" || !errors.Is(l.Incomplete(), contents.ErrMissing) {
			t.Errorf("%s: recorded = %+v, %v", name, l, err)
		}
		q.FromArchives = true
		if l, err := s.list(q); err != nil || gaps(l) != "0:" || !errors.Is(l.Incomplete(), contents.ErrMissing) {
			t.Errorf("%s: from archives = %+v, %v; want the whole step as a gap", name, l, err)
		}
	}
}

func TestListSizesAndMarks(t *testing.T) {
	s := newStore(t)
	entries := []engine.TarIndexEntry{
		{Path: "a.db", Size: 9, SQLiteSnapshot: true}, {Path: "sub", Size: 4096, IsDir: true}, {Path: "to", Size: 5, IsSymlink: true},
	}
	body, err := json.Marshal(engine.TarIndex{Version: 1, Archive: "data.tar", Files: entries})
	if err != nil {
		t.Fatal(err)
	}
	q := s.chain("folder", stepFiles{"data.tar" + listing: body, "data.tar" + index: body})
	l, err := s.list(q)
	if err != nil || l.Archive != "data.tar" || !l.Files[0].SQLiteSnapshot || l.Files[0].Size != 9 || l.Files[1].Size != 0 || l.Files[2].Size != 0 {
		t.Errorf("recorded = %+v, %v; want the mark, and no size for the folder and the link", l, err)
	}
	q.FromArchives = true
	if l, err = s.list(q); err != nil || l.Files[0].SQLiteSnapshot {
		t.Errorf("from archives = %+v, %v; want no mark", l, err)
	}
}

func TestListNamesStaleSidecars(t *testing.T) {
	s := newStore(t)
	l, err := s.list(s.chain("container",
		stepFiles{"volumes.json": volumesJSON(stored("/d", "a.tar")), "a.tar" + index: tree("a.db", "a.db-wal", "b.db", "b.db-wal", "c.db-wal")},
		stepFiles{"volumes.json": volumesJSON(stored("/d", "a.tar")), "a.tar" + index: tree("a.db")}))
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(l.Stale)); !slices.Equal(got, []string{"/d/a.db-wal"}) {
		t.Errorf("stale = %v, want only the one older than its database", got)
	}
	if !strings.Contains(paths(l.Files), "/d/a.db-wal") {
		t.Errorf("files = %s; a stale sidecar is still what a restore brings back", paths(l.Files))
	}
}

func TestListOneArchive(t *testing.T) {
	s := newStore(t)
	q := s.chain("container",
		stepFiles{"volumes.json": volumesJSON(stored("/c", "a.tar.zst")), "a.tar.zst" + index: tree("old")},
		stepFiles{"volumes.json": volumesJSON(stored("/c", "a.tar")), "a.tar" + index: tree("new"), "b.tar" + index: tree("other")})
	q.FromArchives = true
	q.Archive = "a.tar"
	if l, err := s.list(q); err != nil || paths(l.Files) != "new,old" {
		t.Errorf("a.tar = %+v, %v", l, err)
	}
	q.Archive = "none.tar"
	if l, err := s.list(q); err == nil && l.Incomplete() == nil {
		t.Errorf("an archive that is not there = %+v", l)
	}
	q.Chain = []contents.Step{{Dir: "job/lost/plex"}}
	if l, err := s.list(q); err != nil || !errors.Is(l.Incomplete(), contents.ErrUnopened) {
		t.Errorf("an archive of a lost step = %+v, %v", l, err)
	}
}

func TestListEncrypted(t *testing.T) {
	s := newStore(t)
	q := s.chain("folder", stepFiles{"data.tar" + listing + ".age": s.seal(tree("a"))})
	if l, err := s.list(q); err != nil || paths(l.Files) != "a" {
		t.Errorf("listing = %+v, %v", l, err)
	}
	for pass, want := range map[string]error{"": contents.ErrNoPassphrase, "wrong": contents.ErrUnopened} {
		l, err := (&contents.Reader{Adapter: s, Passphrase: pass}).List(context.Background(), q)
		if err != nil || !errors.Is(l.Incomplete(), want) {
			t.Errorf("passphrase %q = %+v, %v; want %v", pass, l, err, want)
		}
	}
	q = s.chain("container", stepFiles{"volumes.json.age": s.seal(volumesJSON())})
	if l, err := (&contents.Reader{Adapter: s}).List(context.Background(), q); err != nil || !errors.Is(l.Incomplete(), contents.ErrNoPassphrase) {
		t.Errorf("volume map without a passphrase = %+v, %v", l, err)
	}
}

func TestListStopsWhenCancelled(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (&contents.Reader{Adapter: s}).List(ctx, s.chain("folder", stepFiles{"data.tar" + index: tree("a")}))
	if !errors.Is(err, context.Canceled) || s.opened != 0 {
		t.Errorf("List = %v after opening %d files", err, s.opened)
	}
}

// Cancelling takes effect between two lists, not only before the first.
func TestListStopsBetweenVolumes(t *testing.T) {
	for _, fromArchives := range []bool{true, false} {
		s := newStore(t)
		q := s.chain("container", stepFiles{
			"volumes.json":  volumesJSON(stored("/a", "a.tar"), stored("/b", "b.tar"), stored("/c", "c.tar")),
			"a.tar" + index: tree("a"), "b.tar" + index: tree("b"), "c.tar" + index: tree("c"),
		})
		q.FromArchives = fromArchives
		ctx, cancel := context.WithCancel(context.Background())
		s.onRead = func(p string) {
			if strings.HasSuffix(p, "a.tar"+index) {
				cancel()
			}
		}
		r := contents.Reader{Adapter: s}
		if _, err := r.List(ctx, q); !errors.Is(err, context.Canceled) || s.opened != 2 {
			t.Errorf("from archives %v: List = %v after opening %d files, want 2", fromArchives, err, s.opened)
		}
	}
}

// One Reader reads no file and lists no directory twice, whatever it is asked.
func TestReaderReadsNothingTwice(t *testing.T) {
	s := newStore(t)
	steps := []stepFiles{{
		"volumes.json":  volumesJSON(stored("/a", "a.tar"), stored("/b", "b.tar")),
		"a.tar" + index: tree("a"), "a.tar" + listing: tree("a"), "b.tar" + index: tree("b"), "b.tar" + listing: tree("b"),
	}}
	for range 9 {
		steps = append(steps, stepFiles{
			"volumes.json": volumesJSON(stored("/a", "a.tar"), unchanged("/b")), "a.tar" + index: tree("a"), "a.tar" + listing: tree("a"),
		})
	}
	q := s.chain("container", steps...)
	r := contents.Reader{Adapter: s}
	if l, err := r.List(t.Context(), q); err != nil || paths(l.Files) != "/a/a,/b/b" {
		t.Fatalf("List = %+v, %v", l, err)
	}
	if _, err := r.Volumes(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	// Ten volume maps and one listing for each volume.
	if s.opened != 12 || s.listed != 10 {
		t.Errorf("%d files read and %d directories listed, want 12 and 10", s.opened, s.listed)
	}
}

// A volume map that anyone can put on the storage must not take seconds.
func TestListManyVolumes(t *testing.T) {
	for name, source := range map[string]func(i int) string{
		"different sources": func(i int) string { return fmt.Sprintf("/s/%d", i) },
		"one source":        func(int) string { return "/s" },
		"no source":         func(int) string { return "" },
	} {
		s := newStore(t)
		var first, last []map[string]any
		for i := range 20_000 {
			v := map[string]any{"source": source(i), "destination": fmt.Sprintf("/d/%d", i)}
			first = append(first, with(with(v, "backed_up", true), "archive", fmt.Sprintf("%d.tar", i)))
			last = append(last, with(v, "skip_reason", engine.SkipReasonUnchanged))
		}
		q := s.chain("container", stepFiles{"volumes.json": volumesJSON(first...)}, stepFiles{"volumes.json": volumesJSON(last...)})
		start := time.Now()
		l, err := s.list(q)
		took := time.Since(start)
		if err != nil || len(l.Gaps) != 20_000 {
			t.Fatalf("%s: %d gaps, %v", name, len(l.Gaps), err)
		}
		t.Logf("%s: %v", name, took)
		if took > time.Second { // about 50 ms; seconds when it is quadratic
			t.Errorf("%s: 20,000 volumes took %v", name, took)
		}
	}
}

func id(b byte) dedup.ID { return dedup.ID{b} }

// repo is a deduplicated repository by manifest ID.
type repo map[dedup.ID]dedup.Manifest

func (r repo) open() (contents.Manifests, error) {
	return func(i dedup.ID) (dedup.Manifest, error) {
		m, ok := r[i]
		if !ok {
			return m, errDropped
		}
		return m, nil
	}, nil
}

func chunk(b byte, size int64) dedup.ManifestEntry {
	return dedup.ManifestEntry{Size: size, Mode: 0o600, Chunks: []dedup.ID{id(b)}}
}

func containerRepo() repo {
	return repo{
		id(1): {Files: map[string]dedup.ManifestEntry{
			"__inspect": chunk(9, 1), "__vol__/config": chunk(2, 1), "__vol__/config/cache": chunk(3, 1),
			"__volfile__/etc/app.conf": chunk(9, 7), "__vol__/media": {Size: -1}, "later": chunk(9, 1),
		}},
		id(2): {
			Files: map[string]dedup.ManifestEntry{"a.db": {Size: 5, SQLiteSnapshot: true}, "fake.db": {Mode: 0o120777}, "go.db": {Mode: uint32(os.ModeSymlink)}},
			Links: map[string]dedup.ManifestLink{"cache": {Target: "/mnt/fast"}, "to": {Target: "a.db"}},
		},
		id(3): {Files: map[string]dedup.ManifestEntry{"c": {Size: 1}}},
	}
}

func deduplicated(r repo, itemType string, steps ...contents.Step) (contents.Listing, error) {
	return (&contents.Reader{Manifests: r.open}).List(context.Background(), contents.Query{Name: "plex", Type: itemType, Chain: steps})
}

func TestListDeduplicated(t *testing.T) {
	top := id(1)
	r := containerRepo()
	l, err := deduplicated(r, "container", contents.Step{Manifest: &top})
	if err != nil || l.Incomplete() != nil {
		t.Fatalf("listing = %+v, %v", l, err)
	}
	// The link /config/cache is covered by the volume mounted there.
	if got, want := paths(l.Files), "/config/a.db,/config/cache/c,/config/fake.db,/config/go.db,/config/to,/etc/app.conf,later"; got != want {
		t.Errorf("files = %s, want %s", got, want)
	}
	for _, f := range l.Files {
		link := f.Path == "/config/to" || f.Path == "/config/fake.db" || f.Path == "/config/go.db"
		if f.IsSymlink != link || link && f.Size != 0 {
			t.Errorf("%+v, want link = %v", f, link)
		}
	}

	delete(r, id(3))
	if l, err = deduplicated(r, "container", contents.Step{Manifest: &top}); err != nil || gaps(l) != "0:/config/cache" || !errors.Is(l.Incomplete(), errDropped) {
		t.Errorf("unreadable volume = %+v, %v", l, err)
	}
	// In a folder those names are files.
	if l, err = deduplicated(r, "folder", contents.Step{Manifest: &top}); err != nil || len(l.Files) != 6 {
		t.Errorf("folder = %s, %v", paths(l.Files), err)
	}
}

func TestListRefusesADamagedManifest(t *testing.T) {
	top := id(1)
	hostile := dedup.Manifest{Links: map[string]dedup.ManifestLink{"../out": {Target: "x"}}}
	for name, r := range map[string]repo{"gone": {}, "hostile link": {top: hostile}} {
		if l, err := deduplicated(r, "folder", contents.Step{Manifest: &top}); err != nil || l.Incomplete() == nil || len(l.Files) != 0 {
			t.Errorf("%s = %+v, %v", name, l, err)
		}
	}
	r := containerRepo()
	r[id(2)] = hostile
	if l, err := deduplicated(r, "container", contents.Step{Manifest: &top}); err != nil || gaps(l) != "0:/config" {
		t.Errorf("hostile volume = %+v, %v", l, err)
	}
	for name, open := range map[string]func() (contents.Manifests, error){
		"none":   nil,
		"locked": func() (contents.Manifests, error) { return nil, errDropped },
	} {
		l, err := (&contents.Reader{Manifests: open}).List(context.Background(), contents.Query{Type: "folder", Chain: []contents.Step{{Manifest: &top}}})
		if err != nil || l.Incomplete() == nil {
			t.Errorf("repository %s = %+v, %v", name, l, err)
		}
	}
}

func TestListMixedChain(t *testing.T) {
	top := id(1)
	s := newStore(t)
	q := s.chain("container", stepFiles{}, stepFiles{
		"volumes.json":  volumesJSON(unchanged("/config"), stored("/config/cache", "b.tar")),
		"b.tar" + index: tree("new"), "b.tar" + listing: tree("new"),
	})
	q.Chain[0] = contents.Step{Manifest: &top}
	for _, q.FromArchives = range []bool{true, false} {
		l, err := (&contents.Reader{Adapter: s, Manifests: containerRepo().open}).List(context.Background(), q)
		if err != nil || l.Incomplete() != nil || !strings.HasPrefix(paths(l.Files), "/config/a.db,/config/cache/new,/config/fake.db") {
			t.Errorf("from archives %v = %s, %v, %v", q.FromArchives, paths(l.Files), l.Incomplete(), err)
		}
	}
}

func TestChainVolumes(t *testing.T) {
	s := newStore(t)
	r := contents.Reader{Adapter: s}
	q := s.chain("container",
		stepFiles{"volumes.json": volumesJSON(stored("/c", "volume_a.tar"), with(stored("/f", "volume_f.tar"), "is_file", true), stored("/x", "volume_x.tar"))},
		stepFiles{"volumes.json": volumesJSON(unchanged("/f"), stored("/c", "volume_b.tar"), skipped("/x", "excluded"))})
	lost, err := r.Volumes(t.Context(), q)
	if got := gaps(contents.Listing{Gaps: lost.Gaps}); err != nil || got != "0:/f,0:/c,1:/c" {
		t.Errorf("without the archives: gaps %s, %v", got, err)
	}
	q = s.chain("container",
		stepFiles{"volumes.json": volumesJSON(stored("/c", "volume_a.tar"), with(stored("/f", "volume_f.tar"), "is_file", true), stored("/x", "volume_x.tar")), "volume_a.tar": []byte("x"), "volume_f.tar": []byte("x")},
		stepFiles{"volumes.json": volumesJSON(unchanged("/f"), stored("/c", "volume_b.tar"), skipped("/x", "excluded")), "volume_b.tar.zst": []byte("x")})
	r = contents.Reader{Adapter: s}
	all, err := r.Volumes(t.Context(), q)
	got := all.Volumes
	if err != nil || len(got) != 2 || len(all.Gaps) != 0 || !slices.Equal(all.Mounts, []string{"/f", "/c", "/x"}) {
		t.Fatalf("volumes = %+v, %v", all, err)
	}
	if v := got[0]; v.Destination != "/f" || !v.IsFile || !slices.Equal(v.Archives, []string{"volume_f.tar", ""}) {
		t.Errorf("unchanged file = %+v", v)
	}
	if v := got[1]; v.Destination != "/c" || v.IsFile || !slices.Equal(v.Archives, []string{"volume_a.tar", "volume_b.tar"}) {
		t.Errorf("volume = %+v", v)
	}
	s.put("volumes.json", []byte("{"))
	if _, err := r.Volumes(t.Context(), contents.Query{Type: "container", Chain: []contents.Step{{Dir: dir}}}); !errors.Is(err, contents.ErrCorrupt) {
		t.Errorf("damaged map = %v, want ErrCorrupt", err)
	}
	none := newStore(t)
	if _, err := (&contents.Reader{Adapter: none}).Volumes(t.Context(), none.chain("container", stepFiles{"b.tar": []byte("x")})); !errors.Is(err, contents.ErrMissing) {
		t.Errorf("no volume map = %v, want ErrMissing", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Volumes(ctx, q); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled = %v", err)
	}
}

// A step with a damaged volume map is a gap. Archives that carry the name Vault
// makes from the source are found all the same; an older name proves nothing.
func TestVolumesOfAStepWithADamagedMap(t *testing.T) {
	const confArchive = "volume_971b115c93950b04.tar"
	for name, damaged := range map[string][]byte{"damaged": []byte("{"), "lost": nil} {
		s := newStore(t)
		full := stepFiles{
			dataArchive + ".gz": []byte("x"), dataArchive + ".gz" + index: tree("a.db", "d"), dataArchive + ".gz" + listing: tree("a.db", "d"),
			confArchive: []byte("x"), confArchive + index: tree("app.conf"), "volume_0.tar": []byte("x"), "volume_0.tar" + index: tree("c"),
		}
		if damaged != nil {
			full["volumes.json"] = damaged
		}
		q := s.chain("container", full, stepFiles{"volumes.json": volumesJSON(unchanged("/data"), unchanged("/etc/app.conf"), unchanged("/config"))})
		r := contents.Reader{Adapter: s}
		got, err := r.Volumes(t.Context(), q)
		if err != nil || len(got.Volumes) != 3 || len(got.Gaps) != 1 || got.Gaps[0].Step != 0 || got.Gaps[0].Volume != "" {
			t.Fatalf("%s: volumes = %+v, %v", name, got, err)
		}
		if v := got.Volumes[0]; v.Archives[0] != dataArchive+".gz" || v.IsFile {
			t.Errorf("%s: /data = %+v", name, v)
		}
		if v := got.Volumes[1]; v.Archives[0] != confArchive || !v.IsFile {
			t.Errorf("%s: /etc/app.conf = %+v", name, v)
		}
		if v := got.Volumes[2]; v.Archives[0] != "" {
			t.Errorf("%s: /config = %+v, but volume_0 may be another volume", name, v)
		}
		l, err := r.List(t.Context(), q)
		if err != nil || paths(l.Files) != "/data/a.db,/data/d,/etc/app.conf" || gaps(l) != "0:/data,0:/etc/app.conf,0:/config" {
			t.Errorf("%s: list = %s, gaps %s, %v", name, paths(l.Files), gaps(l), err)
		}
	}
}

// A restore of a container's classic chain takes nothing from a deduplicated
// step. Files that a later step recorded but no other step holds are a gap.
func TestListUnusedStep(t *testing.T) {
	for name, tt := range map[string]struct {
		archived []byte
		listed   []byte
		want     string
		gaps     string
	}{
		"everything stored again": {tree("a", "b"), tree("a", "b"), "/c/a,/c/b", ""},
		"only what changed":       {tree("b"), tree("a", "b"), "/c/b", "1:/c"},
		"no listing to tell":      {tree("b"), nil, "/c/b", "1:/c"},
	} {
		s := newStore(t)
		last := stepFiles{"volumes.json": volumesJSON(stored("/c", "a.tar")), "a.tar" + index: tt.archived}
		if tt.listed != nil {
			last["a.tar"+listing] = tt.listed
		}
		q := s.chain("container", stepFiles{}, last)
		top := id(1)
		q.Chain[0] = contents.Step{Manifest: &top, Unused: true}
		for _, q.FromArchives = range []bool{true, false} {
			if l, err := s.list(q); err != nil || paths(l.Files) != tt.want || gaps(l) != tt.gaps {
				t.Errorf("%s, from archives %v: %s, gaps %q, %v; want %s, gaps %q", name, q.FromArchives, paths(l.Files), gaps(l), err, tt.want, tt.gaps)
			}
		}
	}
}

// Later steps win, whatever order the lists have.
func TestListMergesUnsortedSteps(t *testing.T) {
	s := newStore(t)
	q := s.chain("folder",
		stepFiles{"data.tar" + index: tree("z", "b", "a")}, stepFiles{"data.tar" + index: tree("y", "c", "b")},
		stepFiles{"data.tar" + index: tree("d", "c", "a", "x")})
	q.FromArchives = true
	if l, err := s.list(q); err != nil || paths(l.Files) != "a,b,c,d,x,y,z" {
		t.Errorf("files = %s, %v", paths(l.Files), err)
	}
}

func TestLostArchives(t *testing.T) {
	type step = stepFiles
	config, data := stored("/config", "volume_a.tar"), stored("/data", "volume_b.tar")
	file := with(config, "is_file", true)
	for name, tc := range map[string]struct {
		itemType string
		steps    []step
		pick     []string
		want     string // step:volume:needed
	}{
		"whole":                  {"container", []step{{"volumes.json": volumesJSON(config), "volume_a.tar": nil}}, nil, ""},
		"unknown contents":       {"container", []step{{"volumes.json": volumesJSON(config, data), "volume_b.tar": nil}}, nil, "0:/config:true"},
		"volume was empty":       {"container", []step{{"volumes.json": volumesJSON(config), "volume_a.tar.index.json": tree()}}, nil, "0:/config:false"},
		"unchanged and gone":     {"container", []step{{"volumes.json": volumesJSON(config)}, {"volumes.json": volumesJSON(unchanged("/config"))}}, nil, "0:/config:true"},
		"left out later":         {"container", []step{{"volumes.json": volumesJSON(config)}, {"volumes.json": volumesJSON(skipped("/config", "matches exclusion pattern"))}}, nil, ""},
		"single file, replaced":  {"container", []step{{"volumes.json": volumesJSON(file)}, {"volumes.json": volumesJSON(file), "volume_a.tar": nil}}, nil, ""},
		"single file, newest":    {"container", []step{{"volumes.json": volumesJSON(file), "volume_a.tar": nil}, {"volumes.json": volumesJSON(file)}}, nil, "1:/config:true"},
		"single file, unchanged": {"container", []step{{"volumes.json": volumesJSON(file)}, {"volumes.json": volumesJSON(unchanged("/config"))}}, nil, "0:/config:true"},
		"folder, then a file":    {"container", []step{{"volumes.json": volumesJSON(config)}, {"volumes.json": volumesJSON(file), "volume_a.tar": nil}}, nil, ""},
		"file, then a folder":    {"container", []step{{"volumes.json": volumesJSON(file)}, {"volumes.json": volumesJSON(config), "volume_a.tar": nil}}, nil, ""},
		"no step stored it":      {"container", []step{{"volumes.json": volumesJSON(data), "volume_b.tar": nil}, {"volumes.json": volumesJSON(unchanged("/config"), unchanged("/data"))}}, nil, "1:/config:true"},
		"another volume picked":  {"container", []step{{"volumes.json": volumesJSON(config, data), "volume_b.tar": nil}}, []string{"/data/x"}, "0:/config:false"},
		"all stored again": {"container", []step{
			{"volumes.json": volumesJSON(config), "volume_a.tar.index.json": tree("x")},
			{"volumes.json": volumesJSON(config), "volume_a.tar": nil, "volume_a.tar.index.json": tree("x")}}, nil, "0:/config:false"},
		"deleted since": {"folder", []step{
			{"data.tar.index.json": tree("old", "x")},
			{"data.tar": nil, "data.tar.index.json": tree("x"), "data.tar.listing.json": tree("x")}}, nil, "0::false"},
		"kept since": {"folder", []step{
			{"data.tar.index.json": tree("old", "x")},
			{"data.tar": nil, "data.tar.index.json": tree("x"), "data.tar.listing.json": tree("old", "x")}}, nil, "0::true"},
		"no list, picked later": {"folder", []step{{"folder_meta.json": nil}, {"data.tar": nil, "data.tar.index.json": tree("x")}}, []string{"x"}, "0::false"},
		"no list, picked other": {"folder", []step{{"folder_meta.json": nil}, {"data.tar": nil, "data.tar.index.json": tree("x")}}, []string{"y"}, "0::true"},
		"plugin":                {"plugin", []step{{"x.plg": nil}}, nil, "0::true"},
		"VM":                    {"vm", []step{{"vm_meta.json": nil}}, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			got, err := (&contents.Reader{Adapter: s}).LostArchives(t.Context(), s.chain(tc.itemType, tc.steps...), tc.pick)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, l := range got {
				out = append(out, fmt.Sprintf("%d:%s:%v", l.Step, l.Volume, l.Needed))
			}
			if strings.Join(out, ",") != tc.want {
				t.Errorf("lost %v, want %q", out, tc.want)
			}
		})
	}
	s := newStore(t)
	if _, err := (&contents.Reader{Adapter: s}).LostArchives(t.Context(), s.chain("container", step1NoMap()), nil); !errors.Is(err, contents.ErrMissing) {
		t.Errorf("without a volumes.json: %v", err)
	}
	if got, err := (&contents.Reader{Adapter: s}).LostArchives(t.Context(), contents.Query{Type: "folder"}, nil); got != nil || err != nil {
		t.Errorf("without a chain: %v, %v", got, err)
	}
}

func step1NoMap() stepFiles { return stepFiles{"volume_a.tar": nil} }

// countingStore counts how often each file is read.
type countingStore struct {
	*store
	reads map[string]int
}

func (s countingStore) Read(name string) (io.ReadCloser, error) {
	s.reads[name]++
	return s.store.Read(name)
}

// Several steps of a tree can have lost their archive, for example after a cleanup
// of the folder. The list of each step is still downloaded once (#1088).
func TestLostArchivesReadsEachListOnce(t *testing.T) {
	for itemType, base := range map[string]string{"container": "volume_a.tar", "folder": "data.tar"} {
		s := countingStore{newStore(t), map[string]int{}}
		var steps []stepFiles
		for range 6 {
			step := stepFiles{base + ".index.json": tree("x"), base + ".listing.json": tree("x")}
			if itemType == "container" {
				step["volumes.json"] = volumesJSON(stored("/config", base))
			}
			steps = append(steps, step)
		}
		lost, err := (&contents.Reader{Adapter: s}).LostArchives(t.Context(), s.chain(itemType, steps...), nil)
		if err != nil || len(lost) != 6 {
			t.Fatalf("lost %+v, %v", lost, err)
		}
		for i, l := range lost {
			if l.Step != i || l.Needed != (i == 5) {
				t.Errorf("lost[%d] = %+v", i, l)
			}
		}
		for name, n := range s.reads {
			// The index of a lost archive counts for it and for the steps before.
			if n > 2 {
				t.Errorf("%s was read %d times", name, n)
			}
		}
	}
}

// Stop ends the check between two lost volumes, whose lists can be long (#1088).
func TestLostArchivesStopsBetweenVolumes(t *testing.T) {
	s := newStore(t)
	q := s.chain("container", stepFiles{
		"volumes.json":  volumesJSON(stored("/a", "a.tar"), stored("/b", "b.tar"), stored("/c", "c.tar")),
		"a.tar" + index: tree("a"), "b.tar" + index: tree("b"), "c.tar" + index: tree("c"),
	})
	ctx, cancel := context.WithCancel(t.Context())
	s.onRead = func(p string) {
		if strings.HasSuffix(p, "c.tar"+index) { // it starts with the last one
			cancel()
		}
	}
	if _, err := (&contents.Reader{Adapter: s}).LostArchives(ctx, q, nil); !errors.Is(err, context.Canceled) || s.opened != 2 {
		t.Errorf("LostArchives = %v after opening %d files, want 2", err, s.opened)
	}
}

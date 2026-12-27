package recovery

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// testVolume is one mount of a container in one run.
type testVolume struct {
	source, dest, archive string
	files                 string   // what the archive holds, space-separated; the content is the run and path
	listing               []string // the effective listing; nil writes none
	unchanged, noArchive  bool
}

// writeContainerRun stores a classic run of the container "app".
func writeContainerRun(t *testing.T, root, run, backupType string, volumes ...testVolume) {
	t.Helper()
	index := func(paths []string) string {
		idx := engine.TarIndex{Version: 1, LinksMarked: true, Files: []engine.TarIndexEntry{}}
		for _, p := range paths {
			idx.Files = append(idx.Files, engine.TarIndexEntry{Path: p, Size: int64(len(run + ":" + p)), Mode: "0644"})
		}
		body, err := json.Marshal(idx)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	var recorded []map[string]any
	files := map[string]string{}
	for _, v := range volumes {
		entry := map[string]any{"source": v.source, "destination": v.dest, "backed_up": !v.unchanged}
		if v.unchanged {
			entry["skip_reason"] = engine.SkipReasonUnchanged
		} else {
			entry["archive"] = v.archive
		}
		recorded = append(recorded, entry)
		if v.unchanged || v.noArchive {
			continue
		}
		var entries []tarEntry
		for _, p := range strings.Fields(v.files) {
			entries = append(entries, tarEntry{name: p, body: run + ":" + p, typ: tar.TypeReg})
		}
		files[v.archive] = buildTar(t, entries)
		files[v.archive+engine.IndexSuffix] = index(strings.Fields(v.files))
		if v.listing != nil {
			files[v.archive+engine.ListingSuffix] = index(v.listing)
		}
	}
	body, err := json.Marshal(recorded)
	if err != nil {
		t.Fatal(err)
	}
	files["volumes.json"] = string(body)
	writeClassicRun(t, root, "C", run, backupType, run+"T02:00:00Z", Item{Name: "app", Type: "container"}, files)
}

func damage(t *testing.T, root, run, name, content string) {
	t.Helper()
	file := filepath.Join(root, "C", run, "app", name)
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func latest(t *testing.T, s *Session) Point {
	t.Helper()
	p, err := s.FindPoint("C/latest")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// listed returns the volume files that Contents lists, and what it misses.
func listed(t *testing.T, s *Session, p Point) (string, string) {
	t.Helper()
	l, err := s.Contents(t.Context(), p, "app")
	if err != nil {
		return "error: " + err.Error(), ""
	}
	var names []string
	for _, e := range l.Entries {
		if !e.IsDir && !strings.HasPrefix(e.Path, metadataDir) {
			names = append(names, e.Path)
		}
	}
	missing := ""
	if len(l.Missing) > 0 {
		missing = errors.Join(l.Missing...).Error()
	}
	return strings.Join(names, " "), missing
}

// extracted returns the files that Extract wrote, each with the run its content
// comes from, metadata left out unless it is a volume archive.
func extracted(t *testing.T, s *Session, p Point, opts ExtractOptions) (string, ItemReport) {
	t.Helper()
	opts.Dest = t.TempDir()
	rep, err := s.Extract(t.Context(), p, opts)
	if err != nil {
		t.Fatal(err)
	}
	ir := rep.Items[0]
	var out []string
	err = filepath.WalkDir(ir.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(ir.Dir, p)
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, ".json") {
			return nil
		}
		body, err := os.ReadFile(p)
		run, _, _ := strings.Cut(string(body), ":")
		if strings.HasSuffix(rel, ".tar") {
			run = "archive"
		}
		out = append(out, rel+"="+run)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " "), ir
}

func hashName(source string) string { return engine.VolumeArchiveCandidates("", source, 0)[0] }

// One damaged volume map of an older run costs only what cannot be placed
// without it (#1078).
func TestRecoverWithADamagedOlderVolumeMap(t *testing.T) {
	t.Parallel()
	const first, second = "2026-10-01", "2026-10-02"
	config, data := hashName("/src/config"), hashName("/src/data")
	for name, tt := range map[string]struct {
		full, last           []testVolume
		files, error, listed string
		complete             bool // the last run's listings answer without the full
	}{
		"archives named after their source": {
			full:  []testVolume{{source: "/src/config", dest: "/config", archive: config, files: "a gone"}, {source: "/src/data", dest: "/data", archive: data, files: "d"}},
			last:  []testVolume{{source: "/src/config", dest: "/config", archive: config, files: "b", listing: []string{"a", "b"}}, {source: "/src/data", dest: "/data", unchanged: true}},
			files: "config/a=" + first + " config/b=" + second + " data/d=" + first, listed: "config/a config/b data/d",
		},
		"archives named after their position": {
			full:  []testVolume{{source: "/src/config", dest: "/config", archive: "volume_0.tar", files: "a"}, {source: "/src/data", dest: "/data", archive: "volume_1.tar", files: "d"}},
			last:  []testVolume{{source: "/src/config", dest: "/config", archive: "volume_0.tar", files: "b", listing: []string{"a", "b"}}, {source: "/src/data", dest: "/data", unchanged: true}},
			files: "_vault-metadata/" + first + "/volume_0.tar=archive _vault-metadata/" + first + "/volume_1.tar=archive config/b=" + second,
			error: "nothing of /data was recovered|1 files of /config, such as config/a", listed: "config/a config/b",
		},
		"nothing in it is needed": {
			full:  []testVolume{{source: "/src/config", dest: "/config", archive: "volume_0.tar", files: "a"}},
			last:  []testVolume{{source: "/src/config", dest: "/config", archive: "volume_0.tar", files: "a b", listing: []string{"a", "b"}}},
			files: "_vault-metadata/" + first + "/volume_0.tar=archive config/a=" + second + " config/b=" + second, listed: "config/a config/b", complete: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeContainerRun(t, root, first, "full", tt.full...)
			writeContainerRun(t, root, second, "incremental", tt.last...)
			damage(t, root, first, "volumes.json", "{")
			s := openPlain(t, root, nil)
			p := latest(t, s)

			if got, missing := listed(t, s, p); got != tt.listed || strings.Contains(missing, first) == tt.complete {
				t.Errorf("contents = %s (missing %q), want %s, complete %v", got, missing, tt.listed, tt.complete)
			}
			got, ir := extracted(t, s, p, ExtractOptions{})
			if got != tt.files {
				t.Errorf("extracted\n%s\nwant\n%s", got, tt.files)
			}
			if tt.error == "" && ir.Error != "" {
				t.Errorf("error = %s, want none: nothing is lost", ir.Error)
			}
			for want := range strings.SplitSeq(tt.error, "|") {
				if !strings.Contains(ir.Error, want) {
					t.Errorf("error = %s, want %q", ir.Error, want)
				}
			}
			// --raw copies every archive, with no need for any list.
			if raw, ir := extracted(t, s, p, ExtractOptions{Raw: true}); ir.Error != "" || strings.Count(raw, "=archive") != len(tt.full)+1 {
				t.Errorf("--raw = %s, error %q", raw, ir.Error)
			}
		})
	}
}

// A damaged archive or a lost run does not keep back the other volumes.
func TestRecoverGoesOnPastDamage(t *testing.T) {
	t.Parallel()
	const first, second = "2026-10-01", "2026-10-02"
	config := testVolume{source: "/src/config", dest: "/config", archive: hashName("/src/config"), files: "a"}
	data := testVolume{source: "/src/data", dest: "/data", archive: hashName("/src/data"), files: "d"}

	t.Run("damaged archive", func(t *testing.T) {
		root := t.TempDir()
		writeContainerRun(t, root, first, "full", config, data)
		damage(t, root, first, config.archive, strings.Repeat("not a tar header ", 64))
		s := openPlain(t, root, nil)
		got, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if got != "data/d="+first || !strings.Contains(ir.Error, "read archive") || !strings.Contains(ir.Error, config.archive) {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
	})
	t.Run("lost older run", func(t *testing.T) {
		root := t.TempDir()
		writeContainerRun(t, root, first, "full", config, data)
		config2 := config
		config2.files, config2.listing = "b", []string{"a", "b"}
		data2 := data
		data2.unchanged = true
		writeContainerRun(t, root, second, "incremental", config2, data2)
		if err := os.RemoveAll(filepath.Join(root, "C", first, "app")); err != nil {
			t.Fatal(err)
		}
		s := openPlain(t, root, nil)
		got, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if got != "config/b="+second || !strings.Contains(ir.Error, "nothing of /data") || !strings.Contains(ir.Error, "such as config/a") {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
		// What is asked for is all there.
		if got, ir := extracted(t, s, latest(t, s), ExtractOptions{Include: []string{"config/b"}}); got != "config/b="+second || ir.Error != "" {
			t.Errorf("--include extracted %s, error %q", got, ir.Error)
		}
	})
	t.Run("damaged newest map", func(t *testing.T) {
		root := t.TempDir()
		writeContainerRun(t, root, first, "full", config, data)
		damage(t, root, first, "volumes.json", "{")
		s := openPlain(t, root, nil)
		got, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if strings.Count(got, "=archive") != 2 || !strings.Contains(ir.Error, "volume map") {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
	})
	t.Run("volume without an archive", func(t *testing.T) {
		root := t.TempDir()
		lost := data
		lost.noArchive = true
		writeContainerRun(t, root, first, "full", config, lost)
		s := openPlain(t, root, nil)
		got, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if got != "config/a="+first || !strings.Contains(ir.Error, "nothing of /data") {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
	})
}

// A path below a nested mount comes from that mount only, and a source that is
// mounted twice comes back at both places (#1078).
func TestRecoverMounts(t *testing.T) {
	t.Parallel()
	const run = "2026-10-01"
	for name, tt := range map[string]struct {
		volumes             []testVolume
		files, hiddenSkipOf string
	}{
		"nested": {
			volumes: []testVolume{
				{source: "/src/cache", dest: "/config/cache", archive: "volume_1.tar", files: "x.db"},
				{source: "/src/config", dest: "/config", archive: "volume_0.tar", files: "app.yml cache/x.db cache/only"},
			},
			files: "config/app.yml=" + run + " config/cache/x.db=" + run, hiddenSkipOf: "config",
		},
		"one source twice": {
			volumes: []testVolume{
				{source: "/src/media", dest: "/tv", archive: "volume_0.tar", files: "a sub/b"},
				{source: "/src/media", dest: "/films", archive: "volume_0.tar", files: "a sub/b"},
			},
			files: "films/a=" + run + " films/sub/b=" + run + " tv/a=" + run + " tv/sub/b=" + run,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeContainerRun(t, root, run, "full", tt.volumes...)
			s := openPlain(t, root, nil)
			p := latest(t, s)
			got, ir := extracted(t, s, p, ExtractOptions{})
			if got != tt.files || ir.Error != "" {
				t.Errorf("extracted\n%s (error %q)\nwant\n%s", got, ir.Error, tt.files)
			}
			want := strings.ReplaceAll(tt.files, "="+run, "")
			if got, missing := listed(t, s, p); got != want || missing != "" {
				t.Errorf("contents = %s (missing %q), want %s", got, missing, want)
			}
			if tt.hiddenSkipOf != "" && !strings.HasPrefix(skippedPaths(ir)[tt.hiddenSkipOf], "2 files below") {
				t.Errorf("skipped = %+v, want the 2 hidden files reported", ir.Skipped)
			}
		})
	}
}

// countingAdapter counts how often each path is read and listed.
type countingAdapter struct {
	storage.Adapter
	reads, lists map[string]int
	onRead       func(name string)
}

func (a *countingAdapter) Read(name string) (io.ReadCloser, error) {
	a.reads[name]++
	if a.onRead != nil {
		a.onRead(name)
	}
	return a.Adapter.Read(name)
}

func (a *countingAdapter) List(prefix string) ([]storage.FileInfo, error) {
	a.lists[path.Clean(prefix)]++
	return a.Adapter.List(prefix)
}

func countAdapter(s *Session) *countingAdapter {
	a := &countingAdapter{Adapter: s.adapter, reads: map[string]int{}, lists: map[string]int{}}
	s.adapter = a
	return a
}

// longChain writes a chain in which only the first of five volumes changes.
func longChain(t *testing.T, root string, steps int) {
	t.Helper()
	for i := range steps {
		volumes := make([]testVolume, 5)
		for v := range volumes {
			source := fmt.Sprintf("/src/v%d", v)
			volumes[v] = testVolume{source: source, dest: fmt.Sprintf("/v%d", v), archive: hashName(source), files: "a", unchanged: i > 0 && v > 0, listing: []string{"a"}}
		}
		kind := "incremental"
		if i == 0 {
			kind = "full"
		}
		writeContainerRun(t, root, fmt.Sprintf("2026-10-%02d", i+1), kind, volumes...)
	}
}

func TestRecoverReadsNothingTwice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const steps = 12
	longChain(t, root, steps)
	s := openPlain(t, root, nil)
	p := latest(t, s)
	for name, run := range map[string]func() error{
		"contents": func() error { _, err := s.Contents(t.Context(), p, "app"); return err },
		"extract": func() error {
			rep, err := s.Extract(t.Context(), p, ExtractOptions{Dest: t.TempDir()})
			if err == nil && rep.Failed() {
				err = errors.New(rep.Items[0].Error)
			}
			return err
		},
	} {
		a := countAdapter(s)
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.adapter = a.Adapter
		reads := 0
		for file, n := range a.reads {
			reads += n
			// A listing is read for what was deleted, and copied out with the rest.
			if n > 1 && !strings.HasSuffix(file, engine.ListingSuffix) {
				t.Errorf("%s reads %s %d times", name, file, n)
			}
		}
		for dir, n := range a.lists {
			if n > 1 {
				t.Errorf("%s lists %s %d times", name, dir, n)
			}
		}
		t.Logf("%s: %d reads, %d lists", name, reads, len(a.lists))
	}
}

func TestRecoverContentsStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	longChain(t, root, 8)
	s := openPlain(t, root, nil)
	p := latest(t, s)
	a := countAdapter(s)
	ctx, cancel := context.WithCancel(t.Context())
	a.onRead = func(string) { cancel() }
	if l, err := s.Contents(ctx, p, "app"); !errors.Is(err, context.Canceled) {
		t.Fatalf("contents = %+v, %v, want cancelled", l, err)
	}
	if len(a.reads) != 1 {
		t.Errorf("read %v after the cancellation", slices.Collect(maps.Keys(a.reads)))
	}
}

// Files that cannot be opened, and what a deduplicated run lost, do not keep
// back the rest either.
func TestRecoverGoesOnPastUnreadableParts(t *testing.T) {
	t.Parallel()
	t.Run("encrypted files", func(t *testing.T) {
		root := t.TempDir()
		folder := Item{Name: "app", Type: "folder"}
		good := buildTar(t, []tarEntry{{name: "a", body: "2026-10-02:a", typ: tar.TypeReg}})
		writeClassicRun(t, root, "C", "2026-10-01", "full", "2026-10-01T02:00:00Z", folder, map[string]string{
			"data.tar.age": "not encrypted", "one.xml.age": "x", "two.xml.age": "x", "three.xml.age": "x",
		})
		writeClassicRun(t, root, "C", "2026-10-02", "incremental", "2026-10-02T02:00:00Z", folder, map[string]string{"data.tar": good})
		s := openPlain(t, root, nil)
		s.passphrase = "fixture"
		got, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if got != "a=2026-10-02" || len(ir.Missing) != 4 || !strings.Contains(ir.Error, "may lack files") || !strings.HasSuffix(ir.Error, "and 1 more") {
			t.Errorf("extracted %s, error %q, missing %q", got, ir.Error, ir.Missing)
		}
	})
	t.Run("run of a VM", func(t *testing.T) {
		root := t.TempDir()
		vm := Item{Name: "app", Type: "vm"}
		writeClassicRun(t, root, "C", "2026-10-01", "full", "2026-10-01T02:00:00Z", vm, nil)
		writeClassicRun(t, root, "C", "2026-10-02", "incremental", "2026-10-02T02:00:00Z", vm, map[string]string{"vdisk1.img": "2026-10-02:"})
		s := openPlain(t, root, nil)
		got, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if got != "2026-10-02/vdisk1.img=2026-10-02" || !strings.Contains(ir.Error, "C/2026-10-01: no data stored") {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
	})
	t.Run("volume of a deduplicated run", func(t *testing.T) {
		d := newDedupPoint(t)
		files := map[string]dedup.ManifestEntry{
			"__vol__/config": {IsDir: true, Mode: 0o755, Chunks: []dedup.ID{d.put("config", d.files(map[string]string{"a": "run:a"}), nil)}},
			"__vol__/data":   {IsDir: true, Mode: 0o755, Chunks: []dedup.ID{{9}}},
		}
		d.addItem("app", "container", d.put("app", files, nil))
		got, ir := extracted(t, d.session, d.point, ExtractOptions{})
		if got != "config/a=run" || !strings.Contains(ir.Error, "/data") {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
	})
	t.Run("deduplicated run without a key", func(t *testing.T) {
		root := t.TempDir()
		writeContainerRun(t, root, "2026-10-01", "full")
		writeContainerRun(t, root, "2026-10-02", "incremental",
			testVolume{source: "/src/config", dest: "/config", archive: "volume_0.tar", files: "b", listing: []string{"a", "b"}},
			testVolume{source: "/src/data", dest: "/data", unchanged: true})
		s := openPlain(t, root, nil)
		p := latest(t, s)
		points, err := s.Points()
		if err != nil {
			t.Fatal(err)
		}
		for i := range points {
			if points[i].BackupType == "full" {
				points[i].manifestIDs = db.ManifestIDs{Items: map[string]db.ManifestID{"app": {1}}}
			}
		}
		got, ir := extracted(t, s, p, ExtractOptions{})
		if got != "config/b=2026-10-02" || !strings.Contains(ir.Error, "nothing of /data") || !strings.Contains(ir.Error, "--key") {
			t.Errorf("extracted %s, error %q", got, ir.Error)
		}
	})
}

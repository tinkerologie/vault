package recovery

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
)

// oneArchive is a chain of the item "app", which has one archive a run.
type oneArchive struct {
	t                 *testing.T
	root, kind        string // kind is the type of the item
	archive, volumeAt string
}

func newOneArchive(t *testing.T, kind string) oneArchive {
	c := oneArchive{t: t, root: t.TempDir(), kind: kind, archive: "data.tar"}
	if kind == "container" {
		c.archive, c.volumeAt = hashName("/src/config"), "config/"
	}
	return c
}

// run stores a run whose archive has files, which hold the run and their path,
// and whose listing says that the item had listing at modTime.
func (c oneArchive) run(run, backupType, files, listing, modTime string) {
	c.t.Helper()
	index := func(paths string) string {
		idx := engine.TarIndex{Version: 1, LinksMarked: true, Files: []engine.TarIndexEntry{}}
		for _, p := range strings.Fields(paths) {
			idx.Files = append(idx.Files, engine.TarIndexEntry{Path: p, Size: int64(len(run + ":" + p)), Mode: "0644", ModTime: modTime})
		}
		body, err := json.Marshal(idx)
		if err != nil {
			c.t.Fatal(err)
		}
		return string(body)
	}
	var entries []tarEntry
	for _, p := range strings.Fields(files) {
		entries = append(entries, tarEntry{name: p, body: run + ":" + p, typ: tar.TypeReg})
	}
	stored := map[string]string{c.archive: buildTar(c.t, entries), c.archive + engine.IndexSuffix: index(files), c.archive + engine.ListingSuffix: index(listing)}
	if c.kind == "container" {
		stored["volumes.json"] = `[{"source":"/src/config","destination":"/config","backed_up":true,"archive":"` + c.archive + `"}]`
	}
	writeClassicRun(c.t, c.root, "C", run, backupType, run+"T02:00:00Z", Item{Name: "app", Type: c.kind}, stored)
}

func (c oneArchive) file(run, suffix string) string {
	return filepath.Join(c.root, "C", run, "app", c.archive+suffix)
}

func (c oneArchive) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

// under puts the paths, and what follows them, where the item has them.
func (c oneArchive) under(paths string) string {
	fields := strings.Fields(paths)
	for i := range fields {
		fields[i] = c.volumeAt + fields[i]
	}
	return strings.Join(fields, " ")
}

const (
	runA, runB, runC = "2026-10-01", "2026-10-02", "2026-10-03"
	tarEpoch         = "1970-01-01T00:00:00Z" // what buildTar gives every file
)

// When the run with the newest copy of a file cannot be read, an older copy is
// recovered, but never passed off as the file of the chosen point (PR #1083).
func TestRecoverSaysWhichFilesMayBeOutdated(t *testing.T) {
	t.Parallel()
	remove := func(suffix string) func(oneArchive) {
		return func(c oneArchive) { c.must(os.Remove(c.file(runB, suffix))) }
	}
	truncate := func(size int64) func(oneArchive) {
		return func(c oneArchive) { c.must(os.Truncate(c.file(runB, ""), size)) }
	}
	both := func(fs ...func(oneArchive)) func(oneArchive) {
		return func(c oneArchive) {
			for _, f := range fs {
				f(c)
			}
		}
	}
	for name, tt := range map[string]struct {
		files   string // of the second run
		modTime string
		later   string // the files of a third run; none when empty
		damage  func(oneArchive)
		want    string
		old     string // the files that may be outdated
		also    string // what the error says besides
	}{
		"archive missing":                           {files: "a", damage: remove(""), want: "a=A b=A", old: "a"},
		"wrong passphrase":                          {files: "a", damage: both(remove(""), func(c oneArchive) { c.must(os.WriteFile(c.file(runB, ".age"), []byte("other key"), 0o600)) }), want: "a=A b=A", old: "a"},
		"truncated between files":                   {files: "b a", damage: truncate(1024 + 100), want: "a=A b=B", old: "a", also: "read archive"},
		"truncated after a file":                    {files: "b a", damage: truncate(1024), want: "a=A b=B", old: "a", also: "cut off"},
		"truncated inside a file":                   {files: "b a", damage: truncate(1024 + 512 + 5), want: "a=A b=B", old: "a", also: "only the first 5 bytes"},
		"a matching size and time is no proof":      {files: "a", modTime: tarEpoch, damage: remove(""), want: "a=A b=A", old: "a"},
		"index lost too":                            {files: "a", damage: both(remove(""), remove(engine.IndexSuffix)), want: "a=A b=A", old: "a b"},
		"index lost, listing settles it":            {files: "a", modTime: tarEpoch, damage: both(remove(""), remove(engine.IndexSuffix)), want: "a=A b=A"},
		"all lists lost":                            {files: "a", modTime: tarEpoch, damage: both(remove(""), remove(engine.IndexSuffix), remove(engine.ListingSuffix)), want: "a=A b=A", old: "a b", also: "may lack files"},
		"a later run has the file":                  {files: "a", later: "a", damage: remove(""), want: "a=C b=A"},
		"a later run has the file, index lost":      {files: "a", later: "a b", damage: both(remove(""), remove(engine.IndexSuffix)), want: "a=C b=C"},
		"a later run has the file of a broken tar":  {files: "b a", later: "a", damage: truncate(1024 + 512 + 5), want: "a=C b=B"},
		"a later run has another file":              {files: "a", later: "b", damage: remove(""), want: "a=A b=C", old: "a"},
		"a new file is lost and an old one updated": {files: "a c", damage: remove(""), want: "a=A b=A", old: "a", also: "such as"},
	} {
		for _, kind := range []string{"folder", "container"} {
			for _, backupType := range []string{"incremental", "differential"} {
				if tt.later != "" && backupType == "differential" {
					continue // it does not build on the lost run
				}
				t.Run(name+"/"+kind+"/"+backupType, func(t *testing.T) {
					c := newOneArchive(t, kind)
					listing := "a b"
					if strings.Contains(tt.files, "c") {
						listing = "a b c"
					}
					c.run(runA, "full", "a b", "a b", tarEpoch)
					c.run(runB, backupType, tt.files, listing, tt.modTime)
					if tt.later != "" {
						c.run(runC, backupType, tt.later, listing, tt.modTime)
					}
					tt.damage(c)
					s := openPlain(t, c.root, nil)
					s.passphrase = "fixture"
					got, ir := extracted(t, s, latest(t, s), ExtractOptions{})

					want := c.under(strings.NewReplacer("=A", "="+runA, "=B", "="+runB, "=C", "="+runC).Replace(tt.want))
					if got != want {
						t.Errorf("extracted %s, want %s", got, want)
					}
					if old := strings.Join(ir.Outdated, " "); old != c.under(tt.old) {
						t.Errorf("outdated = %q, want %q", old, c.under(tt.old))
					}
					if complete := tt.old == "" && tt.also == ""; complete != (ir.Error == "") {
						t.Errorf("error = %q, want complete %v", ir.Error, complete)
					}
					if tt.old != "" && !strings.Contains(ir.Error, "older version") {
						t.Errorf("error = %q, want it to speak of an older version", ir.Error)
					}
					if !strings.Contains(ir.Error, tt.also) {
						t.Errorf("error = %q, want %q", ir.Error, tt.also)
					}
				})
			}
		}
	}
}

// The same for a file whose chunks are gone from a deduplicated run in the chain.
func TestRecoverSaysWhichDeduplicatedFilesMayBeOutdated(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"folder", "container"} {
		for later, want := range map[string]string{"c": "a=" + runA + " b=" + runB + " c=" + runC, "a c": "a=" + runC + " b=" + runB + " c=" + runC} {
			t.Run(kind+"/"+later, func(t *testing.T) {
				c := newOneArchive(t, kind)
				c.run(runA, "full", "a b", "a b", "")
				writeClassicRun(t, c.root, "C", runB, "incremental", runB+"T02:00:00Z", Item{Name: "app", Type: kind}, nil)
				c.run(runC, "incremental", later, "a b c", "")

				d := newDedupPoint(t)
				files := d.files(map[string]string{"b": runB + ":b"})
				files["a"] = dedup.ManifestEntry{Size: 12, Mode: 0o644, Chunks: []dedup.ID{{7}}}
				id := d.put("app", files, nil)
				if kind == "container" {
					id = d.put("app", map[string]dedup.ManifestEntry{"__vol__/config": {IsDir: true, Mode: 0o755, Chunks: []dedup.ID{id}}}, nil)
				}
				s := openPlain(t, c.root, nil)
				s.repo = d.repo
				p := latest(t, s)
				points, err := s.Points()
				c.must(err)
				for i := range points {
					if strings.Contains(points[i].StoragePath, runB) {
						points[i].manifestIDs = db.ManifestIDs{Items: map[string]db.ManifestID{"app": id}}
					}
				}
				got, ir := extracted(t, s, p, ExtractOptions{})
				if got != c.under(want) {
					t.Errorf("extracted %s, want %s", got, c.under(want))
				}
				if lost := later == "c"; lost != slices.Equal(ir.Outdated, []string{c.volumeAt + "a"}) || lost != strings.Contains(ir.Error, "read chunk") {
					t.Errorf("outdated = %v, error = %q, want lost %v", ir.Outdated, ir.Error, lost)
				}
			})
		}
	}
}

// A deduplicated run that cannot be read may have held a newer copy of any file.
func TestRecoverWithALostDeduplicatedRun(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]Point{
		"no manifest": {manifestIDs: db.ManifestIDs{Items: map[string]db.ManifestID{"app": {9}}}},
		"invalid ID":  {manifestFault: &db.ManifestIDsError{Items: []string{"app"}}},
	} {
		for _, kind := range []string{"folder", "container"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				c := newOneArchive(t, kind)
				c.run(runA, "full", "a b", "a b", "")
				writeClassicRun(t, c.root, "C", runB, "incremental", runB+"T02:00:00Z", Item{Name: "app", Type: kind}, nil)
				c.run(runC, "incremental", "b", "a b", "")
				s := openPlain(t, c.root, nil)
				s.repo = newDedupPoint(t).repo
				p := latest(t, s)
				points, err := s.Points()
				c.must(err)
				for i := range points {
					if strings.Contains(points[i].StoragePath, runB) {
						points[i].manifestIDs, points[i].manifestFault = lost.manifestIDs, lost.manifestFault
					}
				}
				if got, missing := listed(t, s, p); got != c.under("a b") || !strings.Contains(missing, runB) {
					t.Errorf("listed %s, missing %q", got, missing)
				}
				_, ir := extracted(t, s, p, ExtractOptions{})
				if !slices.Equal(ir.Outdated, []string{c.volumeAt + "a"}) || !strings.Contains(ir.Error, runB) {
					t.Errorf("outdated = %v, error = %q", ir.Outdated, ir.Error)
				}
			})
		}
	}
}

// A file that a later run no longer has is not missed, and only a few of many
// reasons are printed.
func TestRecoverIgnoresALostFileThatWasDeleted(t *testing.T) {
	t.Parallel()
	c := newOneArchive(t, "folder")
	c.run(runA, "full", "a b", "a b", "")
	c.run(runB, "incremental", "a", "a b", "")
	c.run(runC, "incremental", "", "b", "")
	c.must(os.Remove(c.file(runB, "")))
	s := openPlain(t, c.root, nil)
	if got, ir := extracted(t, s, latest(t, s), ExtractOptions{}); got != "b="+runA || ir.Error != "" || ir.Outdated != nil {
		t.Errorf("extracted %s, outdated %v, error %q", got, ir.Outdated, ir.Error)
	}
	var faults []fault
	for _, reason := range strings.Fields("a a b c d e") {
		faults = append(faults, fault{err: errors.New(reason)})
	}
	if got := strings.Join(reasonsOf(faults), "; "); got != "a; b; c; and 2 more" {
		t.Errorf("reasons = %s", got)
	}
}

// A run whose volume map and archive are both gone may have held a newer copy.
func TestRecoverWithNeitherVolumeMapNorArchive(t *testing.T) {
	t.Parallel()
	for modTime, old := range map[string]string{"": "config/a config/b", tarEpoch: ""} { // a time in the listing settles it
		c := newOneArchive(t, "container")
		c.run(runA, "full", "a b", "a b", tarEpoch)
		c.run(runB, "incremental", "a", "a b", modTime)
		c.run(runC, "incremental", "", "a b", modTime)
		c.must(os.WriteFile(filepath.Join(c.root, "C", runB, "app", "volumes.json"), []byte("{"), 0o600))
		c.must(os.Remove(c.file(runB, "")))
		s := openPlain(t, c.root, nil)
		if _, missing := listed(t, s, latest(t, s)); !strings.Contains(missing, runB) {
			t.Errorf("contents misses %q, want %s", missing, runB)
		}
		_, ir := extracted(t, s, latest(t, s), ExtractOptions{})
		if got := strings.Join(ir.Outdated, " "); got != old || (old == "") != (ir.Error == "") {
			t.Errorf("time %q: outdated = %q, error %q; want %q", modTime, got, ir.Error, old)
		}
	}
}

// The list is right when an archive is gone, but the files are not all there.
func TestRecoverContentsNamesAMissingArchive(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"folder", "container"} {
		t.Run(kind, func(t *testing.T) {
			c := newOneArchive(t, kind)
			c.run(runA, "full", "a b", "a b", "")
			c.run(runB, "incremental", "a", "a b", "")
			s := openPlain(t, c.root, nil)
			if got, missing := listed(t, s, latest(t, s)); got != c.under("a b") || missing != "" {
				t.Errorf("whole: listed %s, missing %q", got, missing)
			}
			c.must(os.Remove(c.file(runB, "")))
			if got, missing := listed(t, s, latest(t, s)); got != c.under("a b") || !strings.Contains(missing, "C/"+runB) || strings.Contains(missing, "\n") {
				t.Errorf("listed %s, missing %q; want one mention of %s", got, missing, runB)
			}
			c.run(runC, "incremental", "a", "a b", "") // has a newer copy of all that was lost
			s = openPlain(t, c.root, nil)
			if got, missing := listed(t, s, latest(t, s)); got != c.under("a b") || missing != "" {
				t.Errorf("a later run has it: listed %s, missing %q", got, missing)
			}
		})
	}
}

// The zeros at the end of a file, as in a database or a disk image, are not
// those that end an archive: "b" was cut off.
func TestUntarFindsACutAfterAFileOfZeros(t *testing.T) {
	t.Parallel()
	whole := buildTar(t, []tarEntry{{name: "a", body: strings.Repeat("\x00", 2048), typ: tar.TypeReg}, {name: "b", body: "b", typ: tar.TypeReg}})
	const cut = 512 + 2048
	for name, tt := range map[string]struct {
		size    int
		include []string
		lost    bool
	}{
		"whole":               {size: len(whole)},
		"cut":                 {size: cut, lost: true},
		"cut, a is not taken": {size: cut, include: []string{"b"}, lost: true},
		"cut, b is not taken": {size: cut, include: []string{"a"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newOneArchive(t, "folder")
			c.run(runA, "full", "a b", "a b", "")
			c.must(os.WriteFile(c.file(runA, ""), []byte(whole[:tt.size]), 0o600))
			s := openPlain(t, c.root, nil)
			_, ir := extracted(t, s, latest(t, s), ExtractOptions{Include: tt.include})
			if lost := strings.Contains(ir.Error, "cut off"); lost != tt.lost || !lost && ir.Error != "" {
				t.Errorf("error = %q, want lost %v", ir.Error, tt.lost)
			}
		})
	}
}

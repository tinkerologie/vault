package handlers

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/recovery"
	"github.com/tinkerologie/vault/internal/storage"
)

// agreementPassphrase encrypts the classic backups of the fixtures.
const agreementPassphrase = "correct horse battery"

// contentsWorld is one Destination with one Job, written the way Vault writes
// it: Restore Points in the database, and a manifest.json with each run for
// `vault recover`, which has no database.
type contentsWorld struct {
	t        *testing.T
	h        *JobHandler
	d        *db.DB
	dest     db.StorageDestination
	root     string
	jobID    int64
	repo     *dedup.Repo
	itemType string // of the item "app"
	points   []db.RestorePoint
}

func newContentsWorld(t *testing.T, itemType string) *contentsWorld {
	t.Helper()
	h, d := newJobHandlerDB(t)
	w := &contentsWorld{t: t, h: h, d: d, dest: seedDedupDest(t, d), itemType: itemType}
	var cfg struct{ Path string }
	w.must(json.Unmarshal([]byte(w.dest.Config), &cfg))
	w.root = cfg.Path
	w.must(d.SetSetting("encryption_passphrase", agreementPassphrase))
	adapter, err := storage.NewAdapter(w.dest.Type, w.dest.Config)
	w.must(err)
	t.Cleanup(func() { storage.CloseAdapter(adapter) })
	w.repo, err = dedup.InitRepo(d, adapter, w.dest.ID, bytes.Repeat([]byte{0xab}, 32))
	w.must(err)
	w.jobID, err = d.CreateJob(db.Job{Name: "Job", StorageDestID: w.dest.ID})
	w.must(err)
	_, err = d.AddJobItem(db.JobItem{JobID: w.jobID, ItemType: itemType, ItemName: "app", ItemID: "app"})
	w.must(err)
	return w
}

func (w *contentsWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// tree is what one folder or volume holds, one entry a line: "path size", with
// "path/" for a directory and "path@ size" for a link, whose target has that
// many bytes.
type tree string

func (tr tree) entries(listing bool) []engine.TarIndexEntry {
	var out []engine.TarIndexEntry
	for line := range strings.Lines(string(tr)) {
		var e engine.TarIndexEntry
		if _, err := fmt.Sscan(line, &e.Path, &e.Size); err != nil {
			continue
		}
		e.Mode, e.ModTime = "0644", "2026-01-01T00:00:00Z"
		if p, ok := strings.CutSuffix(e.Path, "/"); ok {
			e.Path, e.IsDir, e.Mode = p, true, "0755"
		}
		if p, ok := strings.CutSuffix(e.Path, "@"); ok {
			e.Path, e.IsSymlink, e.Mode = p, true, "0777"
		}
		if !listing && (e.IsDir || e.IsSymlink) {
			e.Size = 0 // a tar header has no size for these; Lstat does
		}
		out = append(out, e)
	}
	return out
}

func (tr tree) manifest() dedup.Manifest {
	m := dedup.Manifest{Version: 1, Files: map[string]dedup.ManifestEntry{}, Links: map[string]dedup.ManifestLink{}}
	for _, e := range tr.entries(false) {
		switch {
		case e.IsSymlink:
			m.Links[e.Path] = dedup.ManifestLink{Target: "x", ModTime: e.ModTime}
		case e.IsDir:
			m.Files[e.Path] = dedup.ManifestEntry{IsDir: true, Mode: 0o755, ModTime: e.ModTime}
		default:
			m.Files[e.Path] = dedup.ManifestEntry{Size: e.Size, Mode: 0o644, ModTime: e.ModTime}
		}
	}
	return m
}

// volumeRun is one volume of a container in one run. The folder item is a single
// mount without a destination.
type volumeRun struct {
	dest string
	// archived is what the run's archive holds, and all what the volume held
	// when the run was made. A run that found no change has archived "-".
	archived, all tree
	isFile        bool
	skip          string
}

// run stores one backup of the item and records its Restore Point.
func (w *contentsWorld) run(kind, backupType string, mounts ...volumeRun) db.RestorePoint {
	w.t.Helper()
	stored := path.Join("Job", fmt.Sprintf("2026-10-%02d_020000", len(w.points)+1))
	meta := map[string]any{"item_sizes": map[string]int64{"app": 1}}
	manifest := map[string]any{
		"version": 1, "job_name": "Job", "backup_type": backupType, "storage_path": stored,
		"created_at": fmt.Sprintf("2026-10-%02dT02:00:00Z", len(w.points)+1),
		"items":      []map[string]string{{"name": "app", "type": w.itemType}},
	}
	if kind == "dedup" {
		ids := map[string]string{"app": w.putManifest(mounts)}
		meta["item_manifests"], manifest["item_manifests"] = ids, ids
	} else {
		w.putClassic(path.Join(stored, "app"), kind == "encrypted", mounts)
	}
	body, _ := json.Marshal(manifest)
	w.write(path.Join(stored, "manifest.json"), body, false)

	runID, err := w.d.CreateJobRun(db.JobRun{JobID: w.jobID, Status: "completed"})
	w.must(err)
	rp := db.RestorePoint{JobRunID: runID, JobID: w.jobID, BackupType: backupType, StoragePath: stored}
	rawMeta, _ := json.Marshal(meta)
	rp.Metadata = string(rawMeta)
	switch backupType {
	case "incremental":
		rp.ParentRestorePointID = w.points[len(w.points)-1].ID
	case "differential":
		rp.ParentRestorePointID = w.points[0].ID
	}
	id, err := w.d.CreateRestorePoint(rp)
	w.must(err)
	rp, err = w.d.GetRestorePoint(id)
	w.must(err)
	w.points = append(w.points, rp)
	return rp
}

func (w *contentsWorld) write(name string, body []byte, encrypt bool) {
	w.t.Helper()
	if encrypt {
		enc, err := crypto.EncryptReader(agreementPassphrase, bytes.NewReader(body))
		w.must(err)
		body, err = io.ReadAll(enc)
		w.must(err)
		w.must(enc.Close())
		name += ".age"
	}
	full := filepath.Join(w.root, filepath.FromSlash(name))
	w.must(os.MkdirAll(filepath.Dir(full), 0o750))
	w.must(os.WriteFile(full, body, 0o600))
}

func (w *contentsWorld) putClassic(dir string, encrypt bool, mounts []volumeRun) {
	w.t.Helper()
	index := func(name string, tr tree, listing bool) {
		body, _ := json.Marshal(engine.TarIndex{Version: 1, Archive: "x.tar", Files: tr.entries(listing), LinksMarked: listing})
		w.write(path.Join(dir, name), body, encrypt)
	}
	var volumes []map[string]any
	for _, m := range mounts {
		archive := "data.tar"
		if w.itemType == "container" {
			archive = "volume_" + strings.ReplaceAll(strings.Trim(m.dest, "/"), "/", "-") + ".tar"
			v := map[string]any{"source": "/mnt/user/appdata" + m.dest, "destination": m.dest, "backed_up": true, "archive": archive, "is_file": m.isFile}
			if m.skip != "" || m.archived == "-" {
				v = map[string]any{"source": "/mnt/user/appdata" + m.dest, "destination": m.dest, "backed_up": false, "skip_reason": m.skip}
				if m.archived == "-" {
					v["skip_reason"] = engine.SkipReasonUnchanged
				}
			}
			volumes = append(volumes, v)
			if v["backed_up"] == false {
				continue
			}
		}
		w.write(path.Join(dir, archive), []byte("archive"), encrypt)
		index(archive+engine.IndexSuffix, m.archived, false)
		if !m.isFile { // Vault writes no listing for a single file
			index(archive+engine.ListingSuffix, m.all, true)
		}
	}
	if w.itemType == "container" {
		body, _ := json.Marshal(volumes)
		w.write(path.Join(dir, "volumes.json"), body, encrypt)
	}
}

func (w *contentsWorld) putManifest(mounts []volumeRun) string {
	w.t.Helper()
	put := func(m dedup.Manifest) dedup.ID {
		id, err := w.repo.PutManifest("app", m)
		w.must(err)
		return id
	}
	m := mounts[0].all.manifest()
	if w.itemType == "container" {
		m = dedup.Manifest{Version: 1, Files: map[string]dedup.ManifestEntry{"__inspect": {Size: 2, Chunks: []dedup.ID{{1}}}}}
		for _, v := range mounts {
			switch {
			case v.skip != "":
				m.Files["__vol__"+v.dest] = dedup.ManifestEntry{Size: -1}
			case v.isFile:
				m.Files["__volfile__"+v.dest] = v.all.manifest().Files[path.Base(v.dest)]
			default:
				m.Files["__vol__"+v.dest] = dedup.ManifestEntry{IsDir: true, Mode: 0o755, Chunks: []dedup.ID{put(v.all.manifest())}}
			}
		}
	}
	id := put(m)
	w.must(w.repo.Flush())
	return hex.EncodeToString(id[:])
}

// lines renders a listing so that the three callers can be compared: one
// sorted line for each entry, with its kind and, for a file, its size.
func lines(files []engine.TarIndexEntry) string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		line := strings.Trim(f.Path, "/")
		switch {
		case f.IsDir:
			line += "/"
		case f.IsSymlink:
			line += "@"
		}
		out = append(out, fmt.Sprintf("%s %d", line, f.Size))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func (w *contentsWorld) picker(rp db.RestorePoint) string {
	w.t.Helper()
	rec := browseContents(w.t, w.h, w.jobID, rp.ID, "app")
	if rec.Code != http.StatusOK {
		return fmt.Sprintf("status %d: %s", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var idx engine.TarIndex
	w.must(json.Unmarshal(rec.Body.Bytes(), &idx))
	return lines(idx.Files)
}

func (w *contentsWorld) drill(rp db.RestorePoint) string {
	w.t.Helper()
	l, err := w.h.runner.ListForDrill(context.Background(), rp, "app", w.itemType)
	if err != nil {
		return "error: " + err.Error()
	}
	return lines(l.Files)
}

func (w *contentsWorld) recover(rp db.RestorePoint) string {
	w.t.Helper()
	s, err := recovery.Open(recovery.Options{
		StorageType: w.dest.Type, StorageConfig: w.dest.Config,
		ServerKey: bytes.Repeat([]byte{0xab}, 32), Passphrase: agreementPassphrase,
	})
	w.must(err)
	defer s.Close()
	p, err := s.FindPoint(rp.StoragePath)
	w.must(err)
	entries, err := s.Contents(w.t.Context(), p, "app")
	if err != nil {
		return "error: " + err.Error()
	}
	var files []engine.TarIndexEntry
	for _, e := range entries.Entries {
		if strings.HasPrefix(e.Path, "_vault-metadata/") {
			continue // what recover adds: files that are not in a volume
		}
		files = append(files, engine.TarIndexEntry{Path: e.Path, Size: e.Size, IsDir: e.IsDir, IsSymlink: e.IsSymlink})
	}
	return lines(files)
}

func (w *contentsWorld) check(rp db.RestorePoint, want string) {
	w.t.Helper()
	want = strings.TrimSpace(want)
	for _, c := range []struct{ name, got string }{{"picker", w.picker(rp)}, {"drill", w.drill(rp)}, {"recover", w.recover(rp)}} {
		if c.got != want {
			w.t.Errorf("%s lists\n%s\nwant\n%s", c.name, c.got, want)
		}
	}
}

// When a classic container step leans on a deduplicated one, a restore lacks what
// only the latter holds. The picker does not offer it, a drill fails, and
// `vault recover`, which reads both, has it.
func TestContentsOfAContainerChainOnADeduplicatedStep(t *testing.T) {
	w := newContentsWorld(t, "container")
	w.run("dedup", "full", volumeRun{dest: "/config", all: "a.txt 1\nb.txt 2"}, volumeRun{dest: "/data", all: "d.db 6"})
	rp := w.run("classic", "incremental", volumeRun{dest: "/config", archived: "b.txt 3", all: "a.txt 1\nb.txt 3"}, volumeRun{dest: "/data", archived: "-"})
	if got, want := w.picker(rp), "config/b.txt 3"; got != want {
		t.Errorf("picker lists\n%s\nwant\n%s", got, want)
	}
	if got := w.drill(rp); !strings.Contains(got, "volume /config") || !strings.Contains(got, "volume /data") {
		t.Errorf("drill = %s, want an error for both volumes", got)
	}
	if got, want := w.recover(rp), "config/a.txt 1\nconfig/b.txt 3\ndata/d.db 6"; got != want {
		t.Errorf("recover lists\n%s\nwant\n%s", got, want)
	}
}

// Files below the mount point of another volume are listed from that volume
// only, by all three.
func TestContentsAgreeOnNestedMounts(t *testing.T) {
	nested := []volumeRun{
		{dest: "/config", archived: "app.yml 1\ncache/ 0\ncache/x.db 2\ncache/only 3", all: "app.yml 1\ncache/ 0\ncache/x.db 2\ncache/only 3"},
		{dest: "/config/cache", archived: "x.db 7", all: "x.db 7"},
	}
	for _, kind := range []string{"classic", "encrypted", "dedup"} {
		t.Run(kind, func(t *testing.T) {
			w := newContentsWorld(t, "container")
			const want = "config/app.yml 1\nconfig/cache/ 0\nconfig/cache/x.db 7"
			w.check(w.run(kind, "full", nested...), want)
			w.check(w.run(kind, "incremental", nested...), want)
		})
	}
}

// The restore file picker, Restore Drills and `vault recover` list the same
// files, folders and links, with the same sizes, for every kind of backup.
func TestContentsAgree(t *testing.T) {
	const (
		tree1 tree = "a.txt 1\ngone.txt 2\nsub/ 4096\nsub/b.txt 3\nlatest@ 5"
		tree2 tree = "a.txt 10\nnew.txt 4\nsub/ 4096\nsub/b.txt 3\nlatest@ 5"
		diff2 tree = "a.txt 10\nnew.txt 4\nsub/ 4096\nlatest@ 5"
		tree3 tree = "a.txt 10\nnew.txt 5\nsub/ 4096\nsub/b.txt 3\nlatest@ 5"
	)
	folder := map[string]string{
		"full":         "a.txt 1\ngone.txt 2\nlatest@ 0\nsub/ 0\nsub/b.txt 3",
		"differential": "a.txt 10\nlatest@ 0\nnew.txt 4\nsub/ 0\nsub/b.txt 3",
		"incremental":  "a.txt 10\nlatest@ 0\nnew.txt 5\nsub/ 0\nsub/b.txt 3",
	}
	container := map[string]string{}
	for backupType, files := range folder {
		container[backupType] = "config/" + strings.ReplaceAll(files, "\n", "\nconfig/") +
			"\nconfig/cache/c.db 7\ndata/d.db 6\netc/app.conf 8"
	}
	// The volumes beside /config: one that a run left out because nothing in
	// it had changed, a single file, one inside /config, one never backed up.
	others := func(changed bool) []volumeRun {
		m := []volumeRun{
			{dest: "/data", archived: "d.db 6", all: "d.db 6"},
			{dest: "/etc/app.conf", archived: "app.conf 8", all: "app.conf 8", isFile: true},
			{dest: "/config/cache", archived: "c.db 7", all: "c.db 7"},
			{dest: "/media", skip: "excluded"},
		}
		if !changed {
			m[0].archived, m[1].archived, m[2].archived = "-", "-", "-"
		}
		return m
	}

	for _, kinds := range []struct{ name, full, later string }{
		{"classic", "classic", "classic"},
		{"encrypted", "encrypted", "encrypted"},
		{"deduplicated", "dedup", "dedup"},
		{"encryption turned on", "classic", "encrypted"},
		{"deduplicated full, classic later", "dedup", "classic"},
		{"classic full, deduplicated later", "classic", "dedup"},
	} {
		for _, itemType := range []string{"folder", "container"} {
			for _, backupType := range []string{"full", "differential", "incremental"} {
				t.Run(kinds.name+"/"+itemType+"/"+backupType, func(t *testing.T) {
					t.Parallel()
					w := newContentsWorld(t, itemType)
					mounts := func(archived, all tree, full bool) []volumeRun {
						if itemType == "folder" {
							return []volumeRun{{archived: archived, all: all}}
						}
						// A link where another volume is mounted cannot be
						// restored: that path belongs to the other volume.
						if archived != "-" {
							archived += "\ncache@ 9"
						}
						return append([]volumeRun{{dest: "/config", archived: archived, all: all + "\ncache@ 9"}}, others(full)...)
					}
					// A restore of a container's classic chain takes nothing
					// from a deduplicated step, so the classic run after one
					// stores everything.
					alone := itemType == "container" && kinds.full == "dedup" && kinds.later == "classic"
					next := diff2
					if alone {
						next = tree2
					}
					rp := w.run(kinds.full, "full", mounts(tree1, tree1, true)...)
					switch backupType {
					case "differential":
						rp = w.run(kinds.later, "differential", mounts(next, tree2, alone)...)
					case "incremental":
						w.run(kinds.later, "incremental", mounts(next, tree2, alone)...)
						rp = w.run(kinds.later, "incremental", mounts("new.txt 5", tree3, false)...)
					}
					want := folder[backupType]
					if itemType == "container" {
						want = container[backupType]
					}
					sorted := strings.Split(want, "\n")
					slices.Sort(sorted)
					w.check(rp, strings.Join(sorted, "\n"))
				})
			}
		}
	}
}

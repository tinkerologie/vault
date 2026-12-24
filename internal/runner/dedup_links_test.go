package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
)

// treeOf describes every path below root: its type, owner, and its content or
// link target, so two trees compare equal only when a restore gave back what
// was backed up.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		owner := linkTestOwner(info)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link " + target + " " + owner
		case info.IsDir():
			out[rel] = fmt.Sprintf("dir %04o %s", info.Mode().Perm(), owner)
		default:
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("file %04o %s %q", info.Mode().Perm(), owner, body)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reading tree %s: %v", root, err)
	}
	return out
}

func requireSameTree(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if maps.Equal(got, want) {
		return
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: %s = %q, want %q", label, p, got[p], w)
		}
	}
	for p, g := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("%s: unexpected %s = %q", label, p, g)
		}
	}
	t.FailNow()
}

func mustSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// linkJob is a folder Job on a Deduplicated Destination.
type linkJob struct {
	r     *Runner
	d     *db.DB
	dest  db.StorageDestination
	jobID int64
	src   string
}

func newLinkJob(t *testing.T, chain string, exclude ...string) *linkJob {
	t.Helper()
	r, d, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	dest := makeDedupDest(t, d, storageDir)
	src := t.TempDir()
	jobID, err := d.CreateJob(db.Job{Name: "links", StorageDestID: dest.ID, BackupTypeChain: chain, RetentionCount: 20, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]any{"path": src, "exclude_paths": exclude})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	return &linkJob{r: r, d: d, dest: dest, jobID: jobID, src: src}
}

// backup runs the Job and returns its new Restore Point and whether the item
// was reported as unchanged.
func (j *linkJob) backup(t *testing.T) (db.RestorePoint, bool) {
	t.Helper()
	j.r.RunJobManual(j.jobID)
	runs, err := j.d.GetJobRuns(j.jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("backup did not complete: %+v, %v", runs, err)
	}
	points, err := j.d.ListRestorePoints(j.jobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range points {
		if p.JobRunID == runs[0].ID {
			unchanged, _ := runItemResultByName(t, runs[0], "src")["unchanged"].(bool)
			return p, unchanged
		}
	}
	t.Fatalf("run %d has no Restore Point", runs[0].ID)
	return db.RestorePoint{}, false
}

func (j *linkJob) restore(t *testing.T, rp db.RestorePoint, dest string, files ...string) error {
	t.Helper()
	return j.r.restoreItemWithReporter(t.Context(), rp, "src", "folder", dest, "", files, false, restoreProgressReporter{})
}

// age sets old modification times on everything below the source, so an
// incremental run carries files forward from the parent.
func (j *linkJob) age(t *testing.T) {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	err := filepath.WalkDir(j.src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		return os.Chtimes(p, old, old)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDedupFolderRestoreKeepsLinks(t *testing.T) {
	j := newLinkJob(t, "full", "cache")
	mustWrite(t, filepath.Join(j.src, "data", "real.txt"), "real")
	mustWrite(t, filepath.Join(j.src, "cache", "tmp"), "x")
	mustSymlink(t, "data/real.txt", filepath.Join(j.src, "file-link"))
	mustSymlink(t, "data", filepath.Join(j.src, "dir-link"))
	mustSymlink(t, "../file-link", filepath.Join(j.src, "data", "up-link"))
	mustSymlink(t, "/etc/hostname", filepath.Join(j.src, "abs-link"))
	mustSymlink(t, "not/there", filepath.Join(j.src, "dangling"))
	mustSymlink(t, "tmp", filepath.Join(j.src, "cache", "excluded-link"))
	// Give one link an owner that differs from what a restore creates.
	setLinkTestGroup(t, filepath.Join(j.src, "file-link"))

	rp, _ := j.backup(t)
	want := treeOf(t, j.src)
	for p := range want {
		if p == "cache" || filepath.Dir(p) == "cache" {
			delete(want, p)
		}
	}

	out := t.TempDir()
	if err := j.restore(t, rp, out); err != nil {
		t.Fatalf("restore: %v", err)
	}
	requireSameTree(t, "restore", treeOf(t, out), want)
	// A second restore over the first gives the same tree.
	if err := j.restore(t, rp, out); err != nil {
		t.Fatalf("second restore: %v", err)
	}
	requireSameTree(t, "second restore", treeOf(t, out), want)
}

func TestDedupChainKeepsLinksOfEachRestorePoint(t *testing.T) {
	for _, chain := range []string{"full", "incremental", "differential"} {
		t.Run(chain, func(t *testing.T) {
			j := newLinkJob(t, chain)
			at := func(name string) string { return filepath.Join(j.src, name) }
			mustWrite(t, at("a.txt"), "a")
			mustWrite(t, at("b.txt"), "b")
			mustWrite(t, at("file-to-link"), "was a file")
			mustSymlink(t, "a.txt", at("deleted"))
			mustSymlink(t, "a.txt", at("retargeted"))
			mustSymlink(t, "a.txt", at("link-to-file"))
			j.age(t)

			type captured struct {
				rp   db.RestorePoint
				tree map[string]string
			}
			var points []captured
			capture := func() {
				t.Helper()
				rp, unchanged := j.backup(t)
				if unchanged {
					t.Fatalf("run %d with link changes was reported as unchanged", len(points)+1)
				}
				points = append(points, captured{rp, treeOf(t, j.src)})
			}
			capture()

			mustSymlink(t, "b.txt", at("added"))
			mustRemove(t, at("deleted"))
			mustRemove(t, at("retargeted"))
			mustSymlink(t, "b.txt", at("retargeted"))
			j.age(t)
			capture()

			mustRemove(t, at("link-to-file"))
			mustWrite(t, at("link-to-file"), "now a file")
			mustRemove(t, at("file-to-link"))
			mustSymlink(t, "a.txt", at("file-to-link"))
			j.age(t)
			capture()

			inPlace := t.TempDir()
			for i, p := range points {
				out := t.TempDir()
				if err := j.restore(t, p.rp, out); err != nil {
					t.Fatalf("restore point %d: %v", i+1, err)
				}
				requireSameTree(t, fmt.Sprintf("restore point %d", i+1), treeOf(t, out), p.tree)
				// Over the previous Restore Point, whose links and files are
				// in the way. A merge keeps what this one does not have.
				if err := j.restore(t, p.rp, inPlace); err != nil {
					t.Fatalf("restore point %d over the previous one: %v", i+1, err)
				}
				got := treeOf(t, inPlace)
				maps.DeleteFunc(got, func(name, _ string) bool { _, ok := p.tree[name]; return !ok })
				requireSameTree(t, fmt.Sprintf("restore point %d in place", i+1), got, p.tree)
			}
		})
	}
}

func TestDedupRunWithNoLinkChangeIsUnchanged(t *testing.T) {
	j := newLinkJob(t, "incremental")
	mustWrite(t, filepath.Join(j.src, "a.txt"), "a")
	mustSymlink(t, "a.txt", filepath.Join(j.src, "link"))
	j.age(t)
	j.backup(t)
	if _, unchanged := j.backup(t); !unchanged {
		t.Fatal("a run with the same links was reported as changed")
	}
}

// A parent made before links were recorded must not hide them: the next
// incremental run gives a complete Restore Point.
func TestDedupIncrementalOnParentWithoutLinkRecord(t *testing.T) {
	j := newLinkJob(t, "incremental")
	mustWrite(t, filepath.Join(j.src, "a.txt"), "a")
	link := filepath.Join(j.src, "link")
	mustSymlink(t, "a.txt", link)
	j.age(t)
	parent, _ := j.backup(t)
	j.dropLinkRecord(t, &parent)

	// The old Restore Point restores as before, without links.
	out := t.TempDir()
	if err := j.restore(t, parent, out); err != nil {
		t.Fatalf("restore old point: %v", err)
	}
	if got := treeOf(t, out); len(got) != 1 {
		t.Fatalf("old Restore Point gave %v, want a.txt only", got)
	}

	rp, unchanged := j.backup(t)
	if rp.BackupType != "incremental" {
		t.Fatalf("backup type = %q, want incremental", rp.BackupType)
	}
	if unchanged {
		t.Fatal("the first run that records links was reported as unchanged")
	}
	out = t.TempDir()
	if err := j.restore(t, rp, out); err != nil {
		t.Fatalf("restore: %v", err)
	}
	requireSameTree(t, "restore", treeOf(t, out), treeOf(t, j.src))
}

// dropLinkRecord points rp at a copy of its manifest as an earlier release
// would have written it.
func (j *linkJob) dropLinkRecord(t *testing.T, rp *db.RestorePoint) {
	t.Helper()
	repo, err := j.r.openDedupRepoContext(context.Background(), adapterFor(t, j.dest), j.dest)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := resolveManifestID(*rp, "src")
	if !ok {
		t.Fatal("Restore Point has no manifest")
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	old, err := repo.PutManifest("src", dedup.Manifest{Version: m.Version, Item: m.Item, Files: m.Files})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	rp.Metadata = replaceManifestID(t, rp.Metadata, id, old)
	rp.ManifestID = old[:]
	if _, err := j.d.Exec("UPDATE restore_points SET metadata = ?, manifest_id = ? WHERE id = ?", rp.Metadata, old[:], rp.ID); err != nil {
		t.Fatal(err)
	}
}

func replaceManifestID(t *testing.T, metadata string, from, to dedup.ID) string {
	t.Helper()
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		t.Fatal(err)
	}
	items, _ := meta["item_manifests"].(map[string]any)
	if items["src"] != fmt.Sprintf("%x", from[:]) {
		t.Fatalf("metadata %s does not name manifest %x", metadata, from[:])
	}
	items["src"] = fmt.Sprintf("%x", to[:])
	out, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestDedupPartialRestoreBringsBackSelectedLinks(t *testing.T) {
	j := newLinkJob(t, "full")
	mustWrite(t, filepath.Join(j.src, "dir", "sub", "f.txt"), "f")
	mustWrite(t, filepath.Join(j.src, "top.txt"), "top")
	mustSymlink(t, "f.txt", filepath.Join(j.src, "dir", "sub", "in-folder"))
	mustSymlink(t, "sub", filepath.Join(j.src, "dir", "other"))
	mustSymlink(t, "top.txt", filepath.Join(j.src, "picked"))
	mustSymlink(t, "top.txt", filepath.Join(j.src, "picked-not"))
	rp, _ := j.backup(t)
	all := treeOf(t, j.src)

	for name, tc := range map[string]struct {
		pick, want []string
	}{
		"one link":         {[]string{"picked"}, []string{"picked"}},
		"a folder":         {[]string{"dir/sub"}, []string{"dir", "dir/sub", "dir/sub/f.txt", "dir/sub/in-folder"}},
		"a link in folder": {[]string{"dir/other"}, []string{"dir", "dir/other"}},
		"a file only":      {[]string{"top.txt"}, []string{"top.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			out := t.TempDir()
			if err := j.restore(t, rp, out, tc.pick...); err != nil {
				t.Fatalf("restore: %v", err)
			}
			want := map[string]string{}
			for _, p := range tc.want {
				want[p] = all[p]
			}
			requireSameTree(t, "partial restore", treeOf(t, out), want)
		})
	}
}

func TestApprovedDedupFolderRestoreKeepsLinks(t *testing.T) {
	j := newLinkJob(t, "full")
	mustWrite(t, filepath.Join(j.src, "data", "f.txt"), "f")
	mustSymlink(t, "data/f.txt", filepath.Join(j.src, "file-link"))
	mustSymlink(t, "/config/f.txt", filepath.Join(j.src, "data", "abs-link"))
	setLinkTestGroup(t, filepath.Join(j.src, "file-link"))
	rp, _ := j.backup(t)
	job, err := j.d.GetJob(j.jobID)
	if err != nil {
		t.Fatal(err)
	}

	configured := filepath.Join(t.TempDir(), "restored")
	resolved, err := engine.ResolveFolderRestoreTarget(configured, false)
	if err != nil {
		t.Fatal(err)
	}
	work := FolderRestoreWork{Target: engine.ReviewedFolderTarget{Configured: configured, Resolved: resolved}}
	approved := &ApprovedRestore{
		RequestID: "links",
		Plan: ApprovedRestorePlan{
			Job: job, Destination: j.dest, Point: rp, Steps: []ApprovedRestoreStep{{Point: rp}},
			Item: ItemSelection{ItemName: "src", ItemType: "folder"}, Work: work,
		},
		Revalidate: func(context.Context) error { return nil },
	}
	if err := work.restore(t.Context(), j.r, approved, "", restoreProgressReporter{JobID: j.jobID, ItemName: "src", ItemType: "folder", ItemsTotal: 1}); err != nil {
		t.Fatalf("approved restore: %v", err)
	}
	requireSameTree(t, "approved restore", treeOf(t, resolved), treeOf(t, j.src))
}

// An approved container restore writes from a staged copy of the reviewed
// manifests. The isolated mode restores the volumes without a Docker host.
func TestApprovedDedupContainerRestoreKeepsLinks(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	fx.r.serverKey = testServerKey()
	step, id := fx.dedupPoint(t, fx.r.serverKey, func(repo *dedup.Repo) dedup.Manifest {
		volume, err := repo.PutManifest("volume", dedup.Manifest{
			Files: map[string]dedup.ManifestEntry{"f.txt": ctrcovPut(t, repo, []byte("f"))},
			Links: map[string]dedup.ManifestLink{"link": {Target: "f.txt"}, "abs": {Target: "/config/f.txt"}, "unsafe": {Target: "../../x"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return dedup.Manifest{Files: map[string]dedup.ManifestEntry{
			engine.ContainerInspectKey: ctrcovPut(t, repo, []byte(`{"Name":"/app","Config":{"Image":"fixture/app"},"Mounts":[{"Type":"bind","Source":"/mnt/user/appdata/app","Destination":"/config"}]}`)),
			"__vol__/config":           {Size: 1, Chunks: []dedup.ID{volume}},
		}}
	})
	prepared, err := fx.r.stageApprovedContainerChunks(t.Context(), fx.plan(step), id, "", t.TempDir(), restoreProgressReporter{})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	defer prepared.cache.Close()

	out := t.TempDir()
	item := engine.BackupItem{Name: "app", Type: "container", Settings: map[string]any{"restore_destination": out}}
	if err := new(engine.ContainerHandler).RestorePreparedChunked(engine.WithIsolatedDrill(t.Context()), item, prepared, id, out, func(string, int, string) {}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	volume := filepath.Join(out, "app")
	if got := treeOf(t, volume); len(got) != 3 {
		t.Errorf("restored volume = %v, want f.txt and the two safe links", got)
	}
	for name, want := range map[string]string{"link": "f.txt", "abs": "/config/f.txt"} {
		if target, err := os.Readlink(filepath.Join(volume, name)); err != nil || target != want {
			t.Errorf("%s -> %q, %v; want %q", name, target, err, want)
		}
	}
}

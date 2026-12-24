//go:build unix

package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
)

// stagedLinkJob is a folder Job that delivers one staged capture to a Classic
// and a Deduplicated Destination.
type stagedLinkJob struct {
	*linkJob // dest is the Deduplicated Destination
	classic  db.StorageDestination
	runs     int
}

func newStagedLinkJob(t *testing.T, src, chain string, exclude ...string) *stagedLinkJob {
	t.Helper()
	settings, err := json.Marshal(map[string]any{"path": src, "exclude_paths": exclude})
	if err != nil {
		t.Fatal(err)
	}
	j := newStagedJob(t, chain, db.JobItem{ItemType: "folder", ItemName: "src", Settings: string(settings)})
	j.src = src
	return j
}

func newStagedJob(t *testing.T, chain string, item db.JobItem) *stagedLinkJob {
	t.Helper()
	r, d, _ := setupTestRunner(t)
	r.serverKey = testServerKey()
	classic := createLocalDestWithMode(t, d, "classic", filepath.Join(t.TempDir(), "classic"), false)
	dest := createLocalDestWithMode(t, d, "dedup", filepath.Join(t.TempDir(), "dedup"), true)
	jobID, err := d.CreateJob(db.Job{Name: "staged-links", StorageDestID: classic.ID, BackupTypeChain: chain, RetentionCount: 20, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{{StorageDestID: dest.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	item.JobID = jobID
	if _, err := d.AddJobItem(item); err != nil {
		t.Fatal(err)
	}
	return &stagedLinkJob{linkJob: &linkJob{r: r, d: d, dest: dest, jobID: jobID}, classic: classic}
}

// backup runs the Job and returns the new Restore Point of each Destination.
func (j *stagedLinkJob) backup(t *testing.T, wantType string) (classic, deduplicated db.RestorePoint) {
	t.Helper()
	j.r.RunJobManual(j.jobID)
	runs, err := j.d.GetJobRuns(j.jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("backup did not complete: %+v, %v", runs, err)
	}
	// The run is captured against the oldest parent. That must be the classic
	// one, or the capture is a full one and proves nothing about a chain.
	j.runs++
	at := time.Now().Add(-5*time.Hour + time.Duration(j.runs)*10*time.Minute)
	point := func(dest db.StorageDestination, created time.Time) db.RestorePoint {
		rp, err := j.d.GetLastRestorePointForDest(j.jobID, dest.ID)
		if err != nil || rp.JobRunID != runs[0].ID {
			t.Fatalf("no Restore Point of run %d on %s: %+v, %v", runs[0].ID, dest.Name, rp, err)
		}
		if rp.BackupType != wantType {
			t.Fatalf("backup type on %s = %q, want %q", dest.Name, rp.BackupType, wantType)
		}
		if _, err := j.d.Exec("UPDATE restore_points SET created_at = ? WHERE id = ?", created.UTC().Format("2006-01-02 15:04:05"), rp.ID); err != nil {
			t.Fatal(err)
		}
		return rp
	}
	return point(j.classic, at), point(j.dest, at.Add(time.Minute))
}

// ageAll also gives links an old modification time, so only the rule that an
// incremental archive holds every link can bring them into it.
func (j *stagedLinkJob) ageAll(t *testing.T) {
	t.Helper()
	old := unix.NsecToTimespec(time.Now().Add(-48 * time.Hour).UnixNano())
	err := filepath.WalkDir(j.src, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return unix.UtimesNanoAt(unix.AT_FDCWD, p, []unix.Timespec{old, old}, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (j *stagedLinkJob) requireRestores(t *testing.T, label string, rp db.RestorePoint, want map[string]string) {
	t.Helper()
	out := t.TempDir()
	if err := j.restore(t, rp, out); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	requireSameTree(t, label, treeOf(t, out), want)
}

func TestClassicDirectAndStagedRestoresKeepTheSameLinks(t *testing.T) {
	direct := newLinkJob(t, "full", "cache", "skipped-link")
	at := func(name string) string { return filepath.Join(direct.src, name) }
	mustWrite(t, at("data/real.txt"), "real")
	mustWrite(t, at("cache/tmp"), "x")
	mustSymlink(t, "data/real.txt", at("file-link"))
	mustSymlink(t, "data", at("dir-link"))
	mustSymlink(t, "/etc/hostname", at("abs-link"))
	mustSymlink(t, "not/there", at("dangling"))
	mustSymlink(t, "data", at("skipped-link"))
	mustSymlink(t, "tmp", at("cache/excluded-link"))
	setLinkTestGroup(t, at("file-link"))
	staged := newStagedLinkJob(t, direct.src, "full", "cache", "skipped-link")

	want := treeOf(t, direct.src)
	for _, p := range []string{"cache", "cache/tmp", "cache/excluded-link", "skipped-link"} {
		delete(want, p)
	}
	directPoint, _ := direct.backup(t)
	classicPoint, stagedPoint := staged.backup(t, "full")

	out := t.TempDir()
	if err := direct.restore(t, directPoint, out); err != nil {
		t.Fatal(err)
	}
	requireSameTree(t, "direct", treeOf(t, out), want)
	staged.requireRestores(t, "classic", classicPoint, want)
	staged.requireRestores(t, "staged", stagedPoint, want)
}

func TestStagedChainKeepsLinksOfEachRestorePoint(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		t.Run(chain, func(t *testing.T) {
			j := newStagedLinkJob(t, t.TempDir(), chain)
			at := func(name string) string { return filepath.Join(j.src, name) }
			mustWrite(t, at("a.txt"), "a")
			mustWrite(t, at("b.txt"), "b")
			mustWrite(t, at("file-to-link"), "was a file")
			mustWrite(t, at("dir-to-link/old.txt"), "old")
			mustSymlink(t, "a.txt", at("kept"))
			mustSymlink(t, "a.txt", at("deleted"))
			mustSymlink(t, "a.txt", at("retargeted"))
			mustSymlink(t, "a.txt", at("link-to-file"))
			j.ageAll(t)

			var points []db.RestorePoint
			var trees []map[string]string
			capture := func(backupType string) {
				t.Helper()
				_, rp := j.backup(t, backupType)
				points, trees = append(points, rp), append(trees, treeOf(t, j.src))
			}
			capture("full")

			mustSymlink(t, "b.txt", at("added"))
			mustRemove(t, at("deleted"))
			mustRemove(t, at("retargeted"))
			mustSymlink(t, "b.txt", at("retargeted"))
			j.ageAll(t)
			capture(chain)

			mustRemove(t, at("file-to-link"))
			mustSymlink(t, "a.txt", at("file-to-link"))
			mustRemove(t, at("dir-to-link/old.txt"))
			mustRemove(t, at("dir-to-link"))
			mustSymlink(t, "a.txt", at("dir-to-link"))
			j.ageAll(t)
			mustRemove(t, at("link-to-file"))
			mustWrite(t, at("link-to-file"), "now a file")
			capture(chain)

			for i, rp := range points {
				j.requireRestores(t, fmt.Sprintf("restore point %d", i+1), rp, trees[i])
			}
		})
	}
}

func TestStagedIncrementalOnParentWithoutLinkRecord(t *testing.T) {
	j := newStagedLinkJob(t, t.TempDir(), "incremental")
	mustWrite(t, filepath.Join(j.src, "a.txt"), "a")
	mustSymlink(t, "a.txt", filepath.Join(j.src, "link"))
	j.ageAll(t)
	_, parent := j.backup(t, "full")
	j.dropLinkRecord(t, &parent)

	_, rp := j.backup(t, "incremental")
	j.requireRestores(t, "restore", rp, treeOf(t, j.src))
}

// unchangedVolumeHandler captures a container whose only volume holds f.txt.
// An incremental capture leaves the volume out as unchanged and, when asked,
// reports the link it has.
type unchangedVolumeHandler struct {
	engine.Handler
	t *testing.T
}

func (h *unchangedVolumeHandler) Backup(_ context.Context, item engine.BackupItem, dir string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	h.t.Helper()
	const source, archive = "/mnt/user/appdata/app", "volume_0.tar"
	result := &engine.BackupResult{ItemName: item.Name, Success: true}
	volume := map[string]any{"source": source, "destination": "/config", "backed_up": true, "archive": archive}
	if since, _ := item.Settings["changed_since"].(string); since != "" {
		volume = map[string]any{"source": source, "destination": "/config", "skip_reason": "unchanged since reference"}
		if wanted, _ := item.Settings[engine.SettingUnchangedVolumeLinks].(bool); wanted {
			result.VolumeLinks = map[string]engine.UnchangedVolume{"/config": {Links: map[string]dedup.ManifestLink{"link": {Target: "f.txt"}}}}
		}
	} else {
		var body bytes.Buffer
		tw := tar.NewWriter(&body)
		if err := errors.Join(tw.WriteHeader(&tar.Header{Name: "f.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}), second(tw.Write([]byte("f"))), tw.Close()); err != nil {
			return nil, err
		}
		tree := h.t.TempDir()
		mustWrite(h.t, filepath.Join(tree, "f.txt"), "f")
		mustWrite(h.t, filepath.Join(dir, archive), body.String())
		if err := engine.WriteEffectiveListing(tree, filepath.Join(dir, archive), nil); err != nil {
			return nil, err
		}
	}
	volumes, err := json.Marshal([]any{volume})
	if err != nil {
		return nil, err
	}
	mustWrite(h.t, filepath.Join(dir, "config.json"), `{"Name":"/app","Config":{"Image":"fixture/app"}}`)
	mustWrite(h.t, filepath.Join(dir, "volumes.json"), string(volumes))
	return result, nil
}

func second(_ int, err error) error { return err }

func TestStagedContainerDeliversLinksOfUnchangedVolume(t *testing.T) {
	j := newStagedJob(t, "incremental", db.JobItem{ItemType: "container", ItemName: "app", ItemID: "cid", Settings: "{}"})
	j.r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("inventory pinned") }
	j.r.containerBackupHandler = func() (engine.Handler, error) { return &unchangedVolumeHandler{t: t}, nil }
	j.r.containerControl = func() (containerController, error) { return &fakeSingleCaptureContainerCtl{}, nil }
	j.r.containerHealth = func(_, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}
	j.backup(t, "full")
	_, rp := j.backup(t, "incremental")

	repo, err := j.r.openDedupRepoContext(t.Context(), adapterFor(t, j.dest), j.dest)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := resolveManifestID(rp, "app")
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	volume := m.Files["__vol__/config"]
	if len(volume.Chunks) != 1 {
		t.Fatalf("volume entry = %+v", volume)
	}
	out := t.TempDir()
	item := engine.BackupItem{Name: "volume", Type: "folder", Settings: map[string]any{"path": out}}
	if err := new(engine.FolderHandler).RestoreChunked(t.Context(), item, repo, volume.Chunks[0], out, nil); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(filepath.Join(out, "link"))
	if err != nil || target != "f.txt" {
		t.Errorf("link -> %q, %v; want f.txt", target, err)
	}
	if body, err := os.ReadFile(filepath.Join(out, "f.txt")); err != nil || string(body) != "f" {
		t.Errorf("f.txt = %q, %v", body, err)
	}
}

// editListings rewrites every effective listing stored on the Classic
// Destination, as an earlier release would have written it.
func (j *stagedLinkJob) editListings(t *testing.T, edit func(file map[string]any)) {
	t.Helper()
	var cfg struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(j.classic.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	edited := 0
	err := filepath.WalkDir(cfg.Path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(p, engine.ListingSuffix) {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var listing map[string]any
		if err := json.Unmarshal(body, &listing); err != nil {
			return err
		}
		delete(listing, "links_marked")
		for _, f := range listing["files"].([]any) {
			edit(f.(map[string]any))
		}
		if body, err = json.Marshal(listing); err != nil {
			return err
		}
		edited++
		return os.WriteFile(p, body, 0o600)
	})
	if err != nil || edited == 0 {
		t.Fatalf("edited %d listings, %v", edited, err)
	}
}

// A file that takes the place of a link and keeps an old modification time is
// captured, whether or not the parent's listing says what was a link.
func TestChainCapturesOldFileThatReplacedLink(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		for _, parent := range []string{"this release", "earlier release"} {
			t.Run(chain+"/"+parent, func(t *testing.T) {
				j := newStagedLinkJob(t, t.TempDir(), chain)
				at := func(name string) string { return filepath.Join(j.src, name) }
				mustWrite(t, at("a.txt"), "a")
				mustSymlink(t, "a.txt", at("link-to-file"))
				mustSymlink(t, "a.txt", at("sub-link"))
				j.ageAll(t)
				firstClassic, firstStaged := j.backup(t, "full")
				first := treeOf(t, j.src)
				if parent == "earlier release" {
					j.editListings(t, func(f map[string]any) { delete(f, "is_symlink") })
				}

				mustRemove(t, at("link-to-file"))
				mustWrite(t, at("link-to-file"), "now a file")
				j.ageAll(t)
				classic, staged := j.backup(t, chain)
				want := treeOf(t, j.src)
				j.requireRestores(t, "classic", classic, want)
				j.requireRestores(t, "staged", staged, want)
				j.requireRestores(t, "first classic", firstClassic, first)
				j.requireRestores(t, "first staged", firstStaged, first)
			})
		}
	}
}

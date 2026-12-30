package runner

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/storage"
)

// containerOnPBS is a Job with the container of docker on a PBS Destination.
func containerOnPBS(t *testing.T, docker *fakeDockerDigestServer) *pbsFixture {
	t.Helper()
	srv := httptest.NewServer(docker.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)
	f := newPBSFixture(t, pbsServer(t))
	f.id(f.d.AddJobItem(db.JobItem{JobID: f.jobID, ItemType: "container", ItemName: docker.name, ItemID: docker.name + "-id", Settings: `{"appdata_only":false,"exclude_paths":["/a b/skip","*.tmp"]}`}))
	return f
}

// archiveFiles returns the entries of the first archive in the newest snapshot.
func (f *pbsFixture) archiveFiles() map[string]pbs.Entry {
	f.t.Helper()
	list, _ := f.group()
	if len(list) == 0 {
		f.t.Fatal("no snapshot")
	}
	snapshot, err := f.client.OpenSnapshot(f.t.Context(), list[0].Ref)
	if err != nil {
		f.t.Fatal(err)
	}
	defer snapshot.Close()
	archive, err := snapshot.OpenArchive(f.t.Context(), snapshot.Archives()[0])
	if err != nil {
		f.t.Fatal(err)
	}
	files := map[string]pbs.Entry{}
	if err := archive.Walk(f.t.Context(), func(e pbs.Entry, _ io.Reader) error {
		files[e.Path] = e
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	return files
}

func (f *pbsFixture) restore(target RestoreTarget, destination string) db.JobRun {
	f.t.Helper()
	f.r.RunRestore(f.points()[0], []RestoreTarget{target}, destination, "")
	runs, err := f.d.GetJobRuns(f.jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].RunType != "restore" {
		f.t.Fatalf("runs = %+v, %v", runs, err)
	}
	return runs[0]
}

// A container with a registry image is stored without the image, although the
// Job does not ask for that. The restore needs the approval of ADR 0018 when the
// digest is gone.
func TestPBSContainerWithARegistryImage(t *testing.T) {
	volume := filepath.Join(t.TempDir(), "web")
	if err := os.Mkdir(volume, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volume, "state.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(volume, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(volume, os.ModeSetgid|0o770); err != nil { // #nosec G302 -- a mode that a restore must bring back
		t.Fatal(err)
	}
	digest := "docker.io/library/nginx@" + runnerTestDigestA
	docker := newFakeDockerDigestServer("web", volume, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	docker.networkMode = "zz-gone"
	f := containerOnPBS(t, docker)

	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	rp := f.points()[0]
	if docker.imageSaveCalls != 0 || rp.ItemImageFormats()["web"] != db.ImageFormatDigest || rp.ItemImageDigests()["web"] != digest {
		t.Errorf("%d image saves, metadata %s", docker.imageSaveCalls, rp.Metadata)
	}
	files := f.archiveFiles()
	if _, ok := files["image_ref.json"]; !ok {
		t.Errorf("no image_ref.json in %v", files)
	}
	for name, e := range files {
		if strings.HasPrefix(name, "volume_") && !strings.Contains(name, "/") {
			if e.Mode.Perm() != 0o770 || e.Mode&os.ModeSetgid == 0 || !e.ModTime.Equal(old) || int(e.UID) != os.Getuid() {
				t.Errorf("root of the volume in the archive = %+v", e)
			}
		}
	}

	original := readDockerNetworks
	t.Cleanup(func() { readDockerNetworks = original })
	readDockerNetworks = func(context.Context) (engine.DockerNetworks, error) { return engine.DockerNetworks{}, nil }
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	networks := checkByID(f.r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: []string{"web"}}), "networks")
	if networks.Status != "warn" || !strings.Contains(networks.Detail, "zz-gone") {
		t.Errorf("networks = %+v", networks)
	}

	docker.mu.Lock()
	docker.tags["nginx:1.27"] = "sha256:img-v2"
	docker.repoDigests = map[string][]string{"sha256:img-v2": {"nginx@" + runnerTestDigestB}}
	docker.remote[digest] = "sha256:img-v1"
	docker.remoteDigests[digest] = []string{"nginx@" + runnerTestDigestA}
	docker.mu.Unlock()
	target := t.TempDir()
	if run := f.restore(RestoreTarget{Name: "web", Type: "container"}, target); run.Status != "completed" {
		t.Fatalf("restore = %+v\n%s", run, f.runLog(run.ID))
	}
	if len(docker.createdImages) != 1 || docker.createdImages[0] != "sha256:img-v1" {
		t.Errorf("created with %v", docker.createdImages)
	}
	info, err := os.Stat(filepath.Join(target, "web"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSetgid == 0 || !info.ModTime().Equal(old) {
		t.Errorf("restored volume = %v %v", info.Mode(), info.ModTime())
	}

	docker.mu.Lock()
	delete(docker.tags, digest)
	delete(docker.remote, digest)
	docker.tags["nginx:1.27"], docker.remote["nginx:1.27"] = "sha256:img-v2", "sha256:img-v2"
	docker.mu.Unlock()
	refused := t.TempDir()
	if run := f.restore(RestoreTarget{Name: "web", Type: "container"}, refused); run.Status != "failed" || !strings.Contains(run.Log, "allow_unpinned_image") {
		t.Errorf("restore without the digest = %+v", run)
	}
	if left, _ := os.ReadDir(refused); len(left) != 0 || len(docker.createdImages) != 1 {
		t.Errorf("the refused restore wrote %v and created %v", left, docker.createdImages)
	}
	if run := f.restore(RestoreTarget{Name: "web", Type: "container", AllowUnpinnedImage: true}, refused); run.Status != "completed" {
		t.Errorf("approved restore = %+v", run)
	}
}

// An image that no registry has is stored in the archive, not compressed, so
// that PBS stores each unchanged part of it once.
func TestPBSContainerWithALocalImage(t *testing.T) {
	volume := t.TempDir()
	docker := newFakeDockerDigestServer("own-app", volume, "own:dev", "sha256:own", nil)
	f := containerOnPBS(t, docker)
	run := f.run()
	if log := f.runLog(run.ID); run.Status != "completed" || !strings.Contains(log, "fell back to saving image archive") {
		t.Fatalf("run = %+v\n%s", run, log)
	}
	if got := f.points()[0].ItemImageFormats()["own-app"]; got != db.ImageFormatArchive {
		t.Errorf("image format = %q", got)
	}
	if e, ok := f.archiveFiles()["image.tar"]; !ok || e.Size != 1024 {
		t.Errorf("image.tar = %+v, %v", e, ok)
	}
	docker.mu.Lock()
	docker.tags, docker.repoDigests = map[string]string{}, map[string][]string{}
	docker.mu.Unlock()
	if run := f.restore(RestoreTarget{Name: "own-app", Type: "container"}, t.TempDir()); run.Status != "completed" {
		t.Fatalf("restore = %+v\n%s", run, f.runLog(run.ID))
	}
	if len(docker.loaded) != 1024 {
		t.Errorf("loaded %d bytes", len(docker.loaded))
	}
}

// A Classic Destination in the same run needs the image. PBS gets the digest, and
// the container comes back from PBS alone (#1093).
func TestPBSContainerBesideAClassicDestination(t *testing.T) {
	volume := t.TempDir()
	digest := "docker.io/library/nginx@" + runnerTestDigestA
	docker := newFakeDockerDigestServer("web", volume, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	docker.remote[digest], docker.remoteDigests[digest] = "sha256:img-v1", []string{"nginx@" + runnerTestDigestA}
	f := containerOnPBS(t, docker)
	classic := f.addDest("Classic", false, false)
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	files := f.archiveFiles()
	if _, ok := files["image_ref.json"]; !ok || files["image.tar"].Path != "" || files["image_meta.json"].Path != "" {
		t.Errorf("files on PBS = %v", slices.Sorted(maps.Keys(files)))
	}
	var onPBS db.RestorePoint
	for _, rp := range f.points() {
		format, recorded := rp.ItemImageFormats()["web"], rp.ItemImageDigests()["web"]
		if rp.StorageDestID != classic.ID {
			onPBS = rp
			if format != db.ImageFormatDigest || recorded != digest {
				t.Errorf("PBS records %q %q", format, recorded)
			}
			continue
		}
		if format != db.ImageFormatArchive || recorded != "" {
			t.Errorf("Classic records %q %q", format, recorded)
		}
		var cfg struct{ Path string }
		if err := json.Unmarshal([]byte(classic.Config), &cfg); err != nil {
			t.Fatal(err)
		}
		names := tree(t, filepath.Join(cfg.Path, rp.StoragePath))
		if !strings.Contains(names, "image.tar") || !strings.Contains(names, "image_meta.json") || strings.Contains(names, "image_ref.json") {
			t.Errorf("files on Classic = %s", names)
		}
	}
	docker.mu.Lock()
	docker.tags, docker.repoDigests = map[string]string{}, map[string][]string{}
	docker.mu.Unlock()
	if err := f.r.RestoreItem(onPBS, "web", "container", t.TempDir(), ""); err != nil {
		t.Fatalf("restore from PBS: %v", err)
	}
	if len(docker.loaded) != 0 || len(docker.createdImages) != 1 {
		t.Errorf("loaded %d bytes, created %v", len(docker.loaded), docker.createdImages)
	}
}

// Mounts with similar names stay apart, a mounted file comes back as a file, and
// what the backup leaves out is left out, or named in the run log.
func TestPBSContainerMounts(t *testing.T) {
	base := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write("one/data/file", "first")
	write("two/data/file", "second")
	write("a b/keep", "kept")
	write("a b/skip/file", "excluded")
	write("a b/x.tmp", "excluded")
	write("a_b/keep", "other")
	write("app.conf", "configuration")
	if err := os.Link(filepath.Join(base, "a b/keep"), filepath.Join(base, "a b/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keep", filepath.Join(base, "a b/symlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(base, "a_b/keep"), 1<<20); err != nil { // a sparse file
		t.Fatal(err)
	}
	for i := range 5 { // the run log names five, and counts the rest
		if err := syscall.Mkfifo(filepath.Join(base, "a_b", "pipe"+strconv.Itoa(i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(base, "a_b/pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	docker := newFakeDockerDigestServer("web", base, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	docker.remote["docker.io/library/nginx@"+runnerTestDigestA] = "sha256:img-v1"
	docker.remoteDigests["docker.io/library/nginx@"+runnerTestDigestA] = []string{"nginx@" + runnerTestDigestA}
	for mount, source := range map[string]string{"/one": "one/data", "/two": "two/data", "/a b": "a b", "/a_b": "a_b", "/app.conf": "app.conf"} {
		docker.mounts = append(docker.mounts, map[string]any{"Type": "bind", "Source": filepath.Join(base, source), "Destination": mount, "RW": true})
	}
	f := containerOnPBS(t, docker)
	run := f.run()
	log := f.runLog(run.ID)
	if run.Status != "completed" || !strings.Contains(log, filepath.Join(base, "a_b/pipe")) || !strings.Contains(log, " and 1 more") {
		t.Fatalf("run = %+v\n%s", run, log)
	}
	restarted, sent := strings.Index(log, "restarting container"), strings.Index(log, "snapshot started")
	if restarted < 0 || sent < restarted {
		t.Errorf("the container waits for the upload:\n%s", log)
	}
	for _, gone := range []string{"a b/skip", "a b/x.tmp", "a_b/pipe", "a_b/pipe0", "a_b/pipe1", "a_b/pipe2", "a_b/pipe3", "a_b/pipe4"} {
		if err := os.RemoveAll(filepath.Join(base, gone)); err != nil {
			t.Fatal(err)
		}
	}
	want := tree(t, base)
	for _, source := range []string{"one/data", "two/data", "a b", "a_b", "app.conf"} {
		if err := os.RemoveAll(filepath.Join(base, source)); err != nil {
			t.Fatal(err)
		}
	}
	if run := f.restore(RestoreTarget{Name: "web", Type: "container"}, ""); run.Status != "completed" {
		t.Fatalf("restore = %+v\n%s", run, f.runLog(run.ID))
	}
	if got := tree(t, base); got != want {
		t.Errorf("restored:\n%s\nwant:\n%s", got, want)
	}
}

// stagedContainer is a container backup with the given staged files.
type stagedContainer struct{ files map[string][]byte }

func (h stagedContainer) Backup(_ context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	for name, content := range h.files {
		if err := os.WriteFile(filepath.Join(dest, name), content, 0o600); err != nil {
			return nil, err
		}
	}
	return &engine.BackupResult{ItemName: item.Name, Success: true}, nil
}
func (stagedContainer) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return errors.New("not used")
}
func (stagedContainer) ListItems() ([]engine.BackupItem, error) { return nil, nil }

func gzipped(t *testing.T, content string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// Database Dumps and images lose the compression of the Job, so that PBS can
// find the data that did not change. Other files stay as they are.
func TestPBSUnpacksDumpsAndImages(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t))
	f.id(f.d.AddJobItem(db.JobItem{JobID: f.jobID, ItemType: "container", ItemName: "db", Settings: `{}`}))
	handler := stagedContainer{map[string][]byte{
		"config.json":                   []byte(`{}`),
		engine.DatabaseDumpFile + ".gz": gzipped(t, "CREATE TABLE a;"),
		"image.tar.gz":                  gzipped(t, "an image"),
		"notes.txt.gz":                  gzipped(t, "compressed by somebody else"),
		"database.meta.json":            []byte(`{}`),
	}}
	f.r.containerBackupHandler = func() (engine.Handler, error) { return handler, nil }
	f.r.containerHealth = func(_, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	dir := t.TempDir()
	if err := f.r.stagePBSItem(t.Context(), f.dest, f.points()[0], "db", dir, 0, 100, restoreProgressReporter{ItemType: "container"}, nil); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		engine.DatabaseDumpFile: "CREATE TABLE a;", "image.tar": "an image", "config.json": "{}",
		"notes.txt.gz": string(handler.files["notes.txt.gz"]),
	} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}

	// A damaged dump fails the item, and never becomes a short file.
	damaged := gzipped(t, strings.Repeat("row ", 1000))
	handler.files[engine.DatabaseDumpFile+".gz"] = damaged[:len(damaged)-6]
	if run := f.run(); run.Status != "failed" || len(f.points()) != 1 {
		t.Errorf("run with a damaged dump = %+v", run)
	}

	// A record that names a digest needs the file with that digest.
	rp := f.points()[0]
	rp.Metadata = strings.Replace(rp.Metadata, "{", `{"item_image_formats":{"db":"digest"},`, 1)
	err := f.r.stagePBSItem(t.Context(), f.dest, rp, "db", t.TempDir(), 0, 100, restoreProgressReporter{ItemType: "container"}, nil)
	if err == nil || !strings.Contains(err.Error(), engine.ContainerImageRefFile) {
		t.Errorf("restore without the digest = %v", err)
	}
}

// Container Groups, auto-update and Snapshot-and-Resume do not depend on the
// Destination.
func TestPBSKeepsContainerOrchestration(t *testing.T) {
	toPBS := func(t *testing.T, d *db.DB, jobID int64) {
		t.Helper()
		id, err := d.CreateStorageDestination(pbsRecord(pbstest.New(t)))
		if err != nil {
			t.Fatal(err)
		}
		job, err := d.GetJob(jobID)
		if err != nil {
			t.Fatal(err)
		}
		job.StorageDestID = id
		if err := d.UpdateJob(job); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("groups and auto-update", func(t *testing.T) {
		f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", true, [][2]string{{"app", `{"group":"web"}`}, {"db", `{"group":"web"}`}})
		toPBS(t, f.d, f.jobID)
		run := f.run(t)
		if run.Status != "completed" || run.ItemsDone != 2 {
			t.Fatalf("run = %+v\n%s", run, f.logText(t, run.ID))
		}
		want := "archive:db archive:app pull:db pull:app upd-stop:app upd-stop:db replace:db replace:app"
		if got := f.ev.only("archive:", "pull:", "upd-stop:", "replace:"); got != want {
			t.Errorf("sequence = %s", got)
		}
	})
	t.Run("snapshot and resume", func(t *testing.T) {
		f, backups, _ := newSnapshotFixture(t, "one_by_one", nil)
		toPBS(t, f.d, f.jobID)
		run := f.run(t)
		if run.Status != "completed" || backups.settings["app"]["snapshot_resume"] != true {
			t.Errorf("run = %+v, settings = %v", run, backups.settings)
		}
		if log := f.logText(t, run.ID); !strings.Contains(log, "Snapshot-and-Resume (ZFS) for app") {
			t.Error(log)
		}
	})
}

// A partial restore of a container downloads only the files that were picked.
// Mounts can nest, and two mounts can show the same folder.
func TestPBSContainerSingleFiles(t *testing.T) {
	base := t.TempDir()
	random := rand.NewChaCha8([32]byte{9})
	for name, size := range map[string]int{"config/a/deep.txt": 10, "config/a/other.txt": 10, "config/huge.bin": 24 << 20, "cache/file": 10, "cache/huge.bin": 24 << 20, "app.conf": 10} {
		p := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		content := make([]byte, size)
		_, _ = random.Read(content)
		if err := os.WriteFile(p, content, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	digest := "docker.io/library/nginx@" + runnerTestDigestA
	docker := newFakeDockerDigestServer("web", base, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	docker.remote[digest], docker.remoteDigests[digest] = "sha256:img-v1", []string{"nginx@" + runnerTestDigestA}
	for _, m := range [][2]string{{"/config", "config"}, {"/config/cache", "cache"}, {"/mirror", "config"}, {"/etc/app.conf", "app.conf"}} {
		docker.mounts = append(docker.mounts, map[string]any{"Type": "bind", "Source": filepath.Join(base, m[1]), "Destination": m[0], "RW": true})
	}
	f := containerOnPBS(t, docker)
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	rp := f.points()[0]
	chunks := countChunks(f.srv)
	listing, err := f.r.ItemContents(t.Context(), f.dest, []db.RestorePoint{rp}, contents.Query{Name: "web", Type: "container", FromArchives: true})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, e := range listing.Files {
		listed = append(listed, e.Path)
	}
	for _, want := range []string{"/config/a/deep.txt", "/config/cache/huge.bin", "/etc/app.conf"} {
		if !slices.Contains(listed, want) {
			t.Errorf("the picker has no %s: %v", want, listed)
		}
	}
	if chunks != nil {
		chunks()
	}
	for _, tc := range []struct {
		pick   string
		want   []string
		chunks int64
	}{
		{"/config/a/deep.txt", []string{"config/a/deep.txt"}, 7},
		{"/mirror/a", []string{"config/a/deep.txt", "config/a/other.txt"}, 7},
		{"/config/cache/file", []string{"cache/file"}, 7},
		{"/etc/app.conf", []string{"app.conf"}, 7},
	} {
		for _, name := range []string{"config", "cache", "app.conf"} {
			if err := os.RemoveAll(filepath.Join(base, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.r.restoreItemWithReporter(t.Context(), rp, "web", "container", "", "", []string{tc.pick}, false, restoreProgressReporter{ItemType: "container"}); err != nil {
			t.Errorf("restoring %s: %v", tc.pick, err)
			continue
		}
		var got []string
		_ = filepath.WalkDir(base, func(p string, e fs.DirEntry, _ error) error {
			if !e.IsDir() {
				rel, _ := filepath.Rel(base, p)
				got = append(got, rel)
			}
			return nil
		})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s restored %v, want %v", tc.pick, got, tc.want)
		}
		if chunks != nil {
			if n := chunks(); n > tc.chunks {
				t.Errorf("%s took %d chunks", tc.pick, n)
			}
		}
	}
}

// A problem while Vault reads the saved configuration of a container is named,
// and a review binds the content that it was made for.
func TestPBSContainerReadProblems(t *testing.T) {
	digest := "docker.io/library/nginx@" + runnerTestDigestA
	docker := newFakeDockerDigestServer("web", t.TempDir(), "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	docker.remote[digest], docker.remoteDigests[digest] = "sha256:img-v1", []string{"nginx@" + runnerTestDigestA}
	api := httptest.NewServer(docker.handler())
	t.Cleanup(api.Close)
	bindFakeDocker(t, api)
	f := newPBSFixture(t, pbstest.New(t))
	f.id(f.d.AddJobItem(db.JobItem{JobID: f.jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: `{"appdata_only":false}`}))
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	rp := f.points()[0]
	item := ItemSelection{ItemName: "web", ItemType: "container"}
	state, objects := pbsEvidence(t.Context(), f.dest, rp, item)
	if state != Unknown || len(objects) == 0 {
		t.Fatalf("evidence = %v, %v", state, objects)
	}
	review := func(rp db.RestorePoint, objects []storage.FileInfo) error {
		plan := ApprovedRestorePlan{Destination: f.dest, Point: rp, Steps: []ApprovedRestoreStep{{Point: rp, Objects: objects}}, Item: item}
		_, err := f.r.ReviewContainerRestore(t.Context(), plan, "", "", false)
		return err
	}
	networks := func(rp db.RestorePoint) PreflightCheck {
		job, err := f.d.GetJob(f.jobID)
		if err != nil {
			t.Fatal(err)
		}
		return checkByID(f.r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: []string{"web"}}), "networks")
	}
	if err := review(rp, objects); err != nil {
		t.Errorf("review = %v", err)
	}
	other := slices.Clone(objects)
	other[0].Path += "0"
	if err := review(rp, other); !errors.Is(err, ErrReviewedRestoreChanged) {
		t.Errorf("review of other content = %v", err)
	}
	if ref, found, err := rp.PBSSnapshot(); err != nil || !found {
		t.Fatalf("record = %+v, %v", ref, err)
	}
	lost := rp
	lost.Metadata = strings.ReplaceAll(rp.Metadata, "container-web", "container-gone")
	if err := review(lost, objects); !errors.Is(err, ErrReviewedRestoreChanged) {
		t.Errorf("review without the archive = %v", err)
	}
	if got := networks(lost); got.Status != "warn" && got.Status != "skip" {
		t.Errorf("networks without the archive = %+v", got)
	}

	for path, what := range map[string]string{"/chunk": "data that cannot be read", "/download": "an index that cannot be read"} {
		f.srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != path {
				return false
			}
			http.Error(w, "disk error", http.StatusBadRequest)
			return true
		})
		if err := review(rp, objects); !errors.Is(err, ErrApprovedStorageUnavailable) {
			t.Errorf("review with %s = %v", what, err)
		}
		if got := networks(rp); got.Status == "ok" {
			t.Errorf("networks with %s = %+v", what, got)
		}
		err := f.r.restoreItemWithReporter(t.Context(), rp, "web", "container", "", "", []string{"/config/a"}, false, restoreProgressReporter{ItemType: "container"})
		if err == nil || !strings.Contains(err.Error(), "archive") && !strings.Contains(err.Error(), "snapshot") {
			t.Errorf("partial restore with %s = %v", what, err)
		}
	}
	f.srv.SetHook(nil)
}

// archiveOf stores files in an archive and opens it.
func archiveOf(t *testing.T, files ...[2]string) *pbs.Archive {
	t.Helper()
	f := newPBSFixture(t, pbstest.New(t))
	ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "test"}, Time: 1_800_000_000}
	b, err := f.client.StartBackup(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_, err = b.AddArchive(t.Context(), "container-web", func(_ context.Context, w *pbs.TreeWriter) error {
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
			return err
		}
		for _, file := range files {
			if err := w.Add(pbs.Entry{Path: file[0], Mode: 0o600, Size: int64(len(file[1]))}, strings.NewReader(file[1])); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.client.OpenSnapshot(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(snapshot.Close)
	archive, err := snapshot.OpenArchive(t.Context(), "container-web")
	if err != nil {
		t.Fatal(err)
	}
	return archive
}

// An archive can come from anywhere: a volumes.json that cannot be used stops a
// partial restore, instead of guessing which files are needed.
func TestPBSUnusableVolumeList(t *testing.T) {
	picked := withPBSSelection(t.Context(), []string{"/config/a"})
	it := &pbsItem{PBSItem: db.PBSItem{Name: "web", Type: "container", Archive: "container-web"}}
	for want, content := range map[string]string{
		"reading volumes.json": "not JSON",
		"too large":            strings.Repeat(" ", int(engine.ContainerReviewMetadataLimit)+1),
	} {
		if _, _, err := it.pickFiles(picked, archiveOf(t, [2]string{"volumes.json", content})); err == nil || !strings.Contains(err.Error(), "volumes.json") {
			t.Errorf("%s: %v", want, err)
		}
	}
	// An empty config.json is there, but has no content.
	files, err := readPBSRootFiles(t.Context(), archiveOf(t, [2]string{"config.json", ""}), map[string]int64{"config.json": 10})
	if err != nil || files.content["config.json"] == nil || !slices.Equal(files.names, []string{"config.json"}) {
		t.Errorf("files = %+v, %v", files, err)
	}
	// Names cost memory too.
	var many [][2]string
	for i := range engine.ContainerReviewMetadataLimit/(pbsEntryCost+240) + 1 {
		many = append(many, [2]string{fmt.Sprintf("%0240d", i), ""})
	}
	if _, err := readPBSRootFiles(t.Context(), archiveOf(t, many...), nil); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Errorf("endless names: %v", err)
	}
}

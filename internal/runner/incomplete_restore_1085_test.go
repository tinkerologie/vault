package runner

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

const incompletePassphrase = "correct horse battery staple"

// restoreDocker serves the running container "app" for backups and restores, and
// records each call that changes something.
type restoreDocker struct {
	mu      sync.Mutex
	created time.Time
	mounts  map[string]string // host folder by container path
	changes []string
}

func (f *restoreDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Api-Version", "1.47")
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		f.changes = append(f.changes, r.Method+" "+r.URL.Path)
	}
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/_ping"):
	case strings.HasSuffix(p, "/containers/json"):
		_, _ = io.WriteString(w, `[{"Id":"app-id","Names":["/app"],"State":"running","Image":"fake/app:latest"}]`)
	case strings.HasSuffix(p, "/containers/app/json"), strings.HasSuffix(p, "/containers/app-id/json"):
		var binds []string
		var mounts []map[string]any
		for dest, src := range f.mounts {
			binds = append(binds, src+":"+dest)
			mounts = append(mounts, map[string]any{"Type": "bind", "Source": src, "Destination": dest, "RW": true})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": "app-id", "Name": "/app", "Created": f.created.UTC().Format(time.RFC3339Nano),
			"Image":      "sha256:" + strings.Repeat("a", 64),
			"Config":     map[string]any{"Image": "fake/app:latest", "Labels": map[string]string{}},
			"HostConfig": map[string]any{"Binds": binds}, "Mounts": mounts,
			"State": map[string]any{"Running": true, "Status": "running"},
		})
	case strings.HasSuffix(p, "/images/get"):
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(make([]byte, 1024)) // an empty archive
	case strings.Contains(p, "/images/") && strings.HasSuffix(p, "/json"):
		_, _ = io.WriteString(w, `{"Id":"sha256:`+strings.Repeat("a", 64)+`","RepoTags":["fake/app:latest"]}`)
	case strings.HasSuffix(p, "/images/load"):
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"stream":"Loaded image: fake/app:latest"}`)
	case strings.HasSuffix(p, "/containers/create"):
		_, _ = io.WriteString(w, `{"Id":"new-id"}`)
	case strings.HasSuffix(p, "/stop"), strings.HasSuffix(p, "/start"), r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// taken returns the changes since the last call.
func (f *restoreDocker) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.changes
	f.changes = nil
	return out
}

type incompleteFormat struct {
	verify                  bool
	compression, encryption string
}

func (f incompleteFormat) String() string {
	return fmt.Sprintf("verify=%v,%s,%s", f.verify, f.compression, f.encryption)
}

// incompleteFixture is one Job with one Backup Item, whose Backup Chain a test
// damages and restores.
type incompleteFixture struct {
	t        *testing.T
	r        *Runner
	d        *db.DB
	storage  string
	jobID    int64
	name     string
	itemType string
}

func newIncompleteFixture(t *testing.T, f incompleteFormat, name, itemType string, settings map[string]any) *incompleteFixture {
	t.Helper()
	r, d, storageDir := setupTestRunner(t)
	r.serverKey = testServerKey()
	if f.encryption == "age" {
		sealed, err := crypto.Seal(r.serverKey, incompletePassphrase)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetSetting("encryption_passphrase_sealed", sealed); err != nil {
			t.Fatal(err)
		}
	}
	dest := createLocalDest(t, d, storageDir)
	jobID, err := d.CreateJob(db.Job{
		Name: "incomplete", StorageDestID: dest.ID, BackupTypeChain: "incremental", Enabled: true,
		Compression: f.compression, Encryption: f.encryption, VerifyBackup: f.verify, ContainerMode: "one_by_one",
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(settings)
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: itemType, ItemName: name, ItemID: name, Settings: string(raw)}); err != nil {
		t.Fatal(err)
	}
	r.containerHealth = func(string, string, time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name}, nil // the real check polls for seconds
	}
	return &incompleteFixture{t: t, r: r, d: d, storage: storageDir, jobID: jobID, name: name, itemType: itemType}
}

// backup runs the Job and returns its new Restore Point.
func (x *incompleteFixture) backup(wantType string) db.RestorePoint {
	x.t.Helper()
	x.r.RunJob(x.jobID)
	points, err := x.d.ListRestorePoints(x.jobID)
	if err != nil || len(points) == 0 {
		x.t.Fatalf("no Restore Point: %v", err)
	}
	newest := slices.MaxFunc(points, func(a, b db.RestorePoint) int { return int(a.ID - b.ID) })
	if newest.BackupType != wantType {
		x.t.Fatalf("the backup is %s, want %s", newest.BackupType, wantType)
	}
	return newest
}

// lose deletes the stored file of a step whose name starts with prefix and is not
// a sidecar. The returned function puts it back.
func (x *incompleteFixture) lose(rp db.RestorePoint, prefix string) func() {
	x.t.Helper()
	dir := filepath.Join(x.storage, rp.StoragePath, x.name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		x.t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) || strings.Contains(e.Name(), engine.IndexSuffix) || strings.Contains(e.Name(), engine.ListingSuffix) {
			continue
		}
		from, to := filepath.Join(dir, e.Name()), filepath.Join(x.t.TempDir(), "lost")
		if err := os.Rename(from, to); err != nil {
			x.t.Fatal(err)
		}
		return func() {
			if err := os.Rename(to, from); err != nil {
				x.t.Fatal(err)
			}
		}
	}
	x.t.Fatalf("%s holds no %s: %v", dir, prefix, entries)
	return nil
}

func (x *incompleteFixture) restore(rp db.RestorePoint, passphrase string, paths ...string) (string, error) {
	x.t.Helper()
	dest := x.t.TempDir()
	err := x.r.restoreItemChain(x.t.Context(), rp, x.name, x.itemType, dest, passphrase, paths, false, restoreProgressReporter{})
	return dest, err
}

// refused checks that the restore failed, that the message has each of want, and
// that nothing was written.
func (x *incompleteFixture) refused(dest string, err error, want ...string) {
	x.t.Helper()
	if err == nil {
		x.t.Fatal("the restore of an incomplete backup reported success")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			x.t.Errorf("error %q does not name %q", err, w)
		}
	}
	if entries, _ := os.ReadDir(dest); len(entries) > 0 {
		x.t.Errorf("the refused restore wrote %v", entries)
	}
}

func writeOld(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Dir(path), old, old); err != nil {
		t.Fatal(err)
	}
}

func volumePrefix(source string) string {
	return strings.TrimSuffix(engine.VolumeArchiveCandidates("", source, -1)[0], ".tar")
}

func hasFile(root, name string) bool {
	found := false
	_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error {
		found = found || filepath.Base(p) == name
		return nil
	})
	return found
}

type containerChain struct {
	*incompleteFixture
	docker       *restoreDocker
	config, data string // the host folders of /config and /data
	full, inc    db.RestorePoint
	passphrase   string
}

// newContainerChain backs up a container twice. /data does not change, and
// /config gets a new file.
func newContainerChain(t *testing.T, f incompleteFormat) *containerChain {
	t.Helper()
	root := t.TempDir()
	c := &containerChain{config: filepath.Join(root, "config"), data: filepath.Join(root, "data")}
	writeOld(t, filepath.Join(c.config, "base.txt"), "base")
	writeOld(t, filepath.Join(c.data, "library.txt"), "library")
	c.docker = &restoreDocker{created: time.Now().Add(-72 * time.Hour), mounts: map[string]string{"/config": c.config, "/data": c.data}}
	srv := httptest.NewServer(c.docker)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")
	if f.encryption == "age" {
		c.passphrase = incompletePassphrase
	}
	c.incompleteFixture = newIncompleteFixture(t, f, "app", "container", map[string]any{"no_stop": true, "appdata_only": false})
	c.full = c.backup("full")
	if err := os.WriteFile(filepath.Join(c.config, "added.txt"), []byte("added"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.inc = c.backup("incremental")
	c.docker.taken()
	return c
}

// refusedUntouched checks that the restore of rp is refused with the container as
// it was.
func (c *containerChain) refusedUntouched(rp db.RestorePoint, paths []string, want ...string) {
	c.t.Helper()
	dest, err := c.restore(rp, c.passphrase, paths...)
	c.refused(dest, err, append(want, "app")...)
	if changes := c.docker.taken(); len(changes) > 0 {
		c.t.Errorf("the refused restore changed Docker: %v", changes)
	}
}

// restored checks that rp restores, with the named files and no others of the
// fixture.
func (c *containerChain) restored(rp db.RestorePoint, paths []string, want ...string) {
	c.t.Helper()
	dest, err := c.restore(rp, c.passphrase, paths...)
	if err != nil {
		c.t.Errorf("the restore failed: %v", err)
		return
	}
	for _, name := range []string{"base.txt", "added.txt", "library.txt"} {
		if got := hasFile(dest, name); got != slices.Contains(want, name) {
			c.t.Errorf("%s restored: %v", name, got)
		}
	}
	c.docker.taken()
}

// A container restore fails before the container is touched when a volume archive
// that it needs is gone from any step, and says which one (#1085).
func TestContainerRestoreRefusesALostVolumeArchive(t *testing.T) {
	for _, f := range []incompleteFormat{{true, "none", "none"}, {false, "gzip", "none"}, {true, "zstd", "age"}, {false, "none", "age"}} {
		t.Run(f.String(), func(t *testing.T) {
			c := newContainerChain(t, f)
			config, data := volumePrefix(c.config), volumePrefix(c.data)
			full, inc := fmt.Sprintf("restore point %d", c.full.ID), fmt.Sprintf("restore point %d", c.inc.ID)
			everything := []string{"base.txt", "added.txt", "library.txt"}
			// Each decryption takes a while, and only the names differ.
			short := f.encryption == "age"
			for i, tc := range []struct {
				name     string
				rp, step db.RestorePoint
				lost     string
				paths    []string
				refused  []string // nil when the restore works
				restored []string
			}{
				{"picked file in another volume", c.inc, c.full, data, []string{"/config/base.txt"}, nil, []string{"base.txt"}},
				{"unchanged volume", c.inc, c.full, data, nil, []string{"/data", full, data}, nil},
				{"changed volume in the full backup", c.inc, c.full, config, nil, []string{"/config", full, config}, nil},
				{"changed volume in the last step", c.inc, c.inc, config, nil, []string{"/config", inc, config}, nil},
				{"volume of a full backup", c.full, c.full, data, nil, []string{"/data", full, data}, nil},
				{"picked file in the lost archive", c.inc, c.full, config, []string{"/config/base.txt"}, []string{"/config", full}, nil},
				{"picked folder partly in the lost archive", c.inc, c.full, config, []string{"/config"}, []string{"/config", full}, nil},
				{"picked file in a later step", c.inc, c.full, config, []string{"/config/added.txt"}, nil, []string{"added.txt"}},
				{"picked file in an earlier step", c.inc, c.inc, config, []string{"/config/base.txt"}, nil, []string{"base.txt"}},
				{"picked file of a full backup in another volume", c.full, c.full, data, []string{"/config/base.txt"}, nil, []string{"base.txt"}},
				{"a point before the damage", c.full, c.inc, config, nil, nil, []string{"base.txt", "library.txt"}},
			} {
				if short && i > 1 {
					break
				}
				putBack := c.lose(tc.step, tc.lost)
				t.Run(tc.name, func(t *testing.T) {
					c := *c
					fixture := *c.incompleteFixture
					fixture.t, c.incompleteFixture = t, &fixture
					if tc.refused != nil {
						c.refusedUntouched(tc.rp, tc.paths, tc.refused...)
					} else {
						c.restored(tc.rp, tc.paths, tc.restored...)
					}
				})
				putBack()
			}
			if !short {
				c.restored(c.full, nil, "base.txt", "library.txt")
			}
			c.restored(c.inc, nil, everything...)
		})
	}
}

// A lost file refuses a restore only when the restore uses it (#1085).
func TestContainerRestoreNeedsOnlyTheFilesItUses(t *testing.T) {
	c := newContainerChain(t, incompleteFormat{true, "none", "none"})
	// The container was made again, so this step has an image of its own.
	c.docker.mu.Lock()
	c.docker.created = time.Now().Add(time.Hour)
	c.docker.mu.Unlock()
	remade := c.backup("incremental")
	c.docker.taken()
	step := func(rp db.RestorePoint) string { return fmt.Sprintf("restore point %d", rp.ID) }
	for _, tc := range []struct {
		name    string
		rp, in  db.RestorePoint
		lost    string
		refused []string
	}{
		{"image that a newer step replaces", remade, c.full, "image.tar", nil},
		{"newest image, with an older one there", remade, remade, "image.tar", []string{step(remade), "image.tar"}},
		{"image that no newer step replaces", c.inc, c.full, "image.tar", []string{step(c.full), "image.tar"}},
		{"image details", remade, remade, "image_meta.json", nil},
		{"older settings", c.inc, c.full, "config.json", nil},
		{"newest settings", c.inc, c.inc, "config.json", []string{step(c.inc), "config.json"}},
		{"newest volume map", c.inc, c.inc, "volumes.json", []string{step(c.inc), "volumes.json"}},
		{"older volume map", c.inc, c.full, "volumes.json", []string{step(c.full), "volumes.json"}},
	} {
		putBack := c.lose(tc.in, tc.lost)
		dest, err := c.restore(tc.rp, "")
		if tc.refused != nil {
			c.refused(dest, err, tc.refused...)
			if changes := c.docker.taken(); len(changes) > 0 {
				t.Errorf("%s: the refused restore changed Docker: %v", tc.name, changes)
			}
		} else if err != nil || !hasFile(dest, "base.txt") || !hasFile(dest, "library.txt") {
			t.Errorf("%s: %v", tc.name, err)
		}
		c.docker.taken()
		putBack()
	}
	// A list beside an archive only helps a restore.
	for _, rp := range []db.RestorePoint{c.full, c.inc} {
		lists, _ := filepath.Glob(filepath.Join(c.storage, rp.StoragePath, "app", "*.tar.*"))
		if len(lists) == 0 {
			t.Fatal("the backup has no lists")
		}
		for _, list := range lists {
			if err := os.Remove(list); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.restored(c.inc, nil, "base.txt", "added.txt", "library.txt")
	// Without them nothing says that a lost archive does not matter.
	c.lose(c.inc, volumePrefix(c.config))
	c.refusedUntouched(c.inc, []string{"/config/base.txt"}, "/config", step(c.inc))
}

// store writes the files of one Restore Point and records it, as one of an older
// release would be.
func (x *incompleteFixture) store(backupType string, parent int64, checksums bool, files map[string]string) db.RestorePoint {
	x.t.Helper()
	dir := fmt.Sprintf("incomplete/%d", parent+1)
	var size int64
	sums := map[string]string{}
	for name, content := range files {
		path := filepath.Join(x.storage, dir, x.name, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			x.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			x.t.Fatal(err)
		}
		sums[name] = checksumString(content)
		size += int64(len(content))
	}
	meta := map[string]any{"items": 1, "item_sizes": map[string]int64{x.name: size}}
	if checksums {
		meta["checksums"] = map[string]any{x.name: sums}
	}
	raw, _ := json.Marshal(meta)
	runID, err := x.d.CreateJobRun(db.JobRun{JobID: x.jobID, Status: "completed", BackupType: backupType})
	if err != nil {
		x.t.Fatal(err)
	}
	id, err := x.d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: x.jobID, BackupType: backupType,
		StoragePath: dir, Metadata: string(raw), ParentRestorePointID: parent})
	if err != nil {
		x.t.Fatal(err)
	}
	rp, err := x.d.GetRestorePoint(id)
	if err != nil {
		x.t.Fatal(err)
	}
	return rp
}

// Whole backups of every earlier layout restore, with and without checksums.
func TestOlderContainerBackupsStillRestore(t *testing.T) {
	config, data := "/mnt/user/appdata/app/config", "/mnt/user/appdata/app/data"
	docker := &restoreDocker{mounts: map[string]string{"/config": config, "/data": data}}
	srv := httptest.NewServer(docker)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	inspect := fmt.Sprintf(`{"Name":"/app","Config":{"Image":"fake/app:latest"},"HostConfig":{"Binds":["%s:/config","%s:/data"]},
		"Mounts":[{"Type":"bind","Source":%q,"Destination":"/config"},{"Type":"bind","Source":%q,"Destination":"/data"}]}`, config, data, config, data)
	entry := func(i int, src, dest, rest string) string {
		return fmt.Sprintf(`{"index":%d,"source":%q,"destination":%q,%s}`, i, src, dest, rest)
	}
	archived := func(name string) string { return fmt.Sprintf(`"backed_up":true,"archive":%q`, name) }
	unchanged := `"backed_up":false,"skip_reason":"unchanged since reference"`
	volumes := func(entries ...string) string { return "[" + strings.Join(entries, ",") + "]" }
	tarOf := func(name string) string { return string(tarArchive(t, map[string]string{name: name})) }
	gzipped := func(plain string) string {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, _ = io.WriteString(w, plain)
		_ = w.Close()
		return buf.String()
	}
	image := tarOf("layer")
	base, added, library := tarOf("base.txt"), tarOf("added.txt"), tarOf("library.txt")

	for _, tc := range []struct {
		name      string
		full, inc map[string]string
		lacks     string // not in the backup, so not restored
		warns     bool
	}{
		{
			name: "no volume map",
			full: map[string]string{"config.json": inspect, "image.tar": image, "volume_0.tar.gz": gzipped(base), "volume_1.tar.gz": gzipped(library)},
			inc:  map[string]string{"config.json": inspect, "volume_0.tar.gz": gzipped(added)},
		},
		{
			name: "a volume map only in the later step",
			full: map[string]string{"config.json": inspect, "image.tar": image, volumePrefix(config) + ".tar.gz": gzipped(base), volumePrefix(data) + ".tar.gz": gzipped(library)},
			inc: map[string]string{"config.json": inspect, volumePrefix(config) + ".tar.gz": gzipped(added),
				"volumes.json": volumes(entry(0, config, "/config", archived(volumePrefix(config)+".tar.gz")), entry(1, data, "/data", unchanged))},
		},
		{
			name: "a volume map without archive names",
			full: map[string]string{"config.json": inspect, "image.tar": image, "volume_0.tar.gz": gzipped(base), "volume_1.tar.gz": gzipped(library),
				"volumes.json": volumes(entry(0, config, "/config", `"backed_up":true`), entry(1, data, "/data", `"backed_up":true`))},
			inc: map[string]string{"config.json": inspect, "volume_0.tar.gz": gzipped(added),
				"volumes.json": volumes(entry(0, config, "/config", `"backed_up":true`), entry(1, data, "/data", unchanged))},
		},
		{
			name: "a volume map without archive names, then archives named by source",
			full: map[string]string{"config.json": inspect, "image.tar": image, "volume_0.tar.gz": gzipped(base), "volume_1.tar.gz": gzipped(library),
				"volumes.json": volumes(entry(0, config, "/config", `"backed_up":true`), entry(1, data, "/data", `"backed_up":true`))},
			inc: map[string]string{"config.json": inspect, volumePrefix(config) + ".tar": added,
				"volumes.json": volumes(entry(0, config, "/config", archived(volumePrefix(config)+".tar")), entry(1, data, "/data", unchanged))},
		},
		{
			name: "archives compressed twice",
			full: map[string]string{"config.json.gz": gzipped(inspect), "image.tar.gz": gzipped(image), "volume_0.tar.gz.gz": gzipped(gzipped(base)), "volume_1.tar.gz.gz": gzipped(gzipped(library)),
				"volumes.json.gz": gzipped(volumes(entry(0, config, "/config", archived("volume_0.tar.gz")), entry(1, data, "/data", archived("volume_1.tar.gz"))))},
			inc: map[string]string{"config.json.gz": gzipped(inspect), "volume_0.tar.gz.gz": gzipped(gzipped(added)),
				"volumes.json.gz": gzipped(volumes(entry(0, config, "/config", archived("volume_0.tar.gz")), entry(1, data, "/data", unchanged)))},
		},
		{
			name: "archives named by position and then by source",
			full: map[string]string{"config.json": inspect, "image.tar": image, "volume_0.tar": base, "volume_1.tar": library,
				"volumes.json": volumes(entry(0, config, "/config", archived("volume_0.tar")), entry(1, data, "/data", archived("volume_1.tar")))},
			inc: map[string]string{"config.json": inspect, volumePrefix(config) + ".tar": added,
				"volumes.json": volumes(entry(1, config, "/config", archived(volumePrefix(config)+".tar")), entry(0, data, "/data", unchanged))},
		},
		{
			name: "a volume that was left out",
			full: map[string]string{"config.json": inspect, "image.tar": image, "volume_0.tar": base,
				"volumes.json": volumes(entry(0, config, "/config", archived("volume_0.tar")), entry(1, data, "/data", `"backed_up":false,"skip_reason":"matches exclusion pattern"`))},
			inc: map[string]string{"config.json": inspect, "volume_0.tar": added,
				"volumes.json": volumes(entry(0, config, "/config", archived("volume_0.tar")), entry(1, data, "/data", `"backed_up":false,"skip_reason":"matches exclusion pattern"`))},
			lacks: "library.txt",
		},
		{
			// Before #320 a mount added with old files was taken for unchanged.
			name: "a volume that no step ever stored",
			full: map[string]string{"config.json": inspect, "image.tar": image, "volume_0.tar": base,
				"volumes.json": volumes(entry(0, config, "/config", archived("volume_0.tar")))},
			inc: map[string]string{"config.json": inspect, "volume_0.tar": added,
				"volumes.json": volumes(entry(0, config, "/config", archived("volume_0.tar")), entry(1, data, "/data", unchanged))},
			lacks: "library.txt", warns: true,
		},
		{
			name: "a container that had no mounts at first",
			full: map[string]string{"config.json": inspect, "image.tar": image},
			inc: map[string]string{"config.json": inspect, "volume_0.tar": string(tarArchive(t, map[string]string{"base.txt": "", "added.txt": ""})), "volume_1.tar": library,
				"volumes.json": volumes(entry(0, config, "/config", archived("volume_0.tar")), entry(1, data, "/data", archived("volume_1.tar")))},
		},
	} {
		for _, checksums := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, checksums=%v", tc.name, checksums), func(t *testing.T) {
				x := newIncompleteFixture(t, incompleteFormat{checksums, "none", "none"}, "app", "container", nil)
				full := x.store("full", 0, checksums, tc.full)
				inc := x.store("incremental", full.ID, checksums, tc.inc)
				warnings := &engine.RestoreWarnings{}
				dest := t.TempDir()
				err := x.r.restoreItemChain(engine.WithRestoreWarnings(t.Context(), warnings), inc, "app", "container", dest, "", nil, false, restoreProgressReporter{})
				if err != nil {
					t.Fatalf("a whole backup did not restore: %v", err)
				}
				for _, name := range []string{"base.txt", "added.txt", "library.txt"} {
					if got := hasFile(dest, name); got == (name == tc.lacks) {
						t.Errorf("%s restored: %v", name, got)
					}
				}
				if got := strings.Contains(strings.Join(warnings.List(), "\n"), "/data"); got != tc.warns {
					t.Errorf("warnings = %q", warnings.List())
				}
				drilled := t.TempDir()
				if err := x.r.restoreItemChain(engine.WithIsolatedDrill(t.Context()), inc, "app", "container", drilled, "", nil, false, restoreProgressReporter{}); err != nil {
					t.Fatalf("a drill of a whole backup failed: %v", err)
				}
				if got, want := restoredFiles(t, drilled), restoredFiles(t, dest); !maps.Equal(got, want) {
					t.Errorf("the drill restored %v, and the restore %v", got, want)
				}
			})
		}
	}
}

// A folder chain is replayed step by step, so an archive that is gone from the
// last step has to be found before the first one is written (#1085).
func TestFolderRestoreRefusesALostArchive(t *testing.T) {
	for _, f := range []incompleteFormat{{true, "none", "none"}, {false, "zstd", "none"}} {
		t.Run(f.String(), func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "docs")
			writeOld(t, filepath.Join(src, "base.txt"), "base")
			x := newIncompleteFixture(t, f, "docs", "folder", map[string]any{"path": src})
			full := x.backup("full")
			if err := os.WriteFile(filepath.Join(src, "added.txt"), []byte("added"), 0o644); err != nil {
				t.Fatal(err)
			}
			inc := x.backup("incremental")
			step := func(rp db.RestorePoint) string { return fmt.Sprintf("restore point %d", rp.ID) }
			for _, tc := range []struct {
				name    string
				rp, in  db.RestorePoint
				lost    string
				paths   []string
				refused bool
				want    []string
			}{
				{"the full backup's archive", inc, full, "data.tar", nil, true, nil},
				{"the last step's archive", inc, inc, "data.tar", nil, true, nil},
				{"a full backup's archive", full, full, "data.tar", nil, true, nil},
				{"a picked file in it", inc, full, "data.tar", []string{"base.txt"}, true, nil},
				{"a picked file in a later step", inc, full, "data.tar", []string{"added.txt"}, false, []string{"added.txt"}},
				{"a picked file in an earlier step", inc, inc, "data.tar", []string{"base.txt"}, false, []string{"base.txt"}},
				{"an older step's folder details", inc, full, "folder_meta.json", nil, false, []string{"base.txt", "added.txt"}},
				{"a restore of the point before", full, inc, "data.tar", nil, false, []string{"base.txt"}},
			} {
				putBack := x.lose(tc.in, tc.lost)
				dest, err := x.restore(tc.rp, "", tc.paths...)
				if tc.refused {
					x.refused(dest, err, "docs", step(tc.in), tc.lost)
				} else if err != nil {
					t.Errorf("%s: %v", tc.name, err)
				}
				for _, name := range []string{"base.txt", "added.txt"} {
					if got := hasFile(dest, name); got != slices.Contains(tc.want, name) {
						t.Errorf("%s: %s restored: %v", tc.name, name, got)
					}
				}
				putBack()
			}
			if f.verify {
				x.lose(inc, "folder_meta.json")
				dest, err := x.restore(inc, "")
				x.refused(dest, err, step(inc), "folder_meta.json")
			}
			if err := os.RemoveAll(filepath.Join(x.storage, inc.StoragePath, "docs")); err != nil {
				t.Fatal(err)
			}
			dest, err := x.restore(inc, "")
			x.refused(dest, err, "docs", step(inc))
		})
	}
}

// The other item types: what they recorded, what is gone, and whether that
// refuses the restore.
func TestLostFilesOfOtherItems(t *testing.T) {
	for _, tc := range []struct {
		name, itemType string
		full, inc      map[string]string
		noChecksums    bool
		lostFull       string
		lostInc        string
		refused        string
	}{
		{name: "whole plugin", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}", "config.tar.gz": "c"}},
		{name: "plugin configuration", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}", "config.tar.gz": "c"}, lostFull: "config.tar.gz", refused: "config.tar.gz"},
		{name: "encrypted plugin configuration", itemType: "plugin", full: map[string]string{"x.plg.age": "p", "config.tar.zst.age": "c"}, lostFull: "config.tar.zst.age", refused: "config.tar.zst.age"},
		{name: "plugin installer", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}, lostFull: "x.plg", refused: "x.plg"},
		{name: "plugin without a configuration (#1025)", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}},
		{name: "plugin without a configuration and checksums", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}, noChecksums: true},
		{name: "plugin details", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}, inc: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}, lostInc: "plugin_meta.json"},
		{name: "plugin installer of a later step, no checksums", itemType: "plugin", full: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}, inc: map[string]string{"x.plg": "p", "plugin_meta.json": "{}"}, noChecksums: true, lostInc: "x.plg", refused: ".plg"},
		{name: "encrypted plugin without checksums", itemType: "plugin", full: map[string]string{"x.plg.age": "p", "plugin_meta.json.age": "{}"}, noChecksums: true},
		{name: "ZFS stream of a later step, no checksums", itemType: "zfs", full: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"}, inc: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"}, noChecksums: true, lostInc: "send.zfs", refused: "send.zfs"},
		{name: "ZFS details, no checksums", itemType: "zfs", full: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"}, inc: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"}, noChecksums: true, lostFull: "zfs_meta.json", refused: "zfs_meta.json"},
		{name: "whole ZFS dataset without checksums", itemType: "zfs", full: map[string]string{"send.zfs.gz": "s", "zfs_meta.json.gz": "{}"}, inc: map[string]string{"send.zfs.age": "s", "zfs_meta.json.age": "{}"}, noChecksums: true},
		{name: "whole VM", itemType: "vm", full: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"}, inc: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"}},
		{name: "VM disk below", itemType: "vm", full: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"}, inc: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"}, lostFull: "vdisk0.qcow2", refused: "vdisk0.qcow2"},
		{name: "VM disk that was removed later", itemType: "vm", full: map[string]string{"vdisk0.qcow2": "d", "vdisk1.qcow2": "d"}, inc: map[string]string{"vdisk0.qcow2": "d"}, lostFull: "vdisk1.qcow2"},
		{name: "VM settings", itemType: "vm", full: map[string]string{"vdisk0.qcow2": "d"}, inc: map[string]string{"vdisk0.qcow2": "d", "domain.xml": "x"}, lostInc: "domain.xml", refused: "domain.xml"},
		{name: "ZFS stream below", itemType: "zfs", full: map[string]string{"dataset.zfs": "s"}, inc: map[string]string{"dataset.zfs": "s"}, lostFull: "dataset.zfs", refused: "dataset.zfs"},
		{name: "whole ZFS dataset", itemType: "zfs", full: map[string]string{"dataset.zfs": "s"}, inc: map[string]string{"dataset.zfs": "s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "x", tc.itemType, nil)
			full := x.store("full", 0, !tc.noChecksums, tc.full)
			chain, lost := []db.RestorePoint{full}, full
			if tc.lostFull != "" {
				x.lose(full, tc.lostFull)
			}
			if tc.inc != nil {
				inc := x.store("incremental", full.ID, !tc.noChecksums, tc.inc)
				chain = append(chain, inc)
				if tc.lostInc != "" {
					x.lose(inc, tc.lostInc)
					lost = inc
				}
			}
			if tc.refused == "" {
				// Restoring these needs a host, so only the check runs.
				if _, err := x.r.checkStoredFiles(t.Context(), chain, "x", tc.itemType, "", nil); err != nil {
					t.Fatalf("a restorable backup was refused: %v", err)
				}
				return
			}
			dest, err := x.restore(chain[len(chain)-1], "")
			x.refused(dest, err, "the backup is incomplete", fmt.Sprintf("restore point %d", lost.ID), tc.refused)
		})
	}
}

// A partial restore leaves the Database Dump alone, and a whole one only uses the
// newest.
func TestLostDatabaseDump(t *testing.T) {
	x := newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "app", "container", nil)
	files := map[string]string{"config.json": "{}", "image.tar": "i", "database.sql.gz": "d", "database.meta.json": "{}"}
	full := x.store("full", 0, true, files)
	inc := x.store("incremental", full.ID, true, files)
	check := func(chain []db.RestorePoint, paths ...string) error {
		_, err := x.r.checkStoredFiles(t.Context(), chain, "app", "container", "", paths)
		return err
	}
	putBack := x.lose(full, "database.sql")
	if err := check([]db.RestorePoint{full, inc}); err != nil {
		t.Errorf("an older dump: %v", err)
	}
	putBack()
	x.lose(inc, "database.sql")
	if err := check([]db.RestorePoint{full, inc}); err == nil || !strings.Contains(err.Error(), "database.sql.gz") {
		t.Errorf("the newest dump: %v", err)
	}
	if err := check([]db.RestorePoint{full, inc}, "/config/x"); err != nil {
		t.Errorf("a partial restore: %v", err)
	}
}

// Of a single-file mount only the newest archive is used (#1084), so an older one
// that is gone does not matter. The folder beside it is an incremental in the same
// step, and still needs its full archive.
func TestContainerRestoreOfASingleFileMount(t *testing.T) {
	root := t.TempDir()
	config, link := filepath.Join(root, "config"), filepath.Join(root, "app.conf")
	writeOld(t, filepath.Join(config, "base.txt"), "base")
	writeOld(t, link, "one")
	docker := &restoreDocker{created: time.Now().Add(-72 * time.Hour), mounts: map[string]string{"/config": config, "/etc/app.conf": link}}
	srv := httptest.NewServer(docker)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	c := &containerChain{docker: docker}
	c.incompleteFixture = newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "app", "container", map[string]any{"no_stop": true, "appdata_only": false})
	full := c.backup("full")
	if err := os.WriteFile(link, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	inc := c.backup("incremental")
	docker.taken()

	putBack := c.lose(full, volumePrefix(link))
	dest, err := c.restore(inc, "")
	if err != nil {
		t.Fatalf("an older archive of a single file refused the restore: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "app.conf")); err != nil || string(got) != "two" || !hasFile(dest, "base.txt") {
		t.Errorf("restored %q, %v", got, err)
	}
	docker.taken()
	c.refusedUntouched(full, nil, "/etc/app.conf", fmt.Sprintf("restore point %d", full.ID))
	putBack()

	putBack = c.lose(inc, volumePrefix(link))
	c.refusedUntouched(inc, nil, "/etc/app.conf", fmt.Sprintf("restore point %d", inc.ID))
	putBack()
	c.lose(full, volumePrefix(config))
	c.refusedUntouched(inc, nil, "/config", fmt.Sprintf("restore point %d", full.ID))
}

// The last step also restores the folder's own details, so a whole restore needs
// its archive even when that held no files.
func TestFolderRestoreNeedsTheLastArchive(t *testing.T) {
	x := newIncompleteFixture(t, incompleteFormat{false, "none", "none"}, "docs", "folder", nil)
	files := map[string]string{"data.tar": "", "data.tar.index.json": `{"version":1,"files":[]}`, "folder_meta.json": "{}"}
	full := x.store("full", 0, false, files)
	x.lose(full, "data.tar")
	dest, err := x.restore(full, "")
	x.refused(dest, err, "docs", fmt.Sprintf("restore point %d", full.ID), "data.tar")
}

// A step with nothing stored and nothing recorded: a merged chain takes the item
// as added to the Job later, and a replayed one stops before its first write.
func TestRestoreOfAChainWithAnEmptyStep(t *testing.T) {
	for itemType, refused := range map[string]bool{"container": false, "vm": false, "folder": true, "plugin": true, "zfs": true} {
		x := newIncompleteFixture(t, incompleteFormat{false, "none", "none"}, "x", itemType, nil)
		files := map[string]string{"data.tar": "", "config.json": "{}"}
		full := x.store("full", 0, false, files)
		empty := x.store("incremental", full.ID, false, nil)
		empty.Metadata = `{"items":1}`
		last := x.store("incremental", empty.ID, false, files)
		_, err := x.r.checkStoredFiles(t.Context(), []db.RestorePoint{full, empty, last}, "x", itemType, "", nil)
		if refused != errors.Is(err, errIncompleteBackup) || !refused && err != nil {
			t.Errorf("%s: %v", itemType, err)
		}
	}
}

// The message names a few files, and counts the others.
func TestIncompleteBackupMessageStaysShort(t *testing.T) {
	x := newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "x", "zfs", nil)
	files := map[string]string{}
	for i := range 8 {
		files[fmt.Sprintf("stream%d.zfs", i)] = "s"
	}
	full := x.store("full", 0, true, files)
	for i := range 7 {
		x.lose(full, fmt.Sprintf("stream%d.zfs", i))
	}
	dest, err := x.restore(full, "")
	x.refused(dest, err, "stream0.zfs", "stream4.zfs", "and 2 more")
}

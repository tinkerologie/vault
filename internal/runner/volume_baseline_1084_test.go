package runner

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// chain1084 backs up one container again and again through the real engine.
type chain1084 struct {
	t      *testing.T
	fake   *fakeDockerForDrill
	config string // the source of /config
	d      *db.DB
	run    db.JobRun
	root   string // of the Destination
}

// startChain1084 takes the full backup of a container with the source config at
// /config and the more mounts.
func startChain1084(t *testing.T, chain, config string, more map[string]string) *chain1084 {
	t.Helper()
	c := &chain1084{t: t, fake: &fakeDockerForDrill{t: t, more: more}, config: config}
	c.run, c.d = runSQLiteContainerChain(t, c.fake, config, false, chain, nil)
	job, err := c.d.GetJob(c.run.JobID)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := c.d.GetStorageDestination(job.StorageDestID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct{ Path string }
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	c.root = cfg.Path
	return c
}

func (c *chain1084) runner() *Runner { return New(c.d, nil, make([]byte, 32)) }

// backup runs the Job again and returns its Restore Point.
func (c *chain1084) backup() db.RestorePoint {
	c.t.Helper()
	c.runner().RunJob(c.run.JobID)
	runs, err := c.d.GetJobRuns(c.run.JobID, 1)
	if err != nil || len(runs) != 1 || runs[0].ID == c.run.ID || runs[0].Status != "completed" {
		c.t.Fatalf("runs = %+v, %v", runs, err)
	}
	c.run = runs[0]
	return c.last()
}

func (c *chain1084) last() db.RestorePoint {
	c.t.Helper()
	rp, err := c.d.GetLastRestorePoint(c.run.JobID)
	if err != nil {
		c.t.Fatal(err)
	}
	return rp
}

func (c *chain1084) dir(rp db.RestorePoint) string {
	return filepath.Join(c.root, rp.StoragePath, "plex")
}

func (c *chain1084) volume(rp db.RestorePoint, dest string) engine.VolumeManifestEntry {
	c.t.Helper()
	body, err := os.ReadFile(filepath.Join(c.dir(rp), "volumes.json"))
	if err != nil {
		c.t.Fatal(err)
	}
	var volumes []engine.VolumeManifestEntry
	if err := json.Unmarshal(body, &volumes); err != nil {
		c.t.Fatal(err)
	}
	for _, v := range volumes {
		if v.Destination == dest {
			return v
		}
	}
	c.t.Fatalf("no volume %s in %s", dest, body)
	return engine.VolumeManifestEntry{}
}

// archived returns the files that rp itself stores of the volume, comma
// separated, or the reason it stores none.
func (c *chain1084) archived(rp db.RestorePoint, dest string) string {
	c.t.Helper()
	v := c.volume(rp, dest)
	if !v.BackedUp {
		return v.SkipReason
	}
	f, err := os.Open(filepath.Join(c.dir(rp), v.Archive))
	if err != nil {
		c.t.Fatal(err)
	}
	defer f.Close()
	var names []string
	for tr := tar.NewReader(f); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			c.t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			names = append(names, h.Name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

func (c *chain1084) wantArchived(rp db.RestorePoint, dest, want string) {
	c.t.Helper()
	if got := c.archived(rp, dest); got != want {
		c.t.Errorf("%s backup %d stores of %s: %q, want %q", rp.BackupType, rp.ID, dest, got, want)
	}
}

// wantSource checks that a restore of rp gives back the files of the mounts as
// they are now, and that the picker, a Restore Drill's list and the drill say
// the same.
func (c *chain1084) wantSource(rp db.RestorePoint) {
	c.t.Helper()
	r := c.runner()
	out := c.t.TempDir()
	backupDaemon := os.Getenv("DOCKER_HOST")
	calls := ctrcovDockerDaemon(c.t)
	if err := r.restoreItemChain(context.Background(), rp, "plex", "container", out, "", nil, false, restoreProgressReporter{}); err != nil {
		c.t.Fatalf("restore: %v", err)
	}
	if got := calls(); !slices.Contains(got, "start") {
		c.t.Errorf("Docker calls = %v, want the container started", got)
	}
	c.t.Setenv("DOCKER_HOST", backupDaemon)
	mounts := map[string]string{"/config": c.config}
	for dest, src := range c.fake.more {
		mounts[dest] = src
	}
	var want []string
	for dest, src := range mounts {
		now, back := tree1084(c.t, src), tree1084(c.t, filepath.Join(out, filepath.Base(src)))
		for name, body := range now {
			if got, ok := back[name]; !ok || got != body {
				c.t.Errorf("restored %s %q = %q, %v; want %q", dest, name, got, ok, body)
			}
			want = append(want, strings.TrimSuffix(dest+"/"+name, "/"))
		}
		for name := range back {
			if _, ok := now[name]; !ok {
				c.t.Errorf("%s %q came back, but the source no longer has it", dest, name)
			}
		}
	}
	slices.Sort(want)

	job, err := c.d.GetJob(rp.JobID)
	if err != nil {
		c.t.Fatal(err)
	}
	dest, err := c.d.GetStorageDestination(job.StorageDestID)
	if err != nil {
		c.t.Fatal(err)
	}
	chain, err := r.BuildRestoreChain(rp)
	if err != nil {
		c.t.Fatal(err)
	}
	picker, err := r.ItemContents(context.Background(), dest, chain, contents.Query{Name: "plex", Type: "container", FromArchives: true})
	if err != nil || len(picker.Gaps) > 0 {
		c.t.Errorf("picker: %v, gaps %v", err, picker.Gaps)
	}
	if got := files1084(picker.Files); !slices.Equal(got, want) {
		c.t.Errorf("the picker lists %v, want %v", got, want)
	}
	drill, err := r.ListForDrill(context.Background(), rp, "plex", "container")
	if err != nil {
		c.t.Errorf("drill list: %v", err)
	}
	if got := files1084(drill.Files); !slices.Equal(got, want) {
		c.t.Errorf("a drill lists %v, want %v", got, want)
	}
}

func files1084(files []engine.TarIndexEntry) []string {
	var out []string
	for _, f := range files {
		if !f.IsDir {
			out = append(out, f.Path)
		}
	}
	slices.Sort(out)
	return out
}

// tree1084 reads the files below root, or the file root under the name "". Of a
// database it reads the rows, and it leaves out the files that belong to one.
func tree1084(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasSuffix(p, "-wal") || strings.HasSuffix(p, "-shm") {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".db") {
			body = []byte(rows1084(t, p))
		}
		out[strings.TrimPrefix(rel, ".")] = string(body)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

func rows1084(t *testing.T, file string) string {
	t.Helper()
	conn, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var rows string
	if err := conn.QueryRow(`SELECT group_concat(v) FROM t`).Scan(&rows); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return rows
}

// write1084 writes a file that says it is age old, and leaves its folder as old.
func write1084(t *testing.T, file, body string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	age1084(t, age, file, filepath.Dir(file))
}

func age1084(t *testing.T, age time.Duration, names ...string) {
	t.Helper()
	at := time.Now().Add(-age)
	for _, p := range names {
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// Each volume of a container has its own baseline. A single file has none, and
// is archived each time without making the other volumes full (#1084).
func TestContainerIncrementalWithASingleFileMount(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		t.Run(chain, func(t *testing.T) {
			config, media, etc := t.TempDir(), t.TempDir(), t.TempDir()
			conf := filepath.Join(etc, "app.conf")
			write1084(t, conf, "first", time.Hour)
			write1084(t, filepath.Join(media, "film.bin"), "large", time.Hour)
			write1084(t, filepath.Join(config, "gone.txt"), "gone", time.Hour)
			write1084(t, filepath.Join(config, "keep.txt"), "keep", time.Hour)
			writeSQLiteDB791(t, filepath.Join(config, "app.db"))
			c := startChain1084(t, chain, config, map[string]string{"/etc/app.conf": conf, "/media": media})

			// A file with an older modification time replaces the single file,
			// another one is new in a folder, and one is deleted.
			write1084(t, conf, "second", 3*time.Hour)
			if err := os.Remove(filepath.Join(config, "gone.txt")); err != nil {
				t.Fatal(err)
			}
			write1084(t, filepath.Join(config, "copied.txt"), "copied", 3*time.Hour)
			writeRow1084(t, filepath.Join(config, "app.db"), "c")
			rp := c.backup()
			if rp.BackupType != chain {
				t.Errorf("backup type = %s, want %s", rp.BackupType, chain)
			}
			c.wantArchived(rp, "/media", engine.SkipReasonUnchanged)
			c.wantArchived(rp, "/etc/app.conf", "app.conf")
			c.wantArchived(rp, "/config", "app.db,copied.txt")
			c.wantSource(rp)

			write1084(t, filepath.Join(media, "copied.bin"), "copied", 3*time.Hour)
			if err := os.Remove(filepath.Join(config, "copied.txt")); err != nil {
				t.Fatal(err)
			}
			writeRow1084(t, filepath.Join(config, "app.db"), "d")
			rp = c.backup()
			c.wantArchived(rp, "/media", "copied.bin")
			c.wantArchived(rp, "/etc/app.conf", "app.conf")
			c.wantArchived(rp, "/config", "app.db")
			c.wantSource(rp)

			c.fake.drilling.Store(true)
			run, _ := drillRunStaged(t, c.d, c.run)
			if run.Status != db.DrillStatusPassed {
				t.Errorf("drill = %+v", run)
			}
		})
	}
}

func writeRow1084(t *testing.T, file, row string) {
	t.Helper()
	conn, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO t VALUES (?)`, row); err != nil {
		t.Fatal(err)
	}
}

// A volume whose listing is lost is archived in full by itself, and what was
// deleted from it does not come back with an older step. When the volume map is
// lost, nothing has a baseline and the whole container is archived (#1084).
func TestContainerIncrementalWithoutTheListingOfAVolume(t *testing.T) {
	for name, tt := range map[string]struct {
		damage      func(t *testing.T, dir, archive string)
		backupType  string
		data, media string
	}{
		"missing listing": {func(t *testing.T, dir, archive string) {
			if err := os.Remove(filepath.Join(dir, archive+engine.ListingSuffix)); err != nil {
				t.Fatal(err)
			}
		}, "incremental", "copied.txt,keep.txt", engine.SkipReasonUnchanged},
		"unreadable listing": {func(t *testing.T, dir, archive string) {
			write1084(t, filepath.Join(dir, archive+engine.ListingSuffix), "{", 0)
		}, "incremental", "copied.txt,keep.txt", engine.SkipReasonUnchanged},
		"unreadable volumes.json": {func(t *testing.T, dir, _ string) {
			write1084(t, filepath.Join(dir, "volumes.json"), "{", 0)
		}, "full", "copied.txt,keep.txt", "film.bin"},
	} {
		t.Run(name, func(t *testing.T) {
			config, data, media := t.TempDir(), t.TempDir(), t.TempDir()
			write1084(t, filepath.Join(config, "a.txt"), "a", time.Hour)
			write1084(t, filepath.Join(media, "film.bin"), "large", time.Hour)
			write1084(t, filepath.Join(data, "gone.txt"), "gone", time.Hour)
			write1084(t, filepath.Join(data, "keep.txt"), "keep", time.Hour)
			c := startChain1084(t, "incremental", config, map[string]string{"/data": data, "/media": media})
			full := c.last()
			tt.damage(t, c.dir(full), c.volume(full, "/data").Archive)

			if err := os.Remove(filepath.Join(data, "gone.txt")); err != nil {
				t.Fatal(err)
			}
			write1084(t, filepath.Join(data, "copied.txt"), "copied", 3*time.Hour)
			rp := c.backup()
			if rp.BackupType != tt.backupType {
				t.Errorf("backup type = %s, want %s", rp.BackupType, tt.backupType)
			}
			c.wantArchived(rp, "/data", tt.data)
			c.wantArchived(rp, "/media", tt.media)
			c.wantSource(rp)

			// The volume has a baseline again.
			write1084(t, filepath.Join(data, "more.txt"), "more", 3*time.Hour)
			rp = c.backup()
			c.wantArchived(rp, "/data", "more.txt")
			c.wantSource(rp)
		})
	}
}

// A volume added since the parent has no baseline either, so its files are
// archived whatever their modification time says (#1084).
func TestContainerIncrementalWithAnAddedVolume(t *testing.T) {
	config, added := t.TempDir(), t.TempDir()
	write1084(t, filepath.Join(config, "a.txt"), "a", time.Hour)
	write1084(t, filepath.Join(added, "old.txt"), "old", 3*time.Hour)
	c := startChain1084(t, "incremental", config, nil)
	c.remount(map[string]string{"/added": added})
	rp := c.backup()
	c.wantArchived(rp, "/config", engine.SkipReasonUnchanged)
	c.wantArchived(rp, "/added", "old.txt")
	c.wantSource(rp)
}

// remount gives the container other mounts beside /config.
func (c *chain1084) remount(more map[string]string) {
	c.t.Helper()
	c.fake.more = more
	srv := httptest.NewServer(c.fake.serve("plex", c.config))
	c.t.Cleanup(srv.Close)
	c.t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
}

// A mount can change from a folder to a single file and back, and a link to a
// single file can point to another one. The older steps then hold something else
// under the same source, which must not end up in the restore (#1084).
func TestContainerIncrementalOfAVolumeThatChangesItsKind(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	write1084(t, filepath.Join(config, "a.txt"), "a", time.Hour)
	mount := filepath.Join(data, "mount")
	if err := os.Mkdir(mount, 0o750); err != nil {
		t.Fatal(err)
	}
	write1084(t, filepath.Join(mount, "a-old.txt"), "old", 3*time.Hour)
	target := filepath.Join(data, "target")
	write1084(t, target, "one", 3*time.Hour)
	link := filepath.Join(data, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	c := startChain1084(t, "incremental", config, map[string]string{"/mount": mount, "/link": link})

	if err := os.RemoveAll(mount); err != nil {
		t.Fatal(err)
	}
	write1084(t, mount, "a file now", 3*time.Hour)
	other := filepath.Join(data, "zother")
	write1084(t, other, "two", 3*time.Hour)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	rp := c.backup()
	c.wantArchived(rp, "/config", engine.SkipReasonUnchanged)
	c.wantArchived(rp, "/mount", "mount")
	c.wantArchived(rp, "/link", "zother")
	c.wantSource(rp)

	if err := os.Remove(mount); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mount, 0o750); err != nil {
		t.Fatal(err)
	}
	write1084(t, filepath.Join(mount, "new.txt"), "new", 3*time.Hour)
	rp = c.backup()
	c.wantArchived(rp, "/mount", "new.txt")
	c.wantSource(rp)
}

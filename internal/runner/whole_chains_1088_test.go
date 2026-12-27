package runner

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// restoredFiles reads the content of each file under dir by its base name.
func restoredFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		out[filepath.Base(p)] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// A whole Backup Chain gives the files of its last run to a restore, to a drill of
// the whole item and to a drill of each file, however the mounts changed on the
// way. The checks for lost archives refuse none of them (#1088).
func TestWholeContainerChainsRestoreAndDrill(t *testing.T) {
	type host struct {
		root   string
		mounts map[string]string
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, h host) // before the second run
		second bool                       // the Job has a second Destination, and the first lost its backups
		want   map[string]string          // of /config and the single file; nil is as before
	}{
		{name: "files changed", change: func(t *testing.T, h host) {}},
		{name: "a second Destination", change: func(t *testing.T, h host) {}, second: true},
		{name: "another container path", change: func(t *testing.T, h host) {
			h.mounts["/moved"] = h.mounts["/config"]
			delete(h.mounts, "/config")
		}},
		{name: "two volumes that swapped their paths", change: func(t *testing.T, h host) {
			h.mounts["/config"], h.mounts["/data"] = h.mounts["/data"], h.mounts["/config"]
		}},
		{name: "another source", change: func(t *testing.T, h host) {
			writeOld(t, filepath.Join(h.root, "other", "other.txt"), "other")
			h.mounts["/config"] = filepath.Join(h.root, "other")
		}, want: map[string]string{"other.txt": "other", "library.txt": "library", "app.conf": "conf"}},
		{name: "a single file that changed", change: func(t *testing.T, h host) {
			write(t, filepath.Join(h.root, "app.conf"), "conf2")
		}, want: map[string]string{"base.txt": "base", "added.txt": "added", "last.txt": "last", "library.txt": "library", "app.conf": "conf2"}},
		{name: "a single file that became a folder", change: func(t *testing.T, h host) {
			if err := os.Remove(filepath.Join(h.root, "app.conf")); err != nil {
				t.Fatal(err)
			}
			writeOld(t, filepath.Join(h.root, "app.conf", "part.txt"), "part")
		}, want: map[string]string{"base.txt": "base", "added.txt": "added", "last.txt": "last", "library.txt": "library", "part.txt": "part"}},
		{name: "a mount that was removed", change: func(t *testing.T, h host) { delete(h.mounts, "/data") },
			want: map[string]string{"base.txt": "base", "added.txt": "added", "last.txt": "last", "app.conf": "conf"}},
	} {
		for _, kind := range []string{"incremental", "differential"} {
			for _, verify := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s, verify=%v", tc.name, kind, verify), func(t *testing.T) {
					root := t.TempDir()
					h := host{root, map[string]string{"/config": filepath.Join(root, "config"), "/data": filepath.Join(root, "data"), "/etc/app.conf": filepath.Join(root, "app.conf")}}
					writeOld(t, filepath.Join(root, "config", "base.txt"), "base")
					writeOld(t, filepath.Join(root, "data", "library.txt"), "library")
					writeOld(t, filepath.Join(root, "app.conf"), "conf")
					docker := evidenceDocker(t)
					docker.created, docker.mounts = time.Now().Add(-72*time.Hour), h.mounts
					x := newIncompleteFixture(t, incompleteFormat{verify, "none", "none"}, "app", "container", map[string]any{"no_stop": true, "appdata_only": false})
					job, err := x.d.GetJob(x.jobID)
					if err != nil {
						t.Fatal(err)
					}
					job.BackupTypeChain = kind
					if tc.second {
						second := createNamedLocalDest(t, x.d, "second", t.TempDir())
						if err := x.d.SetJobDestinations(t.Context(), job.ID, []db.JobDestination{{StorageDestID: second.ID, InheritRetention: true}}); err != nil {
							t.Fatal(err)
						}
					}
					if err := x.d.UpdateJob(job); err != nil {
						t.Fatal(err)
					}
					x.backup("full")
					write(t, filepath.Join(root, "config", "added.txt"), "added")
					docker.mu.Lock()
					tc.change(t, h)
					docker.mu.Unlock()
					x.backup(kind)
					write(t, filepath.Join(root, "config", "last.txt"), "last")
					last := x.backup(kind)
					docker.taken()
					if tc.second {
						if last.StorageDestID == job.StorageDestID {
							t.Fatal("the last Restore Point is on the first Destination")
						}
						if err := os.RemoveAll(filepath.Join(x.storage, "incomplete")); err != nil {
							t.Fatal(err)
						}
					}
					want := tc.want
					if want == nil {
						want = map[string]string{"base.txt": "base", "added.txt": "added", "last.txt": "last", "library.txt": "library", "app.conf": "conf"}
					}

					dest := t.TempDir()
					if err := x.r.restoreItemChain(engine.WithIsolatedDrill(t.Context()), last, "app", "container", dest, "", nil, false, restoreProgressReporter{}); err != nil {
						t.Errorf("drill: %v", err)
					} else if got := restoredFiles(t, dest); !maps.Equal(got, want) {
						t.Errorf("the drill restored %v, want %v", got, want)
					}
					listing, err := x.r.ListForDrill(t.Context(), last, "app", "container")
					if err != nil {
						t.Fatal(err)
					}
					listed := map[string]bool{}
					for _, f := range listing.Files {
						content, ok := want[filepath.Base(f.Path)]
						if !ok {
							continue // a folder
						}
						listed[filepath.Base(f.Path)] = true
						if some := listing.DownloadBytesFor([]string{f.Path}); some <= listing.DownloadBytesFor([]string{"/nothing"}) {
							t.Errorf("the drill of %s expects to download no archive", f.Path)
						}
						dest := t.TempDir()
						if err := x.r.ExtractForDrill(t.Context(), last, "app", "container", []string{f.Path}, dest, t.TempDir()); err != nil {
							t.Errorf("drill of %s: %v", f.Path, err)
						} else if got := restoredFiles(t, dest); got[filepath.Base(f.Path)] != content {
							t.Errorf("the drill of %s restored %v", f.Path, got)
						}
					}
					if len(listed) != len(want) {
						t.Errorf("listed %v, want %v", listing.Files, want)
					}
					if changes := docker.taken(); len(changes) > 0 {
						t.Errorf("a drill changed Docker: %v", changes)
					}
					if dest, err := x.restore(last, ""); err != nil {
						t.Errorf("restore: %v", err)
					} else if got := restoredFiles(t, dest); !maps.Equal(got, want) {
						t.Errorf("the restore gave %v, want %v", got, want)
					}
				})
			}
		}
	}
}

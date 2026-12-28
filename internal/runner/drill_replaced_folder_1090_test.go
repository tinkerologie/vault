package runner

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// replacedPathChain backs up a container in which /config/app.db changes between
// a folder and a database file, and returns the points of the chain, oldest first.
// With skipped, one more backup follows that leaves /config out as unchanged.
func replacedPathChain(t *testing.T, compression, encryption string, toFile, skipped bool) (*db.DB, string, []db.RestorePoint) {
	t.Helper()
	configSrc, mediaSrc := t.TempDir(), t.TempDir()
	target := filepath.Join(configSrc, "app.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(mediaSrc, "movie"), []byte("one"), 0o600))
	if toFile {
		must(os.MkdirAll(target, 0o755))
		must(os.WriteFile(filepath.Join(target, "old.txt"), []byte("old"), 0o600))
	} else {
		must(os.WriteFile(target, []byte("old"), 0o600))
	}
	steps := []func(){func() {
		must(os.RemoveAll(target))
		if toFile {
			// Without a write-ahead log, reading the database for this backup leaves
			// it unchanged for the next one, and so does an old modification time.
			sqlite, err := sql.Open("sqlite", target)
			must(err)
			_, err = sqlite.Exec(`CREATE TABLE t(v TEXT)`)
			must(err)
			must(sqlite.Close())
			before := time.Now().Add(-time.Hour)
			must(os.Chtimes(target, before, before))
			must(os.Chtimes(configSrc, before, before))
			return
		}
		must(os.MkdirAll(target, 0o755))
		writeSQLiteDB791(t, filepath.Join(target, "inner.db"))
	}}
	if skipped {
		steps = append(steps, func() {
			must(os.WriteFile(filepath.Join(mediaSrc, "movie2"), []byte("two"), 0o600))
		})
	}
	run, d, root := runTwoVolumeContainerSteps(t, configSrc, mediaSrc, "incremental", compression, encryption, 1024, steps...)
	last, err := d.GetLastRestorePoint(run.JobID)
	must(err)
	chain, err := New(d, nil, make([]byte, 32)).BuildRestoreChain(last)
	must(err)
	if want := len(steps) + 1; len(chain) != want {
		t.Fatalf("the chain has %d steps, want %d", len(chain), want)
	}
	return d, root, chain
}

func TestDrillOfAReplacedPath(t *testing.T) {
	for _, format := range [][2]string{{"none", "none"}, {"gzip", "none"}, {"zstd", "none"}, {"zstd", "age"}} {
		for _, tc := range []struct {
			name            string
			toFile, skipped bool
			want            string
		}{
			{"a file replaced a folder", true, false, "app.db"},
			{"a file replaced a folder, and the last step skipped the volume", true, true, "app.db"},
			{"a folder replaced a file", false, false, "app.db/inner.db"},
		} {
			t.Run(format[0]+" "+format[1]+"/"+tc.name, func(t *testing.T) {
				d, root, chain := replacedPathChain(t, format[0], format[1], tc.toFile, tc.skipped)
				last := chain[len(chain)-1]
				dir := t.TempDir()
				if err := New(d, nil, make([]byte, 32)).ExtractForDrill(t.Context(), last, "plex", "container", []string{"/config/" + tc.want}, dir, t.TempDir()); err != nil {
					t.Fatal(err)
				}
				var files []string
				_ = filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
					if err == nil && e.Type().IsRegular() {
						files = append(files, filepath.ToSlash(p))
					}
					return nil
				})
				if len(files) != 1 || !strings.HasSuffix(files[0], "/"+tc.want) {
					t.Fatalf("restored %v, want only %s", files, tc.want)
				}
				if !tc.toFile {
					// A chain from before listings works as it did.
					listings, _ := filepath.Glob(filepath.Join(root, "*", "*", "plex", "*"+engine.ListingSuffix+"*"))
					if len(listings) < 3 { // /config twice, /media at least once
						t.Fatalf("listings = %v, want those of both steps", listings)
					}
					for _, name := range listings {
						if err := os.Remove(name); err != nil {
							t.Fatal(err)
						}
					}
					if err := New(d, nil, make([]byte, 32)).ExtractForDrill(t.Context(), last, "plex", "container", []string{"/config/" + tc.want}, t.TempDir(), t.TempDir()); err != nil {
						t.Fatalf("without listings: %v", err)
					}
					return
				}
				run := drillRun(t, d, db.JobRun{ID: last.JobRunID, JobID: last.JobID})
				if run.Status != db.DrillStatusPassed {
					t.Fatalf("drill = %+v, want it to pass", run)
				}
			})
		}
	}
}

// A drill downloads one listing for each volume that it reads: the one beside the
// newest archive. The size that it plans with counts the same files.
func TestDrillDownloadsOneListing(t *testing.T) {
	d, root, chain := replacedPathChain(t, "none", "none", true, true)
	last := chain[len(chain)-1]
	paths := []string{"/config/app.db"}

	itemDir := func(rp db.RestorePoint) string { return filepath.Join(root, rp.StoragePath, "plex") }
	config := volumeArchiveForDest(t, itemDir(chain[0]), "/config")
	media := volumeArchiveForDest(t, itemDir(chain[0]), "/media")
	if _, err := os.Stat(filepath.Join(itemDir(last), config)); !os.IsNotExist(err) {
		t.Fatalf("the last step holds /config (%v), so it does not test a skipped volume", err)
	}
	needed := config + engine.ListingSuffix
	var want int64
	for i, rp := range chain {
		entries, err := os.ReadDir(itemDir(rp))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := e.Name()
			sidecar := strings.HasSuffix(name, engine.ListingSuffix) || strings.HasSuffix(name, engine.IndexSuffix)
			if strings.HasPrefix(name, "image.tar") || strings.HasPrefix(name, media) || sidecar && (name != needed || i != 1) {
				if strings.HasSuffix(name, engine.ListingSuffix) {
					tamperChecksum(t, d, rp.ID, "plex", name) // a download of it fails
				}
				continue
			}
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			want += info.Size()
		}
	}

	r := New(d, nil, make([]byte, 32))
	last, err := d.GetRestorePoint(last.ID)
	if err != nil {
		t.Fatal(err)
	}
	listing, err := r.ListForDrill(t.Context(), last, "plex", "container")
	if err != nil {
		t.Fatal(err)
	}
	if got := listing.DownloadBytesFor(paths); got != want {
		t.Errorf("planned download = %d bytes, want %d", got, want)
	}
	if err := r.ExtractForDrill(t.Context(), last, "plex", "container", paths, t.TempDir(), t.TempDir()); err != nil {
		t.Fatalf("the drill read a listing that it does not need, or failed: %v", err)
	}
	tamperChecksum(t, d, chain[1].ID, "plex", needed)
	if err := r.ExtractForDrill(t.Context(), last, "plex", "container", paths, t.TempDir(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("drill with a damaged listing = %v, want a checksum mismatch", err)
	}
}

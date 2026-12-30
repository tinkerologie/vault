package runner

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// stagedPlugin writes what the plugin engine stages. config is nil for a plugin
// that has only an installer.
func stagedPlugin(t *testing.T, config map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Invented.tool.plg", []byte("<PLUGIN name=\"Invented.tool\"/>"))
	meta, _ := json.Marshal(engine.PluginMeta{Name: "Invented.tool", PlgFile: "Invented.tool.plg", HasConfig: config != nil})
	write(engine.PluginMetaFile, meta)
	if config == nil {
		return dir
	}
	f, err := os.Create(filepath.Join(dir, "config.tar"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := tar.NewWriter(f)
	for _, name := range slices.Sorted(maps.Keys(config)) {
		// The modes of a FAT drive that Unraid mounts for root only.
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(config[name])), ModTime: time.Unix(1700000000, 0)}
		if strings.HasSuffix(name, "/") {
			hdr.Typeflag, hdr.Mode = tar.TypeDir, 0o700
		}
		if err := w.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, config[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// tarFiles describes the entries of a staged tar.
func tarFiles(t *testing.T, file string) map[string]string {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]string{}
	for r := tar.NewReader(f); ; {
		hdr, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		raw, readErr := io.ReadAll(r)
		if err != nil || readErr != nil {
			t.Fatal(err, readErr)
		}
		out[hdr.Name] = hdr.FileInfo().Mode().String() + " " + hdr.ModTime.UTC().Format(time.DateTime) + " " + string(raw)
	}
}

// A plugin comes back from Proxmox Backup Server as it was staged: installer,
// configuration, and the note whether there was a configuration (#1125).
func TestPBSKeepsAPlugin(t *testing.T) {
	config := map[string]string{"Settings.CFG": "A=\"1\"\n", "sub/": "", "sub/list.txt": "one\ntwo\n", "empty.cfg": ""}
	for name, config := range map[string]map[string]string{"with a configuration": config, "installer only": nil} {
		t.Run(name, func(t *testing.T) {
			f := newPBSFixture(t, pbstest.New(t))
			staged := stagedPlugin(t, config)
			ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "tower-1a2b3c4d-job-1"}, Time: 1798675200}
			b, err := f.client.StartBackup(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			archive := pbsArchiveName("plugin", "Invented.tool")
			stats, err := b.AddArchive(t.Context(), archive, stagedFiles{dir: staged}.tree(func(int64) {}))
			if err != nil {
				t.Fatal(err)
			}
			if err := b.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			rp := db.RestorePointRecord{BackupType: "full", ItemTypes: map[string]string{"Invented.tool": "plugin"}, PBS: &db.PBSSnapshot{
				Version: 1, ServerID: "tower-1a2b3c4d", BackupType: "host", BackupID: ref.ID, BackupTime: ref.Time,
				Items: []db.PBSItem{{Name: "Invented.tool", Type: "plugin", Archive: archive, Size: stats.Size}},
			}}.RestorePoint("Plugins")

			stage := func(paths ...string) string {
				t.Helper()
				dir := t.TempDir()
				if err := f.r.stagePBSItem(withPBSSelection(t.Context(), paths), f.dest, rp, "Invented.tool", dir, 0, 100, restoreProgressReporter{ItemType: "plugin"}, nil); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"Invented.tool.plg", engine.PluginMetaFile} {
					if got, want := readFile(t, filepath.Join(dir, name)), readFile(t, filepath.Join(staged, name)); got != want {
						t.Errorf("%s = %q, want %q", name, got, want)
					}
				}
				return dir
			}
			back := stage()
			listing, err := f.r.ItemContents(t.Context(), f.dest, []db.RestorePoint{rp}, contents.Query{Name: "Invented.tool", Type: "plugin", FromArchives: true})
			if config == nil {
				if _, err := os.Lstat(filepath.Join(back, "config.tar")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("a configuration appeared: %v", err)
				}
				return
			}
			if got, want := tarFiles(t, filepath.Join(back, "config.tar")), tarFiles(t, filepath.Join(staged, "config.tar")); !maps.Equal(got, want) {
				t.Errorf("configuration = %q, want %q", got, want)
			}
			if err != nil || len(listing.Files) != len(config) {
				t.Errorf("listing = %+v, %v", listing.Files, err)
			}
			if got := tarFiles(t, filepath.Join(stage("sub/list.txt"), "config.tar")); got["sub/list.txt"] == "" || got["Settings.CFG"] != "" {
				t.Errorf("one picked file staged %q", got)
			}
		})
	}
}

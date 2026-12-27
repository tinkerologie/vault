package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// cutAfter replaces the stored archive of a step whose name starts with prefix by
// one that ends after the named entry, without the end marker, in the same
// compression and encryption. An empty name keeps every entry.
func (x *incompleteFixture) cutAfter(rp db.RestorePoint, prefix, entry string) {
	x.t.Helper()
	paths, err := filepath.Glob(filepath.Join(x.storage, rp.StoragePath, x.name, prefix+"*.tar*"))
	if err != nil {
		x.t.Fatal(err)
	}
	for _, path := range paths {
		if strings.Contains(path, engine.IndexSuffix) || strings.Contains(path, engine.ListingSuffix) {
			continue
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			x.t.Fatal(err)
		}
		var body io.Reader = bytes.NewReader(stored)
		encrypted := strings.HasSuffix(path, ".age")
		if encrypted {
			if body, err = crypto.DecryptReader(incompletePassphrase, body); err != nil {
				x.t.Fatal(err)
			}
		}
		plain, done, err := engine.DecompressingReader(body)
		if err != nil {
			x.t.Fatal(err)
		}
		var cut bytes.Buffer
		tr, tw := tar.NewReader(plain), tar.NewWriter(&cut)
		for found := false; !found; {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) && entry == "" {
				break
			}
			if err != nil {
				x.t.Fatalf("%s has no %s: %v", path, entry, err)
			}
			if err := tw.WriteHeader(hdr); err != nil {
				x.t.Fatal(err)
			}
			if _, err := io.Copy(tw, tr); err != nil {
				x.t.Fatal(err)
			}
			found = entry != "" && hdr.Name == entry
		}
		_ = done()
		if err := tw.Flush(); err != nil { // no Close: that writes the end marker
			x.t.Fatal(err)
		}
		out := cut.Bytes()
		switch name := strings.TrimSuffix(path, ".age"); {
		case strings.HasSuffix(name, ".gz"):
			out = []byte(gzipString(string(out)))
		case strings.HasSuffix(name, ".zst"):
			enc, err := zstd.NewWriter(nil)
			if err != nil {
				x.t.Fatal(err)
			}
			out = enc.EncodeAll(out, nil)
		}
		if encrypted {
			sealed, err := crypto.EncryptReader(incompletePassphrase, bytes.NewReader(out))
			if err != nil {
				x.t.Fatal(err)
			}
			if out, err = io.ReadAll(sealed); err != nil {
				x.t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, out, 0o600); err != nil {
			x.t.Fatal(err)
		}
		return
	}
	x.t.Fatalf("restore point %d holds no %s: %v", rp.ID, prefix, paths)
}

func gzipString(plain string) string {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = io.WriteString(w, plain)
	_ = w.Close()
	return buf.String()
}

// refusedCut checks that a restore failed because the archive is cut off.
func refusedCut(t *testing.T, err error, archive string) {
	t.Helper()
	if err == nil {
		t.Fatal("the restore from an archive that is cut off reported success")
	}
	if !strings.Contains(err.Error(), "cut off") || !strings.Contains(err.Error(), archive) {
		t.Errorf("error %q does not say that %s is cut off", err, archive)
	}
}

// Without a checksum, only the missing end marker shows that a later archive lost
// its last file. The older copy must not pass for the restored one (#1086).
func TestFolderRestoreRefusesACutOffArchive(t *testing.T) {
	for _, f := range []incompleteFormat{{false, "none", "none"}, {false, "gzip", "none"}, {false, "zstd", "none"}, {false, "zstd", "age"}} {
		t.Run(f.String(), func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "docs")
			writeOld(t, filepath.Join(src, "a.db"), "old")
			writeOld(t, filepath.Join(src, "b.txt"), "old")
			x := newIncompleteFixture(t, f, "docs", "folder", map[string]any{"path": src})
			x.backup("full")
			// The zeros that end the last file before the cut are no end marker.
			for name, content := range map[string]string{"a.db": "new" + strings.Repeat("\x00", 4096), "b.txt": "new"} {
				if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			inc := x.backup("incremental")
			passphrase := ""
			if f.encryption == "age" {
				passphrase = incompletePassphrase
			}
			dest, err := x.restore(inc, passphrase)
			if err != nil {
				t.Fatalf("the whole backup: %v", err)
			}
			assertFileContents(t, dest, "b.txt", "new")

			x.cutAfter(inc, "data", "a.db")
			_, err = x.restore(inc, passphrase)
			refusedCut(t, err, "data.tar")
			if f.encryption == "age" {
				return // slow, and only the names differ
			}
			_, err = x.restore(inc, passphrase, "b.txt")
			refusedCut(t, err, "data.tar")
		})
	}
}

// A container's volumes are put together before the container is touched, so a
// chain with a cut-off archive leaves it running.
func TestContainerRestoreRefusesACutOffArchive(t *testing.T) {
	for _, f := range []incompleteFormat{{false, "none", "none"}, {false, "zstd", "none"}} {
		t.Run(f.String(), func(t *testing.T) {
			c := newContainerChain(t, f)
			config := volumePrefix(c.config)
			for _, step := range []db.RestorePoint{c.inc, c.full} {
				c.cutAfter(step, config, "")
				_, err := c.restore(c.inc, "")
				refusedCut(t, err, config)
				if changes := c.docker.taken(); len(changes) > 0 {
					t.Errorf("the refused restore changed Docker: %v", changes)
				}
			}
			_, err := c.restore(c.full, "")
			refusedCut(t, err, config)
			c.docker.taken()
		})
	}
}

// A plugin can have no configuration (#1025), so its absence refuses a restore only
// when something of the backup shows that there was one (#1086).
func TestPluginRestoreRefusesALostConfiguration(t *testing.T) {
	list := `{"version":1,"files":[{"path":"a.cfg","size":1}]}`
	for _, tc := range []struct {
		name    string
		files   map[string]string
		refused bool
	}{
		{"recorded in the details", map[string]string{"plugin_meta.json": `{"name":"x","has_config":true}`}, true},
		{"an index", map[string]string{"plugin_meta.json": `{"name":"x"}`, "config.tar.gz" + engine.IndexSuffix: list}, true},
		{"a listing", map[string]string{"config.tar.zst" + engine.ListingSuffix: list}, true},
		{"an encrypted listing", map[string]string{"config.tar" + engine.ListingSuffix + ".age": "sealed"}, true},
		{"recorded that there was none", map[string]string{"plugin_meta.json": `{"name":"x","has_config":false}`}, false},
		{"an earlier release", map[string]string{"plugin_meta.json": `{"name":"x","plg_file":"x.plg","config_dir":"/boot/config/plugins/x"}`}, false},
		{"details that cannot be read", map[string]string{"plugin_meta.json": `{`}, false},
		{"no details", nil, false},
		{"whole", map[string]string{"plugin_meta.json": `{"name":"x","has_config":true}`, "config.tar.gz": "c"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newIncompleteFixture(t, incompleteFormat{false, "none", "none"}, "x", "plugin", nil)
			files := map[string]string{"x.plg": "p"}
			for name, content := range tc.files {
				files[name] = content
			}
			full := x.store("full", 0, false, files)
			if tc.refused {
				dest, err := x.restore(full, incompletePassphrase)
				x.refused(dest, err, "the backup is incomplete", fmt.Sprintf("restore point %d", full.ID), "config.tar")
				return
			}
			// The restore itself needs an Unraid host.
			if _, err := x.r.checkStoredFiles(t.Context(), []db.RestorePoint{full}, "x", "plugin", "", nil); err != nil {
				t.Fatalf("a restorable backup was refused: %v", err)
			}
		})
	}
}

// Before 2026.09.01 an archive had the position of its mount as its name. When
// that step has no volumes.json, its config.json still says which volume that is
// (#1086).
func TestContainerChainWithoutTheFirstVolumeMap(t *testing.T) {
	config, data := "/mnt/user/appdata/app/config", "/mnt/user/appdata/app/data"
	docker := &restoreDocker{mounts: map[string]string{"/config": config, "/data": data}}
	srv := httptest.NewServer(docker)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	inspect := func(sources ...string) string {
		var mounts []map[string]string
		var binds []string
		for _, s := range sources {
			mounts = append(mounts, map[string]string{"Type": "bind", "Source": s, "Destination": "/" + filepath.Base(s)})
			binds = append(binds, s+":/"+filepath.Base(s))
		}
		raw, _ := json.Marshal(map[string]any{"Name": "/app", "Config": map[string]string{"Image": "fake/app:latest"},
			"HostConfig": map[string]any{"Binds": binds}, "Mounts": mounts})
		return string(raw)
	}
	tarOf := func(files map[string]string) string { return string(tarArchive(t, files)) }
	volumes := func(archive string, index int) string {
		return fmt.Sprintf(`[{"index":%d,"source":%q,"destination":"/config","backed_up":true,"archive":%q},
			{"index":%d,"source":%q,"destination":"/data","backed_up":false,"skip_reason":%q}]`, index, config, archive, 1-index, data, engine.SkipReasonUnchanged)
	}
	base := tarOf(map[string]string{"base.txt": "old", "both.txt": "old"})
	added, library := tarOf(map[string]string{"added.txt": "new", "both.txt": "new"}), tarOf(map[string]string{"library.txt": "old"})
	stable := volumePrefix(config) + ".tar"
	for _, tc := range []struct {
		name    string
		full    string // its config.json
		archive string // of the later step
		index   int
		refused bool
	}{
		{"by position in both", inspect(config, data), "volume_0.tar", 0, false},
		{"then by source", inspect(config, data), stable, 0, false},
		{"the mounts changed places", inspect(config, data), "volume_1.tar", 1, false},
		{"no config.json", "", "volume_0.tar", 0, true},
		{"a config.json without that mount", inspect(config), "volume_0.tar", 0, true},
	} {
		// The second time the later step lost its volumes.json too (#1088).
		for _, mapped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, a later map=%v", tc.name, mapped), func(t *testing.T) {
				x := newIncompleteFixture(t, incompleteFormat{false, "none", "none"}, "app", "container", nil)
				files := map[string]string{"image.tar": "i", "volume_0.tar": base, "volume_1.tar": library}
				if tc.full != "" {
					files["config.json"] = tc.full
				}
				full := x.store("full", 0, false, files)
				latest := inspect(config, data)
				if tc.index == 1 {
					latest = inspect(data, config)
				}
				later := map[string]string{"config.json": latest, tc.archive: added}
				if mapped {
					later["volumes.json"] = volumes(tc.archive, tc.index)
				}
				inc := x.store("incremental", full.ID, false, later)
				docker.taken()
				dest, err := x.restore(inc, "")
				if tc.refused {
					x.refused(dest, err, "volume_", "step 1", "volumes.json")
					if changes := docker.taken(); len(changes) > 0 {
						t.Errorf("the refused restore changed Docker: %v", changes)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for name, want := range map[string]string{"config/base.txt": "old", "config/both.txt": "new", "config/added.txt": "new", "data/library.txt": "old"} {
					got, err := os.ReadFile(filepath.Join(dest, name))
					if err != nil || string(got) != want {
						t.Errorf("%s = %q (%v), want %q", name, got, err, want)
					}
				}
			})
		}
	}
}

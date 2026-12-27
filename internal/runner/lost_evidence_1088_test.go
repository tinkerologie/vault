package runner

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

const (
	evidenceConfig = "/mnt/user/appdata/app/config"
	evidenceData   = "/mnt/user/appdata/app/data"
)

// evidenceDocker serves the container that the hand-made backups are of.
func evidenceDocker(t *testing.T) *restoreDocker {
	t.Helper()
	docker := &restoreDocker{mounts: map[string]string{"/config": evidenceConfig, "/data": evidenceData}}
	srv := httptest.NewServer(docker)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	return docker
}

// evidenceInspect is a config.json with the sources mounted at their base names.
func evidenceInspect(sources ...string) string {
	mounts, binds := []map[string]string{}, []string{}
	for _, s := range sources {
		mounts = append(mounts, map[string]string{"Type": "bind", "Source": s, "Destination": "/" + filepath.Base(s)})
		binds = append(binds, s+":/"+filepath.Base(s))
	}
	raw, _ := json.Marshal(map[string]any{"Name": "/app", "Config": map[string]string{"Image": "fake/app:latest"},
		"HostConfig": map[string]any{"Binds": binds}, "Mounts": mounts})
	return string(raw)
}

func evidenceTar(t *testing.T, name string) string {
	return string(tarArchive(t, map[string]string{name: name}))
}

// evidenceMap is a volumes.json. Each entry is the rest of the entry of /config
// and then of /data.
func evidenceMap(config, data string) string {
	return fmt.Sprintf(`[{"index":0,"source":%q,"destination":"/config",%s},{"index":1,"source":%q,"destination":"/data",%s}]`,
		evidenceConfig, config, evidenceData, data)
}

const (
	evidenceUnchanged = `"backed_up":false,"skip_reason":"` + engine.SkipReasonUnchanged + `"`
	evidenceNameless  = `"backed_up":true`
)

func evidenceStored(archive string) string {
	return fmt.Sprintf(`"backed_up":true,"archive":%q`, archive)
}

// A list that does not match its checksum proves nothing: the lost archive it is
// about counts as needed (#1088).
func TestDamagedListDoesNotExcuseALostArchive(t *testing.T) {
	src := filepath.Join(t.TempDir(), "docs")
	writeOld(t, filepath.Join(src, "base.txt"), "base")
	x := newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "docs", "folder", map[string]any{"path": src})
	full := x.backup("full")
	if err := os.WriteFile(filepath.Join(src, "added.txt"), []byte("added"), 0o644); err != nil {
		t.Fatal(err)
	}
	inc := x.backup("incremental")
	list := filepath.Join(x.storage, full.StoragePath, "docs", "data.tar"+engine.IndexSuffix)
	// What follows the list is part of the file, although no reader needs it.
	for name, content := range map[string]string{"other files": `{"version":1,"files":[]}`, "and more after it": `{"version":1,"files":[]}` + strings.Repeat(" ", 1<<20)} {
		if err := os.WriteFile(list, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		putBack := x.lose(full, "data.tar")
		dest, err := x.restore(inc, "")
		if err == nil {
			t.Errorf("%s: restored without base.txt and reported success", name)
		} else {
			x.refused(dest, err, "docs", fmt.Sprintf("restore point %d", full.ID), "data.tar")
		}
		putBack()
	}
}

// volumes.json says that the volume was stored, without the name of the archive.
// That is not a volume which no step ever held (#1088).
func TestContainerRestoreRefusesALostArchiveWithoutAName(t *testing.T) {
	docker := evidenceDocker(t)
	for _, checksums := range []bool{true, false} {
		x := newIncompleteFixture(t, incompleteFormat{checksums, "none", "none"}, "app", "container", nil)
		full := x.store("full", 0, checksums, map[string]string{
			"config.json": evidenceInspect(evidenceConfig, evidenceData), "image.tar": evidenceTar(t, "layer"),
			"volume_0.tar": evidenceTar(t, "base.txt"), "volume_1.tar": evidenceTar(t, "library.txt"),
			"volumes.json": evidenceMap(evidenceNameless, evidenceNameless),
		})
		inc := x.store("incremental", full.ID, checksums, map[string]string{
			"config.json": evidenceInspect(evidenceConfig, evidenceData), "volume_0.tar": evidenceTar(t, "added.txt"),
			"volumes.json": evidenceMap(evidenceNameless, evidenceUnchanged),
		})
		x.lose(full, "volume_1.tar")
		for _, rp := range []db.RestorePoint{full, inc} {
			dest, err := x.restore(rp, "")
			x.refused(dest, err, "/data", "volume_1.tar", fmt.Sprintf("restore point %d", full.ID))
			if changes := docker.taken(); len(changes) > 0 {
				t.Errorf("the refused restore changed Docker: %v", changes)
			}
		}
		if dest, err := x.restore(inc, "", "/config/base.txt"); err != nil || !hasFile(dest, "base.txt") {
			t.Errorf("a file of the other volume: %v", err)
		}
		docker.taken()
	}
}

// Without its volumes.json, a step still shows what it lost: in an older step's
// volumes.json, in the lists beside its archives, or in a later step that calls a
// volume unchanged (#1088).
func TestContainerRestoreWithoutAVolumeMap(t *testing.T) {
	docker := evidenceDocker(t)
	both, stableConfig, stableData := evidenceInspect(evidenceConfig, evidenceData), volumePrefix(evidenceConfig)+".tar", volumePrefix(evidenceData)+".tar"
	image, base, added, library := evidenceTar(t, "layer"), evidenceTar(t, "base.txt"), evidenceTar(t, "added.txt"), evidenceTar(t, "library.txt")
	list := `{"version":1,"files":[{"path":"added.txt","size":9},{"path":"library.txt","size":11}]}`
	full := map[string]string{"config.json": both, "image.tar": image, stableConfig: base, stableData: library,
		"volumes.json": evidenceMap(evidenceStored(stableConfig), evidenceStored(stableData))}
	mapped := map[string]string{"config.json": both, stableConfig: added, "volumes.json": evidenceMap(evidenceStored(stableConfig), evidenceUnchanged)}
	without := func(files map[string]string, names ...string) map[string]string {
		out := map[string]string{}
		for name, content := range files {
			out[name] = content
		}
		for _, name := range names {
			delete(out, name)
		}
		return out
	}
	plus := func(files map[string]string, name, content string) map[string]string {
		out := without(files)
		out[name] = content
		return out
	}
	for _, tc := range []struct {
		name    string
		steps   []map[string]string
		pick    []string
		refused []string // nil when the restore works
		want    []string
	}{
		{"the last step's map and archive", []map[string]string{full, without(mapped, "volumes.json", stableConfig)}, nil, []string{"volumes.json", "restore point 2"}, nil},
		{"the last step's map", []map[string]string{full, without(mapped, "volumes.json")}, nil, []string{"volumes.json", "restore point 2"}, nil},
		{"a step between", []map[string]string{full, without(mapped, "volumes.json", stableConfig), mapped}, nil, []string{"volumes.json", "restore point 2"}, nil},
		{"a full backup's list without its archive", []map[string]string{plus(without(full, "volumes.json", stableData), stableData+engine.IndexSuffix, list)}, nil, []string{stableData, "/data", "restore point 1"}, nil},
		{"the same by position", []map[string]string{plus(map[string]string{"config.json": both, "image.tar": image, "volume_0.tar": base}, "volume_1.tar.gz"+engine.ListingSuffix, list)}, nil, []string{"volume_1.tar.gz", "/data", "restore point 1"}, nil},
		{"the same, another volume picked", []map[string]string{plus(without(full, "volumes.json", stableData), stableData+engine.IndexSuffix, list)}, []string{"/config/base.txt"}, nil, []string{"base.txt"}},
		{"unchanged later, and nowhere", []map[string]string{without(full, "volumes.json", stableData), mapped}, nil, []string{"/data", "restore point 1"}, nil},
		{"unchanged later, no config.json either", []map[string]string{without(full, "volumes.json", stableData, "config.json"), mapped}, nil, []string{"/data", "restore point 1"}, nil},

		// Whole backups.
		{"a full backup that could not write it", []map[string]string{without(full, "volumes.json")}, nil, nil, []string{"base.txt", "library.txt"}},
		{"nor any later one", []map[string]string{without(full, "volumes.json"), without(mapped, "volumes.json")}, nil, nil, []string{"base.txt", "added.txt", "library.txt"}},
		{"only the first could not", []map[string]string{without(full, "volumes.json"), mapped}, nil, nil, []string{"base.txt", "added.txt", "library.txt"}},
		{"a mount that Vault never backs up", []map[string]string{full, {"config.json": `{"Name":"/app","Config":{"Image":"fake/app:latest"},"Mounts":[{"Type":"tmpfs","Destination":"/tmp"},{"Type":"bind","Destination":"/gone"}]}`, "image.tar": image}}, nil, nil, nil},
		{"a container without mounts", []map[string]string{{"config.json": evidenceInspect(), "image.tar": image}}, nil, nil, nil},
		{"mounts that were removed later", []map[string]string{full, {"config.json": evidenceInspect(), "image.tar": image}}, nil, nil, nil},
		{"a mount added later, wrongly called unchanged", []map[string]string{{"config.json": evidenceInspect(evidenceConfig), "image.tar": image, stableConfig: base}, mapped}, nil, nil, []string{"base.txt", "added.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newIncompleteFixture(t, incompleteFormat{false, "none", "none"}, "app", "container", nil)
			var last db.RestorePoint
			for i, files := range tc.steps {
				kind := "incremental"
				if i == 0 {
					kind = "full"
				}
				last = x.store(kind, last.ID, false, files)
			}
			docker.taken()
			dest, err := x.restore(last, "", tc.pick...)
			if tc.refused != nil {
				x.refused(dest, err, tc.refused...)
				if changes := docker.taken(); len(changes) > 0 {
					t.Errorf("the refused restore changed Docker: %v", changes)
				}
				return
			}
			if err != nil {
				t.Fatalf("a whole backup did not restore: %v", err)
			}
			for _, name := range tc.want {
				if !hasFile(dest, name) {
					t.Errorf("%s was not restored", name)
				}
			}
		})
	}
}

// The checksums list every file that a backup stored. When volumes.json is not one
// of them it was never written, and nothing is lost.
func TestChecksumsShowThatAVolumeMapWasNeverWritten(t *testing.T) {
	evidenceDocker(t)
	x := newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "app", "container", nil)
	both, stable := evidenceInspect(evidenceConfig, evidenceData), volumePrefix(evidenceConfig)+".tar"
	full := x.store("full", 0, true, map[string]string{"config.json": both, "image.tar": evidenceTar(t, "layer"),
		stable: evidenceTar(t, "base.txt"), volumePrefix(evidenceData) + ".tar": evidenceTar(t, "library.txt"),
		"volumes.json": evidenceMap(evidenceStored(stable), evidenceStored(volumePrefix(evidenceData)+".tar"))})
	inc := x.store("incremental", full.ID, true, map[string]string{"config.json": both, stable: evidenceTar(t, "added.txt")})
	dest, err := x.restore(inc, "")
	if err != nil {
		t.Fatalf("a whole backup did not restore: %v", err)
	}
	for _, name := range []string{"base.txt", "added.txt", "library.txt"} {
		if !hasFile(dest, name) {
			t.Errorf("%s was not restored", name)
		}
	}
	x.lose(inc, stable)
	dest, err = x.restore(inc, "")
	x.refused(dest, err, stable, fmt.Sprintf("restore point %d", inc.ID))
}

// movedMount is a chain of a container whose folder was mounted at /config and
// then, unchanged, at /data.
func movedMount(t *testing.T) (x *incompleteFixture, inc db.RestorePoint) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "config")
	writeOld(t, filepath.Join(src, "base.db"), "base")
	docker := evidenceDocker(t)
	docker.created, docker.mounts = time.Now().Add(-72*time.Hour), map[string]string{"/config": src}
	x = newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "app", "container", map[string]any{"no_stop": true, "appdata_only": false})
	x.backup("full")
	docker.mu.Lock()
	docker.mounts = map[string]string{"/data": src}
	docker.mu.Unlock()
	if err := os.WriteFile(filepath.Join(src, "new.db"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	return x, x.backup("incremental")
}

// A drill finds a volume by its source, as a restore does, so it also works after
// the volume's path in the container has changed (#1088).
func TestDrillAfterAMountMoved(t *testing.T) {
	x, inc := movedMount(t)
	for _, tc := range []struct{ pick, file string }{{"/data/new.db", "new.db"}, {"/data/base.db", "base.db"}} {
		listing, err := x.r.ListForDrill(t.Context(), inc, "app", "container")
		if err != nil {
			t.Fatal(err)
		}
		dest := t.TempDir()
		if err := x.r.ExtractForDrill(t.Context(), inc, "app", "container", []string{tc.pick}, dest, t.TempDir()); err != nil {
			t.Errorf("drill of %s: %v", tc.pick, err)
		} else if !hasFile(dest, tc.file) {
			t.Errorf("the drill did not restore %s", tc.pick)
		}
		if some, all := listing.DownloadBytesFor([]string{tc.pick}), listing.DownloadBytesFor(nil); some != all {
			t.Errorf("the drill of %s expects to download %d bytes of %d, but reads both archives", tc.pick, some, all)
		}
	}
	for name, ctx := range map[string]func() (string, error){
		"restore": func() (string, error) { return x.restore(inc, "") },
		"whole drill": func() (string, error) {
			dest := t.TempDir()
			return dest, x.r.restoreItemChain(engine.WithIsolatedDrill(t.Context()), inc, "app", "container", dest, "", nil, false, restoreProgressReporter{})
		},
	} {
		if dest, err := ctx(); err != nil || !hasFile(dest, "new.db") || !hasFile(dest, "base.db") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An isolated drill does without an archive that a restore does without, and still
// fails without one that it needs (#1088).
func TestDrillWithoutAnUnneededArchive(t *testing.T) {
	c := newContainerChain(t, incompleteFormat{true, "none", "none"})
	if err := os.WriteFile(filepath.Join(c.config, "base.txt"), []byte("base2"), 0o644); err != nil {
		t.Fatal(err)
	}
	last := c.backup("incremental")
	c.docker.taken()
	drill := func(rp db.RestorePoint) (string, error) {
		dest := t.TempDir()
		return dest, c.r.restoreItemChain(engine.WithIsolatedDrill(t.Context()), rp, "app", "container", dest, "", nil, false, restoreProgressReporter{})
	}
	putBack := c.lose(c.full, volumePrefix(c.config))
	c.restored(last, nil, "base.txt", "added.txt", "library.txt")
	if dest, err := drill(last); err != nil {
		t.Errorf("the drill failed for an archive that it does not need: %v", err)
	} else {
		assertFileContents(t, dest, "config/base.txt", "base2")
	}
	if _, err := drill(c.inc); err == nil {
		t.Error("the drill passed without an archive that it needs")
	}
	putBack()
	c.lose(c.full, volumePrefix(c.data))
	if _, err := drill(last); err == nil {
		t.Error("the drill passed without the archive of an unchanged volume")
	}
	if changes := c.docker.taken(); len(changes) > 0 {
		t.Errorf("a drill changed Docker: %v", changes)
	}
}

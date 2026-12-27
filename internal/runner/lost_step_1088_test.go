package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// loseStep deletes all that a step stores of the item, with its folder. The
// returned function puts it back.
func (x *incompleteFixture) loseStep(rp db.RestorePoint) func() {
	x.t.Helper()
	from, to := filepath.Join(x.storage, rp.StoragePath, x.name), filepath.Join(x.t.TempDir(), "lost")
	if err := os.Rename(from, to); err != nil {
		x.t.Fatal(err)
	}
	return func() {
		if err := os.Rename(to, from); err != nil {
			x.t.Fatal(err)
		}
	}
}

// A folder step that lost everything is found before the step below it is written,
// and refuses only a restore that can need it (#1088).
func TestFolderRestoreRefusesALostStep(t *testing.T) {
	for _, verify := range []bool{true, false} {
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "docs")
			writeOld(t, filepath.Join(src, "base.txt"), "base")
			x := newIncompleteFixture(t, incompleteFormat{verify, "none", "none"}, "docs", "folder", map[string]any{"path": src})
			steps := []db.RestorePoint{x.backup("full")}
			for _, name := range []string{"middle.txt", "last.txt"} {
				if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0o644); err != nil {
					t.Fatal(err)
				}
				steps = append(steps, x.backup("incremental"))
				// The next run can start in the same second, and would store it again.
				old := time.Now().Add(-48 * time.Hour)
				if err := os.Chtimes(filepath.Join(src, name), old, old); err != nil {
					t.Fatal(err)
				}
			}
			for _, tc := range []struct {
				lost    int
				pick    []string
				refused bool
			}{
				{0, nil, true},
				{1, nil, true},
				{2, nil, true},
				{0, []string{"base.txt"}, true},
				{0, []string{"last.txt"}, false},
				{1, []string{"base.txt"}, true}, // the lost step can have had a newer one
				{1, []string{"middle.txt"}, true},
				{1, []string{"last.txt"}, false},
				{2, []string{"base.txt"}, true},
				{2, []string{"last.txt"}, true},
			} {
				t.Run(fmt.Sprintf("step %d, picked %v", tc.lost, tc.pick), func(t *testing.T) {
					x.t = t
					defer x.loseStep(steps[tc.lost])()
					dest, err := x.restore(steps[2], "", tc.pick...)
					if tc.refused {
						x.refused(dest, err, "the backup is incomplete", "docs", fmt.Sprintf("restore point %d", steps[tc.lost].ID))
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					for _, name := range []string{"base.txt", "middle.txt", "last.txt"} {
						if got := hasFile(dest, name); got != slices.Contains(tc.pick, name) {
							t.Errorf("%s restored: %v", name, got)
						}
					}
				})
			}
		})
	}
}

// The same step for the other item types, where the checksums say what it had.
func TestRestoreRefusesALostStepOfOtherItems(t *testing.T) {
	config, data := volumePrefix(evidenceConfig)+".tar", volumePrefix(evidenceData)+".tar"
	inspect := evidenceInspect(evidenceConfig, evidenceData)
	for _, tc := range []struct {
		name, itemType string
		full, mid, inc map[string]string
		refused        []string // nil when the restore does without the step
	}{
		{name: "plugin", itemType: "plugin", full: map[string]string{"x.plg": "p", "config.tar": "c"}, mid: map[string]string{"x.plg": "p", "config.tar": "c"}, inc: map[string]string{"x.plg": "p", "config.tar": "c"},
			refused: []string{"x.plg", "config.tar"}},
		{name: "ZFS", itemType: "zfs", full: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"}, mid: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"}, inc: map[string]string{"send.zfs": "s", "zfs_meta.json": "{}"},
			refused: []string{"send.zfs", "zfs_meta.json"}},
		{name: "VM", itemType: "vm", full: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"}, mid: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"}, inc: map[string]string{"vdisk0.qcow2": "d", "vm_meta.json": "{}"},
			refused: []string{"vdisk0.qcow2"}},
		{name: "container", itemType: "container",
			full:    map[string]string{"config.json": inspect, "image.tar": "i", config: "c", data: "d", "volumes.json": evidenceMap(evidenceStored(config), evidenceStored(data))},
			mid:     map[string]string{"config.json": inspect, config: "c", "volumes.json": evidenceMap(evidenceStored(config), evidenceUnchanged)},
			inc:     map[string]string{"config.json": inspect, config: "c", "volumes.json": evidenceMap(evidenceStored(config), evidenceUnchanged)},
			refused: []string{config, "volumes.json"}},
		{name: "container step that stored no volume", itemType: "container",
			full: map[string]string{"config.json": inspect, "image.tar": "i", config: "c", data: "d", "volumes.json": evidenceMap(evidenceStored(config), evidenceStored(data))},
			mid:  map[string]string{"config.json": inspect, "image.tar": "i", "volumes.json": evidenceMap(evidenceUnchanged, evidenceUnchanged)},
			inc:  map[string]string{"config.json": inspect, "image.tar": "i", config: "c", "volumes.json": evidenceMap(evidenceStored(config), evidenceUnchanged)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newIncompleteFixture(t, incompleteFormat{true, "none", "none"}, "x", tc.itemType, nil)
			full := x.store("full", 0, true, tc.full)
			mid := x.store("incremental", full.ID, true, tc.mid)
			inc := x.store("incremental", mid.ID, true, tc.inc)
			x.loseStep(mid)
			if tc.refused == nil {
				if _, err := x.r.checkStoredFiles(t.Context(), []db.RestorePoint{full, mid, inc}, "x", tc.itemType, "", nil); err != nil {
					t.Fatalf("a restorable backup was refused: %v", err)
				}
				return
			}
			dest, err := x.restore(inc, "")
			if !errors.Is(err, errIncompleteBackup) {
				t.Fatalf("error = %v", err)
			}
			x.refused(dest, err, append(tc.refused, fmt.Sprintf("restore point %d", mid.ID))...)
		})
	}
}

// A restore of a few files reads only the volumes that they are in. What is wrong
// with another one's archive, or its size, does not matter (#1088, user story 7).
func TestPartialContainerRestoreLeavesOtherVolumesAlone(t *testing.T) {
	for _, f := range []incompleteFormat{{false, "none", "none"}, {false, "zstd", "none"}, {true, "gzip", "none"}} {
		t.Run(f.String(), func(t *testing.T) {
			c := newContainerChain(t, f)
			data := volumePrefix(c.data)
			if f.verify {
				path := storedArchive(t, c.incompleteFixture, c.full, data)
				if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				c.cutAfter(c.full, data, "library.txt")
			}
			for _, rp := range []db.RestorePoint{c.full, c.inc} {
				if _, err := c.restore(rp, "", "/data/library.txt"); err == nil {
					t.Errorf("restore point %d: a file of the damaged archive was restored", rp.ID)
				}
				if _, err := c.restore(rp, ""); err == nil {
					t.Errorf("restore point %d: the whole container was restored", rp.ID)
				}
				c.docker.taken()
				dest, err := c.restore(rp, "", "/config/base.txt")
				if err != nil {
					t.Errorf("restore point %d: a file of another volume: %v", rp.ID, err)
					continue
				}
				if !hasFile(dest, "base.txt") || hasFile(dest, "library.txt") {
					t.Errorf("restore point %d restored %v", rp.ID, restoredFiles(t, dest))
				}
				// The rest of an ordinary restore stays: the image, and the container itself.
				changes := strings.Join(c.docker.taken(), "\n")
				for _, want := range []string{"/images/load", "/containers/create"} {
					if !strings.Contains(changes, want) {
						t.Errorf("restore point %d: no %s in %q", rp.ID, want, changes)
					}
				}
			}
		})
	}
}

func storedArchive(t *testing.T, x *incompleteFixture, rp db.RestorePoint, prefix string) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(x.storage, rp.StoragePath, x.name, prefix+".tar*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if !strings.Contains(path, engine.IndexSuffix) && !strings.Contains(path, engine.ListingSuffix) {
			return path
		}
	}
	t.Fatalf("no archive %s: %v", prefix, paths)
	return ""
}

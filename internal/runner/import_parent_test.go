package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
)

// manifestKeys202612 are the keys that writeManifest of v2026.12.00 wrote.
var manifestKeys202612 = []string{
	"version", "job_name", "job_id", "run_id", "backup_type", "backup_type_chain", "encryption", "compression",
	"retention_count", "retention_days", "container_mode", "vm_mode", "notify_on", "verify_backup", "items",
	"items_done", "items_failed", "size_bytes", "verified", "timestamp", "created_at", "checksums", "item_manifests",
}

var oldChainPaths = []string{"old/2026-04-01_020000", "old/2026-04-02_020000", "old/2026-04-03_020000"}

// oldChain is a chain of three real backups with the manifests of v2026.12.00,
// on a Destination that a fresh Vault can import.
type oldChain struct {
	t      *testing.T
	r      *Runner
	d      *db.DB
	dir    string
	destID int64
}

func newOldChain(t *testing.T, chain string, dedup bool) *oldChain {
	t.Helper()
	dir, source := t.TempDir(), t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(r *Runner, d *db.DB) int64 {
		t.Helper()
		r.serverKey = testServerKey()
		cfg, _ := json.Marshal(map[string]string{"path": dir})
		id, err := d.CreateStorageDestination(db.StorageDestination{Name: "nas", Type: "local", Config: string(cfg), DedupEnabled: dedup})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	before, d := newTestRunner(t)
	jobID, err := d.CreateJob(db.Job{Name: "old", StorageDestID: connect(before, d), BackupTypeChain: chain, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": source})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "src", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	write("kept.txt", "kept")
	write("changed.txt", "v1")
	write("deleted.txt", "gone at step 3")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(source, "kept.txt"), past, past); err != nil {
		t.Fatal(err)
	}
	before.RunJob(jobID)
	write("changed.txt", "version 2")
	write("added.txt", "added at step 2")
	if err := os.Chtimes(filepath.Join(source, "added.txt"), past, past); err != nil {
		t.Fatal(err)
	}
	before.RunJob(jobID)
	write("changed.txt", "the third version")
	if err := os.Remove(filepath.Join(source, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	before.RunJob(jobID)

	points, err := d.ListRestorePoints(jobID)
	if err != nil || len(points) != 3 {
		t.Fatalf("restore points = %+v, %v", points, err)
	}
	slices.SortFunc(points, func(a, b db.RestorePoint) int { return int(a.ID - b.ID) })
	for i, p := range points {
		if err := os.Rename(filepath.Join(dir, p.StoragePath), filepath.Join(dir, oldChainPaths[i])); err != nil {
			t.Fatal(err)
		}
	}

	r, fresh := newTestRunner(t)
	c := &oldChain{t: t, r: r, d: fresh, dir: dir}
	c.destID = connect(r, fresh)
	if !dedup {
		for i, p := range oldChainPaths {
			c.editManifest(p, func(m map[string]any) {
				for k := range m {
					if !slices.Contains(manifestKeys202612, k) {
						delete(m, k)
					}
				}
				m["version"] = 2
				m["timestamp"] = filepath.Base(p)
				m["created_at"] = fmt.Sprintf("2026-04-0%dT02:00:05Z", i+1)
			})
		}
	}
	return c
}

func (c *oldChain) manifest(p string) string { return filepath.Join(c.dir, p, "manifest.json") }

func (c *oldChain) editManifest(p string, edit func(map[string]any)) {
	c.t.Helper()
	body, err := os.ReadFile(c.manifest(p))
	if err != nil {
		c.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		c.t.Fatal(err)
	}
	edit(m)
	body, _ = json.Marshal(m)
	c.writeManifest(p, body)
}

func (c *oldChain) writeManifest(p string, body []byte) {
	c.t.Helper()
	if err := os.WriteFile(c.manifest(p), body, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// importAll scans, as the Import dialog does, and imports all but skip.
func (c *oldChain) importAll(pass string, skip ...string) {
	c.t.Helper()
	dest, err := c.d.GetStorageDestination(c.destID)
	if err != nil {
		c.t.Fatal(err)
	}
	scanned, err := c.r.ScanStorageManifests(dest, pass)
	if err != nil {
		c.t.Fatal(err)
	}
	scanned = slices.DeleteFunc(scanned, func(m map[string]any) bool { return slices.Contains(skip, m["storage_path"].(string)) })
	if _, err := c.r.ImportBackups(c.destID, scanned, pass); err != nil {
		c.t.Fatal(err)
	}
}

// parents returns the parent's storage path of each imported point.
func (c *oldChain) parents() (points map[string]db.RestorePoint, parents map[string]string) {
	c.t.Helper()
	job, err := c.d.GetJobByName("old")
	if err != nil {
		c.t.Fatal(err)
	}
	rows, err := c.d.ListRestorePoints(job.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	points, parents = map[string]db.RestorePoint{}, map[string]string{}
	byID := map[int64]string{}
	for _, p := range rows {
		points[p.StoragePath], byID[p.ID] = p, p.StoragePath
	}
	for _, p := range rows {
		parents[p.StoragePath] = byID[p.ParentRestorePointID]
	}
	return points, parents
}

func (c *oldChain) wantParents(want ...string) {
	c.t.Helper()
	_, got := c.parents()
	for i, p := range oldChainPaths {
		if got[p] != want[i] {
			c.t.Errorf("parent of %s = %q, want %q", p, got[p], want[i])
		}
	}
}

func (c *oldChain) restoreLast() (string, error) {
	c.t.Helper()
	points, _ := c.parents()
	target := c.t.TempDir()
	return target, c.r.RestoreItem(points[oldChainPaths[2]], "src", "folder", target, "")
}

func (c *oldChain) wantRestoreRefused() {
	c.t.Helper()
	if _, err := c.restoreLast(); err == nil || !strings.Contains(err.Error(), "missing base full backup in chain") {
		c.t.Errorf("restore = %v, want it refused", err)
	}
}

func (c *oldChain) wantRestored() {
	c.t.Helper()
	target, err := c.restoreLast()
	if err != nil {
		c.t.Fatalf("restore: %v", err)
	}
	for name, want := range map[string]string{"kept.txt": "kept", "changed.txt": "the third version", "added.txt": "added at step 2"} {
		if got, err := os.ReadFile(filepath.Join(target, name)); err != nil || string(got) != want {
			c.t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(target, "deleted.txt")); !os.IsNotExist(err) {
		c.t.Errorf("deleted.txt was restored: %v", err)
	}
}

// Manifests up to v2026.12.00 do not name the parent (#1018).
func TestImportInfersParentsOfOlderBackups(t *testing.T) {
	full, second, _ := oldChainPaths[0], oldChainPaths[1], oldChainPaths[2]
	for chain, want := range map[string][]string{
		"incremental":  {"", full, second},
		"differential": {"", full, full},
	} {
		t.Run(chain, func(t *testing.T) {
			c := newOldChain(t, chain, false)
			c.importAll("")
			c.wantParents(want...)
			c.wantRestored()
		})
	}
}

// Points an earlier release imported without a parent, as seen in the field.
func TestImportAgainRepairsParentsOfOlderBackups(t *testing.T) {
	c := newOldChain(t, "incremental", false)
	c.importAll("")
	if _, err := c.d.Exec(`UPDATE restore_points SET parent_restore_point_id = 0, metadata = json_remove(metadata, '$.parent_storage_path', '$.parent_restore_point_id')`); err != nil {
		t.Fatal(err)
	}
	c.wantRestoreRefused()
	c.importAll("")
	c.wantParents("", oldChainPaths[0], oldChainPaths[1])
	c.wantRestored()
}

// A step that is not imported leaves the next one without a parent, never with
// a wrong one, and importing the step later completes the chain.
func TestImportNeverLinksOlderBackupsOverAGap(t *testing.T) {
	const pass = "correct horse"
	full, second := oldChainPaths[0], oldChainPaths[1]
	for name, tc := range map[string]struct {
		spoil func(c *oldChain)
		skip  []string
	}{
		"not selected": {skip: []string{second}},
		"locked": {spoil: func(c *oldChain) {
			body, err := os.ReadFile(c.manifest(second))
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := crypto.EncryptReader(pass, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			cipher, err := io.ReadAll(sealed)
			if err != nil {
				t.Fatal(err)
			}
			if body, err = encodeManifestEnvelope("age", "age", cipher); err != nil {
				t.Fatal(err)
			}
			c.writeManifest(second, body)
		}},
		"damaged":     {spoil: func(c *oldChain) { c.writeManifest(second, []byte("{")) }},
		"no manifest": {spoil: func(c *oldChain) { _ = os.Remove(c.manifest(second)) }},
		"no date":     {spoil: func(c *oldChain) { c.editManifest(second, func(m map[string]any) { delete(m, "created_at") }) }, skip: []string{second}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newOldChain(t, "incremental", false)
			good, err := os.ReadFile(c.manifest(second))
			if err != nil {
				t.Fatal(err)
			}
			if tc.spoil != nil {
				tc.spoil(c)
			}
			c.importAll("", tc.skip...)
			c.wantParents("", "", "")
			c.wantRestoreRefused()

			if name != "locked" {
				c.writeManifest(second, good)
			}
			// Only the missing step, as the Import dialog sends it.
			c.importAll(pass, full, oldChainPaths[2])
			c.wantParents("", full, second)
			c.wantRestored()
		})
	}
}

// The local clock goes back when daylight saving time ends, so a run folder
// named up to two hours before the full can hold a step made after it.
func TestImportDoesNotTrustFolderNamesAroundAClockChange(t *testing.T) {
	c := newOldChain(t, "incremental", false)
	unreadable := filepath.Join(c.dir, "old/2026-04-01_012000")
	if err := os.MkdirAll(unreadable, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unreadable, "data.tar"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.importAll("")
	c.wantParents("", "", oldChainPaths[1])
	c.wantRestoreRefused()

	if err := os.Rename(unreadable, filepath.Join(c.dir, "old/2026-03-31_212000")); err != nil {
		t.Fatal(err)
	}
	c.importAll("")
	c.wantParents("", oldChainPaths[0], oldChainPaths[1])
	c.wantRestored()
}

// For a differential only a missing full is a gap.
func TestImportLinksOlderDifferentialToItsFull(t *testing.T) {
	full, second, last := oldChainPaths[0], oldChainPaths[1], oldChainPaths[2]
	t.Run("another differential is not imported", func(t *testing.T) {
		c := newOldChain(t, "differential", false)
		c.importAll("", second)
		c.wantParents("", "", full)
		c.wantRestored()
	})
	t.Run("a newer full is not imported", func(t *testing.T) {
		c := newOldChain(t, "differential", false)
		c.editManifest(second, func(m map[string]any) { m["backup_type"] = "full" })
		c.importAll("", second)
		c.wantParents("", "", "")
		c.importAll("", full, last)
		c.wantParents("", "", second)
	})
}

func TestImportParentIgnoresWhatIsNoBackup(t *testing.T) {
	c := newOldChain(t, "incremental", false)
	// What a failed run and a person can leave behind.
	for _, dir := range []string{"old/2026-04-02_120000/src", "old/notes"} {
		if err := os.MkdirAll(filepath.Join(c.dir, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(c.dir, "old/notes/a.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.importAll("")
	c.wantParents("", oldChainPaths[0], oldChainPaths[1])
}

func TestImportDoesNotInferWhenTheManifestNamesAParent(t *testing.T) {
	c := newOldChain(t, "incremental", false)
	c.editManifest(oldChainPaths[2], func(m map[string]any) { m["parent_storage_path"] = "other/2026-04-02_020000" })
	c.importAll("")
	c.importAll("")
	c.wantParents("", oldChainPaths[0], "")
}

// Every Deduplicated point is complete by itself and needs no parent.
func TestImportLeavesOlderDedupBackupsWithoutParent(t *testing.T) {
	c := newOldChain(t, "incremental", true)
	c.importAll("")
	c.wantParents("", "", "")
	c.wantRestored()
}

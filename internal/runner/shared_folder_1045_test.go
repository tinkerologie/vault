package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// A Job saved before Vault refused items that share a storage folder must not
// lose data silently: the first item is backed up, the second fails (#1045).
func TestRunFailsItemsThatShareAStorageFolder(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		name := "classic"
		if dedup {
			name = "dedup"
		}
		t.Run(name, func(t *testing.T) {
			r, d, _ := setupTestRunner(t)
			r.serverKey = bytes.Repeat([]byte{0x42}, 32)
			dest := createLocalDestWithMode(t, d, "dest", filepath.Join(t.TempDir(), "d"), dedup)
			first := makeTestFolderSource(t, map[string]string{"config.json": "first"})
			second := makeTestFolderSource(t, map[string]string{"config.json": "second", "extra.txt": "x"})
			jobID, err := d.CreateJob(db.Job{
				Name: "clash", Enabled: true, BackupTypeChain: "incremental", Compression: "none",
				RetentionCount: 10, StorageDestID: dest.ID,
			})
			if err != nil {
				t.Fatal(err)
			}
			for n, src := range []string{first, second} {
				if _, err := d.AddJobItem(db.JobItem{
					JobID: jobID, ItemType: "folder", ItemName: "data", ItemID: src,
					Settings: `{"path":"` + src + `"}`, SortOrder: n,
				}); err != nil {
					t.Fatal(err)
				}
			}

			restored := func() string {
				t.Helper()
				rps, err := d.ListRestorePoints(jobID)
				if err != nil || len(rps) == 0 {
					t.Fatalf("ListRestorePoints = %v, %v", rps, err)
				}
				out := t.TempDir()
				if err := r.RestoreItem(rps[0], "data", "folder", out, ""); err != nil {
					t.Fatalf("RestoreItem: %v", err)
				}
				if _, err := os.Stat(filepath.Join(out, "extra.txt")); err == nil {
					t.Fatal("the restore holds a file of the other item")
				}
				got, err := os.ReadFile(filepath.Join(out, "config.json"))
				if err != nil {
					t.Fatal(err)
				}
				return string(got)
			}
			lastRun := func() db.JobRun {
				t.Helper()
				runs, err := d.GetJobRuns(jobID, 1)
				if err != nil || len(runs) != 1 {
					t.Fatalf("GetJobRuns = %v, %v", runs, err)
				}
				return runs[0]
			}

			r.RunJobManual(jobID)
			run := lastRun()
			if run.Status != "partial" || run.ItemsDone != 1 || run.ItemsFailed != 1 || run.ItemsTotal != 2 {
				t.Fatalf("run = %s, done %d, failed %d of %d; want partial 1/1 of 2 (%s)", run.Status, run.ItemsDone, run.ItemsFailed, run.ItemsTotal, run.Log)
			}
			if !strings.Contains(run.Log, "same backup folder") {
				t.Fatalf("run log does not say why: %s", run.Log)
			}
			if got := restored(); got != "first" {
				t.Fatalf("restored config.json = %q, want the first item's", got)
			}

			// As a run of an older version left it: both items "ok" in one
			// folder. Nothing may be compared with such a parent, so a change
			// that keeps an old modification time is still backed up.
			run.Log = strings.ReplaceAll(run.Log, `"status":"failed"`, `"status":"ok"`)
			if err := d.UpdateJobRun(run); err != nil {
				t.Fatal(err)
			}
			cfg := filepath.Join(first, "config.json")
			if err := os.WriteFile(cfg, []byte("newer"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-24 * time.Hour)
			if err := os.Chtimes(cfg, old, old); err != nil {
				t.Fatal(err)
			}
			r.RunJobManual(jobID)
			if got := restored(); got != "newer" {
				t.Fatalf("restored config.json = %q, want the current one", got)
			}
		})
	}
}

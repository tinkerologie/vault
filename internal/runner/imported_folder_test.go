package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
)

// The original location of a folder is a claim of the backup when this server did
// not make it. It is then restored to /mnt or a temporary folder only.
func TestFolderOfAnImportedBackupAvoidsSystemLocations(t *testing.T) {
	for name, tc := range map[string]struct{ chain, dedup, replica bool }{
		"one step": {}, "chain": {chain: true}, "deduplicated": {dedup: true}, "deduplicated chain": {chain: true, dedup: true}, "replica": {replica: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newOldChain(t, "incremental", tc.dedup)
			c.importAll("")
			job, err := c.d.GetJobByName("old")
			if err != nil {
				t.Fatal(err)
			}
			points, err := c.d.ListRestorePoints(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			rp := points[0]
			for _, p := range points {
				if (p.BackupType == "full") != tc.chain {
					rp = p
				}
			}
			if tc.replica {
				rp.Metadata, rp.SourceID = `{}`, 1
			}
			setPath := func(path string) {
				t.Helper()
				settings, _ := json.Marshal(map[string]string{"path": path})
				if _, err := c.d.Exec(`UPDATE job_items SET settings = ? WHERE job_id = ?`, string(settings), job.ID); err != nil {
					t.Fatal(err)
				}
			}
			preflight := func() string {
				check, found := c.r.checkFlashPreflight(t.Context(), rp, PreflightRestoreOptions{Items: []string{"src"}, ItemTypes: map[string]string{"src": "folder"}})
				if !found {
					return ""
				}
				return check.Status
			}
			for _, target := range []string{"/boot/config/plugins/zz", "/opt/zz", "/home/zz"} {
				setPath(target)
				err := c.r.RestoreItem(rp, "src", "folder", "", "")
				if err == nil || strings.Contains(err.Error(), "mkdir") || !strings.Contains(err.Error(), "imported or replicated") {
					t.Errorf("a restore to %s gave %v", target, err)
				}
				if got := preflight(); got != "fail" {
					t.Errorf("the pre-flight check for %s says %q", target, got)
				}
			}
			if err := c.r.RestoreItem(rp, "src", "folder", "/boot/config/plugins/zz", ""); err == nil || strings.Contains(err.Error(), "mkdir") {
				t.Errorf("a chosen folder on the boot drive gave %v", err)
			}
			target := filepath.Join(t.TempDir(), "original")
			setPath(target)
			if got := preflight(); got != "" {
				t.Errorf("the pre-flight check says %q", got)
			}
			if err := c.r.RestoreItem(rp, "src", "folder", "", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(target, "changed.txt")); err != nil {
				t.Error(err)
			}
		})
	}
}

// A backup of this server can continue an imported Backup Chain. Then only the steps
// that have the folder count, for the pre-flight check as for the restore.
func TestFolderOfAMixedChain(t *testing.T) {
	for name, tc := range map[string]struct {
		imported string // metadata of the imported full backup
		refused  bool
	}{
		"imported step has the folder":            {`{"imported":true,"item_sizes":{"src":1,"other":1}}`, true},
		"imported step may have the folder":       {`{"imported":true}`, true},
		"imported step is from before the folder": {`{"imported":true,"item_sizes":{"other":1}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, d := newTestRunner(t)
			jobID, err := d.CreateJob(db.Job{Name: "mixed"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "src", Settings: `{"path":"/opt/zz"}`}); err != nil {
				t.Fatal(err)
			}
			run, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed"})
			if err != nil {
				t.Fatal(err)
			}
			var parent int64
			var rp db.RestorePoint
			for i, metadata := range []string{tc.imported, `{"item_sizes":{"src":1}}`, `{"item_sizes":{"src":1}}`} {
				rp = db.RestorePoint{JobRunID: run, JobID: jobID, BackupType: "incremental", StoragePath: fmt.Sprintf("mixed/%d", i), Metadata: metadata, ParentRestorePointID: parent}
				if i == 0 {
					rp.BackupType = "full"
				}
				if rp.ID, err = d.CreateRestorePoint(rp); err != nil {
					t.Fatal(err)
				}
				parent = rp.ID
			}
			if err := r.checkBootDriveRoot(t.Context(), rp, "src", "folder", ""); (err != nil) != tc.refused {
				t.Errorf("the check before a restore gave %v", err)
			}
			_, found := r.checkFlashPreflight(t.Context(), rp, PreflightRestoreOptions{Items: []string{"src"}, ItemTypes: map[string]string{"src": "folder"}})
			if found != tc.refused {
				t.Errorf("the pre-flight check refused: %v", found)
			}
			chain, failure := walkRestoreChain(t.Context(), d, rp, 0)
			if failure != nil || chainMadeElsewhere(chain, "src") != tc.refused {
				t.Errorf("the restore refuses: %v, %v", !tc.refused, failure)
			}
			rp.Metadata = `{"item_sizes":{"src":1},"item_manifests":{"src":"` + strings.Repeat("ab", 32) + `"}}`
			if r.itemMadeElsewhere(t.Context(), rp, "src") {
				t.Error("a complete manifest of this server counts as imported")
			}
		})
	}
}

// A backup of this server still goes back to where its Job took it from.
func TestFolderOfAnOwnBackupKeepsItsLocation(t *testing.T) {
	r, d := newTestRunner(t)
	jobID, err := d.CreateJob(db.Job{Name: "own"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/boot/config/plugins/zz", "/opt/zz"} {
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: path, Settings: `{"path":"` + path + `"}`}); err != nil {
			t.Fatal(err)
		}
		if err := r.checkBootDriveRoot(t.Context(), db.RestorePoint{JobID: jobID, Metadata: `{}`}, path, "folder", ""); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
	if err := r.checkBootDriveRoot(t.Context(), db.RestorePoint{JobID: jobID, SourceID: 1}, "/boot/config/plugins/zz", "folder", ""); !errors.Is(err, flash.ErrBootOverwrite) || strings.Contains(err.Error(), "Flash Drive") {
		t.Errorf("replica: %v", err)
	}
}

package runner

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// Somebody who can write to the datastore put another snapshot of the same size
// in the place of an unencrypted one (#1093).
func TestPBSReplacedSnapshotIsRefused(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.write("docs/first.txt", "good content")
	f.run()
	f.write("docs/first.txt", "evil content")
	f.run()
	points := f.points() // the newest first
	good, _, _ := points[1].PBSSnapshot()
	evil, _, _ := points[0].PBSSnapshot()
	if good.Items[0].Size != evil.Items[0].Size || good.Items[0].Checksum == evil.Items[0].Checksum || good.Items[0].Checksum == "" {
		t.Fatalf("the test needs two archives of one size: %+v and %+v", good.Items, evil.Items)
	}
	if !f.r.restorePointVouched(points[1], "docs") {
		t.Error("the backup of this server is not trusted")
	}
	replaced := points[1]
	replaced.Metadata = strings.ReplaceAll(points[0].Metadata, evil.Items[0].Checksum, good.Items[0].Checksum)

	it, err := openPBSItem(t.Context(), f.dest, replaced, "docs", "folder")
	if err == nil {
		it.close()
		t.Fatal("the replaced snapshot was opened")
	}
	mustContain(t, err.Error(), "not the one that Vault recorded")
	checks, _ := f.r.checkPBSPoint(t.Context(), f.dest, db.Job{}, replaced, PreflightRestoreOptions{})
	if len(checks) != 2 || checks[1].Status != "fail" {
		t.Errorf("checks = %+v", checks)
	}

	unknown := points[1]
	unknown.Metadata = strings.ReplaceAll(points[1].Metadata, good.Items[0].Checksum, "")
	if f.r.restorePointVouched(unknown, "docs") {
		t.Error("a snapshot without a recorded checksum is trusted")
	}
	if it, err = openPBSItem(t.Context(), f.dest, unknown, "docs", "folder"); err != nil {
		t.Fatal(err)
	}
	it.close()
}

// A Job is deleted while its run delivers, or between the commit and the record.
func TestPBSJobDeletedDuringItsRun(t *testing.T) {
	for name, tc := range map[string]struct {
		during  string
		byVault bool
		left    int
	}{
		"before the commit":                 {"dynamic_close", true, 0},
		"before the commit, managed by PBS": {"dynamic_close", false, 0},
		"before the record":                 {"finish", true, 0},
		"before the record, managed by PBS": {"finish", false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			srv := pbstest.New(t)
			f := newPBSFixture(t, srv, "docs")
			if tc.byVault {
				f.managedByVault()
			}
			deleted := false
			srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
				if filepath.Base(r.URL.Path) == tc.during && !deleted {
					deleted = true
					if err := f.d.DeleteJob(f.jobID); err != nil {
						t.Error(err)
					}
				}
				return false
			})
			f.r.RunJob(f.jobID)
			srv.SetHook(nil)
			if snapshots, _ := f.group(); !deleted || len(snapshots) != tc.left {
				t.Errorf("deleted = %v, snapshots = %+v, want %d", deleted, snapshots, tc.left)
			}
		})
	}
}

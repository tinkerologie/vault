package restorerequest

import (
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// Two folders with one name have two original locations, so a request for the
// original one cannot be approved (#1037).
func TestCaptureTargetRefusesTwoFoldersWithOneName(t *testing.T) {
	f := newWriteTargetFixture(t, `{"item_types":{"data":"folder"}}`)
	add := func(path string) {
		t.Helper()
		if _, err := f.database.AddJobItem(db.JobItem{JobID: f.job.ID, ItemType: "folder", ItemName: "data", Settings: `{"path":"` + path + `"}`}); err != nil {
			t.Fatal(err)
		}
	}
	capture := func() Operation {
		t.Helper()
		op := Operation{Input: Input{JobID: f.job.ID, RestorePointID: f.point.ID, ItemName: "data", ItemType: "folder"}}
		op.Item.ItemName = "data"
		op.plan.Point = f.point
		if err := op.captureTarget(t.Context(), f.database); err != nil {
			t.Fatal(err)
		}
		return op
	}
	add(t.TempDir())
	if op := capture(); slices.Contains(op.Reasons, "original_target_unknown") || op.ConfiguredPath == "" {
		t.Fatalf("one folder: %v, target %q", op.Reasons, op.ConfiguredPath)
	}
	// The folder of an imported Job is a claim: not to /opt, nor the boot drive.
	const imported = `{"imported":true,"item_types":{"data":"folder"},"pbs":{"version":1,"server_id":"a","backup_type":"host","backup_id":"a-job-1","backup_time":1}}`
	for _, path := range []string{"/opt/zz", "/boot/config/plugins/zz"} {
		if _, err := f.database.Exec(`UPDATE job_items SET settings = json_object('path', ?)`, path); err != nil {
			t.Fatal(err)
		}
		if op := capture(); slices.Contains(op.Reasons, "original_target_disallowed") {
			t.Errorf("%s of a local Job: %v", path, op.Reasons)
		}
		f.point.Metadata, f.point.StoragePath = imported, ""
		if op := capture(); !slices.Contains(op.Reasons, "original_target_disallowed") {
			t.Errorf("%s of an imported Job: %v", path, op.Reasons)
		}
		f.point.Metadata, f.point.StoragePath = `{"imported":true,"item_types":{"data":"folder"}}`, "points/full"
		if op := capture(); !slices.Contains(op.Reasons, "original_target_disallowed") {
			t.Errorf("%s of a Job imported from a folder: %v", path, op.Reasons)
		}
		f.point.Metadata = `{"item_types":{"data":"folder"}}`
	}
	add(t.TempDir())
	if op := capture(); !slices.Contains(op.Reasons, "original_target_unknown") || op.ConfiguredPath != "" {
		t.Fatalf("two folders: %v, target %q", op.Reasons, op.ConfiguredPath)
	}
}

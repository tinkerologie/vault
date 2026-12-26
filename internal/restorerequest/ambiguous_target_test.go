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
	add(t.TempDir())
	if op := capture(); !slices.Contains(op.Reasons, "original_target_unknown") || op.ConfiguredPath != "" {
		t.Fatalf("two folders: %v, target %q", op.Reasons, op.ConfiguredPath)
	}
}

package jobs

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// Two items with one name are stored in one folder, whatever their types, and
// the later one replaced the earlier without a word (#1045).
func TestItemsSharingAStorageFolderAreRefused(t *testing.T) {
	folder := func(path string) db.JobItem {
		return db.JobItem{ItemType: "folder", ItemName: "data", ItemID: path, Settings: `{"path":"` + path + `"}`}
	}
	container := db.JobItem{ItemType: "container", ItemName: "data", Settings: `{}`}
	coordinated := db.JobItem{ItemType: "container", ItemName: "data", Settings: `{"group":"g","skip_backup":true}`}
	member := db.JobItem{ItemType: "container", ItemName: "app", Settings: `{"group":"g"}`}

	refused := func(t *testing.T, err error) {
		t.Helper()
		ve, ok := IsValidation(err)
		if !ok || ve.Field != "items" || !strings.Contains(ve.Message, "same backup folder") {
			t.Fatalf("err = %v, want a validation error on items", err)
		}
	}

	i, d, _ := newIntake(t)
	_, _, err := i.Create(validJob(), []db.JobItem{folder("/mnt/user/a/data"), folder("/mnt/user/b/data")})
	refused(t, err)
	_, _, err = i.Create(validJob(), []db.JobItem{folder("/mnt/user/a/data"), container})
	refused(t, err)
	// A container that is only stopped and started stores nothing.
	if _, _, err = i.Create(validJob(), []db.JobItem{folder("/mnt/user/a/data"), member, coordinated}); err != nil {
		t.Fatalf("Coordinate stop/start only container: %v", err)
	}

	job := validJob()
	job.Name = "second"
	job, saved, err := i.Create(job, []db.JobItem{folder("/mnt/user/a/data")})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = i.Update(job.ID, job, append(saved, folder("/mnt/user/b/data")))
	refused(t, err)

	// A Job saved before the check stays editable, and gets no further clash.
	if _, err := d.AddJobItem(db.JobItem{JobID: job.ID, ItemType: "folder", ItemName: "data", ItemID: "/mnt/user/b/data", Settings: `{"path":"/mnt/user/b/data"}`, SortOrder: 1}); err != nil {
		t.Fatal(err)
	}
	both, err := d.GetJobItems(job.ID)
	if err != nil || len(both) != 2 {
		t.Fatalf("items = %v, %v", both, err)
	}
	job.Description = "edited"
	if _, _, err := i.Update(job.ID, job, both); err != nil {
		t.Fatalf("editing a Job that already has the clash: %v", err)
	}
	_, _, err = i.Update(job.ID, job, append(both, container))
	refused(t, err)
	if _, _, err := i.Update(job.ID, job, both[:1]); err != nil {
		t.Fatalf("repairing the Job: %v", err)
	}
}

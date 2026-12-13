package jobs

import (
	"errors"
	"fmt"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestCreateLeavesSnapshotResumeOff(t *testing.T) {
	i, _, _ := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.SnapshotResumeEnabled() {
		t.Fatal("Snapshot-and-Resume must be opt-in")
	}
}

// A caller that predates #799 omits snapshot_resume; it must not turn the
// feature off on an existing Job.
func TestUpdateOmittingSnapshotResumeKeepsIt(t *testing.T) {
	i, d, _ := newIntake(t)
	j := validJob()
	j.SnapshotResume = boolPtr(true)
	created, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	update := created
	update.SnapshotResume = nil
	if _, _, err := i.Update(created.ID, update, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := d.GetJob(created.ID)
	if !got.SnapshotResumeEnabled() {
		t.Fatal("omitting snapshot_resume switched it off")
	}
	update.SnapshotResume = boolPtr(false)
	if _, _, err := i.Update(created.ID, update, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.GetJob(created.ID); got.SnapshotResumeEnabled() {
		t.Fatal("explicit false not saved")
	}
}

func TestSnapshotResumeItemOverrideValidation(t *testing.T) {
	i, _, _ := newIntake(t)
	for n, tc := range []struct {
		settings string
		ok       bool
	}{
		{`{"snapshot_resume":"inherit"}`, true},
		{`{"snapshot_resume":"on"}`, true},
		{`{"snapshot_resume":"off"}`, true},
		{`{"snapshot_resume":true}`, false},
		{`{"snapshot_resume":"yes"}`, false},
	} {
		items := []db.JobItem{{ItemType: "container", ItemName: "plex", ItemID: "1", Settings: tc.settings}}
		job := validJob()
		job.Name = fmt.Sprintf("snap-%d", n)
		_, _, err := i.Create(job, items)
		var ve *ValidationError
		if tc.ok && err != nil {
			t.Errorf("%s rejected: %v", tc.settings, err)
		}
		if !tc.ok && (!errors.As(err, &ve) || ve.Field != "snapshot_resume") {
			t.Errorf("%s: err = %v, want a snapshot_resume validation error", tc.settings, err)
		}
	}
}

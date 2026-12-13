package jobs

import (
	"errors"
	"fmt"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestCreateLeavesAutoUpdateContainersOff(t *testing.T) {
	i, _, _ := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.AutoUpdateContainersEnabled() {
		t.Fatal("auto-update must be opt-in")
	}
}

// A caller that predates #801 omits auto_update_containers; it must not
// turn the feature off on an existing Job.
func TestUpdateOmittingAutoUpdateContainersKeepsIt(t *testing.T) {
	i, d, _ := newIntake(t)
	j := validJob()
	j.AutoUpdateContainers = boolPtr(true)
	created, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	update := created
	update.AutoUpdateContainers = nil
	if _, _, err := i.Update(created.ID, update, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := d.GetJob(created.ID)
	if !got.AutoUpdateContainersEnabled() {
		t.Fatal("omitting auto_update_containers switched it off")
	}
	update.AutoUpdateContainers = boolPtr(false)
	if _, _, err := i.Update(created.ID, update, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.GetJob(created.ID); got.AutoUpdateContainersEnabled() {
		t.Fatal("explicit false not saved")
	}
}

func TestAutoUpdateItemOverrideValidation(t *testing.T) {
	i, _, _ := newIntake(t)
	for n, tc := range []struct {
		settings string
		ok       bool
	}{
		{`{"auto_update":"inherit"}`, true},
		{`{"auto_update":"on"}`, true},
		{`{"auto_update":"off"}`, true},
		{`{"auto_update":true}`, false},
		{`{"auto_update":"always"}`, false},
	} {
		items := []db.JobItem{{ItemType: "container", ItemName: "plex", ItemID: "1", Settings: tc.settings}}
		job := validJob()
		job.Name = fmt.Sprintf("upd-%d", n)
		_, _, err := i.Create(job, items)
		var ve *ValidationError
		if tc.ok && err != nil {
			t.Errorf("%s rejected: %v", tc.settings, err)
		}
		if !tc.ok && (!errors.As(err, &ve) || ve.Field != "auto_update") {
			t.Errorf("%s: err = %v, want an auto_update validation error", tc.settings, err)
		}
	}
}

// The auto-update observation window defaults to 30 s, is kept when omitted
// and must stay within 30-300 s (#801).
func TestAutoUpdateObserveSeconds(t *testing.T) {
	i, d, _ := newIntake(t)
	created, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if created.AutoUpdateObserveSeconds != db.DefaultAutoUpdateObserveSeconds {
		t.Fatalf("default = %d", created.AutoUpdateObserveSeconds)
	}
	update := created
	update.AutoUpdateObserveSeconds = 120
	if _, _, err := i.Update(created.ID, update, nil); err != nil {
		t.Fatal(err)
	}
	update.AutoUpdateObserveSeconds = 0
	if _, _, err := i.Update(created.ID, update, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.GetJob(created.ID); got.AutoUpdateObserveSeconds != 120 {
		t.Fatalf("omitting kept %d", got.AutoUpdateObserveSeconds)
	}
	for _, bad := range []int{-1, 29, 301} {
		update.AutoUpdateObserveSeconds = bad
		_, _, err := i.Update(created.ID, update, nil)
		var verr *ValidationError
		if !errors.As(err, &verr) || verr.Field != "auto_update_observe_seconds" {
			t.Fatalf("%d: err = %v", bad, err)
		}
	}
}

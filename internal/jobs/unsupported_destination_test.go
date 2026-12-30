package jobs

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
)

// Job Intake refuses a Job, or the deletion of its files, that a Destination of
// the Job does not support (#1123), and names the field.
func TestIntakeRefusesAnUnsupportedDestination(t *testing.T) {
	i, d, _ := newIntake(t)
	bare, err := d.CreateStorageDestination(db.StorageDestination{Name: "bare", Type: "nothing", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	want := func(what string, err error, field string, action destsupport.Action) {
		t.Helper()
		invalid, isInvalid := errors.AsType[*ValidationError](err)
		refused, isRefused := errors.AsType[*destsupport.UnsupportedError](err)
		if !isInvalid || !isRefused || invalid.Field != field || refused.Action != action {
			t.Errorf("%s: error = %v, want field %q and the refusal of %s", what, err, field, action)
		}
	}
	primary := validJob()
	primary.StorageDestID = bare
	_, _, err = i.Create(primary, nil)
	want("Primary", err, "storage_dest_id", destsupport.Primary)

	secondary := validJob()
	secondary.SecondaryDestinations = []db.JobDestination{{StorageDestID: bare, InheritRetention: true}}
	_, _, err = i.Create(secondary, nil)
	want("Secondary", err, "secondary_destinations", destsupport.Secondary)

	id, err := d.CreateJob(db.Job{Name: "old", StorageDestID: bare})
	if err != nil {
		t.Fatal(err)
	}
	_, err = i.Delete(id, DeleteOptions{DeleteFiles: true})
	want("delete files", err, "deleteFiles", destsupport.DeleteBackups)
	if _, err := d.GetJob(id); err != nil {
		t.Errorf("the refused deletion removed the Job: %v", err)
	}
	if _, err := i.Delete(id, DeleteOptions{}); err != nil {
		t.Errorf("deleting the Job alone: %v", err)
	}
}

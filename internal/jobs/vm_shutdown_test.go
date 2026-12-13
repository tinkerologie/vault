package jobs

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestCreateDefaultsVMShutdownToFiveMinutesAndForce(t *testing.T) {
	i, _, _ := newIntake(t)
	j := validJob()
	j.VMShutdownTimeoutSeconds, j.VMShutdownFailurePolicy = 0, "" // a caller that predates #836
	job, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.VMShutdownTimeoutSeconds != 300 || job.VMShutdownFailurePolicy != db.VMShutdownPolicyForce {
		t.Fatalf("timeout=%d policy=%q, want 300 force", job.VMShutdownTimeoutSeconds, job.VMShutdownFailurePolicy)
	}
}

// A caller that predates #836 omits both fields; an update keeps the saved
// values rather than resetting them.
func TestUpdateOmittingVMShutdownKeepsIt(t *testing.T) {
	i, d, _ := newIntake(t)
	j := validJob()
	j.VMShutdownTimeoutSeconds, j.VMShutdownFailurePolicy = 900, db.VMShutdownPolicyAbort
	created, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := validJob()
	old.VMShutdownTimeoutSeconds, old.VMShutdownFailurePolicy = 0, ""
	if _, _, err := i.Update(created.ID, old, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := d.GetJob(created.ID)
	if got.VMShutdownTimeoutSeconds != 900 || got.VMShutdownFailurePolicy != db.VMShutdownPolicyAbort {
		t.Fatalf("update without fields changed them: %d %q", got.VMShutdownTimeoutSeconds, got.VMShutdownFailurePolicy)
	}
	upd := validJob()
	upd.VMShutdownTimeoutSeconds, upd.VMShutdownFailurePolicy = 30, db.VMShutdownPolicyForce
	if _, _, err := i.Update(created.ID, upd, nil); err != nil {
		t.Fatal(err)
	}
	got, _ = d.GetJob(created.ID)
	if got.VMShutdownTimeoutSeconds != 30 || got.VMShutdownFailurePolicy != db.VMShutdownPolicyForce {
		t.Fatalf("explicit update ignored: %d %q", got.VMShutdownTimeoutSeconds, got.VMShutdownFailurePolicy)
	}
}

func TestVMShutdownValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*db.Job)
		field string
	}{
		{"timeout below 30", func(j *db.Job) { j.VMShutdownTimeoutSeconds = 29 }, "vm_shutdown_timeout_seconds"},
		{"timeout above 3600", func(j *db.Job) { j.VMShutdownTimeoutSeconds = 3601 }, "vm_shutdown_timeout_seconds"},
		{"negative timeout", func(j *db.Job) { j.VMShutdownTimeoutSeconds = -1 }, "vm_shutdown_timeout_seconds"},
		{"unknown policy", func(j *db.Job) { j.VMShutdownFailurePolicy = "reboot" }, "vm_shutdown_failure_policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, _, _ := newIntake(t)
			j := validJob()
			tc.edit(&j)
			_, _, err := i.Create(j, nil)
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Field != tc.field {
				t.Fatalf("err = %v, want a %s validation error", err, tc.field)
			}
		})
	}
	for _, seconds := range []int{30, 3600} {
		i, _, _ := newIntake(t)
		j := validJob()
		j.VMShutdownTimeoutSeconds, j.VMShutdownFailurePolicy = seconds, db.VMShutdownPolicyAbort
		if _, _, err := i.Create(j, nil); err != nil {
			t.Fatalf("%d s rejected: %v", seconds, err)
		}
	}
}

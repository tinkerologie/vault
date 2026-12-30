package destinations

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
)

// Another login cannot use the backup groups of the old one, so the operator is
// told while Restore Points need them (#1130).
func TestLoginChangeWarnsAboutTheOwner(t *testing.T) {
	i, d, _ := newIntake(t)
	intake := newJobIntake(i, d)
	dest := create(t, i, db.StorageDestination{Name: "pbs", Type: "pbs", Config: pbsConfig(nil)})
	job, _, err := intake.Create(db.Job{Name: "docs", Enabled: true, BackupTypeChain: "full", StorageDestID: dest.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	update := func(changes map[string]string) string {
		t.Helper()
		_, warnings, err := i.Update(dest.ID, Change{Config: new(pbsConfig(changes))})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(warnings, "\n")
	}
	password := func(user string) map[string]string {
		return map[string]string{"token_id": "", "token_secret": "", "username": user, "password": "typed"}
	}
	if got := update(password("other@pbs")); got != "" {
		t.Errorf("without Restore Points: %q", got)
	}
	update(nil)
	runID, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: job.ID, BackupType: "full", StorageDestID: dest.ID}); err != nil {
		t.Fatal(err)
	}
	if got := update(map[string]string{"token_secret": credentials.RedactionMarker, "namespace": "n"}); got != "" {
		t.Errorf("same login: %q", got)
	}
	// The user of the token may use what the token made, but not the reverse.
	if got := update(password("vault@pbs")); got != "" {
		t.Errorf("token to its own user: %q", got)
	}
	got := update(nil)
	for _, want := range []string{"login vault@pbs.", "vault@pbs!unraid cannot use them", "Change Owner"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning %q does not contain %q", got, want)
		}
	}
}

package jobs

import (
	"errors"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// TestIntakeValidatesFlashDriveSettings: Job Intake rejects a Flash Drive
// item with an unknown scope or a non-boolean include_logs, and leaves custom
// folder items' keys alone.
func TestIntakeValidatesFlashDriveSettings(t *testing.T) {
	i, _, _ := newIntake(t)
	cases := []struct {
		name     string
		settings string
		wantErr  string
	}{
		{"config scope", `{"preset":"flash","flash_scope":"config","include_logs":true}`, ""},
		{"legacy item", `{"preset":"flash"}`, ""},
		{"unknown scope", `{"preset":"flash","flash_scope":"everything"}`, "flash_scope"},
		{"string include_logs", `{"preset":"flash","include_logs":"yes"}`, "include_logs"},
		// Custom folders do not use these keys, so they are not policed.
		{"custom folder", `{"flash_scope":"everything"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items := []db.JobItem{{ItemType: "folder", ItemName: "Flash Drive", Settings: tc.settings}}
			job := validJob()
			job.Name = "flash " + tc.name
			_, _, err := i.Create(job, items)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Create error = %v, want a validation error naming %s", err, tc.wantErr)
			}
		})
	}
}

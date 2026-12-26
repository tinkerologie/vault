package jobs

import (
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// Values the daemon would misread are refused, not stored (#1048).
func TestCreateRefusesUnusableNumbersAndSchedules(t *testing.T) {
	i, _, _ := newIntake(t)
	for field, change := range map[string]func(*db.Job){
		"retention_count":      func(j *db.Job) { j.RetentionCount = maxRetention + 1 },
		"retention_days":       func(j *db.Job) { j.RetentionDays = -1 },
		"keep_latest":          func(j *db.Job) { j.KeepLatest = 99999999999 },
		"keep_daily":           func(j *db.Job) { j.KeepDaily = -3 },
		"keep_weekly":          func(j *db.Job) { j.KeepWeekly = -1 },
		"keep_monthly":         func(j *db.Job) { j.KeepMonthly = -1 },
		"keep_yearly":          func(j *db.Job) { j.KeepYearly = -1 },
		"schedule":             func(j *db.Job) { j.Schedule = "0 0 31 2 *" },
		"full_backup_schedule": func(j *db.Job) { j.BackupTypeChain = "incremental"; j.FullBackupSchedule = "0 0 30 2 *" },
		"secondary_destinations": func(j *db.Job) {
			j.SecondaryDestinations = []db.JobDestination{{StorageDestID: 5, KeepDaily: maxRetention + 1}}
		},
	} {
		job := validJob()
		change(&job)
		_, _, err := i.Create(job, nil)
		if ve, ok := IsValidation(err); !ok || ve.Field != field {
			t.Errorf("%s: err = %v, want a validation error on it", field, err)
		}
	}
	for _, spec := range []string{"0 0 29 2 *", "0 2 L 2 *", "@hourly", ""} {
		job := validJob()
		job.Name += spec
		job.Schedule = spec
		if _, _, err := i.Create(job, nil); err != nil {
			t.Errorf("schedule %q: %v", spec, err)
		}
	}
}

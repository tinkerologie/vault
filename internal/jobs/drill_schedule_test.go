package jobs

import (
	"errors"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// drill_schedule is validated and normalised like the other schedules (#795).
func TestNormalizeDrillSchedule(t *testing.T) {
	job := db.Job{Name: "j", DrillSchedule: "  0 5 * * 0  "}
	if err := normalize(&job); err != nil || job.DrillSchedule != "0 5 * * 0" {
		t.Fatalf("valid: %q, %v", job.DrillSchedule, err)
	}
	job = db.Job{Name: "j", DrillSchedule: "   "}
	if err := normalize(&job); err != nil || job.DrillSchedule != "" {
		t.Fatalf("blank: %q, %v", job.DrillSchedule, err)
	}
	job = db.Job{Name: "j", DrillSchedule: "every sunday"}
	err := normalize(&job)
	var verr *ValidationError
	if err == nil || !strings.Contains(err.Error(), "invalid drill schedule") || !errors.As(err, &verr) || verr.Field != "drill_schedule" {
		t.Fatalf("invalid: %v", err)
	}
}

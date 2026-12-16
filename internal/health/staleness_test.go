package health

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestJobIsStale_FollowsTheScheduledRuns(t *testing.T) {
	at := func(year int, month time.Month, day, hour int) time.Time {
		return time.Date(year, month, day, hour, 0, 0, 0, time.UTC)
	}
	cases := []struct {
		name   string
		spec   string
		newest time.Time
		now    time.Time
		want   bool
	}{
		// 2026-10-27 is a Tuesday. The next runs are Monday and Tuesday.
		{"Mon/Tue job in its long gap", "0 2 * * 1,2", at(2026, 10, 27, 2), at(2026, 11, 1, 12), false},
		{"Mon/Tue job one run missed", "0 2 * * 1,2", at(2026, 10, 27, 2), at(2026, 11, 2, 12), false},
		{"Mon/Tue job two runs missed, inside the day's grace", "0 2 * * 1,2", at(2026, 10, 27, 2), at(2026, 11, 4, 1), false},
		{"Mon/Tue job two runs missed", "0 2 * * 1,2", at(2026, 10, 27, 2), at(2026, 11, 4, 3), true},
		{"monthly job one run missed", "0 2 1 * *", at(2026, 9, 1, 2), at(2026, 10, 15, 0), false},
		{"monthly job two runs missed", "0 2 1 * *", at(2026, 9, 1, 2), at(2026, 11, 3, 0), true},
		{"last-day job one run missed", "0 2 L * *", at(2026, 8, 31, 2), at(2026, 10, 15, 0), false},
		{"last-day job two runs missed", "0 2 L * *", at(2026, 8, 31, 2), at(2026, 11, 2, 0), true},
		{"last-day yearly job within a year", "0 2 L 1 *", at(2026, 1, 31, 2), at(2026, 12, 1, 0), false},
		{"last-day Monday job between rare runs", "0 2 L * 1", at(2026, 8, 31, 2), at(2026, 11, 1, 0), false},
		{"last-day job in rare months on one weekday", "0 2 L 1,7 1", at(2025, 6, 1, 0), at(2026, 11, 1, 0), false},
		{"unparseable schedule falls back to age, recent", "not a schedule", at(2026, 10, 1, 0), at(2026, 10, 10, 0), false},
		{"unparseable schedule falls back to age, old", "not a schedule", at(2026, 8, 1, 0), at(2026, 10, 10, 0), true},
		// February's last day was a Monday in 2022 and next is in 2033.
		{"rare job before its next run, a decade away", "0 2 L 2 1", at(2022, 3, 1, 0), at(2030, 1, 1, 0), false},
		{"rare job after two missed runs", "0 2 L 2 1", at(2022, 3, 1, 0), at(2045, 1, 1, 0), true},
		{"never fires", "0 2 31 2 *", at(2026, 1, 15, 0), at(2030, 1, 1, 0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := db.Job{Enabled: true, Schedule: tc.spec}
			if got := jobIsStale(job, tc.newest, tc.now); got != tc.want {
				t.Errorf("jobIsStale = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScheduleStepper_LastDayMatchesTheSchedulersRuns(t *testing.T) {
	next, err := scheduleStepper("0 2 L * *")
	if err != nil {
		t.Fatal(err)
	}
	first, ok := next(time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC))
	if !ok || !first.Equal(time.Date(2026, time.January, 31, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("first run = %v, %v", first, ok)
	}
	second, ok := next(first)
	if !ok || !second.Equal(time.Date(2026, time.February, 28, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("second run = %v, %v", second, ok)
	}
	if _, err := scheduleStepper("not a schedule"); err == nil {
		t.Error("an unparseable schedule should return an error")
	}
}

func TestScheduleStepper_RareRunsAndNeverFiring(t *testing.T) {
	next, err := scheduleStepper("0 2 L 2 1")
	if err != nil {
		t.Fatal(err)
	}
	first, ok := next(time.Date(2022, time.March, 1, 0, 0, 0, 0, time.UTC))
	if want := time.Date(2033, time.February, 28, 2, 0, 0, 0, time.UTC); !ok || !first.Equal(want) {
		t.Fatalf("first run = %v, %v, want %v", first, ok, want)
	}
	never, err := scheduleStepper("0 2 31 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if at, ok := never(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)); ok || !at.IsZero() {
		t.Errorf("never-firing schedule = %v, %v", at, ok)
	}
}

func TestNeverSucceededIsOverdue(t *testing.T) {
	now := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.Local)
	cases := []struct {
		name string
		job  db.Job
		want bool
	}{
		{
			name: "scheduled enabled job before first run plus grace",
			job:  db.Job{Enabled: true, Schedule: "0 2 * * *", CreatedAt: time.Date(2026, time.December, 12, 3, 0, 0, 0, time.Local)},
			want: false,
		},
		{
			name: "scheduled enabled job past first run plus grace",
			job:  db.Job{Enabled: true, Schedule: "0 2 * * *", CreatedAt: time.Date(2026, time.December, 12, 1, 0, 0, 0, time.Local)},
			want: true,
		},
		{
			name: "disabled scheduled job created long ago",
			job:  db.Job{Enabled: false, Schedule: "0 2 * * *", CreatedAt: now.Add(-60 * 24 * time.Hour)},
			want: false,
		},
		{
			name: "manual-only enabled job created long ago",
			job:  db.Job{Enabled: true, Schedule: "", CreatedAt: now.Add(-60 * 24 * time.Hour)},
			want: false,
		},
		{
			name: "zero created_at is never overdue",
			job:  db.Job{Enabled: true, Schedule: "0 2 * * *"},
			want: false,
		},
		{
			name: "unparseable schedule within fallback window",
			job:  db.Job{Enabled: true, Schedule: "not a schedule", CreatedAt: now.Add(-10 * 24 * time.Hour)},
			want: false,
		},
		{
			name: "unparseable schedule past fallback window",
			job:  db.Job{Enabled: true, Schedule: "not a schedule", CreatedAt: now.Add(-40 * 24 * time.Hour)},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := neverSucceededIsOverdue(tc.job, now); got != tc.want {
				t.Errorf("neverSucceededIsOverdue() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildSummary_NeverSucceededOverdueJobs(t *testing.T) {
	f := newCheckInFixture(t)
	now := checkInNow // 2026-12-13 12:00 local; daily schedule runs at 02:00 local

	overdue := f.job("Never ran", nil)
	failingOnly := f.job("Always fails", nil)
	f.run(failingOnly, "failed", 6*time.Hour, nil)
	brandNew := f.job("Brand new", nil)
	disabled := f.job("Disabled", func(j *db.Job) { j.Enabled = false })
	manual := f.job("Manual", func(j *db.Job) { j.Schedule = "" })
	replicated := f.job("Replicated", nil)
	if _, err := f.d.Exec(`UPDATE jobs SET source_id = 7 WHERE id = ?`, replicated); err != nil {
		t.Fatal(err)
	}
	legacy := f.job("Legacy", func(j *db.Job) { j.JobKind = db.JobKindLegacyHistory })
	backedUp := f.job("Old backup", nil)
	f.run(backedUp, "completed", 4*24*time.Hour, nil)

	for id, created := range map[int64]time.Time{
		overdue:     time.Date(2026, time.December, 12, 1, 0, 0, 0, time.Local), // first run 12th 02:00, +24h = 13th 02:00 < now
		failingOnly: time.Date(2026, time.December, 10, 9, 0, 0, 0, time.Local),
		brandNew:    time.Date(2026, time.December, 12, 3, 0, 0, 0, time.Local), // first run 13th 02:00, +24h = 14th 02:00 > now
		disabled:    now.Add(-90 * 24 * time.Hour),
		manual:      now.Add(-90 * 24 * time.Hour),
		replicated:  now.Add(-90 * 24 * time.Hour),
		legacy:      now.Add(-90 * 24 * time.Hour),
	} {
		if _, err := f.d.Exec(`UPDATE jobs SET created_at = ? WHERE id = ?`, created.UTC(), id); err != nil {
			t.Fatal(err)
		}
	}

	sum, err := BuildSummary(context.Background(), f.d, now)
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	raw, err := json.Marshal(sum["stale_jobs"])
	if err != nil {
		t.Fatalf("marshal stale_jobs: %v", err)
	}
	var got []map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal stale_jobs: %v", err)
	}

	byName := make(map[string]map[string]any, len(got))
	for _, entry := range got {
		byName[entry["name"].(string)] = entry
	}

	if len(byName) != 3 {
		t.Fatalf("stale_jobs = %s, want exactly Never ran, Always fails, and Old backup", raw)
	}
	for _, name := range []string{"Never ran", "Always fails"} {
		entry, ok := byName[name]
		if !ok {
			t.Errorf("missing expected overdue job %q in %s", name, raw)
			continue
		}
		if entry["last_success_at"] != nil {
			t.Errorf("job %q last_success_at = %#v, want null", name, entry["last_success_at"])
		}
		if entry["enabled"] != true {
			t.Errorf("job %q enabled = %#v, want true", name, entry["enabled"])
		}
	}
	if oldEntry, ok := byName["Old backup"]; !ok {
		t.Errorf("missing expected stale job Old backup in %s", raw)
	} else if _, isStr := oldEntry["last_success_at"].(string); !isStr {
		t.Errorf("Old backup last_success_at = %#v, want RFC3339 string", oldEntry["last_success_at"])
	}
}

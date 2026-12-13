package scheduler

import (
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// A Job's drill_schedule registers its own entry, independent of the backup
// schedule, that hands the Job to the drill runner (#795). Disabled Jobs,
// Imported History Jobs and empty schedules register nothing, and Reload
// replaces the entries.
func TestDrillScheduleEntries(t *testing.T) {
	d := testDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "d", Type: "local", Config: "{}"})
	weekly, _ := d.CreateJob(db.Job{Name: "weekly", Enabled: true, StorageDestID: destID, DrillSchedule: "0 5 * * 0"})
	lastDay, _ := d.CreateJob(db.Job{Name: "lastday", Enabled: true, StorageDestID: destID, DrillSchedule: "0 5 L * *"})
	_, _ = d.CreateJob(db.Job{Name: "manual", Enabled: true, StorageDestID: destID})
	_, _ = d.CreateJob(db.Job{Name: "off", Enabled: false, StorageDestID: destID, DrillSchedule: "0 5 * * 0"})
	_, _ = d.CreateJob(db.Job{Name: "imported", JobKind: db.JobKindLegacyHistory, StorageDestID: destID, DrillSchedule: "0 5 * * 0"})

	var drilled []int64
	s := New(d, func(int64) { t.Fatal("a drill schedule started a backup") })
	s.SetDrillRunner(func(id int64) { drilled = append(drilled, id) })
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if len(s.drillEntries) != 2 || len(s.entries) != 0 {
		t.Fatalf("drill entries = %d, backup entries = %d", len(s.drillEntries), len(s.entries))
	}
	// Starting never fires a drill: a schedule missed while Vault was down
	// waits for its next time instead of running on start-up.
	if len(drilled) != 0 {
		t.Fatalf("drills fired on start: %v", drilled)
	}
	if next := s.cron.Entry(s.drillEntries[weekly]).Next; !next.After(time.Now()) {
		t.Fatalf("next weekly drill = %v", next)
	}

	s.mu.Lock()
	runEntry(s, s.drillEntries[weekly])
	runEntry(s, s.drillEntries[lastDay])
	s.mu.Unlock()
	want := 1
	if isLastDayOfMonth(time.Now()) {
		want = 2
	}
	if len(drilled) != want || drilled[0] != weekly {
		t.Fatalf("drilled = %v", drilled)
	}

	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if len(s.drillEntries) != 2 {
		t.Fatalf("after reload: %d drill entries", len(s.drillEntries))
	}
}

// Without a drill runner (a read-only replica) nothing is registered, and an
// unparseable schedule is skipped.
func TestDrillScheduleWithoutRunnerOrValidSpec(t *testing.T) {
	d := testDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "d", Type: "local", Config: "{}"})
	_, _ = d.CreateJob(db.Job{Name: "weekly", Enabled: true, StorageDestID: destID, DrillSchedule: "0 5 * * 0"})
	s := New(d, func(int64) {})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if len(s.drillEntries) != 0 {
		t.Fatal("registered drills without a runner")
	}
	s.SetDrillRunner(func(int64) {})
	s.addDrillJob(db.Job{ID: 9, Name: "bad", DrillSchedule: "not a cron"})
	s.addDrillJob(db.Job{ID: 10, Name: "bad", DrillSchedule: "61 2 L * *"})
	if len(s.drillEntries) != 0 {
		t.Fatal("bad drill schedule registered")
	}
}

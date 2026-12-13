package health

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
)

// dbBackedJob creates a Job with one DB-backed item: an item whose backup
// recorded a Database Dump sample.
func dbBackedJob(t *testing.T, d *db.DB, name string, items ...string) int64 {
	t.Helper()
	jobID, err := d.CreateJob(db.Job{Name: name, BackupTypeChain: "full", StorageDestID: newDest(t, d, name+"-dest", "local", nil)})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success"})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: it}); err != nil {
			t.Fatal(err)
		}
		if err := d.RecordDBDumpSample(db.DBDumpSample{JobID: jobID, RunID: runID, ItemName: it, Kind: "sqlite", UncompressedBytes: 4096}); err != nil {
			t.Fatal(err)
		}
	}
	return jobID
}

// recordDrill stores a finished drill of jobID with one row per item status.
func recordDrill(t *testing.T, d *db.DB, jobID int64, at time.Time, rows map[string]string) {
	t.Helper()
	ctx := context.Background()
	id, err := d.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: jobID, Trigger: db.DrillTriggerManual, Status: db.DrillStatusRunning, StartedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	for item, status := range rows {
		if _, err := d.AddRestoreDrillItem(ctx, db.RestoreDrillItem{DrillRunID: id, ItemName: item, DBEngine: "sqlite", Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.FinishRestoreDrillRun(ctx, id, db.DrillStatusPartial, "", db.RestoreDrillCounts{}, at, time.Second); err != nil {
		t.Fatal(err)
	}
}

func summaryOf(t *testing.T, d *db.DB, opts ...SummaryOption) map[string]any {
	t.Helper()
	sum, err := BuildSummary(context.Background(), d, checklistNow, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func hasStep(cl SetupChecklist, id string) bool {
	for _, s := range cl.Steps {
		if s.ID == id {
			return true
		}
	}
	return false
}

// With no DB-backed item the drill counts are zero and step 6 is left out.
func TestDrillSummaryWithoutDatabaseDumps(t *testing.T) {
	d := openOffsiteDB(t)
	cleanBackup(t, d, db.Job{Name: "appdata", Enabled: true, Schedule: "@daily"})
	sum := summaryOf(t, d)
	if sum["drills_passing"] != 0 || sum["drills_failing"] != 0 || sum["last_drill_at"] != (*time.Time)(nil) {
		t.Fatalf("drill fields = %v %v %v", sum["drills_passing"], sum["drills_failing"], sum["last_drill_at"])
	}
	cl := sum["setup_checklist"].(SetupChecklist)
	if hasStep(cl, "first_restore_drill") || cl.TotalSteps != 5 {
		t.Fatalf("checklist = %+v", cl)
	}
}

// Counts follow each item's latest drill; step 6 completes on the first
// passed drill and stays complete when a later drill fails.
func TestDrillSummaryCountsAndStepSix(t *testing.T) {
	d := openOffsiteDB(t)
	jobID := dbBackedJob(t, d, "dbs", "plex", "nextcloud", "home")

	cl := summaryOf(t, d)["setup_checklist"].(SetupChecklist)
	if !hasStep(cl, "first_restore_drill") || cl.TotalSteps != 6 || stepComplete(t, cl, "first_restore_drill") {
		t.Fatalf("before any drill: %+v", cl)
	}
	last := cl.Steps[len(cl.Steps)-1]
	if last.ID != "first_restore_drill" || last.Title != "First Restore Drill verified" || last.Href != "/recovery/drills" || last.Action == "" || last.Description == "" {
		t.Fatalf("step 6 = %+v", last)
	}

	t1 := checklistNow.Add(-48 * time.Hour)
	t2 := checklistNow.Add(-time.Hour)
	recordDrill(t, d, jobID, t1, map[string]string{"plex": db.DrillItemPassed, "nextcloud": db.DrillItemPassed})
	recordDrill(t, d, jobID, t2, map[string]string{"nextcloud": db.DrillItemFailed, "home": db.DrillItemSkippedImageMissing})

	sum := summaryOf(t, d)
	if sum["drills_passing"] != 1 || sum["drills_failing"] != 1 {
		t.Fatalf("passing %v failing %v, want 1 and 1", sum["drills_passing"], sum["drills_failing"])
	}
	if at, ok := sum["last_drill_at"].(*time.Time); !ok || at == nil || !at.Equal(t2) {
		t.Fatalf("last_drill_at = %v", sum["last_drill_at"])
	}
	if cl := sum["setup_checklist"].(SetupChecklist); !stepComplete(t, cl, "first_restore_drill") {
		t.Fatalf("step 6 not complete after a passed drill: %+v", cl)
	}
}

// Sites that completed the five Milestone 1 steps before step 6 existed see
// the checklist again until their first Restore Drill passes; a dismissed
// checklist stays hidden.
func TestStepSixReopensACompletedChecklist(t *testing.T) {
	d := openOffsiteDB(t)
	completeEverything(t, d)
	if cl := checklistOf(t, d); !cl.AllComplete || !cl.Collapsed || cl.CompletedAt == nil {
		t.Fatalf("five steps = %+v", cl)
	}
	completedAt := checklistOf(t, d).CompletedAt

	jobID := dbBackedJob(t, d, "dbs", "plex")
	cl := checklistOf(t, d)
	if cl.AllComplete || cl.Collapsed || cl.CompletedSteps != 5 || cl.TotalSteps != 6 {
		t.Fatalf("with a pending step 6 = %+v", cl)
	}
	if cl.CompletedAt == nil || !cl.CompletedAt.Equal(*completedAt) {
		t.Fatalf("completion time changed: %v", cl.CompletedAt)
	}

	setSetting(t, d, SetupChecklistDismissedSetting, "true")
	if cl := checklistOf(t, d); !cl.Collapsed {
		t.Fatalf("dismissed = %+v", cl)
	}
	setSetting(t, d, SetupChecklistDismissedSetting, "false")

	recordDrill(t, d, jobID, checklistNow.Add(-time.Hour), map[string]string{"plex": db.DrillItemPassed})
	if cl := checklistOf(t, d); !cl.AllComplete || !cl.Collapsed {
		t.Fatalf("after the first passed drill = %+v", cl)
	}
}

// A regression of an earlier step still does not reopen a completed
// checklist while step 6 is met.
func TestStepSixDoesNotReopenForEarlierRegressions(t *testing.T) {
	d := openOffsiteDB(t)
	ch := completeEverything(t, d)
	jobID := dbBackedJob(t, d, "dbs", "plex")
	recordDrill(t, d, jobID, checklistNow.Add(-time.Hour), map[string]string{"plex": db.DrillItemPassed})
	if cl := checklistOf(t, d); !cl.AllComplete || cl.CompletedAt == nil {
		t.Fatalf("all six = %+v", cl)
	}
	if _, err := d.DeleteNotificationChannel(ch.ID); err != nil {
		t.Fatal(err)
	}
	if cl := checklistOf(t, d); cl.AllComplete || !cl.Collapsed {
		t.Fatalf("regression = %+v", cl)
	}
}

// An unreadable drill history leaves the counts at zero and step 6 out.
func TestDrillSummaryToleratesUnreadableHistory(t *testing.T) {
	d := openOffsiteDB(t)
	dbBackedJob(t, d, "dbs", "plex")
	if _, err := d.Exec(`DROP TABLE restore_drill_items`); err != nil {
		t.Fatal(err)
	}
	sum := summaryOf(t, d)
	if sum["drills_passing"] != 0 || sum["drills_failing"] != 0 || hasStep(sum["setup_checklist"].(SetupChecklist), "first_restore_drill") {
		t.Fatalf("summary = %v", sum)
	}
}

// A Database Dump kind with no drill kind (an engine a later milestone adds
// before its drill) never shows step 6, never reopens a completed checklist
// and is counted in no drill figure: no drill could ever pass it.
func TestDumpKindWithoutDrillIsLeftOut(t *testing.T) {
	d := openOffsiteDB(t)
	completeEverything(t, d)
	jobID := dbBackedJob(t, d, "dbs", "influx")
	if _, err := d.Exec(`UPDATE db_dump_samples SET kind = 'influxdb' WHERE job_id = ?`, jobID); err != nil {
		t.Fatal(err)
	}
	if cl := checklistOf(t, d); !cl.AllComplete || hasStep(cl, "first_restore_drill") || cl.TotalSteps != 5 {
		t.Fatalf("undrillable dump changed the checklist: %+v", cl)
	}
	sum := summaryOf(t, d)
	if sum["drills_passing"] != 0 || sum["drills_failing"] != 0 {
		t.Fatalf("drill figures = %v %v", sum["drills_passing"], sum["drills_failing"])
	}
	// Every kind this build drills still opens step 6.
	for _, kind := range drill.Engines() {
		if _, err := d.Exec(`UPDATE db_dump_samples SET kind = ? WHERE job_id = ?`, kind, jobID); err != nil {
			t.Fatal(err)
		}
		if cl := checklistOf(t, d); !hasStep(cl, "first_restore_drill") {
			t.Fatalf("%s dump did not show step 6: %+v", kind, cl)
		}
	}
}

// With Restore Drills turned off (#855) the summary stops counting them and
// step 6 is hidden; turning them on brings both back.
func TestDrillSummaryWhenDrillsAreOff(t *testing.T) {
	d := openOffsiteDB(t)
	jobID := dbBackedJob(t, d, "dbs", "plex")
	recordDrill(t, d, jobID, checklistNow.Add(-time.Hour), map[string]string{"plex": db.DrillItemFailed})
	if err := d.SetSetting(drill.SettingEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	sum := summaryOf(t, d)
	if sum["drills_passing"] != 0 || sum["drills_failing"] != 0 || sum["last_drill_at"] != (*time.Time)(nil) {
		t.Fatalf("drill fields = %v %v %v", sum["drills_passing"], sum["drills_failing"], sum["last_drill_at"])
	}
	if cl := sum["setup_checklist"].(SetupChecklist); hasStep(cl, "first_restore_drill") {
		t.Fatalf("step 6 shown with drills off: %+v", cl)
	}
	if err := d.SetSetting(drill.SettingEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	if sum := summaryOf(t, d); sum["drills_failing"] != 1 || !hasStep(sum["setup_checklist"].(SetupChecklist), "first_restore_drill") {
		t.Fatalf("drills back on: %v", sum["drills_failing"])
	}
}

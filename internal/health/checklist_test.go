package health

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/testutil"
)

var checklistNow = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// checklistOf builds the summary and returns its Setup Readiness Checklist.
func checklistOf(t *testing.T, d *db.DB, opts ...SummaryOption) SetupChecklist {
	t.Helper()
	sum, err := BuildSummary(context.Background(), d, checklistNow, opts...)
	if err != nil {
		t.Fatal(err)
	}
	cl, ok := sum["setup_checklist"].(SetupChecklist)
	if !ok {
		t.Fatalf("setup_checklist = %T, want SetupChecklist", sum["setup_checklist"])
	}
	return cl
}

func stepComplete(t *testing.T, cl SetupChecklist, id string) bool {
	t.Helper()
	for _, s := range cl.Steps {
		if s.ID == id {
			return s.Complete
		}
	}
	t.Fatalf("step %q missing from %+v", id, cl.Steps)
	return false
}

// cleanBackup records a finished, successful Backup Run with a Restore
// Point for a new Job on a local Destination.
func cleanBackup(t *testing.T, d *db.DB, job db.Job) {
	t.Helper()
	if job.StorageDestID == 0 {
		job.StorageDestID = newDest(t, d, job.Name+"-dest", "local", nil)
	}
	create := d.CreateJob
	if job.SourceID != 0 {
		create = d.CreateReplicatedJob
	}
	jobID, err := create(job)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateJobRun(db.JobRun{ID: runID, Status: "success"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
}

func setSetting(t *testing.T, d *db.DB, key, value string) {
	t.Helper()
	if err := d.SetSetting(key, value); err != nil {
		t.Fatal(err)
	}
}

func addChannel(t *testing.T, d *db.DB) db.NotificationChannel {
	t.Helper()
	ch, err := d.CreateNotificationChannel(db.NotificationChannel{Name: "ntfy", Type: "ntfy", Enabled: true, Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

// completeEverything meets all five Milestone 1 steps.
func completeEverything(t *testing.T, d *db.DB) db.NotificationChannel {
	t.Helper()
	cleanBackup(t, d, db.Job{Name: "appdata", Enabled: true, Schedule: "@daily"})
	setSetting(t, d, OffsiteAcknowledgedSetting, "true")
	ch := addChannel(t, d)
	setSetting(t, d, db.DRKitExportedAtSetting, checklistNow.Add(-time.Hour).Format(time.RFC3339))
	return ch
}

func TestChecklistFreshInstallListsFiveStepsInOrder(t *testing.T) {
	cl := checklistOf(t, openOffsiteDB(t))
	want := []struct{ id, href string }{
		{"first_clean_backup", "/jobs"},
		{"offsite_copy", "/storage"},
		{"alerts", "/settings/notifications"},
		{"recovery_key", "/settings/security"},
		{"dr_kit", "/recovery/dr-kit"},
	}
	if len(cl.Steps) != len(want) {
		t.Fatalf("steps = %+v, want %d", cl.Steps, len(want))
	}
	for i, w := range want {
		s := cl.Steps[i]
		if s.ID != w.id || s.Href != w.href || s.Title == "" || s.Description == "" || s.Action == "" {
			t.Errorf("step %d = %+v, want id %q href %q with text", i, s, w.id, w.href)
		}
	}
	// No dedup Destination means vault.key isn't the only key, so the
	// recovery key step is already met on a fresh install.
	if cl.CompletedSteps != 1 || !stepComplete(t, cl, "recovery_key") {
		t.Fatalf("fresh install = %+v, want only recovery_key complete", cl)
	}
	if cl.TotalSteps != 5 || cl.AllComplete || cl.Collapsed || cl.Dismissed || cl.CompletedAt != nil {
		t.Fatalf("fresh install state = %+v", cl)
	}
}

func TestChecklistFirstCleanBackupStep(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, d *db.DB)
		want bool
	}{
		{"successful run with a Restore Point", func(t *testing.T, d *db.DB) {
			cleanBackup(t, d, db.Job{Name: "j", Enabled: true, Schedule: "@daily"})
		}, true},
		{"Restore Point from a run that never finished", func(t *testing.T, d *db.DB) {
			backUpTo(t, d, "j", newDest(t, d, "local", "local", nil), 1) // run never finished
		}, false},
		{"successful run whose Restore Points were pruned", func(t *testing.T, d *db.DB) {
			destID := newDest(t, d, "local", "local", nil)
			jobID, _ := d.CreateJob(db.Job{Name: "j", Enabled: true, StorageDestID: destID})
			runID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running"})
			if err := d.UpdateJobRun(db.JobRun{ID: runID, Status: "success"}); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"Imported History Job", func(t *testing.T, d *db.DB) {
			cleanBackup(t, d, db.Job{Name: "imported", JobKind: db.JobKindLegacyHistory})
		}, false},
		{"Replicated Job", func(t *testing.T, d *db.DB) {
			testutil.AddReplicationSource(t, d, 7)
			cleanBackup(t, d, db.Job{Name: "replica", Enabled: true, SourceID: 7})
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := openOffsiteDB(t)
			tc.seed(t, d)
			if got := stepComplete(t, checklistOf(t, d), "first_clean_backup"); got != tc.want {
				t.Fatalf("first_clean_backup = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestChecklistOffsiteStep(t *testing.T) {
	d := openOffsiteDB(t)
	backUpTo(t, d, "local", newDest(t, d, "local", "local", nil), 1)
	if stepComplete(t, checklistOf(t, d), "offsite_copy") {
		t.Fatal("local-only backups met the offsite step")
	}
	backUpTo(t, d, "s3", newDest(t, d, "s3", "s3", nil), 1)
	if !stepComplete(t, checklistOf(t, d), "offsite_copy") {
		t.Fatal("an offsite Restore Point did not meet the offsite step")
	}

	ack := openOffsiteDB(t)
	setSetting(t, ack, OffsiteAcknowledgedSetting, "true")
	if !stepComplete(t, checklistOf(t, ack), "offsite_copy") {
		t.Fatal("an acknowledged external copy did not meet the offsite step")
	}
}

func TestChecklistAlertsStep(t *testing.T) {
	d := openOffsiteDB(t)
	if stepComplete(t, checklistOf(t, d), "alerts") {
		t.Fatal("the built-in Unraid channel alone met the alerts step")
	}
	ch := addChannel(t, d)
	if !stepComplete(t, checklistOf(t, d), "alerts") {
		t.Fatal("an enabled channel did not meet the alerts step")
	}
	ch.Enabled = false
	if err := d.UpdateNotificationChannel(ch); err != nil {
		t.Fatal(err)
	}
	if stepComplete(t, checklistOf(t, d), "alerts") {
		t.Fatal("a disabled channel met the alerts step")
	}

	if _, err := d.SaveDeadMansSwitch(db.DeadMansSwitch{Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.invalid/ping"}`, Interval: "15m"}); err != nil {
		t.Fatal(err)
	}
	if !stepComplete(t, checklistOf(t, d), "alerts") {
		t.Fatal("an enabled Global Dead Man's Switch did not meet the alerts step")
	}
}

func TestChecklistRecoveryKeyStep(t *testing.T) {
	d := openOffsiteDB(t)
	dedupID, err := d.CreateStorageDestination(db.StorageDestination{Name: "dedup", Type: "local", Config: "{}", DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cleanBackup(t, d, db.Job{Name: "j", Enabled: true, StorageDestID: dedupID})
	if stepComplete(t, checklistOf(t, d), "recovery_key") {
		t.Fatal("recovery_key complete while server_key_at_risk")
	}
	if err := RecordServerKeyCopy(d, []byte("0123456789abcdef0123456789abcdef"), checklistNow); err != nil {
		t.Fatal(err)
	}
	if !stepComplete(t, checklistOf(t, d), "recovery_key") {
		t.Fatal("a recorded vault.key copy did not meet the recovery key step")
	}
}

func TestChecklistDRKitStep(t *testing.T) {
	d := openOffsiteDB(t)
	setSetting(t, d, db.DRKitExportedAtSetting, "not a time")
	if stepComplete(t, checklistOf(t, d), "dr_kit") {
		t.Fatal("a malformed export time met the DR Kit step")
	}
	setSetting(t, d, db.DRKitExportedAtSetting, checklistNow.Format(time.RFC3339))
	if !stepComplete(t, checklistOf(t, d), "dr_kit") {
		t.Fatal("a recorded export did not meet the DR Kit step")
	}
}

func TestChecklistCompletionIsPersistedAndSurvivesRegressions(t *testing.T) {
	d := openOffsiteDB(t)
	ch := completeEverything(t, d)

	cl := checklistOf(t, d)
	if !cl.AllComplete || !cl.Collapsed || cl.CompletedSteps != 5 || cl.CompletedAt == nil || !cl.CompletedAt.Equal(checklistNow) {
		t.Fatalf("all steps met = %+v, want complete, collapsed and recorded now", cl)
	}

	// A regression shows on the step but the card stays collapsed: the
	// dedicated warnings report it (no_offsite_copy, server_key_at_risk).
	setSetting(t, d, OffsiteAcknowledgedSetting, "false")
	ch.Enabled = false
	if err := d.UpdateNotificationChannel(ch); err != nil {
		t.Fatal(err)
	}
	cl = checklistOf(t, d)
	if cl.AllComplete || cl.CompletedSteps != 3 || !cl.Collapsed || cl.CompletedAt == nil {
		t.Fatalf("after regression = %+v, want 3 of 5, still collapsed", cl)
	}
	if stepComplete(t, cl, "offsite_copy") || stepComplete(t, cl, "alerts") {
		t.Fatalf("regressed steps still complete: %+v", cl.Steps)
	}
}

func TestChecklistCompletionTimeIsKeptOnLaterBuilds(t *testing.T) {
	d := openOffsiteDB(t)
	completeEverything(t, d)
	checklistOf(t, d)
	later, err := BuildSummary(context.Background(), d, checklistNow.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got := later["setup_checklist"].(SetupChecklist).CompletedAt; got == nil || !got.Equal(checklistNow) {
		t.Fatalf("completed_at = %v, want the first completion %v", got, checklistNow)
	}
}

func TestChecklistDismissal(t *testing.T) {
	d := openOffsiteDB(t)
	setSetting(t, d, SetupChecklistDismissedSetting, "true")
	cl := checklistOf(t, d)
	if !cl.Dismissed || !cl.Collapsed || cl.AllComplete || cl.CompletedAt != nil {
		t.Fatalf("dismissed = %+v, want collapsed but incomplete", cl)
	}

	// Steps keep auto-completing after dismissal.
	cleanBackup(t, d, db.Job{Name: "j", Enabled: true})
	if cl := checklistOf(t, d); !stepComplete(t, cl, "first_clean_backup") || !cl.Collapsed {
		t.Fatalf("after dismissal = %+v", cl)
	}

	setSetting(t, d, SetupChecklistDismissedSetting, "false")
	if cl := checklistOf(t, d); cl.Dismissed || cl.Collapsed {
		t.Fatalf("un-dismissed = %+v, want shown", cl)
	}
}

func TestChecklistReadOnlyReplicaNeverRecordsCompletion(t *testing.T) {
	d := openOffsiteDB(t)
	completeEverything(t, d)
	cl := checklistOf(t, d, WithReadOnly(true))
	if !cl.AllComplete || !cl.Collapsed || cl.CompletedAt != nil {
		t.Fatalf("replica = %+v, want complete and collapsed but not recorded", cl)
	}
	if v, _ := d.GetSetting(SetupChecklistCompletedSetting, ""); v != "" {
		t.Fatalf("replica wrote %s = %q", SetupChecklistCompletedSetting, v)
	}
}

func TestChecklistMalformedCompletionRecordIsReplaced(t *testing.T) {
	d := openOffsiteDB(t)
	setSetting(t, d, SetupChecklistCompletedSetting, "garbage")
	if cl := checklistOf(t, d); cl.Collapsed || cl.CompletedAt != nil {
		t.Fatalf("malformed record = %+v, want not collapsed", cl)
	}
	completeEverything(t, d)
	if cl := checklistOf(t, d); cl.CompletedAt == nil || !cl.CompletedAt.Equal(checklistNow) {
		t.Fatalf("completed_at = %v, want %v", cl.CompletedAt, checklistNow)
	}
}

// Unreadable state keeps each flag at its safe default: shown, incomplete
// and unrecorded, and the rest of the summary is unaffected.
func TestChecklistToleratesUnreadableState(t *testing.T) {
	d := openOffsiteDB(t)
	if _, err := d.Exec(`DROP TABLE settings`); err != nil {
		t.Fatal(err)
	}
	cl := buildChecklist(d, checklistFacts{true, true, true, true, drKitExported(d), false, false}, false, checklistNow)
	if cl.AllComplete || stepComplete(t, cl, "dr_kit") || cl.Dismissed || cl.Collapsed || cl.CompletedAt != nil {
		t.Fatalf("unreadable settings = %+v", cl)
	}
	all := buildChecklist(d, checklistFacts{true, true, true, true, true, false, false}, false, checklistNow)
	if !all.AllComplete || !all.Collapsed || all.CompletedAt != nil {
		t.Fatalf("unwritable completion = %+v, want complete and collapsed but unrecorded", all)
	}
}

func TestChecklistAlertsStepWhenChannelsCannotBeCounted(t *testing.T) {
	d := openOffsiteDB(t)
	if _, err := d.Exec(`ALTER TABLE notification_channels RENAME TO notification_channels_gone`); err != nil {
		t.Fatal(err)
	}
	if stepComplete(t, checklistOf(t, d), "alerts") {
		t.Fatal("alerts complete although channels could not be counted")
	}
}

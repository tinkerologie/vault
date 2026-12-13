package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A drill item records whether it ran the operator's custom drill image
// (#855), and the item status carries it to the Disaster Recovery page.
func TestRestoreDrillItemCustomImage(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	run, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: run, ItemName: "pg", DBEngine: "postgres", Status: DrillItemPassed,
		ImageRef: "postgres:17 (image 111111111111)", CustomImage: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishRestoreDrillRun(ctx, run, DrillStatusPassed, "1 of 1 passed", RestoreDrillCounts{Total: 1, Passed: 1}, time.Now(), time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetRestoreDrillRun(ctx, run)
	if err != nil || len(got.Items) != 1 || !got.Items[0].CustomImage {
		t.Fatalf("run = %+v, %v", got, err)
	}
	st, err := d.ListDrillItemStatuses(ctx)
	if err != nil || len(st) != 1 || st[0].Latest == nil || !st[0].Latest.CustomImage {
		t.Fatalf("statuses = %+v, %v", st, err)
	}
}

// An upgraded database gets the column; existing rows read as not custom,
// and reopening is a no-op.
func TestRestoreDrillItemCustomImageUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	run, err := d.CreateRestoreDrillRun(context.Background(), RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("ALTER TABLE restore_drill_items DROP COLUMN custom_image"); err != nil {
		t.Fatalf("dropping custom_image: %v", err)
	}
	if _, err := d.Exec("INSERT INTO restore_drill_items (drill_run_id, item_name, db_engine, status) VALUES (?, 'pg', 'postgres', 'passed')", run); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for pass := range 2 {
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		got, err := d2.GetRestoreDrillRun(context.Background(), run)
		if err != nil || len(got.Items) != 1 || got.Items[0].CustomImage {
			t.Fatalf("pass %d: run = %+v, %v", pass, got, err)
		}
		_ = d2.Close()
	}
}

// The Disaster Recovery page edits a Job's drill schedule alone (#855).
func TestUpdateJobDrillSchedule(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateJob(Job{Name: "db", BackupTypeChain: "full", Schedule: "0 2 * * *"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateJobDrillSchedule(context.Background(), id, "0 5 * * 0"); err != nil {
		t.Fatal(err)
	}
	j, err := d.GetJob(id)
	if err != nil || j.DrillSchedule != "0 5 * * 0" || j.Schedule != "0 2 * * *" {
		t.Fatalf("job = %+v, %v", j, err)
	}
	if err := d.UpdateJobDrillSchedule(context.Background(), id+100, ""); err != ErrNotFound {
		t.Fatalf("missing job: %v", err)
	}
}

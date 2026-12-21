package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A Drill Target is recorded with its confirmation, listed, found by name
// and removed; one container is designated at most once (#856).
func TestDrillTargetsAddListDelete(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	confirmed := time.Date(2026, 12, 21, 1, 2, 3, 0, time.UTC)
	id, err := d.AddDrillTarget(ctx, DrillTarget{ContainerName: "pg-drill", ContainerID: "abc123", DBKind: "postgres", ConfirmedAt: confirmed})
	if err != nil || id <= 0 {
		t.Fatalf("add = %d, %v", id, err)
	}
	if _, err := d.AddDrillTarget(ctx, DrillTarget{ContainerName: "pg-drill", ContainerID: "abc123", DBKind: "postgres", ConfirmedAt: confirmed}); !errors.Is(err, ErrDrillTargetExists) {
		t.Fatalf("second add = %v; want ErrDrillTargetExists", err)
	}
	if _, err := d.AddDrillTarget(ctx, DrillTarget{ContainerName: "x", ContainerID: "y", DBKind: "postgres"}); err == nil {
		t.Fatal("a target without a confirmation was recorded")
	}
	got, err := d.GetDrillTargetByName(ctx, "pg-drill")
	if err != nil || got.ID != id || got.ContainerID != "abc123" || got.DBKind != "postgres" || !got.ConfirmedAt.Equal(confirmed) {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := d.GetDrillTargetByName(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v; want ErrNotFound", err)
	}
	list, err := d.ListDrillTargets(ctx)
	if err != nil || len(list) != 1 || list[0].ContainerName != "pg-drill" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := d.DeleteDrillTarget(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteDrillTarget(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v; want ErrNotFound", err)
	}
	if list, _ := d.ListDrillTargets(ctx); len(list) != 0 {
		t.Fatalf("list after delete = %+v", list)
	}
}

// A drill item records the designated container it ran in, and the item
// status carries it to the Disaster Recovery page.
func TestRestoreDrillItemDesignatedContainer(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	run, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: run, ItemName: "pg", DBEngine: "postgres", Status: DrillItemPassed,
		DesignatedContainer: "pg-drill"}); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishRestoreDrillRun(ctx, run, DrillStatusPassed, "1 of 1 passed", RestoreDrillCounts{Total: 1, Passed: 1}, time.Now(), time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetRestoreDrillRun(ctx, run)
	if err != nil || len(got.Items) != 1 || got.Items[0].DesignatedContainer != "pg-drill" {
		t.Fatalf("run = %+v, %v", got, err)
	}
	st, err := d.ListDrillItemStatuses(ctx)
	if err != nil || len(st) != 1 || st[0].Latest == nil || st[0].Latest.DesignatedContainer != "pg-drill" {
		t.Fatalf("statuses = %+v, %v", st, err)
	}
}

// An upgraded database gets the table and the column; reopening is a no-op.
func TestDrillTargetMigrationIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("ALTER TABLE restore_drill_items DROP COLUMN designated_container"); err != nil {
		t.Fatalf("dropping designated_container: %v", err)
	}
	if _, err := d.Exec("DROP TABLE drill_targets"); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for pass := range 2 {
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		if _, err := d2.ListDrillTargets(context.Background()); err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		var n int
		if err := d2.QueryRow("SELECT count(*) FROM pragma_table_info('restore_drill_items') WHERE name = 'designated_container'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("reopen %d: designated_container columns = %d, %v", pass, n, err)
		}
		_ = d2.Close()
	}
}

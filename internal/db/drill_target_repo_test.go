package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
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

// A target is fetched by ID (#856).
func TestDrillTargetByID(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	id, err := d.AddDrillTarget(ctx, DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: "postgres", ConfirmedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.GetDrillTarget(ctx, id); err != nil || got.ContainerName != "pg-drill" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := d.GetDrillTarget(ctx, id+1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

// A drill item records whether the target's data was changed.
func TestRestoreDrillItemTargetChanged(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	run, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: run, ItemName: "pg", DBEngine: "postgres", Status: DrillItemPassed,
		DesignatedContainer: "pg-drill", TargetChanged: true, TargetCleanupFailed: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishRestoreDrillRun(ctx, run, DrillStatusPassed, "1 of 1 passed", RestoreDrillCounts{Total: 1, Passed: 1}, time.Now(), time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetRestoreDrillRun(ctx, run)
	if err != nil || len(got.Items) != 1 || !got.Items[0].TargetChanged || !got.Items[0].TargetCleanupFailed {
		t.Fatalf("run = %+v, %v", got, err)
	}
	st, err := d.ListDrillItemStatuses(ctx)
	if err != nil || len(st) != 1 || st[0].Latest == nil || !st[0].Latest.TargetChanged {
		t.Fatalf("statuses = %+v, %v", st, err)
	}
}

// Every Drill Target read and write reports a database error.
func TestDrillTargetRepoErrors(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	_ = d.Close()
	for name, err := range map[string]error{
		"add": func() error {
			_, err := d.AddDrillTarget(ctx, DrillTarget{ContainerName: "pg", ContainerID: "a", DBKind: "postgres", ConfirmedAt: time.Now()})
			return err
		}(),
		"list":   func() error { _, err := d.ListDrillTargets(ctx); return err }(),
		"byName": func() error { _, err := d.GetDrillTargetByName(ctx, "pg"); return err }(),
		"byID":   func() error { _, err := d.GetDrillTarget(ctx, 1); return err }(),
		"delete": d.DeleteDrillTarget(ctx, 1),
	} {
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s on a closed database = %v", name, err)
		}
	}
}

// Designating a Drill Target and a Job claiming the same container are
// mutually exclusive whatever the path, and concurrently exactly one wins
// (#856).
func TestDrillTargetAndJobItemAreExclusive(t *testing.T) {
	ctx := context.Background()
	target := func(name string) DrillTarget {
		return DrillTarget{ContainerName: name, ContainerID: "id-" + name, DBKind: "postgres", ConfirmedAt: time.Now()}
	}
	item := func(jobID int64, name string) JobItem {
		return JobItem{JobID: jobID, ItemType: "container", ItemName: name, ItemID: "id-" + name}
	}
	d := openDrillDB(t)
	jobID, _, _ := seedDrillJob(t, d, "apps")

	if _, err := d.AddDrillTarget(ctx, target("pg-drill")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(item(jobID, "pg-drill")); !errors.Is(err, ErrContainerIsDrillTarget) {
		t.Fatalf("job item for a target = %v", err)
	}
	if _, _, err := d.UpdateJobWithItems(ctx, jobID, Job{Name: "apps", BackupTypeChain: "full"}, []JobItem{item(jobID, "pg-drill")}, nil); !errors.Is(err, ErrContainerIsDrillTarget) {
		t.Fatalf("job save with a target = %v", err)
	}
	// A folder item of the same name is not a claim on the container.
	if _, err := d.AddJobItem(JobItem{JobID: jobID, ItemType: "folder", ItemName: "pg-drill", ItemID: "/mnt/x"}); err != nil {
		t.Fatalf("folder item = %v", err)
	}
	if _, err := d.AddJobItem(item(jobID, "postgres")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddDrillTarget(ctx, target("postgres")); !errors.Is(err, ErrDrillTargetBackedUp) {
		t.Fatalf("target for a backed-up container = %v", err)
	}

	for i := range 20 {
		name := fmt.Sprintf("race-%d", i)
		var wg sync.WaitGroup
		var targetErr, itemErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, targetErr = d.AddDrillTarget(ctx, target(name)) }()
		go func() { defer wg.Done(); _, itemErr = d.AddJobItem(item(jobID, name)) }()
		wg.Wait()
		if (targetErr == nil) == (itemErr == nil) {
			t.Fatalf("round %d: target %v, item %v; want exactly one to succeed", i, targetErr, itemErr)
		}
		if targetErr != nil && !errors.Is(targetErr, ErrDrillTargetBackedUp) || itemErr != nil && !errors.Is(itemErr, ErrContainerIsDrillTarget) {
			t.Fatalf("round %d: target %v, item %v", i, targetErr, itemErr)
		}
	}
}

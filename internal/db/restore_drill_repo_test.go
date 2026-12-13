package db

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openDrillDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func seedDrillJob(t *testing.T, d *DB, name string) (jobID, rpID int64, rpAt time.Time) {
	t.Helper()
	jobID, err := d.CreateJob(Job{Name: name, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "completed", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	rpID, err = d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "p/" + name})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatal(err)
	}
	return jobID, rpID, rp.CreatedAt
}

// drill records one finished drill with one item per status given.
func drill(t *testing.T, d *DB, jobID int64, rpID *int64, started time.Time, item, engine string, statuses ...string) int64 {
	t.Helper()
	ctx := context.Background()
	rpAt := started.Add(-time.Hour)
	id, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: rpID, RestorePointCreatedAt: &rpAt, StartedAt: started})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range statuses {
		if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: id, ItemName: item, DBEngine: engine, Status: s}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.FinishRestoreDrillRun(ctx, id, statuses[0], "", RestoreDrillCounts{Total: len(statuses)}, started.Add(time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRestoreDrillTablesOnUpgradedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// An older database: neither table exists, and a Job has history.
	for _, stmt := range []string{"DROP TABLE restore_drill_items", "DROP TABLE restore_drill_runs"} {
		if _, err := d.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	jobID, rpID, _ := seedDrillJob(t, d, "old")
	_ = d.Close()
	for pass := range 2 { // the second open proves the migration is idempotent
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		runs, err := d2.ListRestoreDrillRunsForJob(context.Background(), jobID, 10)
		if err != nil || len(runs) != pass { // pass 0 records one drill below
			t.Fatalf("pass %d: drills %v (%v)", pass, runs, err)
		}
		rp, err := d2.GetRestorePoint(rpID)
		if err != nil || rp.JobID != jobID {
			t.Fatalf("pass %d: existing Restore Point changed: %+v %v", pass, rp, err)
		}
		id := drill(t, d2, jobID, &rpID, time.Now(), "plex", "sqlite", DrillItemPassed)
		got, err := d2.GetRestoreDrillRun(context.Background(), id)
		if err != nil || got.Trigger != DrillTriggerManual || len(got.Items) != 1 {
			t.Fatalf("pass %d: round trip %+v %v", pass, got, err)
		}
		_ = d2.Close()
	}
}

func TestRestoreDrillRunRoundTrip(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, rpAt := seedDrillJob(t, d, "apps")
	started := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	id, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID, RestorePointCreatedAt: &rpAt, Trigger: DrillTriggerScheduled, StartedAt: started})
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.GetRestoreDrillRun(ctx, id)
	if err != nil || run.Status != DrillStatusRunning || run.CompletedAt != nil || run.Trigger != DrillTriggerScheduled {
		t.Fatalf("running drill = %+v, %v", run, err)
	}
	if !run.StartedAt.Equal(started) {
		t.Errorf("started_at = %v, want %v", run.StartedAt, started)
	}
	long := strings.Repeat("é", 4000) // 8000 bytes, cut on a rune boundary
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: id, ItemName: "plex", DBEngine: "sqlite", Status: DrillItemFailed,
		ProbeDetail: "1 database", ErrorSummary: long, DurationMS: 42, UsedTagFallback: true, OOMKilled: true, ImageRef: "sha256:x"}); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishRestoreDrillRun(ctx, id, DrillStatusFailed, "1 of 1 failed", RestoreDrillCounts{Total: 1, Failed: 1}, time.Now(), 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// A second finish is a no-op: a drill is finished once.
	if err := d.FinishRestoreDrillRun(ctx, id, DrillStatusPassed, "late", RestoreDrillCounts{}, time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	run, err = d.GetRestoreDrillRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != DrillStatusFailed || run.Summary != "1 of 1 failed" || run.ItemsFailed != 1 || run.ItemsTotal != 1 || run.DurationMS != 1500 || run.CompletedAt == nil {
		t.Fatalf("finished drill = %+v", run)
	}
	if run.RestorePointID == nil || *run.RestorePointID != rpID || run.RestorePointCreatedAt == nil {
		t.Fatalf("restore point link = %v %v", run.RestorePointID, run.RestorePointCreatedAt)
	}
	it := run.Items[0]
	if it.Status != DrillItemFailed || !it.UsedTagFallback || !it.OOMKilled || it.ImageRef != "sha256:x" || it.DurationMS != 42 {
		t.Fatalf("item = %+v", it)
	}
	if len(it.ErrorSummary) > maxDrillDetailBytes || !strings.HasPrefix(long, it.ErrorSummary) {
		t.Fatalf("error summary not bounded on a rune boundary: %d bytes", len(it.ErrorSummary))
	}

	if err := d.FinishRestoreDrillRun(ctx, id, DrillStatusRunning, "", RestoreDrillCounts{}, time.Now(), 0); err == nil {
		t.Error("finishing with running must fail")
	}
	if _, err := d.GetRestoreDrillRun(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing drill = %v, want ErrNotFound", err)
	}
	if _, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{}); err == nil {
		t.Error("a drill without a Job must be refused")
	}
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: id}); err == nil {
		t.Error("an item without a name and status must be refused")
	}
}

func TestRestoreDrillOutlivesItsRestorePoint(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	id := drill(t, d, jobID, &rpID, time.Now(), "plex", "sqlite", DrillItemPassed)
	if err := d.DeleteRestorePoint(rpID); err != nil {
		t.Fatal(err)
	}
	run, err := d.GetRestoreDrillRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if run.RestorePointID != nil || run.RestorePointCreatedAt == nil {
		t.Fatalf("after retention removed the point: id=%v at=%v, want nil and kept", run.RestorePointID, run.RestorePointCreatedAt)
	}
	// Deleting the Job removes its drills.
	if err := d.DeleteJob(jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRestoreDrillRun(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("drill of a deleted Job = %v", err)
	}
}

func TestListRestoreDrillRunsForJob(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	other, _, _ := seedDrillJob(t, d, "other")
	first := drill(t, d, jobID, &rpID, time.Now().Add(-time.Hour), "plex", "sqlite", DrillItemPassed)
	second := drill(t, d, jobID, &rpID, time.Now(), "plex", "sqlite", DrillItemFailed)
	drill(t, d, other, nil, time.Now(), "x", "sqlite", DrillItemPassed)
	runs, err := d.ListRestoreDrillRunsForJob(ctx, jobID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].ID != second || runs[1].ID != first || runs[0].Items != nil {
		t.Fatalf("runs = %+v", runs)
	}
	if runs, _ := d.ListRestoreDrillRunsForJob(ctx, jobID, 1); len(runs) != 1 {
		t.Fatalf("limit ignored: %d", len(runs))
	}
}

func TestListDrillItemStatuses(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	// Dump samples name the DB-backed items; only existing Jobs count.
	for i, item := range []string{"plex", "sonarr"} {
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: jobID, RunID: int64(10 + i), ItemName: item, Kind: "sqlite", UncompressedBytes: 1 << 20}); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	drill(t, d, jobID, &rpID, old, "plex", "sqlite", DrillItemPassed)
	drill(t, d, jobID, &rpID, time.Now().Add(-time.Hour), "plex", "sqlite", DrillItemFailed)
	// A drill still running is not an outcome yet.
	running, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: running, ItemName: "plex", DBEngine: "sqlite", Status: DrillItemPassed}); err != nil {
		t.Fatal(err)
	}
	// An item drilled but with no dump sample still appears.
	drill(t, d, jobID, &rpID, time.Now(), "vaultwarden", "sqlite", DrillItemPassed)

	got, err := d.ListDrillItemStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]DrillItemStatus{}
	for _, s := range got {
		byName[s.ItemName] = s
	}
	if len(got) != 3 {
		t.Fatalf("statuses = %+v", got)
	}
	plex := byName["plex"]
	if plex.DumpKind != "sqlite" || plex.JobName != "apps" || plex.Latest == nil || plex.Latest.Status != DrillItemFailed {
		t.Fatalf("plex latest = %+v", plex)
	}
	if plex.LastPassed == nil || plex.LastPassed.Status != DrillItemPassed || plex.LastPassed.RestorePointCreatedAt == nil {
		t.Fatalf("plex last passed = %+v", plex.LastPassed)
	}
	if len(plex.Engines) != 1 || plex.Engines[0].Status != DrillItemFailed {
		t.Fatalf("plex engines = %+v", plex.Engines)
	}
	if s := byName["sonarr"]; s.Latest != nil || s.LastPassed != nil || s.DumpKind != "sqlite" {
		t.Fatalf("never-drilled item = %+v", s)
	}
	if s := byName["vaultwarden"]; s.DumpKind != "" || s.Latest == nil || s.Latest.DrilledAt.IsZero() {
		t.Fatalf("drilled item without a sample = %+v", s)
	}
}

// A Docker drill's container details reach the item status (#794).
func TestListDrillItemStatusesCarriesContainerDetails(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	run, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: run, ItemName: "pg", DBEngine: "postgres", Status: DrillItemFailed,
		ImageRef: "postgres:16 (image 111111111111)", UsedTagFallback: true, OOMKilled: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishRestoreDrillRun(ctx, run, DrillStatusFailed, "0 of 1 passed", RestoreDrillCounts{}, time.Now(), time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := d.ListDrillItemStatuses(ctx)
	if err != nil || len(got) != 1 || got[0].Latest == nil {
		t.Fatalf("statuses = %+v, %v", got, err)
	}
	if l := got[0].Latest; l.ImageRef != "postgres:16 (image 111111111111)" || !l.UsedTagFallback || !l.OOMKilled {
		t.Fatalf("latest = %+v", l)
	}
}

func TestCleanupStaleRestoreDrillRuns(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	stale, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: &rpID})
	if err != nil {
		t.Fatal(err)
	}
	done := drill(t, d, jobID, &rpID, time.Now(), "plex", "sqlite", DrillItemPassed)
	n, err := d.CleanupStaleRestoreDrillRuns(ctx)
	if err != nil || n != 1 {
		t.Fatalf("cleanup = %d, %v", n, err)
	}
	if run, _ := d.GetRestoreDrillRun(ctx, stale); run.Status != DrillStatusCancelled || run.CompletedAt == nil || !strings.Contains(run.Summary, "Interrupted") {
		t.Fatalf("stale drill = %+v", run)
	}
	if run, _ := d.GetRestoreDrillRun(ctx, done); run.Status != DrillItemPassed {
		t.Fatalf("finished drill changed: %+v", run)
	}
}

func TestPruneRestoreDrillHistoryKeepsLatestPassedAndFailed(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	now := time.Now()
	day := 24 * time.Hour

	// plex: all old. The newest old pass and the newest old failure stay.
	oldPass := drill(t, d, jobID, &rpID, now.Add(-200*day), "plex", "sqlite", DrillItemPassed)
	newestOldPass := drill(t, d, jobID, &rpID, now.Add(-150*day), "plex", "sqlite", DrillItemPassed)
	newestOldFail := drill(t, d, jobID, &rpID, now.Add(-120*day), "plex", "sqlite", DrillItemFailed)
	oldSkip := drill(t, d, jobID, &rpID, now.Add(-100*day), "plex", "sqlite", DrillItemSkipped)
	// sonarr: an old pass superseded by a recent one goes.
	sonarrOld := drill(t, d, jobID, &rpID, now.Add(-100*day), "sonarr", "sqlite", DrillItemPassed)
	sonarrNew := drill(t, d, jobID, &rpID, now.Add(-day), "sonarr", "sqlite", DrillItemPassed)
	// Recent history is never touched, whatever its status.
	recentSkip := drill(t, d, jobID, &rpID, now.Add(-2*day), "plex", "sqlite", DrillItemSkipped)
	// An old drill that is still running is left alone.
	running, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, StartedAt: now.Add(-100 * day)})
	if err != nil {
		t.Fatal(err)
	}

	n, err := d.PruneRestoreDrillHistory(ctx, now, RestoreDrillRetention)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("pruned %d runs, want 3", n)
	}
	exists := func(id int64) bool {
		_, err := d.GetRestoreDrillRun(ctx, id)
		return err == nil
	}
	for _, id := range []int64{newestOldPass, newestOldFail, sonarrNew, recentSkip, running} {
		if !exists(id) {
			t.Errorf("drill %d was pruned, want kept", id)
		}
	}
	for _, id := range []int64{oldPass, oldSkip, sonarrOld} {
		if exists(id) {
			t.Errorf("drill %d was kept, want pruned", id)
		}
	}
	// Pruning again changes nothing.
	if n, err := d.PruneRestoreDrillHistory(ctx, now, RestoreDrillRetention); err != nil || n != 0 {
		t.Fatalf("second prune = %d, %v", n, err)
	}
}

// drillRows records one finished drill of item with one row per engine:status.
func drillRows(t *testing.T, d *DB, jobID int64, rpID *int64, started time.Time, item string, rows ...[2]string) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := d.CreateRestoreDrillRun(ctx, RestoreDrillRun{JobID: jobID, RestorePointID: rpID, StartedAt: started})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := d.AddRestoreDrillItem(ctx, RestoreDrillItem{DrillRunID: id, ItemName: item, DBEngine: r[0], Status: r[1]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.FinishRestoreDrillRun(ctx, id, DrillStatusPartial, "", RestoreDrillCounts{}, started.Add(time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	return id
}

// An item is proven restorable by a drill only when every one of its rows in
// that drill passed; the latest status shows the worst row (#793 review).
func TestDrillItemStatusesNeedEveryRowPassed(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	now := time.Now()
	full := drillRows(t, d, jobID, &rpID, now.Add(-3*time.Hour), "nextcloud", [2]string{"sqlite", DrillItemPassed})
	drillRows(t, d, jobID, &rpID, now.Add(-2*time.Hour), "nextcloud",
		[2]string{"sqlite", DrillItemPassed}, [2]string{"postgres", DrillItemSkipped})

	got, err := d.ListDrillItemStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var nc DrillItemStatus
	for _, s := range got {
		if s.ItemName == "nextcloud" {
			nc = s
		}
	}
	if nc.Latest == nil || nc.Latest.Status != DrillItemSkipped || nc.Latest.DBEngine != "postgres" {
		t.Fatalf("latest = %+v", nc.Latest)
	}
	if nc.LastPassed == nil || nc.LastPassed.DrillRunID != full {
		t.Fatalf("last passed = %+v, want drill %d", nc.LastPassed, full)
	}

	// Pruning keeps that fully passed drill, even though a later drill holds
	// a newer passed sqlite row.
	old := drillRows(t, d, jobID, &rpID, now.Add(-300*24*time.Hour), "radarr", [2]string{"sqlite", DrillItemPassed})
	drillRows(t, d, jobID, &rpID, now.Add(-200*24*time.Hour), "radarr",
		[2]string{"sqlite", DrillItemPassed}, [2]string{"postgres", DrillItemSkipped})
	if _, err := d.PruneRestoreDrillHistory(ctx, now, RestoreDrillRetention); err != nil {
		t.Fatal(err)
	}
	if run, err := d.GetRestoreDrillRun(ctx, old); err != nil || len(run.Items) != 1 {
		t.Fatalf("the latest fully passed drill was pruned: %+v %v", run, err)
	}
}

// Pruning removes an item's rows of one drill together or not at all: a
// mixed drill (sqlite passed, postgres skipped) older than the cutoff must
// not turn into a "fully passed" drill by losing its skipped row (#793 R2-1).
func TestPruneKeepsAnItemsDrillRowsTogether(t *testing.T) {
	d := openDrillDB(t)
	ctx := context.Background()
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	now := time.Now()
	mixed := drillRows(t, d, jobID, &rpID, now.Add(-200*24*time.Hour), "nextcloud",
		[2]string{"sqlite", DrillItemPassed}, [2]string{"postgres", DrillItemSkipped})
	if _, err := d.PruneRestoreDrillHistory(ctx, now, RestoreDrillRetention); err != nil {
		t.Fatal(err)
	}
	if run, err := d.GetRestoreDrillRun(ctx, mixed); err != nil || len(run.Items) != 2 {
		t.Fatalf("the mixed drill was pruned in part: %+v %v", run, err)
	}
	got, err := d.ListDrillItemStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range got {
		if s.ItemName == "nextcloud" && s.LastPassed != nil {
			t.Fatalf("a partly skipped drill proves the item: %+v", s.LastPassed)
		}
	}

	// A drill whose rows of an item are all superseded goes as a whole.
	old := drillRows(t, d, jobID, &rpID, now.Add(-300*24*time.Hour), "radarr",
		[2]string{"sqlite", DrillItemSkipped}, [2]string{"postgres", DrillItemSkipped})
	if _, err := d.PruneRestoreDrillHistory(ctx, now, RestoreDrillRetention); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRestoreDrillRun(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an all-skipped old drill was kept: %v", err)
	}
}

// An item's latest result is its drill's worst row: a failed SQLite check
// outranks a server drill skipped for a missing image, whatever order the
// rows were written in (Greptile #854 round 2).
func TestDrillItemStatusesLatestIsTheWorstRow(t *testing.T) {
	d := openDrillDB(t)
	jobID, rpID, _ := seedDrillJob(t, d, "apps")
	now := time.Now()
	for _, tc := range []struct {
		item string
		rows [][2]string
	}{
		{"failed-then-skipped", [][2]string{{"sqlite", DrillItemFailed}, {"postgres", DrillItemSkippedImageMissing}}},
		{"skipped-then-failed", [][2]string{{"postgres", DrillItemSkippedImageMissing}, {"sqlite", DrillItemFailed}}},
		{"incomplete-over-skipped", [][2]string{{"sqlite", DrillItemIncomplete}, {"postgres", DrillItemSkipped}}},
	} {
		drillRows(t, d, jobID, &rpID, now.Add(-time.Hour), tc.item, tc.rows...)
	}
	got, err := d.ListDrillItemStatuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range got {
		want := map[string]string{"failed-then-skipped": DrillItemFailed, "skipped-then-failed": DrillItemFailed, "incomplete-over-skipped": DrillItemIncomplete}[s.ItemName]
		if s.Latest == nil || s.Latest.Status != want || s.Latest.DBEngine != "sqlite" {
			t.Errorf("%s latest = %+v, want %s from sqlite", s.ItemName, s.Latest, want)
		}
	}
}

func TestDrillItemSeverityOrder(t *testing.T) {
	order := []string{DrillItemPassed, DrillItemCancelled, DrillItemSkipped, DrillItemSkippedImageMissing, DrillItemIncomplete, DrillItemFailed}
	for i := 1; i < len(order); i++ {
		if drillItemSeverity(order[i]) <= drillItemSeverity(order[i-1]) {
			t.Fatalf("%s must outrank %s", order[i], order[i-1])
		}
	}
}

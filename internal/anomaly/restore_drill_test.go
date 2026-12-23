package anomaly

import (
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func drillRun(jobID int64, items ...db.RestoreDrillItem) db.RestoreDrillRun {
	rp := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	return db.RestoreDrillRun{ID: 9, JobID: jobID, RestorePointCreatedAt: &rp, Status: db.DrillStatusPartial, Items: items}
}

func drillItem(name, engine, status string) db.RestoreDrillItem {
	return db.RestoreDrillItem{ItemName: name, DBEngine: engine, Status: status}
}

func openDrillAnomaly(t *testing.T, d *db.DB, jobID int64, item string) (db.Anomaly, bool) {
	t.Helper()
	a, err := d.GetOpenAnomalyByFingerprint(RestoreDrillFailedFingerprint(jobID, item))
	if err == db.ErrNotFound {
		return a, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return a, true
}

// A failed drill raises one critical restore_drill_failed Anomaly per item,
// notified once; the next passed drill of that item resolves it.
func TestRestoreDrillFailedRaisesAndAutoResolves(t *testing.T) {
	d := openTestDB(t)
	rec := &recordingNotifier{}
	ev := newNotifyEvaluator(t, d, rec)
	hub := ev.hub.(*recordingBroadcaster)
	jobID, _ := seedJobAndRun(t, d)

	oom := drillItem("postgres", "postgres", db.DrillItemFailed)
	oom.OOMKilled = true
	oom.ErrorSummary = "replay stopped"
	ev.ObserveRestoreDrill(drillRun(jobID,
		oom,
		drillItem("plex", "sqlite", db.DrillItemFailed),
		drillItem("plex", "postgres", db.DrillItemPassed),
		drillItem("redis", "redis", db.DrillItemSkippedImageMissing),
		drillItem("home", "sqlite", db.DrillItemPassed),
	))

	pg, ok := openDrillAnomaly(t, d, jobID, "postgres")
	if !ok || pg.Severity != "critical" || pg.Detector != "restore_drill_failed" || pg.ScopeKind != "job" || pg.ScopeID != jobID {
		t.Fatalf("postgres anomaly = %+v, open %v", pg, ok)
	}
	if !strings.Contains(pg.Summary, "postgres") || !strings.Contains(pg.Summary, "out of memory") {
		t.Fatalf("summary = %q", pg.Summary)
	}
	// Details reach Notification Channels, so they carry a reason
	// category, never the drill's raw error text.
	if !strings.Contains(pg.Details, `"oom_killed":true`) || !strings.Contains(pg.Details, `"reason":"ran out of memory"`) || strings.Contains(pg.Details, "replay stopped") {
		t.Fatalf("details = %q", pg.Details)
	}
	if _, ok := openDrillAnomaly(t, d, jobID, "plex"); !ok {
		t.Fatal("an item with one failed kind raised nothing")
	}
	if _, ok := openDrillAnomaly(t, d, jobID, "redis"); ok {
		t.Fatal("skipped_image_missing raised an Anomaly")
	}
	if _, ok := openDrillAnomaly(t, d, jobID, "home"); ok {
		t.Fatal("a passed item raised an Anomaly")
	}
	if n := rec.callCount(); n != 2 {
		t.Fatalf("notified %d times, want 2", n)
	}

	// The same failure again refreshes, without a second notification.
	ev.ObserveRestoreDrill(drillRun(jobID, drillItem("postgres", "postgres", db.DrillItemFailed)))
	if n := rec.callCount(); n != 2 {
		t.Fatalf("a repeated failure notified again: %d", n)
	}

	// Skipped, incomplete or cancelled outcomes leave it open.
	ev.ObserveRestoreDrill(drillRun(jobID,
		drillItem("postgres", "postgres", db.DrillItemSkippedImageMissing),
		drillItem("plex", "sqlite", db.DrillItemIncomplete),
	))
	if _, ok := openDrillAnomaly(t, d, jobID, "postgres"); !ok {
		t.Fatal("a skipped drill resolved the Anomaly")
	}
	// A passed drill of one kind does not prove an item another kind failed.
	ev.ObserveRestoreDrill(drillRun(jobID, drillItem("plex", "sqlite", db.DrillItemPassed), drillItem("plex", "postgres", db.DrillItemCancelled)))
	if _, ok := openDrillAnomaly(t, d, jobID, "plex"); !ok {
		t.Fatal("a partly passed item resolved the Anomaly")
	}

	before := len(hub.msgs)
	ev.ObserveRestoreDrill(drillRun(jobID, drillItem("postgres", "postgres", db.DrillItemPassed)))
	if _, ok := openDrillAnomaly(t, d, jobID, "postgres"); ok {
		t.Fatal("a passed drill did not resolve the Anomaly")
	}
	types := extractEventTypes(t, &recordingBroadcaster{msgs: hub.msgs[before:]})
	assertEventCount(t, types, "anomaly.updated", 1)
	if _, ok := openDrillAnomaly(t, d, jobID, "plex"); !ok {
		t.Fatal("another item's Anomaly was resolved")
	}
	// Another Job's item of the same name is separate.
	if RestoreDrillFailedFingerprint(jobID, "plex") == RestoreDrillFailedFingerprint(jobID+1, "plex") {
		t.Fatal("fingerprints collide across Jobs")
	}
}

// A drill that recorded no items, or a nil Evaluator, does nothing.
func TestObserveRestoreDrillNoop(t *testing.T) {
	var ev *Evaluator
	ev.ObserveRestoreDrill(drillRun(1, drillItem("x", "sqlite", db.DrillItemFailed)))
	d := openTestDB(t)
	ev = newNotifyEvaluator(t, d, &recordingNotifier{})
	ev.ObserveRestoreDrill(drillRun(1))
}

// A cancelled drill proves nothing either way: like drill.failure, it raises
// no Anomaly even for an item that failed before the cancel.
func TestCancelledDrillRaisesNoAnomaly(t *testing.T) {
	d := openTestDB(t)
	rec := &recordingNotifier{}
	ev := newNotifyEvaluator(t, d, rec)
	jobID, _ := seedJobAndRun(t, d)
	run := drillRun(jobID, drillItem("postgres", "postgres", db.DrillItemFailed), drillItem("plex", "sqlite", db.DrillItemCancelled))
	run.Status = db.DrillStatusCancelled
	ev.ObserveRestoreDrill(run)
	if _, ok := openDrillAnomaly(t, d, jobID, "postgres"); ok {
		t.Fatal("a cancelled drill raised restore_drill_failed")
	}
	if rec.callCount() != 0 {
		t.Fatal("a cancelled drill notified")
	}
}

// An open restore_drill_failed whose item left the Job, or whose Job was
// deleted, is resolved: no later drill could ever resolve it.
func TestReconcileRestoreDrillsResolvesRemovedItems(t *testing.T) {
	d := openTestDB(t)
	ev := newNotifyEvaluator(t, d, &recordingNotifier{})
	hub := ev.hub.(*recordingBroadcaster)
	jobID, _ := seedJobAndRun(t, d)
	for _, name := range []string{"postgres", "plex"} {
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: name, ItemID: name}); err != nil {
			t.Fatal(err)
		}
	}
	gone, err := d.CreateJob(db.Job{Name: "gone", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: gone, ItemType: "container", ItemName: "mariadb", ItemID: "mariadb"}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []db.RestoreDrillRun{
		drillRun(jobID, drillItem("postgres", "postgres", db.DrillItemFailed), drillItem("plex", "sqlite", db.DrillItemFailed)),
		drillRun(gone, drillItem("mariadb", "mariadb", db.DrillItemFailed)),
	} {
		r.Status = db.DrillStatusFailed
		ev.ObserveRestoreDrill(r)
	}

	ev.ReconcileRestoreDrills()
	for _, item := range []string{"postgres", "plex"} {
		if _, ok := openDrillAnomaly(t, d, jobID, item); !ok {
			t.Fatalf("%s resolved while still in the Job", item)
		}
	}

	items, _ := d.GetJobItems(jobID)
	for _, it := range items {
		if it.ItemName == "plex" {
			if err := d.DeleteJobItem(it.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := d.DeleteJob(gone); err != nil {
		t.Fatal(err)
	}
	before := len(hub.msgs)
	ev.ReconcileRestoreDrills()
	if _, ok := openDrillAnomaly(t, d, jobID, "plex"); ok {
		t.Fatal("a removed item's Anomaly stayed open")
	}
	if _, ok := openDrillAnomaly(t, d, gone, "mariadb"); ok {
		t.Fatal("a deleted Job's Anomaly stayed open")
	}
	if _, ok := openDrillAnomaly(t, d, jobID, "postgres"); !ok {
		t.Fatal("an item still in the Job was resolved")
	}
	types := extractEventTypes(t, &recordingBroadcaster{msgs: hub.msgs[before:]})
	// Only the removed item: deleting the Job already resolved its Anomaly (#989).
	assertEventCount(t, types, "anomaly.updated", 1)

	var nilEv *Evaluator
	nilEv.ReconcileRestoreDrills()
}

// A drill target left changed raises the Anomaly even when the drill was
// cancelled: the target needs the operator either way (#856).
func TestCancelledDrillStillRaisesATargetLeftChanged(t *testing.T) {
	d := openTestDB(t)
	rec := &recordingNotifier{}
	ev := newNotifyEvaluator(t, d, rec)
	jobID, _ := seedJobAndRun(t, d)
	failed := drillItem("postgres", "postgres", db.DrillItemFailed)
	failed.DesignatedContainer, failed.TargetCleanupFailed = "pg-drill", true
	failed.ErrorSummary = "Putting the drill target pg-drill back failed"
	run := drillRun(jobID, failed, drillItem("mysql", "mysql", db.DrillItemFailed))
	run.Status = db.DrillStatusCancelled
	ev.ObserveRestoreDrill(run)
	if _, ok := openDrillAnomaly(t, d, jobID, "postgres"); !ok {
		t.Fatal("a target left changed raised no Anomaly")
	}
	if _, ok := openDrillAnomaly(t, d, jobID, "mysql"); ok {
		t.Fatal("a cancelled drill raised an Anomaly for an ordinary failure")
	}
}

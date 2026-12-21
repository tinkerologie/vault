package drillops

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/notify"
)

type sentMessage struct {
	msg   notify.Message
	route notify.Route
}

type fakeDispatcher struct {
	mu   sync.Mutex
	sent []sentMessage
}

func (f *fakeDispatcher) Dispatch(msg notify.Message, route notify.Route) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMessage{msg, route})
}

type fakeAnomalies struct{ runs []db.RestoreDrillRun }

func (f *fakeAnomalies) ObserveRestoreDrill(run db.RestoreDrillRun) { f.runs = append(f.runs, run) }

func TestAlertsSendDrillEventsAndObserveAnomalies(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "Databases", true)
	rpAt := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	disp, anomalies := &fakeDispatcher{}, &fakeAnomalies{}
	observe := Alerts(d, disp, anomalies)

	failed := db.RestoreDrillRun{ID: 4, JobID: job.ID, Status: db.DrillStatusPartial, Summary: "1 of 2 passed, 1 failed", RestorePointCreatedAt: &rpAt,
		Items: []db.RestoreDrillItem{
			{ItemName: "postgres", DBEngine: "postgres", Status: db.DrillItemFailed, OOMKilled: true, ErrorSummary: "killed at s3://bucket/key"},
			{ItemName: "plex", DBEngine: "sqlite", Status: db.DrillItemPassed},
		}}
	observe(failed)
	observe(db.RestoreDrillRun{ID: 5, JobID: job.ID, Status: db.DrillStatusPassed, Items: []db.RestoreDrillItem{{ItemName: "plex", Status: db.DrillItemPassed}}})
	observe(db.RestoreDrillRun{ID: 6, JobID: job.ID, Status: db.DrillStatusCancelled})

	if len(disp.sent) != 2 {
		t.Fatalf("sent = %+v", disp.sent)
	}
	first := disp.sent[0]
	if first.msg.Event != notify.EventDrillFailure || first.route.JobID != job.ID || first.msg.Source != "Databases" {
		t.Fatalf("failure = %+v", first)
	}
	var failedField string
	for _, f := range first.msg.Fields {
		if f.Name == "Failed" {
			failedField = f.Value
		}
	}
	if failedField != "postgres (postgres): ran out of memory" {
		t.Fatalf("Failed field = %q", failedField)
	}
	if disp.sent[1].msg.Event != notify.EventDrillSuccess || disp.sent[1].route.JobID != job.ID {
		t.Fatalf("success = %+v", disp.sent[1])
	}
	if len(anomalies.runs) != 3 || anomalies.runs[0].ID != 4 {
		t.Fatalf("anomaly observer saw %+v", anomalies.runs)
	}
}

// With no dispatcher or Anomaly detection the observer still runs safely.
func TestAlertsWithoutDispatcherOrAnomalies(t *testing.T) {
	d := openDB(t)
	observe := Alerts(d, nil, nil)
	observe(db.RestoreDrillRun{JobID: 99, Status: db.DrillStatusFailed, Items: []db.RestoreDrillItem{{ItemName: "x", Status: db.DrillItemFailed}}})
}

// A drill target left changed is alerted even when the drill was cancelled
// or timed out, which otherwise sends nothing (#856).
func TestAlertsReportATargetLeftChanged(t *testing.T) {
	d := openDB(t)
	job, _ := scheduledJob(t, d, "Databases", true)
	disp := &fakeDispatcher{}
	Alerts(d, disp, nil)(db.RestoreDrillRun{ID: 7, JobID: job.ID, Status: db.DrillStatusCancelled, Items: []db.RestoreDrillItem{
		{ItemName: "postgres", DBEngine: "postgres", Status: db.DrillItemFailed, DesignatedContainer: "pg-drill", TargetCleanupFailed: true,
			ErrorSummary: "Putting the drill target pg-drill back failed (10.0.0.5 in use)"},
		{ItemName: "plex", DBEngine: "sqlite", Status: db.DrillItemCancelled},
	}})
	if len(disp.sent) != 1 || disp.sent[0].msg.Event != notify.EventDrillFailure || !strings.Contains(disp.sent[0].msg.Subject, "drill target") {
		t.Fatalf("sent = %+v", disp.sent)
	}
	var field string
	for _, f := range disp.sent[0].msg.Fields {
		if f.Name == "Drill targets not put back" {
			field = f.Value
		}
	}
	if field != "pg-drill (for postgres)" {
		t.Fatalf("fields = %+v", disp.sent[0].msg.Fields)
	}
}

package runner

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
)

func openRow801(t *testing.T, d *db.DB, jobID int64, name string) {
	t.Helper()
	if _, err := d.SaveContainerUpdateJournal(db.ContainerUpdateJournal{JobID: jobID, ContainerName: name,
		OriginalID: "id-" + name, RollbackName: name + "-vault-rollback-id", Phase: engine.JournalCreating}); err != nil {
		t.Fatal(err)
	}
}

// A repair Docker refuses is kept and tried again, at most
// maxRepairAttempts times; then the operator is told and the row closed.
// Docker not answering does not count (R2-3).
func TestRepairRetriesAreBounded(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	n := &recordingNotifier{}
	f.r.SetNotifier(n)
	openRow801(t, f.d, f.jobID, "web")

	f.upd.reconciled["web"] = engine.ReconcileResult{Err: errors.New("dial unix: refused"), Unreachable: true}
	for range maxRepairAttempts + 2 {
		f.r.ReconcileContainerUpdates(context.Background())
	}
	rows := journalRows801(t, f.d)
	if len(rows) != 1 || rows[0].RepairAttempts != 0 {
		t.Fatalf("unreachable Docker counted: %+v", rows)
	}

	f.upd.reconciled["web"] = engine.ReconcileResult{Err: errors.New("driver busy")}
	for i := 1; i < maxRepairAttempts; i++ {
		f.r.ReconcileContainerUpdates(context.Background())
		if rows := journalRows801(t, f.d); len(rows) != 1 || rows[0].RepairAttempts != i {
			t.Fatalf("after %d refusals rows = %+v", i, rows)
		}
	}
	if len(sentEvents801(n, notify.EventContainerUpdateFailed)) != 0 {
		t.Fatal("notified before the bound")
	}
	f.r.ReconcileContainerUpdates(context.Background())
	if rows := journalRows801(t, f.d); len(rows) != 0 {
		t.Fatalf("rows after the bound = %+v", rows)
	}
	sent := sentEvents801(n, notify.EventContainerUpdateFailed)
	if len(sent) != 1 || !strings.Contains(sent[0].msg.Body, "rename it back to web") || !strings.Contains(sent[0].msg.Title, "Attention") {
		t.Fatalf("notifications = %+v", sent)
	}
	if !strings.Contains(activities801(t, f.d, "error"), "NEEDS ATTENTION") {
		t.Fatal("no Activity Log error")
	}
}

// A row older than staleJournalAge is repaired without starting anything
// (R2-5).
func TestStaleRowsAreRepairedWithoutStarting(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	openRow801(t, f.d, f.jobID, "fresh")
	f.r.ReconcileContainerUpdates(context.Background())
	openRow801(t, f.d, f.jobID, "old")
	orig := autoUpdateNow
	autoUpdateNow = func() time.Time { return time.Now().Add(staleJournalAge + time.Hour) }
	t.Cleanup(func() { autoUpdateNow = orig })
	f.r.ReconcileContainerUpdates(context.Background())
	if len(f.upd.seen) != 2 || f.upd.seen[0].LeaveStopped || !f.upd.seen[1].LeaveStopped {
		t.Fatalf("entries = %+v", f.upd.seen)
	}
}

// In hybrid mode the journal is saved to disk before anything is stopped,
// and an update whose journal cannot be saved does not start (R2-2).
func TestJournalIsWrittenThroughInHybridMode(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	sm := db.NewSnapshotManager(f.d, filepath.Join(t.TempDir(), "vault.db"), "")
	f.r.SetSnapshotManager(sm)
	var savedBeforeReplace bool
	f.upd.onReplace = func(string) { savedBeforeReplace = !sm.LastSnapshot().IsZero() }
	run := f.run(t)
	if !savedBeforeReplace {
		t.Fatal("the journal was not saved to disk before the update")
	}
	if au := autoUpdateOf(t, f.results(t, run)["app"]); au["status"] != "updated" {
		t.Fatalf("app = %v", au)
	}

	g := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	g.r.SetSnapshotManager(db.NewSnapshotManager(g.d, "", ""))
	run = g.run(t)
	if strings.Contains(g.ev.only("upd-stop:"), "app") {
		t.Fatal("stopped without a durable journal")
	}
	if au := autoUpdateOf(t, g.results(t, run)["app"]); au["status"] != "failed" || !strings.Contains(au["error"].(string), "saving the update journal to disk") {
		t.Fatalf("app = %v", au)
	}
}

// A container left renamed is reported with the manual fix, and with the
// pending repair when a journal row is still open.
func TestLeftRenamedReasonNamesThePendingRepair(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	f.upd.prepared["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Warning: true, LeftRenamed: true,
		Reason: "an interrupted update left it renamed app-vault-rollback-x; rename it back to app and start it from the Docker tab"}
	f.upd.onPrepare = func(string) {}
	run := f.run(t)
	if au := autoUpdateOf(t, f.results(t, run)["app"]); strings.Contains(au["reason"].(string), "tries again") {
		t.Fatalf("promised a repair without a journal row: %v", au)
	}
	openRow801(t, f.d, f.jobID, "app")
	f.upd.reconciled["app"] = engine.ReconcileResult{Err: errors.New("busy")}
	f.r.RunJob(f.jobID)
	runs, _ := f.d.GetJobRuns(f.jobID, 10)
	for _, r := range runs {
		if r.ID > run.ID {
			run = r
		}
	}
	if au := autoUpdateOf(t, f.results(t, run)["app"]); !strings.Contains(au["reason"].(string), "tries again before each Backup Run") {
		t.Fatalf("app = %v", au)
	}
}

// The journal of the create step is saved to disk too: a power loss after
// the replacement exists must find a row that lets the repair remove it and
// put the original back, and a failed save stops the update.
func TestCreatingJournalIsWrittenThroughInHybridMode(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	sm := db.NewSnapshotManager(f.d, filepath.Join(t.TempDir(), "vault.db"), "")
	f.r.SetSnapshotManager(sm)
	hook := f.r.journalInto(f.jobID, 0, &journalRow{})
	if err := hook(engine.UpdateJournalEntry{Name: "app", OriginalID: "orig", Phase: engine.JournalCreating}); err != nil {
		t.Fatal(err)
	}
	if sm.LastSnapshot().IsZero() {
		t.Fatal("the creating journal was not saved to disk")
	}

	g := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	g.r.SetSnapshotManager(db.NewSnapshotManager(g.d, "", ""))
	hook = g.r.journalInto(g.jobID, 0, &journalRow{})
	err := hook(engine.UpdateJournalEntry{Name: "app", OriginalID: "orig", Phase: engine.JournalCreating})
	if err == nil || !strings.Contains(err.Error(), "saving the update journal to disk") {
		t.Fatalf("hook = %v, want a save error", err)
	}
}

package runner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
)

func activities801(t *testing.T, d *db.DB, level string) string {
	t.Helper()
	entries, err := d.ListActivityLogs(200, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		if e.Level == level {
			b.WriteString(e.Message + "\n")
		}
	}
	return b.String()
}

func journalRows801(t *testing.T, d *db.DB) []db.ContainerUpdateJournal {
	t.Helper()
	rows, err := d.ListContainerUpdateJournal()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func sentEvents801(n *recordingNotifier, ev notify.Event) []dispatched {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []dispatched
	for _, s := range n.sent {
		if s.msg.Event == ev {
			out = append(out, s)
		}
	}
	return out
}

// Every update is journalled before its stop and the row is closed once the
// update ends cleanly (#801).
func TestAutoUpdateJournalsAndClosesEachUpdate(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	var seen []db.ContainerUpdateJournal
	f.upd.onReplace = func(string) { seen = journalRows801(t, f.d) }
	f.run(t)
	if len(seen) != 1 || seen[0].ContainerName != "app" || seen[0].Phase != engine.JournalRenaming || seen[0].OriginalID != "id-app" {
		t.Fatalf("journal during the update = %+v", seen)
	}
	if rows := journalRows801(t, f.d); len(rows) != 0 {
		t.Fatalf("journal after the update = %+v", rows)
	}
}

// A container the update leaves down is an error, an Activity Log error and
// a container.update_failed notification on the Job's route; the backup
// stays completed. The failed update is repaired at once (#801).
func TestAutoUpdateContainerLeftDownIsReported(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	n := &recordingNotifier{}
	f.r.SetNotifier(n)
	f.upd.replaced["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateFailed, ContainerDown: true,
		Error: "starting the original again failed: port in use"}
	f.upd.reconciled["app"] = engine.ReconcileResult{Down: true, Attention: "app was left stopped: port in use"}
	run := f.run(t)
	if run.Status != "completed" {
		t.Fatalf("status = %s", run.Status)
	}
	if au := autoUpdateOf(t, f.results(t, run)["app"]); au["container_down"] != true || au["status"] != "failed" {
		t.Fatalf("app = %v", au)
	}
	sent := sentEvents801(n, notify.EventContainerUpdateFailed)
	if len(sent) == 0 || sent[0].route.JobID != f.jobID || !strings.Contains(sent[0].msg.Body, "port in use") {
		t.Fatalf("notifications = %+v", n.sent)
	}
	if !strings.Contains(activities801(t, f.d, "error"), "app NOT RUNNING") {
		t.Fatalf("activity errors = %q", activities801(t, f.d, "error"))
	}
	if !strings.Contains(f.ev.only("reconcile:"), "reconcile:app") {
		t.Fatal("the failed update was not repaired")
	}
	if rows := journalRows801(t, f.d); len(rows) != 0 {
		t.Fatalf("a container Vault cannot bring back keeps its row: %+v", rows)
	}
}

// A failed update that can be repaired at once is repaired and logged.
func TestAutoUpdateRepairsAFailedUpdateAtOnce(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	f.upd.replaced["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateFailed, Error: "renaming the original back failed"}
	f.upd.reconciled["app"] = engine.ReconcileResult{Actions: []string{"renamed app-vault-rollback-x back to app"}}
	run := f.run(t)
	if !strings.Contains(f.logText(t, run.ID), "Repaired a failed auto-update of app: renamed") {
		t.Fatalf("log:\n%s", f.logText(t, run.ID))
	}
	if rows := journalRows801(t, f.d); len(rows) != 0 {
		t.Fatalf("rows = %+v", rows)
	}
	// A repair Docker cannot do now keeps its row for next time.
	g := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	g.upd.replaced["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateFailed, Error: "x"}
	g.upd.reconciled["app"] = engine.ReconcileResult{Err: errors.New("daemon busy")}
	g.run(t)
	if rows := journalRows801(t, g.d); len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
}

// At daemon start (and before a Backup Run) interrupted updates are
// repaired, before anything else looks at the containers.
func TestReconcileContainerUpdatesAtStart(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	n := &recordingNotifier{}
	f.r.SetNotifier(n)
	for _, name := range []string{"ok", "busy", "lost", "quiet"} {
		if _, err := f.d.SaveContainerUpdateJournal(db.ContainerUpdateJournal{JobID: f.jobID, ContainerName: name,
			OriginalID: "id-" + name, Phase: engine.JournalCreating}); err != nil {
			t.Fatal(err)
		}
	}
	f.upd.reconciled["busy"] = engine.ReconcileResult{Err: errors.New("daemon busy")}
	f.upd.reconciled["lost"] = engine.ReconcileResult{Down: true, Attention: "the original lost no longer exists; Vault changed nothing"}
	f.upd.reconciled["quiet"] = engine.ReconcileResult{}

	f.r.ReconcileContainerUpdates(context.Background())

	rows := journalRows801(t, f.d)
	if len(rows) != 1 || rows[0].ContainerName != "busy" {
		t.Fatalf("rows left = %+v", rows)
	}
	if !strings.Contains(activities801(t, f.d, "info"), "Repaired an interrupted auto-update of ok: started ok") {
		t.Fatalf("info = %q", activities801(t, f.d, "info"))
	}
	if !strings.Contains(activities801(t, f.d, "warn"), "busy yet: daemon busy") {
		t.Fatalf("warn = %q", activities801(t, f.d, "warn"))
	}
	if sent := sentEvents801(n, notify.EventContainerUpdateFailed); len(sent) != 1 || sent[0].route.JobID != f.jobID {
		t.Fatalf("notifications = %+v", n.sent)
	}

	// The next Backup Run with containers tries the rest first.
	delete(f.upd.reconciled, "busy")
	f.run(t)
	if rows := journalRows801(t, f.d); len(rows) != 0 {
		t.Fatalf("rows after the run = %+v", rows)
	}
	if got := f.ev.only("reconcile:", "archive:"); !strings.HasSuffix(got, "reconcile:busy archive:app") {
		t.Fatalf("sequence = %s", got)
	}

	// Without Docker the rows stay.
	if _, err := f.d.SaveContainerUpdateJournal(db.ContainerUpdateJournal{ContainerName: "x", OriginalID: "x", Phase: "stopping"}); err != nil {
		t.Fatal(err)
	}
	f.r.containerUpdate = func() (containerUpdater, error) { return nil, errors.New("no socket") }
	f.r.ReconcileContainerUpdates(context.Background())
	if rows := journalRows801(t, f.d); len(rows) != 1 {
		t.Fatalf("rows without Docker = %+v", rows)
	}
}

// A rolled-back digest is remembered and handed back so it is not tried
// again; a successful update remembers the image it replaced, to remove it
// at the next update (#801).
func TestAutoUpdateRemembersFailedDigestsAndRetainedImages(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}, {"db", ""}})
	f.upd.replaced["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateRolledBack, Error: "unhealthy", RemoteDigest: "sha256:bad"}
	run := f.run(t)
	if !strings.Contains(f.logText(t, run.ID), "not the appdata") {
		t.Fatalf("rollback log does not explain the data:\n%s", f.logText(t, run.ID))
	}
	app, _ := f.d.GetContainerUpdateState("app")
	dbState, _ := f.d.GetContainerUpdateState("db")
	if app.FailedDigest != "sha256:bad" || app.FailedError != "unhealthy" || dbState.RetainedImageID != "sha256:old-db" {
		t.Fatalf("state app=%+v db=%+v", app, dbState)
	}
	delete(f.upd.replaced, "app")
	f.run(t)
	if f.upd.targets["app"].FailedDigest != "sha256:bad" || f.upd.targets["db"].RetainedImageID != "sha256:old-db" {
		t.Fatalf("targets = %+v", f.upd.targets)
	}
	if app, _ = f.d.GetContainerUpdateState("app"); app.FailedDigest != "" || app.RetainedImageID != "sha256:old-app" {
		t.Fatalf("after a successful update app = %+v", app)
	}
	if f.upd.targets["app"].HealthObserve != 30*time.Second {
		t.Fatalf("observe = %v", f.upd.targets["app"].HealthObserve)
	}
}

// An update that a shutdown cut short did not fail: its digest is tried again.
func TestAutoUpdateInterruptedByShutdownIsTriedAgain(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	f.upd.replaced["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateRolledBack, Error: "shutting down", RemoteDigest: "sha256:good", Interrupted: true}
	f.run(t)
	if app, _ := f.d.GetContainerUpdateState("app"); app.FailedDigest != "" {
		t.Fatalf("FailedDigest = %q, want none", app.FailedDigest)
	}
}

// A private image is reported at warning level once a day, as information
// in between.
func TestAutoUpdateWarnsAboutAPrivateImageOnceADay(t *testing.T) {
	orig := autoUpdateNow
	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	autoUpdateNow = func() time.Time { return now }
	t.Cleanup(func() { autoUpdateNow = orig })
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	f.upd.prepared["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Warning: true, Private: true,
		Reason: "ghcr.io wants credentials"}
	level := func(db.JobRun) string {
		// The latest run (several can start within one second).
		runs, _ := f.d.GetJobRuns(f.jobID, 10)
		var last int64
		for _, r := range runs {
			last = max(last, r.ID)
		}
		entries, _ := f.d.ListRunLogEntries(context.Background(), last, 0, 500)
		for _, e := range entries {
			if strings.Contains(e.Message, "wants credentials") {
				return e.Level
			}
		}
		return ""
	}
	if got := level(f.run(t)); got != runLogLevelWarn {
		t.Fatalf("first run level = %q", got)
	}
	now = now.Add(time.Hour)
	if got := level(f.run(t)); got != runLogLevelInfo {
		t.Fatalf("an hour later level = %q", got)
	}
	now = now.Add(24 * time.Hour)
	if got := level(f.run(t)); got != runLogLevelWarn {
		t.Fatalf("a day later level = %q", got)
	}
}

// After one member of a Container Group rolls back, the rest of the group
// keeps its current image this run and is started again.
func TestAutoUpdateGroupStopsUpdatingAfterARollback(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", true, [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	f.upd.replaced["db"] = engine.ContainerUpdateOutcome{Status: engine.UpdateRolledBack, Error: "unhealthy"}
	run := f.run(t)
	if got := f.ev.only("upd-stop:", "replace:", "upd-restart:"); got != "upd-stop:app upd-stop:db replace:db upd-restart:app" {
		t.Fatalf("sequence = %s", got)
	}
	if au := autoUpdateOf(t, f.results(t, run)["app"]); au["status"] != "skipped" || !strings.Contains(au["reason"].(string), "keeps its current image") {
		t.Fatalf("app = %v", au)
	}
}

// A held member that cannot be started again is reported like an update
// that left its container down.
func TestAutoUpdateHeldMemberLeftDownIsReported(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", true, [][2]string{
		{"app", `{"group":"stack","auto_update":"off"}`}, {"db", `{"group":"stack"}`}, {"vpn", `{"group":"stack","no_stop":true}`},
	})
	f.upd.downAfterAbandon["app"] = true
	f.upd.notRunning["vpn"] = true
	run := f.run(t)
	if au := autoUpdateOf(t, f.results(t, run)["app"]); au["status"] != "failed" || !strings.Contains(au["error"].(string), "Container Group") {
		t.Fatalf("app = %v", au)
	}
	if strings.Contains(f.ev.only("upd-stop:"), "vpn") {
		t.Fatal("a Keep running member was stopped")
	}
}

// A member whose state cannot be checked abandons the group's update: it
// might be running, and the group must stop together (Greptile #854 round 2).
func TestAutoUpdateGroupHoldInspectFailure(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n2=\"web\"\n", "", true, [][2]string{
		{"app", `{"group":"stack","auto_update":"off"}`}, {"db", `{"group":"stack"}`}, {"web", `{"group":"stack","auto_update":"off"}`},
	})
	f.upd.holdErr["web"] = errors.New("daemon busy")
	run := f.run(t)
	if !strings.Contains(f.logText(t, run.ID), "cannot check web in Container Group") {
		t.Fatalf("log:\n%s", f.logText(t, run.ID))
	}
	if got := f.ev.only("upd-stop:", "replace:"); got != "" {
		t.Fatalf("the group was updated while a member's state was unknown: %s", got)
	}
	au := autoUpdateOf(t, f.results(t, run)["db"])
	if au["status"] != "skipped" || !strings.Contains(au["reason"].(string), "could not be checked") {
		t.Fatalf("db = %v", au)
	}
}

// A cancel before the stop abandons the update: nothing is stopped (#801).
func TestAutoUpdateCancelBeforeTheStopAbandons(t *testing.T) {
	r, _ := newTestRunner(t)
	upd := newFakeUpdater(&orchEvents{})
	ctx, cancel := context.WithCancel(context.Background())
	a := &autoUpdateRun{r: r, abort: context.Background(), byName: map[string]map[string]any{"app": {}, "db": {}}, updater: upd}
	app := updateCandidate{item: db.JobItem{ItemName: "app"}, pending: &fakePending{u: upd, t: engine.ContainerUpdateTarget{Name: "app"}}, journal: &journalRow{}}
	dbc := updateCandidate{item: db.JobItem{ItemName: "db"}, pending: &fakePending{u: upd, t: engine.ContainerUpdateTarget{Name: "db"}}, journal: &journalRow{}}
	cancel()
	a.update(ctx, "stack", []updateCandidate{dbc, app})
	if got := upd.ev.only("upd-stop:", "replace:"); got != "" {
		t.Fatalf("sequence after cancel = %q", got)
	}
	if au := a.byName["app"]["auto_update"].(map[string]any); !strings.Contains(au["reason"].(string), "cancelled") {
		t.Fatalf("app = %v", au)
	}
}

// The daemon shutting down after the stop: the in-flight member finishes
// (its Replace gets the abort), the rest are started again unchanged.
func TestAutoUpdateShutdownStartsTheRestAgain(t *testing.T) {
	r, _ := newTestRunner(t)
	upd := newFakeUpdater(&orchEvents{})
	abort, shutdown := context.WithCancel(context.Background())
	upd.onReplace = func(string) { shutdown() }
	a := &autoUpdateRun{r: r, abort: abort, byName: map[string]map[string]any{"app": {}, "db": {}}, updater: upd}
	dbc := updateCandidate{item: db.JobItem{ItemName: "db"}, pending: &fakePending{u: upd, t: engine.ContainerUpdateTarget{Name: "db"}}, journal: &journalRow{}}
	app := updateCandidate{item: db.JobItem{ItemName: "app"}, pending: &fakePending{u: upd, t: engine.ContainerUpdateTarget{Name: "app"}}, journal: &journalRow{}}
	a.update(context.Background(), "stack", []updateCandidate{dbc, app})
	if got := upd.ev.only("upd-stop:", "replace:", "upd-restart:"); got != "upd-stop:app upd-stop:db replace:db upd-restart:app" {
		t.Fatalf("sequence = %q", got)
	}
	if au := a.byName["app"]["auto_update"].(map[string]any); !strings.Contains(au["reason"].(string), "shutting down") {
		t.Fatalf("app = %v", au)
	}
	// Already draining: nothing is checked.
	if reason := a.stopping(context.Background()); reason != "Vault is shutting down" {
		t.Fatalf("stopping = %q", reason)
	}
}

func TestDrainContextFollowsTheDrain(t *testing.T) {
	r, _ := newTestRunner(t)
	ctx, cancel := r.drainContext()
	defer cancel()
	go func() { _ = r.Drain(context.Background()) }()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not cancel the abort context")
	}
	plain, stop := (&Runner{}).drainContext()
	stop()
	if plain.Err() == nil {
		t.Fatal("cancel did not cancel")
	}
}

// Only a fully successful backup makes a container eligible (#801).
func TestAutoUpdateNeedsACompleteBackup(t *testing.T) {
	in := autoUpdatePhase{restarted: map[string]bool{"app": true}}
	item := db.JobItem{ItemName: "app"}
	cases := map[string]map[string]any{
		"skipped files": {"status": "ok", "skipped_files": []string{"/config/x"}},
		"Database Dump": {"status": "ok", "database_dump": map[string]any{"error": "mysqldump: access denied"}},
	}
	for want, res := range cases {
		if got := in.skipReason(item, map[string]any{}, res); !strings.Contains(got, want) {
			t.Errorf("%s: reason = %q", want, got)
		}
	}
	if got := in.skipReason(item, map[string]any{}, map[string]any{"status": "ok", "database_dump": map[string]any{"captured": true}}); got != "" {
		t.Errorf("clean dump: reason = %q", got)
	}
}

// Each run has its own health-check WaitGroup, so a wait that timed out in
// one run never races the next run's Add (sync: WaitGroup is reused before
// previous Wait has returned). Run with -race.
func TestHealthCheckGroupsArePerRun(t *testing.T) {
	r, _ := newTestRunner(t)
	orig := healthWaitBound
	healthWaitBound = time.Millisecond
	t.Cleanup(func() { healthWaitBound = orig })

	stuck := r.healthGroup(1)
	stuck.Add(1)
	r.waitForHealthChecks(1) // times out; its waiter stays blocked
	r.forgetHealthGroup(1)

	var wg sync.WaitGroup
	for run := int64(2); run < 50; run++ {
		wg.Add(1)
		go func(run int64) {
			defer wg.Done()
			g := r.healthGroup(run)
			g.Add(1)
			go g.Done()
			r.waitForHealthChecks(run)
			r.forgetHealthGroup(run)
		}(run)
	}
	wg.Wait()
	stuck.Done()
	if r.healthGroup(2) == r.healthGroup(3) {
		t.Fatal("runs share a WaitGroup")
	}
}

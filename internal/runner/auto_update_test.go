package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// fakeUpdater is the engine's post-backup auto-update (#801) for runner
// tests: it records checks, stops and replacements in the shared event log
// and journals like the engine does.
type fakeUpdater struct {
	ev *orchEvents
	mu sync.Mutex
	// prepared answers Prepare without a pending update (skipped, up to
	// date).
	prepared map[string]engine.ContainerUpdateOutcome
	// replaced is Replace's outcome; updated by default.
	replaced map[string]engine.ContainerUpdateOutcome
	stopFail map[string]bool
	// downAfterAbandon makes Abandon (and a hold's restart) fail.
	downAfterAbandon map[string]bool
	// holdErr / notRunning shape Hold.
	holdErr    map[string]error
	notRunning map[string]bool
	reconciled map[string]engine.ReconcileResult
	seen       []engine.UpdateJournalEntry
	targets    map[string]engine.ContainerUpdateTarget
	// onReplace runs when a replacement starts (to observe ordering).
	onReplace func(name string)
	onPrepare func(name string)
	closed    int
}

func newFakeUpdater(ev *orchEvents) *fakeUpdater {
	return &fakeUpdater{ev: ev, prepared: map[string]engine.ContainerUpdateOutcome{},
		replaced: map[string]engine.ContainerUpdateOutcome{}, stopFail: map[string]bool{},
		downAfterAbandon: map[string]bool{}, holdErr: map[string]error{}, notRunning: map[string]bool{},
		reconciled: map[string]engine.ReconcileResult{}, targets: map[string]engine.ContainerUpdateTarget{}}
}

func (u *fakeUpdater) Close() error { u.mu.Lock(); u.closed++; u.mu.Unlock(); return nil }

func (u *fakeUpdater) Prepare(_ context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, engine.ContainerUpdateOutcome) {
	u.mu.Lock()
	u.targets[t.Name] = t
	out, final := u.prepared[t.Name]
	u.mu.Unlock()
	u.ev.add("pull:" + t.Name)
	if u.onPrepare != nil {
		u.onPrepare(t.Name)
	}
	if final {
		return nil, out
	}
	return &fakePending{u: u, t: t}, engine.ContainerUpdateOutcome{OldDigest: "sha256:aaaaaaaaaaaa", NewDigest: "sha256:bbbbbbbbbbbb"}
}

func (u *fakeUpdater) Hold(_ context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, error) {
	if err := u.holdErr[t.Name]; err != nil {
		return nil, err
	}
	if u.notRunning[t.Name] {
		return nil, nil
	}
	return &fakePending{u: u, t: t, hold: true}, nil
}

func (u *fakeUpdater) Reconcile(_ context.Context, e engine.UpdateJournalEntry) engine.ReconcileResult {
	u.ev.add("reconcile:" + e.Name)
	u.mu.Lock()
	u.seen = append(u.seen, e)
	u.mu.Unlock()
	if res, ok := u.reconciled[e.Name]; ok {
		return res
	}
	return engine.ReconcileResult{Actions: []string{"started " + e.Name}}
}

type fakePending struct {
	u       *fakeUpdater
	t       engine.ContainerUpdateTarget
	hold    bool
	stopped bool
	done    bool
}

func (p *fakePending) journal(phase string) error {
	if p.t.Journal == nil {
		return nil
	}
	return p.t.Journal(engine.UpdateJournalEntry{Phase: phase, Name: p.t.Name, OriginalID: p.t.ID, Hold: p.hold})
}

func (p *fakePending) Stop(ctx, abort context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := abort.Err(); err != nil {
		return err
	}
	if err := p.journal(engine.JournalStopping); err != nil {
		return err
	}
	p.u.ev.add("upd-stop:" + p.t.Name)
	if p.u.stopFail[p.t.Name] {
		return errors.New("stop timed out")
	}
	p.stopped = true
	return nil
}

func (p *fakePending) Replace(abort context.Context) engine.ContainerUpdateOutcome {
	if p.hold {
		p.done = true
		p.u.ev.add("upd-start:" + p.t.Name)
		if p.u.downAfterAbandon[p.t.Name] {
			return engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, ContainerDown: true, Error: "start refused"}
		}
		return engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped}
	}
	p.done = true
	_ = p.journal(engine.JournalRenaming)
	p.u.ev.add("replace:" + p.t.Name)
	if p.u.onReplace != nil {
		p.u.onReplace(p.t.Name)
	}
	if out, ok := p.u.replaced[p.t.Name]; ok {
		return out
	}
	return engine.ContainerUpdateOutcome{Status: engine.UpdateUpdated, OldDigest: "sha256:aaaaaaaaaaaa", NewDigest: "sha256:bbbbbbbbbbbb",
		RetainedImageID: "sha256:old-" + p.t.Name}
}

func (p *fakePending) Abandon(_ context.Context, reason string) engine.ContainerUpdateOutcome {
	if p.done {
		return engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: reason}
	}
	p.done = true
	if p.stopped {
		p.u.ev.add("upd-restart:" + p.t.Name)
		if p.u.downAfterAbandon[p.t.Name] {
			return engine.ContainerUpdateOutcome{Status: engine.UpdateFailed, ContainerDown: true, Error: reason + "; starting it again failed"}
		}
	}
	return engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: reason, Warning: true}
}

func (p *fakePending) Failed(err error) engine.ContainerUpdateOutcome {
	p.done = true
	return engine.ContainerUpdateOutcome{Status: engine.UpdateFailed, Error: err.Error()}
}

// restartingBackup wraps groupBackup with the engine's report: a backup
// that did not run with no_stop stopped and restarted its container.
type restartingBackup struct {
	*groupBackup
	notRestarted map[string]bool
	fail         map[string]bool
}

func (b *restartingBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, p engine.ProgressFunc) (*engine.BackupResult, error) {
	if b.fail[item.Name] {
		b.ev.add("archive:" + item.Name)
		return nil, errors.New("archive failed")
	}
	res, err := b.groupBackup.Backup(ctx, item, dest, p)
	if err != nil {
		return res, err
	}
	noStop, _ := item.Settings["no_stop"].(bool)
	engine.ReportSnapshotResume(ctx, res, engine.SnapshotResumeReport{Mode: engine.SnapshotModeDisabled,
		Restarted: !noStop && !b.notRestarted[item.Name]})
	return res, nil
}

type updateFixture struct {
	*groupFixture
	upd *fakeUpdater
	rb  *restartingBackup
}

// newUpdateFixture is newGroupFixture with auto-update set to jobAuto and a
// fake updater.
func newUpdateFixture(t *testing.T, mode, dockerOrder, autostart string, jobAuto bool, items [][2]string) *updateFixture {
	t.Helper()
	g := newGroupFixture(t, mode, dockerOrder, autostart, items)
	f := &updateFixture{groupFixture: g, upd: newFakeUpdater(g.ev),
		rb: &restartingBackup{groupBackup: g.backup, notRestarted: map[string]bool{}, fail: map[string]bool{}}}
	g.r.containerBackupHandler = func() (engine.Handler, error) { return f.rb, nil }
	g.r.containerUpdate = func() (containerUpdater, error) { return f.upd, nil }
	job, err := g.d.GetJob(g.jobID)
	if err != nil {
		t.Fatal(err)
	}
	job.AutoUpdateContainers = &jobAuto
	job.SnapshotResume = boolp(false)
	if err := g.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	return f
}

func autoUpdateOf(t *testing.T, res map[string]any) map[string]any {
	t.Helper()
	au, _ := res["auto_update"].(map[string]any)
	return au
}

// The update phase runs after every container has been backed up and
// restarted, and before the post-script.
func TestAutoUpdateRunsAfterTheBackupsAndBeforeThePostScript(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", true, [][2]string{{"app", ""}, {"db", ""}})
	dir := t.TempDir()
	marker := filepath.Join(dir, "post-ran")
	post := filepath.Join(dir, "post.sh")
	if err := writeExecutableScript(post, "#!/bin/sh\ntouch '"+marker+"'\n"); err != nil {
		t.Fatal(err)
	}
	job, _ := f.d.GetJob(f.jobID)
	job.PostScript = post
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	var postBefore bool
	f.upd.onReplace = func(string) {
		if _, err := os.Stat(marker); err == nil {
			postBefore = true
		}
	}

	run := f.run(t)

	if run.Status != "completed" || run.ItemsDone != 2 {
		t.Fatalf("run = %s done=%d", run.Status, run.ItemsDone)
	}
	want := "archive:db archive:app pull:db upd-stop:db replace:db pull:app upd-stop:app replace:app"
	if got := f.ev.only("archive:", "pull:", "upd-stop:", "replace:"); got != want {
		t.Fatalf("sequence =\n %s\nwant\n %s", got, want)
	}
	if postBefore {
		t.Fatal("the post-script ran before the update phase")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("post-script did not run")
	}
	res := f.results(t, run)
	au := autoUpdateOf(t, res["app"])
	if au["status"] != "updated" || au["old_digest"] != "sha256:aaaaaaaaaaaa" || au["new_digest"] != "sha256:bbbbbbbbbbbb" {
		t.Fatalf("app auto_update = %v", res["app"])
	}
	if f.upd.targets["app"].ID != "id-app" {
		t.Errorf("target = %+v", f.upd.targets["app"])
	}
	if !strings.Contains(f.logText(t, run.ID), "Updated app: sha256:aaaaaaaaaaaa → sha256:bbbbbbbbbbbb") {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}
	if f.upd.closed != 1 {
		t.Errorf("updater closed %d times", f.upd.closed)
	}
}

// Off by default: an existing Job never pulls.
func TestAutoUpdateIsOffByDefault(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", false, [][2]string{{"app", ""}})
	run := f.run(t)
	if strings.Contains(f.ev.only("pull:"), "pull") || autoUpdateOf(t, f.results(t, run)["app"]) != nil {
		t.Fatal("auto-update ran on a Job that did not opt in")
	}
}

// The per-container override wins over the Job toggle either way.
func TestAutoUpdatePerContainerOverride(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", false, [][2]string{{"app", `{"auto_update":"on"}`}, {"db", `{"auto_update":"inherit"}`}})
	run := f.run(t)
	if got := f.ev.only("pull:"); got != "pull:app" {
		t.Fatalf("pulls = %q", got)
	}
	if autoUpdateOf(t, f.results(t, run)["db"]) != nil {
		t.Fatal("inherit from an off Job annotated db")
	}

	g := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", `{"auto_update":"off"}`}, {"db", ""}})
	g.run(t)
	if got := g.ev.only("pull:"); got != "pull:db" {
		t.Fatalf("pulls = %q", got)
	}
}

// Containers whose backup failed, that Vault did not stop and restart, or
// that are Keep running are skipped with a reason, never pulled.
func TestAutoUpdateSkipsContainersVaultDidNotSafelyCycle(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{
		{"broken", ""}, {"live", `{"no_stop":true}`}, {"idle", ""}, {"ok", ""},
	})
	f.rb.fail["broken"] = true
	f.rb.notRestarted["idle"] = true
	run := f.run(t)
	if run.Status != "partial" {
		t.Fatalf("status = %s", run.Status)
	}
	if got := f.ev.only("pull:"); got != "pull:ok" {
		t.Fatalf("pulls = %q", got)
	}
	res := f.results(t, run)
	for name, want := range map[string]string{
		"broken": "backup did not succeed",
		"live":   "Keep running",
		"idle":   "did not stop and restart",
	} {
		au := autoUpdateOf(t, res[name])
		if au["status"] != "skipped" || !strings.Contains(au["reason"].(string), want) {
			t.Errorf("%s auto_update = %v, want skipped %q", name, au, want)
		}
	}
}

// A rollback or failed update is a warning: the completed backup stays
// completed, and the run log says so prominently.
func TestAutoUpdateRollbackIsAWarningNotAPartialBackup(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}, {"db", ""}})
	f.upd.replaced["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateRolledBack, Error: "health check failed: Container is exited (exit code 1)",
		OldDigest: "sha256:aaaaaaaaaaaa", NewDigest: "sha256:bbbbbbbbbbbb"}
	f.upd.replaced["db"] = engine.ContainerUpdateOutcome{Status: engine.UpdateFailed, Error: "renaming the original back failed"}
	run := f.run(t)
	if run.Status != "completed" || run.ItemsFailed != 0 {
		t.Fatalf("run = %s failed=%d; an update problem must not downgrade the backup", run.Status, run.ItemsFailed)
	}
	res := f.results(t, run)
	if au := autoUpdateOf(t, res["app"]); au["status"] != "rolled_back" || !strings.Contains(au["error"].(string), "exit code 1") {
		t.Fatalf("app = %v", au)
	}
	if res["app"]["status"] != "ok" || autoUpdateOf(t, res["db"])["status"] != "failed" {
		t.Fatalf("results = %v", res)
	}
	entries, _ := f.d.ListRunLogEntries(context.Background(), run.ID, 0, 500)
	var warned bool
	for _, e := range entries {
		if e.Level == runLogLevelWarn && strings.Contains(e.Message, "ROLLED BACK") && strings.Contains(e.Message, "app") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no prominent rollback warning:\n%s", f.logText(t, run.ID))
	}
}

// When any member of a Container Group is updated the whole group stops in
// reverse start order and starts in start order with the autostart waits;
// only the members with a new image are replaced. Coordinate stop/start
// only members are never updated.
func TestAutoUpdateCoordinatesAContainerGroup(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"cache\"\n2=\"app\"\n3=\"vpn\"\n", "db 5\ncache 3\n", true, [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`}, {"cache", `{"group":"stack"}`},
		{"vpn", `{"group":"stack","skip_backup":true}`},
	})
	f.upd.prepared["cache"] = engine.ContainerUpdateOutcome{Status: engine.UpdateUpToDate}
	run := f.run(t)
	// The whole group goes down while db and app are replaced: the
	// up-to-date cache and the Coordinate stop/start only vpn are held too.
	want := "pull:db pull:cache pull:app upd-stop:vpn upd-stop:app upd-stop:cache upd-stop:db replace:db wait:5s upd-start:cache wait:3s replace:app upd-start:vpn"
	if got := f.ev.only("pull:", "upd-stop:", "replace:", "wait:", "upd-start:"); !strings.HasSuffix(got, want) {
		t.Fatalf("sequence =\n %s\nwant suffix\n %s", got, want)
	}
	res := f.results(t, run)
	if autoUpdateOf(t, res["cache"])["status"] != "up_to_date" || autoUpdateOf(t, res["db"])["status"] != "updated" {
		t.Fatalf("results = %v", res)
	}
	if !strings.Contains(f.logText(t, run.ID), "Coordinate stop/start only") {
		t.Error("coordinate-only member not mentioned")
	}
}

// If one member of a group cannot be stopped for its update, none of the
// group is updated and the members already stopped are started again.
func TestAutoUpdateGroupStopFailureAbandonsTheGroup(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", true, [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	f.upd.stopFail["db"] = true
	run := f.run(t)
	if got := f.ev.only("upd-stop:", "upd-restart:", "replace:"); got != "upd-stop:app upd-stop:db upd-restart:app" {
		t.Fatalf("sequence = %s", got)
	}
	res := f.results(t, run)
	if au := autoUpdateOf(t, res["db"]); au["status"] != "failed" || !strings.Contains(au["error"].(string), "stop timed out") {
		t.Fatalf("db = %v", au)
	}
	if au := autoUpdateOf(t, res["app"]); au["status"] != "skipped" || !strings.Contains(au["reason"].(string), "db") {
		t.Fatalf("app = %v", au)
	}
}

// stop_all: the batch stopped and restarted every container, so each is
// eligible once its backup succeeded.
func TestAutoUpdateAfterStopAll(t *testing.T) {
	f := newUpdateFixture(t, "stop_all", "0=\"db\"\n1=\"app\"\n", "", true, [][2]string{{"app", ""}, {"db", ""}})
	run := f.run(t)
	if run.Status != "completed" {
		t.Fatalf("status = %s", run.Status)
	}
	if got := f.ev.only("pull:", "replace:"); got != "pull:db replace:db pull:app replace:app" {
		t.Fatalf("sequence = %s", got)
	}
}

// Without Docker every opted-in container is skipped with a warning.
func TestAutoUpdateWithoutDocker(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}})
	f.r.containerUpdate = func() (containerUpdater, error) { return nil, errors.New("no socket") }
	run := f.run(t)
	au := autoUpdateOf(t, f.results(t, run)["app"])
	if au["status"] != "skipped" || !strings.Contains(au["reason"].(string), "no socket") {
		t.Fatalf("app = %v", au)
	}
}

// A registry error skips with a warning-level log line; up to date is info.
func TestAutoUpdatePullSkipsAreLogged(t *testing.T) {
	f := newUpdateFixture(t, "one_by_one", "", "", true, [][2]string{{"app", ""}, {"db", ""}})
	f.upd.prepared["app"] = engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: "could not pull x: toomanyrequests", Warning: true}
	f.upd.prepared["db"] = engine.ContainerUpdateOutcome{Status: engine.UpdateUpToDate, NewDigest: "sha256:cccccccccccc"}
	run := f.run(t)
	entries, _ := f.d.ListRunLogEntries(context.Background(), run.ID, 0, 500)
	var warn, info bool
	for _, e := range entries {
		if strings.Contains(e.Message, "toomanyrequests") && e.Level == runLogLevelWarn {
			warn = true
		}
		if strings.Contains(e.Message, "db is up to date") && e.Level == runLogLevelInfo {
			info = true
		}
	}
	if !warn || !info {
		t.Fatalf("warn=%v info=%v\n%s", warn, info, f.logText(t, run.ID))
	}
	if run.Status != "completed" {
		t.Fatalf("status = %s", run.Status)
	}
}

func TestEffectiveAutoUpdate(t *testing.T) {
	on, off := db.Job{AutoUpdateContainers: boolp(true)}, db.Job{}
	cases := []struct {
		job  db.Job
		v    any
		want bool
	}{
		{on, nil, true}, {on, "inherit", true}, {on, "off", false},
		{off, nil, false}, {off, "on", true}, {off, "inherit", false},
	}
	for _, c := range cases {
		s := map[string]any{}
		if c.v != nil {
			s["auto_update"] = c.v
		}
		if got := effectiveAutoUpdate(c.job, s); got != c.want {
			t.Errorf("job=%v setting=%v: got %v", c.job.AutoUpdateContainersEnabled(), c.v, got)
		}
	}
}

package runner

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// oneDatasetSystem is a snapresume.System with one ZFS dataset,
// cache/appdata, mounted at /mnt/cache/appdata; every command succeeds and
// is recorded.
type oneDatasetSystem struct{ cmds []string }

func (*oneDatasetSystem) EvalSymlinks(p string) (string, error) { return p, nil }
func (*oneDatasetSystem) Stat(string) (snapresume.FileID, error) {
	return snapresume.FileID{IsDir: true}, nil
}
func (*oneDatasetSystem) FSMagic(string) (int64, error)           { return 0x2fc12fc1, nil }
func (*oneDatasetSystem) Getxattr(string, string) ([]byte, error) { return nil, errors.New("none") }
func (*oneDatasetSystem) MountInfo() ([]snapresume.Mount, error) {
	return []snapresume.Mount{{Root: "/", MountPoint: "/mnt/cache/appdata", FSType: "zfs", Source: "cache/appdata"}}, nil
}
func (s *oneDatasetSystem) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	s.cmds = append(s.cmds, name+" "+strings.Join(args, " "))
	return nil, nil
}
func (*oneDatasetSystem) MkdirAll(string, os.FileMode) error   { return nil }
func (*oneDatasetSystem) Remove(string) error                  { return nil }
func (*oneDatasetSystem) DeleteSubvolume(string, string) error { return nil }

// Several containers whose volumes sit on one dataset share one snapshot,
// created once and destroyed once, through the real planner.
func TestBatchSnapshotOnePerDatasetAcrossContainers(t *testing.T) {
	sys := &oneDatasetSystem{}
	plan, err := snapresumeBatch{snapresume.New(sys)}.Plan([]string{"/mnt/cache/appdata/db", "/mnt/cache/appdata/app", "/mnt/cache/appdata/db"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Filesystem() != snapresume.ZFS || len(plan.Targets()) != 1 {
		t.Fatalf("plan fs=%s targets=%v", plan.Filesystem(), plan.Targets())
	}
	sess, err := plan.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"/mnt/cache/appdata/db", "/mnt/cache/appdata/app"} {
		if p, ok := sess.ReadPath(src); !ok || !strings.Contains(p, "/.zfs/snapshot/vault_appdata_") {
			t.Fatalf("ReadPath(%s) = %q", src, p)
		}
	}
	sess.Release()
	sess.Release()
	if len(sys.cmds) != 2 || !strings.HasPrefix(sys.cmds[0], "zfs snapshot cache/appdata@") || !strings.HasPrefix(sys.cmds[1], "zfs destroy cache/appdata@") {
		t.Fatalf("commands = %q, want one snapshot and one destroy", sys.cmds)
	}
	if _, err := (snapresumeBatch{snapresume.New(sys)}).Plan(nil); err == nil {
		t.Fatal("an empty plan must be declined")
	}
}

func TestBatchSeamDefaults(t *testing.T) {
	r := &Runner{}
	if _, ok := r.batchSnapshotter().(snapresumeBatch); !ok {
		t.Fatal("default batch snapshotter must be snapresume.Default")
	}
	if p, err := r.newContainerProber(); err == nil {
		_ = p.Close()
	}
	if fsLabel(snapresume.Btrfs) != "btrfs" || fsLabel(snapresume.ZFS) != "ZFS" {
		t.Fatal("labels")
	}
	if ineligibleReason(errors.New("plain")) != "plain" {
		t.Fatal("plain errors pass through")
	}
}

// A member Vault could not inspect is still stopped (by its item ID) and
// archived stopped; the group declines the shared snapshot.
func TestContainerGroupProbeFailureStillStopsTheMember(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	f.prober.fail = map[string]bool{"db": true}
	run := f.run(t)
	if run.Status != "completed" {
		t.Fatalf("status = %s", run.Status)
	}
	if got := f.ev.only("stop:", "start:", "snapshot", "archive:"); got != "stop:app stop:db archive:db archive:app start:db start:app" {
		t.Fatalf("sequence = %s", got)
	}
	if f.backup.settings["db"]["no_stop"] != true {
		t.Error("db was stopped by the group")
	}
	res := f.results(t, run)
	if !strings.Contains(res["db"]["snapshot_fallback_reason"].(string), "could not inspect db") {
		t.Errorf("db = %v", res["db"])
	}

	// Docker unreachable for the probe: every member is still stopped.
	g := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	g.r.containerProbe = func() (containerProber, error) { return nil, errors.New("no docker socket") }
	g.run(t)
	if got := g.ev.only("stop:"); got != "stop:app stop:db" {
		t.Fatalf("stops = %q", got)
	}
}

// A member that was not running when the group was inspected is not stopped
// by the group, so its backup is not told to skip its own stop.
func TestContainerGroupDoesNotForceKeepRunningOnContainersItDidNotStop(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	f.prober.notRunning = map[string]bool{"app": true}
	f.run(t)
	if _, forced := f.backup.settings["app"]["no_stop"]; forced {
		t.Fatal("app was not stopped by the group; its own stop decision must stand")
	}
	if f.backup.settings["db"]["no_stop"] != true {
		t.Fatal("db was stopped by the group")
	}
}

// A group whose Docker connection fails for the stop is aborted (members
// failed, nothing stopped); one whose restart cannot connect fails the
// items left down.
func TestContainerGroupDockerUnavailable(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack","snapshot_resume":"off"}`}, {"db", `{"group":"stack","snapshot_resume":"off"}`},
	})
	f.r.containerControl = func() (containerController, error) { return nil, errors.New("no docker socket") }
	run := f.run(t)
	if run.Status != "failed" || run.ItemsFailed != 2 {
		t.Fatalf("run = %s failed=%d", run.Status, run.ItemsFailed)
	}
	if !strings.Contains(f.results(t, run)["db"]["error"].(string), "no docker socket") {
		t.Errorf("db = %v", f.results(t, run)["db"])
	}

	g := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack","snapshot_resume":"off"}`}, {"db", `{"group":"stack","snapshot_resume":"off"}`},
	})
	calls := 0
	g.r.containerControl = func() (containerController, error) {
		calls++
		if calls > 1 {
			return nil, errors.New("socket gone")
		}
		return g.docker, nil
	}
	run = g.run(t)
	if run.Status != "failed" || run.ItemsFailed != 2 {
		t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	if !strings.Contains(g.logText(t, run.ID), "restart failed: db") {
		t.Errorf("run log:\n%s", g.logText(t, run.ID))
	}
}

// Members with Snapshot-and-Resume off, or without volumes, keep the group
// on the stopped path with a reason; btrfs groups say subvolume.
func TestContainerGroupSnapshotEligibilityReasons(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack","snapshot_resume":"off"}`}, {"db", `{"group":"stack"}`},
	})
	run := f.run(t)
	res := f.results(t, run)
	if !strings.Contains(res["db"]["snapshot_fallback_reason"].(string), "Snapshot-and-Resume is off for app") || res["app"]["snapshot_mode"] != "disabled" {
		t.Errorf("db=%v app=%v", res["db"], res["app"])
	}

	g := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	g.prober.noVolumes = map[string]bool{"db": true, "app": true}
	run = g.run(t)
	if r := g.results(t, run)["db"]["snapshot_fallback_reason"]; r != "no volumes to snapshot" {
		t.Errorf("reason = %v", r)
	}

	h := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	h.snaps.fs = snapresume.Btrfs
	run = h.run(t)
	if !strings.Contains(h.logText(t, run.ID), "btrfs snapshot of 1 subvolume(s) shared by db, app") {
		t.Errorf("run log:\n%s", h.logText(t, run.ID))
	}
	if h.results(t, run)["db"]["snapshot_mode"] != "btrfs" {
		t.Errorf("db = %v", h.results(t, run)["db"])
	}

	// A post-stop re-check that declines is a plain fallback (info).
	k := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	k.snaps.takeErr = &snapresume.IneligibleError{Reason: "the mover spread the share"}
	run = k.run(t)
	if r := k.results(t, run)["db"]["snapshot_fallback_reason"]; r != "the mover spread the share" {
		t.Errorf("reason = %v", r)
	}
}

// stop_all eligibility reasons and failures: a take failure is a warning
// and keeps everything stopped; units with Snapshot-and-Resume off, no
// volumes or an uninspectable member fall back; btrfs batches say so.
func TestStopAllSnapshotFallbacks(t *testing.T) {
	f := newGroupFixture(t, "stop_all", "0=\"db\"\n1=\"app\"\n", "", [][2]string{{"app", ""}, {"db", ""}})
	f.snaps.takeErr = errors.New("pool full")
	run := f.run(t)
	if run.Status != "completed" {
		t.Fatalf("status = %s", run.Status)
	}
	if got := f.ev.only("start:", "archive:"); got != "archive:db archive:app start:db start:app" {
		t.Fatalf("sequence = %s", got)
	}
	if !strings.Contains(f.logText(t, run.ID), "creating the snapshot failed: pool full") {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}

	g := newGroupFixture(t, "stop_all", "0=\"db\"\n1=\"app\"\n2=\"web\"\n3=\"vol\"\n", "", [][2]string{
		{"web", ""}, {"app", `{"group":"stack","snapshot_resume":"off"}`}, {"db", `{"group":"stack"}`}, {"vol", ""},
	})
	g.prober.fail = map[string]bool{"web": true}
	g.prober.noVolumes = map[string]bool{"vol": true}
	run = g.run(t)
	res := g.results(t, run)
	for name, want := range map[string]string{"db": "Snapshot-and-Resume is off for app", "web": "could not inspect web", "vol": "no volumes to snapshot"} {
		if r, _ := res[name]["snapshot_fallback_reason"].(string); !strings.Contains(r, want) {
			t.Errorf("%s reason = %q, want %q", name, r, want)
		}
	}

	h := newGroupFixture(t, "stop_all", "0=\"db\"\n", "", [][2]string{{"db", ""}})
	h.snaps.fs = snapresume.Btrfs
	run = h.run(t)
	if !strings.Contains(h.logText(t, run.ID), "btrfs snapshot of 1 subvolume(s) shared by db") {
		t.Errorf("run log:\n%s", h.logText(t, run.ID))
	}

	k := newGroupFixture(t, "stop_all", "0=\"db\"\n", "", [][2]string{{"db", ""}})
	k.snaps.takeErr = &snapresume.IneligibleError{Reason: "moved"}
	run = k.run(t)
	if r := k.results(t, run)["db"]["snapshot_fallback_reason"]; r != "moved" {
		t.Errorf("reason = %v", r)
	}

	// Docker gone for the early restart: the item fails, nothing is lost.
	m := newGroupFixture(t, "stop_all", "0=\"db\"\n", "", [][2]string{{"db", ""}})
	calls := 0
	m.r.containerControl = func() (containerController, error) {
		calls++
		if calls == 2 {
			return nil, errors.New("socket gone")
		}
		return m.docker, nil
	}
	run = m.run(t)
	if run.Status == "completed" {
		t.Fatalf("a container left down must not be a completed run")
	}
}

// Restarted containers are health-checked in the background: errors are
// logged, unhealthy ones are warnings.
func TestCheckRestartedHealth(t *testing.T) {
	r, _ := newTestRunner(t)
	done := make(chan string, 3)
	r.containerHealth = func(id, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		defer func() { done <- name }()
		switch name {
		case "a":
			return nil, errors.New("gone")
		case "b":
			return &engine.HealthCheckResult{ContainerName: name, Status: "unhealthy"}, nil
		}
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}
	r.checkRestartedHealth(1, 1, []string{"id-a", "id-b", "id-c"}, []string{"a", "b", "c"})
	for range 3 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("health checks did not run")
		}
	}
}

// On a differential run the group inspects its members against the parent
// Restore Point, with the resolved container ID.
func TestContainerGroupProbeUsesTheParentRestorePoint(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	job.BackupTypeChain = "differential"
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	if run := f.run(t); run.Status != "completed" {
		t.Fatalf("first run = %s", run.Status)
	}
	if _, ok := f.prober.items["db"].Settings["changed_since"]; ok {
		t.Fatal("a first (full) run has no reference")
	}
	f.r.RunJob(f.jobID)
	if since, _ := f.prober.items["db"].Settings["changed_since"].(string); since == "" {
		t.Fatalf("second run probe settings = %v", f.prober.items["db"].Settings)
	}
	if id := f.prober.items["db"].Settings["id"]; id == "" {
		t.Fatal("probe needs the container ID")
	}
}

// Early restart covers only the start-order prefix up to the first container
// the snapshot does not cover; the containers after it stay stopped (still
// archiving from the snapshot) and start in order after archiving.
func TestStopAllEarlyRestartStopsAtTheFirstUncoveredContainer(t *testing.T) {
	f := newGroupFixture(t, "stop_all", "0=\"db\"\n1=\"media\"\n2=\"app\"\n", "", [][2]string{
		{"app", ""}, {"media", ""}, {"db", ""},
	})
	f.snaps.ineligible = map[string]string{"/mnt/cache/appdata/media": "media is on XFS"}
	run := f.run(t)
	if run.Status != "completed" || run.ItemsDone != 3 {
		t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	want := "stop:app stop:media stop:db snapshot start:db archive:db archive:media archive:app release start:media start:app"
	if got := f.ev.only("stop:", "start:", "snapshot", "archive:", "release"); got != want {
		t.Fatalf("sequence =\n %s\nwant\n %s", got, want)
	}
	if !f.backup.views["app"] || f.backup.settings["app"][engine.SettingSnapshotViewRequired] != true {
		t.Error("app is still covered: it archives from the snapshot while it waits")
	}
	if !strings.Contains(f.logText(t, run.ID), "app stays stopped until after archiving") {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}
}

// A container that was not running when the batch inspected it (crash
// looping, or started meanwhile) but that the batch stopped has no snapshot
// plan: it is archived while still stopped, and its unit does not restart
// early. It is never archived live.
func TestStopAllNeverArchivesAContainerItStoppedWithoutCoverage(t *testing.T) {
	f := newGroupFixture(t, "stop_all", "0=\"app\"\n1=\"worker\"\n2=\"solo\"\n", "", [][2]string{
		{"solo", ""}, {"worker", `{"group":"stack"}`}, {"app", `{"group":"stack"}`},
	})
	f.prober.notRunning = map[string]bool{"worker": true, "solo": true}
	run := f.run(t)
	if run.Status != "completed" || run.ItemsDone != 3 {
		t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	want := "stop:solo stop:worker stop:app archive:app archive:worker archive:solo start:app start:worker start:solo"
	if got := f.ev.only("stop:", "start:", "snapshot", "archive:", "release"); got != want {
		t.Fatalf("sequence =\n %s\nwant\n %s", got, want)
	}
	for _, n := range []string{"app", "worker", "solo"} {
		if f.backup.views[n] {
			t.Errorf("%s must not read a snapshot", n)
		}
	}
	res := f.results(t, run)
	if r, _ := res["worker"]["snapshot_fallback_reason"].(string); !strings.Contains(r, "worker was not running when inspected") {
		t.Errorf("worker = %v", res["worker"])
	}
}

// stop_all never reads a probe's Changed, so its probe skips the change walk
// (an I/O error there would also drop the unit to the fallback for nothing).
func TestStopAllProbeSkipsTheChangeWalk(t *testing.T) {
	f := newGroupFixture(t, "stop_all", "0=\"db\"\n", "", [][2]string{{"db", ""}})
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	job.BackupTypeChain = "differential"
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.r.RunJob(f.jobID)
	if _, ok := f.prober.items["db"].Settings["changed_since"]; ok {
		t.Fatal("stop_all never reads Changed, so its probe must not walk the volumes")
	}
}

// A covered group that straddles the first uncovered container is held back
// as a whole: a group never runs half started.
func TestStopAllEarlyPrefixKeepsAGroupWhole(t *testing.T) {
	f := newGroupFixture(t, "stop_all", "0=\"db\"\n1=\"app\"\n2=\"media\"\n3=\"worker\"\n", "", [][2]string{
		{"worker", `{"group":"stack"}`}, {"media", ""}, {"app", `{"group":"stack"}`}, {"db", ""},
	})
	f.snaps.ineligible = map[string]string{"/mnt/cache/appdata/media": "media is on XFS"}
	f.run(t)
	want := "snapshot start:db archive:db archive:app archive:media archive:worker release start:app start:media start:worker"
	if got := f.ev.only("start:", "snapshot", "archive:", "release"); got != want {
		t.Fatalf("sequence =\n %s\nwant\n %s", got, want)
	}
}

// SQLite Online Backup (#791) is a live copy like a Database Dump: the
// engine never skips such a container as unchanged, so neither does its
// group (otherwise the engine would stop that member alone).
func TestContainerGroupSQLiteOnlineBackupForcesTheGroupStop(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"stack","sqlite_online_backup":true}`}, {"db", `{"group":"stack"}`},
	})
	f.prober.unchanged = map[string]bool{"db": true, "app": true}
	f.run(t)
	if got := f.ev.only("stop:"); got != "stop:app stop:db" {
		t.Fatalf("stops = %q", got)
	}

	// A Keep running member's live copy (SQLite on by default for it) does
	// not stop an unchanged group: it is never stopped itself.
	g := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"side\"\n", "", [][2]string{
		{"side", `{"group":"stack","no_stop":true}`}, {"db", `{"group":"stack"}`},
	})
	g.prober.unchanged = map[string]bool{"db": true, "side": true}
	g.run(t)
	if got := g.ev.only("stop:"); got != "" {
		t.Fatalf("stops = %q", got)
	}
}

// The SQLite setting is resolved from the item's own settings: the group's
// forced no_stop (the group stopped it) must not switch SQLite Online
// Backup on, while a real Keep running member keeps the #791 default.
func TestContainerGroupSQLiteSettingFollowsTheItem(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n2=\"side\"\n", "", [][2]string{
		{"side", `{"group":"stack","no_stop":true}`}, {"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	f.run(t)
	if f.backup.settings["db"]["no_stop"] != true {
		t.Fatal("db was stopped by the group")
	}
	if got := f.backup.settings["db"][engine.SettingSQLiteOnlineBackup]; got != false {
		t.Errorf("db sqlite_online_backup = %v, want false", got)
	}
	if got := f.backup.settings["side"][engine.SettingSQLiteOnlineBackup]; got != true {
		t.Errorf("side (Keep running) sqlite_online_backup = %v, want true", got)
	}
}

// A run in which every remaining container is Coordinate stop/start only
// backs nothing up: the #138 safety net fails it instead of reporting
// Completed.
func TestCoordinateOnlyRunHitsTheZeroItemsSafetyNet(t *testing.T) {
	for _, mode := range []string{"one_by_one", "stop_all"} {
		f := newGroupFixture(t, mode, "0=\"vpn\"\n", "", [][2]string{{"vpn", `{"group":"dl","skip_backup":true}`}})
		run := f.run(t)
		if run.Status != "failed" || run.ItemsTotal != 0 {
			t.Fatalf("%s: run = %s total=%d", mode, run.Status, run.ItemsTotal)
		}
		if !strings.Contains(run.Log, "Coordinate stop/start only") {
			t.Errorf("%s: run log = %q", mode, run.Log)
		}
	}
}

// In stop_all a Coordinate stop/start only container that fails to stop is
// a run-log warning, not a failed item outside the item total.
func TestStopAllCoordinateOnlyStopFailureIsAWarning(t *testing.T) {
	f := newGroupFixture(t, "stop_all", "0=\"vpn\"\n1=\"app\"\n", "", [][2]string{
		{"app", `{"group":"dl"}`}, {"vpn", `{"group":"dl","skip_backup":true}`},
	})
	f.docker.stopFail = map[string]bool{"vpn": true}
	run := f.run(t)
	if run.ItemsTotal != 1 || run.ItemsDone != 1 || run.ItemsFailed != 0 {
		t.Fatalf("run = %s total=%d done=%d failed=%d", run.Status, run.ItemsTotal, run.ItemsDone, run.ItemsFailed)
	}
	if _, ok := f.results(t, run)["vpn"]; ok {
		t.Error("vpn is not backed up, so it has no item result")
	}
	entries, _ := f.d.ListRunLogEntries(context.Background(), run.ID, 0, 500)
	found := false
	for _, e := range entries {
		if e.Level == runLogLevelWarn && strings.Contains(e.Message, "vpn") && strings.Contains(e.Message, "did not stop") {
			found = true
		}
	}
	if !found {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}
}

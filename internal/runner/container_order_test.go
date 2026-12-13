package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Fixtures use the byte format Unraid's dynamix.docker.manager writes; see
// internal/unraid/testdata for the provenance notes.
func writeDockerFiles(t *testing.T, prefs, autostart string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "userprefs.cfg")
	a := filepath.Join(dir, "unraid-autostart")
	if prefs != "" {
		if err := os.WriteFile(p, []byte(prefs), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if autostart != "" {
		if err := os.WriteFile(a, []byte(autostart), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return p, a
}

func ctr(name string, sort int, settings string) db.JobItem {
	return db.JobItem{ItemType: "container", ItemName: name, ItemID: "id-" + name, SortOrder: sort, Settings: settings}
}

func names(items []db.JobItem) string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ItemName
	}
	return strings.Join(out, ",")
}

func boolp(b bool) *bool { return &b }

func intp(n int) *int { return &n }

func TestResolveContainerOrderUnraid(t *testing.T) {
	r, _ := newTestRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t,
		"0=\"mariadb\"\n1=\"gluetun\"\n2=\"nextcloud\"\n", "mariadb 15\ngluetun 400\nnextcloud\n")
	items := []db.JobItem{
		ctr("nextcloud", 0, ""), {ItemType: "folder", ItemName: "docs", SortOrder: 1},
		ctr("zulu", 2, ""), ctr("gluetun", 3, ""), ctr("alpha", 4, ""), ctr("mariadb", 5, ""),
	}
	plan := r.resolveContainerOrder(db.Job{ContainerOrder: db.ContainerOrderUnraid, RespectAutostartDelays: boolp(true)}, items)
	if plan.Source != db.ContainerOrderUnraid || plan.FallbackReason != "" {
		t.Fatalf("source=%q reason=%q", plan.Source, plan.FallbackReason)
	}
	if got := names(plan.Start); got != "mariadb,gluetun,nextcloud,alpha,zulu" {
		t.Errorf("start order = %s", got)
	}
	if got := names(plan.StopOrder()); got != "zulu,alpha,nextcloud,gluetun,mariadb" {
		t.Errorf("stop order = %s", got)
	}
	if plan.PostStartWait("mariadb") != 15 || plan.PostStartWait("gluetun") != 300 || plan.PostStartWait("alpha") != 0 {
		t.Errorf("waits = %v", plan.Waits)
	}
	// Container slots are reordered in place; the folder keeps its position.
	if got := names(applyContainerOrder(items, plan.Start)); got != "mariadb,docs,gluetun,nextcloud,alpha,zulu" {
		t.Errorf("applied = %s", got)
	}
}

func TestResolveContainerOrderFallsBackToCustom(t *testing.T) {
	r, _ := newTestRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "", "")
	items := []db.JobItem{ctr("b", 1, ""), ctr("a", 0, "")}
	plan := r.resolveContainerOrder(db.Job{ContainerOrder: db.ContainerOrderUnraid, RespectAutostartDelays: boolp(true)}, items)
	if plan.Source != db.ContainerOrderCustom || plan.FallbackReason == "" {
		t.Fatalf("want custom fallback, got %q (%q)", plan.Source, plan.FallbackReason)
	}
	if names(plan.Start) != "a,b" {
		t.Errorf("custom order must follow sort_order: %s", names(plan.Start))
	}
}

func TestResolveContainerOrderUnreadablePrefsFallsBack(t *testing.T) {
	r, _ := newTestRunner(t)
	r.dockerUserPrefsPath = t.TempDir() // a directory: present but unreadable as a file
	r.dockerAutostartPath = t.TempDir()
	plan := r.resolveContainerOrder(db.Job{ContainerOrder: db.ContainerOrderUnraid, RespectAutostartDelays: boolp(true)}, []db.JobItem{ctr("a", 0, "")})
	if plan.Source != db.ContainerOrderCustom || !strings.Contains(plan.FallbackReason, "could not be read") {
		t.Fatalf("got %q (%q)", plan.Source, plan.FallbackReason)
	}
	if plan.Waits != nil {
		t.Errorf("unreadable autostart list must disable waits, got %v", plan.Waits)
	}
}

func TestResolveContainerOrderCustomWithoutDelays(t *testing.T) {
	r, _ := newTestRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "0=\"b\"\n", "a 30\n")
	plan := r.resolveContainerOrder(db.Job{ContainerOrder: db.ContainerOrderCustom}, []db.JobItem{ctr("a", 0, ""), ctr("b", 1, "")})
	if plan.Source != db.ContainerOrderCustom || plan.FallbackReason != "" || names(plan.Start) != "a,b" {
		t.Fatalf("got %+v", plan)
	}
	if plan.PostStartWait("a") != 0 {
		t.Error("delays are off unless the Job opts in")
	}
}

func TestEffectiveStopTimeout(t *testing.T) {
	job := db.Job{DefaultStopTimeoutSeconds: intp(45)}
	if got := effectiveStopTimeout(job, map[string]any{"stop_timeout_seconds": float64(120)}); got != 120 {
		t.Errorf("per-container override = %d", got)
	}
	if got := effectiveStopTimeout(job, map[string]any{"stop_timeout_seconds": float64(0)}); got != 45 {
		t.Errorf("0 must fall back to Job default, got %d", got)
	}
	if got := effectiveStopTimeout(db.Job{}, map[string]any{}); got != 0 {
		t.Errorf("unset everywhere must use the daemon default (0), got %d", got)
	}
	if got := effectiveStopTimeout(db.Job{}, map[string]any{"stop_timeout_seconds": float64(9000)}); got != 600 {
		t.Errorf("must cap at 600, got %d", got)
	}
}

// fakeContainers stands in for Docker in the stop_all path.
type fakeContainers struct {
	mu        sync.Mutex
	running   map[string]bool
	stopFail  map[string]bool
	startFail map[string]bool
	stops     []string
	timeouts  []int
	starts    []string
	closed    int
}

func (f *fakeContainers) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func (f *fakeContainers) StopContainersInOrder(ctx context.Context, ts []engine.ContainerStopTarget) engine.BatchStopResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := engine.BatchStopResult{Failed: map[string]error{}}
	for _, t := range ts {
		if !f.running[t.ID] {
			continue
		}
		f.stops = append(f.stops, t.Name)
		f.timeouts = append(f.timeouts, t.TimeoutSeconds)
		if f.stopFail[t.Name] {
			res.Failed[t.Name] = errors.New("stop refused")
			continue
		}
		f.running[t.ID] = false
		res.Stopped = append(res.Stopped, t)
	}
	return res
}

func (f *fakeContainers) StartContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, id)
	if f.startFail[id] {
		return errors.New("start refused")
	}
	f.running[id] = true
	return nil
}

func TestStartContainersInOrderAppliesWaitsExceptAfterLast(t *testing.T) {
	r, _ := newTestRunner(t)
	var slept []time.Duration
	r.sleep = func(ctx context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	f := &fakeContainers{running: map[string]bool{}, startFail: map[string]bool{"id-b": true}}
	plan := containerOrderPlan{Waits: map[string]int{"a": 10, "b": 20, "c": 30}}
	targets := []engine.ContainerStopTarget{{ID: "id-a", Name: "a"}, {ID: "id-b", Name: "b"}, {ID: "id-c", Name: "c"}}
	errs := r.startContainersInOrder(context.Background(), 0, f, targets, plan)
	if strings.Join(f.starts, ",") != "id-a,id-b,id-c" {
		t.Errorf("starts = %v", f.starts)
	}
	// a waits 10 s; b failed to start so no wait; c is last so no wait.
	if len(slept) != 1 || slept[0] != 10*time.Second {
		t.Errorf("slept = %v, want [10s]", slept)
	}
	if len(errs) != 1 || errs["b"] == nil {
		t.Errorf("errs = %v", errs)
	}
}

func TestStartContainersInOrderCancelledWaitStillStartsTheRest(t *testing.T) {
	r, _ := newTestRunner(t)
	sleeps := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The Backup Run is cancelled while the first wait is in progress.
	r.sleep = func(context.Context, time.Duration) error { sleeps++; cancel(); return context.Canceled }
	f := &fakeContainers{running: map[string]bool{}}
	plan := containerOrderPlan{Waits: map[string]int{"a": 10, "b": 20}}
	targets := []engine.ContainerStopTarget{{ID: "id-a", Name: "a"}, {ID: "id-b", Name: "b"}, {ID: "id-c", Name: "c"}}
	errs := r.startContainersInOrder(ctx, 0, f, targets, plan)
	if strings.Join(f.starts, ",") != "id-a,id-b,id-c" || len(errs) != 0 {
		t.Fatalf("cancellation must cut waits, never starts: starts=%v errs=%v", f.starts, errs)
	}
	if sleeps != 1 {
		t.Errorf("after a cancelled wait no further wait should run, got %d", sleeps)
	}
}

func TestApplyRestartFailures(t *testing.T) {
	results := []map[string]any{
		{"name": "a", "status": "ok"},
		{"name": "b", "status": "failed", "error": "archive broke"},
		{"name": "c", "status": "ok"},
	}
	flipped := applyRestartFailures(results, map[string]error{
		"a": errors.New("start refused"), "b": errors.New("start refused too"),
	})
	if len(flipped) != 1 || flipped[0] != "a" {
		t.Fatalf("flipped = %v, want [a]", flipped)
	}
	if results[0]["status"] != "failed" || !strings.Contains(results[0]["error"].(string), "start refused") {
		t.Errorf("a = %v", results[0])
	}
	if !strings.Contains(results[1]["error"].(string), "archive broke") || !strings.Contains(results[1]["error"].(string), "start refused too") {
		t.Errorf("b must keep both errors: %v", results[1])
	}
	if results[2]["status"] != "ok" {
		t.Errorf("c untouched: %v", results[2])
	}
}

// TestRunJobStopAllFollowsUnraidOrder drives a whole stop_all Backup Run with
// Docker faked: containers stop in reverse Docker-tab order with their stop
// timeouts, restart in Docker-tab order with the autostart wait between them
// (none after the last), a container that was not running is never started,
// and the run log names the order source and each wait.
func TestRunJobStopAllFollowsUnraidOrder(t *testing.T) {
	r, d := newTestRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t,
		"0=\"db\"\n1=\"vpn\"\n2=\"app\"\n", "db 15\nvpn 5\napp 60\n")
	var slept []time.Duration
	r.sleep = func(ctx context.Context, dur time.Duration) error { slept = append(slept, dur); return nil }
	f := &fakeContainers{running: map[string]bool{"id-db": true, "id-vpn": true, "id-app": true, "id-idle": false},
		stopFail: map[string]bool{"vpn": true}}
	r.containerControl = func() (containerController, error) { return f, nil }
	r.containerHealth = func(id, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: "app"}, {Name: "db"}, {Name: "vpn"}, {Name: "idle"}}, nil
	}

	storeDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storeDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "s-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "order-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "stop_all",
		ContainerOrder: db.ContainerOrderUnraid, RespectAutostartDelays: boolp(true), DefaultStopTimeoutSeconds: intp(20)})
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range []db.JobItem{ctr("app", 0, `{"stop_timeout_seconds":90}`), ctr("idle", 1, ""), ctr("vpn", 2, ""), ctr("db", 3, "")} {
		it.JobID, it.SortOrder = jobID, i
		if _, err := d.AddJobItem(it); err != nil {
			t.Fatal(err)
		}
	}

	r.RunJob(jobID)

	if got := strings.Join(f.stops, ","); got != "app,vpn,db" {
		t.Errorf("stop order = %s, want app,vpn,db (reverse Docker-tab; idle was not running)", got)
	}
	if got := f.timeouts; len(got) != 3 || got[0] != 90 || got[1] != 20 || got[2] != 20 {
		t.Errorf("stop timeouts = %v, want [90 20 20]", got)
	}
	if got := strings.Join(f.starts, ","); got != "id-db,id-app" {
		t.Errorf("start order = %s, want id-db,id-app (never start what was not stopped)", got)
	}
	if len(slept) != 1 || slept[0] != 15*time.Second {
		t.Errorf("waits = %v, want [15s] (none after the final start)", slept)
	}

	runs, _ := d.GetJobRuns(jobID, 1)
	if len(runs) != 1 {
		t.Fatalf("runs = %v", runs)
	}
	if runs[0].Status == "completed" {
		t.Errorf("a container that failed to stop must not yield a completed run")
	}
	entries, _ := d.ListRunLogEntries(context.Background(), runs[0].ID, 0, 500)
	var logText strings.Builder
	for _, e := range entries {
		logText.WriteString(e.Message + "\n")
	}
	for _, want := range []string{"Container order: unraid", "Waiting 15s after starting db", "Failed: vpn"} {
		if !strings.Contains(logText.String(), want) {
			t.Errorf("run log missing %q:\n%s", want, logText.String())
		}
	}
}

// TestRunJobOneByOneRunsContainersInDockerTabOrder checks the item loop
// follows the resolved order in one_by_one mode, and that a missing
// userprefs.cfg is logged as a fallback to custom.
func TestRunJobOneByOneRunsContainersInDockerTabOrder(t *testing.T) {
	for _, tc := range []struct {
		name, prefs, wantOrder, wantLog string
	}{
		{"unraid", "0=\"db\"\n1=\"app\"\n", "db,app", "Container order: unraid"},
		{"fallback", "", "app,db", "Container order: custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, d := newTestRunner(t)
			r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, tc.prefs, "")
			r.containerLister = func() ([]engine.BackupItem, error) {
				return []engine.BackupItem{{Name: "app"}, {Name: "db"}}, nil
			}
			cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
			destID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "s-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
			jobID, _ := d.CreateJob(db.Job{Name: "obo-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
				Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "one_by_one", ContainerOrder: db.ContainerOrderUnraid})
			for i, it := range []db.JobItem{ctr("app", 0, ""), ctr("db", 1, "")} {
				it.JobID, it.SortOrder = jobID, i
				_, _ = d.AddJobItem(it)
			}
			r.RunJob(jobID)
			runs, _ := d.GetJobRuns(jobID, 1)
			entries, _ := d.ListRunLogEntries(context.Background(), runs[0].ID, 0, 500)
			var order []string
			var all strings.Builder
			for _, e := range entries {
				all.WriteString(e.Message + "\n")
				if rest, ok := strings.CutPrefix(e.Message, "Backing up "); ok {
					order = append(order, strings.Fields(rest)[0])
				}
			}
			if strings.Join(order, ",") != tc.wantOrder {
				t.Errorf("item order = %v, want %s", order, tc.wantOrder)
			}
			if !strings.Contains(all.String(), tc.wantLog) {
				t.Errorf("run log missing %q:\n%s", tc.wantLog, all.String())
			}
		})
	}
}

func TestStopAndRestartWithoutDockerFailEveryContainer(t *testing.T) {
	r, _ := newTestRunner(t)
	r.containerControl = func() (containerController, error) { return nil, errors.New("no docker socket") }
	plan := containerOrderPlan{Start: []db.JobItem{ctr("a", 0, ""), ctr("b", 1, "")}}
	stopped, failures := r.stopAllContainers(context.Background(), 0, db.Job{}, plan, map[string]string{"a": "id-a2"})
	if len(stopped) != 0 || len(failures) != 2 || failures["a"] == nil || failures["b"] == nil {
		t.Fatalf("stopped=%v failures=%v", stopped, failures)
	}
	restart := r.restartStoppedContainers(context.Background(), 0, []engine.ContainerStopTarget{{ID: "x", Name: "a"}}, plan)
	if restart["a"] == nil {
		t.Fatalf("restart failures = %v", restart)
	}
	if stopped, failures := r.stopAllContainers(context.Background(), 0, db.Job{}, containerOrderPlan{}, nil); stopped != nil || len(failures) != 0 {
		t.Fatal("no containers must be a no-op")
	}
}

func TestRestartStoppedContainersLogsFailures(t *testing.T) {
	r, _ := newTestRunner(t)
	f := &fakeContainers{running: map[string]bool{}, startFail: map[string]bool{"id-b": true}}
	r.containerControl = func() (containerController, error) { return f, nil }
	// stopped is in stop order; restart reverses it.
	errs := r.restartStoppedContainers(context.Background(), 0,
		[]engine.ContainerStopTarget{{ID: "id-b", Name: "b"}, {ID: "id-a", Name: "a"}}, containerOrderPlan{})
	if strings.Join(f.starts, ",") != "id-a,id-b" || errs["b"] == nil {
		t.Fatalf("starts=%v errs=%v", f.starts, errs)
	}
}

func TestDockerFileDefaults(t *testing.T) {
	r := &Runner{}
	if r.userPrefsPath() != "/boot/config/plugins/dockerMan/userprefs.cfg" || r.autostartPath() != "/var/lib/docker/unraid-autostart" {
		t.Fatalf("defaults = %q %q", r.userPrefsPath(), r.autostartPath())
	}
}

// fakeContainerBackup stands in for the engine container handler so a
// runner test can drive a container backup to success (or a panic).
type fakeContainerBackup struct {
	mu      sync.Mutex
	backed  []string
	panicOn string
}

func (f *fakeContainerBackup) Backup(_ context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	if item.Name == f.panicOn {
		panic("archive exploded")
	}
	f.mu.Lock()
	f.backed = append(f.backed, item.Name)
	f.mu.Unlock()
	p := filepath.Join(dest, "config.json")
	if err := os.WriteFile(p, []byte(`{"name":"`+item.Name+`"}`), 0o600); err != nil {
		return nil, err
	}
	return &engine.BackupResult{ItemName: item.Name, Success: true, Files: []engine.BackupFile{{Name: "config.json", Size: 16}}}, nil
}

func (f *fakeContainerBackup) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return errors.New("not used")
}

func (f *fakeContainerBackup) ListItems() ([]engine.BackupItem, error) { return nil, nil }

type stopAllFixture struct {
	r       *Runner
	d       *db.DB
	jobID   int64
	docker  *fakeContainers
	backups *fakeContainerBackup
}

// newStopAllFixture builds a stop_all Job over db, vpn and app (Docker-tab
// order db, vpn, app) with Docker and the container engine both faked.
func newStopAllFixture(t *testing.T, itemSettings map[string]string) stopAllFixture {
	t.Helper()
	r, d := newTestRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "0=\"db\"\n1=\"vpn\"\n2=\"app\"\n", "")
	docker := &fakeContainers{running: map[string]bool{"id-db": true, "id-vpn": true, "id-app": true}}
	backups := &fakeContainerBackup{}
	r.containerControl = func() (containerController, error) { return docker, nil }
	r.containerBackupHandler = func() (engine.Handler, error) { return backups, nil }
	r.containerHealth = func(id, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: "app"}, {Name: "db"}, {Name: "vpn"}}, nil
	}
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "s-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "sa-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "stop_all", ContainerOrder: db.ContainerOrderUnraid})
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"app", "vpn", "db"} {
		it := ctr(n, i, itemSettings[n])
		it.JobID = jobID
		if _, err := d.AddJobItem(it); err != nil {
			t.Fatal(err)
		}
	}
	return stopAllFixture{r: r, d: d, jobID: jobID, docker: docker, backups: backups}
}

func (f stopAllFixture) run(t *testing.T) db.JobRun {
	t.Helper()
	f.r.RunJob(f.jobID)
	runs, _ := f.d.GetJobRuns(f.jobID, 1)
	if len(runs) != 1 {
		t.Fatalf("runs = %v", runs)
	}
	return runs[0]
}

func (f stopAllFixture) logText(t *testing.T, runID int64) string {
	t.Helper()
	entries, _ := f.d.ListRunLogEntries(context.Background(), runID, 0, 500)
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.Message + "\n")
	}
	return b.String()
}

// A container that fails to stop is failed and never backed up live; the
// others are backed up while stopped; the run is a Partial Backup.
func TestStopAllStopFailureFailsOnlyThatItem(t *testing.T) {
	f := newStopAllFixture(t, nil)
	f.docker.stopFail = map[string]bool{"vpn": true}
	run := f.run(t)
	if got := strings.Join(f.backups.backed, ","); got != "db,app" {
		t.Errorf("backed up = %s, want db,app (vpn must not be archived live)", got)
	}
	if run.Status != "partial" || run.ItemsDone != 2 || run.ItemsFailed != 1 {
		t.Errorf("run = %s done=%d failed=%d, want partial 2/1", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	if !strings.Contains(f.logText(t, run.ID), "Failed: vpn (container): stop refused") {
		t.Errorf("run log must carry the stop error:\n%s", f.logText(t, run.ID))
	}
	if got := strings.Join(f.docker.starts, ","); got != "id-db,id-app" {
		t.Errorf("starts = %s", got)
	}
}

// A container Vault stopped but could not restart turns its ok item into a
// failed one, moving it from done to failed.
func TestStopAllRestartFailureFailsTheItem(t *testing.T) {
	f := newStopAllFixture(t, nil)
	f.docker.startFail = map[string]bool{"id-app": true}
	run := f.run(t)
	if run.Status != "partial" || run.ItemsDone != 2 || run.ItemsFailed != 1 {
		t.Errorf("run = %s done=%d failed=%d, want partial 2/1", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	if !strings.Contains(f.logText(t, run.ID), "Restart failed: app") {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}
	if f.docker.closed != 2 {
		t.Errorf("Docker clients closed = %d, want 2 (stop and restart)", f.docker.closed)
	}
}

// Keep running (no_stop) is honoured in stop_all: the container is neither
// stopped nor restarted, and is backed up live.
func TestStopAllHonoursNoStop(t *testing.T) {
	f := newStopAllFixture(t, map[string]string{"vpn": `{"no_stop":true}`})
	run := f.run(t)
	if got := strings.Join(f.docker.stops, ","); got != "app,db" {
		t.Errorf("stops = %s, want app,db", got)
	}
	if got := strings.Join(f.docker.starts, ","); got != "id-db,id-app" {
		t.Errorf("starts = %s", got)
	}
	if run.Status != "completed" || strings.Join(f.backups.backed, ",") != "db,vpn,app" {
		t.Errorf("run=%s backed=%v", run.Status, f.backups.backed)
	}
}

// A panic while archiving must still restart every container stop_all took
// down: the restart is a deferred, cancellation-immune step.
func TestStopAllPanicStillRestartsContainers(t *testing.T) {
	f := newStopAllFixture(t, nil)
	f.backups.panicOn = "vpn"
	run := f.run(t)
	if run.Status != "failed" {
		t.Errorf("status = %s, want failed", run.Status)
	}
	if got := strings.Join(f.docker.starts, ","); got != "id-db,id-vpn,id-app" {
		t.Errorf("starts after panic = %s, want every stopped container in start order", got)
	}
}

func TestResolveContainerOrderKeepsDuplicateNames(t *testing.T) {
	r, _ := newTestRunner(t)
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, "0=\"db\"\n1=\"app\"\n", "")
	a1, a2 := ctr("app", 0, ""), ctr("app", 2, "")
	a1.ItemID, a2.ItemID = "old", "new"
	plan := r.resolveContainerOrder(db.Job{ContainerOrder: db.ContainerOrderUnraid}, []db.JobItem{a1, ctr("db", 1, ""), a2})
	var ids []string
	for _, it := range plan.Start {
		ids = append(ids, it.ItemID)
	}
	if strings.Join(ids, ",") != "id-db,old,new" {
		t.Fatalf("start = %v, want each item once: id-db,old,new", ids)
	}
}

func TestResolveContainerOrderReportsUnreadableAutostart(t *testing.T) {
	r, _ := newTestRunner(t)
	r.dockerUserPrefsPath, _ = writeDockerFiles(t, "0=\"a\"\n", "")
	long := filepath.Join(t.TempDir(), "unraid-autostart")
	if err := os.WriteFile(long, []byte(strings.Repeat("x", 70*1024)+" 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.dockerAutostartPath = long
	plan := r.resolveContainerOrder(db.Job{ContainerOrder: db.ContainerOrderUnraid, RespectAutostartDelays: boolp(true)}, []db.JobItem{ctr("a", 0, "")})
	if plan.Waits != nil || !strings.Contains(plan.AutostartReason, "could not be read") {
		t.Fatalf("waits=%v reason=%q", plan.Waits, plan.AutostartReason)
	}
}

func TestLogContainerOrderWarnsWhenAutostartDelaysAreSkipped(t *testing.T) {
	r, d := newTestRunner(t)
	jobID, _ := d.CreateJob(db.Job{Name: "log-" + nextUniqueRunner(t), BackupTypeChain: "full"})
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	r.logContainerOrder(runID, containerOrderPlan{Source: db.ContainerOrderUnraid, Start: []db.JobItem{ctr("a", 0, "")},
		AutostartReason: "the Unraid autostart list could not be read: boom"})
	entries, _ := d.ListRunLogEntries(context.Background(), runID, 0, 10)
	if len(entries) != 1 || entries[0].Level != runLogLevelWarn ||
		!strings.Contains(entries[0].Message, "autostart delays skipped") || !strings.Contains(entries[0].Message, "boom") {
		t.Fatalf("entries = %+v", entries)
	}
}

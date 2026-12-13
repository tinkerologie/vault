package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// orchEvents is one ordered log shared by every fake in a Container Group
// run: Docker stops and starts, dumps, snapshots and archives.
type orchEvents struct {
	mu sync.Mutex
	ev []string
}

func (e *orchEvents) add(s string) { e.mu.Lock(); e.ev = append(e.ev, s); e.mu.Unlock() }
func (e *orchEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ev)
}

// only keeps the events with one of the given prefixes.
func (e *orchEvents) only(prefixes ...string) string {
	var out []string
	for _, ev := range e.list() {
		for _, p := range prefixes {
			if strings.HasPrefix(ev, p) {
				out = append(out, ev)
				break
			}
		}
	}
	return strings.Join(out, " ")
}

// groupDocker is Docker for orchestration tests (IDs are "id-<name>").
type groupDocker struct {
	ev        *orchEvents
	mu        sync.Mutex
	running   map[string]bool
	stopFail  map[string]bool
	startFail map[string]bool
}

func (d *groupDocker) Close() error { return nil }

func (d *groupDocker) StopContainersInOrder(_ context.Context, ts []engine.ContainerStopTarget) engine.BatchStopResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	res := engine.BatchStopResult{Failed: map[string]error{}}
	for _, t := range ts {
		if !d.running[t.ID] {
			continue
		}
		d.ev.add("stop:" + t.Name)
		if d.stopFail[t.Name] {
			res.Failed[t.Name] = errors.New("stop refused")
			continue
		}
		d.running[t.ID] = false
		res.Stopped = append(res.Stopped, t)
	}
	return res
}

func (d *groupDocker) StartContainer(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ev.add("start:" + strings.TrimPrefix(id, "id-"))
	if d.startFail[id] {
		return errors.New("start refused")
	}
	d.running[id] = true
	return nil
}

// groupProber answers ProbeContainer from the fake Docker's running state;
// every container's volume source is /mnt/cache/appdata/<name>.
type groupProber struct {
	docker    *groupDocker
	unchanged map[string]bool
	noVolumes map[string]bool
	items     map[string]engine.BackupItem
	mu        sync.Mutex
}

func (p *groupProber) Close() error { return nil }

func (p *groupProber) ProbeContainer(_ context.Context, item engine.BackupItem) (engine.ContainerProbe, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.items == nil {
		p.items = map[string]engine.BackupItem{}
	}
	p.items[item.Name] = item
	p.docker.mu.Lock()
	running := p.docker.running["id-"+item.Name]
	p.docker.mu.Unlock()
	probe := engine.ContainerProbe{ID: "id-" + item.Name, Running: running, Changed: !p.unchanged[item.Name]}
	if !p.noVolumes[item.Name] {
		probe.Sources = []string{"/mnt/cache/appdata/" + item.Name}
	}
	return probe, nil
}

// groupSnaps plans one ZFS snapshot covering whatever it is given, unless
// a source is listed as ineligible.
type groupSnaps struct {
	ev         *orchEvents
	ineligible map[string]string
	takeErr    error
	plans      [][]string
	released   int
	mu         sync.Mutex
}

func (s *groupSnaps) Plan(sources []string) (batchSnapshotPlan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sorted := slices.Clone(sources)
	sort.Strings(sorted)
	s.plans = append(s.plans, sorted)
	for _, src := range sorted {
		if reason, ok := s.ineligible[src]; ok {
			return nil, &snapresume.IneligibleError{Reason: reason}
		}
	}
	return &groupSnapPlan{s: s, sources: sorted}, nil
}

type groupSnapPlan struct {
	s       *groupSnaps
	sources []string
}

func (p *groupSnapPlan) Filesystem() snapresume.Filesystem { return snapresume.ZFS }
func (p *groupSnapPlan) Targets() []string               { return []string{"cache/appdata"} }
func (p *groupSnapPlan) Take(context.Context) (batchSnapshotSession, error) {
	p.s.ev.add("snapshot")
	if p.s.takeErr != nil {
		return nil, p.s.takeErr
	}
	return &groupSnapSession{p: p}, nil
}

type groupSnapSession struct {
	p    *groupSnapPlan
	once sync.Once
}

func (s *groupSnapSession) ReadPath(src string) (string, bool) {
	if slices.Contains(s.p.sources, src) {
		return "/snap" + src, true
	}
	return "", false
}
func (s *groupSnapSession) Filesystem() snapresume.Filesystem { return snapresume.ZFS }
func (s *groupSnapSession) Release() {
	s.once.Do(func() {
		s.p.s.ev.add("release")
		s.p.s.mu.Lock()
		s.p.s.released++
		s.p.s.mu.Unlock()
	})
}

// groupBackup is the container engine: it records each archive, the
// settings it was given, and whether a shared view and pre-stop dump rode
// on its context.
type groupBackup struct {
	ev       *orchEvents
	mu       sync.Mutex
	settings map[string]map[string]any
	views    map[string]bool
	dumps    map[string]bool
	panicOn  string
	cancel   func()
	cancelOn string
}

func (b *groupBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	if item.Name == b.panicOn {
		panic("archive exploded")
	}
	b.ev.add("archive:" + item.Name)
	b.mu.Lock()
	b.settings[item.Name] = item.Settings
	b.views[item.Name] = engine.SnapshotViewFrom(ctx) != nil
	_, b.dumps[item.Name] = engine.PreStopDatabaseDumpFrom(ctx, item.Name)
	b.mu.Unlock()
	if item.Name == b.cancelOn && b.cancel != nil {
		b.cancel()
		return nil, context.Canceled
	}
	p := filepath.Join(dest, "config.json")
	if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
		return nil, err
	}
	return &engine.BackupResult{ItemName: item.Name, Success: true, Files: []engine.BackupFile{{Name: "config.json", Size: 2}}}, nil
}

func (b *groupBackup) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return errors.New("not used")
}
func (b *groupBackup) ListItems() ([]engine.BackupItem, error) { return nil, nil }

// groupDumper is the pre-stop Database Dump hook.
type groupDumper struct{ ev *orchEvents }

func (g *groupDumper) PreStopDatabaseDumpFor(_ context.Context, _, name, stageDir string, _ engine.ProgressFunc) *engine.LiveDatabaseDump {
	g.ev.add("dump:" + name)
	p := filepath.Join(stageDir, "vault-dbdump-"+name+"-database.sql")
	_ = os.WriteFile(p, []byte("SQL"), 0o600)
	return &engine.LiveDatabaseDump{Artifact: engine.DatabaseDumpFile, Path: p,
		Report: engine.DatabaseDumpReport{ItemName: name, Captured: true}}
}

type groupFixture struct {
	r      *Runner
	d      *db.DB
	jobID  int64
	ev     *orchEvents
	docker *groupDocker
	prober *groupProber
	snaps  *groupSnaps
	backup *groupBackup
	slept  []time.Duration
}

// newGroupFixture builds a Job over containers given as name -> settings,
// in sort_order, with Docker-tab order dockerOrder (start order) and the
// autostart waits in autostart. Every container is running.
func newGroupFixture(t *testing.T, mode string, dockerOrder, autostart string, items [][2]string) *groupFixture {
	t.Helper()
	r, d := newTestRunner(t)
	f := &groupFixture{r: r, d: d, ev: &orchEvents{}}
	r.dockerUserPrefsPath, r.dockerAutostartPath = writeDockerFiles(t, dockerOrder, autostart)
	r.sleep = func(_ context.Context, dur time.Duration) error {
		f.ev.add("wait:" + dur.String())
		f.slept = append(f.slept, dur)
		return nil
	}
	f.docker = &groupDocker{ev: f.ev, running: map[string]bool{}}
	var listed []engine.BackupItem
	for _, it := range items {
		f.docker.running["id-"+it[0]] = true
		listed = append(listed, engine.BackupItem{Name: it[0]})
	}
	f.prober = &groupProber{docker: f.docker}
	f.snaps = &groupSnaps{ev: f.ev}
	f.backup = &groupBackup{ev: f.ev, settings: map[string]map[string]any{}, views: map[string]bool{}, dumps: map[string]bool{}}
	r.containerControl = func() (containerController, error) { return f.docker, nil }
	r.containerProbe = func() (containerProber, error) { return f.prober, nil }
	r.batchSnapshots = f.snaps
	r.containerBackupHandler = func() (engine.Handler, error) { return f.backup, nil }
	r.snapshotReaper = func(context.Context) snapresume.ReapReport { return snapresume.ReapReport{} }
	r.containerHealth = func(_, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		return &engine.HealthCheckResult{ContainerName: name, Status: "running"}, nil
	}
	r.containerLister = func() ([]engine.BackupItem, error) { return listed, nil }
	orig := newPreStopDumper
	t.Cleanup(func() { newPreStopDumper = orig })
	newPreStopDumper = func() (preStopDumper, error) { return &groupDumper{ev: f.ev}, nil }

	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "g-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	on := true
	jobID, err := d.CreateJob(db.Job{Name: "grp-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: mode,
		ContainerOrder: db.ContainerOrderUnraid, RespectAutostartDelays: boolp(true), SnapshotResume: &on})
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range items {
		ji := ctr(it[0], i, it[1])
		ji.JobID = jobID
		if _, err := d.AddJobItem(ji); err != nil {
			t.Fatal(err)
		}
	}
	f.jobID = jobID
	return f
}

func (f *groupFixture) run(t *testing.T) db.JobRun {
	t.Helper()
	f.r.RunJob(f.jobID)
	runs, _ := f.d.GetJobRuns(f.jobID, 1)
	if len(runs) != 1 {
		t.Fatalf("runs = %v", runs)
	}
	return runs[0]
}

func (f *groupFixture) results(t *testing.T, run db.JobRun) map[string]map[string]any {
	t.Helper()
	var items []map[string]any
	if err := json.Unmarshal([]byte(run.Log), &items); err != nil {
		t.Fatalf("run log %q: %v", run.Log, err)
	}
	out := map[string]map[string]any{}
	for _, it := range items {
		out[it["name"].(string)] = it
	}
	return out
}

func (f *groupFixture) logText(t *testing.T, runID int64) string {
	t.Helper()
	entries, _ := f.d.ListRunLogEntries(context.Background(), runID, 0, 500)
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.Message + "\n")
	}
	return b.String()
}

func (f *groupFixture) running(name string) bool {
	f.docker.mu.Lock()
	defer f.docker.mu.Unlock()
	return f.docker.running["id-"+name]
}

// The group runs at its first member's position: live Database Dumps, stop
// in reverse start order, one shared snapshot, the whole group restarted in
// start order with its autostart wait (none after the last member), then
// the members archived from the snapshot, and only then the snapshot
// released. The ungrouped container runs after the group.
func TestContainerGroupSharedSnapshotSequence(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"web\"\n2=\"app\"\n", "db 5\napp 9\n", [][2]string{
		{"web", ""}, {"app", `{"group":"stack"}`}, {"db", `{"group":"stack","database_dump":true}`},
	})
	run := f.run(t)
	if run.Status != "completed" || run.ItemsDone != 3 {
		t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	want := "dump:db stop:app stop:db snapshot start:db wait:5s start:app archive:db archive:app release archive:web"
	if got := f.ev.only("dump:", "stop:", "start:", "snapshot", "wait:", "archive:", "release"); got != want {
		t.Fatalf("sequence =\n %s\nwant\n %s", got, want)
	}
	if got := f.snaps.plans; len(got) != 1 || strings.Join(got[0], ",") != "/mnt/cache/appdata/app,/mnt/cache/appdata/db" {
		t.Fatalf("one shared plan over both members expected, got %v", got)
	}
	for _, n := range []string{"db", "app"} {
		s := f.backup.settings[n]
		if s["no_stop"] != true || s[engine.SettingSnapshotViewRequired] != true || !f.backup.views[n] {
			t.Errorf("%s: settings=%v view=%v; the group stopped it and it must archive from the shared snapshot", n, s, f.backup.views[n])
		}
	}
	if !f.backup.dumps["db"] {
		t.Error("db's pre-stop dump must reach its backup")
	}
	if _, forced := f.backup.settings["web"]["no_stop"]; forced || f.backup.views["web"] {
		t.Errorf("ungrouped web must run the normal path: %v", f.backup.settings["web"])
	}
	res := f.results(t, run)
	for _, n := range []string{"db", "app"} {
		if res[n]["container_group"] != "stack" || res[n]["snapshot_mode"] != "zfs" {
			t.Errorf("%s result = %v", n, res[n])
		}
		if _, ok := res[n]["container_downtime_ms"]; !ok {
			t.Errorf("%s: downtime not recorded: %v", n, res[n])
		}
	}
	text := f.logText(t, run.ID)
	for _, want := range []string{
		`Container Group "stack": db, app`,
		`Container Group "stack": stopping app, db`,
		`Container Group "stack": ZFS snapshot of 1 dataset(s) shared by db, app`,
		`Container Group "stack": restarted db, app`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("run log missing %q:\n%s", want, text)
		}
	}
	for _, n := range []string{"db", "app", "web"} {
		if !f.running(n) {
			t.Errorf("%s left down", n)
		}
	}
}

// Without an eligible snapshot the group stays stopped while every member
// is archived, then restarts in start order.
func TestContainerGroupFallbackArchivesWhileStopped(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"app\"\n", "db 5\n", [][2]string{
		{"app", `{"group":"stack"}`}, {"db", `{"group":"stack"}`},
	})
	f.snaps.ineligible = map[string]string{"/mnt/cache/appdata/db": "/mnt/cache/appdata/db is on a filesystem that is not ZFS or btrfs"}
	run := f.run(t)
	if run.Status != "completed" {
		t.Fatalf("a fallback is informational; status = %s", run.Status)
	}
	want := "stop:app stop:db archive:db archive:app start:db wait:5s start:app"
	if got := f.ev.only("stop:", "start:", "snapshot", "wait:", "archive:"); got != want {
		t.Fatalf("sequence = %s, want %s", got, want)
	}
	if f.backup.views["db"] || f.backup.settings["db"][engine.SettingSnapshotViewRequired] != nil {
		t.Error("no snapshot was taken, so none may be required")
	}
	res := f.results(t, run)
	if res["db"]["snapshot_mode"] != "fallback" || !strings.Contains(res["db"]["snapshot_fallback_reason"].(string), "not ZFS or btrfs") {
		t.Errorf("db = %v", res["db"])
	}
}

// A member that will not stop aborts only its group: members already
// stopped restart at once in start order, every group item fails (Partial
// Backup), nothing of the group is archived, and the rest of the Job runs.
func TestContainerGroupStopFailureAbortsOnlyThatGroup(t *testing.T) {
	f := newGroupFixture(t, "one_by_one", "0=\"db\"\n1=\"cache\"\n2=\"app\"\n3=\"web\"\n", "db 5\ncache 7\n", [][2]string{
		{"app", `{"group":"stack"}`}, {"cache", `{"group":"stack"}`}, {"db", `{"group":"stack"}`}, {"web", ""},
	})
	f.docker.stopFail = map[string]bool{"db": true}
	run := f.run(t)
	if run.Status != "partial" || run.ItemsDone != 1 || run.ItemsFailed != 3 {
		t.Fatalf("run = %s done=%d failed=%d, want partial 1/3", run.Status, run.ItemsDone, run.ItemsFailed)
	}
	want := "stop:app stop:cache stop:db start:cache wait:7s start:app archive:web"
	if got := f.ev.only("stop:", "start:", "snapshot", "wait:", "archive:"); got != want {
		t.Fatalf("sequence = %s, want %s", got, want)
	}
	res := f.results(t, run)
	for _, n := range []string{"db", "cache", "app"} {
		if res[n]["status"] != "failed" || !strings.Contains(res[n]["error"].(string), "stop refused") {
			t.Errorf("%s = %v", n, res[n])
		}
	}
	if !strings.Contains(f.logText(t, run.ID), `Container Group "stack" aborted`) {
		t.Errorf("run log:\n%s", f.logText(t, run.ID))
	}
	if f.snaps.released != 0 || len(f.snaps.plans) != 1 {
		t.Errorf("plans=%v released=%d", f.snaps.plans, f.snaps.released)
	}
}

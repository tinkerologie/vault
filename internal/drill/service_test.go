package drill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/tempdir"
	"github.com/tinkerologie/vault/internal/testutil"
)

// fakeHost stands in for the Runner. extract "restores" an item by running
// fill on the staging directory. Unless list is set, every item's backup
// lists one database, config/app.db.
type fakeHost struct {
	mu        sync.Mutex
	fill      func(ctx context.Context, item, dir string) error
	list      func(item string) (Listing, error)
	paths     [][]string
	scratches []string
	holdErr   error
	held      int
	order     []string
	admitErr  error
	admitted  atomic.Int32
	finished  atomic.Int32
	extracted []string
	dirs      []string
	events    []map[string]any
	activity  []string
	// dump "restores" an item's Database Dump into dir (#794).
	dump     func(ctx context.Context, item, dir string) (string, error)
	dumpDirs []string
}

func (h *fakeHost) ExtractDumpForDrill(ctx context.Context, _ db.RestorePoint, item, dir string) (string, error) {
	h.mu.Lock()
	h.dumpDirs = append(h.dumpDirs, dir)
	h.order = append(h.order, fmt.Sprintf("dump held=%d", h.held))
	fn := h.dump
	h.mu.Unlock()
	if fn == nil {
		return "", errors.New("no dump")
	}
	return fn(ctx, item, dir)
}

func (h *fakeHost) AdmitDrill() (context.Context, func(), error) {
	if h.admitErr != nil {
		return nil, nil, h.admitErr
	}
	h.admitted.Add(1)
	return context.Background(), func() { h.finished.Add(1) }, nil
}

func (h *fakeHost) HoldDestinationForDrill(ctx context.Context, _ db.RestorePoint) (context.Context, func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holdErr != nil {
		return nil, nil, h.holdErr
	}
	h.held++
	h.order = append(h.order, "hold")
	return ctx, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.held--
		h.order = append(h.order, "release")
	}, nil
}

func (h *fakeHost) ListForDrill(_ context.Context, _ db.RestorePoint, item, _ string) (Listing, error) {
	h.mu.Lock()
	h.order = append(h.order, fmt.Sprintf("list held=%d", h.held))
	h.mu.Unlock()
	if h.list != nil {
		return h.list(item)
	}
	return Listing{Files: []engine.TarIndexEntry{{Path: "config/app.db", Size: 1}, {Path: "config/readme.txt", Size: 1}}}, nil
}

func (h *fakeHost) ExtractForDrill(ctx context.Context, rp db.RestorePoint, item, typ string, paths []string, dir, scratch string) error {
	h.mu.Lock()
	h.extracted = append(h.extracted, item)
	h.dirs = append(h.dirs, dir)
	h.paths = append(h.paths, paths)
	h.scratches = append(h.scratches, scratch)
	h.order = append(h.order, fmt.Sprintf("extract held=%d", h.held))
	fill := h.fill
	h.mu.Unlock()
	if fill == nil {
		return nil
	}
	return fill(ctx, item, dir)
}

func (h *fakeHost) Broadcast(msg map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, msg)
}

func (h *fakeHost) LogActivity(level, category, message string, _ map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.activity = append(h.activity, level+"|"+category+"|"+message)
}

type fixture struct {
	t     *testing.T
	db    *db.DB
	host  *fakeHost
	svc   *Service
	jobID int64
	stage string
}

// newFixture opens a database and a service staging under a private
// override, with plenty of free space.
func newFixture(t *testing.T, kinds ...Kind) *fixture {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	t.Cleanup(tempdir.SetCachePathsForTest([]string{"/nonexistent-cache-path"}))
	stage, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting("staging_dir_override", stage); err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "apps", BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if len(kinds) == 0 {
		kinds = DefaultKinds()
	}
	host := &fakeHost{}
	svc := NewService(d, host, Limits{DiskPoll: 5 * time.Millisecond}, kinds...)
	svc.freeSpace = func(string) (uint64, error) { return 1 << 50, nil }
	svc.SetRAMCheck(func(string) bool { return false })
	svc.usage = func(string) (int64, error) { return 0, nil }
	return &fixture{t: t, db: d, host: host, svc: svc, jobID: jobID, stage: stage}
}

type item struct {
	name, typ, kind string
	size            int64
}

// restorePoint records a backup run whose item results carry the given
// Database Dumps, and its Restore Point.
func (f *fixture) restorePoint(items ...item) db.RestorePoint {
	f.t.Helper()
	var results []map[string]any
	sizes := map[string]int64{}
	for _, it := range items {
		r := map[string]any{"name": it.name, "type": it.typ, "status": "ok"}
		if it.kind != "" {
			r["database_dump"] = map[string]any{"captured": true, "kind": it.kind}
		}
		results = append(results, r)
		sizes[it.name] = it.size
	}
	logJSON, _ := json.Marshal(results)
	runID, err := f.db.CreateJobRun(db.JobRun{JobID: f.jobID, Status: "completed", RunType: "backup"})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(logJSON), runID); err != nil {
		f.t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"item_sizes": sizes})
	id, err := f.db.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: f.jobID, BackupType: "full", StoragePath: "x", Metadata: string(meta)})
	if err != nil {
		f.t.Fatal(err)
	}
	rp, err := f.db.GetRestorePoint(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return rp
}

// drill starts a drill and waits for it.
func (f *fixture) drill(rp db.RestorePoint) db.RestoreDrillRun {
	f.t.Helper()
	run, err := f.svc.Start(context.Background(), Request{JobID: f.jobID, RestorePoint: rp})
	if err != nil {
		f.t.Fatalf("Start: %v", err)
	}
	if run.Status != db.DrillStatusRunning || run.ID == 0 {
		f.t.Fatalf("started run = %+v", run)
	}
	f.svc.Wait()
	got, err := f.db.GetRestoreDrillRun(context.Background(), run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

// assertStagingGone checks every staging directory used was removed.
func (f *fixture) assertStagingGone() {
	f.t.Helper()
	for _, d := range f.host.dirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			f.t.Errorf("staging %s left behind: %v", d, err)
		}
	}
	if f.host.admitted.Load() != f.host.finished.Load() {
		f.t.Errorf("admitted %d drills, finished %d", f.host.admitted.Load(), f.host.finished.Load())
	}
	if _, active := f.svc.Active(); active {
		f.t.Error("a drill is still active")
	}
}

func fillDB(rows int) func(context.Context, string, string) error {
	return func(_ context.Context, _ string, dir string) error {
		return writeDBFile(filepath.Join(dir, "config", "app.db"), rows)
	}
}

func writeDBFile(path string, rows int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return writeDBErr(path, rows)
}

func TestDrillPassesHealthySQLiteDatabases(t *testing.T) {
	f := newFixture(t)
	var seen []db.RestoreDrillRun
	f.svc.AddObserver(func(run db.RestoreDrillRun) { seen = append(seen, run) })
	var mode os.FileMode
	f.host.fill = func(ctx context.Context, item, dir string) error {
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
		if filepath.Dir(filepath.Dir(dir)) != filepath.Join(f.stage, tempdir.StageDirName) || filepath.Base(dir) != "data" {
			return fmt.Errorf("staging %s is not under the override", dir)
		}
		return fillDB(5)(ctx, item, dir)
	}
	rp := f.restorePoint(item{"plex", "container", "sqlite", 1 << 20}, item{"sonarr", "container", "sqlite", 1 << 20}, item{"photos", "folder", "", 1 << 20})
	run := f.drill(rp)

	if run.Status != db.DrillStatusPassed || run.ItemsTotal != 2 || run.ItemsPassed != 2 || run.Summary != "2 of 2 passed" {
		t.Fatalf("run = %+v", run)
	}
	if run.RestorePointID == nil || *run.RestorePointID != rp.ID || run.RestorePointCreatedAt == nil || run.Trigger != db.DrillTriggerManual {
		t.Fatalf("run point = %+v", run)
	}
	if got := strings.Join(f.host.extracted, ","); got != "plex,sonarr" {
		t.Fatalf("extracted %q: items run one at a time, DB-backed only", got)
	}
	// Only the listed database is restored, never the whole item, and
	// scratch files stay inside the drill's own staging.
	for i, paths := range f.host.paths {
		if strings.Join(paths, ",") != "config/app.db" {
			t.Errorf("extracted paths %v", paths)
		}
		if filepath.Dir(f.host.scratches[i]) != filepath.Dir(f.host.dirs[i]) || filepath.Base(f.host.scratches[i]) != "scratch" {
			t.Errorf("scratch %s is not beside %s", f.host.scratches[i], f.host.dirs[i])
		}
	}
	if mode != 0o700 {
		t.Errorf("staging mode %o, want 0700", mode)
	}
	for _, it := range run.Items {
		if it.Status != db.DrillItemPassed || it.DBEngine != "sqlite" || !strings.Contains(it.ProbeDetail, "config/app.db") {
			t.Errorf("item = %+v", it)
		}
	}
	f.assertStagingGone()
	if len(seen) != 1 || len(seen[0].Items) != 2 || seen[0].Status != db.DrillStatusPassed {
		t.Fatalf("observer saw %+v", seen)
	}
	if len(f.host.events) != 2 || f.host.events[0]["type"] != "restore_drill_started" || f.host.events[1]["status"] != db.DrillStatusPassed {
		t.Fatalf("events = %v", f.host.events)
	}
	if len(f.host.activity) != 1 || !strings.HasPrefix(f.host.activity[0], "info|restore|Restore Drill passed") {
		t.Fatalf("activity = %v", f.host.activity)
	}
}

func TestDrillRollsUpFailuresAndSkips(t *testing.T) {
	f := newFixture(t)
	f.host.fill = func(_ context.Context, item, dir string) error {
		switch item {
		case "good":
			return writeDBFile(filepath.Join(dir, "config", "app.db"), 3)
		case "bad":
			if err := os.MkdirAll(filepath.Join(dir, "config"), 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "config", "app.db"), append([]byte("SQLite format 3\x00"), make([]byte, 200)...), 0o600)
		default:
			return fmt.Errorf("reading %s/volume.tar: unexpected EOF", dir)
		}
	}
	rp := f.restorePoint(item{"good", "container", "sqlite", 1}, item{"bad", "container", "sqlite", 1},
		item{"broken", "folder", "sqlite", 1}, item{"pg", "container", "postgres", 1})
	run := f.drill(rp)
	if run.Status != db.DrillStatusPartial || run.ItemsPassed != 1 || run.ItemsFailed != 2 || run.ItemsSkipped != 1 {
		t.Fatalf("run = %+v", run)
	}
	byName := map[string]db.RestoreDrillItem{}
	for _, it := range run.Items {
		byName[it.ItemName] = it
	}
	if it := byName["broken"]; it.Status != db.DrillItemFailed || !strings.Contains(it.ErrorSummary, "<staging>/data/volume.tar") || strings.Contains(it.ErrorSummary, f.stage) {
		t.Errorf("extraction failure = %+v", it)
	}
	if it := byName["pg"]; it.Status != db.DrillItemSkipped || it.DBEngine != "postgres" || !strings.Contains(it.ErrorSummary, "not available") {
		t.Errorf("engine with no drill kind = %+v", it)
	}
	if strings.Contains(strings.Join(f.host.extracted, ","), "pg") {
		t.Error("an item no kind wants was extracted")
	}
	if !strings.HasPrefix(f.host.activity[0], "error|restore|Restore Drill partial") {
		t.Errorf("activity = %v", f.host.activity)
	}
	f.assertStagingGone()
}

func TestDrillRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	empty := f.restorePoint(item{"photos", "folder", "", 1})
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID, RestorePoint: empty}); !errors.Is(err, ErrNoDatabaseDumps) {
		t.Errorf("no dumps = %v", err)
	}
	rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID + 1, RestorePoint: rp}); !errors.Is(err, ErrWrongJob) {
		t.Errorf("wrong job = %v", err)
	}
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID, RestorePoint: rp, Trigger: "cron"}); err == nil {
		t.Error("unknown trigger accepted")
	}
	legacy := rp
	legacy.LegacySource = "appdata.backup"
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID, RestorePoint: legacy}); !errors.Is(err, ErrLegacyRestorePoint) {
		t.Errorf("legacy = %v", err)
	}
	noRun := rp
	noRun.JobRunID = 0
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID, RestorePoint: noRun}); !errors.Is(err, ErrNoDatabaseDumps) {
		t.Errorf("no run = %v", err)
	}
	f.host.admitErr = errors.New("daemon is draining")
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID, RestorePoint: rp}); err == nil || !strings.Contains(err.Error(), "draining") {
		t.Errorf("draining = %v", err)
	}
	// A refused start leaves the slot free.
	f.host.admitErr = nil
	if run := f.drill(rp); run.Status != db.DrillStatusFailed { // the fake extracts nothing
		t.Errorf("drill after refusals = %+v", run)
	}
	if runs, _ := f.db.ListRestoreDrillRunsForJob(ctx, f.jobID, 0); len(runs) != 1 {
		t.Errorf("refusals recorded drills: %d", len(runs))
	}
}

func TestDrillConcurrencyIsOne(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	var inside, maxInside atomic.Int32
	f.host.fill = func(ctx context.Context, item, dir string) error {
		n := inside.Add(1)
		for {
			m := maxInside.Load()
			if n <= m || maxInside.CompareAndSwap(m, n) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		inside.Add(-1)
		return writeDBFile(filepath.Join(dir, "config", "app.db"), 1)
	}
	rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
	first, err := f.svc.Start(context.Background(), Request{JobID: f.jobID, RestorePoint: rp})
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	if active, ok := f.svc.Active(); !ok || active.ID != first.ID {
		t.Fatalf("active = %+v %v", active, ok)
	}
	if _, err := f.svc.Start(context.Background(), Request{JobID: f.jobID, RestorePoint: rp}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second manual drill = %v, want ErrBusy", err)
	}
	// A scheduled drill waits for the slot instead.
	done := make(chan db.RestoreDrillRun, 1)
	go func() {
		run, err := f.svc.Run(context.Background(), Request{JobID: f.jobID, RestorePoint: rp, Trigger: db.DrillTriggerScheduled})
		if err != nil {
			t.Error(err)
		}
		done <- run
	}()
	close(release)
	run := <-done
	f.svc.Wait()
	if run.Status != db.DrillStatusPassed || run.Trigger != db.DrillTriggerScheduled || len(run.Items) != 1 {
		t.Fatalf("scheduled run = %+v", run)
	}
	if maxInside.Load() != 1 {
		t.Fatalf("%d drills ran at once", maxInside.Load())
	}
	// A waiting scheduled drill gives up with its context.
	f.svc.sem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.svc.Run(ctx, Request{JobID: f.jobID, RestorePoint: rp}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v", err)
	}
	<-f.svc.sem
	f.assertStagingGone()
}

func TestDrillCancelStopsAndCleansUp(t *testing.T) {
	f := newFixture(t)
	entered := make(chan struct{})
	f.host.fill = func(ctx context.Context, _ string, dir string) error {
		if err := writeDBFile(filepath.Join(dir, "config", "app.db"), 1); err != nil {
			return err
		}
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	rp := f.restorePoint(item{"plex", "container", "sqlite", 1}, item{"sonarr", "container", "sqlite", 1})
	run, err := f.svc.Start(context.Background(), Request{JobID: f.jobID, RestorePoint: rp})
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	if f.svc.Cancel(run.ID + 99) {
		t.Fatal("cancelled a drill that is not running")
	}
	if !f.svc.Cancel(run.ID) {
		t.Fatal("Cancel refused the running drill")
	}
	f.svc.Wait()
	got, _ := f.db.GetRestoreDrillRun(context.Background(), run.ID)
	if got.Status != db.DrillStatusCancelled || !strings.HasPrefix(got.Summary, "Cancelled") || len(got.Items) != 2 {
		t.Fatalf("cancelled run = %+v", got)
	}
	for _, it := range got.Items {
		if it.Status != db.DrillItemCancelled {
			t.Errorf("item = %+v", it)
		}
	}
	if len(f.host.extracted) != 1 {
		t.Errorf("extracted %v after cancel", f.host.extracted)
	}
	f.assertStagingGone()
	if f.svc.Cancel(run.ID) {
		t.Error("cancelled a finished drill")
	}
}

func TestDrillTimeLimit(t *testing.T) {
	f := newFixture(t)
	f.svc.limits.RunTimeout = 20 * time.Millisecond
	f.host.fill = func(ctx context.Context, _ string, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
	if run.Status != db.DrillStatusCancelled || !strings.Contains(run.Summary, "time limit") {
		t.Fatalf("run = %+v", run)
	}
	f.assertStagingGone()
}

type panicKind struct{}

func (panicKind) Engine() string { return "boom" }
func (panicKind) Plan(Candidate, Listing) (Plan, bool) {
	return Plan{Paths: []string{"config/app.db"}}, true
}
func (panicKind) Drill(context.Context, Workspace, Plan) Result {
	panic("kind exploded")
}

func TestDrillPanicIsRecordedAndCleanedUp(t *testing.T) {
	f := newFixture(t, panicKind{})
	f.host.fill = fillDB(1)
	run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
	if run.Status != db.DrillStatusFailed || !strings.Contains(run.Summary, "Internal error") {
		t.Fatalf("run = %+v", run)
	}
	f.assertStagingGone()
	// The slot is free again.
	f.svc.kinds = DefaultKinds()
	if run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1})); run.Status != db.DrillStatusPassed {
		t.Fatalf("drill after a panic = %+v", run)
	}
}

func TestDrillDiskAndSizeBounds(t *testing.T) {
	big := func(f *fixture, size int64) {
		f.host.list = func(string) (Listing, error) {
			return Listing{Files: []engine.TarIndexEntry{{Path: "config/app.db", Size: size / 2}}, DownloadBytes: size / 2}, nil
		}
	}
	t.Run("item larger than the cap is not extracted", func(t *testing.T) {
		f := newFixture(t)
		f.svc.limits.MaxItemBytes = 1 << 20
		big(f, 2<<20)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "at most 1.0 MiB") || len(f.host.extracted) != 0 {
			t.Fatalf("run = %+v, extracted %v", run, f.host.extracted)
		}
	})
	t.Run("not enough free space to start", func(t *testing.T) {
		f := newFixture(t)
		f.svc.freeSpace = func(string) (uint64, error) { return 3 << 30, nil }
		big(f, 2<<30)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "Not enough free space") || len(f.host.extracted) != 0 {
			t.Fatalf("run = %+v", run)
		}
		f.assertStagingGone()
	})
	t.Run("space running low stops the item", func(t *testing.T) {
		f := newFixture(t)
		var low atomic.Bool
		f.svc.freeSpace = func(string) (uint64, error) {
			if low.Load() {
				return 1 << 20, nil
			}
			return 1 << 50, nil
		}
		f.host.fill = func(ctx context.Context, _ string, dir string) error {
			low.Store(true) // the extraction fills the disk
			<-ctx.Done()
			return ctx.Err()
		}
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "ran low on free space") {
			t.Fatalf("run = %+v", run)
		}
		f.assertStagingGone()
	})
	t.Run("RAM-backed staging", func(t *testing.T) {
		f := newFixture(t)
		f.svc.ramBacked = func(string) bool { return true }
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "RAM") || len(f.host.extracted) != 0 {
			t.Fatalf("run = %+v", run)
		}
		f.assertStagingGone()
	})
	t.Run("no staging location", func(t *testing.T) {
		f := newFixture(t)
		f.svc.createStaging = func(string) (tempdir.DrillDir, error) { return tempdir.DrillDir{}, tempdir.ErrNoDrillStaging }
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "No drill staging") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("container drill budgets only selected volume downloads", func(t *testing.T) {
		f := newFixture(t)
		f.svc.limits.MaxItemBytes = 1 << 20 // 1 MiB max item budget
		f.svc.limits.ReserveBytes = 2 << 30 // 2 GiB reserve
		f.svc.freeSpace = func(string) (uint64, error) { return (2 << 30) + (2 << 20), nil }
		f.host.list = func(string) (Listing, error) {
			return Listing{
				Files: []engine.TarIndexEntry{{Path: "/config/app.db", Size: 4096}},
				// DownloadBytes includes all volumes (10 GiB media), but DownloadSteps
				// lets DownloadBytesFor select only /config (8 KiB).
				DownloadBytes: (10 << 30) + 8192 + 512,
				DownloadSteps: []StepDownload{{
					BaseBytes:       512,
					AllDestinations: []string{"/config", "/media"},
					Volumes: []VolumeDownload{
						{Destinations: []string{"/config"}, Size: 8192},
						{Destinations: []string{"/media"}, Size: 10 << 30},
					},
				}},
			}, nil
		}
		f.host.fill = fillDB(2)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 10 << 30}))
		if run.Status != db.DrillStatusPassed {
			t.Fatalf("drill with unselected 10 GiB volume should pass under 1 MiB budget, got %+v", run)
		}
		f.assertStagingGone()
	})
	t.Run("multi-step classic container chain budgets merged archive copy while excluding unselected volumes", func(t *testing.T) {
		f := newFixture(t)
		f.svc.limits.MaxItemBytes = 500 << 20
		f.svc.limits.ReserveBytes = 2 << 30
		f.svc.limits.DiskPoll = 5 * time.Millisecond
		f.svc.freeSpace = func(string) (uint64, error) { return (2 << 30) + (500 << 20), nil }
		// Peak disk usage during stageContainerChainMerged + extraction:
		// step downloads (30 MiB) + merged tar (100 MiB) + extracted DB (100 MiB) = 230 MiB.
		// Without ChainMergeBytesFor, need would be 130 MiB (+ 64 MiB slack = 194 MiB),
		// causing the guard to abort with errOverBudget.
		var polls atomic.Int32
		f.svc.usage = func(string) (int64, error) {
			polls.Add(1)
			return 230 << 20, nil
		}
		multiListing := Listing{
			Files: []engine.TarIndexEntry{{Path: "/config/app.db", Size: 100 << 20}},
			// Excludes image.tar; /media is 15 GiB across steps and must stay excluded.
			DownloadBytes: (15 << 30) + (30 << 20) + 1024,
			DownloadSteps: []StepDownload{
				{
					BaseBytes:       512,
					MergeBytes:      512,
					AllDestinations: []string{"/config", "/media"},
					Volumes: []VolumeDownload{
						{Destinations: []string{"/config"}, Size: 20 << 20},
						{Destinations: []string{"/media"}, Size: 10 << 30},
					},
				},
				{
					BaseBytes:       512,
					MergeBytes:      512,
					AllDestinations: []string{"/config", "/media"},
					Volumes: []VolumeDownload{
						{Destinations: []string{"/config"}, Size: 10 << 20},
						{Destinations: []string{"/media"}, Size: 5 << 30},
					},
				},
			},
		}
		f.host.list = func(string) (Listing, error) { return multiListing, nil }
		f.host.fill = func(ctx context.Context, _, dir string) error {
			testutil.Eventually(t, func() bool { return polls.Load() >= 2 }, 5*time.Second)
			if err := ctx.Err(); err != nil {
				return err
			}
			return writeDBFile(filepath.Join(dir, "config", "app.db"), 2)
		}
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 15 << 30}))
		if run.Status != db.DrillStatusPassed {
			t.Fatalf("multi-step chain drill should pass with merged archive budgeted, got %+v", run)
		}
		f.assertStagingGone()

		// Tightening MaxItemBytes to 150 MiB skips the multi-step chain (needs 230 MiB),
		// while a single-step container (needs 120 MiB, no chain merge) still passes.
		f.svc.limits.MaxItemBytes = 150 << 20
		f.svc.usage = dirUsage
		f.host.fill = fillDB(2)
		skipped := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 15 << 30}))
		if skipped.Status != db.DrillStatusSkipped || !strings.Contains(skipped.Items[0].ErrorSummary, "stage at most") {
			t.Fatalf("multi-step chain exceeding MaxItemBytes with merge bytes = %+v, want skipped", skipped)
		}
		singleListing := multiListing
		singleListing.DownloadSteps = multiListing.DownloadSteps[:1]
		f.host.list = func(string) (Listing, error) { return singleListing, nil }
		passedSingle := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 10 << 30}))
		if passedSingle.Status != db.DrillStatusPassed {
			t.Fatalf("single-step container should not add chain merge bytes, got %+v", passedSingle)
		}
		f.assertStagingGone()
	})
}

func TestDrillExtractionOutcomes(t *testing.T) {
	t.Run("restore point removed during the drill", func(t *testing.T) {
		f := newFixture(t)
		var rpID int64
		f.host.fill = func(context.Context, string, string) error {
			if err := f.db.DeleteRestorePoint(rpID); err != nil {
				return err
			}
			return errors.New("object not found")
		}
		rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
		rpID = rp.ID
		run := f.drill(rp)
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "removed") || run.RestorePointID != nil {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("backup needing approval", func(t *testing.T) {
		f := newFixture(t)
		f.host.fill = func(context.Context, string, string) error {
			return fmt.Errorf("%w: privileged", engine.ErrRestoreNeedsApproval)
		}
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "approval") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("item type that cannot carry a dump", func(t *testing.T) {
		f := newFixture(t)
		res := f.svc.drillItem(context.Background(), "", db.RestorePoint{}, Candidate{Name: "vm", Type: "vm", DumpKind: "sqlite"})
		if len(res) != 1 || res[0].Status != db.DrillItemSkipped {
			t.Fatalf("results = %+v", res)
		}
	})
}

func TestStartupRecoversFromACrash(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// A drill left running, and its staging, by a daemon that died.
	stale, err := f.db.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: f.jobID})
	if err != nil {
		t.Fatal(err)
	}
	staging, err := tempdir.CreateDrillDir(f.stage)
	if err != nil {
		t.Fatal(err)
	}
	leftover := staging.Path
	if err := writeDBFile(filepath.Join(leftover, "app.db"), 1); err != nil {
		t.Fatal(err)
	}
	// History past retention.
	old, err := f.db.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: f.jobID, StartedAt: time.Now().Add(-100 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishRestoreDrillRun(ctx, old, db.DrillStatusSkipped, "", db.RestoreDrillCounts{}, time.Now(), 0); err != nil {
		t.Fatal(err)
	}

	f.svc.Startup(ctx)
	if run, _ := f.db.GetRestoreDrillRun(ctx, stale); run.Status != db.DrillStatusCancelled {
		t.Errorf("stale drill = %+v", run)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Errorf("leftover staging %s: %v", leftover, err)
	}
	if _, err := f.db.GetRestoreDrillRun(ctx, old); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("old drill not pruned: %v", err)
	}
}

func TestCandidatesFromRunLog(t *testing.T) {
	logJSON := `[
		{"name":"plex","type":"container","status":"ok","database_dump":{"captured":true,"kind":"sqlite"}},
		{"name":"pg","type":"container","status":"ok","database_dump":{"captured":false,"kind":"postgres","error":"exec failed"}},
		{"name":"plex","type":"container","database_dump":{"kind":"sqlite"}},
		{"name":"nodump","type":"container","status":"ok"},
		{"name":"vm1","type":"vm","database_dump":{"kind":"sqlite"}},
		{"name":"gone","type":"folder","database_dump":{"kind":"sqlite"}},
		{"name":"files","type":"folder","database_dump":{"captured":true,"kind":"sqlite"}}
	]`
	rp := db.RestorePoint{Metadata: `{"item_sizes":{"plex":1,"pg":1,"nodump":1,"vm1":1,"files":1}}`}
	got := CandidatesFromRunLog(logJSON, rp)
	want := []Candidate{
		{Name: "plex", Type: "container", DumpKind: "sqlite", Captured: true},
		{Name: "pg", Type: "container", DumpKind: "postgres"},
		{Name: "files", Type: "folder", DumpKind: "sqlite", Captured: true},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("candidates = %+v\nwant %+v", got, want)
	}
	// Unknown membership keeps every DB-backed item.
	if got := CandidatesFromRunLog(logJSON, db.RestorePoint{}); len(got) != 4 {
		t.Fatalf("unknown membership = %+v", got)
	}
	for _, bad := range []string{"", "Backup failed: boom", `{"name":"x"}`} {
		if got := CandidatesFromRunLog(bad, rp); got != nil {
			t.Errorf("log %q = %+v", bad, got)
		}
	}
	var many []map[string]any
	for i := range maxCandidates + 5 {
		many = append(many, map[string]any{"name": fmt.Sprint(i), "type": "folder", "database_dump": map[string]any{"kind": "sqlite"}})
	}
	b, _ := json.Marshal(many)
	if got := CandidatesFromRunLog(string(b), db.RestorePoint{}); len(got) != maxCandidates {
		t.Fatalf("unbounded candidates: %d", len(got))
	}
}

func TestRollup(t *testing.T) {
	items := func(statuses ...string) []db.RestoreDrillItem {
		var out []db.RestoreDrillItem
		for _, s := range statuses {
			out = append(out, db.RestoreDrillItem{Status: s})
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		statuses []string
		stopped  bool
		want     string
	}{
		{"nothing", nil, false, db.DrillStatusSkipped},
		{"all passed", []string{"passed", "passed"}, false, db.DrillStatusPassed},
		{"all failed", []string{"failed"}, false, db.DrillStatusFailed},
		{"failed and skipped", []string{"failed", "skipped"}, false, db.DrillStatusFailed},
		{"passed and failed", []string{"passed", "failed"}, false, db.DrillStatusPartial},
		{"passed and skipped", []string{"passed", "skipped_image_missing"}, false, db.DrillStatusPartial},
		{"all skipped", []string{"skipped", "skipped_image_missing"}, false, db.DrillStatusSkipped},
		{"incomplete", []string{"incomplete"}, false, db.DrillStatusPartial},
		{"passed and incomplete", []string{"passed", "incomplete"}, false, db.DrillStatusPartial},
		{"cancelled item", []string{"passed", "cancelled"}, false, db.DrillStatusCancelled},
		{"stopped", []string{"passed"}, true, db.DrillStatusCancelled},
	} {
		got, c := Rollup(items(tc.statuses...), tc.stopped)
		if got != tc.want || c.Total != len(tc.statuses) {
			t.Errorf("%s: %s %+v, want %s", tc.name, got, c, tc.want)
		}
	}
}

func TestSanitize(t *testing.T) {
	got := sanitize("open /stage/x/app.db:\tno\nsuch file\x00", "/stage/x")
	if got != "open <staging>/app.db: no such file" {
		t.Fatalf("sanitize = %q", got)
	}
	long := sanitize(strings.Repeat("é", 1000))
	if len(long) > maxErrorBytes+len("…") || !strings.HasSuffix(long, "…") {
		t.Fatalf("not bounded: %d", len(long))
	}
}

func TestSummarize(t *testing.T) {
	deadline, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	<-deadline.Done()
	if got := summarize(db.DrillStatusCancelled, db.RestoreDrillCounts{}, deadline); !strings.Contains(got, "time limit") {
		t.Errorf("deadline summary = %q", got)
	}
	if got := summarize(db.DrillStatusSkipped, db.RestoreDrillCounts{}, context.Background()); got != "Nothing could be tested" {
		t.Errorf("skipped summary = %q", got)
	}
	if got := summarize(db.DrillStatusPartial, db.RestoreDrillCounts{Total: 3, Passed: 1, Failed: 1, Skipped: 1}, context.Background()); got != "1 of 3 passed, 1 failed, 1 skipped" {
		t.Errorf("partial summary = %q", got)
	}
}

// fixedKind applies whenever its engine is the recorded dump, and reports res.
type fixedKind struct {
	engine string
	apply  bool
	res    Result
}

func (k fixedKind) Engine() string { return k.engine }
func (k fixedKind) Plan(c Candidate, _ Listing) (Plan, bool) {
	return Plan{Paths: []string{"config/app.db"}}, k.apply && c.DumpKind == k.engine
}
func (k fixedKind) Drill(context.Context, Workspace, Plan) Result { return k.res }

// An item is proven restorable only when every applicable kind passed: a kind
// that applies but reports nothing fails it, and a recorded dump with no kind
// here keeps it from passing (#793 review).
func TestDrillPassesOnlyWhenEveryApplicableKindPassed(t *testing.T) {
	t.Run("a kind that reports no status fails the item", func(t *testing.T) {
		f := newFixture(t, fixedKind{engine: "sqlite", apply: true})
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "reported no result") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("a recorded dump whose kind does not apply fails the item", func(t *testing.T) {
		f := newFixture(t, fixedKind{engine: "sqlite"})
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "holds nothing to drill") || len(f.host.extracted) != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("SQLite in an item with another dump engine is still drilled", func(t *testing.T) {
		f := newFixture(t)
		f.host.list = func(string) (Listing, error) {
			return Listing{Files: []engine.TarIndexEntry{{Path: "config/app.db", Size: 1, SQLiteSnapshot: true}}}, nil
		}
		f.host.fill = fillDB(2)
		run := f.drill(f.restorePoint(item{"nextcloud", "container", "postgres", 1}))
		if run.Status != db.DrillStatusPartial || len(run.Items) != 2 {
			t.Fatalf("run = %+v", run)
		}
		got := map[string]string{}
		for _, it := range run.Items {
			got[it.DBEngine] = it.Status
		}
		if got["sqlite"] != db.DrillItemPassed || got["postgres"] != db.DrillItemSkipped {
			t.Fatalf("rows = %v", got)
		}
	})
	t.Run("an incomplete item is never passed", func(t *testing.T) {
		f := newFixture(t, fixedKind{engine: "sqlite", apply: true, res: Result{Status: db.DrillItemIncomplete, Error: "2 more not checked"}})
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusPartial || run.ItemsPassed != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
}

func TestDrillListingOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, status, want string
		err                error
	}{
		{"no file list", db.DrillStatusSkipped, "no file list", ErrNoListing},
		{"unreadable file list", db.DrillStatusFailed, "Could not read the backup's file list: volume list unreadable", errors.New("volume list unreadable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.host.list = func(string) (Listing, error) { return Listing{}, tc.err }
			run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}, item{"pg", "container", "postgres", 1}))
			if run.Status != tc.status || len(f.host.extracted) != 0 {
				t.Fatalf("run = %+v", run)
			}
			for _, it := range run.Items {
				if !strings.Contains(it.ErrorSummary, tc.want) {
					t.Errorf("item = %+v", it)
				}
			}
		})
	}
	t.Run("restore point removed before listing", func(t *testing.T) {
		f := newFixture(t)
		var rpID int64
		f.host.list = func(string) (Listing, error) {
			if err := f.db.DeleteRestorePoint(rpID); err != nil {
				return Listing{}, err
			}
			return Listing{}, errors.New("object not found")
		}
		rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
		rpID = rp.ID
		if run := f.drill(rp); !strings.Contains(run.Items[0].ErrorSummary, "removed") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("cancelled while listing", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		f.host.list = func(string) (Listing, error) { cancel(); return Listing{}, context.Canceled }
		res := f.svc.drillItem(ctx, "", db.RestorePoint{}, Candidate{Name: "plex", Type: "container", DumpKind: "sqlite"})
		if len(res) != 1 || res[0].Status != db.DrillItemCancelled {
			t.Fatalf("results = %+v", res)
		}
		// Cancelled before it starts: no listing at all.
		res = f.svc.drillItem(ctx, "", db.RestorePoint{}, Candidate{Name: "pg", Type: "container", DumpKind: "postgres"})
		if len(res) != 1 || res[0].Status != db.DrillItemCancelled || res[0].DBEngine != "postgres" {
			t.Fatalf("results = %+v", res)
		}
	})
}

// The guard stops an extraction that outgrows what the backup's file list
// accounts for, whose free space cannot be read, or whose staging is swapped.
// Free space that cannot be read before the start fails closed too.
func TestDrillGuardFailsClosed(t *testing.T) {
	block := func(f *fixture) {
		f.host.fill = func(ctx context.Context, _ string, dir string) error {
			<-ctx.Done()
			return ctx.Err()
		}
	}
	t.Run("free space unreadable at the start", func(t *testing.T) {
		f := newFixture(t)
		f.svc.freeSpace = func(string) (uint64, error) { return 0, errors.New("statfs failed") }
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "Could not read the free space") || len(f.host.extracted) != 0 {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("free space unreadable while restoring", func(t *testing.T) {
		f := newFixture(t)
		var calls atomic.Int32
		f.svc.freeSpace = func(string) (uint64, error) {
			if calls.Add(1) > 1 {
				return 0, errors.New("statfs failed")
			}
			return 1 << 50, nil
		}
		block(f)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "free space could not be read") {
			t.Fatalf("run = %+v", run)
		}
		f.assertStagingGone()
	})
	t.Run("restore outgrows its budget", func(t *testing.T) {
		f := newFixture(t)
		f.svc.usage = func(string) (int64, error) { return 1 << 40, nil }
		block(f)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "more than the backup's file list") {
			t.Fatalf("run = %+v", run)
		}
		f.assertStagingGone()
	})
	t.Run("staging swapped while restoring", func(t *testing.T) {
		f := newFixture(t)
		f.svc.createStaging = func(o string) (tempdir.DrillDir, error) {
			d, err := tempdir.CreateDrillDir(o)
			d.Intact = func() error { return errors.New("swapped") }
			return d, err
		}
		block(f)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "changed by another process") {
			t.Fatalf("run = %+v", run)
		}
	})
	t.Run("staging swapped just after restoring", func(t *testing.T) {
		f := newFixture(t)
		f.svc.limits.DiskPoll = time.Hour
		f.svc.createStaging = func(o string) (tempdir.DrillDir, error) {
			d, err := tempdir.CreateDrillDir(o)
			d.Intact = func() error { return errors.New("swapped") }
			return d, err
		}
		f.host.fill = fillDB(1)
		run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
		if run.Status != db.DrillStatusFailed || !strings.Contains(run.Items[0].ErrorSummary, "nothing it restored was tested") {
			t.Fatalf("run = %+v", run)
		}
	})
}

func TestDirUsage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "s"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s", "b"), make([]byte, 5), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	if n, err := dirUsage(dir); err != nil || n != 15 {
		t.Fatalf("dirUsage = %d, %v", n, err)
	}
	if _, err := dirUsage(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing directory has a usage")
	}
}

// A file or directory that vanishes while the guard walks the staging, such
// as a SQLite rollback journal or a server's temp file, uses no space: it
// must not fail the walk and stop a healthy drill as over budget (#901).
func TestDirUsageIgnoresEntriesRemovedMidWalk(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.db"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		journal, sub := filepath.Join(dir, "app.db-journal"), filepath.Join(dir, "tmp")
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(journal, []byte("j"), 0o600)
			_ = os.Mkdir(sub, 0o700)
			_ = os.WriteFile(filepath.Join(sub, "t"), []byte("t"), 0o600)
			_ = os.Remove(journal)
			_ = os.RemoveAll(sub)
		}
	}()
	defer func() { close(stop); <-done }()
	for i := range 3000 {
		n, err := dirUsage(dir)
		if err != nil {
			t.Fatalf("walk %d: dirUsage = %d, %v", i, n, err)
		}
		if n < 10 || n > 12 {
			t.Fatalf("walk %d: dirUsage = %d, want 10..12", i, n)
		}
	}
}

// vanishedFile is a regular file whose Info fails as a file removed between
// the directory listing and the stat would.
type vanishedFile struct{ err error }

func (vanishedFile) Name() string                 { return "app.db-journal" }
func (vanishedFile) IsDir() bool                  { return false }
func (vanishedFile) Type() fs.FileMode            { return 0 }
func (v vanishedFile) Info() (fs.FileInfo, error) { return nil, v.err }

// The two vanished-entry branches, exercised directly so neither depends on
// a writer winning a race (#901). The stress test above stays as a check
// against the real filesystem.
func TestUsageVisitorVanishedEntries(t *testing.T) {
	root := t.TempDir()
	notExist := &fs.PathError{Op: "lstat", Path: filepath.Join(root, "x"), Err: fs.ErrNotExist}

	var total int64
	visit := usageVisitor(root, &total)
	if err := visit(filepath.Join(root, "app.db-journal"), vanishedFile{err: notExist}, nil); err != nil {
		t.Fatalf("file removed before its stat: %v, want it skipped", err)
	}
	if err := visit(filepath.Join(root, "tmp"), nil, notExist); err != nil {
		t.Fatalf("directory removed before it was read: %v, want it skipped", err)
	}
	if total != 0 {
		t.Fatalf("total = %d, want 0 for vanished entries", total)
	}

	if err := visit(root, nil, notExist); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("staging itself missing: %v, want the error", err)
	}
	denied := &fs.PathError{Op: "open", Path: filepath.Join(root, "tmp"), Err: fs.ErrPermission}
	if err := visit(filepath.Join(root, "tmp"), nil, denied); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unreadable directory: %v, want the error", err)
	}
	if err := visit(filepath.Join(root, "f"), vanishedFile{err: denied}, nil); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unstattable file: %v, want the error", err)
	}
}

// A refused .vault-stage is named, with the reason, in the skip (#793 R2-5).
func TestDrillSkipNamesARefusedStageDir(t *testing.T) {
	f := newFixture(t)
	stage := filepath.Join(f.stage, tempdir.StageDirName)
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	// Something of another run keeps it from being pruned as empty.
	if err := os.WriteFile(filepath.Join(stage, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stage, 0o777); err != nil { // #nosec G302 -- the test plants an unsafe directory
		t.Fatal(err)
	}
	run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
	if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, stage) ||
		!strings.Contains(run.Items[0].ErrorSummary, "other users can write to it") {
		t.Fatalf("run = %+v", run)
	}
}

// The file list is read and the item restored under one hold of the
// Destination, released before any kind runs (#793 R2-6).
func TestDrillListsAndExtractsUnderOneDestinationHold(t *testing.T) {
	f := newFixture(t)
	f.host.fill = fillDB(1)
	run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1}))
	if run.Status != db.DrillStatusPassed {
		t.Fatalf("run = %+v", run)
	}
	if got := strings.Join(f.host.order, ","); got != "hold,list held=1,extract held=1,release" {
		t.Fatalf("order = %s", got)
	}

	f.host.holdErr = errors.New("job is gone")
	if run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1})); run.Status != db.DrillStatusFailed ||
		!strings.Contains(run.Items[0].ErrorSummary, "Could not hold the Destination") {
		t.Fatalf("hold failure = %+v", run)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.host.holdErr = context.Canceled
	res := f.svc.drillItem(ctx, "", db.RestorePoint{}, Candidate{Name: "plex", Type: "container", DumpKind: "sqlite"})
	if len(res) != 1 || res[0].Status != db.DrillItemCancelled {
		t.Fatalf("cancelled hold = %+v", res)
	}
}

// The drill stays admitted with the Runner until its history pruning,
// Activity Log entry and observers (alerts, Anomalies) are done, so a
// daemon shutdown that drains the Runner does not close their dependencies
// under them.
func TestDrillStaysAdmittedUntilItsReportIsDone(t *testing.T) {
	f := newFixture(t)
	var finishedAtReport int32 = -1
	f.svc.AddObserver(func(db.RestoreDrillRun) { finishedAtReport = f.host.finished.Load() })
	f.host.fill = fillDB(5)
	run := f.drill(f.restorePoint(item{"plex", "container", "sqlite", 1 << 20}))
	if run.Status != db.DrillStatusPassed {
		t.Fatalf("run = %+v", run)
	}
	if finishedAtReport != 0 {
		t.Fatalf("admission released before the observers ran (finished=%d)", finishedAtReport)
	}
	if got := f.host.finished.Load(); got != 1 {
		t.Fatalf("admission released %d times, want once", got)
	}
}

// Regression tests for #850: if a Restore Point disappears while a queued drill
// waits for the slot, while acquiring the Destination hold, during listing, or
// silently during extraction, the drill records DrillStatusSkipped with a clear
// reason and never fails.
func TestDrillSkippedWhenRestorePointRemovedMidDrill(t *testing.T) {
	t.Run("removed while queued behind another drill", func(t *testing.T) {
		f := newFixture(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(func() {
			releaseFirst()
			f.svc.Wait()
		})
		f.host.fill = func(_ context.Context, item, dir string) error {
			if item == "first" {
				close(entered)
				<-release
			}
			return writeDBFile(filepath.Join(dir, "config", "app.db"), 1)
		}
		rp1 := f.restorePoint(item{"first", "container", "sqlite", 1})
		rp2 := f.restorePoint(item{"second", "container", "sqlite", 1})

		if _, err := f.svc.Start(context.Background(), Request{JobID: f.jobID, RestorePoint: rp1}); err != nil {
			t.Fatal(err)
		}
		<-entered

		type runRes struct {
			run db.RestoreDrillRun
			err error
		}
		queued := make(chan runRes, 1)
		go func() {
			run, err := f.svc.Run(context.Background(), Request{JobID: f.jobID, RestorePoint: rp2, Trigger: db.DrillTriggerScheduled})
			queued <- runRes{run, err}
		}()
		// Wait deterministically until the second drill is parked on s.sem.
		testutil.Eventually(t, func() bool { return f.svc.queued.Load() > 0 }, 5*time.Second)
		// Delete rp2 before the first drill finishes.
		if err := f.db.DeleteRestorePoint(rp2.ID); err != nil {
			t.Fatal(err)
		}
		releaseFirst()
		got := <-queued
		f.svc.Wait()
		if got.err != nil {
			t.Fatalf("queued drill returned error instead of skipped run: %v", got.err)
		}
		if got.run.Status != db.DrillStatusSkipped || got.run.RestorePointID != nil || len(got.run.Items) != 1 ||
			got.run.Items[0].Status != db.DrillItemSkipped || !strings.Contains(got.run.Items[0].ErrorSummary, "removed") {
			t.Fatalf("queued drill = %+v", got.run)
		}
		f.assertStagingGone()
	})

	t.Run("removed silently during extraction", func(t *testing.T) {
		f := newFixture(t)
		var rpID int64
		f.host.fill = func(context.Context, string, string) error {
			// Simulate classic storage.IsNotExist returning nil with no files staged.
			return f.db.DeleteRestorePoint(rpID)
		}
		rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
		rpID = rp.ID
		run := f.drill(rp)
		if run.Status != db.DrillStatusSkipped || len(run.Items) != 1 ||
			run.Items[0].Status != db.DrillItemSkipped || !strings.Contains(run.Items[0].ErrorSummary, "removed") {
			t.Fatalf("run = %+v", run)
		}
		f.assertStagingGone()
	})

	t.Run("removed when list returns ErrNoListing", func(t *testing.T) {
		f := newFixture(t)
		var rpID int64
		f.host.list = func(string) (Listing, error) {
			if err := f.db.DeleteRestorePoint(rpID); err != nil {
				return Listing{}, err
			}
			return Listing{}, ErrNoListing
		}
		rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
		rpID = rp.ID
		run := f.drill(rp)
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "removed") {
			t.Fatalf("run = %+v", run)
		}
	})

	t.Run("removed while acquiring destination hold", func(t *testing.T) {
		f := newFixture(t)
		rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
		f.host.holdErr = errors.New("destination lookup failed")
		// Delete RP right before HoldDestinationForDrill returns an error by doing it in a custom wrapper.
		if err := f.db.DeleteRestorePoint(rp.ID); err != nil {
			t.Fatal(err)
		}
		run := f.drill(rp)
		if run.Status != db.DrillStatusSkipped || !strings.Contains(run.Items[0].ErrorSummary, "removed") {
			t.Fatalf("run = %+v", run)
		}
	})
}

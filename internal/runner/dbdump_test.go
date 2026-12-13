package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/tempdir"
)

func seedDumpRun790(t *testing.T, database *db.DB) (jobID, runID int64) {
	t.Helper()
	jobID, err := database.CreateJob(db.Job{Name: "db-job", BackupTypeChain: "full", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, err = database.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	return jobID, runID
}

func runLogMessages790(t *testing.T, database *db.DB, runID int64) string {
	t.Helper()
	entries, err := database.TailRunLogEntries(context.Background(), runID, 100)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.Level + ": " + e.Message + "\n")
	}
	return b.String()
}

// A captured dump is recorded on the item entry and as a size sample for the
// db_dump_size_drop detector, and does not make the run partial.
func TestNoteDatabaseDumpCaptured(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	jobID, runID := seedDumpRun790(t, database)

	res := &engine.BackupResult{Meta: map[string]any{engine.MetaDatabaseDump: engine.DatabaseDumpReport{
		ItemName: "pg", Captured: true,
		Meta: engine.DatabaseDumpMeta{Kind: engine.DatabasePostgres, UncompressedBytes: 4096, Validated: true},
	}}}
	entry := map[string]any{}
	if failed := r.noteDatabaseDump(runID, jobID, "pg", entry, res); failed {
		t.Error("a captured dump must not count as a failure")
	}
	dd, ok := entry["database_dump"].(map[string]any)
	if !ok || dd["captured"] != true || dd["kind"] != "postgres" || dd["uncompressed_bytes"] != int64(4096) || dd["validated"] != true {
		t.Errorf("item entry = %#v", entry)
	}
	samples, err := database.ListDBDumpSamplesForRun(runID)
	if err != nil || len(samples) != 1 || samples[0].ItemName != "pg" || samples[0].UncompressedBytes != 4096 || samples[0].JobID != jobID {
		t.Errorf("samples = %+v, %v", samples, err)
	}
}

// A failed dump is a per-item warning, counts towards Partial Backup, and is
// not recorded as a size sample (it would read as a collapse to zero).
func TestNoteDatabaseDumpFailure(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	jobID, runID := seedDumpRun790(t, database)

	res := &engine.BackupResult{Meta: map[string]any{engine.MetaDatabaseDump: engine.DatabaseDumpReport{
		ItemName: "pg", Meta: engine.DatabaseDumpMeta{Kind: engine.DatabasePostgres},
		Failure:  "dumping postgres database for pg: command \"pg_dumpall\" exited 1",
		Warnings: []string{"advisory note"},
	}}}
	entry := map[string]any{}
	if failed := r.noteDatabaseDump(runID, jobID, "pg", entry, res); !failed {
		t.Fatal("a failed dump must count towards Partial Backup")
	}
	dd, _ := entry["database_dump"].(map[string]any)
	if dd["captured"] != false || !strings.Contains(dd["error"].(string), "exited 1") {
		t.Errorf("item entry = %#v", entry)
	}
	logs := runLogMessages790(t, database, runID)
	if !strings.Contains(logs, "warn: Database Dump failed for pg") || !strings.Contains(logs, "volume files were still backed up") {
		t.Errorf("run log = %q", logs)
	}
	if !strings.Contains(logs, "warn: Database Dump warning for pg: advisory note") {
		t.Errorf("advisory warning missing: %q", logs)
	}
	if samples, _ := database.ListDBDumpSamplesForRun(runID); len(samples) != 0 {
		t.Errorf("failed dump recorded a sample: %+v", samples)
	}
}

// Items that requested no dump are untouched.
func TestNoteDatabaseDumpAbsent(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	jobID, runID := seedDumpRun790(t, database)
	entry := map[string]any{}
	if r.noteDatabaseDump(runID, jobID, "web", entry, &engine.BackupResult{}) || r.noteDatabaseDump(runID, jobID, "web", entry, nil) {
		t.Error("no report, yet a failure was counted")
	}
	if len(entry) != 0 {
		t.Errorf("entry = %#v", entry)
	}
}

// The chunked path learns the outcome through the engine's context reporter
// and copies it onto the synthetic result, so both paths share one rule.
func TestCaptureDatabaseDumpReport(t *testing.T) {
	ctx, attach := captureDatabaseDumpReport(context.Background())
	engine.ReportDatabaseDump(ctx, nil, engine.DatabaseDumpReport{ItemName: "pg", Failure: "boom"})

	res := &engine.BackupResult{Meta: map[string]any{}}
	attach(res)
	if got, ok := engine.DatabaseDumpReportFrom(res); !ok || got.Failure != "boom" {
		t.Errorf("attached report = %+v, %v", got, ok)
	}

	// Nothing reported: nothing attached.
	_, attachNone := captureDatabaseDumpReport(context.Background())
	empty := &engine.BackupResult{Meta: map[string]any{}}
	attachNone(empty)
	if _, ok := engine.DatabaseDumpReportFrom(empty); ok {
		t.Error("attached a report that was never made")
	}
}

// Any Database Dump failure makes an otherwise clean run a Partial Backup.
func TestBackupRunStatus(t *testing.T) {
	tests := []struct {
		name                         string
		done, failed, skips, dumpErr int
		want                         string
	}{
		{name: "clean", done: 2, want: "completed"},
		{name: "all failed", failed: 2, want: "failed"},
		{name: "some failed", done: 1, failed: 1, want: "partial"},
		{name: "skipped files", done: 2, skips: 1, want: "partial"},
		{name: "dump failed", done: 2, dumpErr: 1, want: "partial"},
	}
	for _, tt := range tests {
		if got := backupRunStatus(tt.done, tt.failed, tt.skips, tt.dumpErr); got != tt.want {
			t.Errorf("%s: status = %q, want %q", tt.name, got, tt.want)
		}
	}
}

type fakePreStopDumper790 struct {
	mu        sync.Mutex
	calls     []string
	stageDirs []string
	// stopsSeen records how many containers the fake Docker had stopped when
	// each dump ran; the hook must run before any stop.
	stopsSeen []int
	docker    *fakeContainers
	fail      bool
}

func (f *fakePreStopDumper790) PreStopDatabaseDumpFor(_ context.Context, id, name, stageDir string, progress engine.ProgressFunc) *engine.LiveDatabaseDump {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name+"@"+id)
	f.stageDirs = append(f.stageDirs, stageDir)
	if f.docker != nil {
		f.docker.mu.Lock()
		f.stopsSeen = append(f.stopsSeen, len(f.docker.stops))
		f.docker.mu.Unlock()
	}
	if progress != nil {
		progress(name, -1, "dumping postgres database (10 bytes so far)")
	}
	if name == "nodb" {
		return nil
	}
	d := &engine.LiveDatabaseDump{Report: engine.DatabaseDumpReport{ItemName: name, Meta: engine.DatabaseDumpMeta{Kind: engine.DatabasePostgres}}}
	if f.fail {
		d.Report.Failure = "dumping postgres database for " + name + ": exited 1"
	} else {
		d.Report.Captured = true
		d.Report.Meta.UncompressedBytes = 2048
		d.Report.Meta.Validated = true
	}
	return d
}

func useFakeDumper790(t *testing.T, f *fakePreStopDumper790) {
	t.Helper()
	orig := newPreStopDumper
	t.Cleanup(func() { newPreStopDumper = orig })
	newPreStopDumper = func() (preStopDumper, error) { return f, nil }
}

// stop_all runs the pre-stop hook only for container items that opted in and
// will be stopped (Keep running items dump in their own turn), with resolved
// IDs and a Vault staging directory, and hands the results over through ctx.
// Not parallel: swaps the package-level dumper factory.
func TestPreStopDatabaseDumps(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	_, runID := seedDumpRun790(t, database)
	dest := createLocalDest(t, database, storageDir)
	fake := &fakePreStopDumper790{}
	useFakeDumper790(t, fake)

	items := []db.JobItem{
		{ItemType: "container", ItemName: "pg", ItemID: "old", Settings: `{"database_dump":true}`},
		{ItemType: "container", ItemName: "web", ItemID: "w", Settings: `{}`},
		{ItemType: "container", ItemName: "nodb", ItemID: "n", Settings: `{"database_dump":true}`},
		{ItemType: "container", ItemName: "live", ItemID: "l", Settings: `{"database_dump":true,"no_stop":true}`},
		{ItemType: "folder", ItemName: "f", Settings: `{"database_dump":true}`},
		{ItemType: "container", ItemName: "bad", ItemID: "b", Settings: `not json`},
	}
	ctx, cleanup := r.preStopDatabaseDumps(context.Background(), runID, items, map[string]string{"pg": "new"}, dest)
	if strings.Join(fake.calls, ",") != "pg@new,nodb@n" {
		t.Errorf("calls = %v", fake.calls)
	}
	stage := fake.stageDirs[0]
	if stage == "" || strings.HasPrefix(stage, os.TempDir()) && !strings.Contains(stage, tempdir.StageDirName) {
		t.Errorf("stage dir = %q, want a Vault staging directory", stage)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Errorf("stage dir missing during the run: %v", err)
	}
	if d, ok := engine.PreStopDatabaseDumpFrom(ctx, "pg"); !ok || !d.Report.Captured {
		t.Errorf("ctx does not carry pg's dump: %+v", d)
	}
	if _, ok := engine.PreStopDatabaseDumpFrom(ctx, "live"); ok {
		t.Error("a Keep running item was dumped before the stop")
	}
	logs := runLogMessages790(t, database, runID)
	if !strings.Contains(logs, "Taking 2 Database Dump(s) before stopping containers") {
		t.Errorf("run log = %q", logs)
	}
	cleanup()
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Error("staging directory survived cleanup")
	}

	// No opted-in items, or no dumper: ctx unchanged.
	if c, _ := r.preStopDatabaseDumps(context.Background(), runID, items[1:2], nil, dest); c != context.Background() {
		t.Error("ctx changed with nothing to dump")
	}
	newPreStopDumper = func() (preStopDumper, error) { return nil, context.Canceled }
	if c, _ := r.preStopDatabaseDumps(context.Background(), runID, items, nil, dest); c != context.Background() {
		t.Error("ctx changed without a dumper")
	}
}

// The pre-stop phase keeps the run visibly alive: every progress callback
// refreshes the stall watchdog's clock and the polled current item.
func TestPreStopDatabaseDumpsReportProgress(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	_, runID := seedDumpRun790(t, database)
	dest := createLocalDest(t, database, storageDir)
	useFakeDumper790(t, &fakePreStopDumper790{})
	r.lastProgressMu.Lock()
	r.lastProgress = time.Time{}
	r.lastProgressMu.Unlock()

	_, cleanup := r.preStopDatabaseDumps(context.Background(), runID,
		[]db.JobItem{{ItemType: "container", ItemName: "pg", ItemID: "p", Settings: `{"database_dump":true}`}}, nil, dest)
	defer cleanup()
	r.lastProgressMu.Lock()
	last := r.lastProgress
	r.lastProgressMu.Unlock()
	if last.IsZero() {
		t.Error("the pre-stop dump phase never refreshed the stall watchdog")
	}
}

// dumpReportingBackup is a container backup handler that consumes the
// pre-stop dump the runner hands over, as ContainerHandler does, and can also
// produce a dedup manifest.
type dumpReportingBackup struct {
	mu       sync.Mutex
	consumed []string
	selfFail bool // report a failed dump when no pre-stop dump was handed over
}

func (b *dumpReportingBackup) report(ctx context.Context, res *engine.BackupResult, name string) {
	if d, ok := engine.PreStopDatabaseDumpFrom(ctx, name); ok {
		b.mu.Lock()
		b.consumed = append(b.consumed, name)
		b.mu.Unlock()
		engine.ReportDatabaseDump(ctx, res, d.Report)
		d.Cleanup()
		return
	}
	if b.selfFail && name == "db" {
		engine.ReportDatabaseDump(ctx, res, engine.DatabaseDumpReport{ItemName: name, Failure: "dumping postgres database for db: exited 1"})
	}
}

func (b *dumpReportingBackup) Backup(ctx context.Context, item engine.BackupItem, dest string, _ engine.ProgressFunc) (*engine.BackupResult, error) {
	p := filepath.Join(dest, "config.json")
	if err := os.WriteFile(p, []byte(`{"name":"`+item.Name+`"}`), 0o600); err != nil {
		return nil, err
	}
	res := &engine.BackupResult{ItemName: item.Name, Success: true, Files: []engine.BackupFile{{Name: "config.json", Size: 16}}}
	b.report(ctx, res, item.Name)
	return res, nil
}

func (b *dumpReportingBackup) BackupChunked(ctx context.Context, item engine.BackupItem, repo *dedup.Repo, _ *dedup.Manifest, _ engine.ProgressFunc) (dedup.ID, error) {
	id, err := repo.Put([]byte(`{"name":"` + item.Name + `"}`))
	if err != nil {
		return dedup.ID{}, err
	}
	b.report(ctx, nil, item.Name)
	return repo.PutManifest(item.Name, dedup.Manifest{Version: dedup.ManifestVersion, Item: item.Name,
		Files: map[string]dedup.ManifestEntry{"__inspect": {Size: 1, Chunks: []dedup.ID{id}}}})
}

func (b *dumpReportingBackup) RestoreChunked(context.Context, engine.BackupItem, *dedup.Repo, dedup.ID, string, engine.ProgressFunc) error {
	return nil
}
func (b *dumpReportingBackup) Restore(context.Context, engine.BackupItem, string, engine.ProgressFunc) error {
	return nil
}
func (b *dumpReportingBackup) ListItems() ([]engine.BackupItem, error) { return nil, nil }

// End to end through RunJob in stop_all mode: the dump is taken before any
// container stops, the backup consumes it, and a failed dump makes the run a
// Partial Backup with every item done.
func TestRunJobStopAllDumpsBeforeStopping(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fail       bool
		wantStatus string
	}{
		{name: "dump captured", wantStatus: "completed"},
		{name: "dump failed", fail: true, wantStatus: "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStopAllFixture(t, map[string]string{"db": `{"database_dump":true}`})
			backups := &dumpReportingBackup{}
			f.r.containerBackupHandler = func() (engine.Handler, error) { return backups, nil }
			dumper := &fakePreStopDumper790{docker: f.docker, fail: tc.fail}
			useFakeDumper790(t, dumper)

			run := f.run(t)
			if strings.Join(dumper.calls, ",") != "db@id-db" || len(dumper.stopsSeen) != 1 || dumper.stopsSeen[0] != 0 {
				t.Errorf("dump calls=%v stops already done=%v, want db dumped before any stop", dumper.calls, dumper.stopsSeen)
			}
			if len(f.docker.stops) != 3 {
				t.Errorf("stops = %v", f.docker.stops)
			}
			if strings.Join(backups.consumed, ",") != "db" {
				t.Errorf("consumed = %v, want the backup to use db's pre-stop dump", backups.consumed)
			}
			if run.Status != tc.wantStatus || run.ItemsDone != 3 || run.ItemsFailed != 0 {
				t.Errorf("run = %s done=%d failed=%d, want %s 3/0", run.Status, run.ItemsDone, run.ItemsFailed, tc.wantStatus)
			}
			logs := f.logText(t, run.ID)
			if tc.fail != strings.Contains(logs, "Database Dump failed for db") {
				t.Errorf("run log:\n%s", logs)
			}
			samples, _ := f.d.ListDBDumpSamplesForRun(run.ID)
			if tc.fail != (len(samples) == 0) {
				t.Errorf("samples = %+v", samples)
			}
		})
	}
}

// The dedup path reaches the same verdict: the chunked backup reports the
// failed dump through the context and the run is a Partial Backup.
func TestRunJobDedupDumpFailureIsPartial(t *testing.T) {
	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	backups := &dumpReportingBackup{selfFail: true}
	r.containerBackupHandler = func() (engine.Handler, error) { return backups, nil }
	r.containerControl = func() (containerController, error) {
		return &fakeContainers{running: map[string]bool{}}, nil
	}
	r.containerLister = func() ([]engine.BackupItem, error) { return []engine.BackupItem{{Name: "db"}}, nil }
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "dd-" + nextUniqueRunner(t), Type: "local", Config: string(cfg), DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "dd-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "one_by_one"})
	if err != nil {
		t.Fatal(err)
	}
	it := ctr("db", 0, `{"database_dump":true}`)
	it.JobID = jobID
	if _, err := d.AddJobItem(it); err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	runs, _ := d.GetJobRuns(jobID, 1)
	if len(runs) != 1 || runs[0].Status != "partial" || runs[0].ItemsDone != 1 || runs[0].ItemsFailed != 0 {
		t.Fatalf("runs = %+v, want one partial run with the item done", runs)
	}
}

// A dedup container backup that takes its own dump gets a Vault staging
// directory; other items, and items without a dump, are left alone.
func TestWithChunkedDumpStaging(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)
	ctx := context.Background()
	for _, item := range []engine.BackupItem{
		{Name: "f", Type: "folder", Settings: map[string]any{"database_dump": true}},
		{Name: "web", Type: "container", Settings: map[string]any{}},
	} {
		if c, cleanup := r.withChunkedDumpStaging(ctx, item, dest); c != ctx {
			t.Errorf("%s: ctx changed", item.Name)
		} else {
			cleanup()
		}
	}
	for _, item := range []engine.BackupItem{
		{Name: "pg", Type: "container", Settings: map[string]any{"database_dump": true}},
		// SQLite Online Backup (#791): a live container by default, a folder
		// that opted in.
		{Name: "sonarr", Type: "container", Settings: map[string]any{"no_stop": true}},
		{Name: "appdata", Type: "folder", Settings: map[string]any{engine.SettingSQLiteOnlineBackup: true}},
	} {
		c, cleanup := r.withChunkedDumpStaging(ctx, item, dest)
		if c == ctx {
			t.Fatalf("%s: no staging directory", item.Name)
		}
		cleanup()
	}
	if c, cleanup := r.withChunkedDumpStaging(ctx, engine.BackupItem{Name: "quiet", Type: "container", Settings: map[string]any{"no_stop": true, engine.SettingSQLiteOnlineBackup: false}}, dest); c != ctx {
		t.Error("an opted-out live container needs no staging")
	} else {
		cleanup()
	}
}

// When no staging directory can be created at all, the dedup backup falls
// back to the engine default and stop_all skips the pre-stop phase with a
// warning — each backup then reports its dump as failed.
func TestDumpStagingUnavailable(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	_, runID := seedDumpRun790(t, database)
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)
	cfg, _ := json.Marshal(map[string]string{"path": missing})
	dest := db.StorageDestination{Type: "local", Config: string(cfg)}
	if _, _, err := r.dumpStagingDir(dest); err == nil {
		t.Skip("a staging directory was still available on this host")
	}
	item := engine.BackupItem{Name: "pg", Type: "container", Settings: map[string]any{"database_dump": true}}
	if c, cleanup := r.withChunkedDumpStaging(context.Background(), item, dest); c != context.Background() {
		t.Error("ctx changed without a staging directory")
	} else {
		cleanup()
	}
	fake := &fakePreStopDumper790{}
	useFakeDumper790(t, fake)
	c, cleanup := r.preStopDatabaseDumps(context.Background(), runID,
		[]db.JobItem{{ItemType: "container", ItemName: "pg", ItemID: "p", Settings: `{"database_dump":true}`}}, nil, dest)
	cleanup()
	if c != context.Background() || len(fake.calls) != 0 {
		t.Errorf("dumps taken without staging: %v", fake.calls)
	}
	if logs := runLogMessages790(t, database, runID); !strings.Contains(logs, "Database Dumps skipped before stopping containers") {
		t.Errorf("run log = %q", logs)
	}
}

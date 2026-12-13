package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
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
	calls []string
}

func (f *fakePreStopDumper790) PreStopDatabaseDumpFor(_ context.Context, id, name, _ string) *engine.LiveDatabaseDump {
	f.calls = append(f.calls, name+"@"+id)
	if name == "nodb" {
		return nil
	}
	return &engine.LiveDatabaseDump{Report: engine.DatabaseDumpReport{ItemName: name, Failure: "x"}}
}

// stop_all runs the pre-stop hook only for container items that opted in,
// with resolved IDs, and hands the results to the backups through ctx.
// Not parallel: swaps the package-level dumper factory.
func TestPreStopDatabaseDumps(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	_, runID := seedDumpRun790(t, database)
	fake := &fakePreStopDumper790{}
	orig := newPreStopDumper
	t.Cleanup(func() { newPreStopDumper = orig })
	newPreStopDumper = func() (preStopDumper, error) { return fake, nil }

	items := []db.JobItem{
		{ItemType: "container", ItemName: "pg", ItemID: "old", Settings: `{"database_dump":true}`},
		{ItemType: "container", ItemName: "web", ItemID: "w", Settings: `{}`},
		{ItemType: "container", ItemName: "nodb", ItemID: "n", Settings: `{"database_dump":true}`},
		{ItemType: "folder", ItemName: "f", Settings: `{"database_dump":true}`},
		{ItemType: "container", ItemName: "bad", ItemID: "b", Settings: `not json`},
	}
	ctx, cleanup := r.preStopDatabaseDumps(context.Background(), runID, items, map[string]string{"pg": "new"})
	defer cleanup()
	if strings.Join(fake.calls, ",") != "pg@new,nodb@n" {
		t.Errorf("calls = %v", fake.calls)
	}
	if !strings.Contains(runLogMessages790(t, database, runID), "Taking 2 Database Dump(s) before stopping containers") {
		t.Error("run log does not mention the pre-stop dumps")
	}

	if ctx == context.Background() {
		t.Error("ctx carries no dumps for the container backups")
	}

	// No opted-in items, or no dumper: ctx unchanged.
	if c, _ := r.preStopDatabaseDumps(context.Background(), runID, items[1:2], nil); c != context.Background() {
		t.Error("ctx changed with nothing to dump")
	}
	newPreStopDumper = func() (preStopDumper, error) { return nil, context.Canceled }
	if c, _ := r.preStopDatabaseDumps(context.Background(), runID, items, nil); c != context.Background() {
		t.Error("ctx changed without a dumper")
	}
}

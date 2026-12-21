package db

import (
	"context"
	"path/filepath"
	"testing"
)

func seedDumpJob790(t *testing.T, d *DB, name string) int64 {
	t.Helper()
	res, err := d.Exec("INSERT INTO jobs (name, backup_type_chain) VALUES (?, 'full')", name)
	if err != nil {
		t.Fatalf("seeding job: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Samples are recorded per (job, item, run) and read back newest-first,
// strictly before a given run, so a detector compares a run against history
// that excludes itself.
func TestDBDumpSamplesRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	job := seedDumpJob790(t, d, "db-job")

	for run := int64(1); run <= 4; run++ {
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: run, ItemName: "postgres", Kind: "postgres", UncompressedBytes: run * 100}); err != nil {
			t.Fatalf("record run %d: %v", run, err)
		}
	}
	// Another item and a re-record of run 4 (a retry of the same run's item
	// replaces, never duplicates).
	if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 4, ItemName: "mariadb", UncompressedBytes: 7}); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 4, ItemName: "postgres", UncompressedBytes: 450}); err != nil {
		t.Fatal(err)
	}

	forRun, err := d.ListDBDumpSamplesForRun(4)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, s := range forRun {
		got[s.ItemName] = s.UncompressedBytes
	}
	if len(forRun) != 2 || got["postgres"] != 450 || got["mariadb"] != 7 {
		t.Errorf("samples for run 4 = %+v", forRun)
	}

	prior, err := d.ListDBDumpSamplesBefore(job, "postgres", 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(prior) != 3 || prior[0].RunID != 3 || prior[2].RunID != 1 || prior[0].UncompressedBytes != 300 {
		t.Errorf("prior samples = %+v, want runs 3,2,1", prior)
	}
	if limited, _ := d.ListDBDumpSamplesBefore(job, "postgres", 4, 2); len(limited) != 2 {
		t.Errorf("limit ignored: %+v", limited)
	}
}

// History is bounded per (job, item) so the table cannot grow without limit,
// and deleting a job removes its samples.
func TestDBDumpSamplesArePrunedAndCascade(t *testing.T) {
	d := setupTestDB(t)
	job := seedDumpJob790(t, d, "prune-job")
	for run := int64(1); run <= samplesKept790+5; run++ {
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: run, ItemName: "db", UncompressedBytes: run}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM db_dump_samples WHERE job_id = ?", job).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != samplesKept790 {
		t.Errorf("kept %d samples, want %d", n, samplesKept790)
	}
	oldest, _ := d.ListDBDumpSamplesBefore(job, "db", 1<<40, 1000)
	if last := oldest[len(oldest)-1]; last.RunID != 6 {
		t.Errorf("oldest kept run = %d, want 6", last.RunID)
	}

	if _, err := d.Exec("DELETE FROM jobs WHERE id = ?", job); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM db_dump_samples").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d samples survived their job's deletion", n)
	}
}

// Invalid samples are rejected at the boundary.
func TestDBDumpSampleValidation(t *testing.T) {
	d := setupTestDB(t)
	job := seedDumpJob790(t, d, "v-job")
	for _, s := range []DBDumpSample{
		{JobID: job, RunID: 1, ItemName: "", UncompressedBytes: 1},
		{JobID: job, RunID: 1, ItemName: "db", UncompressedBytes: -1},
		{JobID: 0, RunID: 1, ItemName: "db", UncompressedBytes: 1},
	} {
		if err := d.RecordDBDumpSample(s); err == nil {
			t.Errorf("accepted invalid sample %+v", s)
		}
	}
}

// An upgraded database without the table gets it on the next open, and the
// rows of other tables are untouched.
func TestDBDumpSamplesMigrationOnUpgradedDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	job := seedDumpJob790(t, d, "upgraded")
	if _, err := d.Exec("DROP TABLE db_dump_samples"); err != nil {
		t.Fatalf("simulating a pre-#790 database: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if err := d2.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 1, ItemName: "db", UncompressedBytes: 1}); err != nil {
		t.Fatalf("table missing after upgrade: %v", err)
	}
	var name string
	if err := d2.QueryRow("SELECT name FROM jobs WHERE id = ?", job).Scan(&name); err != nil || name != "upgraded" {
		t.Errorf("existing job = %q, %v", name, err)
	}
}

// A closed database surfaces errors rather than empty history.
func TestDBDumpSamplesClosedDB(t *testing.T) {
	d := setupTestDB(t)
	job := seedDumpJob790(t, d, "closed")
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 1, ItemName: "db", UncompressedBytes: 1}); err == nil {
		t.Error("record on a closed database succeeded")
	}
	if _, err := d.ListDBDumpSamplesForRun(1); err == nil {
		t.Error("list on a closed database succeeded")
	}
	if err := pruneOrphanDBDumpSamples(context.Background(), d); err == nil {
		t.Error("prune on a closed database succeeded")
	}
}

func addDumpItem790(t *testing.T, d *DB, jobID int64, name string) int64 {
	t.Helper()
	id, err := d.AddJobItem(JobItem{JobID: jobID, ItemType: "container", ItemName: name, Settings: `{"database_dump":true}`})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func countSamples790(t *testing.T, d *DB, jobID int64, item string) int {
	t.Helper()
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM db_dump_samples WHERE job_id = ? AND item_name = ?", jobID, item).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Removing a Job Item drops its dump history, so re-adding it later starts a
// fresh baseline instead of being judged against a database it no longer is.
// Editing the Job while keeping the item keeps the history.
func TestDBDumpSamplesFollowJobItems(t *testing.T) {
	d := setupTestDB(t)
	job := seedDumpJob790(t, d, "items-job")
	pgID := addDumpItem790(t, d, job, "pg")
	mariaID := addDumpItem790(t, d, job, "maria")
	addDumpItem790(t, d, job, "redis")
	for _, item := range []string{"pg", "maria", "redis"} {
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 1, ItemName: item, Kind: "postgres", UncompressedBytes: 10}); err != nil {
			t.Fatal(err)
		}
	}

	// Saving the Job with pg kept and maria dropped.
	current, err := d.GetJob(job)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.UpdateJobWithItems(t.Context(), job, current, []JobItem{
		{ItemType: "container", ItemName: "pg", Settings: `{"database_dump":true}`},
		{ItemType: "container", ItemName: "redis"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if countSamples790(t, d, job, "pg") != 1 || countSamples790(t, d, job, "redis") != 1 {
		t.Error("history of kept items was dropped by a Job edit")
	}
	if countSamples790(t, d, job, "maria") != 0 {
		t.Error("history of a removed item survived the Job edit")
	}
	_ = pgID
	_ = mariaID

	items, err := d.GetJobItems(job)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, it := range items {
		ids[it.ItemName] = it.ID
	}
	if err := d.DeleteJobItem(ids["pg"]); err != nil {
		t.Fatal(err)
	}
	if countSamples790(t, d, job, "pg") != 0 {
		t.Error("DeleteJobItem left the item's history")
	}
	if err := d.DeleteJobItemsByIDs([]int64{ids["redis"]}); err != nil {
		t.Fatal(err)
	}
	if countSamples790(t, d, job, "redis") != 0 {
		t.Error("DeleteJobItemsByIDs left the item's history")
	}
}

// A different database kind under the same item name is a different
// database: its history restarts.
func TestDBDumpSamplesResetOnKindChange(t *testing.T) {
	d := setupTestDB(t)
	job := seedDumpJob790(t, d, "kind-job")
	for run := int64(1); run <= 3; run++ {
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: run, ItemName: "db", Kind: "mysql", UncompressedBytes: 1 << 20}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 4, ItemName: "db", Kind: "mariadb", UncompressedBytes: 10}); err != nil {
		t.Fatal(err)
	}
	prior, err := d.ListDBDumpSamplesBefore(job, "db", 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(prior) != 1 || prior[0].Kind != "mariadb" {
		t.Errorf("history after a kind change = %+v, want only the new kind", prior)
	}
}

// Orphaned rows (for example from before the item-removal cleanup) are swept
// when the database is opened.
func TestDBDumpSamplesOrphansSweptOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	job := seedDumpJob790(t, d, "orphans")
	addDumpItem790(t, d, job, "kept")
	for _, item := range []string{"kept", "gone"} {
		if err := d.RecordDBDumpSample(DBDumpSample{JobID: job, RunID: 1, ItemName: item, Kind: "postgres", UncompressedBytes: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if countSamples790(t, d2, job, "kept") != 1 || countSamples790(t, d2, job, "gone") != 0 {
		t.Error("orphan sweep kept the wrong rows")
	}
}

// samplesKept790 is the per-item history bound the db_dump_samples_bound_979
// trigger enforces (internal/db/migrations.go).
const samplesKept790 = 30

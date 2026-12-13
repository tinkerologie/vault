package runner

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// writeSQLiteDB791 creates a small WAL database with committed rows.
func writeSQLiteDB791(t *testing.T, path string) {
	t.Helper()
	d, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{`CREATE TABLE t(v TEXT)`, `INSERT INTO t VALUES ('a'), ('b')`} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// corruptSQLiteDB791 writes a multi-page database and smashes interior pages.
func corruptSQLiteDB791(t *testing.T, path string) {
	t.Helper()
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`PRAGMA page_size=4096`, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `CREATE INDEX t_v ON t(v)`} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2000; i++ {
		if _, err := d.Exec(`INSERT INTO t(v) VALUES (?)`, fmt.Sprintf("row-%05d-%s", i, bytes.Repeat([]byte("y"), 40))); err != nil {
			t.Fatal(err)
		}
	}
	_ = d.Close()
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, page := range []int64{4, 9, 17} {
		if _, err := f.WriteAt(bytes.Repeat([]byte{0x5A}, 4096), (page-1)*4096); err != nil {
			t.Fatal(err)
		}
	}
}

// runSQLiteFolderJob791 runs one Backup Run of a folder item that opted in to
// SQLite Online Backup and returns the run.
func runSQLiteFolderJob791(t *testing.T, source string, dedupDest bool) (db.JobRun, *db.DB) {
	t.Helper()
	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "sq-" + nextUniqueRunner(t), Type: "local", Config: string(cfg), DedupEnabled: dedupDest})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "sq-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none"})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": source, engine.SettingSQLiteOnlineBackup: true})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "appdata", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	return runs[0], d
}

// A verified SQLite snapshot is a captured Database Dump: the run is clean and
// its size feeds the db_dump_size_drop history under kind sqlite.
func TestRunJobSQLiteSnapshotRecordsSize(t *testing.T) {
	for _, dedupDest := range []bool{false, true} {
		t.Run(fmt.Sprintf("dedup=%v", dedupDest), func(t *testing.T) {
			src := t.TempDir()
			writeSQLiteDB791(t, filepath.Join(src, "app.db"))
			writeSQLiteDB791(t, filepath.Join(src, "other.sqlite"))
			run, d := runSQLiteFolderJob791(t, src, dedupDest)
			if run.Status != "completed" {
				t.Fatalf("run = %+v, want completed", run)
			}
			samples, err := d.ListDBDumpSamplesForRun(run.ID)
			if err != nil || len(samples) != 1 {
				t.Fatalf("samples = %+v, %v", samples, err)
			}
			// Both databases are summed into one sample per item.
			if s := samples[0]; s.Kind != string(engine.DatabaseSQLite) || s.ItemName != "appdata" || s.UncompressedBytes < 2*4096 {
				t.Fatalf("sample = %+v", s)
			}
		})
	}
}

// A database that fails its integrity check makes the run a Partial Backup,
// with the raw files still backed up and no size sample recorded.
func TestRunJobCorruptSQLiteIsPartial(t *testing.T) {
	for _, dedupDest := range []bool{false, true} {
		t.Run(fmt.Sprintf("dedup=%v", dedupDest), func(t *testing.T) {
			src := t.TempDir()
			corruptSQLiteDB791(t, filepath.Join(src, "library.db"))
			run, d := runSQLiteFolderJob791(t, src, dedupDest)
			if run.Status != "partial" || run.ItemsDone != 1 || run.ItemsFailed != 0 {
				t.Fatalf("run = %+v, want a partial run with the item done", run)
			}
			if samples, _ := d.ListDBDumpSamplesForRun(run.ID); len(samples) != 0 {
				t.Fatalf("a failed snapshot must not be sampled: %+v", samples)
			}
		})
	}
}

// The engine gets an explicit choice resolved from the item's own settings:
// stop_all marks every container no_stop for the engine, but only a Keep
// running container is backed up live.
func TestForwardSQLiteSetting(t *testing.T) {
	cases := []struct {
		name     string
		itemType string
		own      map[string]any
		want     any
	}{
		{"keep running container", "container", map[string]any{"no_stop": true}, true},
		{"stopped container (also under stop_all)", "container", map[string]any{}, false},
		{"opted-out live container", "container", map[string]any{"no_stop": true, engine.SettingSQLiteOnlineBackup: false}, false},
		{"opted-in stopped container", "container", map[string]any{engine.SettingSQLiteOnlineBackup: true}, true},
		{"folder default", "folder", map[string]any{}, false},
		{"folder opt-in", "folder", map[string]any{engine.SettingSQLiteOnlineBackup: true}, true},
		{"vm", "vm", map[string]any{engine.SettingSQLiteOnlineBackup: true}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := map[string]any{"no_stop": true} // what stop_all sets
			forwardSQLiteSetting(got, c.itemType, c.own)
			if got[engine.SettingSQLiteOnlineBackup] != c.want {
				t.Fatalf("forwarded %v, want %v", got[engine.SettingSQLiteOnlineBackup], c.want)
			}
		})
	}
}

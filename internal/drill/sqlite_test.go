package drill

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"

	_ "modernc.org/sqlite"
)

func mustExec(t *testing.T, d *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := d.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// writeDB creates a healthy SQLite database with rows rows.
func writeDB(t *testing.T, path string, rows int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	mustExec(t, d, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`)
	for i := range rows {
		mustExec(t, d, `INSERT INTO t(v) VALUES (?)`, fmt.Sprintf("row-%d", i))
	}
}

// writeRawWALCopy stages what a raw (not snapshotted) backup of a live WAL
// database holds: the main file plus an un-checkpointed -wal.
func writeRawWALCopy(t *testing.T, dir, name string) {
	t.Helper()
	live := filepath.Join(t.TempDir(), "live.db")
	d, err := sql.Open("sqlite", live+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	mustExec(t, d, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`)
	for i := range 50 {
		mustExec(t, d, `INSERT INTO t(v) VALUES (?)`, fmt.Sprintf("row-%d", i))
	}
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+suffix), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// writeCorruptDB builds a multi-page database and overwrites interior pages,
// leaving the header intact so it still opens.
func writeCorruptDB(t *testing.T, path string) {
	t.Helper()
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, d, `PRAGMA page_size=4096`)
	mustExec(t, d, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`)
	mustExec(t, d, `CREATE INDEX t_v ON t(v)`)
	tx, _ := d.Begin()
	for i := range 3000 {
		if _, err := tx.Exec(`INSERT INTO t(v) VALUES (?)`, fmt.Sprintf("value-%06d-%s", i, bytes.Repeat([]byte("x"), 40))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	junk := bytes.Repeat([]byte{0xA5}, 4096)
	for _, page := range []int64{4, 9, 17} {
		if _, err := f.WriteAt(junk, (page-1)*4096); err != nil {
			t.Fatal(err)
		}
	}
}

func sqliteWS(dir, dumpKind string) Workspace {
	return Workspace{Dir: dir, Item: Candidate{Name: "plex", Type: "container", DumpKind: dumpKind}}
}

func TestSQLiteKindPassesHealthyDatabases(t *testing.T) {
	dir := t.TempDir()
	writeDB(t, filepath.Join(dir, "config", "app.db"), 10)
	writeRawWALCopy(t, filepath.Join(dir), "wal.sqlite")
	// A file with only an adjacent -wal and no extension is a candidate too.
	writeRawWALCopy(t, dir, "state")
	// Look-alikes are ignored: a .db that is not SQLite, and plain files.
	if err := os.WriteFile(filepath.Join(dir, "berkeley.db"), []byte("not sqlite at all, really not"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, ok := SQLite{}.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if !ok || res.Status != db.DrillItemPassed {
		t.Fatalf("Drill = %+v, %v", res, ok)
	}
	for _, want := range []string{"3 of 3 SQLite databases passed", "config/app.db (integrity_check", "state (", "wal.sqlite ("} {
		if !strings.Contains(res.ProbeDetail, want) {
			t.Errorf("probe detail %q lacks %q", res.ProbeDetail, want)
		}
	}
	if strings.Contains(res.ProbeDetail, dir) {
		t.Errorf("probe detail names the staging path: %q", res.ProbeDetail)
	}
}

func TestSQLiteKindFailsACorruptDatabase(t *testing.T) {
	dir := t.TempDir()
	writeDB(t, filepath.Join(dir, "good.db"), 5)
	writeCorruptDB(t, filepath.Join(dir, "bad.db"))
	res, ok := SQLite{}.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if !ok || res.Status != db.DrillItemFailed {
		t.Fatalf("Drill = %+v, %v", res, ok)
	}
	if !strings.HasPrefix(res.Error, "bad.db: integrity_check failed") || !strings.Contains(res.ProbeDetail, "1 of 2 SQLite databases passed: good.db") {
		t.Fatalf("result = %+v", res)
	}
}

func TestSQLiteKindWithNoDatabases(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The backup recorded SQLite, so finding none is a failure...
	res, ok := SQLite{}.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if !ok || res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "none were found") {
		t.Fatalf("wanted item without databases = %+v, %v", res, ok)
	}
	// ...while another engine's item simply has nothing for this kind.
	if res, ok := (SQLite{}).Drill(context.Background(), sqliteWS(dir, "postgres")); ok {
		t.Fatalf("other engine = %+v, want no result", res)
	}
}

func TestSQLiteKindNeverFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	writeDB(t, filepath.Join(outside, "live.db"), 3)
	writeCorruptDB(t, filepath.Join(outside, "corrupt.db"))
	// A restored link to a database, and a restored link to a directory of
	// databases, must not be opened.
	if err := os.Symlink(filepath.Join(outside, "live.db"), filepath.Join(dir, "linked.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	writeDB(t, filepath.Join(dir, "real.db"), 2)
	// A restored -wal link beside a real database would make SQLite read a
	// live file: it is removed from the staging, not followed.
	walTarget := filepath.Join(outside, "live.db-wal")
	if err := os.WriteFile(walTarget, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(walTarget, filepath.Join(dir, "real.db-wal")); err != nil {
		t.Fatal(err)
	}
	var opened []string
	k := SQLite{Check: func(ctx context.Context, p string) (engine.SQLiteCheck, error) {
		opened = append(opened, p)
		return engine.CheckSQLiteIntegrity(ctx, p)
	}}
	res, ok := k.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if !ok || res.Status != db.DrillItemPassed {
		t.Fatalf("Drill = %+v, %v", res, ok)
	}
	if len(opened) != 1 || opened[0] != filepath.Join(dir, "real.db") {
		t.Fatalf("opened %v, want only real.db", opened)
	}
	if _, err := os.Lstat(filepath.Join(dir, "real.db-wal")); !os.IsNotExist(err) {
		t.Fatalf("linked -wal still in staging: %v", err)
	}
	if data, err := os.ReadFile(walTarget); err != nil || string(data) != "keep me" {
		t.Fatalf("link target touched: %q %v", data, err)
	}
}

func TestSQLiteKindCancellationAndCheckErrors(t *testing.T) {
	dir := t.TempDir()
	writeDB(t, filepath.Join(dir, "a.db"), 1)
	writeDB(t, filepath.Join(dir, "b.db"), 1)

	ctx, cancel := context.WithCancel(context.Background())
	k := SQLite{Check: func(_ context.Context, p string) (engine.SQLiteCheck, error) {
		cancel() // the drill is cancelled during the first check
		return engine.SQLiteCheck{}, context.Canceled
	}}
	res, ok := k.Drill(ctx, sqliteWS(dir, "sqlite"))
	if !ok || res.Status != db.DrillItemCancelled {
		t.Fatalf("cancelled = %+v, %v", res, ok)
	}

	timeout := SQLite{Check: func(context.Context, string) (engine.SQLiteCheck, error) {
		return engine.SQLiteCheck{}, fmt.Errorf("integrity_check did not finish within 5m0s: %w", context.DeadlineExceeded)
	}}
	res, _ = timeout.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "a.db: integrity_check did not finish") {
		t.Fatalf("timed out check = %+v", res)
	}

	gone, cancelGone := context.WithCancel(context.Background())
	cancelGone()
	if res, ok := (SQLite{}).Drill(gone, sqliteWS(dir, "sqlite")); !ok || res.Status != db.DrillItemCancelled {
		t.Fatalf("cancelled before discovery = %+v, %v", res, ok)
	}
	if res, ok := (SQLite{}).Drill(context.Background(), sqliteWS(filepath.Join(dir, "missing"), "sqlite")); !ok || res.Status != db.DrillItemFailed {
		t.Fatalf("unreadable staging = %+v, %v", res, ok)
	}
}

func TestSQLiteKindBoundsDatabasesAndProblems(t *testing.T) {
	dir := t.TempDir()
	template := filepath.Join(t.TempDir(), "t.db")
	writeDB(t, template, 1)
	data, err := os.ReadFile(template)
	if err != nil {
		t.Fatal(err)
	}
	for i := range maxSQLiteDatabases + 2 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("db%03d.db", i)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checked := 0
	k := SQLite{Check: func(context.Context, string) (engine.SQLiteCheck, error) {
		checked++
		return engine.SQLiteCheck{Mode: engine.SQLiteIntegrityCheck, OK: true, Bytes: 4096}, nil
	}}
	res, _ := k.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if checked != maxSQLiteDatabases || res.Status != db.DrillItemPassed || !strings.Contains(res.ProbeDetail, "2 more not checked") {
		t.Fatalf("checked %d, result %+v", checked, res)
	}

	many := SQLite{Check: func(context.Context, string) (engine.SQLiteCheck, error) {
		return engine.SQLiteCheck{Mode: engine.SQLiteQuickCheck, Problems: []string{"p1", "p2", "p3", "p4", "p5"}}, nil
	}}
	one := t.TempDir()
	if err := os.WriteFile(filepath.Join(one, "x.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ = many.Drill(context.Background(), sqliteWS(one, "sqlite"))
	if res.Error != "x.db: quick_check failed: p1; p2; p3 (+2 more)" {
		t.Fatalf("problems = %q", res.Error)
	}
}

func TestDropLinkedSidecarsReportsFailures(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "a.db")
	// A directory where a sidecar should be is not a regular file and is
	// not empty, so it cannot be removed: the database fails, unopened.
	if err := os.MkdirAll(filepath.Join(dbPath+"-shm", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := dropLinkedSidecars(dbPath); err == nil {
		t.Fatal("want an error for a sidecar that cannot be removed")
	}
	writeDB(t, dbPath, 1)
	res, _ := SQLite{}.Drill(context.Background(), sqliteWS(dir, "sqlite"))
	if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "a.db: removing the restored a.db-shm") {
		t.Fatalf("result = %+v", res)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 3 << 20: "3.0 MiB", 5 << 30: "5.0 GiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// writeDBErr is writeDB for callers off the test goroutine.
func writeDBErr(path string, rows int) error {
	d, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		return err
	}
	for i := range rows {
		if _, err := d.Exec(`INSERT INTO t(v) VALUES (?)`, fmt.Sprintf("row-%d", i)); err != nil {
			return err
		}
	}
	return nil
}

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
	return Workspace{Dir: dir, Item: Candidate{Name: "plex", Type: "folder", DumpKind: dumpKind}}
}

// listingOf records dir as a folder backup's file list would: every regular
// file, relative, with its size. Files in snapshots carry the SQLite Online
// Backup mark.
func listingOf(t *testing.T, dir string, snapshots ...string) Listing {
	t.Helper()
	marked := map[string]bool{}
	for _, s := range snapshots {
		marked[s] = true
	}
	files, err := stagedFiles(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var l Listing
	for _, f := range files {
		info, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		l.Files = append(l.Files, engine.TarIndexEntry{Path: f, Size: info.Size(), SQLiteSnapshot: marked[f]})
	}
	return l
}

// planAndDrill plans from dir's listing and drills dir.
func planAndDrill(t *testing.T, k SQLite, ctx context.Context, dir, dumpKind string, snapshots ...string) (Plan, Result) {
	t.Helper()
	ws := sqliteWS(dir, dumpKind)
	p, ok := k.Plan(ws.Item, listingOf(t, dir, snapshots...))
	if !ok {
		t.Fatalf("the SQLite kind does not apply to %s", dir)
	}
	return p, k.Drill(ctx, ws, p)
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
	p, res := planAndDrill(t, SQLite{}, context.Background(), dir, "sqlite")
	if res.Status != db.DrillItemPassed {
		t.Fatalf("Drill = %+v", res)
	}
	for _, want := range []string{"3 of 3 SQLite databases passed", "config/app.db (integrity_check", "state (", "wal.sqlite ("} {
		if !strings.Contains(res.ProbeDetail, want) {
			t.Errorf("probe detail %q lacks %q", res.ProbeDetail, want)
		}
	}
	if strings.Contains(res.ProbeDetail, dir) {
		t.Errorf("probe detail names the staging path: %q", res.ProbeDetail)
	}
	// Only databases and their sidecars are restored.
	got := strings.Join(p.Paths, ",")
	if strings.Contains(got, "notes.txt") || !strings.Contains(got, "state-wal") || !strings.Contains(got, "wal.sqlite-wal") {
		t.Errorf("planned paths = %s", got)
	}
}

func TestSQLiteKindFailsACorruptDatabase(t *testing.T) {
	dir := t.TempDir()
	writeDB(t, filepath.Join(dir, "good.db"), 5)
	writeCorruptDB(t, filepath.Join(dir, "bad.db"))
	_, res := planAndDrill(t, SQLite{}, context.Background(), dir, "sqlite")
	if res.Status != db.DrillItemFailed {
		t.Fatalf("Drill = %+v", res)
	}
	if !strings.HasPrefix(res.Error, "bad.db: integrity_check failed") || !strings.Contains(res.ProbeDetail, "1 of 2 SQLite databases passed: good.db") {
		t.Fatalf("result = %+v", res)
	}
}

func TestSQLiteKindPlan(t *testing.T) {
	plex := Candidate{Name: "plex", Type: "container", DumpKind: "sqlite"}
	pg := Candidate{Name: "pg", Type: "container", DumpKind: "postgres"}
	listing := Listing{Files: []engine.TarIndexEntry{
		{Path: "/config/notes.txt", Size: 1},
		{Path: "/config/cache", IsDir: true},
		{Path: "/config/link.db", IsSymlink: true},
		{Path: "/config/app.db", Size: 10},
		{Path: "/config/app.db-wal", Size: 3},
		{Path: "/config/app.db-journal", Size: 2},
	}}
	p, ok := SQLite{}.Plan(plex, listing)
	if !ok || len(p.Expected) != 1 || strings.Join(p.Paths, ",") != "/config/app.db,/config/app.db-wal,/config/app.db-journal" {
		t.Fatalf("plan = %+v, %v", p, ok)
	}
	// Another engine's item has nothing for this kind unless the backup
	// recorded a verified SQLite snapshot in it.
	if p, ok := (SQLite{}).Plan(pg, listing); ok {
		t.Fatalf("raw database files of a Postgres item planned: %+v", p)
	}
	listing.Files = append(listing.Files, engine.TarIndexEntry{Path: "/data/side.sqlite", SQLiteSnapshot: true})
	p, ok = SQLite{}.Plan(pg, listing)
	if !ok || len(p.Expected) != 1 || p.Expected[0].Path != "/data/side.sqlite" {
		t.Fatalf("a verified snapshot in a Postgres item = %+v, %v", p, ok)
	}
	// Verified snapshots are planned before name matches.
	p, _ = SQLite{}.Plan(plex, listing)
	if len(p.Expected) != 2 || p.Expected[0].Path != "/data/side.sqlite" {
		t.Fatalf("plan order = %+v", p.Expected)
	}
	// A recorded SQLite dump with no database listed still applies, and fails.
	p, ok = SQLite{}.Plan(plex, Listing{Files: []engine.TarIndexEntry{{Path: "/config/a.txt"}}})
	if !ok || len(p.Expected) != 0 {
		t.Fatalf("empty plan = %+v, %v", p, ok)
	}
	if res := (SQLite{}).Drill(context.Background(), sqliteWS(t.TempDir(), "sqlite"), p); res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "holds none") {
		t.Fatalf("drill of an empty plan = %+v", res)
	}
}

func TestSQLiteKindFailsWhenAnExpectedDatabaseIsMissing(t *testing.T) {
	dir := t.TempDir()
	writeDB(t, filepath.Join(dir, "a.db"), 1)
	writeDB(t, filepath.Join(dir, "b.db"), 1)
	ws := sqliteWS(dir, "sqlite")
	p, _ := SQLite{}.Plan(ws.Item, listingOf(t, dir, "b.db"))
	// The restore did not bring back the verified snapshot.
	if err := os.Remove(filepath.Join(dir, "b.db")); err != nil {
		t.Fatal(err)
	}
	res := SQLite{}.Drill(context.Background(), ws, p)
	if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "b.db: listed in the backup but not restored") {
		t.Fatalf("missing database = %+v", res)
	}
	// A verified snapshot restored as something that is not SQLite fails.
	if err := os.WriteFile(filepath.Join(dir, "b.db"), []byte("garbage, not a database at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	res = SQLite{}.Drill(context.Background(), ws, p)
	if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "the restored file is not one") {
		t.Fatalf("snapshot restored as junk = %+v", res)
	}
	// So does a database restored as a directory.
	if err := os.Remove(filepath.Join(dir, "b.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "b.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	res = SQLite{}.Drill(context.Background(), ws, Plan{Expected: []engine.TarIndexEntry{{Path: "b.db"}}})
	if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "not restored") {
		t.Fatalf("database restored as a directory = %+v", res)
	}
	// Only look-alikes listed: nothing was proven.
	junk := t.TempDir()
	if err := os.WriteFile(filepath.Join(junk, "Thumbs.db"), []byte("not sqlite, a thumbnail cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, res := planAndDrill(t, SQLite{}, context.Background(), junk, "sqlite"); res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "None of the files") {
		t.Fatalf("look-alikes only = %+v", res)
	}
}

func TestLocateMatchesContainerVolumes(t *testing.T) {
	expected := []engine.TarIndexEntry{{Path: "/config/app.db"}, {Path: "/data/app.db"}, {Path: "/config/sub/x.db"}, {Path: "/gone/y.db"}}
	staged := []string{"appdata-config/app.db", "appdata-config/sub/x.db", "media/app.db"}
	got := locate("container", expected, staged)
	if got[0] == "" || got[1] == "" || got[0] == got[1] || got[2] != "appdata-config/sub/x.db" || got[3] != "" {
		t.Fatalf("locate = %q", got)
	}
	// One restored file cannot prove two listed databases.
	got = locate("container", []engine.TarIndexEntry{{Path: "/a/app.db"}, {Path: "/b/app.db"}}, []string{"v/app.db"})
	if (got[0] == "") == (got[1] == "") {
		t.Fatalf("one file claimed twice: %q", got)
	}
	if got := locate("folder", []engine.TarIndexEntry{{Path: "./x/app.db"}}, []string{"x/app.db"}); got[0] != "x/app.db" {
		t.Fatalf("folder locate = %q", got)
	}
}

func TestSQLiteKindNeverFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	writeDB(t, filepath.Join(outside, "live.db"), 3)
	writeCorruptDB(t, filepath.Join(outside, "corrupt.db"))
	writeDB(t, filepath.Join(dir, "real.db"), 2)
	// The backup listed linked.db and linkdir/corrupt.db as regular files,
	// but the restore produced links: neither may be opened.
	p := Plan{Expected: []engine.TarIndexEntry{{Path: "real.db"}, {Path: "linked.db"}, {Path: "linkdir/corrupt.db"}}}
	if err := os.Symlink(filepath.Join(outside, "live.db"), filepath.Join(dir, "linked.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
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
	res := k.Drill(context.Background(), sqliteWS(dir, "sqlite"), p)
	if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "linked.db: listed in the backup but not restored") {
		t.Fatalf("Drill = %+v", res)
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
	ws := sqliteWS(dir, "sqlite")
	p, _ := SQLite{}.Plan(ws.Item, listingOf(t, dir))

	ctx, cancel := context.WithCancel(context.Background())
	k := SQLite{Check: func(_ context.Context, p string) (engine.SQLiteCheck, error) {
		cancel() // the drill is cancelled during the first check
		return engine.SQLiteCheck{}, context.Canceled
	}}
	if res := k.Drill(ctx, ws, p); res.Status != db.DrillItemCancelled {
		t.Fatalf("cancelled = %+v", res)
	}

	timeout := SQLite{Check: func(context.Context, string) (engine.SQLiteCheck, error) {
		return engine.SQLiteCheck{}, fmt.Errorf("integrity_check did not finish within 5m0s: %w", context.DeadlineExceeded)
	}}
	if res := timeout.Drill(context.Background(), ws, p); res.Status != db.DrillItemFailed || !strings.Contains(res.Error, "a.db: integrity_check did not finish") {
		t.Fatalf("timed out check = %+v", res)
	}

	// Cancelled between databases.
	between, cancelBetween := context.WithCancel(context.Background())
	once := SQLite{Check: func(ctx context.Context, p string) (engine.SQLiteCheck, error) {
		cancelBetween()
		return engine.SQLiteCheck{Mode: engine.SQLiteIntegrityCheck, OK: true}, nil
	}}
	if res := once.Drill(between, ws, p); res.Status != db.DrillItemCancelled || !strings.Contains(res.ProbeDetail, "1 of 1") {
		t.Fatalf("cancelled between databases = %+v", res)
	}

	gone, cancelGone := context.WithCancel(context.Background())
	cancelGone()
	if res := (SQLite{}).Drill(gone, ws, p); res.Status != db.DrillItemCancelled {
		t.Fatalf("cancelled before discovery = %+v", res)
	}
	if res := (SQLite{}).Drill(context.Background(), sqliteWS(filepath.Join(dir, "missing"), "sqlite"), p); res.Status != db.DrillItemFailed {
		t.Fatalf("unreadable staging = %+v", res)
	}
}

// An item holding more databases than the per-item bound is never proven
// restorable: the ones checked pass, the item is incomplete (#793 review).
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
	// Look-alikes do not count towards the bound.
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("a%d.db", i)), []byte("a thumbnail cache, not sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checked := 0
	k := SQLite{Check: func(context.Context, string) (engine.SQLiteCheck, error) {
		checked++
		return engine.SQLiteCheck{Mode: engine.SQLiteIntegrityCheck, OK: true, Bytes: 4096}, nil
	}}
	_, res := planAndDrill(t, k, context.Background(), dir, "sqlite")
	if checked != maxSQLiteDatabases || res.Status != db.DrillItemIncomplete ||
		!strings.Contains(res.ProbeDetail, "2 more not checked") || !strings.Contains(res.Error, "not proven restorable") {
		t.Fatalf("checked %d, result %+v", checked, res)
	}

	// The candidate bound: listed files beyond it are counted as not checked.
	var many Listing
	for i := range maxSQLiteCandidates + 3 {
		many.Files = append(many.Files, engine.TarIndexEntry{Path: fmt.Sprintf("d%04d.db", i)})
	}
	p, _ := SQLite{}.Plan(Candidate{DumpKind: "sqlite"}, many)
	if len(p.Expected) != maxSQLiteCandidates || p.Omitted != 3 {
		t.Fatalf("candidate bound: %d expected, %d omitted", len(p.Expected), p.Omitted)
	}

	problems := SQLite{Check: func(context.Context, string) (engine.SQLiteCheck, error) {
		return engine.SQLiteCheck{Mode: engine.SQLiteQuickCheck, Problems: []string{"p1", "p2", "p3", "p4", "p5"}}, nil
	}}
	one := t.TempDir()
	if err := os.WriteFile(filepath.Join(one, "x.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, res := planAndDrill(t, problems, context.Background(), one, "sqlite"); res.Error != "x.db: quick_check failed: p1; p2; p3 (+2 more)" {
		t.Fatalf("problems = %q", res.Error)
	}
}

func TestDropLinkedSidecarsReportsFailures(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "a.db")
	writeDB(t, dbPath, 1)
	p, _ := SQLite{}.Plan(Candidate{DumpKind: "sqlite"}, listingOf(t, dir))
	// A directory where a sidecar should be is not a regular file and is
	// not empty, so it cannot be removed: the database fails, unopened.
	if err := os.MkdirAll(filepath.Join(dbPath+"-shm", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := dropLinkedSidecars(dbPath); err == nil {
		t.Fatal("want an error for a sidecar that cannot be removed")
	}
	res := SQLite{}.Drill(context.Background(), sqliteWS(dir, "sqlite"), p)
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

// A name-matched database whose restored header is damaged fails the item;
// files that are recognisably something else are still ignored (#793 R2-4).
func TestSQLiteKindFailsADamagedHeader(t *testing.T) {
	write := func(dir, name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ole := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, make([]byte, 1016)...)
	berkeley := make([]byte, 4096)
	copy(berkeley[12:], []byte{0x62, 0x31, 0x05, 0x00})
	text := []byte(strings.Repeat("key=value\n", 80))
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		fail  string
	}{
		{"zeroed first page", map[string][]byte{"app.db": make([]byte, 4096)}, "app.db: restored, but it is not a readable SQLite database"},
		{"sqlite extension", map[string][]byte{"tiny.sqlite": []byte("garbage")}, "tiny.sqlite"},
		{"listed sidecar", map[string][]byte{"w.db": []byte("garbage"), "w.db-wal": []byte("x")}, "w.db"},
		{"thumbnail cache", map[string][]byte{"Thumbs.db": ole}, ""},
		{"berkeley db", map[string][]byte{"users.db": berkeley}, ""},
		{"text file", map[string][]byte{"notes.db": text}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeDB(t, filepath.Join(dir, "good.db"), 1)
			for name, data := range tc.files {
				write(dir, name, data)
			}
			_, res := planAndDrill(t, SQLite{}, context.Background(), dir, "sqlite")
			if tc.fail == "" {
				if res.Status != db.DrillItemPassed {
					t.Fatalf("result = %+v", res)
				}
				return
			}
			if res.Status != db.DrillItemFailed || !strings.Contains(res.Error, tc.fail) {
				t.Fatalf("result = %+v", res)
			}
		})
	}
}

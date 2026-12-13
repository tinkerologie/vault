package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// openWALDB opens a read-write connection pool on path in WAL mode with
// automatic checkpoints turned off, so committed pages stay in the -wal file
// the way a busy application leaves them.
func openWALDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	return db
}

// newBankDB creates a WAL database with two accounts whose balances always
// sum to 1000: any snapshot that sees a torn transaction breaks the sum.
func newBankDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db := openWALDB(t, path)
	mustExec(t, db, `CREATE TABLE accounts(id INTEGER PRIMARY KEY, balance INTEGER NOT NULL)`)
	mustExec(t, db, `CREATE TABLE ledger(id INTEGER PRIMARY KEY, note TEXT NOT NULL)`)
	mustExec(t, db, `CREATE INDEX ledger_note ON ledger(note)`)
	mustExec(t, db, `INSERT INTO accounts(id, balance) VALUES (1, 1000), (2, 0)`)
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func transfer(db *sql.DB, amount int, note string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE accounts SET balance = balance - ? WHERE id = 1`, amount); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO ledger(note) VALUES (?)`, note); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE accounts SET balance = balance + ? WHERE id = 2`, amount); err != nil {
		return err
	}
	return tx.Commit()
}

// readBank opens a finished snapshot and returns the balance sum and the
// number of ledger rows.
func readBank(t *testing.T, path string) (sum, rows int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT SUM(balance) FROM accounts`).Scan(&sum); err != nil {
		t.Fatalf("reading snapshot %s: %v", path, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ledger`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return sum, rows
}

func fileHash(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func TestSnapshotSQLiteCapturesCommittedWALPages(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app.db")
	db := newBankDB(t, src)
	for i := 0; i < 50; i++ {
		if err := transfer(db, 1, fmt.Sprintf("t%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(src + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("expected committed pages in the -wal file, got %v %v", info, err)
	}

	dst := filepath.Join(t.TempDir(), "snap.db")
	st, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{WAL: true})
	if err != nil {
		t.Fatalf("snapshotSQLite: %v", err)
	}
	n := st.Bytes
	info, _ := os.Stat(dst)
	if n != info.Size() || n == 0 {
		t.Fatalf("snapshot size = %d, file is %d bytes", n, info.Size())
	}
	for _, side := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(dst + side); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("snapshot left a %s sidecar: %v", side, err)
		}
	}
	sum, rows := readBank(t, dst)
	if sum != 1000 || rows != 50 {
		t.Fatalf("snapshot sum=%d rows=%d, want 1000 and 50 (WAL pages missing?)", sum, rows)
	}
	check, err := CheckSQLiteIntegrity(context.Background(), dst)
	if err != nil || !check.OK || check.Mode != SQLiteIntegrityCheck {
		t.Fatalf("integrity check of snapshot = %+v, %v", check, err)
	}
}

// TestSnapshotSQLiteUnderActiveWriter is the live (no_stop) case: a writer
// commits transfers as fast as it can while snapshots are taken. Every
// snapshot must be a transactionally consistent, intact database.
func TestSnapshotSQLiteUnderActiveWriter(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "live.db")
	db := newBankDB(t, src)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var commits atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ctx.Err() == nil; i++ {
			if err := transfer(db, 1, fmt.Sprintf("live-%d", i)); err == nil {
				commits.Add(1)
			}
		}
	}()
	defer func() { cancel(); wg.Wait() }()

	// Let the writer get going so the WAL is non-trivial.
	deadline := time.Now().Add(10 * time.Second)
	for commits.Load() < 20 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	before := commits.Load()
	snaps := t.TempDir()
	var lastRows int
	for i := 0; i < 5; i++ {
		dst := filepath.Join(snaps, fmt.Sprintf("snap-%d.db", i))
		if _, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{WAL: true}); err != nil {
			t.Fatalf("snapshot %d under an active writer: %v", i, err)
		}
		check, err := CheckSQLiteIntegrity(context.Background(), dst)
		if err != nil || !check.OK {
			t.Fatalf("snapshot %d integrity = %+v, %v", i, check, err)
		}
		sum, rows := readBank(t, dst)
		if sum != 1000 {
			t.Fatalf("snapshot %d saw a torn transaction: balance sum %d", i, sum)
		}
		if rows < lastRows {
			t.Fatalf("snapshot %d went backwards: %d rows after %d", i, rows, lastRows)
		}
		lastRows = rows
	}
	if commits.Load() <= before {
		t.Fatalf("the writer was blocked by the snapshots (%d commits before, %d after)", before, commits.Load())
	}
	if lastRows == 0 {
		t.Fatal("snapshots captured none of the writer's commits")
	}
}

// TestSnapshotSQLiteLeavesAStoppedDatabaseUntouched is the stopped-container
// case: the database and the -wal an application left behind are read, never
// checkpointed, rewritten or deleted.
func TestSnapshotSQLiteLeavesAStoppedDatabaseUntouched(t *testing.T) {
	live := filepath.Join(t.TempDir(), "app.db")
	db := newBankDB(t, live)
	for i := 0; i < 20; i++ {
		if err := transfer(db, 5, fmt.Sprintf("s%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// Copy the files as a crashed or stopped application left them: the main
	// file plus an un-checkpointed -wal, no -shm.
	stopped := t.TempDir()
	src := filepath.Join(stopped, "app.db")
	for _, side := range []string{"", "-wal"} {
		b, err := os.ReadFile(live + side) // #nosec G304 -- test fixture
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src+side, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mainHash, walHash := fileHash(t, src), fileHash(t, src+"-wal")

	dst := filepath.Join(t.TempDir(), "snap.db")
	if _, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{WAL: true}); err != nil {
		t.Fatalf("snapshotSQLite: %v", err)
	}
	if sum, rows := readBank(t, dst); sum != 1000 || rows != 20 {
		t.Fatalf("snapshot sum=%d rows=%d, want 1000 and 20", sum, rows)
	}
	if fileHash(t, src) != mainHash {
		t.Fatal("the source database file was modified")
	}
	if fileHash(t, src+"-wal") != walHash {
		t.Fatal("the source -wal file was modified or checkpointed")
	}
}

func TestSnapshotSQLiteRefusesAnExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.db")
	newBankDB(t, src)
	dst := filepath.Join(dir, "taken.db")
	if err := os.WriteFile(dst, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{WAL: true}); err == nil {
		t.Fatal("snapshot overwrote an existing file")
	}
	if b, _ := os.ReadFile(dst); string(b) != "keep" { // #nosec G304 -- test fixture
		t.Fatalf("destination changed to %q", b)
	}
}

func TestSnapshotSQLiteMissingSourceFailsAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "snap.db")
	if _, err := snapshotSQLite(context.Background(), filepath.Join(dir, "missing.db"), dst, sqliteSnapshotOpts{WAL: true}); err == nil {
		t.Fatal("expected an error for a missing source")
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed snapshot left %s behind: %v", dst, err)
	}
	// A missing source must not be created by the read-only open.
	if _, err := os.Stat(filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the read-only open created the missing source")
	}
}

func TestSnapshotSQLiteHonoursCancellation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.db")
	newBankDB(t, src)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := snapshotSQLite(ctx, src, filepath.Join(dir, "snap.db"), sqliteSnapshotOpts{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// corruptDB builds a multi-page database and overwrites one interior page
// with garbage, leaving the header intact so it still opens.
func corruptDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `PRAGMA page_size=4096`)
	mustExec(t, db, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`)
	mustExec(t, db, `CREATE INDEX t_v ON t(v)`)
	tx, _ := db.Begin()
	for i := 0; i < 3000; i++ {
		if _, err := tx.Exec(`INSERT INTO t(v) VALUES (?)`, fmt.Sprintf("value-%06d-%s", i, bytes.Repeat([]byte("x"), 40))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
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

func TestCheckSQLiteIntegrityDetectsCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	corruptDB(t, path)
	check, err := CheckSQLiteIntegrity(context.Background(), path)
	if err == nil && check.OK {
		t.Fatalf("corrupt database passed: %+v", check)
	}
	if err == nil && len(check.Problems) == 0 {
		t.Fatal("a failed check reported no problems")
	}
	if len(check.Problems) > sqliteMaxIntegrityProblems {
		t.Fatalf("problems not bounded: %d", len(check.Problems))
	}
}

func TestCheckSQLiteIntegrityUsesQuickCheckForLargeDatabases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.db")
	newBankDB(t, path)
	old := sqliteQuickCheckThreshold
	sqliteQuickCheckThreshold = 1
	t.Cleanup(func() { sqliteQuickCheckThreshold = old })
	check, err := CheckSQLiteIntegrity(context.Background(), path)
	if err != nil || !check.OK || check.Mode != SQLiteQuickCheck {
		t.Fatalf("check = %+v, %v; want a passing quick_check", check, err)
	}
}

func TestCheckSQLiteIntegrityTimesOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slow.db")
	corruptDB(t, path)
	old := sqliteCheckTimeout
	sqliteCheckTimeout = time.Nanosecond
	t.Cleanup(func() { sqliteCheckTimeout = old })
	if _, err := CheckSQLiteIntegrity(context.Background(), path); err == nil {
		t.Fatal("expected the per-database timeout to fail the check")
	}
}

func TestCheckSQLiteIntegrityRejectsANonDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	if err := os.WriteFile(path, []byte("not a database at all, just text that is long enough"), 0o600); err != nil {
		t.Fatal(err)
	}
	if check, err := CheckSQLiteIntegrity(context.Background(), path); err == nil && check.OK {
		t.Fatal("a text file passed the integrity check")
	}
	if _, err := CheckSQLiteIntegrity(context.Background(), filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}

func TestIsSQLiteDatabaseFile(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "real.db")
	newBankDB(t, db)
	text := filepath.Join(dir, "fake.db")
	_ = os.WriteFile(text, []byte("SQLite format 2\x00 but not really"), 0o600)
	short := filepath.Join(dir, "short.db")
	_ = os.WriteFile(short, []byte("SQLite"), 0o600)
	for path, want := range map[string]bool{db: true, text: false, short: false, filepath.Join(dir, "none"): false} {
		if got := IsSQLiteDatabaseFile(path); got != want {
			t.Errorf("IsSQLiteDatabaseFile(%s) = %v, want %v", filepath.Base(path), got, want)
		}
	}
}

// holdExclusiveLock opens a rollback-journal database and holds an EXCLUSIVE
// lock until release is called, as an application mid-commit does.
func holdExclusiveLock(t *testing.T, path string) (release func()) {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	mustExec(t, db, `CREATE TABLE IF NOT EXISTS t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (1)`)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_, _ = conn.ExecContext(context.Background(), `COMMIT`)
			_ = conn.Close()
			_ = db.Close()
		})
	}
	t.Cleanup(release)
	return release
}

func TestSnapshotSQLiteRetriesALockedDatabase(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "locked.db")
	release := holdExclusiveLock(t, src)
	oldBackoff := sqliteBusyBackoff
	sqliteBusyBackoff = 10 * time.Millisecond
	t.Cleanup(func() { sqliteBusyBackoff = oldBackoff })
	time.AfterFunc(200*time.Millisecond, release)

	dst := filepath.Join(dir, "snap.db")
	if _, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{}); err != nil {
		t.Fatalf("snapshot did not wait out the lock: %v", err)
	}
	if check, err := CheckSQLiteIntegrity(context.Background(), dst); err != nil || !check.OK {
		t.Fatalf("check = %+v, %v", check, err)
	}
}

func TestSnapshotSQLiteGivesUpOnAPersistentLock(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "locked.db")
	holdExclusiveLock(t, src)
	oldBackoff := sqliteBusyBackoff
	sqliteBusyBackoff = 10 * time.Millisecond
	t.Cleanup(func() { sqliteBusyBackoff = oldBackoff })

	dst := filepath.Join(dir, "snap.db")
	st, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{BusyBudget: 100 * time.Millisecond})
	if err == nil || !isSQLiteBusy(err) {
		t.Fatalf("err = %v, want a busy error after the budget", err)
	}
	if st.BusyWait <= 0 || st.BusyWait > 100*time.Millisecond {
		t.Fatalf("busy wait = %s, want within the 100ms budget", st.BusyWait)
	}
	if _, statErr := os.Stat(dst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a failed snapshot left its file behind")
	}
}

func TestSnapshotSQLiteCancelledWhileLocked(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "locked.db")
	holdExclusiveLock(t, src)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := snapshotSQLite(ctx, src, filepath.Join(dir, "snap.db"), sqliteSnapshotOpts{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// fakeStepper replays scripted backup steps.
type fakeStepper struct {
	steps     []int32
	results   []bool
	remaining []int
	err       error
}

func (f *fakeStepper) Step(n int32) (bool, error) {
	f.steps = append(f.steps, n)
	if f.err != nil {
		return false, f.err
	}
	i := len(f.steps) - 1
	if i >= len(f.results) {
		return false, nil
	}
	return f.results[i], nil
}

func (f *fakeStepper) Remaining() int {
	i := len(f.steps) - 1
	if i < len(f.remaining) {
		return f.remaining[i]
	}
	return 0
}

func TestStepSQLiteBackupRepeatsUntilDone(t *testing.T) {
	f := &fakeStepper{results: []bool{true, true, false}}
	if _, err := stepSQLiteBackup(context.Background(), f, sqliteSnapshotOpts{WAL: true}); err != nil || len(f.steps) != 3 {
		t.Fatalf("err=%v steps=%v", err, f.steps)
	}
	for _, n := range f.steps {
		if n != -1 {
			t.Fatalf("a WAL copy steps with -1, got %v", f.steps)
		}
	}
	wantErr := errors.New("disk I/O error")
	if _, err := stepSQLiteBackup(context.Background(), &fakeStepper{err: wantErr}, sqliteSnapshotOpts{WAL: true}); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v", err)
	}
}

// A rollback-journal copy goes in bounded steps, so the source's SHARED lock
// is released between them; a copy that keeps restarting finishes in one.
func TestStepSQLiteBackupStepsARollbackJournalSource(t *testing.T) {
	oldPause := sqliteRollbackStepPause
	sqliteRollbackStepPause = time.Millisecond
	t.Cleanup(func() { sqliteRollbackStepPause = oldPause })

	f := &fakeStepper{results: []bool{true, true, false}, remaining: []int{20, 10, 0}}
	if _, err := stepSQLiteBackup(context.Background(), f, sqliteSnapshotOpts{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.steps, []int32{sqliteRollbackStepPages, sqliteRollbackStepPages, sqliteRollbackStepPages}) {
		t.Fatalf("steps = %v", f.steps)
	}
	// Remaining fails to drop twice: the writer changed the source each time.
	f = &fakeStepper{results: []bool{true, true, true, true, false}, remaining: []int{10, 20, 15, 25, 0}}
	if _, err := stepSQLiteBackup(context.Background(), f, sqliteSnapshotOpts{}); err != nil {
		t.Fatal(err)
	}
	want := []int32{sqliteRollbackStepPages, sqliteRollbackStepPages, sqliteRollbackStepPages, sqliteRollbackStepPages, -1}
	if !slices.Equal(f.steps, want) {
		t.Fatalf("steps = %v, want %v", f.steps, want)
	}
	// A writer that commits in every pause restarts the copy on every step,
	// so Remaining never drops: that is a restart too (R2-3).
	f = &fakeStepper{results: []bool{true, true, true, false}, remaining: []int{10, 10, 10, 0}}
	if _, err := stepSQLiteBackup(context.Background(), f, sqliteSnapshotOpts{}); err != nil {
		t.Fatal(err)
	}
	want = []int32{sqliteRollbackStepPages, sqliteRollbackStepPages, sqliteRollbackStepPages, -1}
	if !slices.Equal(f.steps, want) {
		t.Fatalf("steady restarts: steps = %v, want %v", f.steps, want)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := stepSQLiteBackup(ctx, &fakeStepper{results: []bool{true}}, sqliteSnapshotOpts{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled between steps", err)
	}
}

// A real rollback-journal database: a writer commits while the snapshot is
// being taken instead of waiting for the whole copy, and the snapshot is
// still one consistent state.
func TestSnapshotSQLiteLetsRollbackWritersIn(t *testing.T) {
	oldPages, oldPause := sqliteRollbackStepPages, sqlitePauseBetweenSteps
	t.Cleanup(func() { sqliteRollbackStepPages, sqlitePauseBetweenSteps = oldPages, oldPause })
	sqliteRollbackStepPages = 4

	dir := t.TempDir()
	src := filepath.Join(dir, "grafana.db")
	db, err := sql.Open("sqlite", src+"?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	mustExec(t, db, `CREATE TABLE accounts(id INTEGER PRIMARY KEY, balance INTEGER NOT NULL)`)
	mustExec(t, db, `CREATE TABLE ledger(id INTEGER PRIMARY KEY, note TEXT NOT NULL)`)
	mustExec(t, db, `INSERT INTO accounts(id, balance) VALUES (1, 1000), (2, 0)`)
	for i := 0; i < 200; i++ {
		mustExec(t, db, `INSERT INTO ledger(note) VALUES (?)`, fmt.Sprintf("%0200d", i))
	}
	head, ok := readSQLiteHeader(src)
	if !ok || sqliteWALMode(head) {
		t.Fatal("fixture must be a rollback-journal database")
	}

	// The writer commits in the first pause between two steps, while the
	// copy is part-way through; the copy holds no lock then.
	var commits, pauses int
	var writeErr error
	sqlitePauseBetweenSteps = func(ctx context.Context) error {
		if pauses++; pauses == 1 {
			if writeErr = transfer(db, 1, "during"); writeErr == nil {
				commits++
			}
		}
		return ctx.Err()
	}
	dst := filepath.Join(dir, "snap.db")
	if _, err := snapshotSQLite(context.Background(), src, dst, sqliteSnapshotOpts{}); err != nil {
		t.Fatal(err)
	}
	if commits != 1 {
		t.Fatalf("the writer could not commit during the copy (pauses %d): %v", pauses, writeErr)
	}
	if sum, _ := readBank(t, dst); sum != 1000 {
		t.Fatalf("snapshot sum = %d, want a consistent 1000", sum)
	}
}

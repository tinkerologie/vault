package engine

import (
	"bufio"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// Regression tests for the #791 round-2 review.

// carriedFixture is a volume holding one idle rollback-journal database
// whose files predate the reference time, and a parent that holds it as a
// clean snapshot: discovery carries it.
type carriedFixture struct {
	root, db string
	ref      time.Time
	prev     map[string]struct{}
}

func newCarriedFixture(t *testing.T) carriedFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir()) // the walks read the resolved root
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "idle.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(v TEXT)`)
	mustExec(t, db, `INSERT INTO t(v) VALUES ('parent')`)
	_ = db.Close()
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(path, old, old)
	return carriedFixture{
		root: root, db: path, ref: time.Now().Add(-24 * time.Hour),
		prev: map[string]struct{}{"idle.db": {}, sqliteSnapshotListingMark + "idle.db": {}},
	}
}

// write commits to the database after discovery: a rollback-journal commit
// moves the main file's mtime at once. A leftover, empty -journal is left
// beside it (not hot), standing in for a sidecar the raw copy must keep.
func (fx carriedFixture) write(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", fx.db)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO t(v) VALUES ('late')`)
	_ = db.Close()
	if err := os.WriteFile(fx.db+"-journal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fx carriedFixture) prepare(t *testing.T, sq *sqliteItemSnapshots, parent func(string) (bool, bool)) *sqliteVolumeSet {
	t.Helper()
	ctx, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: fx.root, Label: "/data", ChangedSince: fx.ref, Parent: parent})
	t.Cleanup(release)
	set := sqliteVolumeSetFrom(ctx)
	if !set.carriedSnapshot(fx.db) {
		t.Fatal("the idle database must be carried at discovery")
	}
	return set
}

func rowsIn(t *testing.T, body []byte) []string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.db")
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT v FROM t ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		_ = rows.Scan(&v)
		out = append(out, v)
	}
	return out
}

// R2-4: a database judged unchanged at discovery but written before the
// archive walk reaches it is snapshotted then, never archived raw under a
// snapshot mark. When that snapshot cannot be taken, it is archived raw with
// its sidecars, recorded as a failure, and left unmarked.
func TestCarriedDatabaseWrittenBeforeTheWalkIsNotArchivedAsClean(t *testing.T) {
	classic := func(t *testing.T, fx carriedFixture, sq *sqliteItemSnapshots) (map[string][]byte, map[string]TarIndexEntry) {
		t.Helper()
		set := fx.prepare(t, sq, parentInListing(fx.prev))
		fx.write(t)
		ctx := withSQLiteVolumeSet(t.Context(), set)
		archive := filepath.Join(t.TempDir(), "data.tar")
		skipped, err := tarDirectoryFilteredReporting(ctx, fx.root, archive, fx.ref, nil, CompressionNone, fx.prev)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeEffectiveListing(fx.root, archive, nil, listingSkips(ctx, skipped), listingSnapshots(ctx)); err != nil {
			t.Fatal(err)
		}
		return readArchive(t, archive), readListing(t, archive)
	}
	chunked := func(t *testing.T, fx carriedFixture, sq *sqliteItemSnapshots) dedup.Manifest {
		t.Helper()
		parent := &dedup.Manifest{Files: map[string]dedup.ManifestEntry{"idle.db": {SQLiteSnapshot: true}}}
		set := fx.prepare(t, sq, parentInManifest(parent))
		fx.write(t)
		ctx := withSQLiteVolumeSet(t.Context(), set)
		item := folderItem(fx.root, map[string]any{"changed_since": fx.ref.Format(time.RFC3339)})
		m, _, _, err := (&FolderHandler{}).buildChunkedManifest(ctx, item, newChunkTestRepo(t), parent, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	t.Run("classic snapshots it", func(t *testing.T) {
		fx := newCarriedFixture(t)
		sq := newSQLiteItemSnapshots("app", t.TempDir())
		entries, idx := classic(t, fx, sq)
		body, ok := entries["idle.db"]
		if !ok {
			t.Fatal("the written database must be archived")
		}
		if got := rowsIn(t, body); strings.Join(got, ",") != "parent,late" {
			t.Fatalf("archived rows = %v, want a snapshot holding the late write", got)
		}
		if _, ok := entries["idle.db-journal"]; ok {
			t.Fatal("a snapshotted database's sidecars stay out")
		}
		if !idx["idle.db"].SQLiteSnapshot {
			t.Fatal("the database was archived as a snapshot and is marked so")
		}
		if rep, _ := sq.report(); rep.Failed() || !rep.Captured {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("classic raw fallback", func(t *testing.T) {
		fx := newCarriedFixture(t)
		sq := newSQLiteItemSnapshots("app", "") // no staging: the late snapshot cannot be taken
		entries, idx := classic(t, fx, sq)
		if _, ok := entries["idle.db"]; !ok {
			t.Fatal("the written database must be archived")
		}
		if _, ok := entries["idle.db-journal"]; !ok {
			t.Fatal("a raw copy keeps its sidecars")
		}
		if idx["idle.db"].SQLiteSnapshot {
			t.Fatal("a raw copy must not be marked as a snapshot")
		}
		if rep, _ := sq.report(); !rep.Failed() || !strings.Contains(rep.Failure, "idle.db") || !strings.Contains(rep.Failure, "changed") {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("chunked snapshots it", func(t *testing.T) {
		fx := newCarriedFixture(t)
		sq := newSQLiteItemSnapshots("app", t.TempDir())
		m := chunked(t, fx, sq)
		if e := m.Files["idle.db"]; !e.SQLiteSnapshot || len(e.Chunks) == 0 {
			t.Fatalf("entry = %+v, want a fresh snapshot", e)
		}
		if _, ok := m.Files["idle.db-journal"]; ok {
			t.Fatal("a snapshotted database's sidecars stay out")
		}
		if rep, _ := sq.report(); rep.Failed() {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("chunked raw fallback", func(t *testing.T) {
		fx := newCarriedFixture(t)
		sq := newSQLiteItemSnapshots("app", "")
		m := chunked(t, fx, sq)
		if e := m.Files["idle.db"]; e.SQLiteSnapshot || len(e.Chunks) == 0 {
			t.Fatalf("entry = %+v, want a raw copy", e)
		}
		if _, ok := m.Files["idle.db-journal"]; !ok {
			t.Fatal("a raw copy keeps its sidecars")
		}
		if rep, _ := sq.report(); !rep.Failed() {
			t.Fatalf("report = %+v", rep)
		}
	})
}

// R2-2: immutable=1 reads only the main file, so a snapshot database with a
// -wal or -journal beside it (the app was stopped without a checkpoint) is
// never opened that way: its committed frames are never dropped.
func TestReadOnlySnapshotWithAWALNeverLosesItsFrames(t *testing.T) {
	fx := newSQLiteFixture(t)
	snap, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	copyLiveDB(t, filepath.Join(fx.root, "config"), snap)
	if !hasSQLiteJournal(filepath.Join(snap, "app.db")) {
		t.Fatal("the copied -wal must count")
	}
	wantAcct2, wantRows := bankState(t, filepath.Join(fx.root, "config", "app.db"))
	readOnlyDir(t, snap)

	sq := newSQLiteItemSnapshots("app", t.TempDir())
	ctx, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: snap, Label: "/config", Snapshot: true})
	defer release()
	sub, ok := sqliteVolumeSetFrom(ctx).substitute(filepath.Join(snap, "app.db"))
	if !ok {
		// SQLite could not open it read-only: the raw files (consistent,
		// the container was stopped) are archived and the run says so.
		if rep, _ := sq.report(); !rep.Failed() {
			t.Fatalf("report = %+v", rep)
		}
		return
	}
	if acct2, rows := bankState(t, sub.staged); acct2 != wantAcct2 || rows != wantRows {
		t.Fatalf("snapshot holds acct2=%d rows=%d, want %d/%d from the -wal", acct2, rows, wantAcct2, wantRows)
	}
}

func TestHasSQLiteJournal(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "a.db")
	if hasSQLiteJournal(db) {
		t.Fatal("nothing beside the database")
	}
	for _, suffix := range []string{"-journal", "-wal"} {
		if err := os.WriteFile(db+suffix, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if !hasSQLiteJournal(db) {
			t.Fatalf("an empty %s still counts", suffix)
		}
		_ = os.Remove(db + suffix)
	}
	if err := os.WriteFile(db+"-shm", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if hasSQLiteJournal(db) {
		t.Fatal("a -shm holds no pages")
	}
}

const childWriterEnv = "VAULT_TEST_SQLITE_CHILD_WRITER"

// TestSQLiteChildWriter is not a test on its own: it is the writer process
// TestSnapshotWithAWriterInAnotherProcess starts. It creates the bank
// database, commits, says "ready", then keeps committing (holding its
// connection, and so its locks, open) until its stdin closes.
func TestSQLiteChildWriter(t *testing.T) {
	path := os.Getenv(childWriterEnv)
	if path == "" {
		t.Skip("helper process for TestSnapshotWithAWriterInAnotherProcess")
	}
	db := newBankDB(t, path)
	commit(t, db, 25, "child")
	fmt.Println("ready")
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(done)
	}()
	for i := 0; ; i++ {
		select {
		case <-done:
			return
		default:
		}
		if err := transfer(db, 2, fmt.Sprintf("late%d", i)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
}

// R2-1 follow-up: the application writing the database is another process,
// as in production, so this process holds no lock on it and SQLite closes
// the snapshot's descriptors as it would on the host. The snapshot runs
// with the real open guard (on Linux, the /proc/self/fd check).
func TestSnapshotWithAWriterInAnotherProcess(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(root, "app.db")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSQLiteChildWriter$", "-test.count=1") // #nosec G204 -- re-executes this test binary
	cmd.Env = append(os.Environ(), childWriterEnv+"="+db)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = stdin.Close()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stop)
	ready := false
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if sc.Text() == "ready" {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatal("the writer process never became ready")
	}
	go func() { _, _ = io.Copy(io.Discard, stdout) }()

	sq := newSQLiteItemSnapshots("app", t.TempDir())
	ctx, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: root, Label: "/config"})
	defer release()
	sub, ok := sqliteVolumeSetFrom(ctx).substitute(db)
	if rep, _ := sq.report(); !ok || rep.Failed() || !rep.Captured {
		t.Fatalf("snapshot taken = %v, report = %+v", ok, rep)
	}
	stop()
	acct2, rows := bankState(t, sub.staged)
	if rows < 25 || acct2 != 2*rows {
		t.Fatalf("snapshot holds acct2=%d rows=%d: not one consistent state", acct2, rows)
	}
}

// A carried database that is gone or replaced by the time the walk reaches
// it is not snapshotted from whatever now stands there; the failure is
// recorded and its sidecars are no longer left out.
func TestRecheckCarriedRefusesAReplacedDatabase(t *testing.T) {
	fx := newCarriedFixture(t)
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	set := fx.prepare(t, sq, parentInListing(fx.prev))
	if err := os.Remove(fx.db); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(fx.db, 0o750); err != nil {
		t.Fatal(err)
	}
	set.recheckCarried(fx.db, fx.ref.Add(-time.Hour), fx.ref)
	if !set.carriedSnapshot(fx.db) {
		t.Fatal("an mtime before the reference leaves the database carried")
	}
	set.recheckCarried(fx.db, time.Now(), fx.ref)
	if set.carriedSnapshot(fx.db) || set.omitted(fx.db+"-journal") {
		t.Fatal("a database written since discovery is no longer carried")
	}
	if rep, _ := sq.report(); !rep.Failed() || !strings.Contains(rep.Failure, "no longer a regular file") {
		t.Fatalf("report = %+v", rep)
	}
}

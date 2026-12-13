package engine

import (
	"database/sql"
	"os"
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

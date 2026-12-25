package engine

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// sqliteFixture is a folder holding a live WAL database (writer still open,
// committed pages only in the -wal), an ordinary file and a decoy text file
// with a .db name.
type sqliteFixture struct {
	root   string
	writer *sql.DB
}

func newSQLiteFixture(t *testing.T) sqliteFixture {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	db := newBankDB(t, filepath.Join(root, "config", "app.db"))
	for i := 0; i < 25; i++ {
		if err := transfer(db, 2, fmt.Sprintf("f%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "settings.json"), []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.db"), []byte("plain text, not SQLite"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sqliteFixture{root: root, writer: db}
}

func folderItem(root string, settings map[string]any) BackupItem {
	s := map[string]any{"path": root, SettingSQLiteOnlineBackup: true}
	for k, v := range settings {
		s[k] = v
	}
	return BackupItem{Name: "appdata", Type: "folder", Settings: s}
}

func readArchive(t *testing.T, path string) map[string][]byte {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	return tarEntries(t, raw)
}

// bankFromBytes writes a database image to a temp file and reads its bank.
func bankFromBytes(t *testing.T, body []byte) (sum, rows int) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	check, err := CheckSQLiteIntegrity(context.Background(), p)
	if err != nil || !check.OK {
		t.Fatalf("restored database integrity = %+v, %v", check, err)
	}
	return readBank(t, p)
}

func TestFolderBackupArchivesVerifiedSQLiteSnapshot(t *testing.T) {
	fx := newSQLiteFixture(t)
	dest := t.TempDir()
	res, err := (&FolderHandler{}).Backup(context.Background(), folderItem(fx.root, nil), dest, func(string, int, string) {})
	if err != nil {
		t.Fatal(err)
	}
	entries := readArchive(t, filepath.Join(dest, "data.tar"))
	body, ok := entries["config/app.db"]
	if !ok {
		t.Fatalf("app.db missing from the archive: %v", keys(entries))
	}
	for _, side := range []string{"config/app.db-wal", "config/app.db-shm"} {
		if _, ok := entries[side]; ok {
			t.Errorf("%s was archived beside the snapshot", side)
		}
	}
	if _, ok := entries["settings.json"]; !ok {
		t.Error("ordinary files must still be archived")
	}
	// The raw main file alone holds none of the WAL commits; the snapshot
	// restores every one of them with no extra replay step.
	if sum, rows := bankFromBytes(t, body); sum != 1000 || rows != 25 {
		t.Fatalf("restored snapshot sum=%d rows=%d, want 1000 and 25", sum, rows)
	}
	rep, ok := DatabaseDumpReportFrom(res)
	if !ok || !rep.Captured || rep.Failed() || rep.Meta.Kind != DatabaseSQLite || !rep.Meta.Validated {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Meta.UncompressedBytes != int64(len(body)) {
		t.Fatalf("uncompressed bytes %d, snapshot %d", rep.Meta.UncompressedBytes, len(body))
	}
	// The staged snapshots are gone once the archive is written.
	if leftovers, _ := filepath.Glob(filepath.Join(dest, StagedDumpPrefix+"*")); len(leftovers) != 0 {
		t.Fatalf("staged snapshots left behind: %v", leftovers)
	}
	// The effective listing does not claim the omitted sidecars.
	listing, err := os.ReadFile(filepath.Join(dest, "data.tar"+ListingSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(listing), "app.db-wal") {
		t.Error("the listing still names the omitted -wal")
	}
	if _, err := os.Stat(filepath.Join(dest, DatabaseDumpMetaFile)); err == nil {
		t.Error("folder items carry no Database Dump metadata file")
	}
}

func TestFolderBackupUnderActiveWriter(t *testing.T) {
	fx := newSQLiteFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ctx.Err() == nil; i++ {
			_ = transfer(fx.writer, 1, fmt.Sprintf("w%d", i))
		}
	}()
	defer func() { cancel(); wg.Wait() }()
	for i := 0; i < 3; i++ {
		dest := t.TempDir()
		res, err := (&FolderHandler{}).Backup(context.Background(), folderItem(fx.root, nil), dest, func(string, int, string) {})
		if err != nil {
			t.Fatal(err)
		}
		if rep, _ := DatabaseDumpReportFrom(res); !rep.Captured || rep.Failed() {
			t.Fatalf("run %d report = %+v", i, rep)
		}
		body := readArchive(t, filepath.Join(dest, "data.tar"))["config/app.db"]
		if sum, rows := bankFromBytes(t, body); sum != 1000 || rows < 25 {
			t.Fatalf("run %d: torn snapshot sum=%d rows=%d", i, sum, rows)
		}
	}
}

func TestFolderBackupCorruptSQLiteFailsSoftWithRawFiles(t *testing.T) {
	root := t.TempDir()
	corruptDB(t, filepath.Join(root, "broken.sqlite"))
	raw, _ := os.ReadFile(filepath.Join(root, "broken.sqlite")) // #nosec G304 -- test fixture
	dest := t.TempDir()
	res, err := (&FolderHandler{}).Backup(context.Background(), folderItem(root, nil), dest, func(string, int, string) {})
	if err != nil {
		t.Fatalf("a failed check must not fail the item: %v", err)
	}
	rep, ok := DatabaseDumpReportFrom(res)
	if !ok || !rep.Failed() || rep.Captured || rep.Meta.Validated {
		t.Fatalf("report = %+v, want a failure", rep)
	}
	if !strings.Contains(rep.Failure, "broken.sqlite") {
		t.Fatalf("failure does not name the database: %q", rep.Failure)
	}
	if got := readArchive(t, filepath.Join(dest, "data.tar"))["broken.sqlite"]; string(got) != string(raw) {
		t.Fatal("the raw database file must still be archived when its snapshot fails")
	}
}

func TestFolderBackupWithoutOptInLeavesFilesRaw(t *testing.T) {
	fx := newSQLiteFixture(t)
	dest := t.TempDir()
	item := folderItem(fx.root, nil)
	delete(item.Settings, SettingSQLiteOnlineBackup)
	res, err := (&FolderHandler{}).Backup(context.Background(), item, dest, func(string, int, string) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := DatabaseDumpReportFrom(res); ok {
		t.Fatal("no SQLite report without the opt-in")
	}
	if _, ok := readArchive(t, filepath.Join(dest, "data.tar"))["config/app.db-wal"]; !ok {
		t.Fatal("without the opt-in the raw -wal is archived as before")
	}
}

func TestFolderBackupHonoursExclusions(t *testing.T) {
	fx := newSQLiteFixture(t)
	dest := t.TempDir()
	res, err := (&FolderHandler{}).Backup(context.Background(), folderItem(fx.root, map[string]any{"exclude_paths": []any{"config"}}), dest, func(string, int, string) {})
	if err != nil {
		t.Fatal(err)
	}
	if rep, ok := DatabaseDumpReportFrom(res); ok {
		t.Fatalf("an excluded database must not be snapshotted: %+v", rep)
	}
}

func TestFolderDifferentialSnapshotsOnlyChangedDatabases(t *testing.T) {
	fx := newSQLiteFixture(t)
	// A second, idle database whose files predate the reference time.
	idle := filepath.Join(fx.root, "idle.db")
	idb, _ := sql.Open("sqlite", idle)
	mustExec(t, idb, `CREATE TABLE t(v)`)
	_ = idb.Close()
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(idle, old, old)
	// The live database's main file is old too: only its -wal changed.
	_ = os.Chtimes(filepath.Join(fx.root, "config", "app.db"), old, old)
	ref := time.Now().Add(-24 * time.Hour)
	// The parent holds both databases as clean snapshots.
	prev := []string{"config/app.db", "idle.db", "settings.json", "notes.db",
		sqliteSnapshotListingMark + "config/app.db", sqliteSnapshotListingMark + "idle.db"}

	dest := t.TempDir()
	item := folderItem(fx.root, map[string]any{
		"changed_since": ref.Format(time.RFC3339), "prev_listing_paths": prev,
		SettingSQLiteChangedSince: ref.Format(time.RFC3339),
	})
	res, err := (&FolderHandler{}).Backup(context.Background(), item, dest, func(string, int, string) {})
	if err != nil {
		t.Fatal(err)
	}
	entries := readArchive(t, filepath.Join(dest, "data.tar"))
	if _, ok := entries["config/app.db"]; !ok {
		t.Fatal("a database whose -wal changed must be snapshotted and archived")
	}
	if _, ok := entries["config/app.db-wal"]; ok {
		t.Fatal("the -wal of a snapshotted database must not be archived")
	}
	if _, ok := entries["idle.db"]; ok {
		t.Fatal("an unchanged database is carried by the parent")
	}
	if rep, _ := DatabaseDumpReportFrom(res); !rep.Captured || rep.Failed() {
		t.Fatalf("report = %+v", rep)
	}
	// The listing marks both: one snapshotted now, one carried.
	idx := readListing(t, filepath.Join(dest, "data.tar"))
	if !idx["config/app.db"].SQLiteSnapshot || !idx["idle.db"].SQLiteSnapshot || idx["settings.json"].SQLiteSnapshot {
		t.Fatalf("listing marks = %+v", idx)
	}
	if _, ok := idx["config/app.db-wal"]; ok {
		t.Fatal("the listing must not claim a -wal the archive left out")
	}
}

// readListing reads an archive's effective-listing sidecar, keyed by path.
func readListing(t *testing.T, archive string) map[string]TarIndexEntry {
	t.Helper()
	f, err := os.Open(archive + ListingSuffix) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	idx, err := ReadTarIndex(f)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]TarIndexEntry{}
	for _, e := range idx.Files {
		out[e.Path] = e
	}
	return out
}

func TestFolderChunkedBackupSubstitutesSnapshot(t *testing.T) {
	fx := newSQLiteFixture(t)
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpReporter(context.Background(), func(r DatabaseDumpReport) { reports = append(reports, r) })
	ctx = WithDatabaseDumpStageDir(ctx, t.TempDir())
	id, err := (&FolderHandler{}).BackupChunked(ctx, folderItem(fx.root, nil), repo, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Files["config/app.db-wal"]; ok {
		t.Fatal("the -wal was chunked beside the snapshot")
	}
	entry, ok := m.Files["config/app.db"]
	if !ok {
		t.Fatal("app.db missing from the manifest")
	}
	var body []byte
	for _, c := range entry.Chunks {
		b, err := repo.Get(c)
		if err != nil {
			t.Fatal(err)
		}
		body = append(body, b...)
	}
	if int64(len(body)) != entry.Size {
		t.Fatalf("entry size %d, chunks hold %d bytes", entry.Size, len(body))
	}
	if sum, rows := bankFromBytes(t, body); sum != 1000 || rows != 25 {
		t.Fatalf("chunked snapshot sum=%d rows=%d", sum, rows)
	}
	if len(reports) != 1 || !reports[0].Captured || reports[0].Meta.Kind != DatabaseSQLite {
		t.Fatalf("reports = %+v", reports)
	}
	if _, ok := m.Files[ContainerDBDumpMetaKey]; ok {
		t.Fatal("a folder manifest must not gain a synthetic metadata entry")
	}
}

func TestFolderChunkedBackupWithoutStagingFailsSoft(t *testing.T) {
	fx := newSQLiteFixture(t)
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpReporter(context.Background(), func(r DatabaseDumpReport) { reports = append(reports, r) })
	id, err := (&FolderHandler{}).BackupChunked(ctx, folderItem(fx.root, nil), repo, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Files["config/app.db-wal"]; !ok {
		t.Fatal("with no snapshot the raw -wal must be kept")
	}
	if len(reports) != 1 || !reports[0].Failed() || !strings.Contains(reports[0].Failure, "staging") {
		t.Fatalf("reports = %+v", reports)
	}
}

func TestDiscoverSQLiteDatabases(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o750)
		return p
	}
	newBankDB(t, mk("a/app.db"))
	for _, rel := range []string{"b/data.sqlite", "UPPER.DB3", "c/x.sqlite3", "cache/skip.db", "noext"} {
		db, err := sql.Open("sqlite", mk(rel))
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `CREATE TABLE t(v)`)
		_ = db.Close()
	}
	// noext is only a candidate because of its -wal; plain has neither.
	_ = os.WriteFile(mk("noext-wal"), nil, 0o600)
	plain, _ := sql.Open("sqlite", mk("plain"))
	mustExec(t, plain, `CREATE TABLE t(v)`)
	_ = plain.Close()
	_ = os.WriteFile(mk("fake.db"), []byte("SQLite format 2 definitely not"), 0o600)
	_ = os.Symlink(mk("a/app.db"), mk("link.db"))

	cands, sniffed, truncated := discoverSQLiteDatabases(context.Background(), sqliteVolume{Root: root, Exclusions: []string{"cache"}}, "", 100, 100)
	var got []string
	for _, c := range cands {
		got = append(got, c.rel)
	}
	sort.Strings(got)
	want := []string{"UPPER.DB3", "a/app.db", "b/data.sqlite", "c/x.sqlite3", "noext"}
	if truncated || !slices.Equal(got, want) {
		t.Fatalf("discovered %v (truncated %v), want %v", got, truncated, want)
	}
	// Only candidates are opened: the four databases with a SQLite name,
	// fake.db, and noext (through its -wal). plain, link.db, a/app.db's own
	// -wal (already a candidate) and the excluded cache are not.
	if sniffed != 6 {
		t.Fatalf("sniffed %d candidates, want 6", sniffed)
	}
	cands, _, truncated = discoverSQLiteDatabases(context.Background(), sqliteVolume{Root: root}, "", 2, 100)
	if !truncated || len(cands) != 2 {
		t.Fatalf("database limit: %d candidates, truncated %v", len(cands), truncated)
	}
	cands, sniffed, truncated = discoverSQLiteDatabases(context.Background(), sqliteVolume{Root: root}, "", 100, 3)
	if !truncated || sniffed != 3 || len(cands) > 3 {
		t.Fatalf("candidate limit: sniffed %d, %d databases, truncated %v", sniffed, len(cands), truncated)
	}
}

func TestPrepareVolumeWarnsOnUnraidUserShare(t *testing.T) {
	fx := newSQLiteFixture(t)
	old := unraidUserSharePrefixes
	unraidUserSharePrefixes = []string{filepath.Dir(fx.root) + string(filepath.Separator)}
	t.Cleanup(func() { unraidUserSharePrefixes = old })
	sq := newSQLiteItemSnapshots("plex", t.TempDir())
	_, release := sq.prepareVolume(context.Background(), sqliteVolume{Root: fx.root, Label: "/config"})
	release()
	rep, ok := sq.report()
	if !ok || !rep.Captured || rep.Failed() {
		t.Fatalf("an shfs path still gets its snapshot: %+v", rep)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "Exclusive Share") {
		t.Fatalf("warnings = %v", rep.Warnings)
	}
}

func TestPrepareVolumeOmitsStagingInsideTheVolume(t *testing.T) {
	fx := newSQLiteFixture(t)
	stage := filepath.Join(fx.root, ".stage")
	if err := os.Mkdir(stage, 0o750); err != nil {
		t.Fatal(err)
	}
	sq := newSQLiteItemSnapshots("app", stage)
	ctx, release := sq.prepareVolume(context.Background(), sqliteVolume{Root: fx.root, Label: "/config"})
	defer release()
	set := sqliteVolumeSetFrom(ctx)
	if !set.omitted(filepath.Join(stage, "anything")) || set.omitted(filepath.Join(fx.root, "settings.json")) {
		t.Fatal("staging inside the volume must be left out of the archive, and only it")
	}
	if rep, _ := sq.report(); rep.Failed() || !rep.Captured {
		t.Fatalf("report = %+v", rep)
	}
}

func TestPrepareVolumeRefusesADatabaseReplacedByALink(t *testing.T) {
	fx := newSQLiteFixture(t)
	vol := sqliteVolume{Root: fx.root, Label: "/config"}
	cands, _, _ := discoverSQLiteDatabases(context.Background(), vol, "", 10, 10)
	if len(cands) != 1 {
		t.Fatalf("candidates = %+v", cands)
	}
	// Swap the database for a link to another SQLite file between discovery
	// and the copy.
	other := filepath.Join(t.TempDir(), "host.db")
	newBankDB(t, other)
	_ = os.Rename(cands[0].abs, cands[0].abs+".moved")
	if err := os.Symlink(other, cands[0].abs); err != nil {
		t.Fatal(err)
	}
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	sq.started = time.Now()
	if _, _, err := sq.snapshotAndVerify(context.Background(), vol, cands[0], filepath.Join(t.TempDir(), "s.db")); err == nil {
		t.Fatal("a database swapped for a link must not be copied")
	}
}

func TestSQLiteOnlineBackupEnabled(t *testing.T) {
	cases := []struct {
		typ      string
		settings map[string]any
		want     bool
	}{
		{"container", map[string]any{"no_stop": true}, true},
		{"container", map[string]any{"no_stop": true, SettingSQLiteOnlineBackup: false}, false},
		{"container", map[string]any{}, false},
		{"container", map[string]any{SettingSQLiteOnlineBackup: true}, true},
		{"folder", map[string]any{}, false},
		{"folder", map[string]any{SettingSQLiteOnlineBackup: true}, true},
		{"vm", map[string]any{SettingSQLiteOnlineBackup: true}, false},
	}
	for _, c := range cases {
		if got := SQLiteOnlineBackupEnabled(c.typ, c.settings); got != c.want {
			t.Errorf("%s %v = %v, want %v", c.typ, c.settings, got, c.want)
		}
	}
}

func TestMergeSQLiteReport(t *testing.T) {
	base := DatabaseDumpReport{ItemName: "db", Captured: true, Meta: DatabaseDumpMeta{Kind: DatabasePostgres, UncompressedBytes: 10, Validated: true}}
	sq := DatabaseDumpReport{Failure: "SQLite Online Backup failed for /x/a.db: boom", Warnings: []string{"shfs"}}
	got := mergeSQLiteReport(base, sq)
	if got.Meta.Kind != DatabasePostgres || got.Meta.UncompressedBytes != 10 || got.Meta.Validated || !got.Failed() || len(got.Warnings) != 1 {
		t.Fatalf("merged = %+v", got)
	}
	base.Failure = "pg failed"
	if got := mergeSQLiteReport(base, sq); !strings.HasPrefix(got.Failure, "pg failed; SQLite") {
		t.Fatalf("failures not joined: %q", got.Failure)
	}
	if got := mergeSQLiteReport(base, DatabaseDumpReport{}); got.Failure != "pg failed" {
		t.Fatalf("an empty SQLite report changed the failure: %q", got.Failure)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestSQLiteChangedSinceAndParentHelpers(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.db")
	newBankDB(t, p)
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(p, old, old)
	_ = os.Chtimes(p+"-wal", old, old)
	info, _ := os.Lstat(p)
	ref := time.Now().Add(-30 * time.Minute)
	changed := func(parent parentLookup) bool {
		return sqliteChangedSince(p, info, "a.db", sqliteVolume{ChangedSince: ref, Parent: parent})
	}
	snapParent := &dedup.Manifest{Files: map[string]dedup.ManifestEntry{"a.db": {SQLiteSnapshot: true}}}
	if changed(parentInManifest(snapParent)) {
		t.Error("an old database the parent holds as a clean snapshot is unchanged")
	}
	rawParent := &dedup.Manifest{Files: map[string]dedup.ManifestEntry{"a.db": {}}}
	if !changed(parentInManifest(rawParent)) {
		t.Error("a parent that holds the raw file needs a fresh snapshot")
	}
	walParent := &dedup.Manifest{Files: map[string]dedup.ManifestEntry{"a.db": {SQLiteSnapshot: true}, "a.db-wal": {}}}
	if !changed(parentInManifest(walParent)) {
		t.Error("a parent that holds a -wal beside the database needs a fresh snapshot")
	}
	journalParent := map[string]struct{}{"a.db": {}, sqliteSnapshotListingMark + "a.db": {}, "a.db-journal": {}}
	if !changed(parentInListing(journalParent)) {
		t.Error("a parent that holds a -journal beside the database needs a fresh snapshot")
	}
	if changed(parentInListing(map[string]struct{}{"a.db": {}, sqliteSnapshotListingMark + "a.db": {}})) {
		t.Error("a listing that marks a clean snapshot keeps it")
	}
	uid, gid := fileOwner(info)
	listed := func(mode string, uid int) map[string]struct{} {
		return pathsToSet(ListingPaths(TarIndex{LinksMarked: true, Files: []TarIndexEntry{{Path: "a.db", Mode: mode, UID: &uid, GID: &gid, SQLiteSnapshot: true}}}))
	}
	if changed(parentInListing(listed(listingMode(info), uid))) {
		t.Error("a snapshot with the same mode and owner is kept")
	}
	if uid >= 0 && (!changed(parentInListing(listed("0100", uid))) || !changed(parentInListing(listed(listingMode(info), uid+1)))) {
		t.Error("a changed mode or owner needs a fresh snapshot")
	}
	if !changed(parentInListing(map[string]struct{}{"a.db": {}})) {
		t.Error("an unmarked listing entry is a raw copy")
	}
	if !changed(parentInManifest(&dedup.Manifest{Files: map[string]dedup.ManifestEntry{}})) {
		t.Error("a database the parent lacks must be snapshotted")
	}
	if !changed(nil) {
		t.Error("no parent means every database is snapshotted")
	}
	if !sqliteChangedSince(p, info, "a.db", sqliteVolume{Parent: parentInManifest(snapParent)}) {
		t.Error("a full backup snapshots every database")
	}
	if parentInManifest(nil) != nil || parentInListing(nil) != nil {
		t.Error("no parent means no Parent func")
	}
	if ctx := context.Background(); withSQLiteVolumeSet(ctx, nil) != ctx {
		t.Error("a nil set must leave ctx alone")
	}
	var nilSet *sqliteVolumeSet
	if nilSet.omittedRels() != nil || nilSet.snapshotRels() != nil || nilSet.carriedSnapshot(p) {
		t.Error("nil set has no omissions, snapshots or carried databases")
	}
	if got := sqliteReference(map[string]any{SettingSQLiteChangedSince: ref.UTC().Format(time.RFC3339)}); !got.Equal(ref.UTC().Truncate(time.Second)) {
		t.Errorf("sqliteReference = %v", got)
	}
	if !sqliteReference(map[string]any{SettingSQLiteChangedSince: "soon"}).IsZero() || !sqliteReference(nil).IsZero() {
		t.Error("an unset or bad reference is zero")
	}
}

func TestPrepareVolumeStagingFailureFailsSoft(t *testing.T) {
	fx := newSQLiteFixture(t)
	sq := newSQLiteItemSnapshots("app", filepath.Join(t.TempDir(), "missing", "deeper"))
	ctx, release := sq.prepareVolume(context.Background(), sqliteVolume{Root: fx.root, Label: "/config"})
	release()
	if _, ok := sqliteVolumeSetFrom(ctx).substitute(filepath.Join(fx.root, "config", "app.db")); ok {
		t.Fatal("nothing can be substituted without staging")
	}
	if rep, _ := sq.report(); !rep.Failed() || !strings.Contains(rep.Failure, "staging") {
		t.Fatalf("report = %+v", rep)
	}
	var nilSQ *sqliteItemSnapshots
	if c, rel := nilSQ.prepareVolume(context.Background(), sqliteVolume{}); c == nil || rel == nil {
		t.Fatal("a nil receiver is a no-op")
	}
	if _, ok := nilSQ.report(); ok {
		t.Fatal("a nil receiver reports nothing")
	}
}

func TestPrepareVolumeStopsOnCancellation(t *testing.T) {
	fx := newSQLiteFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	_, release := sq.prepareVolume(ctx, sqliteVolume{Root: fx.root, Label: "/config"})
	release()
	if rep, ok := sq.report(); ok {
		t.Fatalf("a cancelled run snapshots nothing: %+v", rep)
	}
}

// A database left over past either limit is archived as its raw files, so the
// run must be a Partial Backup like for any other database not copied.
func TestPrepareVolumeFailsWhenDatabasesAreLeftOver(t *testing.T) {
	for name, spend := range map[string]func(*sqliteItemSnapshots){
		"databases":  func(sq *sqliteItemSnapshots) { sq.found = sqliteMaxDatabasesPerItem },
		"candidates": func(sq *sqliteItemSnapshots) { sq.sniffed = sqliteMaxCandidatesPerItem },
	} {
		t.Run(name, func(t *testing.T) {
			fx := newSQLiteFixture(t)
			sq := newSQLiteItemSnapshots("app", t.TempDir())
			spend(sq)
			_, release := sq.prepareVolume(context.Background(), sqliteVolume{Root: fx.root, Label: "/config"})
			release()
			rep, ok := sq.report()
			if !ok || !rep.Failed() || rep.Meta.Validated || len(rep.Warnings) != 0 ||
				!strings.Contains(rep.Failure, "/config") || !strings.Contains(rep.Failure, "raw files") {
				t.Fatalf("report = %+v", rep)
			}
		})
	}
}

// A file that only has a database's name leaves nothing over.
func TestPrepareVolumeAtTheDatabaseLimitIgnoresOtherFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "thumbs.db"), []byte("not SQLite"), 0o600); err != nil {
		t.Fatal(err)
	}
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	sq.found = sqliteMaxDatabasesPerItem
	_, release := sq.prepareVolume(context.Background(), sqliteVolume{Root: root, Label: "/config"})
	release()
	if rep, ok := sq.report(); ok {
		t.Fatalf("report = %+v", rep)
	}
}

func TestSnapshotAndVerifyRefusesAMovedCandidate(t *testing.T) {
	fx := newSQLiteFixture(t)
	vol := sqliteVolume{Root: fx.root}
	cands, _, _ := discoverSQLiteDatabases(context.Background(), vol, "", 10, 10)
	c := cands[0]
	other, _ := os.Lstat(filepath.Join(fx.root, "settings.json"))
	c.info = other
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	sq.started = time.Now()
	if _, _, err := sq.snapshotAndVerify(context.Background(), vol, c, filepath.Join(t.TempDir(), "s.db")); err == nil {
		t.Fatal("a candidate that is no longer the discovered file must be refused")
	}
	c = cands[0]
	if _, _, err := sq.snapshotAndVerify(context.Background(), vol, c, filepath.Join(t.TempDir(), "missing", "s.db")); err == nil {
		t.Fatal("an unwritable snapshot destination must fail")
	}
}

func TestCheckSQLiteIntegrityCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	newBankDB(t, path)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CheckSQLiteIntegrity(ctx, path); err == nil {
		t.Fatal("a cancelled check must return an error")
	}
}

// A dedup differential that carries files forward from the parent does not
// snapshot a database that did not change, and keeps its sidecars out.
func TestLiveContainerChunkedDifferentialCarriesUnchangedDatabase(t *testing.T) {
	fx := newSQLiteFixture(t)
	f := backupFake458(appContainer791(fx.root, true))
	repo := newChunkTestRepo(t)
	ctx := WithDatabaseDumpStageDir(context.Background(), t.TempDir())
	h := &ContainerHandler{cli: f}
	firstID, err := h.BackupChunked(ctx, liveItem791(nil), repo, nil, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	parent, err := repo.GetManifest(firstID)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for _, p := range []string{"config/app.db", "config/app.db-wal", "config/app.db-shm", "settings.json", "notes.db", "config"} {
		_ = os.Chtimes(filepath.Join(fx.root, p), old, old)
	}
	var reports []DatabaseDumpReport
	ctx = WithDatabaseDumpReporter(ctx, func(r DatabaseDumpReport) { reports = append(reports, r) })
	ref := time.Now().Add(-30 * time.Minute).Format(time.RFC3339)
	item := liveItem791(map[string]any{"changed_since": ref, SettingSQLiteChangedSince: ref})
	secondID, err := h.BackupChunked(ctx, item, repo, &parent, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	// Nothing was snapshotted again, but the Restore Point still holds the
	// carried snapshots: the report names them, so a Restore Drill finds
	// them and the size history sees the whole set.
	if len(reports) != 1 || !reports[0].Captured || !reports[0].Meta.Validated || reports[0].Meta.Kind != DatabaseSQLite ||
		reports[0].Meta.UncompressedBytes <= 0 || reports[0].Failed() {
		t.Fatalf("reports = %+v, want the carried databases reported", reports)
	}
	m, _ := repo.GetManifest(secondID)
	sub, err := repo.GetManifest(m.Files[containerVolPrefix+"/config"].Chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sub.Files["config/app.db-wal"]; ok {
		t.Fatal("the sidecars of a carried-forward snapshot stay out")
	}
	carried := sub.Files["config/app.db"]
	if !carried.SQLiteSnapshot {
		t.Fatal("the carried entry must keep its snapshot mark")
	}
	if sum, rows := bankFromBytes(t, manifestFileBytes(t, repo, carried)); sum != 1000 || rows != 25 {
		t.Fatalf("carried snapshot sum=%d rows=%d", sum, rows)
	}
}

func TestFolderChunkedBackupRefusesAnUnauthorisedPath(t *testing.T) {
	repo := newChunkTestRepo(t)
	ctx := WithDatabaseDumpStageDir(context.Background(), t.TempDir())
	if _, err := (&FolderHandler{}).BackupChunked(ctx, folderItem("/etc", nil), repo, nil, nil); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("err = %v, want a refusal before any SQLite work", err)
	}
}

// When only some databases changed, the size reported is the whole set the
// Restore Point holds, not just the new copies, so the size history does
// not see a false drop.
func TestReportCountsCarriedDatabases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	writeFile458(t, path, strings.Repeat("x", 4096))
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	set := newSQLiteVolumeSet(dir)
	set.carried[path] = sqliteCandidate{abs: path, rel: "old.db", info: info}
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	sq.sets = []*sqliteVolumeSet{set}
	sq.attempted, sq.bytes = 1, 1000
	sq.records = []SQLiteSnapshotRecord{{Volume: "/config", Path: "new.db", Bytes: 1000}}
	rep, ok := sq.report()
	if !ok || !rep.Captured || !rep.Meta.Validated || rep.Meta.UncompressedBytes != 1000+4096 {
		t.Fatalf("report = %+v, want both databases counted", rep)
	}
}

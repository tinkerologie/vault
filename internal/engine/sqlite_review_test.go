package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// Regression tests for the #791 review: chains and restores that mix a
// SQLite snapshot with raw -wal/-shm/-journal files. Every live database
// here keeps its commits in an un-checkpointed -wal, the way a running
// application leaves it; nothing checkpoints before a backup.

// bankState checks a database's integrity and returns account 2's balance
// and the ledger's row count. The fixture moves 2 per transfer, so a
// consistent state always has acct2 == 2*rows.
func bankState(t *testing.T, path string) (acct2, rows int) {
	t.Helper()
	check, err := CheckSQLiteIntegrity(context.Background(), path)
	if err != nil || !check.OK {
		t.Fatalf("%s integrity = %+v, %v", path, check, err)
	}
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT balance FROM accounts WHERE id = 2`).Scan(&acct2); err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ledger`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return acct2, rows
}

func commit(t *testing.T, db *sql.DB, n int, tag string) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := transfer(db, 2, fmt.Sprintf("%s%d", tag, i)); err != nil {
			t.Fatal(err)
		}
	}
}

// copyLiveDB copies a live database's files (main, -wal, -shm) into dir, as
// a target holding the application's current state.
func copyLiveDB(t *testing.T, srcDir, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app.db", "app.db-wal", "app.db-shm"} {
		b, err := os.ReadFile(filepath.Join(srcDir, name)) // #nosec G304 -- test fixture
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertNoSidecars(t *testing.T, db string) {
	t.Helper()
	for _, s := range sqliteSidecarSuffixes {
		if _, err := os.Lstat(db + s); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s%s is still there beside the restored database (%v)", filepath.Base(db), s, err)
		}
	}
}

// volumeListing reads a classic container step's volume listing in the
// prev_volume_listing_paths shape, and the resolved source it was keyed to.
func volumeListing(t *testing.T, dir, source string) (map[string][]string, map[string]string) {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, volumeArchiveBase(source)+ListingSuffix)) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	idx, err := ReadTarIndex(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "volumes.json")) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	var vols []volumeManifestEntry
	if err := json.Unmarshal(raw, &vols); err != nil {
		t.Fatal(err)
	}
	resolved := map[string]string{}
	for _, v := range vols {
		if v.ResolvedSource != "" {
			resolved[v.Source] = v.ResolvedSource
		}
	}
	return map[string][]string{source: ListingPaths(idx)}, resolved
}

func diffSettings(t *testing.T, dir, source string, ref time.Time) map[string]any {
	listing, resolved := volumeListing(t, dir, source)
	return map[string]any{
		"changed_since":                ref.Format(time.RFC3339),
		SettingSQLiteChangedSince:      ref.Format(time.RFC3339),
		"prev_volume_listing_paths":    listing,
		"prev_volume_resolved_sources": resolved,
	}
}

// mergeAndRestore merges classic chain steps the way the runner does and
// extracts the merged volume into a fresh target.
func mergeAndRestore(t *testing.T, source string, steps ...string) (merged map[string][]byte, target string) {
	t.Helper()
	out := t.TempDir()
	if err := MergeContainerChainStaging(context.Background(), steps, out); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(out, volumeArchiveBase(source))
	target = t.TempDir()
	if err := untarDirectoryFiltered(context.Background(), archive, target, nil); err != nil {
		t.Fatal(err)
	}
	return readArchive(t, archive), target
}

// Finding 1: a raw full taken before the upgrade holds app.db with an
// un-checkpointed -wal; the first differential after it archives a
// snapshot without sidecars. The merged chain must not put the full's -wal
// beside the snapshot, or SQLite replays the full's frames over it.
func TestClassicChainFirstDifferentialAfterUpgradeDropsTheFullsWAL(t *testing.T) {
	fx := newSQLiteFixture(t)
	h := &ContainerHandler{cli: backupFake458(appContainer791(fx.root, true))}
	full := t.TempDir()
	if _, err := h.Backup(t.Context(), liveItem791(map[string]any{SettingSQLiteOnlineBackup: false}), full, noopProgress); err != nil {
		t.Fatal(err)
	}
	if _, ok := readArchive(t, filepath.Join(full, volumeArchiveBase(fx.root)))["config/app.db-wal"]; !ok {
		t.Fatal("fixture: the pre-upgrade full must hold the raw -wal")
	}

	ref := time.Now().Add(-time.Second)
	commit(t, fx.writer, 15, "after-full")
	diff := t.TempDir()
	if _, err := h.Backup(t.Context(), liveItem791(diffSettings(t, full, fx.root, ref)), diff, noopProgress); err != nil {
		t.Fatal(err)
	}
	step := readArchive(t, filepath.Join(diff, volumeArchiveBase(fx.root)))
	if _, ok := step["config/app.db"]; !ok {
		t.Fatal("the differential must archive the snapshot")
	}
	if _, ok := step["config/app.db-wal"]; ok {
		t.Fatal("the differential must not archive the -wal")
	}

	merged, target := mergeAndRestore(t, fx.root, full, diff)
	for _, s := range sqliteSidecarSuffixes {
		if _, ok := merged["config/app.db"+s]; ok {
			t.Fatalf("the merged chain still holds the full's app.db%s", s)
		}
	}
	db := filepath.Join(target, "config", "app.db")
	assertNoSidecars(t, db)
	if acct2, rows := bankState(t, db); rows != 40 || acct2 != 80 {
		t.Fatalf("restored acct2=%d rows=%d, want the differential's 80/40", acct2, rows)
	}
}

// Finding 1, second shape: a chain step that fell back to raw files after a
// snapshot step. The raw step must carry its own main file, so the merge
// pairs that -wal with the main file it belongs to.
func TestClassicChainWithARawFallbackStepRestoresConsistently(t *testing.T) {
	fx := newSQLiteFixture(t)
	h := &ContainerHandler{cli: backupFake458(appContainer791(fx.root, true))}
	full := t.TempDir()
	if _, err := h.Backup(t.Context(), liveItem791(nil), full, noopProgress); err != nil {
		t.Fatal(err)
	}
	ref := time.Now().Add(-time.Second)
	commit(t, fx.writer, 15, "after-full")
	// The main file is untouched by commits that stay in the -wal.
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(fx.root, "config", "app.db"), old, old)

	// No lock-wait budget left: the step falls back to the raw files.
	oldBudget := sqliteItemBusyBudget
	sqliteItemBusyBudget = 0
	t.Cleanup(func() { sqliteItemBusyBudget = oldBudget })
	diff := t.TempDir()
	res, err := h.Backup(t.Context(), liveItem791(diffSettings(t, full, fx.root, ref)), diff, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if rep := dumpReport790(t, res); !rep.Failed() || !strings.Contains(rep.Failure, "skipped") {
		t.Fatalf("a raw fallback must be a recorded failure (Partial): %+v", rep)
	}
	step := readArchive(t, filepath.Join(diff, volumeArchiveBase(fx.root)))
	if _, ok := step["config/app.db"]; !ok {
		t.Fatal("a raw step after a snapshot parent must archive the main file with its -wal")
	}
	if _, ok := step["config/app.db-wal"]; !ok {
		t.Fatal("the raw step must archive the -wal")
	}

	_, target := mergeAndRestore(t, fx.root, full, diff)
	if acct2, rows := bankState(t, filepath.Join(target, "config", "app.db")); rows != 40 || acct2 != 80 {
		t.Fatalf("restored acct2=%d rows=%d, want 80/40", acct2, rows)
	}
}

// Finding 2 (dedup): the parent manifest predates #791 and holds the raw
// app.db plus a -wal with un-checkpointed commits. Nothing changed since,
// but the differential must still snapshot it: carrying the raw main file
// forward without its -wal would lose those commits.
func TestDedupDifferentialAfterARawParentSnapshotsTheDatabase(t *testing.T) {
	fx := newSQLiteFixture(t)
	h := &ContainerHandler{cli: backupFake458(appContainer791(fx.root, true))}
	repo := newChunkTestRepo(t)
	ctx := WithDatabaseDumpStageDir(t.Context(), t.TempDir())
	firstID, err := h.BackupChunked(ctx, liveItem791(map[string]any{SettingSQLiteOnlineBackup: false}), repo, nil, noopProgress)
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
	secondID, err := h.BackupChunked(ctx, liveItem791(map[string]any{"changed_since": ref, SettingSQLiteChangedSince: ref}), repo, &parent, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || !reports[0].Captured || reports[0].Failed() {
		t.Fatalf("a raw parent needs a fresh snapshot: %+v", reports)
	}
	m, _ := repo.GetManifest(secondID)
	volID := m.Files[containerVolPrefix+"/config"].Chunks[0]
	sub, err := repo.GetManifest(volID)
	if err != nil {
		t.Fatal(err)
	}
	if !sub.Files["config/app.db"].SQLiteSnapshot {
		t.Fatal("the new manifest must hold a marked snapshot")
	}
	if _, ok := sub.Files["config/app.db-wal"]; ok {
		t.Fatal("the snapshot's -wal stays out")
	}
	target := t.TempDir()
	if err := (&FolderHandler{}).restoreChunkedTree(t.Context(), BackupItem{Name: "/config", Settings: map[string]any{}}, repo, volID, target, nil); err != nil {
		t.Fatal(err)
	}
	if acct2, rows := bankState(t, filepath.Join(target, "config", "app.db")); rows != 25 || acct2 != 50 {
		t.Fatalf("restored acct2=%d rows=%d, want 50/25", acct2, rows)
	}
}

// Finding 2 (classic folder): a parent listing with the raw main file and
// its -wal, and no snapshot mark.
func TestFolderDifferentialAfterARawParentSnapshotsTheDatabase(t *testing.T) {
	fx := newSQLiteFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{"config/app.db", "config/app.db-wal", "config/app.db-shm"} {
		_ = os.Chtimes(filepath.Join(fx.root, p), old, old)
	}
	ref := time.Now().Add(-24 * time.Hour).Format(time.RFC3339)
	prev := []string{"config/app.db", "config/app.db-wal", "config/app.db-shm", "settings.json", "notes.db"}
	dest := t.TempDir()
	item := folderItem(fx.root, map[string]any{"changed_since": ref, SettingSQLiteChangedSince: ref, "prev_listing_paths": prev})
	if _, err := (&FolderHandler{}).Backup(t.Context(), item, dest, noopProgress); err != nil {
		t.Fatal(err)
	}
	entries := readArchive(t, filepath.Join(dest, "data.tar"))
	body, ok := entries["config/app.db"]
	if !ok {
		t.Fatal("a database whose parent held raw files must be snapshotted")
	}
	if sum, rows := bankFromBytes(t, body); sum != 1000 || rows != 25 {
		t.Fatalf("snapshot sum=%d rows=%d", sum, rows)
	}
}

// Finding 2: a parent that never recorded a listing or manifest proves
// nothing, so every database is snapshotted.
func TestPrepareVolumeWithoutAParentSnapshotsEverything(t *testing.T) {
	fx := newSQLiteFixture(t)
	old := time.Now().Add(-time.Hour)
	for _, p := range []string{"config/app.db", "config/app.db-wal"} {
		_ = os.Chtimes(filepath.Join(fx.root, p), old, old)
	}
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	ctx, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: fx.root, Label: "/config", ChangedSince: time.Now()})
	defer release()
	if _, ok := sqliteVolumeSetFrom(ctx).substitute(filepath.Join(fx.root, "config", "app.db")); !ok {
		t.Fatal("no parent: the database must be snapshotted")
	}
}

// Finding 3: Monday's Restore Point holds the snapshot; Tuesday's commits
// sit in the target's live -wal; restoring Monday over it must not let
// SQLite replay Tuesday's frames over Monday's pages. Whole-item, partial
// (file picker) and chunked restores all go through the same guard.
func TestRestoreOverALiveWALDropsTheStaleSidecars(t *testing.T) {
	fx := newSQLiteFixture(t)
	dest := t.TempDir()
	if _, err := (&FolderHandler{}).Backup(t.Context(), folderItem(fx.root, nil), dest, noopProgress); err != nil {
		t.Fatal(err)
	}
	repo := newChunkTestRepo(t)
	chunkedID, err := (&FolderHandler{}).BackupChunked(WithDatabaseDumpStageDir(t.Context(), t.TempDir()), folderItem(fx.root, nil), repo, nil, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	commit(t, fx.writer, 10, "tuesday")
	liveConfig := filepath.Join(fx.root, "config")
	archive := filepath.Join(dest, "data.tar")

	cases := map[string]func(target string) error{
		"whole": func(target string) error {
			return untarDirectoryFiltered(t.Context(), archive, target, nil)
		},
		"partial": func(target string) error {
			return untarDirectoryFiltered(t.Context(), archive, target, []string{"config/app.db"})
		},
		"chunked": func(target string) error {
			return (&FolderHandler{}).restoreChunkedTree(t.Context(), BackupItem{Name: "appdata", Settings: map[string]any{}}, repo, chunkedID, target, nil)
		},
		"chunked partial": func(target string) error {
			item := BackupItem{Name: "appdata", Settings: map[string]any{"restore_file_paths": []string{"config/app.db"}}}
			return (&FolderHandler{}).restoreChunkedTree(t.Context(), item, repo, chunkedID, target, nil)
		},
	}
	for name, restore := range cases {
		t.Run(name, func(t *testing.T) {
			target := t.TempDir()
			copyLiveDB(t, liveConfig, filepath.Join(target, "config"))
			if err := restore(target); err != nil {
				t.Fatal(err)
			}
			db := filepath.Join(target, "config", "app.db")
			assertNoSidecars(t, db)
			if acct2, rows := bankState(t, db); rows != 25 || acct2 != 50 {
				t.Fatalf("restored acct2=%d rows=%d, want the Restore Point's 50/25", acct2, rows)
			}
		})
	}
}

// Finding 3: a database restored together with its own -wal keeps it.
func TestRestoreKeepsARestoredWAL(t *testing.T) {
	fx := newSQLiteFixture(t)
	dest := t.TempDir()
	if _, err := (&FolderHandler{}).Backup(t.Context(), folderItem(fx.root, map[string]any{SettingSQLiteOnlineBackup: false}), dest, noopProgress); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := untarDirectoryFiltered(t.Context(), filepath.Join(dest, "data.tar"), target, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "config", "app.db-wal")); err != nil {
		t.Fatal("a -wal restored with its database must stay")
	}
}

// Finding 3: the single-file bind mount restore path.
func TestRestoreChunkedVolumeFileDropsStaleSidecars(t *testing.T) {
	fx := newSQLiteFixture(t)
	snap := filepath.Join(t.TempDir(), "snap.db")
	if _, err := snapshotSQLite(t.Context(), filepath.Join(fx.root, "config", "app.db"), snap, sqliteSnapshotOpts{WAL: true}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(snap) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}
	repo := newChunkTestRepo(t)
	id, err := repo.Put(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	commit(t, fx.writer, 10, "later")
	hostDir := t.TempDir()
	copyLiveDB(t, filepath.Join(fx.root, "config"), hostDir)
	entry := dedup.ManifestEntry{Mode: 0o600, Size: int64(len(body)), Chunks: []dedup.ID{id}}
	if err := restoreChunkedVolumeFile(t.Context(), repo, entry, filepath.Join(hostDir, "app.db")); err != nil {
		t.Fatal(err)
	}
	assertNoSidecars(t, filepath.Join(hostDir, "app.db"))
	if acct2, rows := bankState(t, filepath.Join(hostDir, "app.db")); rows != 25 || acct2 != 50 {
		t.Fatalf("restored acct2=%d rows=%d", acct2, rows)
	}
}

// Finding 3: the guard removes a link in a sidecar's place without touching
// what it points at, and leaves a directory alone.
func TestSQLiteRestoreGuardNeverFollowsLinks(t *testing.T) {
	target := t.TempDir()
	outside := filepath.Join(t.TempDir(), "precious")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "app.db"), sqliteHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target, "app.db-wal")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(target, "app.db-shm"), 0o750); err != nil {
		t.Fatal(err)
	}
	g := newSQLiteRestoreGuard()
	hw := g.writer(new(strings.Builder))
	_, _ = hw.Write(sqliteHeader[:4])
	_, _ = hw.Write(sqliteHeader[4:])
	g.note("app.db", hw)
	plain := g.writer(new(strings.Builder))
	_, _ = plain.Write([]byte("text"))
	g.note("notes.db", plain)
	if err := g.clear(target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(target, "app.db-wal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the link in the -wal's place must be removed")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" { // #nosec G304 -- test fixture
		t.Fatal("the link's target must be untouched")
	}
	if info, err := os.Lstat(filepath.Join(target, "app.db-shm")); err != nil || !info.IsDir() {
		t.Fatal("a directory is never removed")
	}
	if len(g.dbs) != 1 {
		t.Fatalf("only the SQLite file is a database: %v", g.dbs)
	}
	if err := (*sqliteRestoreGuard)(nil).clear(target); err != nil {
		t.Fatal(err)
	}
	g = newSQLiteRestoreGuard()
	g.note("app.db", hw)
	if err := g.clear(filepath.Join(target, "missing")); err == nil {
		t.Fatal("an unopenable target must fail")
	}
}

// Finding 4: discovery opens only candidate files and keeps nothing for the
// rest, however many there are.
func TestDiscoverSQLiteDatabasesOpensOnlyCandidates(t *testing.T) {
	root := t.TempDir()
	for d := 0; d < 30; d++ {
		dir := filepath.Join(root, fmt.Sprintf("Metadata/%02d", d))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 100; f++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("poster%03d.jpg", f)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	newBankDB(t, filepath.Join(root, "library.db"))
	cands, sniffed, truncated := discoverSQLiteDatabases(t.Context(), sqliteVolume{Root: root}, "", 10, 10)
	if len(cands) != 1 || sniffed != 1 || truncated {
		t.Fatalf("3000 files and one database: %d databases, %d sniffed, truncated %v", len(cands), sniffed, truncated)
	}
	excluded, sniffed, _ := discoverSQLiteDatabases(t.Context(), sqliteVolume{Root: root, Exclusions: []string{"library.db"}}, "", 10, 10)
	if len(excluded) != 0 || sniffed != 0 {
		t.Fatalf("an excluded database is never opened: %d, %d", len(excluded), sniffed)
	}
}

func BenchmarkDiscoverSQLiteDatabases(b *testing.B) {
	root := b.TempDir()
	for d := 0; d < 20; d++ {
		dir := filepath.Join(root, fmt.Sprintf("%02d", d))
		_ = os.MkdirAll(dir, 0o750)
		for f := 0; f < 250; f++ {
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%03d", f)), nil, 0o600)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		discoverSQLiteDatabases(context.Background(), sqliteVolume{Root: root}, "", 128, 1024)
	}
}

// Finding 5: once the item's lock-wait budget is spent, further databases
// are not waited for; they are archived raw and recorded.
func TestPrepareVolumeStopsWaitingOnceTheItemBudgetIsSpent(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.db", "b.db"} {
		holdExclusiveLock(t, filepath.Join(root, name))
	}
	oldItem, oldRollback, oldBackoff := sqliteItemBusyBudget, sqliteRollbackBusyBudget, sqliteBusyBackoff
	sqliteItemBusyBudget, sqliteRollbackBusyBudget, sqliteBusyBackoff = 150*time.Millisecond, time.Second, 10*time.Millisecond
	t.Cleanup(func() {
		sqliteItemBusyBudget, sqliteRollbackBusyBudget, sqliteBusyBackoff = oldItem, oldRollback, oldBackoff
	})

	sq := newSQLiteItemSnapshots("grafana", t.TempDir())
	start := time.Now()
	_, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: root, Label: "/var/lib/grafana"})
	release()
	if took := time.Since(start); took > 800*time.Millisecond {
		t.Fatalf("two locked databases took %s; the item budget is 150ms", took)
	}
	rep, _ := sq.report()
	if !rep.Failed() || !strings.Contains(rep.Failure, "a.db") || !strings.Contains(rep.Failure, "b.db") || !strings.Contains(rep.Failure, "waited") {
		t.Fatalf("both databases must be recorded as raw fallbacks: %+v", rep)
	}
	if sq.attempted != 1 {
		t.Fatalf("attempted %d, want only the first database tried", sq.attempted)
	}
}

// Finding 5: the item's time budget.
func TestPrepareVolumeHonoursTheItemTimeBudget(t *testing.T) {
	fx := newSQLiteFixture(t)
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	sq.started = time.Now().Add(-sqliteItemTimeBudget)
	_, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: fx.root, Label: "/config"})
	release()
	rep, _ := sq.report()
	if !rep.Failed() || !strings.Contains(rep.Failure, "time budget") {
		t.Fatalf("report = %+v", rep)
	}
	// Running out mid-copy names the budget too.
	sq = newSQLiteItemSnapshots("app", t.TempDir())
	sq.started = time.Now().Add(-sqliteItemTimeBudget + 50*time.Millisecond)
	lockedRoot := t.TempDir()
	holdExclusiveLock(t, filepath.Join(lockedRoot, "locked.db"))
	_, rel := sq.prepareVolume(t.Context(), sqliteVolume{Root: lockedRoot, Label: "/data"})
	rel()
	if rep, _ := sq.report(); !strings.Contains(rep.Failure, "time budget") {
		t.Fatalf("report = %+v", rep)
	}
}

// Finding 6: a directory on the database's path swapped for a link to a
// host directory is refused, whether it happens before the copy or while
// it runs.
func TestSnapshotRefusesADirectorySwappedForALink(t *testing.T) {
	fx := newSQLiteFixture(t)
	vol := sqliteVolume{Root: fx.root, Label: "/config"}
	cands, _, _ := discoverSQLiteDatabases(t.Context(), vol, "", 10, 10)
	host := t.TempDir()
	newBankDB(t, filepath.Join(host, "app.db"))
	cfg := filepath.Join(fx.root, "config")
	if err := os.Rename(cfg, cfg+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, cfg); err != nil {
		t.Fatal(err)
	}
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	sq.started = time.Now()
	if _, _, err := sq.snapshotAndVerify(t.Context(), vol, cands[0], filepath.Join(t.TempDir(), "s.db")); !errors.Is(err, errSQLiteMoved) {
		t.Fatalf("err = %v, want the move to be refused", err)
	}

	// Swapped only while SQLite opens the file, and back before the after
	// check: only the open-descriptor check can see it. A stand-in
	// descriptor table plays /proc/self/fd so this runs everywhere.
	_ = os.Remove(cfg)
	_ = os.Rename(cfg+".old", cfg)
	g, err := newSQLiteOpenGuard(fx.root, "config/app.db", cands[0].info)
	if err != nil {
		t.Fatal(err)
	}
	fds := &fakeFDs{links: map[string]string{}, files: map[string]string{}}
	fds.install(g)
	release := g.begin()
	defer release()
	// SQLite, redirected, holds the host database.
	fds.open("7", filepath.Join(host, "app.db"))
	if err := g.checkOpenFiles(filepath.Join(g.root, "config", "app.db")); err == nil {
		t.Fatal("a database read through a swapped directory must be refused")
	}
}

func TestResolveSQLiteFileByComponent(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "b", "x.db"), sqliteHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveSQLiteFileByComponent(root, "a/b/x.db"); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveSQLiteFile(root, "a/b/x.db"); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "link"))
	_ = os.WriteFile(filepath.Join(root, "file"), nil, 0o600)
	for _, rel := range []string{"link/b/x.db", "a/b", "file/x.db", "../x.db", ".", "a/missing.db"} {
		if _, err := resolveSQLiteFileByComponent(root, rel); err == nil {
			t.Errorf("%s must not resolve", rel)
		}
		if _, err := resolveSQLiteFile(root, rel); err == nil {
			t.Errorf("%s must not resolve (platform resolver)", rel)
		}
	}
	if _, err := resolveSQLiteFile(filepath.Join(root, "missing"), "x.db"); err == nil {
		t.Error("a missing root must not resolve")
	}
}

// fakeFDs stands in for /proc/self/fd: descriptor -> the path it was
// opened at, and the file it holds (by default the file at that path).
type fakeFDs struct {
	links map[string]string
	files map[string]string
}

func (f *fakeFDs) install(g *sqliteOpenGuard) {
	g.listFDs = func() map[string]string {
		out := make(map[string]string, len(f.links))
		for k, v := range f.links {
			out[k] = v
		}
		return out
	}
	g.statFD = func(fd string) (os.FileInfo, error) {
		p, ok := f.files[fd]
		if !ok {
			return nil, os.ErrNotExist
		}
		return os.Stat(p)
	}
}

func (f *fakeFDs) open(fd, path string)          { f.links[fd], f.files[fd] = path, path }
func (f *fakeFDs) openAs(fd, path, holds string) { f.links[fd], f.files[fd] = path, holds }
func (f *fakeFDs) close(fd string)               { delete(f.links, fd); delete(f.files, fd) }

// Finding 6: the open-descriptor check compares what each descriptor holds
// (device and inode), not when it opened or closed. On Linux SQLite keeps,
// and reuses, a closed connection's descriptors while another connection in
// the process holds a lock on the file, which the earlier "closes with the
// connection" rule misread as an unconfirmed read.
func TestSQLiteOpenGuardChecksTheFilesSQLiteOpened(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "config", "app.db")
	newBankDB(t, dbPath) // the writer stays open, like the app
	info, _ := os.Lstat(dbPath)
	host := filepath.Join(t.TempDir(), "app.db")
	newBankDB(t, host)

	newGuard := func() (*sqliteOpenGuard, *fakeFDs, string) {
		g, err := newSQLiteOpenGuard(root, "config/app.db", info)
		if err != nil {
			t.Fatal(err)
		}
		f := &fakeFDs{links: map[string]string{}, files: map[string]string{}}
		f.install(g)
		return g, f, filepath.Join(g.root, "config", "app.db")
	}
	cases := []struct {
		name   string
		before func(f *fakeFDs, want string)
		during func(f *fakeFDs, want string)
		ok     bool
	}{
		{"new descriptors for the database and its -wal", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			f.open("6", want+"-wal")
		}, true},
		{"a reused descriptor that was already open", func(f *fakeFDs, want string) {
			f.open("3", want)
			f.open("4", want+"-wal")
		}, nil, true},
		{"the same name elsewhere, open before the copy", func(f *fakeFDs, want string) {
			f.open("9", host)
		}, func(f *fakeFDs, want string) { f.open("5", want) }, true},
		{"a host database opened during the copy", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			f.open("7", host)
		}, false},
		{"a host -wal opened during the copy", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			f.open("7", filepath.Join(filepath.Dir(host), "app.db-wal"))
		}, false},
		{"another file held at the database's path", nil, func(f *fakeFDs, want string) {
			f.openAs("5", want, host)
		}, false},
		{"another file held at the -wal's path", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			f.openAs("6", want+"-wal", host)
		}, false},
		{"a sidecar that is not in the volume", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			// The descriptor holds a file, but none is at that path in the
			// volume now.
			f.openAs("6", want+"-journal", host)
		}, false},
		{"no descriptor for the database", nil, func(f *fakeFDs, want string) {
			f.open("6", want+"-wal")
		}, false},
		{"a descriptor closed while listed", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			f.links["8"] = want + "-shm"
		}, true},
		{"unrelated files", nil, func(f *fakeFDs, want string) {
			f.open("5", want)
			f.open("11", filepath.Join(root, "settings.json"))
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, f, want := newGuard()
			if tc.before != nil {
				tc.before(f, want)
			}
			release := g.begin()
			defer release()
			if tc.during != nil {
				tc.during(f, want)
			}
			err := g.checkOpenFiles(want)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
		})
	}

	g, f, want := newGuard()
	if err := g.checkOpenFiles(host); err == nil {
		t.Fatal("a database SQLite resolved elsewhere must be refused")
	}
	// verify, through a real connection: SQLite reports the expected path.
	release := g.begin()
	f.open("5", want)
	db, err := sql.Open("sqlite", sqliteURI(dbPath, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := g.verify(t.Context(), conn); err != nil {
		t.Fatalf("verify: %v", err)
	}
	f.close("5")
	if err := g.verify(t.Context(), conn); err == nil {
		t.Fatal("verify must fail without a descriptor for the database")
	}
	release()
	g.useFDDir("")
	if err := g.verify(t.Context(), conn); err != nil {
		t.Fatalf("without a descriptor table only the path checks apply: %v", err)
	}
	g.useFDDir(t.TempDir())
	if g.listFDs() == nil || len(g.listFDs()) != 0 {
		t.Fatal("an empty descriptor directory lists nothing")
	}
	if _, err := g.statFD("3"); err == nil {
		t.Fatal("a missing descriptor cannot be stat'ed")
	}
	var nilGuard *sqliteOpenGuard
	nilGuard.begin()()
	if err := nilGuard.verify(t.Context(), conn); err != nil {
		t.Fatal("a nil guard checks nothing")
	}
	if readFDLinks(filepath.Join(root, "missing")) != nil || readFDLinks("") != nil {
		t.Fatal("an unreadable descriptor directory yields nothing")
	}
}

// Finding 8: when the only staging space is RAM-backed, a snapshot above the
// cap falls back to the raw files with a recorded reason; a small one is
// still taken.
func TestPrepareVolumeCapsRAMBackedStaging(t *testing.T) {
	oldRAM, oldCap := stagingOnRAM, sqliteRAMStageCap
	stagingOnRAM = func(string) bool { return true }
	t.Cleanup(func() { stagingOnRAM, sqliteRAMStageCap = oldRAM, oldCap })

	fx := newSQLiteFixture(t)
	sqliteRAMStageCap = 1 << 30
	sq := newSQLiteItemSnapshots("app", t.TempDir())
	_, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: fx.root, Label: "/config"})
	release()
	if rep, _ := sq.report(); !rep.Captured || rep.Failed() {
		t.Fatalf("a small database still snapshots on RAM staging: %+v", rep)
	}

	sqliteRAMStageCap = 1024
	sq = newSQLiteItemSnapshots("app", t.TempDir())
	ctx, release := sq.prepareVolume(t.Context(), sqliteVolume{Root: fx.root, Label: "/config"})
	release()
	if _, ok := sqliteVolumeSetFrom(ctx).substitute(filepath.Join(fx.root, "config", "app.db")); ok {
		t.Fatal("a database over the RAM cap must be archived raw")
	}
	if rep, _ := sq.report(); !rep.Failed() || !strings.Contains(rep.Failure, "RAM-backed") {
		t.Fatalf("report = %+v", rep)
	}
}

// #799 hook: with Snapshot-and-Resume, the SQLite Online Backup reads the
// database from the snapshot, never from the restarted container's live tree.
func TestSnapshotResumeSQLiteCopyReadsFromTheSnapshot(t *testing.T) {
	setup := func(t *testing.T) *snapFixture {
		f := newSnapFixture(t)
		f.item.Settings[SettingSQLiteOnlineBackup] = true
		f.docker.inspectResp.Container.Mounts[0].RW = true
		snap := f.snaps.snapDirs[f.live]
		// The app shut down cleanly before the snapshot: SQLite checkpointed
		// and removed its -wal and -shm, and the snapshot is read-only.
		snapDB := newBankDB(t, filepath.Join(snap, "app.db"))
		commit(t, snapDB, 25, "snap")
		if err := snapDB.Close(); err != nil {
			t.Fatal(err)
		}
		assertNoSidecars(t, filepath.Join(snap, "app.db"))
		readOnlyDir(t, snap)
		liveDB := newBankDB(t, filepath.Join(f.live, "app.db"))
		commit(t, liveDB, 3, "live")
		return f
	}
	// R2-2: nothing is written into the snapshot, not even a -shm.
	untouched := func(t *testing.T, f *snapFixture) {
		t.Helper()
		assertNoSidecars(t, filepath.Join(f.snaps.snapDirs[f.live], "app.db"))
	}
	t.Run("classic", func(t *testing.T) {
		f := setup(t)
		dest := t.TempDir()
		res, err := f.h.Backup(t.Context(), f.item, dest, f.progress())
		if err != nil {
			t.Fatal(err)
		}
		entries := readArchive(t, filepath.Join(dest, volumeArchiveBase(f.live)))
		if _, ok := entries["app.db-wal"]; ok {
			t.Fatal("the snapshot's -wal must be replaced by the SQLite copy")
		}
		if _, rows := bankFromBytes(t, entries["app.db"]); rows != 25 {
			t.Fatalf("archived %d rows, want the snapshot's 25 (live has 3)", rows)
		}
		if rep := dumpReport790(t, res); !rep.Captured || rep.Failed() {
			t.Fatalf("report = %+v", rep)
		}
		untouched(t, f)
	})
	t.Run("chunked", func(t *testing.T) {
		f := setup(t)
		var reports []DatabaseDumpReport
		repo, _, cleanup := dedup.NewTestRepoForEngine(t)
		defer cleanup()
		ctx := WithDatabaseDumpReporter(t.Context(), func(r DatabaseDumpReport) { reports = append(reports, r) })
		ctx = WithDatabaseDumpStageDir(ctx, t.TempDir())
		id, err := f.h.BackupChunked(ctx, f.item, repo, nil, f.progress())
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.Flush(); err != nil {
			t.Fatal(err)
		}
		m, _ := repo.GetManifest(id)
		sub, err := repo.GetManifest(m.Files[containerVolPrefix+"/config"].Chunks[0])
		if err != nil {
			t.Fatal(err)
		}
		e := sub.Files["app.db"]
		if !e.SQLiteSnapshot {
			t.Fatal("the database must be stored as a SQLite copy")
		}
		if _, rows := bankFromBytes(t, manifestFileBytes(t, repo, e)); rows != 25 {
			t.Fatalf("stored %d rows, want the snapshot's 25", rows)
		}
		if len(reports) == 0 || reports[len(reports)-1].Failed() {
			t.Fatalf("reports = %+v", reports)
		}
		untouched(t, f)
	})
}

// readOnlyDir makes dir and its files read-only, as a btrfs/ZFS snapshot
// is, and restores them for cleanup.
func readOnlyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Chmod(filepath.Join(dir, e.Name()), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o555); err != nil { // #nosec G302 -- a test directory made read-only
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o750) // #nosec G302 -- restoring a test directory
		for _, e := range entries {
			_ = os.Chmod(filepath.Join(dir, e.Name()), 0o600)
		}
	})
}

// #799 hook: a container with SQLite Online Backup is never skipped as
// unchanged, like one with a Database Dump.
func TestUnchangedCheckNeverSkipsAContainerWithSQLiteOnlineBackup(t *testing.T) {
	if !liveCopyBeforeStop(map[string]any{SettingSQLiteOnlineBackup: true}) || liveCopyBeforeStop(map[string]any{SettingSQLiteOnlineBackup: false}) {
		t.Fatal("liveCopyBeforeStop must follow the SQLite Online Backup setting")
	}
	f := newSnapFixture(t)
	f.item.Settings["snapshot_resume"] = false
	f.item.Settings["changed_since"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.item.Settings[SettingSQLiteOnlineBackup] = true
	if _, err := f.h.Backup(t.Context(), f.item, t.TempDir(), f.progress()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.ev.list(), "stop") {
		t.Fatalf("a SQLite Online Backup container was skipped as unchanged: %v", f.ev.list())
	}
}

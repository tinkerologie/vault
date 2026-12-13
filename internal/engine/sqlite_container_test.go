package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"

	"github.com/tinkerologie/vault/internal/dedup"
)

// appContainer791 is a running application container (not a database server)
// with one writable bind mount.
func appContainer791(vol string, rw bool) containertypes.InspectResponse {
	return containertypes.InspectResponse{
		ID: "appid", Name: "/sonarr",
		Config: &containertypes.Config{Image: "lscr.io/linuxserver/sonarr:latest"},
		State:  &containertypes.State{Running: true, Status: containertypes.ContainerState("running")},
		Mounts: []containertypes.MountPoint{{Type: mounttypes.TypeBind, Source: vol, Destination: "/config", RW: rw}},
	}
}

func liveItem791(extra map[string]any) BackupItem {
	s := map[string]any{"appdata_only": false, "id": "appid", "no_stop": true}
	for k, v := range extra {
		s[k] = v
	}
	return BackupItem{Name: "sonarr", Settings: s}
}

func TestLiveContainerBackupArchivesSQLiteSnapshotByDefault(t *testing.T) {
	fx := newSQLiteFixture(t)
	f := backupFake458(appContainer791(fx.root, true))
	dest := t.TempDir()
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), liveItem791(nil), dest, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if f.stopCalled {
		t.Fatal("a Keep running container must not be stopped")
	}
	entries := readArchive(t, filepath.Join(dest, volumeArchiveBase(fx.root)))
	if _, ok := entries["config/app.db-wal"]; ok {
		t.Fatal("the live -wal was archived beside the snapshot")
	}
	if sum, rows := bankFromBytes(t, entries["config/app.db"]); sum != 1000 || rows != 25 {
		t.Fatalf("snapshot sum=%d rows=%d", sum, rows)
	}
	rep := dumpReport790(t, res)
	if !rep.Captured || rep.Failed() || rep.Meta.Kind != DatabaseSQLite || !rep.Meta.Validated {
		t.Fatalf("report = %+v", rep)
	}
	meta, ok, err := ReadDatabaseDumpMeta(dest)
	if err != nil || !ok || meta.Kind != DatabaseSQLite || meta.UncompressedBytes != rep.Meta.UncompressedBytes || !meta.Validated {
		t.Fatalf("database.meta.json = %+v, %v, %v", meta, ok, err)
	}
	if !backupFileNames790(res)[DatabaseDumpMetaFile] {
		t.Fatal("the metadata file must be registered for upload")
	}
	if names := backupFileNames790(res); names[DatabaseReplayMarker] {
		t.Fatal("a SQLite snapshot needs no replay marker")
	}
}

func TestLiveContainerBackupHonoursSQLiteOptOut(t *testing.T) {
	fx := newSQLiteFixture(t)
	f := backupFake458(appContainer791(fx.root, true))
	dest := t.TempDir()
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), liveItem791(map[string]any{SettingSQLiteOnlineBackup: false}), dest, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := DatabaseDumpReportFrom(res); ok {
		t.Fatal("opted-out item produced a SQLite report")
	}
	if _, ok := readArchive(t, filepath.Join(dest, volumeArchiveBase(fx.root)))["config/app.db-wal"]; !ok {
		t.Fatal("opted out: the raw files are archived as before")
	}
}

func TestContainerBackupSkipsReadOnlyMounts(t *testing.T) {
	fx := newSQLiteFixture(t)
	f := backupFake458(appContainer791(fx.root, false))
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), liveItem791(nil), t.TempDir(), noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := DatabaseDumpReportFrom(res); ok {
		t.Fatal("a read-only mount must not be snapshotted")
	}
}

func TestStoppedContainerBackupSQLiteOptIn(t *testing.T) {
	fx := newSQLiteFixture(t)
	f := backupFake458(appContainer791(fx.root, true))
	dest := t.TempDir()
	item := liveItem791(map[string]any{SettingSQLiteOnlineBackup: true})
	delete(item.Settings, "no_stop")
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, dest, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if !f.stopCalled {
		t.Fatal("the container must be stopped as usual")
	}
	if rep := dumpReport790(t, res); !rep.Captured || rep.Failed() {
		t.Fatalf("report = %+v", rep)
	}
	// Without the opt-in a stopped container keeps its raw files.
	f2 := backupFake458(appContainer791(fx.root, true))
	delete(item.Settings, SettingSQLiteOnlineBackup)
	res, err = (&ContainerHandler{cli: f2}).Backup(t.Context(), item, t.TempDir(), noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := DatabaseDumpReportFrom(res); ok {
		t.Fatal("stopped containers are not snapshotted by default")
	}
}

func TestLiveContainerCorruptSQLiteIsPartial(t *testing.T) {
	vol := t.TempDir()
	corruptDB(t, filepath.Join(vol, "library.db"))
	f := backupFake458(appContainer791(vol, true))
	dest := t.TempDir()
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), liveItem791(nil), dest, noopProgress)
	if err != nil {
		t.Fatalf("must fail soft: %v", err)
	}
	rep := dumpReport790(t, res)
	if !rep.Failed() || rep.Captured || !strings.Contains(rep.Failure, "/config/library.db") {
		t.Fatalf("report = %+v", rep)
	}
	if _, ok := readArchive(t, filepath.Join(dest, volumeArchiveBase(vol)))["library.db"]; !ok {
		t.Fatal("the raw database must still be archived")
	}
	if _, ok, _ := ReadDatabaseDumpMeta(dest); ok {
		t.Fatal("no metadata for a set that captured nothing")
	}
}

// A database container that also keeps SQLite files reports one merged
// outcome: the exec dump's kind and size, plus the SQLite failure.
func TestDatabaseContainerMergesSQLiteOutcome(t *testing.T) {
	vol := t.TempDir()
	corruptDB(t, filepath.Join(vol, "extra.db"))
	c := dbContainer458(true, false, containertypes.MountPoint{Type: mounttypes.TypeBind, Source: vol, Destination: "/var/lib/postgresql/data", RW: true})
	f := backupFake458(c)
	installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	dest := t.TempDir()
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, dest, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	rep := dumpReport790(t, res)
	if rep.Meta.Kind != DatabasePostgres || !rep.Captured || !rep.Failed() || !strings.Contains(rep.Failure, "extra.db") {
		t.Fatalf("report = %+v", rep)
	}
	meta, ok, err := ReadDatabaseDumpMeta(dest)
	if err != nil || !ok || meta.Kind != DatabasePostgres {
		t.Fatalf("the exec dump keeps its metadata: %+v %v %v", meta, ok, err)
	}
}

func TestLiveContainerChunkedBackupSubstitutesSnapshot(t *testing.T) {
	fx := newSQLiteFixture(t)
	f := backupFake458(appContainer791(fx.root, true))
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpReporter(context.Background(), func(r DatabaseDumpReport) { reports = append(reports, r) })
	ctx = WithDatabaseDumpStageDir(ctx, t.TempDir())
	id, err := (&ContainerHandler{cli: f}).BackupChunked(ctx, liveItem791(nil), repo, nil, noopProgress)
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
	meta, ok, err := DatabaseDumpMetaFromManifest(repo, m)
	if err != nil || !ok || meta.Kind != DatabaseSQLite || !meta.Validated {
		t.Fatalf("__dbdump_meta__ = %+v, %v, %v", meta, ok, err)
	}
	vol, ok := m.Files[containerVolPrefix+"/config"]
	if !ok || len(vol.Chunks) == 0 {
		t.Fatalf("volume entry missing: %+v", m.Files)
	}
	sub, err := repo.GetManifest(vol.Chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sub.Files["config/app.db-wal"]; ok {
		t.Fatal("the -wal was chunked beside the snapshot")
	}
	if sum, rows := bankFromBytes(t, manifestFileBytes(t, repo, sub.Files["config/app.db"])); sum != 1000 || rows != 25 {
		t.Fatalf("snapshot sum=%d rows=%d", sum, rows)
	}
	if len(reports) != 1 || !reports[0].Captured || reports[0].Meta.Kind != DatabaseSQLite {
		t.Fatalf("reports = %+v", reports)
	}
}

func TestDatabaseContainerChunkedMergesSQLiteOutcome(t *testing.T) {
	vol := t.TempDir()
	corruptDB(t, filepath.Join(vol, "extra.db"))
	c := dbContainer458(true, false, containertypes.MountPoint{Type: mounttypes.TypeBind, Source: vol, Destination: "/var/lib/postgresql/data", RW: true})
	f := backupFake458(c)
	installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpReporter(context.Background(), func(r DatabaseDumpReport) { reports = append(reports, r) })
	ctx = WithDatabaseDumpStageDir(ctx, t.TempDir())
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	if _, err := (&ContainerHandler{cli: f}).BackupChunked(ctx, item, repo, nil, noopProgress); err != nil {
		t.Fatal(err)
	}
	last := reports[len(reports)-1]
	if last.Meta.Kind != DatabasePostgres || !last.Captured || !last.Failed() || !strings.Contains(last.Failure, "extra.db") {
		t.Fatalf("last report = %+v", last)
	}
}

func manifestFileBytes(t *testing.T, repo *dedup.Repo, e dedup.ManifestEntry) []byte {
	t.Helper()
	var out []byte
	for _, c := range e.Chunks {
		b, err := repo.Get(c)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	return out
}

func TestFinishSQLiteMetadataWriteFailureFailsTheItem(t *testing.T) {
	captured := func() *sqliteItemSnapshots {
		sq := newSQLiteItemSnapshots("app", "")
		sq.attempted, sq.bytes = 1, 4096
		sq.records = []SQLiteSnapshotRecord{{Volume: "/config", Path: "app.db", Bytes: 4096, Check: SQLiteIntegrityCheck}}
		return sq
	}
	res := &BackupResult{}
	if err := finishClassicSQLite(context.Background(), captured(), res, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a metadata write failure must fail the item")
	}
	repo := newChunkTestRepo(t)
	m := &dedup.Manifest{Files: map[string]dedup.ManifestEntry{}}
	if err := finishChunkedSQLite(context.Background(), nil, nil, repo, m); err != nil {
		t.Fatalf("nothing to finish: %v", err)
	}
}

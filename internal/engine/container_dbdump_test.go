package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/storage"
)

const pgDumpOutput790 = "-- PostgreSQL database cluster dump\nCREATE TABLE t();\n"

func dbVolume790(t *testing.T) containertypes.MountPoint {
	t.Helper()
	vol := t.TempDir()
	writeFile458(t, filepath.Join(vol, "PG_VERSION"), "16")
	return containertypes.MountPoint{Type: mounttypes.TypeBind, Source: vol, Destination: "/var/lib/postgresql/data"}
}

func backupFileNames790(res *BackupResult) map[string]bool {
	names := map[string]bool{}
	for _, f := range res.Files {
		names[f.Name] = true
	}
	return names
}

func hasVolumeArchive790(names map[string]bool) bool {
	for n := range names {
		if strings.HasPrefix(n, "volume_") {
			return true
		}
	}
	return false
}

func dumpReport790(t *testing.T, res *BackupResult) DatabaseDumpReport {
	t.Helper()
	rep, ok := DatabaseDumpReportFrom(res)
	if !ok {
		t.Fatalf("result carries no database dump report (meta %v)", res.Meta)
	}
	return rep
}

// A classic Backup of a live database container writes the companion
// database.meta.json beside the dump and reports what it captured.
func TestClassicBackupWritesDatabaseDumpMeta(t *testing.T) {
	t.Parallel()

	f := backupFake458(dbContainer458(true, false, dbVolume790(t)))
	installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	dest := t.TempDir()
	item := BackupItem{Name: "db", Compression: CompressionZstd, Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, dest, noopProgress)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if names := backupFileNames790(res); !names[DatabaseDumpMetaFile] || !names[DatabaseDumpFile+".zst"] {
		t.Fatalf("files = %v, want the dump and %s", names, DatabaseDumpMetaFile)
	}

	meta, ok, err := ReadDatabaseDumpMeta(dest)
	if err != nil || !ok {
		t.Fatalf("ReadDatabaseDumpMeta = %+v, %v, %v", meta, ok, err)
	}
	want := DatabaseDumpMeta{Kind: DatabasePostgres, UncompressedBytes: int64(len(pgDumpOutput790)), Validated: true}
	if meta != want {
		t.Errorf("meta = %+v, want %+v", meta, want)
	}

	// The on-disk shape is the cross-lane contract: exactly these four keys.
	raw := readFile458(t, filepath.Join(dest, DatabaseDumpMetaFile))
	var keys map[string]any
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kind", "uncompressed_bytes", "validated", "oplog"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("%s missing key %q: %s", DatabaseDumpMetaFile, k, raw)
		}
	}

	rep := dumpReport790(t, res)
	if !rep.Captured || rep.Failure != "" || rep.Meta != want {
		t.Errorf("report = %+v", rep)
	}
}

// Every dump failure fails soft on the classic path: the volume is still
// archived, nothing claims a dump exists, and the report names the failure.
func TestClassicBackupDumpFailureFailsSoft(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		running     bool
		restarting  bool
		script      execScript
		wantFailure string
	}{
		{name: "stopped container", wantFailure: "a dump needs the server running"},
		{name: "crash-looping container", running: true, restarting: true, wantFailure: "it may be in a crash loop"},
		{name: "dump command fails", running: true, script: execScript{exitCode: 1}, wantFailure: "dumping postgres database for db"},
		{name: "empty dump", running: true, script: execScript{}, wantFailure: "the dump was empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := backupFake458(dbContainer458(tt.running, tt.restarting, dbVolume790(t)))
			installExec(f, tt.script)
			dest := t.TempDir()
			item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, dest, noopProgress)
			if err != nil {
				t.Fatalf("Backup must fail soft, got %v", err)
			}
			names := backupFileNames790(res)
			if names[DatabaseDumpFile] || names[DatabaseDumpMetaFile] || names[DatabaseReplayMarker] {
				t.Errorf("files = %v: a failed dump must leave no dump, metadata or replay marker", names)
			}
			if !hasVolumeArchive790(names) {
				t.Errorf("files = %v: the volume must still be archived", names)
			}
			rep := dumpReport790(t, res)
			if rep.Captured || !strings.Contains(rep.Failure, tt.wantFailure) {
				t.Errorf("report = %+v, want failure containing %q", rep, tt.wantFailure)
			}
		})
	}
}

// A container without database_dump reports nothing: no report, no metadata.
func TestClassicBackupWithoutDumpHasNoReport(t *testing.T) {
	t.Parallel()

	f := backupFake458(dbContainer458(true, false, dbVolume790(t)))
	dest := t.TempDir()
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "no_stop": true}}
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, dest, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := DatabaseDumpReportFrom(res); ok {
		t.Error("no dump was requested, yet a report was attached")
	}
	if _, ok, _ := ReadDatabaseDumpMeta(dest); ok {
		t.Error("metadata written without a dump")
	}
}

// The chunked path stores the metadata under __dbdump_meta__ and reports the
// outcome through the context reporter, since BackupChunked returns only an ID.
func TestChunkedBackupWritesDatabaseDumpMeta(t *testing.T) {
	t.Parallel()

	f := backupFake458(dbContainer458(true, false, dbVolume790(t)))
	installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpReporter(t.Context(), func(r DatabaseDumpReport) { reports = append(reports, r) })
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	id, err := (&ContainerHandler{cli: f}).BackupChunked(ctx, item, repo, nil, noopProgress)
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
	if !IsSyntheticContainerKey(ContainerDBDumpMetaKey) {
		t.Error("the metadata key must never surface in a file picker")
	}
	meta, ok, err := DatabaseDumpMetaFromManifest(repo, m)
	want := DatabaseDumpMeta{Kind: DatabasePostgres, UncompressedBytes: int64(len(pgDumpOutput790)), Validated: true}
	if err != nil || !ok || meta != want {
		t.Fatalf("manifest meta = %+v, %v, %v; want %+v", meta, ok, err, want)
	}
	if len(reports) != 1 || !reports[0].Captured || reports[0].Meta != want || reports[0].ItemName != "db" {
		t.Errorf("reports = %+v", reports)
	}

	// Restore materialises the metadata beside the dump, so classic and
	// deduplicated Restore Points look the same to a reader.
	dir, cleanup, err := writeChunkedRestoreSidecars("", repo, m)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if got, ok, err := ReadDatabaseDumpMeta(dir); err != nil || !ok || got != want {
		t.Errorf("sidecar meta = %+v, %v, %v", got, ok, err)
	}
}

func TestChunkedBackupDumpFailureFailsSoft(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		running     bool
		script      execScript
		wantFailure string
	}{
		{name: "stopped container", wantFailure: "a dump needs the server running"},
		{name: "exec fails", running: true, script: execScript{createErr: errFake458}, wantFailure: "creating exec"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := backupFake458(dbContainer458(tt.running, false, dbVolume790(t)))
			installExec(f, tt.script)
			repo := newChunkTestRepo(t)
			var reports []DatabaseDumpReport
			ctx := WithDatabaseDumpReporter(t.Context(), func(r DatabaseDumpReport) { reports = append(reports, r) })
			item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
			id, err := (&ContainerHandler{cli: f}).BackupChunked(ctx, item, repo, nil, noopProgress)
			if err != nil {
				t.Fatalf("BackupChunked must fail soft, got %v", err)
			}
			if err := repo.Flush(); err != nil {
				t.Fatal(err)
			}
			m, err := repo.GetManifest(id)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{ContainerDBDumpKey, ContainerDBDumpMetaKey, ContainerDBReplayKey} {
				if _, ok := m.Files[k]; ok {
					t.Errorf("manifest has %s after a failed dump", k)
				}
			}
			if _, ok := m.Files[containerVolPrefix+"/var/lib/postgresql/data"]; !ok {
				t.Errorf("volume not archived: keys %v", manifestKeys(m))
			}
			if len(reports) != 1 || reports[0].Captured || !strings.Contains(reports[0].Failure, tt.wantFailure) {
				t.Errorf("reports = %+v, want one failure containing %q", reports, tt.wantFailure)
			}
		})
	}
}

// Restore Points written before the metadata existed stay fully readable:
// absence is reported as "not present", never as an error.
func TestLegacyRestorePointWithoutDumpMeta(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile458(t, filepath.Join(dir, DatabaseDumpFile+".gz"), "legacy")
	if _, ok, err := ReadDatabaseDumpMeta(dir); ok || err != nil {
		t.Errorf("legacy classic dir: ok=%v err=%v", ok, err)
	}

	repo := newChunkTestRepo(t)
	m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{ContainerDBDumpKey: {Size: 1}}}
	if _, ok, err := DatabaseDumpMetaFromManifest(repo, m); ok || err != nil {
		t.Errorf("legacy manifest: ok=%v err=%v", ok, err)
	}
}

// Malformed or oversized metadata is an error rather than a silent zero value,
// so a Restore Drill never trusts a record it could not parse.
func TestReadDatabaseDumpMetaRejectsBadInput(t *testing.T) {
	t.Parallel()

	bad := t.TempDir()
	writeFile458(t, filepath.Join(bad, DatabaseDumpMetaFile), "{not json")
	if _, _, err := ReadDatabaseDumpMeta(bad); err == nil {
		t.Error("malformed metadata accepted")
	}

	huge := t.TempDir()
	writeFile458(t, filepath.Join(huge, DatabaseDumpMetaFile), `{"kind":"`+strings.Repeat("a", maxDatabaseDumpMetaBytes)+`"}`)
	if _, _, err := ReadDatabaseDumpMeta(huge); err == nil {
		t.Error("oversized metadata accepted")
	}

	unknown := t.TempDir()
	writeFile458(t, filepath.Join(unknown, DatabaseDumpMetaFile), `{"kind":"postgres","uncompressed_bytes":-1}`)
	if _, _, err := ReadDatabaseDumpMeta(unknown); err == nil {
		t.Error("negative size accepted")
	}
}

// The pre-stop hook can run ahead of the handler (Milestone 3's
// stop-everything pipeline): the handler then consumes the captured dump
// instead of exec'ing into a container that is now stopped.
func TestPreStopDumpIsConsumedByBackup(t *testing.T) {
	t.Parallel()

	c := dbContainer458(true, false, dbVolume790(t))
	f := backupFake458(c)
	rec := installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	h := &ContainerHandler{cli: f}

	dump := h.PreStopDatabaseDump(t.Context(), LiveDumpRequest{
		ContainerID: "dbid", ItemName: "db", Image: c.Config.Image, Env: c.Config.Env,
		Running: true, Status: "running", StageDir: t.TempDir(),
	})
	if dump == nil || !dump.Report.Captured {
		t.Fatalf("pre-stop dump = %+v", dump)
	}
	defer dump.Cleanup()

	// The container is now stopped, as the pipeline would leave it.
	stopped := dbContainer458(false, false, c.Mounts...)
	f.inspectResp.Container = stopped
	ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": dump})
	dest := t.TempDir()
	item := BackupItem{Name: "db", Compression: CompressionGzip, Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	res, err := h.Backup(ctx, item, dest, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	if rec.createCount() != 1 {
		t.Errorf("dump execs = %d, want only the pre-stop one", rec.createCount())
	}
	names := backupFileNames790(res)
	if !names[DatabaseDumpFile+".gz"] || !names[DatabaseDumpMetaFile] {
		t.Errorf("files = %v", names)
	}
	if rep := dumpReport790(t, res); !rep.Captured {
		t.Errorf("report = %+v", rep)
	}
}

// A failed pre-stop dump is carried through as the item's report, and the
// handler does not retry against the stopped container.
func TestPreStopDumpFailureIsReported(t *testing.T) {
	t.Parallel()

	c := dbContainer458(true, false, dbVolume790(t))
	f := backupFake458(c)
	installExec(f, execScript{exitCode: 2})
	h := &ContainerHandler{cli: f}
	dump := h.PreStopDatabaseDump(t.Context(), LiveDumpRequest{
		ContainerID: "dbid", ItemName: "db", Image: c.Config.Image, Env: c.Config.Env, Running: true,
	})
	defer dump.Cleanup()
	if dump.Report.Captured || dump.Report.Failure == "" {
		t.Fatalf("report = %+v", dump.Report)
	}

	f.inspectResp.Container = dbContainer458(false, false, c.Mounts...)
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpReporter(WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": dump}),
		func(r DatabaseDumpReport) { reports = append(reports, r) })
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	if _, err := h.BackupChunked(ctx, item, repo, nil, noopProgress); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Failure != dump.Report.Failure {
		t.Errorf("reports = %+v, want the pre-stop failure", reports)
	}
}

// A non-database container yields no hook result at all.
func TestPreStopDumpSkipsNonDatabase(t *testing.T) {
	t.Parallel()

	h := &ContainerHandler{cli: &fakeDocker458{}}
	if d := h.PreStopDatabaseDump(t.Context(), LiveDumpRequest{ItemName: "web", Image: "nginx", Running: true}); d != nil {
		t.Errorf("dump = %+v, want nil", d)
	}
	var nilDump *LiveDatabaseDump
	nilDump.Cleanup() // must be safe
}

type fakeMetaRepo790 struct {
	body []byte
	err  error
}

func (f fakeMetaRepo790) Get(dedup.ID) ([]byte, error)                 { return f.body, f.err }
func (f fakeMetaRepo790) GetManifest(dedup.ID) (dedup.Manifest, error) { return dedup.Manifest{}, nil }

func TestDatabaseDumpMetaFromManifestErrors(t *testing.T) {
	t.Parallel()

	one := map[string]dedup.ManifestEntry{ContainerDBDumpMetaKey: {Size: 10, Chunks: []dedup.ID{{1}}}}
	if _, _, err := DatabaseDumpMetaFromManifest(fakeMetaRepo790{err: errFake458}, dedup.Manifest{Files: one}); err == nil {
		t.Error("chunk read error swallowed")
	}
	if _, _, err := DatabaseDumpMetaFromManifest(fakeMetaRepo790{body: []byte("nope")}, dedup.Manifest{Files: one}); err == nil {
		t.Error("malformed chunk accepted")
	}
	big := map[string]dedup.ManifestEntry{ContainerDBDumpMetaKey: {Size: maxDatabaseDumpMetaBytes + 1, Chunks: []dedup.ID{{1}}}}
	if _, _, err := DatabaseDumpMetaFromManifest(fakeMetaRepo790{}, dedup.Manifest{Files: big}); err == nil {
		t.Error("oversized entry accepted")
	}
}

func TestWriteDatabaseDumpMetaErrors(t *testing.T) {
	t.Parallel()

	if err := WriteDatabaseDumpMeta(t.TempDir(), DatabaseDumpMeta{}); err == nil {
		t.Error("metadata without a kind accepted")
	}
	if err := WriteDatabaseDumpMeta(filepath.Join(t.TempDir(), "missing"), DatabaseDumpMeta{Kind: DatabaseMySQL}); err == nil {
		t.Error("write into a missing directory succeeded")
	}
	// A directory in the way of the metadata file is an open error, not "absent".
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, DatabaseDumpMetaFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadDatabaseDumpMeta(dir); ok || err == nil {
		t.Errorf("read of a directory: ok=%v err=%v", ok, err)
	}
}

func capturedDump790(t *testing.T, path string) *LiveDatabaseDump {
	t.Helper()
	return &LiveDatabaseDump{
		Artifact: DatabaseDumpFile, Path: path,
		Report: DatabaseDumpReport{ItemName: "db", Captured: true, Meta: DatabaseDumpMeta{Kind: DatabasePostgres, UncompressedBytes: 3, Validated: true}},
	}
}

// A staged dump that cannot be read back is a capture failure (soft), and a
// consumed staged dump is removed at once rather than at the end of the run.
func TestCapturedDumpCaptureFailuresFailSoft(t *testing.T) {
	t.Parallel()

	h := &ContainerHandler{cli: &fakeDocker458{}}
	req := LiveDumpRequest{ItemName: "db", Running: true}

	t.Run("staged dump missing (classic)", func(t *testing.T) {
		t.Parallel()
		ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": capturedDump790(t, filepath.Join(t.TempDir(), "gone"))})
		files, rep, err := h.classicDatabaseDump(ctx, req, t.TempDir(), "")
		if err != nil || len(files) != 0 || rep == nil || rep.Captured || !strings.Contains(rep.Failure, "opening staged database dump") {
			t.Errorf("files=%v rep=%+v err=%v", files, rep, err)
		}
	})
	t.Run("staged dump missing (chunked)", func(t *testing.T) {
		t.Parallel()
		repo := newChunkTestRepo(t)
		m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{}}
		ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": capturedDump790(t, filepath.Join(t.TempDir(), "gone"))})
		rep, err := h.chunkedDatabaseDump(ctx, req, repo, &m)
		if err != nil || rep == nil || rep.Captured || !strings.Contains(rep.Failure, "opening staged database dump") || len(m.Files) != 0 {
			t.Errorf("rep=%+v err=%v files=%v", rep, err, m.Files)
		}
	})
	t.Run("staging directory missing (hook)", func(t *testing.T) {
		t.Parallel()
		d := h.PreStopDatabaseDump(t.Context(), LiveDumpRequest{
			ItemName: "db", Image: "postgres", Env: pgEnv458, Running: true, StageDir: filepath.Join(t.TempDir(), "missing"),
		})
		if d == nil || d.Report.Captured || !strings.Contains(d.Report.Failure, "creating database dump temp file") {
			t.Errorf("dump = %+v", d)
		}
	})
	t.Run("non-database container with database_dump (chunked)", func(t *testing.T) {
		t.Parallel()
		m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{}}
		if rep, err := h.chunkedDatabaseDump(t.Context(), LiveDumpRequest{ItemName: "web", Image: "nginx", Running: true}, newChunkTestRepo(t), &m); rep != nil || err != nil {
			t.Errorf("rep = %+v, err = %v", rep, err)
		}
	})
	t.Run("consumed staged dump is removed (classic and chunked)", func(t *testing.T) {
		t.Parallel()
		for _, chunked := range []bool{false, true} {
			staged := filepath.Join(t.TempDir(), StagedDumpPrefix+"x")
			writeFile458(t, staged, "abc")
			dump := capturedDump790(t, staged)
			ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": dump})
			var err error
			if chunked {
				m := dedup.Manifest{Files: map[string]dedup.ManifestEntry{}}
				_, err = h.chunkedDatabaseDump(ctx, req, newChunkTestRepo(t), &m)
			} else {
				_, _, err = h.classicDatabaseDump(ctx, req, t.TempDir(), CompressionZstd)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, statErr := os.Stat(staged); !os.IsNotExist(statErr) || dump.Path != "" {
				t.Errorf("chunked=%v: staged dump still present after it was stored", chunked)
			}
		}
	})
}

// Failing to write the dump into the Restore Point is not a dump problem: the
// item fails, as any other destination write failure does.
func TestDumpDestinationWriteFailuresFailTheItem(t *testing.T) {
	t.Parallel()

	h := &ContainerHandler{cli: &fakeDocker458{}}
	req := LiveDumpRequest{ItemName: "db", Running: true}

	t.Run("destination missing (classic, pre-stop dump)", func(t *testing.T) {
		t.Parallel()
		staged := filepath.Join(t.TempDir(), "dump")
		writeFile458(t, staged, "abc")
		ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": capturedDump790(t, staged)})
		if _, _, err := h.classicDatabaseDump(ctx, req, filepath.Join(t.TempDir(), "missing"), CompressionGzip); err == nil ||
			!strings.Contains(err.Error(), "creating database dump file") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("metadata not writable (classic)", func(t *testing.T) {
		t.Parallel()
		staged := filepath.Join(t.TempDir(), "dump")
		writeFile458(t, staged, "abc")
		dest := t.TempDir()
		if err := os.Mkdir(filepath.Join(dest, DatabaseDumpMetaFile), 0o750); err != nil {
			t.Fatal(err)
		}
		ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": capturedDump790(t, staged)})
		_, _, err := h.classicDatabaseDump(ctx, req, dest, "")
		if err == nil || !strings.Contains(err.Error(), "writing database dump metadata") {
			t.Errorf("err = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dest, DatabaseDumpFile)); !os.IsNotExist(statErr) {
			t.Error("dump left behind without its metadata")
		}
	})
	t.Run("destination missing (classic, live dump)", func(t *testing.T) {
		t.Parallel()
		f := backupFake458(dbContainer458(true, false))
		installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
		_, _, err := (&ContainerHandler{cli: f}).classicDatabaseDump(t.Context(),
			LiveDumpRequest{ContainerID: "dbid", ItemName: "db", Image: "postgres", Env: pgEnv458, Running: true},
			filepath.Join(t.TempDir(), "missing"), "")
		if err == nil || !strings.Contains(err.Error(), "creating database dump file") {
			t.Errorf("err = %v", err)
		}
	})
}

// newClosableChunkTestRepo is newChunkTestRepo with the database exposed, so
// a test can break pack registration.
func newClosableChunkTestRepo(t *testing.T) (*dedup.Repo, *db.DB) {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repoDir := t.TempDir()
	adapter, err := storage.NewAdapter("local", `{"path":"`+repoDir+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.CloseAdapter(adapter) })
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name: "closable", Type: "local", Config: `{"path":"` + repoDir + `"}`, DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := dedup.InitRepo(database, adapter, destID, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return repo, database
}

// The repository reports a failed pack registration through the next Put,
// once. When that Put is the dump's, the error must fail the item: the
// manifest would otherwise reference chunks the index never registered.
func TestChunkedDumpRepositoryErrorFailsTheItem(t *testing.T) {
	t.Parallel()

	// More than one pack of incompressible data, so chunking the dump flushes
	// a pack mid-dump.
	big := make([]byte, dedup.PackTargetSize+(2<<20))
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(t.TempDir(), StagedDumpPrefix+"big")
	if err := os.WriteFile(staged, big, 0o600); err != nil {
		t.Fatal(err)
	}

	f := backupFake458(dbContainer458(false, false, dbVolume790(t)))
	repo, database := newClosableChunkTestRepo(t)
	// Pack upload still works (local adapter), but registering it in SQLite
	// fails — the deferred error path of Repo.Put.
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := WithPreStopDatabaseDumps(t.Context(), map[string]*LiveDatabaseDump{"db": capturedDump790(t, staged)})
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	_, err := (&ContainerHandler{cli: f}).BackupChunked(ctx, item, repo, nil, noopProgress)
	if err == nil || !strings.Contains(err.Error(), "storing database dump for db") {
		t.Fatalf("err = %v, want the repository error to fail the item", err)
	}
}

// Dumps staged without an explicit StageDir go to the directory the context
// names, and a startup sweep removes leftovers of a crashed run.
func TestDumpStagingDirectoryAndSweep(t *testing.T) {
	t.Parallel()

	c := dbContainer458(true, false)
	f := backupFake458(c)
	installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	stage := t.TempDir()
	ctx := WithDatabaseDumpStageDir(t.Context(), stage)
	d := (&ContainerHandler{cli: f}).PreStopDatabaseDump(ctx, LiveDumpRequest{
		ContainerID: "dbid", ItemName: "db", Image: c.Config.Image, Env: c.Config.Env, Running: true,
	})
	if d == nil || !d.Report.Captured || filepath.Dir(d.Path) != stage || !strings.HasPrefix(filepath.Base(d.Path), StagedDumpPrefix) {
		t.Fatalf("dump = %+v, want it staged in %s", d, stage)
	}

	// A second, unrelated file survives the sweep.
	writeFile458(t, filepath.Join(stage, "keep.txt"), "k")
	if err := os.Mkdir(filepath.Join(stage, StagedDumpPrefix+"dir"), 0o750); err != nil {
		t.Fatal(err)
	}
	if n := CleanupStaleDatabaseDumps(stage); n != 2 {
		t.Errorf("removed %d, want 2", n)
	}
	if _, err := os.Stat(filepath.Join(stage, "keep.txt")); err != nil {
		t.Error("sweep removed an unrelated file")
	}
	if n := CleanupStaleDatabaseDumps(filepath.Join(stage, "missing")); n != 0 {
		t.Errorf("missing dir: removed %d", n)
	}
}

// The orchestrator entry point resolves the container itself, by stale ID
// or name, and reports an inspect failure instead of dropping the dump.
func TestPreStopDatabaseDumpFor(t *testing.T) {
	t.Parallel()

	c := dbContainer458(true, false)
	f := backupFake458(c)
	f.containerInspect = func(_ context.Context, id string) (client.ContainerInspectResult, error) {
		if id == "stale" {
			return client.ContainerInspectResult{}, errInspectMissing
		}
		return client.ContainerInspectResult{Container: c}, nil
	}
	rec := installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	var progress []string
	d := (&ContainerHandler{cli: f}).PreStopDatabaseDumpFor(t.Context(), "stale", "db", t.TempDir(),
		func(_ string, pct int, msg string) { progress = append(progress, fmt.Sprintf("%d %s", pct, msg)) })
	if d == nil || !d.Report.Captured || rec.lastCreate().Env == nil {
		t.Fatalf("dump = %+v", d)
	}
	// A milestone when the dump starts, and a byte heartbeat while it streams.
	joined := strings.Join(progress, "|")
	if !strings.Contains(joined, "70 dumping postgres database") || !strings.Contains(joined, "-1 dumping postgres database (") {
		t.Errorf("progress = %v", progress)
	}
	d.Cleanup()

	missing := &fakeDocker458{}
	missing.inspectErr = errInspectMissing
	d = (&ContainerHandler{cli: missing}).PreStopDatabaseDumpFor(t.Context(), "x", "db", "", nil)
	if d == nil || d.Report.Captured || !strings.Contains(d.Report.Failure, "inspecting container") {
		t.Errorf("dump = %+v", d)
	}
}

// A Restore Point written before the metadata contract (no __dbdump_meta__)
// still restores through the real chunked restore path: the isolated drill
// extracts and preserves the dump, and simply finds no metadata beside it.
func TestLegacyChunkedRestorePointRestoresWithoutMeta(t *testing.T) {
	t.Parallel()

	f := backupFake458(dbContainer458(true, false, dbVolume790(t)))
	installExec(f, execScript{output: muxFrame(1, pgDumpOutput790)})
	repo := newChunkTestRepo(t)
	h := &ContainerHandler{cli: f}
	item := BackupItem{Name: "db", Settings: map[string]any{"appdata_only": false, "id": "dbid", "database_dump": true, "no_stop": true}}
	id, err := h.BackupChunked(t.Context(), item, repo, nil, noopProgress)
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
	delete(m.Files, ContainerDBDumpMetaKey)
	legacyID, err := repo.PutManifest("db", m)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	var progress []string
	ctx := WithIsolatedDrill(sameServerRestore(t))
	if err := h.RestoreChunked(ctx, BackupItem{Name: "db", Settings: map[string]any{}}, repo, legacyID, dest,
		func(_ string, _ int, msg string) { progress = append(progress, msg) }); err != nil {
		t.Fatalf("legacy restore: %v", err)
	}
	if !strings.Contains(strings.Join(progress, "|"), "database dump saved to") {
		t.Errorf("the legacy dump was not preserved; progress = %v", progress)
	}
	var found bool
	_ = filepath.WalkDir(dest, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.Name() == DatabaseDumpMetaFile {
			t.Errorf("metadata invented for a legacy Restore Point: %s", p)
		}
		if d != nil && !d.IsDir() && strings.Contains(d.Name(), "database") {
			found = true
		}
		return nil
	})
	if !found {
		t.Error("no database dump in the drill destination")
	}
}

func TestDestinationErrorUnwraps(t *testing.T) {
	t.Parallel()
	err := destinationError{os.ErrPermission}
	if !errors.Is(err, os.ErrPermission) || err.Error() != os.ErrPermission.Error() {
		t.Errorf("destinationError = %v", err)
	}
}

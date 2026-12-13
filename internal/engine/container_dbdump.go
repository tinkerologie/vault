package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

// Database Dump contract (#790).
//
// Every Database Dump carries a companion metadata record so that later
// readers — restore, Restore Drills, the anomaly detector — can tell what was
// dumped without sniffing the artefact:
//
//	classic Restore Point:      <item>/database.meta.json beside database.sql[.gz|.zst]
//	Deduplicated Destination:   __dbdump_meta__ manifest entry beside __dbdump__
//
// A Restore Point written before this contract has a dump and no metadata. That
// is "no metadata", never an error: readers fall back to what they did before.
const (
	// DatabaseDumpMetaFile is the classic companion metadata file name.
	DatabaseDumpMetaFile = "database.meta.json"
	// ContainerDBDumpMetaKey is the dedup manifest key holding the same JSON.
	ContainerDBDumpMetaKey = "__dbdump_meta__"
	// MetaDatabaseDump is the BackupResult.Meta key carrying a
	// DatabaseDumpReport for an item that requested a Database Dump.
	MetaDatabaseDump = "database_dump"

	// maxDatabaseDumpMetaBytes bounds how much of a metadata record is read.
	// The record is four small fields; anything near this size is not one.
	maxDatabaseDumpMetaBytes = 64 << 10
)

// DatabaseDumpMeta is the companion metadata written beside every Database
// Dump. The JSON field names are a persisted contract shared with Restore
// Drills: add fields, never rename them.
type DatabaseDumpMeta struct {
	// Kind is the database engine that produced the dump.
	Kind DatabaseKind `json:"kind"`
	// UncompressedBytes is the size of the dump as the engine produced it,
	// before Vault compressed or chunked it. Summed when one item holds
	// several dumps (for example several SQLite databases).
	UncompressedBytes int64 `json:"uncompressed_bytes"`
	// Validated records that the dump passed the engine's checks: a clean
	// exit and non-empty output for every engine, plus any engine-specific
	// structural check (integrity_check, BSON, RDB magic) where one exists.
	Validated bool `json:"validated"`
	// Oplog records that a MongoDB dump captured the oplog, so replay must
	// pass --oplogReplay. Always false for other engines.
	Oplog bool `json:"oplog"`
}

func (m DatabaseDumpMeta) validate() error {
	if m.Kind == DatabaseNone {
		return errors.New("database dump metadata names no database kind")
	}
	if m.UncompressedBytes < 0 {
		return fmt.Errorf("database dump metadata has a negative size (%d)", m.UncompressedBytes)
	}
	return nil
}

// encode renders the record. Marshalling four scalar fields cannot fail.
func (m DatabaseDumpMeta) encode() []byte {
	body, _ := json.Marshal(m)
	return body
}

func decodeDatabaseDumpMeta(r io.Reader) (DatabaseDumpMeta, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxDatabaseDumpMetaBytes+1))
	if err != nil {
		return DatabaseDumpMeta{}, fmt.Errorf("reading database dump metadata: %w", err)
	}
	if len(body) > maxDatabaseDumpMetaBytes {
		return DatabaseDumpMeta{}, fmt.Errorf("database dump metadata exceeds %d bytes", maxDatabaseDumpMetaBytes)
	}
	var meta DatabaseDumpMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		return DatabaseDumpMeta{}, fmt.Errorf("parsing database dump metadata: %w", err)
	}
	if err := meta.validate(); err != nil {
		return DatabaseDumpMeta{}, err
	}
	return meta, nil
}

// WriteDatabaseDumpMeta writes database.meta.json into dir.
func WriteDatabaseDumpMeta(dir string, meta DatabaseDumpMeta) error {
	if err := meta.validate(); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, DatabaseDumpMetaFile), meta.encode(), 0o600); err != nil {
		return fmt.Errorf("writing database dump metadata: %w", err)
	}
	return nil
}

// ReadDatabaseDumpMeta reads database.meta.json from a classic Restore Point
// item directory (or a chunked restore's sidecar directory). ok is false, with
// a nil error, when the Restore Point predates the metadata.
func ReadDatabaseDumpMeta(dir string) (meta DatabaseDumpMeta, ok bool, err error) {
	f, err := os.Open(filepath.Join(dir, DatabaseDumpMetaFile)) // #nosec G304 -- fixed name inside a Vault staging or restore directory
	if errors.Is(err, os.ErrNotExist) {
		return DatabaseDumpMeta{}, false, nil
	}
	if err != nil {
		return DatabaseDumpMeta{}, false, fmt.Errorf("opening database dump metadata: %w", err)
	}
	defer f.Close()
	meta, err = decodeDatabaseDumpMeta(f)
	if err != nil {
		return DatabaseDumpMeta{}, false, err
	}
	return meta, true, nil
}

// DatabaseDumpMetaFromManifest reads the __dbdump_meta__ entry of a container
// dedup manifest. ok is false, with a nil error, when the manifest predates
// the metadata.
func DatabaseDumpMetaFromManifest(repo ContainerRestoreRepository, m dedup.Manifest) (meta DatabaseDumpMeta, ok bool, err error) {
	entry, found := m.Files[ContainerDBDumpMetaKey]
	if !found || len(entry.Chunks) == 0 {
		return DatabaseDumpMeta{}, false, nil
	}
	if entry.Size > maxDatabaseDumpMetaBytes || len(entry.Chunks) > 1 {
		return DatabaseDumpMeta{}, false, fmt.Errorf("database dump metadata entry is too large (%d bytes, %d chunks)", entry.Size, len(entry.Chunks))
	}
	body, err := repo.Get(entry.Chunks[0])
	if err != nil {
		return DatabaseDumpMeta{}, false, fmt.Errorf("reading database dump metadata chunk: %w", err)
	}
	meta, err = decodeDatabaseDumpMeta(bytes.NewReader(body))
	if err != nil {
		return DatabaseDumpMeta{}, false, err
	}
	return meta, true, nil
}

// putDatabaseDumpMeta stores meta as a one-chunk __dbdump_meta__ entry.
// meta is always a captured dump's, so already valid.
func putDatabaseDumpMeta(repo *dedup.Repo, m *dedup.Manifest, meta DatabaseDumpMeta) error {
	body := meta.encode()
	id, err := repo.Put(body)
	if err != nil {
		return fmt.Errorf("storing database dump metadata: %w", err)
	}
	m.Files[ContainerDBDumpMetaKey] = dedup.ManifestEntry{Size: int64(len(body)), Chunks: []dedup.ID{id}}
	return nil
}

// DatabaseDumpReport is the per-item outcome of a requested Database Dump.
//
// A failed dump never fails the item: the volume files are still archived and
// the runner classifies the Backup Run as a Partial Backup because Failure is
// set. Warnings are advisory only and do not change the run's status.
type DatabaseDumpReport struct {
	ItemName string `json:"item_name"`
	// Captured is true when a validated dump (and its metadata) is in the
	// Restore Point.
	Captured bool             `json:"captured"`
	Meta     DatabaseDumpMeta `json:"meta"`
	Failure  string           `json:"failure,omitempty"`
	Warnings []string         `json:"warnings,omitempty"`
}

// Failed reports whether the dump was requested and not captured.
func (r DatabaseDumpReport) Failed() bool { return r.Failure != "" }

// DatabaseDumpReportFrom returns the report a handler attached to a classic
// BackupResult, or one a chunked backup path copied there.
func DatabaseDumpReportFrom(res *BackupResult) (DatabaseDumpReport, bool) {
	if res == nil || res.Meta == nil {
		return DatabaseDumpReport{}, false
	}
	rep, ok := res.Meta[MetaDatabaseDump].(DatabaseDumpReport)
	return rep, ok
}

type dumpReporterKey struct{}

// WithDatabaseDumpReporter returns a context whose container backups call fn
// with every DatabaseDumpReport they produce. The chunked path needs this:
// BackupChunked returns only a manifest ID.
func WithDatabaseDumpReporter(ctx context.Context, fn func(DatabaseDumpReport)) context.Context {
	return context.WithValue(ctx, dumpReporterKey{}, fn)
}

// ReportDatabaseDump hands rep to the classic result (when there is one) and
// to any context reporter.
func ReportDatabaseDump(ctx context.Context, res *BackupResult, rep DatabaseDumpReport) {
	if rep.Failed() {
		log.Printf("engine: %s: database dump failed, continuing with the volume files: %s", rep.ItemName, rep.Failure)
	}
	if res != nil {
		if res.Meta == nil {
			res.Meta = map[string]any{}
		}
		res.Meta[MetaDatabaseDump] = rep
	}
	if fn, ok := ctx.Value(dumpReporterKey{}).(func(DatabaseDumpReport)); ok && fn != nil {
		fn(rep)
	}
}

// LiveDumpRequest describes one container for the pre-stop live-dump hook.
// The caller fills it from a fresh `docker inspect` taken while the container
// is still running.
type LiveDumpRequest struct {
	ContainerID string
	ItemName    string
	Image       string
	Env         []string
	Running     bool
	Restarting  bool
	Status      string
	// StageDir is where the uncompressed dump is staged until a backup path
	// compresses or chunks it. Empty means the system temp directory.
	StageDir string
	Progress ProgressFunc
}

// LiveDatabaseDump is what PreStopDatabaseDump captured for one container: a
// staged, uncompressed dump plus its report. The caller owns it and must call
// Cleanup once the backup has consumed it.
type LiveDatabaseDump struct {
	Report DatabaseDumpReport
	// Artifact is the dump's base name inside a classic Restore Point, before
	// any compression extension (database.sql for the SQL engines).
	Artifact string
	// Path is the staged uncompressed dump; empty unless Report.Captured.
	Path string
}

// Cleanup removes the staged dump. Safe on nil and after a failed capture.
func (d *LiveDatabaseDump) Cleanup() {
	if d == nil || d.Path == "" {
		return
	}
	_ = os.Remove(d.Path)
	d.Path = ""
}

// PreStopDatabaseDump is the pre-stop live-dump hook: it captures every live
// server Database Dump the container supports while the container is still
// running, and stages it for a backup path to consume after the container has
// been stopped and snapshotted or archived.
//
// It returns nil for a container that runs no supported database. It never
// returns an error: a failure is recorded in Report.Failure so the caller can
// carry on archiving the volume files (fail-soft Partial Backup).
//
// Container backups call it themselves unless WithPreStopDatabaseDumps hands
// them a result already captured for the item — which is how an orchestrator
// that stops every container up front (Snapshot-and-Resume, Container Groups)
// dumps first, then stops.
func (h *ContainerHandler) PreStopDatabaseDump(ctx context.Context, req LiveDumpRequest) *LiveDatabaseDump {
	return h.captureDatabaseDump(ctx, req, &tempDumpSink{dir: req.StageDir})
}

type preStopDumpsKey struct{}

// WithPreStopDatabaseDumps hands dumps captured by PreStopDatabaseDump, keyed
// by item name, to the container backups run under ctx. A backup consumes the
// dump for its item instead of exec'ing into a container that is now stopped;
// the caller still owns the dumps and their Cleanup.
func WithPreStopDatabaseDumps(ctx context.Context, dumps map[string]*LiveDatabaseDump) context.Context {
	return context.WithValue(ctx, preStopDumpsKey{}, dumps)
}

func preStopDumpFor(ctx context.Context, itemName string) (*LiveDatabaseDump, bool) {
	dumps, _ := ctx.Value(preStopDumpsKey{}).(map[string]*LiveDatabaseDump)
	d, ok := dumps[itemName]
	return d, ok && d != nil
}

// dumpSink is where captureDatabaseDump streams a dump: a staged temp file
// (the hook and the dedup path) or the compressed classic file.
type dumpSink interface {
	open(artifact string) (io.Writer, error)
	// commit finalises the output and returns its path.
	commit() (string, error)
	abort()
}

// tempDumpSink stages an uncompressed dump for later chunking or compression.
type tempDumpSink struct {
	dir string
	f   *os.File
}

func (s *tempDumpSink) open(artifact string) (io.Writer, error) {
	f, err := os.CreateTemp(s.dir, "vault-dbdump-*-"+artifact)
	if err != nil {
		return nil, fmt.Errorf("creating database dump temp file: %w", err)
	}
	s.f = f
	return f, nil
}

func (s *tempDumpSink) commit() (string, error) {
	if err := s.f.Close(); err != nil {
		s.abort()
		return "", fmt.Errorf("closing database dump: %w", err)
	}
	return s.f.Name(), nil
}

func (s *tempDumpSink) abort() {
	if s.f != nil {
		_ = s.f.Close()
		_ = os.Remove(s.f.Name())
	}
}

// compressedDumpSink writes the classic <artifact><ext> file into destDir with
// the job's codec, streaming rather than staging a second copy.
type compressedDumpSink struct {
	destDir, compression string
	path                 string
	out                  *os.File
	closeCompress        func() error
}

func (s *compressedDumpSink) open(artifact string) (io.Writer, error) {
	s.path = filepath.Join(s.destDir, artifact+archiveExt(s.compression))
	out, err := os.Create(s.path) // #nosec G304 -- destDir is a vault-controlled staging directory
	if err != nil {
		return nil, fmt.Errorf("creating database dump file: %w", err)
	}
	cw, closeCompress, err := compressedWriter(out, s.compression)
	if err != nil {
		_ = out.Close()
		_ = os.Remove(s.path)
		return nil, fmt.Errorf("compressing database dump: %w", err)
	}
	s.out, s.closeCompress = out, closeCompress
	return cw, nil
}

func (s *compressedDumpSink) commit() (string, error) {
	if err := s.closeCompress(); err != nil {
		s.abort()
		return "", fmt.Errorf("finalising database dump compression: %w", err)
	}
	if err := s.out.Close(); err != nil {
		_ = os.Remove(s.path)
		return "", fmt.Errorf("closing database dump: %w", err)
	}
	return s.path, nil
}

func (s *compressedDumpSink) abort() {
	if s.out == nil {
		return
	}
	if s.closeCompress != nil {
		_ = s.closeCompress()
	}
	_ = s.out.Close()
	_ = os.Remove(s.path)
}

// captureDatabaseDump runs the live dump for req into sink. nil means the
// container runs no supported database.
func (h *ContainerHandler) captureDatabaseDump(ctx context.Context, req LiveDumpRequest, sink dumpSink) *LiveDatabaseDump {
	kind := DetectDatabase(req.Image, req.Env)
	if kind == DatabaseNone {
		return nil
	}
	dump := &LiveDatabaseDump{
		Artifact: DatabaseDumpFile,
		Report:   DatabaseDumpReport{ItemName: req.ItemName, Meta: DatabaseDumpMeta{Kind: kind}},
	}
	fail := func(err error) *LiveDatabaseDump {
		dump.Report.Failure = err.Error()
		return dump
	}

	// State.Running is true for a container caught mid-restart, and exec
	// against one fails with "is restarting, wait until the container is
	// running" — seen on a live PostgreSQL container in a crash loop.
	if !req.Running || req.Restarting {
		return fail(fmt.Errorf("database dump requested for %s but the container is %s; "+
			"a dump needs the server running — use the one-by-one container mode, or start the container",
			req.ItemName, containerStateDescription(req.Status, req.Restarting)))
	}
	creds := databaseCredentials(kind, req.Env)
	if err := validateDumpCredentials(kind, creds); err != nil {
		return fail(fmt.Errorf("cannot dump %s database for %s: %w", kind, req.ItemName, err))
	}
	cmd, cmdEnv := dumpCommand(kind, creds)
	if len(cmd) == 0 {
		return nil
	}

	if req.Progress != nil {
		req.Progress(req.ItemName, 70, fmt.Sprintf("dumping %s database", kind))
	}
	log.Printf("engine: %s: taking a %s logical dump as user %q", req.ItemName, kind, creds.User)

	w, err := sink.open(dump.Artifact)
	if err != nil {
		return fail(err)
	}
	// Counted BEFORE compression: closing an empty gzip or zstd writer still
	// emits a header frame, so the resulting file is never zero bytes and a
	// file-size check would accept a command that produced no output at all.
	counted := &dumpByteCounter{w: w}
	if err := h.execInContainer(ctx, req.ContainerID, cmd, cmdEnv, nil, counted); err != nil {
		sink.abort()
		return fail(fmt.Errorf("dumping %s database for %s: %w", kind, req.ItemName, err))
	}
	path, err := sink.commit()
	if err != nil {
		return fail(err)
	}
	// An empty dump means the command produced nothing — a server that was not
	// actually reachable, or credentials that let the tool start but see no
	// data. Reporting success would hand back a restore that recreates nothing.
	if counted.n == 0 {
		_ = os.Remove(path)
		return fail(fmt.Errorf("dumping %s database for %s: the dump was empty", kind, req.ItemName))
	}
	log.Printf("engine: %s: %s dump written (%d bytes uncompressed)", req.ItemName, kind, counted.n)
	dump.Path = path
	dump.Report.Captured = true
	dump.Report.Meta.UncompressedBytes = counted.n
	dump.Report.Meta.Validated = true
	return dump
}

// classicDatabaseDump produces the classic Restore Point's dump files in
// destDir — consuming a pre-stop dump when the context carries one — and
// returns the files to register plus the item's report. It never fails the
// item: every failure is in the report.
func (h *ContainerHandler) classicDatabaseDump(ctx context.Context, req LiveDumpRequest, destDir, compression string) ([]BackupFile, *DatabaseDumpReport) {
	var dump *LiveDatabaseDump
	if pre, ok := preStopDumpFor(ctx, req.ItemName); ok {
		dump = pre
		if dump.Report.Captured {
			path, err := compressStagedDump(dump, destDir, compression)
			if err != nil {
				return nil, failedReport(dump.Report, err)
			}
			return h.finishClassicDump(dump.Report, path, destDir)
		}
		rep := dump.Report
		return nil, &rep
	}
	dump = h.captureDatabaseDump(ctx, req, &compressedDumpSink{destDir: destDir, compression: compression})
	if dump == nil {
		return nil, nil
	}
	if !dump.Report.Captured {
		rep := dump.Report
		return nil, &rep
	}
	return h.finishClassicDump(dump.Report, dump.Path, destDir)
}

func (h *ContainerHandler) finishClassicDump(rep DatabaseDumpReport, dumpPath, destDir string) ([]BackupFile, *DatabaseDumpReport) {
	if err := WriteDatabaseDumpMeta(destDir, rep.Meta); err != nil {
		_ = os.Remove(dumpPath)
		return nil, failedReport(rep, err)
	}
	return []BackupFile{backupFileInfo(dumpPath), backupFileInfo(filepath.Join(destDir, DatabaseDumpMetaFile))}, &rep
}

// compressStagedDump copies a staged pre-stop dump into destDir under the
// classic name with the job's codec.
func compressStagedDump(dump *LiveDatabaseDump, destDir, compression string) (string, error) {
	in, err := os.Open(dump.Path) // #nosec G304 -- a vault-created staged dump
	if err != nil {
		return "", fmt.Errorf("opening staged database dump: %w", err)
	}
	defer in.Close()
	sink := &compressedDumpSink{destDir: destDir, compression: compression}
	w, err := sink.open(dump.Artifact)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(w, in); err != nil {
		sink.abort()
		return "", fmt.Errorf("compressing staged database dump: %w", err)
	}
	return sink.commit()
}

// chunkedDatabaseDump adds the dump and its metadata to a dedup manifest,
// consuming a pre-stop dump when the context carries one. Returns the item's
// report, or nil when the container runs no supported database.
func (h *ContainerHandler) chunkedDatabaseDump(ctx context.Context, req LiveDumpRequest, repo *dedup.Repo, m *dedup.Manifest) *DatabaseDumpReport {
	dump, pre := preStopDumpFor(ctx, req.ItemName)
	if !pre {
		dump = h.PreStopDatabaseDump(ctx, req)
		if dump == nil {
			return nil
		}
		defer dump.Cleanup()
	}
	rep := dump.Report
	if !rep.Captured {
		return &rep
	}
	entry, err := chunkFileIntoRepo(repo, dump.Path)
	if err != nil {
		return failedReport(rep, fmt.Errorf("chunking database dump for %s: %w", req.ItemName, err))
	}
	if err := putDatabaseDumpMeta(repo, m, rep.Meta); err != nil {
		delete(m.Files, ContainerDBDumpMetaKey)
		return failedReport(rep, err)
	}
	m.Files[ContainerDBDumpKey] = entry
	return &rep
}

func failedReport(rep DatabaseDumpReport, err error) *DatabaseDumpReport {
	rep.Captured = false
	rep.Failure = err.Error()
	return &rep
}

// liveDumpRequest builds the hook request from a container's inspect result.
func liveDumpRequest(containerID, itemName string, inspect container.InspectResponse, progress ProgressFunc) LiveDumpRequest {
	req := LiveDumpRequest{ContainerID: containerID, ItemName: itemName, Progress: progress}
	if inspect.Config != nil {
		req.Image, req.Env = inspect.Config.Image, inspect.Config.Env
	}
	if inspect.State != nil {
		req.Running, req.Restarting, req.Status = inspect.State.Running, inspect.State.Restarting, string(inspect.State.Status)
	}
	return req
}

// PreStopDatabaseDumpFor inspects a container (by ID, falling back to its
// name, as the backup paths do) and runs PreStopDatabaseDump for it. It is the
// entry point for orchestrators that hold only an item's name and ID — the
// runner's stop_all mode, Snapshot-and-Resume, Container Groups. Like the
// hook, it returns nil for a container running no supported database and
// never returns an error.
func (h *ContainerHandler) PreStopDatabaseDumpFor(ctx context.Context, containerID, itemName, stageDir string) *LiveDatabaseDump {
	res, err := h.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		res, err = h.cli.ContainerInspect(ctx, itemName, client.ContainerInspectOptions{})
		if err != nil {
			return &LiveDatabaseDump{Artifact: DatabaseDumpFile, Report: DatabaseDumpReport{
				ItemName: itemName,
				Failure:  fmt.Sprintf("database dump for %s: inspecting container: %v", itemName, err),
			}}
		}
		containerID = res.Container.ID
	}
	req := liveDumpRequest(containerID, itemName, res.Container, nil)
	req.StageDir = stageDir
	return h.PreStopDatabaseDump(ctx, req)
}

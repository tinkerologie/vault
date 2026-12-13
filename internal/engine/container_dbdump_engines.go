package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Exec-dump engines (#792): MongoDB and Redis/Valkey.
//
// Unlike the SQL engines these are detected by image name alone — the images
// need no credentials to run, so there is no environment to corroborate — and
// they dump to a binary artefact with an engine-specific structural check. The
// shared Database Dump contract (#790) still applies: capture failures are
// soft and recorded in the report, a failure to write the Restore Point is a
// destinationError.

const (
	DatabaseMongoDB DatabaseKind = "mongodb"
	DatabaseRedis   DatabaseKind = "redis"
	DatabaseValkey  DatabaseKind = "valkey"
)

// Artefact names inside a classic Restore Point (before any compression
// extension). Dedup Restore Points store every engine under __dbdump__.
const (
	MongoDumpFile = "database.archive"
	RedisDumpFile = "database.rdb"
)

// databaseDumpArtifacts lists every dump artefact name a Restore Point may
// carry, the legacy SQL name first.
var databaseDumpArtifacts = []string{DatabaseDumpFile, MongoDumpFile, RedisDumpFile}

// DatabaseDumpArtifact returns the artefact name a dump of kind is stored
// under in a classic Restore Point, before any compression extension.
func DatabaseDumpArtifact(kind DatabaseKind) string {
	switch kind {
	case DatabaseMongoDB:
		return MongoDumpFile
	case DatabaseRedis, DatabaseValkey:
		return RedisDumpFile
	}
	return DatabaseDumpFile
}

// isDatabaseDumpFile reports whether name is a dump artefact as stored in a
// classic Restore Point, with or without a compression extension.
func isDatabaseDumpFile(name string) bool {
	for _, artifact := range databaseDumpArtifacts {
		for _, ext := range []string{"", ".gz", ".zst"} {
			if name == artifact+ext {
				return true
			}
		}
	}
	return false
}

// imageRepository reduces an image reference to its lower-case repository
// path without registry host, tag or digest: "ghcr.io/bitnami/redis:7.2@sha256:…"
// becomes "bitnami/redis".
func imageRepository(image string) string {
	ref := strings.ToLower(strings.TrimSpace(image))
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	// A tag follows the last colon only when no slash comes after it;
	// a colon before a slash is a registry port.
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i:], "/") {
		ref = ref[:i]
	}
	parts := strings.Split(ref, "/")
	// Drop a registry host: a first component with a dot, a port, or "localhost".
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		parts = parts[1:]
	}
	return strings.Join(parts, "/")
}

// Image base names recognised as exec-dump servers. Exact names rather than
// substrings: "mongo-express", "redis-commander", "redisinsight" and the
// exporters contain the same words and are not database servers, and the
// cluster and sentinel variants are not single standalone stores.
var execDumpImageNames = map[string]DatabaseKind{
	"mongo":                     DatabaseMongoDB,
	"mongodb":                   DatabaseMongoDB,
	"mongodb-community-server":  DatabaseMongoDB,
	"mongodb-enterprise-server": DatabaseMongoDB,
	"percona-server-mongodb":    DatabaseMongoDB,
	"redis":                     DatabaseRedis,
	"redis-stack":               DatabaseRedis,
	"redis-stack-server":        DatabaseRedis,
	"valkey":                    DatabaseValkey,
	"valkey-bundle":             DatabaseValkey,
}

// detectExecDumpDatabase identifies a MongoDB or Redis/Valkey server from its
// image name alone, or returns DatabaseNone.
func detectExecDumpDatabase(image string) DatabaseKind {
	repo := imageRepository(image)
	if repo == "" {
		return DatabaseNone
	}
	return execDumpImageNames[repo[strings.LastIndex(repo, "/")+1:]]
}

// isExecDumpKind reports whether kind is dumped by an exec-dump engine.
func isExecDumpKind(kind DatabaseKind) bool {
	switch kind {
	case DatabaseMongoDB, DatabaseRedis, DatabaseValkey:
		return true
	}
	return false
}

// envValue returns the value of the first of keys present in env.
func envValue(env []string, keys ...string) string {
	for _, key := range keys {
		for _, e := range env {
			if name, value, ok := strings.Cut(e, "="); ok && name == key {
				return value
			}
		}
	}
	return ""
}

// argTokens flattens a container's Entrypoint+Cmd (and any flag-carrying
// environment variables) into whitespace-separated tokens. Compose files and
// Unraid templates often pass a whole command line as one argument
// ("redis-server --requirepass x"), so every argument is split.
func argTokens(args ...[]string) []string {
	var out []string
	for _, list := range args {
		for _, a := range list {
			out = append(out, strings.Fields(a)...)
		}
	}
	return out
}

// flagValue returns the value of the last --name flag in tokens, accepting
// both "--name value" and "--name=value". The last occurrence wins, as it
// does for redis-server and mongod.
func flagValue(tokens []string, name string) (string, bool) {
	value, found := "", false
	for i, tok := range tokens {
		if v, ok := strings.CutPrefix(tok, name+"="); ok {
			value, found = v, true
			continue
		}
		if tok == name && i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "--") {
			value, found = tokens[i+1], true
		}
	}
	return value, found
}

// portValue parses a TCP port, returning 0 for anything that is not one.
func portValue(s string) int {
	p, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || p < 1 || p > 65535 {
		return 0
	}
	return p
}

// containerArgs returns the container's Entrypoint followed by its Cmd.
func containerArgs(entrypoint, cmd []string) []string {
	out := make([]string, 0, len(entrypoint)+len(cmd))
	out = append(out, entrypoint...)
	return append(out, cmd...)
}

// dumpTarget is where an exec-dump engine writes its artefact. begin opens a
// fresh output (counting the engine's uncompressed bytes); reset discards a
// failed attempt so a fallback can start again from zero.
type dumpTarget struct {
	sink     dumpSink
	artifact string
	tick     func(n int64)
	counted  *dumpByteCounter
	open     bool
}

func (t *dumpTarget) begin() (io.Writer, error) {
	t.reset()
	w, err := t.sink.open(t.artifact)
	if err != nil {
		return nil, err
	}
	t.open = true
	t.counted = &dumpByteCounter{w: w, tick: t.tick}
	return t.counted, nil
}

func (t *dumpTarget) reset() {
	if t.open {
		t.sink.abort()
		t.open = false
	}
	t.counted = nil
}

func (t *dumpTarget) bytes() int64 {
	if t.counted == nil {
		return 0
	}
	return t.counted.n
}

// execDumpOutcome is what an engine reports about a dump it captured.
type execDumpOutcome struct {
	Oplog    bool
	Warnings []string
}

// captureExecDump runs the exec-dump engine for kind. It mirrors the tail of
// captureDatabaseDump: the engine streams into target, the sink is committed,
// and the report is filled in.
func (h *ContainerHandler) captureExecDump(ctx context.Context, req LiveDumpRequest, kind DatabaseKind, dump *LiveDatabaseDump, sink dumpSink) (*LiveDatabaseDump, error) {
	fail := func(err error) (*LiveDatabaseDump, error) {
		var dest destinationError
		if errors.As(err, &dest) {
			return nil, err
		}
		dump.Report.Failure = err.Error()
		return dump, nil
	}
	if req.Progress != nil {
		req.Progress(req.ItemName, 70, fmt.Sprintf("dumping %s database", kind))
	}
	target := &dumpTarget{sink: sink, artifact: dump.Artifact}
	if req.Progress != nil {
		target.tick = func(n int64) {
			req.Progress(req.ItemName, -1, fmt.Sprintf("dumping %s database (%d bytes so far)", kind, n))
		}
	}
	var (
		outcome execDumpOutcome
		err     error
	)
	switch kind {
	case DatabaseMongoDB:
		outcome, err = h.dumpMongo(ctx, req, target)
	default:
		outcome, err = h.dumpRedis(ctx, req, kind, target)
	}
	if err != nil {
		target.reset()
		var dest destinationError
		if errors.As(err, &dest) {
			return nil, err
		}
		return fail(fmt.Errorf("dumping %s database for %s: %w", kind, req.ItemName, err))
	}
	n := target.bytes()
	target.open = false
	path, err := sink.commit()
	if err != nil {
		return fail(err)
	}
	log.Printf("engine: %s: %s dump written (%d bytes uncompressed)", req.ItemName, kind, n)
	dump.Path = path
	dump.Report.Captured = true
	dump.Report.Warnings = append(dump.Report.Warnings, outcome.Warnings...)
	dump.Report.Meta.UncompressedBytes = n
	dump.Report.Meta.Validated = true
	dump.Report.Meta.Oplog = outcome.Oplog
	return dump, nil
}

// dumpValidator checks an artefact's structure while it streams.
type dumpValidator interface {
	io.Writer
	finish() error
}

// runValidatedExec opens a fresh target output and streams cmd's stdout into
// it through v. A non-zero exit or an artefact v rejects is an error; the
// caller resets the target.
func (h *ContainerHandler) runValidatedExec(ctx context.Context, containerID string, cmd, env []string, stdin io.Reader, target *dumpTarget, newValidator func(io.Writer) dumpValidator) error {
	w, err := target.begin()
	if err != nil {
		return err
	}
	v := newValidator(w)
	if err := h.execInContainer(ctx, containerID, cmd, env, stdin, v); err != nil {
		return err
	}
	return v.finish()
}

// execOutput runs cmd and returns its stdout, bounded to limit bytes, for the
// small textual replies of probes and status commands.
func (h *ContainerHandler) execOutput(ctx context.Context, containerID string, cmd, env []string, stdin io.Reader, limit int) (string, error) {
	var out strings.Builder
	err := h.execInContainer(ctx, containerID, cmd, env, stdin, limitWriter(&out, limit))
	return out.String(), err
}

// execProbeLimit bounds a probe's or status command's captured output.
const execProbeLimit = 64 << 10

// ephemeralCleanupTimeout bounds the follow-up exec that removes an ephemeral
// credentials file. It runs on a context detached from the run's, so a
// cancelled or failed dump still removes the file.
const ephemeralCleanupTimeout = 30 * time.Second

// removeContainerFile deletes path inside the container, best-effort, even
// when ctx is already cancelled.
func (h *ContainerHandler) removeContainerFile(ctx context.Context, containerID, path string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ephemeralCleanupTimeout)
	defer cancel()
	if err := h.execInContainer(cctx, containerID, []string{"rm", "-f", "--", path}, nil, nil, io.Discard); err != nil {
		log.Printf("engine: removing ephemeral file %s in container %s: %v", path, ShortID(containerID), err)
	}
}

// ephemeralContainerPath returns an unguessable path for a short-lived file
// inside a container's /tmp.
func ephemeralContainerPath(prefix, ext string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "/tmp/." + prefix + hex.EncodeToString(b[:]) + ext
}

// dumpReplay is what a restore knows about the dump a Restore Point carries
// and the container it will be replayed into.
type dumpReplay struct {
	Kind  DatabaseKind
	Oplog bool
	Image string
	Env   []string
	Args  []string
}

// beforeStart reports whether the dump is loaded by placing it before the
// container starts (Redis/Valkey read dump.rdb at start-up) rather than
// replayed into the running server.
func (r dumpReplay) beforeStart() bool {
	return r.Kind == DatabaseRedis || r.Kind == DatabaseValkey
}

// restoreDumpReplay works out which engine produced the dump at dumpPath:
// from its companion metadata when the Restore Point has it, else from the
// artefact name, else from the container image (legacy SQL dumps).
func restoreDumpReplay(sourceDir, dumpPath string, inspect restoreInspect) dumpReplay {
	r := dumpReplay{
		Image: inspect.Config.Image,
		Env:   inspect.Config.Env,
		Args:  containerArgs(inspect.Config.Entrypoint, inspect.Config.Cmd),
	}
	if dumpPath == "" {
		return r
	}
	if meta, ok, err := ReadDatabaseDumpMeta(sourceDir); err == nil && ok {
		r.Kind, r.Oplog = meta.Kind, meta.Oplog
		return r
	} else if err != nil {
		log.Printf("engine: restore: ignoring unreadable database dump metadata: %v", err)
	}
	base := filepath.Base(dumpPath)
	switch {
	case strings.HasPrefix(base, MongoDumpFile):
		r.Kind = DatabaseMongoDB
	case strings.HasPrefix(base, RedisDumpFile):
		r.Kind = DatabaseRedis
		if detectExecDumpDatabase(r.Image) == DatabaseValkey {
			r.Kind = DatabaseValkey
		}
	default:
		r.Kind = DetectDatabase(r.Image, r.Env)
	}
	return r
}

// waitForDumpReplay waits until the restored server can accept the dump.
func (h *ContainerHandler) waitForDumpReplay(ctx context.Context, containerID string, r dumpReplay) error {
	if r.Kind == DatabaseMongoDB {
		return h.WaitForMongoReady(ctx, containerID, MongoConnectionFor(r.Env, r.Args))
	}
	return h.waitForDatabaseReady(ctx, containerID, r.Image, r.Env)
}

// replayDatabaseDump reloads the dump at dumpPath into the running restored
// container, under the shared reload timeout.
func (h *ContainerHandler) replayDatabaseDump(ctx context.Context, containerID, itemName string, r dumpReplay, dumpPath string) error {
	if r.Kind != DatabaseMongoDB {
		return h.restoreDatabase(ctx, containerID, itemName, r.Image, r.Env, dumpPath)
	}
	f, err := os.Open(dumpPath) // #nosec G304 -- path derived from the restore staging directory
	if err != nil {
		return fmt.Errorf("opening database dump: %w", err)
	}
	defer f.Close()
	reader, closeReader, err := detectingReader(f)
	if err != nil {
		return fmt.Errorf("decompressing database dump: %w", err)
	}
	defer func() { _ = closeReader() }()
	ctx, cancel := context.WithTimeout(ctx, databaseReloadTimeout)
	defer cancel()
	log.Printf("engine: %s: reloading %s dump (oplog replay: %t)", itemName, r.Kind, r.Oplog)
	if err := h.ReplayMongoArchive(ctx, containerID, MongoConnectionFor(r.Env, r.Args), reader, r.Oplog); err != nil {
		return fmt.Errorf("reloading %s dump for %s: %w", r.Kind, itemName, err)
	}
	return nil
}

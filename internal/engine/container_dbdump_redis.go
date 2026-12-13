package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	mounttypes "github.com/moby/moby/api/types/mount"
)

// Redis/Valkey Database Dumps (#792).
//
// `redis-cli --rdb -` fetches a fresh RDB snapshot over the replication
// protocol (SYNC) and writes it to stdout; status messages go to stderr. The
// password travels in REDISCLI_AUTH, never on argv: redis-cli reads it, and
// valkey-cli reads VALKEYCLI_AUTH with REDISCLI_AUTH as its fallback. When
// SYNC is refused (an ACL without +sync, a renamed command) the dump falls
// back to BGSAVE, polls INFO persistence until the save completes, and reads
// the saved file back.

// RedisConnection is how Vault reaches a Redis/Valkey server from inside its
// own container. Password is a secret: never log it or put it on argv.
type RedisConnection struct {
	// CLI is the preferred client binary; the other is the fallback.
	CLI string
	// Port is the server port, 0 for the default (6379).
	Port     int
	Password string
}

// RedisDataLayout is where the server keeps its persistence files inside the
// container.
type RedisDataLayout struct {
	Dir            string
	DBFilename     string
	AppendFilename string
	AppendDirname  string
}

// redisFlagTokens collects the server flags from Entrypoint+Cmd and the
// environment variables images use to pass extra flags (redis-stack's
// REDIS_ARGS, Bitnami's *_EXTRA_FLAGS).
func redisFlagTokens(env, args []string) []string {
	return argTokens(args, []string{
		envValue(env, "REDIS_ARGS"),
		envValue(env, "REDIS_EXTRA_FLAGS"),
		envValue(env, "VALKEY_EXTRA_FLAGS"),
	})
}

// RedisConnectionFor extracts connection details from a Redis/Valkey
// container: --requirepass/--port from its command (or REDIS_ARGS and the
// Bitnami extra-flags variables), else REDIS_PASSWORD / VALKEY_PASSWORD and
// REDIS_PORT_NUMBER / VALKEY_PORT_NUMBER. No password means an
// unauthenticated local connection.
func RedisConnectionFor(kind DatabaseKind, env, args []string) RedisConnection {
	c := RedisConnection{CLI: "redis-cli"}
	if kind == DatabaseValkey {
		c.CLI = "valkey-cli"
	}
	tokens := redisFlagTokens(env, args)
	if pw, ok := flagValue(tokens, "--requirepass"); ok {
		c.Password = pw
	} else {
		c.Password = envValue(env, "REDIS_PASSWORD", "VALKEY_PASSWORD")
	}
	if p, ok := flagValue(tokens, "--port"); ok {
		c.Port = portValue(p)
	}
	if c.Port == 0 {
		c.Port = portValue(envValue(env, "REDIS_PORT_NUMBER", "VALKEY_PORT_NUMBER"))
	}
	return c
}

// RedisDataLayoutFor returns the server's persistence layout from its
// command flags, falling back to the image's documented data directory.
func RedisDataLayoutFor(kind DatabaseKind, image string, env, args []string) RedisDataLayout {
	l := RedisDataLayout{Dir: "/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}
	if strings.HasPrefix(imageRepository(image), "bitnami/") {
		if kind == DatabaseValkey {
			l.Dir = "/bitnami/valkey/data"
		} else {
			l.Dir = "/bitnami/redis/data"
		}
	}
	tokens := redisFlagTokens(env, args)
	if v, ok := flagValue(tokens, "--dir"); ok && path.IsAbs(v) {
		l.Dir = path.Clean(v)
	}
	if v, ok := flagValue(tokens, "--dbfilename"); ok && v != "" {
		l.DBFilename = v
	}
	if v, ok := flagValue(tokens, "--appendfilename"); ok && v != "" {
		l.AppendFilename = v
	}
	if v, ok := flagValue(tokens, "--appenddirname"); ok && v != "" {
		l.AppendDirname = v
	}
	return l
}

// redisCLIScript runs the preferred client ($1) or the fallback ($2) from a
// private scratch directory, so a client too old to understand `--rdb -`
// (which then writes a file named "-") leaves nothing behind.
const redisCLIScript = `cli="$1"; alt="$2"; shift 2
command -v "$cli" >/dev/null 2>&1 || cli="$alt"
command -v "$cli" >/dev/null 2>&1 || { echo "neither valkey-cli nor redis-cli is installed in the container" >&2; exit 127; }
d=$(mktemp -d 2>/dev/null) && cd "$d" || cd /tmp || cd /
"$cli" "$@"; rc=$?
cd /
if [ -n "$d" ]; then rm -rf "$d"; fi
exit $rc`

func (c RedisConnection) command(args ...string) (cmd, env []string) {
	alt := "valkey-cli"
	if c.CLI == "valkey-cli" {
		alt = "redis-cli"
	}
	cmd = []string{"sh", "-c", redisCLIScript, "sh", c.CLI, alt}
	if c.Port != 0 {
		cmd = append(cmd, "-p", strconv.Itoa(c.Port))
	}
	if c.Password != "" {
		env = []string{"REDISCLI_AUTH=" + c.Password}
	}
	return append(cmd, args...), env
}

// redisReply runs one command and returns its raw reply. An error reply is
// returned as an error: redis-cli's exit status does not reliably reflect
// one across versions.
func (h *ContainerHandler) redisReply(ctx context.Context, containerID string, c RedisConnection, args ...string) (string, error) {
	cmd, env := c.command(append([]string{"--raw"}, args...)...)
	out, err := h.execOutput(ctx, containerID, cmd, env, nil, execProbeLimit)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(out)
	for _, prefix := range []string{"ERR", "NOPERM", "NOAUTH", "WRONGPASS", "(error)", "MISCONF", "LOADING"} {
		if strings.HasPrefix(trimmed, prefix) {
			return "", fmt.Errorf("%s: %s", strings.Join(args, " "), firstLine(trimmed))
		}
	}
	return out, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// redisPersistence is the part of INFO persistence the BGSAVE fallback reads.
type redisPersistence struct {
	InProgress bool
	LastSave   int64
	Status     string
	Saves      int64 // -1 when the server predates rdb_saves
}

func parseRedisPersistence(info string) (redisPersistence, error) {
	p := redisPersistence{Saves: -1, LastSave: -1}
	var sawProgress bool
	for _, line := range strings.Split(info, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch key {
		case "rdb_bgsave_in_progress":
			p.InProgress, sawProgress = value == "1", true
		case "rdb_last_save_time":
			p.LastSave, _ = strconv.ParseInt(value, 10, 64)
		case "rdb_last_bgsave_status":
			p.Status = value
		case "rdb_saves":
			p.Saves, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	if !sawProgress {
		return p, errors.New("INFO persistence reported no rdb_bgsave_in_progress")
	}
	return p, nil
}

// BGSAVE fallback bounds: how often INFO persistence is polled and how long
// a save may take.
var (
	redisBGSavePoll    = time.Second
	redisBGSaveTimeout = 30 * time.Minute
)

func (h *ContainerHandler) redisInfo(ctx context.Context, containerID string, c RedisConnection) (redisPersistence, error) {
	out, err := h.redisReply(ctx, containerID, c, "INFO", "persistence")
	if err != nil {
		return redisPersistence{}, err
	}
	return parseRedisPersistence(out)
}

// redisBGSave asks for a background save and waits until a save that
// started after the request has completed successfully.
func (h *ContainerHandler) redisBGSave(ctx context.Context, containerID string, c RedisConnection) error {
	before, err := h.redisInfo(ctx, containerID, c)
	if err != nil {
		return err
	}
	// SCHEDULE queues the save behind a running AOF rewrite or save
	// instead of refusing it.
	reply, err := h.redisReply(ctx, containerID, c, "BGSAVE", "SCHEDULE")
	if err != nil {
		return err
	}
	if !strings.Contains(reply, "Background saving") {
		return fmt.Errorf("BGSAVE: unexpected reply %q", firstLine(reply))
	}
	deadline := time.Now().Add(redisBGSaveTimeout)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(redisBGSavePoll):
		}
		now, err := h.redisInfo(ctx, containerID, c)
		if err != nil {
			return err
		}
		advanced := now.LastSave > before.LastSave
		if before.Saves >= 0 && now.Saves >= 0 {
			advanced = now.Saves > before.Saves
		}
		if !now.InProgress && advanced {
			if now.Status != "ok" {
				return fmt.Errorf("BGSAVE finished with status %q", now.Status)
			}
			return nil
		}
		if !now.InProgress && now.Status == "err" && before.Status != "err" {
			return errors.New("BGSAVE failed (rdb_last_bgsave_status:err)")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("BGSAVE did not finish within %s", redisBGSaveTimeout)
		}
	}
}

// redisConfigValue reads one CONFIG GET value; ok is false when CONFIG is
// refused or the reply is not the expected name/value pair.
func (h *ContainerHandler) redisConfigValue(ctx context.Context, containerID string, c RedisConnection, name string) (string, bool) {
	out, err := h.redisReply(ctx, containerID, c, "CONFIG", "GET", name)
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || strings.TrimSpace(lines[0]) != name {
		return "", false
	}
	return strings.TrimSpace(lines[1]), true
}

// redisSnapshotPath is the RDB file the server writes, from CONFIG GET when
// allowed, else from the container's flags and image defaults.
func (h *ContainerHandler) redisSnapshotPath(ctx context.Context, req LiveDumpRequest, kind DatabaseKind, c RedisConnection) (string, error) {
	layout := RedisDataLayoutFor(kind, req.Image, req.Env, req.Args)
	if dir, ok := h.redisConfigValue(ctx, req.ContainerID, c, "dir"); ok && path.IsAbs(dir) {
		layout.Dir = path.Clean(dir)
	}
	if name, ok := h.redisConfigValue(ctx, req.ContainerID, c, "dbfilename"); ok && name != "" {
		layout.DBFilename = name
	}
	p := path.Join(layout.Dir, layout.DBFilename)
	if !path.IsAbs(p) || strings.ContainsFunc(p, isControlRune) {
		return "", fmt.Errorf("unusable RDB path %q", p)
	}
	return p, nil
}

// dumpRedis captures an RDB snapshot into target.
func (h *ContainerHandler) dumpRedis(ctx context.Context, req LiveDumpRequest, kind DatabaseKind, target *dumpTarget) (execDumpOutcome, error) {
	var outcome execDumpOutcome
	c := RedisConnectionFor(kind, req.Env, req.Args)
	authNote := "unauthenticated"
	if c.Password != "" {
		authNote = "with the container's password"
	}
	log.Printf("engine: %s: taking a %s RDB snapshot %s", req.ItemName, kind, authNote)

	cmd, env := c.command("--rdb", "-")
	syncErr := h.runValidatedExec(ctx, req.ContainerID, cmd, env, nil, target, newRDBValidator)
	if syncErr == nil {
		return outcome, nil
	}
	target.reset()
	var dest destinationError
	if errors.As(syncErr, &dest) || ctx.Err() != nil {
		return outcome, syncErr
	}
	log.Printf("engine: %s: %s --rdb failed (%v); falling back to BGSAVE", req.ItemName, c.CLI, syncErr)

	if err := h.redisBGSave(ctx, req.ContainerID, c); err != nil {
		return outcome, fmt.Errorf("--rdb failed (%w); the BGSAVE fallback failed too: %w", syncErr, err)
	}
	snapshot, err := h.redisSnapshotPath(ctx, req, kind, c)
	if err != nil {
		return outcome, fmt.Errorf("--rdb failed (%w); the BGSAVE fallback failed too: %w", syncErr, err)
	}
	if err := h.runValidatedExec(ctx, req.ContainerID, []string{"cat", "--", snapshot}, nil, nil, target, newRDBValidator); err != nil {
		return outcome, fmt.Errorf("--rdb failed (%w); reading the BGSAVE snapshot %s failed: %w", syncErr, snapshot, err)
	}
	outcome.Warnings = append(outcome.Warnings,
		fmt.Sprintf("%s --rdb was refused (%v), so the snapshot was taken with BGSAVE instead", c.CLI, syncErr))
	return outcome, nil
}

// RDB framing: a 9-byte header ("REDIS" + 4 version digits, or "VALKEY" + 3
// digits from Valkey 9), and from RDB version 5 an EOF opcode followed by an
// 8-byte checksum at the very end.
const (
	rdbHeaderLen = 9
	rdbOpEOF     = 0xff
	rdbTrailer   = 9
)

// RDBValidator checks an RDB stream as it passes through: the header magic
// and version, at least the 9 header bytes, and (version 5 and later) the EOF
// opcode in front of the checksum, which a truncated stream lacks.
type RDBValidator struct {
	w      io.Writer
	n      int64
	header []byte
	tail   [rdbTrailer]byte
}

// NewRDBValidator returns a validator that passes every byte on to w.
func NewRDBValidator(w io.Writer) *RDBValidator { return &RDBValidator{w: w} }

func newRDBValidator(w io.Writer) dumpValidator { return NewRDBValidator(w) }

func (v *RDBValidator) Write(p []byte) (int, error) {
	n, err := v.w.Write(p)
	b := p[:n]
	if need := rdbHeaderLen - len(v.header); need > 0 {
		v.header = append(v.header, b[:min(need, len(b))]...)
	}
	// Keep the last rdbTrailer bytes seen.
	if len(b) >= rdbTrailer {
		copy(v.tail[:], b[len(b)-rdbTrailer:])
	} else {
		copy(v.tail[:], v.tail[len(b):])
		copy(v.tail[rdbTrailer-len(b):], b)
	}
	v.n += int64(n)
	return n, err
}

func (v *RDBValidator) finish() error { return v.Finish() }

// Finish reports whether the bytes written form a plausible complete RDB.
func (v *RDBValidator) Finish() error {
	if v.n == 0 {
		return errors.New("the dump was empty")
	}
	if v.n < rdbHeaderLen {
		return fmt.Errorf("not an RDB snapshot: only %d bytes", v.n)
	}
	version, err := rdbVersion(v.header)
	if err != nil {
		return err
	}
	if version >= 5 && (v.n < rdbHeaderLen+rdbTrailer || v.tail[0] != rdbOpEOF) {
		return fmt.Errorf("RDB snapshot is truncated: no end-of-file marker after %d bytes", v.n)
	}
	return nil
}

// rdbVersion parses the 9-byte RDB header.
func rdbVersion(header []byte) (int, error) {
	h := string(header)
	var digits string
	switch {
	case strings.HasPrefix(h, "REDIS"):
		digits = h[5:]
	case strings.HasPrefix(h, "VALKEY"):
		digits = h[6:]
	default:
		return 0, fmt.Errorf("not an RDB snapshot: header %q has no REDIS or VALKEY magic", strconv.QuoteToASCII(h))
	}
	version, err := strconv.Atoi(digits)
	if err != nil || version < 1 {
		return 0, fmt.Errorf("not an RDB snapshot: bad version in header %q", strconv.QuoteToASCII(h))
	}
	return version, nil
}

// ValidateRDB reads r to the end and checks it is a complete RDB snapshot,
// returning its size.
func ValidateRDB(r io.Reader) (int64, error) {
	v := NewRDBValidator(io.Discard)
	if _, err := io.Copy(v, r); err != nil {
		return v.n, err
	}
	return v.n, v.Finish()
}

// RedisPlacement is the outcome of PlaceRedisRDB.
type RedisPlacement struct {
	Placed bool
	Path   string
	// Reason explains why the snapshot was not placed.
	Reason string
}

// PlaceRedisRDB writes the RDB snapshot read from rdb into dataDir as
// layout.DBFilename, for a server that has not started yet to load.
//
// It refuses — Placed false with a Reason, not an error — when AOF files
// exist in dataDir: a server with AOF enabled rebuilds its dataset from the
// AOF and ignores dump.rdb, and overwriting AOF state is never safe. The
// snapshot is validated while it is written to a private temporary file and
// renamed into place only when complete, keeping the existing file's owner
// and mode (or the directory's owner and 0644 when there is none).
func PlaceRedisRDB(dataDir string, layout RedisDataLayout, rdb io.Reader) (RedisPlacement, error) {
	if !restorePathSafe(dataDir) {
		return RedisPlacement{}, fmt.Errorf("unsafe Redis data directory %q", dataDir)
	}
	dirInfo, err := os.Lstat(dataDir)
	if err != nil {
		return RedisPlacement{}, fmt.Errorf("reading the Redis data directory: %w", err)
	}
	if !dirInfo.IsDir() {
		return RedisPlacement{Reason: fmt.Sprintf("the Redis data directory %s is not a plain directory", dataDir)}, nil
	}
	name := layout.DBFilename
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		return RedisPlacement{Reason: fmt.Sprintf("the RDB file name %q is not a plain file name", name)}, nil
	}
	for _, aof := range []string{layout.AppendFilename, layout.AppendDirname, "appendonly.aof", "appendonlydir"} {
		if aof == "" || aof != filepath.Base(aof) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dataDir, aof)); err == nil {
			return RedisPlacement{Reason: fmt.Sprintf(
				"AOF persistence files (%s) are present in %s; the server rebuilds its data from them and would ignore %s, "+
					"and Vault never overwrites AOF state", aof, dataDir, name)}, nil
		}
	}
	dest := filepath.Join(dataDir, name)
	uid, gid := fileOwner(dirInfo)
	mode := os.FileMode(0o644)
	if existing, err := os.Lstat(dest); err == nil {
		if !existing.Mode().IsRegular() {
			return RedisPlacement{Reason: fmt.Sprintf("%s exists and is not a regular file", dest)}, nil
		}
		uid, gid = fileOwner(existing)
		mode = existing.Mode().Perm()
	}

	tmp, err := os.CreateTemp(dataDir, ".vault-restore-*.rdb")
	if err != nil {
		return RedisPlacement{}, fmt.Errorf("staging the RDB snapshot: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	v := NewRDBValidator(tmp)
	if _, err := io.Copy(v, rdb); err != nil {
		_ = tmp.Close()
		return RedisPlacement{}, fmt.Errorf("writing the RDB snapshot: %w", err)
	}
	if err := v.Finish(); err != nil {
		_ = tmp.Close()
		return RedisPlacement{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return RedisPlacement{}, fmt.Errorf("writing the RDB snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return RedisPlacement{}, fmt.Errorf("writing the RDB snapshot: %w", err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return RedisPlacement{}, fmt.Errorf("setting the RDB snapshot's mode: %w", err)
	}
	if uid >= 0 && gid >= 0 {
		_ = os.Lchown(tmpName, uid, gid) // best-effort: needs root, which the daemon has
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return RedisPlacement{}, fmt.Errorf("placing the RDB snapshot: %w", err)
	}
	return RedisPlacement{Placed: true, Path: dest}, nil
}

// containerHostPath maps a path inside the restored container to the host
// path backing it, from the container's (already rewritten) binds and
// structured mounts and its named volumes. ok is false when no mount covers
// the path.
func containerHostPath(containerPath string, binds []string, mounts []hostMount) (string, bool) {
	cp := path.Clean(containerPath)
	best, bestLen := "", -1
	consider := func(src, dst string) {
		// A named volume in Binds ("appvol:/data") has no host path; its
		// mount entry supplies one.
		if !filepath.IsAbs(src) || dst == "" {
			return
		}
		dst = path.Clean(dst)
		rel, ok := strings.CutPrefix(cp, dst)
		if !ok || (rel != "" && !strings.HasPrefix(rel, "/") && dst != "/") {
			return
		}
		if len(dst) > bestLen {
			best, bestLen = filepath.Join(src, filepath.FromSlash(rel)), len(dst)
		}
	}
	for _, b := range binds {
		parts := strings.SplitN(b, ":", 3)
		if len(parts) >= 2 {
			consider(parts[0], parts[1])
		}
	}
	for _, m := range mounts {
		consider(m.Source, m.Target)
	}
	return best, bestLen >= 0
}

// hostMount is a host source backing a container path.
type hostMount struct{ Source, Target string }

// placeDumpBeforeStart places a Redis/Valkey snapshot into the restored data
// directory before the container starts. placed reports success; otherwise
// reason says why the dump is preserved beside appdata instead.
func placeDumpBeforeStart(ctx context.Context, itemName string, r dumpReplay, dumpPath string, binds []string, mounts []hostMount) (placed bool, reason string) {
	layout := RedisDataLayoutFor(r.Kind, r.Image, r.Env, r.Args)
	hostDir, ok := containerHostPath(layout.Dir, binds, mounts)
	if !ok {
		reason = fmt.Sprintf("no restored mount holds the %s data directory %s", r.Kind, layout.Dir)
		log.Printf("engine: %s: WARNING %s snapshot not placed: %s", itemName, r.Kind, reason)
		return false, reason
	}
	f, err := os.Open(dumpPath) // #nosec G304 -- path derived from the restore staging directory
	if err != nil {
		return false, fmt.Sprintf("opening the dump failed: %v", err)
	}
	defer f.Close()
	reader, closeReader, err := detectingReader(f)
	if err != nil {
		return false, fmt.Sprintf("decompressing the dump failed: %v", err)
	}
	defer func() { _ = closeReader() }()
	res, err := PlaceRedisRDB(hostDir, layout, ctxReader{ctx: ctx, r: reader})
	if err != nil {
		reason = fmt.Sprintf("placing the snapshot failed: %v", err)
		log.Printf("engine: %s: WARNING %s snapshot not placed: %s", itemName, r.Kind, reason)
		return false, reason
	}
	if !res.Placed {
		log.Printf("engine: %s: WARNING %s snapshot not placed as %s: %s", itemName, r.Kind, layout.DBFilename, res.Reason)
		return false, res.Reason
	}
	log.Printf("engine: %s: %s snapshot placed at %s for the server to load at start-up", itemName, r.Kind, res.Path)
	return true, ""
}

// ctxReader stops a copy once ctx is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// structuredHostMounts lists the host sources backing the restored
// container's structured mounts and named volumes.
func structuredHostMounts(mounts []mounttypes.Mount, inspect restoreInspect) []hostMount {
	out := make([]hostMount, 0, len(mounts)+len(inspect.Mounts))
	for _, m := range mounts {
		if m.Type == mounttypes.TypeBind {
			out = append(out, hostMount{Source: m.Source, Target: m.Target})
		}
	}
	for _, m := range inspect.Mounts {
		if m.Type == string(mounttypes.TypeVolume) {
			out = append(out, hostMount{Source: m.Source, Target: m.Destination})
		}
	}
	return out
}

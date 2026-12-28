package engine

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/safepath"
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
// container, and whether it has AOF persistence enabled.
type RedisDataLayout struct {
	Dir            string
	DBFilename     string
	AppendFilename string
	AppendDirname  string
	// AppendOnly is true when the server runs with appendonly yes: it then
	// rebuilds its data from the AOF at start-up and ignores the RDB file.
	AppendOnly bool
}

// redisLayoutKeys are the server settings that decide where persistence
// files live, as config-file directives and --flags.
var redisLayoutKeys = []string{"dir", "dbfilename", "appendfilename", "appenddirname", "appendonly"}

// set applies one setting. A relative dir is kept as given; it resolves
// against the server's working directory.
func (l *RedisDataLayout) set(key, value string) {
	switch strings.ToLower(key) {
	case "dir":
		if value != "" {
			l.Dir = value
		}
	case "dbfilename":
		if value != "" {
			l.DBFilename = value
		}
	case "appendfilename":
		if value != "" {
			l.AppendFilename = value
		}
	case "appenddirname":
		if value != "" {
			l.AppendDirname = value
		}
	case "appendonly":
		l.AppendOnly = strings.EqualFold(value, "yes")
	}
}

// bitnamiImage reports whether a container runs a Bitnami-packaged image:
// its environment names the Bitnami app, or its repository sits under a
// bitnami* namespace (bitnami, bitnamilegacy, bitnamisecure, or a mirror
// path such as registry.example/mirror/bitnami/redis).
func bitnamiImage(image string, env []string) bool {
	if envValue(env, "BITNAMI_APP_NAME") != "" {
		return true
	}
	parts := strings.Split(imageRepository(image), "/")
	for _, ns := range parts[:len(parts)-1] {
		if strings.HasPrefix(ns, "bitnami") {
			return true
		}
	}
	return false
}

// redisDefaultLayout is the image's own persistence layout before any
// config file or flag: /data for the official images; for Bitnami,
// /bitnami/<app>/data with AOF on unless *_AOF_ENABLED is "no"; and an
// explicit REDIS_DATA_DIR / VALKEY_DATA_DIR wins.
func redisDefaultLayout(kind DatabaseKind, image string, env []string) RedisDataLayout {
	l := RedisDataLayout{Dir: "/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}
	if bitnamiImage(image, env) {
		app, prefix := "redis", "REDIS"
		if kind == DatabaseValkey {
			app, prefix = "valkey", "VALKEY"
		}
		l.Dir = "/bitnami/" + app + "/data"
		l.AppendOnly = !strings.EqualFold(envValue(env, prefix+"_AOF_ENABLED"), "no")
	}
	if d := envValue(env, "REDIS_DATA_DIR", "VALKEY_DATA_DIR"); path.IsAbs(d) {
		l.Dir = path.Clean(d)
	}
	return l
}

// applyRedisFlags applies the persistence flags from the container's command
// and flag-carrying environment variables; flags override the config file.
func applyRedisFlags(l *RedisDataLayout, env, args []string) {
	tokens := redisFlagTokens(env, args)
	for _, key := range redisLayoutKeys {
		if v, ok := flagValue(tokens, "--"+key); ok {
			l.set(key, v)
		}
	}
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
// command flags, falling back to the image's documented data directory. A
// relative --dir is ignored: it depends on the working directory.
func RedisDataLayoutFor(kind DatabaseKind, image string, env, args []string) RedisDataLayout {
	l := redisDefaultLayout(kind, image, env)
	def := l.Dir
	applyRedisFlags(&l, env, args)
	if !path.IsAbs(l.Dir) {
		l.Dir = def
	}
	l.Dir = path.Clean(l.Dir)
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
// started after the request has completed successfully. A save already in
// progress (BGSAVE refuses a second one) is waited out and the request
// repeated, so the snapshot is never older than the request.
func (h *ContainerHandler) redisBGSave(ctx context.Context, containerID string, c RedisConnection) error {
	deadline := time.Now().Add(redisBGSaveTimeout)
	var before redisPersistence
	for {
		var err error
		if before, err = h.redisInfo(ctx, containerID, c); err != nil {
			return err
		}
		// SCHEDULE queues the save behind a running AOF rewrite instead of
		// refusing it; a running RDB save is still refused.
		reply, err := h.redisReply(ctx, containerID, c, "BGSAVE", "SCHEDULE")
		if err != nil && strings.Contains(err.Error(), "already in progress") {
			if err := h.redisWaitSave(ctx, containerID, c, deadline, func(p redisPersistence) bool { return !p.InProgress }); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !strings.Contains(reply, "Background saving") {
			return fmt.Errorf("BGSAVE: unexpected reply %q", firstLine(reply))
		}
		break
	}
	var failure error
	err := h.redisWaitSave(ctx, containerID, c, deadline, func(now redisPersistence) bool {
		advanced := now.LastSave > before.LastSave
		if before.Saves >= 0 && now.Saves >= 0 {
			advanced = now.Saves > before.Saves
		}
		switch {
		case now.InProgress:
			return false
		case advanced && now.Status != "ok":
			failure = fmt.Errorf("BGSAVE finished with status %q", now.Status)
		case !advanced && now.Status == "err" && before.Status != "err":
			failure = errors.New("BGSAVE failed (rdb_last_bgsave_status:err)")
		}
		return failure != nil || advanced
	})
	if err != nil {
		return err
	}
	return failure
}

// redisWaitSave polls INFO persistence until done reports true, the context
// ends or the deadline passes.
func (h *ContainerHandler) redisWaitSave(ctx context.Context, containerID string, c RedisConnection, deadline time.Time, done func(redisPersistence) bool) error {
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
		if done(now) {
			return nil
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
	v, syncErr := h.runValidatedExec(ctx, req.ContainerID, cmd, env, nil, target, newRDBValidator)
	if syncErr != nil {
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
		if v, err = h.runValidatedExec(ctx, req.ContainerID, []string{"cat", "--", snapshot}, nil, nil, target, newRDBValidator); err != nil {
			return outcome, fmt.Errorf("--rdb failed (%w); reading the BGSAVE snapshot %s failed: %w", syncErr, snapshot, err)
		}
		outcome.Warnings = append(outcome.Warnings,
			fmt.Sprintf("%s --rdb was refused (%v), so the snapshot was taken with BGSAVE instead", c.CLI, syncErr))
	}
	if rv, ok := v.(*RDBValidator); ok && !rv.ChecksumVerified() {
		outcome.Unverified = true
		outcome.Warnings = append(outcome.Warnings,
			"the server saves RDB files without a checksum (rdbchecksum no), so the snapshot's structure was checked but its integrity could not be verified")
	}
	return outcome, nil
}

// RDB framing: a 9-byte header ("REDIS" + 4 version digits, or "VALKEY" + 3
// digits from Valkey 9), and from RDB version 5 an EOF opcode followed by an
// 8-byte little-endian CRC-64 (Jones polynomial, as Redis computes it) of
// every byte before it, or zero when the server runs with rdbchecksum no.
const (
	rdbHeaderLen      = 9
	rdbOpEOF          = 0xff
	rdbChecksumLen    = 8
	rdbMinVersion     = 5
	rdbJonesReflected = 0x95ac9329ac4bc9b5
)

var rdbCRCTable = crc64.MakeTable(rdbJonesReflected)

// rdbCRC64 continues Redis's CRC-64 over p: reflected Jones polynomial, zero
// initial value, no final inversion (Go's crc64 inverts, so the table is
// used directly).
func rdbCRC64(crc uint64, p []byte) uint64 {
	for _, b := range p {
		crc = rdbCRCTable[byte(crc)^b] ^ (crc >> 8)
	}
	return crc
}

// RDBValidator checks an RDB stream as it passes through: the header magic
// and a version of at least 5, the EOF opcode in front of the checksum, and
// the CRC-64 checksum itself when the server wrote one. A truncated or
// corrupted stream fails; RDB versions before 5 (Redis before 2.6) carry no
// checksum and are refused.
type RDBValidator struct {
	w      io.Writer
	n      int64
	header []byte
	crc    uint64
	// tail holds the last bytes seen; all but the final rdbChecksumLen
	// have been folded into crc.
	tail     []byte
	last     byte // the last byte folded into crc
	verified bool
}

// NewRDBValidator returns a validator that passes every byte on to w.
func NewRDBValidator(w io.Writer) *RDBValidator {
	return &RDBValidator{w: w, tail: make([]byte, 0, 2*rdbChecksumLen)}
}

func newRDBValidator(w io.Writer) dumpValidator { return NewRDBValidator(w) }

func (v *RDBValidator) Write(p []byte) (int, error) {
	n, err := v.w.Write(p)
	b := p[:n]
	v.n += int64(n)
	if need := rdbHeaderLen - len(v.header); need > 0 {
		v.header = append(v.header, b[:min(need, len(b))]...)
	}
	// Fold everything except the newest rdbChecksumLen bytes into the CRC.
	if len(b) >= rdbChecksumLen {
		v.fold(v.tail)
		v.fold(b[:len(b)-rdbChecksumLen])
		v.tail = append(v.tail[:0], b[len(b)-rdbChecksumLen:]...)
		return n, err
	}
	v.tail = append(v.tail, b...)
	if extra := len(v.tail) - rdbChecksumLen; extra > 0 {
		v.fold(v.tail[:extra])
		v.tail = append(v.tail[:0], v.tail[extra:]...)
	}
	return n, err
}

func (v *RDBValidator) fold(p []byte) {
	if len(p) > 0 {
		v.crc = rdbCRC64(v.crc, p)
		v.last = p[len(p)-1]
	}
}

func (v *RDBValidator) finish() error { return v.Finish() }

// ChecksumVerified reports whether Finish verified a checksum; false for a
// snapshot saved without one.
func (v *RDBValidator) ChecksumVerified() bool { return v.verified }

// Finish reports whether the bytes written form a complete, intact RDB.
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
	if version < rdbMinVersion {
		return fmt.Errorf("RDB version %d predates checksums (Redis 2.6) and cannot be verified", version)
	}
	if v.n < rdbHeaderLen+1+rdbChecksumLen || v.last != rdbOpEOF {
		return fmt.Errorf("RDB snapshot is truncated: no end-of-file marker after %d bytes", v.n)
	}
	sum := binary.LittleEndian.Uint64(v.tail)
	if sum == 0 {
		return nil // saved with rdbchecksum no
	}
	if sum != v.crc {
		return fmt.Errorf("RDB snapshot is corrupt or truncated: checksum %016x does not match %016x", sum, v.crc)
	}
	v.verified = true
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

// validRedisFileName reports whether name is a plain file name: no path, no
// control characters, not "." or "..".
func validRedisFileName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`) && !strings.ContainsFunc(name, isControlRune)
}

// PlaceRedisRDB writes the RDB snapshot read from rdb into dataDir as
// layout.DBFilename, for a server that has not started yet to load.
//
// dataDir is resolved and pinned: every file operation goes through an
// os.Root opened on the resolved directory without following symlinks, so a
// link swapped into the path cannot redirect the write. It refuses — Placed
// false with a Reason, not an error — when the file name is not a plain
// name, when AOF is enabled or AOF files exist (the server would rebuild its
// data from them and ignore dump.rdb, and overwriting AOF state is never
// safe), or when something other than a regular file holds the name. The
// snapshot is validated while it is written to a private temporary file and
// renamed into place only when complete, keeping the existing file's owner
// and mode (or the directory's owner and 0644 when there is none).
func PlaceRedisRDB(dataDir string, layout RedisDataLayout, rdb io.Reader) (RedisPlacement, error) {
	name := layout.DBFilename
	if !validRedisFileName(name) {
		return RedisPlacement{Reason: fmt.Sprintf("the RDB file name %q is not a plain file name", name)}, nil
	}
	if layout.AppendOnly {
		return RedisPlacement{Reason: fmt.Sprintf("AOF persistence is enabled (appendonly yes); the server rebuilds its data from the AOF and would ignore %s", name)}, nil
	}
	if !restorePathSafe(dataDir) {
		return RedisPlacement{}, fmt.Errorf("unsafe Redis data directory %q", dataDir)
	}
	resolved, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return RedisPlacement{}, fmt.Errorf("reading the Redis data directory: %w", err)
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return RedisPlacement{Reason: fmt.Sprintf("the Redis data directory %s is not a directory", dataDir)}, nil
	}
	root, err := safepath.OpenPinnedDir(resolved)
	if err != nil {
		return RedisPlacement{}, fmt.Errorf("opening the Redis data directory: %w", err)
	}
	defer root.Close()

	for _, aof := range []string{layout.AppendFilename, layout.AppendDirname, "appendonly.aof", "appendonlydir"} {
		if !validRedisFileName(aof) {
			continue
		}
		if _, err := root.Lstat(aof); err == nil {
			return RedisPlacement{Reason: fmt.Sprintf(
				"AOF persistence files (%s) are present in %s; the server rebuilds its data from them and would ignore %s, "+
					"and Vault never overwrites AOF state", aof, dataDir, name)}, nil
		}
	}
	dirInfo, err := root.Stat(".")
	if err != nil {
		return RedisPlacement{}, fmt.Errorf("reading the Redis data directory: %w", err)
	}
	dest := filepath.Join(resolved, name)
	uid, gid := fileOwner(dirInfo)
	mode := os.FileMode(0o644)
	if existing, err := root.Lstat(name); err == nil {
		if !existing.Mode().IsRegular() {
			return RedisPlacement{Reason: fmt.Sprintf("%s exists and is not a regular file", dest)}, nil
		}
		uid, gid = fileOwner(existing)
		mode = existing.Mode().Perm()
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpName := ".vault-restore-" + hex.EncodeToString(rnd[:]) + ".rdb"
	tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return RedisPlacement{}, fmt.Errorf("staging the RDB snapshot: %w", err)
	}
	defer func() { _ = root.Remove(tmpName) }()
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
	if err := root.Chmod(tmpName, mode); err != nil {
		return RedisPlacement{}, fmt.Errorf("setting the RDB snapshot's mode: %w", err)
	}
	if uid >= 0 && gid >= 0 {
		_ = root.Lchown(tmpName, uid, gid) // best-effort: needs root, which the daemon has
	}
	if err := root.Rename(tmpName, name); err != nil {
		return RedisPlacement{}, fmt.Errorf("placing the RDB snapshot: %w", err)
	}
	return RedisPlacement{Placed: true, Path: dest}, nil
}

// hostMount is a host source backing a container path.
type hostMount struct{ Source, Target string }

// containerHostPath maps a path inside the restored container to the host
// path backing it and the mount source that provides it, from the
// container's (already rewritten) binds and the restore's own mount targets.
// ok is false when no mount covers the path.
func containerHostPath(containerPath string, binds []string, mounts []hostMount) (hostPath, source string, ok bool) {
	hostPath, source, _, ok = matchContainerMount(containerPath, binds, mounts)
	return hostPath, source, ok
}

// matchContainerMount is containerHostPath that also returns the container
// destination of the mount that holds containerPath.
func matchContainerMount(containerPath string, binds []string, mounts []hostMount) (hostPath, source, dest string, ok bool) {
	cp := path.Clean(containerPath)
	bestLen := -1
	consider := func(src, dst string) {
		// A named volume in Binds ("appvol:/data") has no host path; the
		// restore's mount list supplies one.
		if !filepath.IsAbs(src) || dst == "" {
			return
		}
		dst = path.Clean(dst)
		rel, ok := strings.CutPrefix(cp, dst)
		if !ok || (rel != "" && !strings.HasPrefix(rel, "/") && dst != "/") {
			return
		}
		if len(dst) > bestLen {
			hostPath, source, dest, bestLen = filepath.Join(src, filepath.FromSlash(rel)), filepath.Clean(src), dst, len(dst)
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
	return hostPath, source, dest, bestLen >= 0
}

// restoredHostPath maps containerPath to the host path a restored mount
// gives it, under the same rules an in-place volume restore follows: the
// mount source and the path must both be in-place restore locations
// (safepath.CheckVolumeTarget, checked as written and resolved), and the
// path, symlinks resolved, must stay inside the resolved mount source. It
// returns the resolved host path, or a reason when any rule fails.
func restoredHostPath(containerPath string, binds []string, mounts []hostMount) (string, string) {
	hostPath, source, ok := containerHostPath(containerPath, binds, mounts)
	if !ok {
		return "", fmt.Sprintf("no restored mount holds %s", containerPath)
	}
	for _, p := range []string{source, hostPath} {
		if _, err := safepath.CheckVolumeTarget(p); err != nil {
			return "", fmt.Sprintf("Vault does not write there during a restore (%v)", err)
		}
	}
	resolvedSource, err := evalExistingPrefix(source)
	if err != nil {
		return "", fmt.Sprintf("resolving %s failed: %v", source, err)
	}
	resolved, err := evalExistingPrefix(hostPath)
	if err != nil {
		return "", fmt.Sprintf("resolving %s failed: %v", hostPath, err)
	}
	if !pathWithin(resolvedSource, resolved) {
		return "", fmt.Sprintf("%s leads outside its mount %s through a symlink", hostPath, source)
	}
	return resolved, ""
}

// redisConfigMaxBytes bounds the server config file Vault reads.
const redisConfigMaxBytes = 1 << 20

// redisConfigFiles returns the config file the server is started with: the
// first argument after redis-server/valkey-server when it is not a flag, or
// a leading *.conf argument (the official images' entrypoints prepend the
// server for one). For a Bitnami image with no explicit file it returns,
// as optional, the files Bitnami reads from its mounted-etc directory when
// one is mounted: a full config, else an overrides file.
func redisConfigFiles(kind DatabaseKind, image string, env, args []string) (files []string, optional bool) {
	tokens := argTokens(args)
	for i, tok := range tokens {
		if base := path.Base(tok); base == "redis-server" || base == "valkey-server" {
			if i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
				return []string{tokens[i+1]}, false
			}
			return nil, false
		}
	}
	if len(tokens) > 0 && strings.HasSuffix(tokens[0], ".conf") {
		return []string{tokens[0]}, false
	}
	if bitnamiImage(image, env) {
		app := "redis"
		if kind == DatabaseValkey {
			app = "valkey"
		}
		dir := "/opt/bitnami/" + app + "/mounted-etc/"
		return []string{dir + app + ".conf", dir + "overrides.conf"}, true
	}
	return nil, false
}

// applyRedisConfig applies the persistence directives of a redis.conf. An
// include directive is refused: the included file could change them.
func applyRedisConfig(l *RedisDataLayout, conf string) error {
	for line := range strings.Lines(conf) {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		key := strings.ToLower(fields[0])
		if key == "include" {
			return errors.New("it includes other config files")
		}
		if len(fields) < 2 || !slices.Contains(redisLayoutKeys, key) {
			continue
		}
		l.set(key, strings.Trim(strings.Join(fields[1:], " "), `"'`))
	}
	return nil
}

// readRestoredFile reads a small file inside the restored container through
// the same mount rules as placement. absent is true, with a reason, when no
// restored mount holds the path or the file does not exist.
func readRestoredFile(containerPath string, binds []string, mounts []hostMount) (data []byte, reason string, absent bool) {
	if _, _, ok := containerHostPath(containerPath, binds, mounts); !ok {
		return nil, "no restored mount holds " + containerPath, true
	}
	hostPath, reason := restoredHostPath(containerPath, binds, mounts)
	if reason != "" {
		return nil, reason, false
	}
	root, err := safepath.OpenPinnedDir(filepath.Dir(hostPath))
	if err != nil {
		return nil, fmt.Sprintf("opening %s failed: %v", filepath.Dir(hostPath), err), errors.Is(err, fs.ErrNotExist)
	}
	defer root.Close()
	name := filepath.Base(hostPath)
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > redisConfigMaxBytes {
		return nil, fmt.Sprintf("%s is not a readable regular file", hostPath), errors.Is(err, fs.ErrNotExist)
	}
	b, err := root.ReadFile(name)
	if err != nil {
		return nil, fmt.Sprintf("reading %s failed: %v", hostPath, err), false
	}
	return b, "", false
}

// redisPlacementLayout works out the restored server's persistence layout
// for placing a snapshot: the image defaults, then the config file the
// server is started with (read from the restored mounts), then its flags,
// with a relative dir resolved against the working directory. A reason is
// returned when the layout cannot be known with confidence — the config file
// is not on a restored mount or cannot be read — so the snapshot is
// preserved instead of placed where the server may ignore it.
func redisPlacementLayout(r dumpReplay, binds []string, mounts []hostMount) (RedisDataLayout, string) {
	l := redisDefaultLayout(r.Kind, r.Image, r.Env)
	files, optional := redisConfigFiles(r.Kind, r.Image, r.Env, r.Args)
	for _, file := range files {
		conf, reason, absent := readRestoredFile(file, binds, mounts)
		if absent && optional {
			continue
		}
		if reason != "" {
			return l, fmt.Sprintf("the server reads its configuration from %s, which Vault cannot read (%s), so it cannot tell whether AOF is enabled", file, reason)
		}
		if err := applyRedisConfig(&l, string(conf)); err != nil {
			return l, fmt.Sprintf("the server's configuration %s cannot be checked for AOF settings: %v", file, err)
		}
		break
	}
	applyRedisFlags(&l, r.Env, r.Args)
	if !path.IsAbs(l.Dir) {
		if !path.IsAbs(r.WorkingDir) {
			return l, fmt.Sprintf("the data directory %q is relative and the container has no working directory", l.Dir)
		}
		l.Dir = path.Join(r.WorkingDir, l.Dir)
	}
	l.Dir = path.Clean(l.Dir)
	return l, ""
}

// placeDumpBeforeStart places a Redis/Valkey snapshot into the restored data
// directory before the container starts. placed reports success; otherwise
// reason says why the dump is preserved beside appdata instead. wrote, when
// set, reports whether the restore wrote a mount (by container destination)
// whole: the snapshot never goes into a mount it left alone, such as one
// excluded at backup or outside the selected files.
func placeDumpBeforeStart(ctx context.Context, itemName string, r dumpReplay, dumpPath string, binds []string, mounts []hostMount, wrote func(dest string) bool) (placed bool, reason string) {
	notPlaced := func(why string) (bool, string) {
		log.Printf("engine: %s: WARNING %s snapshot not placed: %s", itemName, r.Kind, why)
		return false, why
	}
	layout, why := redisPlacementLayout(r, binds, mounts)
	if why != "" {
		return notPlaced(why)
	}
	if layout.AppendOnly {
		return notPlaced("AOF persistence is enabled (appendonly yes); the server rebuilds its data from the AOF and would ignore the snapshot")
	}
	if !validRedisFileName(layout.DBFilename) {
		return notPlaced(fmt.Sprintf("the RDB file name %q is not a plain file name", layout.DBFilename))
	}
	if _, _, dest, ok := matchContainerMount(layout.Dir, binds, mounts); ok && wrote != nil && !wrote(dest) {
		return notPlaced(fmt.Sprintf("this restore did not write the mount %s that holds the %s data directory %s", dest, r.Kind, layout.Dir))
	}
	hostDir, why := restoredHostPath(layout.Dir, binds, mounts)
	if why != "" {
		return notPlaced(fmt.Sprintf("the %s data directory %s: %s", r.Kind, layout.Dir, why))
	}
	f, err := os.Open(dumpPath) // #nosec G304 -- path derived from the restore staging directory
	if err != nil {
		return notPlaced(fmt.Sprintf("opening the dump failed: %v", err))
	}
	defer f.Close()
	reader, closeReader, err := detectingReader(f)
	if err != nil {
		return notPlaced(fmt.Sprintf("decompressing the dump failed: %v", err))
	}
	defer func() { _ = closeReader() }()
	res, err := PlaceRedisRDB(hostDir, layout, ctxReader{ctx: ctx, r: reader})
	if err != nil {
		return notPlaced(fmt.Sprintf("placing the snapshot failed: %v", err))
	}
	if !res.Placed {
		return notPlaced(res.Reason)
	}
	log.Printf("engine: %s: %s snapshot placed at %s for the server to load at start-up", itemName, r.Kind, res.Path)
	return true, ""
}

// redisDataMount returns the container path of the mount that the restored
// container keeps its Redis/Valkey snapshot in, or "" when it has none. The data
// was then in the container itself or in an anonymous volume, and the Database
// Dump is the only copy of it (#1096).
func redisDataMount(layout RedisDataLayout, inspect restoreInspect) string {
	return mountHolding(path.Join(layout.Dir, layout.DBFilename), inspect)
}

// mountHolding returns the container path of the innermost mount that holds
// containerPath in the restored container, or "".
//
// It counts every mount that the container is created with, whatever its source.
// A volume can be named in the binds alone, and it can hold live data.
func mountHolding(containerPath string, inspect restoreInspect) string {
	held := ""
	consider := func(dest string) {
		if dest = path.Clean(dest); pathWithin(dest, containerPath) && len(dest) > len(held) {
			held = dest
		}
	}
	for _, b := range inspect.HostConfig.Binds {
		if parts := strings.SplitN(b, ":", 3); len(parts) >= 2 {
			consider(parts[1])
		}
	}
	for _, m := range inspect.HostConfig.Mounts {
		if m.Type != mounttypes.TypeTmpfs && restorableVolume(string(m.Type), m.Source) {
			consider(m.Target)
		}
	}
	for _, m := range inspect.Mounts {
		if backupableMount(m.Type) && restorableVolume(m.Type, m.Name) {
			consider(m.Destination)
		}
	}
	return held
}

// copyDumpIntoContainer copies a Redis/Valkey snapshot into the data directory of
// a created container that has not started, when redisDataMount finds no mount.
// It returns why it did not, or "".
func (h *ContainerHandler) copyDumpIntoContainer(ctx context.Context, containerID string, layout RedisDataLayout, dumpPath string, tmpfs map[string]string) string {
	switch {
	case layout.AppendOnly:
		return "AOF persistence is enabled (appendonly yes), so the server would ignore the snapshot"
	case !validRedisFileName(layout.DBFilename):
		return fmt.Sprintf("the RDB file name %q is not a plain file name", layout.DBFilename)
	}
	for dir := range tmpfs {
		if pathWithin(path.Clean(dir), layout.Dir) {
			return fmt.Sprintf("the data directory %s is kept in memory", layout.Dir)
		}
	}
	// Docker follows a link in the image, which can lead into a mount that the
	// restore left alone. The container has not started, so nothing changes it.
	for dir := layout.Dir; dir != "/"; dir = path.Dir(dir) {
		stat, err := h.cli.ContainerStatPath(ctx, containerID, client.ContainerStatPathOptions{Path: dir})
		if err != nil {
			return fmt.Sprintf("checking %s in the container failed: %v", dir, err)
		}
		if !stat.Stat.Mode.IsDir() {
			return fmt.Sprintf("%s in the container is a link or not a directory", dir)
		}
	}
	// The archive has to name the size first, so the snapshot is read twice.
	size, err := validatedRDB(ctx, dumpPath, io.Discard)
	if err != nil {
		return fmt.Sprintf("the snapshot cannot be used: %v", err)
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tw := tar.NewWriter(pw)
		// Any user can read it, because the server's user is not known here. The
		// official images hand it to that user when they start.
		err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: layout.DBFilename, Mode: 0o644, Size: size, ModTime: time.Now()})
		if err == nil {
			_, err = validatedRDB(ctx, dumpPath, tw)
		}
		if err == nil {
			err = tw.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	_, err = h.cli.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{DestinationPath: layout.Dir, Content: pr})
	_ = pr.Close() // ends the writer when Docker did not read everything
	<-done
	if err != nil {
		return fmt.Sprintf("copying the snapshot into the container failed: %v", err)
	}
	return ""
}

// validatedRDB writes the snapshot at dumpPath to w, uncompressed, and returns its
// size. It fails when the snapshot is not complete and intact.
func validatedRDB(ctx context.Context, dumpPath string, w io.Writer) (int64, error) {
	f, err := os.Open(dumpPath) // #nosec G304 -- path derived from the restore staging directory
	if err != nil {
		return 0, err
	}
	defer f.Close()
	reader, closeReader, err := detectingReader(f)
	if err != nil {
		return 0, fmt.Errorf("decompressing it: %w", err)
	}
	defer func() { _ = closeReader() }()
	v := NewRDBValidator(w)
	n, err := io.Copy(v, ctxReader{ctx: ctx, r: reader})
	if err != nil {
		return n, err
	}
	return n, v.Finish()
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

// restoredHostMounts lists the host paths the restore itself wrote or set up
// for the recreated container: its structured bind mounts and, for each
// named volume, the target the volume restore wrote (volumeRestoreTarget) —
// never a path taken from the backup without that mapping. Placement still
// applies restoredHostPath's rules to each.
func restoredHostMounts(mounts []mounttypes.Mount, inspect restoreInspect, restoreDest string) []hostMount {
	out := make([]hostMount, 0, len(mounts)+len(inspect.Mounts))
	for _, m := range mounts {
		if m.Type == mounttypes.TypeBind {
			out = append(out, hostMount{Source: m.Source, Target: m.Target})
		}
	}
	for _, m := range inspect.Mounts {
		if m.Type != string(mounttypes.TypeVolume) {
			continue
		}
		target, err := volumeRestoreTarget(restoreDest, m.Type, m.Name, m.Source)
		if err != nil {
			continue
		}
		out = append(out, hostMount{Source: target, Target: m.Destination})
	}
	return out
}

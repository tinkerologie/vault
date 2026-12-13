package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MongoDB Database Dumps (#792).
//
// mongodump --archive streams one archive to stdout. Credentials never reach
// argv: they go into an ephemeral --config YAML file inside the container,
// which mongodump/mongorestore read for their sensitive options (password and
// uri). The file's single line is sent on the exec's stdin and written by a
// shell builtin, so it is not on any command line either; the wrapper removes
// it when the tool exits, and Vault removes it again with a separate exec
// that runs even when the dump was cancelled or failed.

// MongoConnection is how Vault reaches a mongod from inside its own
// container. Password is a secret: never log it or put it on argv.
type MongoConnection struct {
	// Port is the mongod port, 0 for the default (27017).
	Port     int
	User     string
	Password string
	// AuthDB is the authentication database for User.
	AuthDB string
	// Database scopes the dump to one database. Set when only an
	// application user's credentials are available: that user cannot read
	// the whole server, and an --oplog dump needs it to.
	Database string
}

// Authenticated reports whether the connection carries credentials.
func (c MongoConnection) Authenticated() bool { return c.User != "" && c.Password != "" }

// MongoConnectionFor extracts connection details from a MongoDB container's
// environment and Entrypoint+Cmd. Credentials are optional: with none, the
// tools connect unauthenticated, which a server without --auth accepts.
//
//   - official image: MONGO_INITDB_ROOT_USERNAME / MONGO_INITDB_ROOT_PASSWORD
//   - Bitnami: MONGODB_ROOT_USER (default "root") / MONGODB_ROOT_PASSWORD,
//     else MONGODB_USERNAME / MONGODB_PASSWORD / MONGODB_DATABASE
//   - port: --port in the command, else MONGODB_PORT_NUMBER
func MongoConnectionFor(env, args []string) MongoConnection {
	var c MongoConnection
	tokens := argTokens(args)
	if p, ok := flagValue(tokens, "--port"); ok {
		c.Port = portValue(p)
	}
	if c.Port == 0 {
		c.Port = portValue(envValue(env, "MONGODB_PORT_NUMBER"))
	}
	if user, pw := envValue(env, "MONGO_INITDB_ROOT_USERNAME"), envValue(env, "MONGO_INITDB_ROOT_PASSWORD"); user != "" && pw != "" {
		c.User, c.Password, c.AuthDB = user, pw, "admin"
		return c
	}
	if pw := envValue(env, "MONGODB_ROOT_PASSWORD"); pw != "" {
		user := envValue(env, "MONGODB_ROOT_USER")
		if user == "" {
			user = "root"
		}
		c.User, c.Password, c.AuthDB = user, pw, "admin"
		return c
	}
	user, pw, database := envValue(env, "MONGODB_USERNAME"), envValue(env, "MONGODB_PASSWORD"), envValue(env, "MONGODB_DATABASE")
	if user != "" && pw != "" && database != "" {
		c.User, c.Password, c.AuthDB, c.Database = user, pw, database, database
	}
	return c
}

// configLine renders the --config YAML as one line (a flow mapping), so the
// wrapper can read it with a single `read`. The username, host and port go
// in the uri so that argv names no account; the password is a separate key,
// as the tools require.
func (c MongoConnection) configLine() (string, error) {
	if strings.ContainsFunc(c.Password, isControlRune) || strings.ContainsFunc(c.User, isControlRune) {
		return "", errors.New("the MongoDB credentials contain a control character and cannot be passed safely")
	}
	port := c.Port
	if port == 0 {
		port = 27017
	}
	q := url.Values{}
	q.Set("authSource", c.AuthDB)
	// The server is reached directly: a replica set's advertised member
	// names may not resolve from inside the container.
	q.Set("directConnection", "true")
	uri := fmt.Sprintf("mongodb://%s@localhost:%d/?%s", url.PathEscape(c.User), port, q.Encode())
	return "{uri: " + yamlSingleQuoted(uri) + ", password: " + yamlSingleQuoted(c.Password) + "}\n", nil
}

func isControlRune(r rune) bool { return r < 0x20 || r == 0x7f }

// yamlSingleQuoted quotes s as a YAML single-quoted scalar, in which the only
// escape is a doubled quote.
func yamlSingleQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// mongoToolScript runs a database tool ("$@") with an ephemeral --config
// file at $1, filled from the first line of stdin. With $1 empty the tool
// runs without one. Not exec'd, so the shell survives to remove the file;
// noclobber refuses to write through anything already at the path.
const mongoToolScript = `f="$1"; shift
if [ -z "$f" ]; then "$@"; exit $?; fi
umask 077
trap 'rm -f "$f"' EXIT
trap 'rm -f "$f"; exit 129' HUP
trap 'rm -f "$f"; exit 130' INT
trap 'rm -f "$f"; exit 141' PIPE
trap 'rm -f "$f"; exit 143' TERM
IFS= read -r line || { echo "vault: no tool configuration on stdin" >&2; exit 2; }
set -C
printf '%s\n' "$line" > "$f" || exit 2
set +C
line=
"$@" --config="$f"; rc=$?
rm -f "$f"
exit $rc`

// mongoShellScript runs mongosh, or the legacy mongo shell on images that
// predate it.
const mongoShellScript = `if command -v mongosh >/dev/null 2>&1; then exec mongosh --quiet --norc "$@"; fi
if command -v mongo >/dev/null 2>&1; then exec mongo --quiet --norc "$@"; fi
echo "neither mongosh nor mongo is installed in the container" >&2; exit 127`

// mongoHelloJS reads the server's role from hello (isMaster on servers and
// shells that predate it). hello needs no authentication — drivers send it
// before they authenticate — so the probe never handles credentials. In the
// legacy shell db.hello is a collection, not a function.
const mongoHelloJS = `var h = (typeof db.hello === "function") ? db.hello() : db.isMaster();`

// mongoTopologyJS prints the topology marker parsed by parseMongoTopology.
const mongoTopologyJS = mongoHelloJS + ` print("vault-topology:" + (h.setName ? "replset:" + h.setName : (h.msg === "isdbgrid" ? "mongos" : "standalone")));`

// mongoReadyJS exits non-zero until the server can take writes: a restored
// replica-set member has to elect itself primary before mongorestore can
// write to it.
const mongoReadyJS = mongoHelloJS + ` if (h.setName && !(h.isWritablePrimary || h.ismaster)) { quit(1); } print("vault-ready");`

const mongoTopologyMarker = "vault-topology:"

func mongoShellCommand(c MongoConnection, js string) []string {
	cmd := []string{"sh", "-c", mongoShellScript, "sh"}
	if c.Port != 0 {
		cmd = append(cmd, "--port", strconv.Itoa(c.Port))
	}
	return append(cmd, "--eval", js)
}

// parseMongoTopology returns the replica-set name from a topology probe's
// output ("" for a standalone server or mongos), and whether a marker was
// found at all.
func parseMongoTopology(out string) (setName string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		rest, found := strings.CutPrefix(strings.TrimSpace(line), mongoTopologyMarker)
		if !found {
			continue
		}
		name, replset := strings.CutPrefix(rest, "replset:")
		if replset {
			return name, true
		}
		return "", true
	}
	return "", false
}

// MongoReplicaSet probes the server's topology and returns its replica-set
// name, "" for a standalone server or mongos.
func (h *ContainerHandler) MongoReplicaSet(ctx context.Context, containerID string, c MongoConnection) (string, error) {
	out, err := h.execOutput(ctx, containerID, mongoShellCommand(c, mongoTopologyJS), nil, nil, execProbeLimit)
	if err != nil {
		return "", fmt.Errorf("probing replica-set topology: %w", err)
	}
	name, ok := parseMongoTopology(out)
	if !ok {
		return "", errors.New("probing replica-set topology: the shell printed no topology")
	}
	return name, nil
}

// runMongoTool runs a MongoDB database tool with c's credentials in an
// ephemeral --config file. stdout receives the tool's output; extraStdin,
// when non-nil, follows the configuration line on the tool's stdin.
func (h *ContainerHandler) runMongoTool(ctx context.Context, containerID string, c MongoConnection, tool []string, extraStdin io.Reader, stdout io.Writer) error {
	if !c.Authenticated() {
		cmd := append([]string{"sh", "-c", mongoToolScript, "sh", ""}, tool...)
		if c.Port != 0 {
			cmd = append(cmd, "--port="+strconv.Itoa(c.Port))
		}
		return h.execInContainer(ctx, containerID, cmd, nil, extraStdin, stdout)
	}
	line, err := c.configLine()
	if err != nil {
		return err
	}
	path := ephemeralContainerPath("vault-mongo-", ".yaml")
	defer h.removeContainerFile(ctx, containerID, path)
	var stdin io.Reader = strings.NewReader(line)
	if extraStdin != nil {
		stdin = io.MultiReader(stdin, extraStdin)
	}
	cmd := append([]string{"sh", "-c", mongoToolScript, "sh", path}, tool...)
	return h.execInContainer(ctx, containerID, cmd, nil, stdin, stdout)
}

// dumpMongo captures a mongodump archive into target.
func (h *ContainerHandler) dumpMongo(ctx context.Context, req LiveDumpRequest, target *dumpTarget) (execDumpOutcome, error) {
	var outcome execDumpOutcome
	c := MongoConnectionFor(req.Env, req.Args)

	// Probe first: --oplog makes the dump point-in-time on a replica set
	// but fails outright on a standalone server.
	setName, probeErr := h.MongoReplicaSet(ctx, req.ContainerID, c)
	switch {
	case probeErr != nil:
		outcome.Warnings = append(outcome.Warnings,
			fmt.Sprintf("could not determine the MongoDB topology, so the dump was taken without --oplog: %v", probeErr))
	case setName != "" && c.Database != "":
		outcome.Warnings = append(outcome.Warnings,
			fmt.Sprintf("only the application user's credentials are available, so only database %q was dumped and without --oplog; "+
				"set the root credentials on the container for a point-in-time dump of the whole server", c.Database))
	case setName != "":
		outcome.Oplog = true
	}
	if probeErr == nil && setName == "" && c.Database != "" {
		outcome.Warnings = append(outcome.Warnings,
			fmt.Sprintf("only the application user's credentials are available, so only database %q was dumped", c.Database))
	}

	tool := []string{"mongodump", "--archive"}
	if outcome.Oplog {
		tool = append(tool, "--oplog")
	}
	if c.Database != "" {
		tool = append(tool, "--db="+c.Database)
	}
	authNote := "unauthenticated"
	if c.Authenticated() {
		authNote = fmt.Sprintf("as user %q", c.User)
	}
	log.Printf("engine: %s: taking a mongodb archive dump %s (oplog: %t)", req.ItemName, authNote, outcome.Oplog)

	w, err := target.begin()
	if err != nil {
		return outcome, err
	}
	v := NewMongoArchiveValidator(w)
	if err := h.runMongoTool(ctx, req.ContainerID, c, tool, nil, v); err != nil {
		return outcome, err
	}
	if err := v.finish(); err != nil {
		return outcome, err
	}
	return outcome, nil
}

// mongoReadyTimeout and mongoReadyPoll bound waiting for a restored server.
var (
	mongoReadyTimeout = databaseReadyTimeout
	mongoReadyPoll    = databaseReadyPoll
)

// WaitForMongoReady blocks until the server answers hello and, on a replica
// set, is the writable primary — or the timeout expires.
func (h *ContainerHandler) WaitForMongoReady(ctx context.Context, containerID string, c MongoConnection) error {
	deadline := time.Now().Add(mongoReadyTimeout)
	var lastErr error
	for {
		out, err := h.execOutput(ctx, containerID, mongoShellCommand(c, mongoReadyJS), nil, nil, execProbeLimit)
		if err == nil && strings.Contains(out, "vault-ready") {
			return nil
		}
		if err == nil {
			err = errors.New("the server did not report ready")
		}
		lastErr = err
		if time.Now().After(deadline) {
			return fmt.Errorf("database not ready after %s: %w", mongoReadyTimeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(mongoReadyPoll):
		}
	}
}

// ReplayMongoArchive restores a mongodump archive read from archive into the
// running server with `mongorestore --archive --drop`, adding --oplogReplay
// when the archive captured the oplog. The caller bounds ctx.
func (h *ContainerHandler) ReplayMongoArchive(ctx context.Context, containerID string, c MongoConnection, archive io.Reader, oplog bool) error {
	tool := []string{"mongorestore", "--archive", "--drop"}
	if oplog {
		tool = append(tool, "--oplogReplay")
	}
	return h.runMongoTool(ctx, containerID, c, tool, archive, io.Discard)
}

// Mongo archive format (mongo-tools common/archive): the magic number, then
// blocks of one header BSON document, zero or more body documents and a
// 0xFFFFFFFF terminator. The first block is the prelude.
const (
	mongoArchiveMagic   uint32 = 0x8199e26d
	mongoArchiveTerm    uint32 = 0xffffffff
	mongoMinBSONSize           = 5
	mongoMaxBSONSize           = 16 << 20
	mongoArchiveMinSize        = 4 + mongoMinBSONSize + 4
)

// MongoArchiveValidator checks a mongodump archive's framing as it streams,
// the way mongorestore's parser reads it: the magic number, every document a
// length-prefixed BSON document of a legal size ending in a null byte, every
// block opened by a header document and closed by a terminator, and the
// stream ending on a block boundary. A truncated or interleaved archive fails.
type MongoArchiveValidator struct {
	w io.Writer

	n         int64
	head      [4]byte // pending length/terminator or magic bytes
	headLen   int
	remaining int64 // bytes left of the current document
	lastByte  byte
	inBlock   bool // a header has been read and the terminator not yet
	blocks    int
	err       error
}

// NewMongoArchiveValidator returns a validator that passes every byte on to w.
func NewMongoArchiveValidator(w io.Writer) *MongoArchiveValidator {
	return &MongoArchiveValidator{w: w}
}

func (v *MongoArchiveValidator) Write(p []byte) (int, error) {
	n, err := v.w.Write(p)
	v.scan(p[:n])
	return n, err
}

func (v *MongoArchiveValidator) scan(p []byte) {
	for len(p) > 0 && v.err == nil {
		if v.remaining > 0 {
			take := min(int64(len(p)), v.remaining)
			v.lastByte = p[take-1]
			v.remaining -= take
			v.n += take
			p = p[take:]
			if v.remaining == 0 && v.lastByte != 0 {
				v.err = fmt.Errorf("BSON document ending at byte %d does not end with a null byte", v.n)
			}
			continue
		}
		take := min(len(p), 4-v.headLen)
		copy(v.head[v.headLen:], p[:take])
		v.headLen += take
		v.n += int64(take)
		p = p[take:]
		if v.headLen < 4 {
			continue
		}
		v.headLen = 0
		word := binary.LittleEndian.Uint32(v.head[:])
		switch {
		case v.n == 4:
			if word != mongoArchiveMagic {
				v.err = errors.New("missing the mongodump archive magic number")
			}
		case word == mongoArchiveTerm:
			if !v.inBlock {
				v.err = fmt.Errorf("terminator without a block header at byte %d", v.n-4)
			}
			v.inBlock = false
			v.blocks++
		default:
			if word < mongoMinBSONSize || word > mongoMaxBSONSize {
				v.err = fmt.Errorf("%d at byte %d is neither a BSON document length nor a terminator", word, v.n-4)
				continue
			}
			v.inBlock = true
			v.remaining = int64(word) - 4
		}
	}
}

func (v *MongoArchiveValidator) finish() error {
	return v.Finish()
}

// Finish reports whether the bytes written form a complete archive.
func (v *MongoArchiveValidator) Finish() error {
	switch {
	case v.err != nil:
		return fmt.Errorf("not a valid mongodump archive: %w", v.err)
	case v.n == 0:
		return errors.New("the dump was empty")
	case v.n < mongoArchiveMinSize || v.blocks == 0:
		return fmt.Errorf("not a valid mongodump archive: only %d bytes", v.n)
	case v.inBlock || v.remaining > 0 || v.headLen > 0:
		return fmt.Errorf("not a valid mongodump archive: truncated after %d bytes", v.n)
	}
	return nil
}

// ValidateMongoArchive reads r to the end and checks it is a complete
// mongodump archive, returning its size.
func ValidateMongoArchive(r io.Reader) (int64, error) {
	v := NewMongoArchiveValidator(io.Discard)
	if _, err := io.Copy(v, r); err != nil {
		return v.n, err
	}
	return v.n, v.Finish()
}

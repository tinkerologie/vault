package engine

import (
	"bytes"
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
// argv and are never written to a file: the tools read their sensitive
// options (password and uri) from --config, and Vault points --config at
// /dev/fd/3, a pipe the wrapper fills with a shell builtin from the first
// line of the exec's stdin. Database tools older than 100.3.0 have no
// --config; for an authenticated server the dump then fails soft with a
// message saying so, because those tools take a password only on argv.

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
// as the tools require. The username is escaped by the URI userinfo rules,
// so "@", ":" and "/" in it survive.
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
	uri := url.URL{Scheme: "mongodb", User: url.User(c.User), Host: "localhost:" + strconv.Itoa(port), Path: "/", RawQuery: q.Encode()}
	return "{uri: " + yamlSingleQuoted(uri.String()) + ", password: " + yamlSingleQuoted(c.Password) + "}\n", nil
}

func isControlRune(r rune) bool { return r < 0x20 || r == 0x7f }

// yamlSingleQuoted quotes s as a YAML single-quoted scalar, in which the only
// escape is a doubled quote.
func yamlSingleQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// mongoToolAuth is the wrapper's first argument when the tool needs the
// configuration line; an empty first argument runs the tool without one.
const mongoToolAuth = "auth"

// mongoToolScript runs a database tool ("$@"). With $1 set it reads the
// first line of stdin and hands it to the tool as --config=/dev/fd/3 through
// a pipe: the line is written by the printf builtin, so it is on no command
// line and in no file. The rest of stdin (an archive to restore) stays on
// the tool's stdin via fd 4.
const mongoToolScript = `mode="$1"; shift
if [ -z "$mode" ]; then exec "$@"; fi
line=
IFS= read -r line || { echo "vault: no tool configuration on stdin" >&2; exit 2; }
if [ ! -e /dev/fd/0 ]; then echo "vault: /dev/fd is not available in the container, so the credentials cannot be passed without a file" >&2; exit 2; fi
{ printf '%s\n' "$line" | { exec 3<&0 0<&4 4<&-; exec "$@" --config=/dev/fd/3; }; } 4<&0`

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

// runMongoTool runs a MongoDB database tool with c's credentials passed on a
// --config pipe. stdout receives the tool's output; extraStdin, when
// non-nil, follows the configuration line on the tool's stdin.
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
	var stdin io.Reader = strings.NewReader(line)
	if extraStdin != nil {
		stdin = io.MultiReader(stdin, extraStdin)
	}
	cmd := append([]string{"sh", "-c", mongoToolScript, "sh", mongoToolAuth}, tool...)
	if err := h.execInContainer(ctx, containerID, cmd, nil, stdin, stdout); err != nil {
		if legacyMongoTools(err) {
			return fmt.Errorf("the MongoDB database tools in this container are older than 100.3.0 and cannot read credentials from --config; "+
				"Vault never puts a password on the command line, so update the image to one that ships database tools 100.3.0 or later (%w)", err)
		}
		return err
	}
	return nil
}

// legacyMongoTools reports whether err is a database tool refusing --config,
// which tools before 100.3.0 do not know.
func legacyMongoTools(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown option") && strings.Contains(msg, "config")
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
// 0xFFFFFFFF terminator. The first block is the prelude: the archive header
// and one metadata document per namespace. Every later block belongs to one
// namespace ({db, collection, EOF}); a namespace is complete once a block
// whose header has EOF:true (and no body) closes it.
const (
	mongoArchiveMagic   uint32 = 0x8199e26d
	mongoArchiveTerm    uint32 = 0xffffffff
	mongoMinBSONSize           = 5
	mongoMaxBSONSize           = 16 << 20
	mongoArchiveMinSize        = 4 + mongoMinBSONSize + 4
)

// MongoArchiveValidator checks a mongodump archive as it streams, the way
// mongorestore's parser reads it: the magic number, every document a
// length-prefixed BSON document of a legal size ending in a null byte, every
// block opened by a header document and closed by a terminator, and the
// stream ending on a block boundary. It also accounts for namespaces: every
// collection the prelude lists (views have no data and are exempt) and every
// namespace that has data must reach its EOF block, so an archive cut
// between blocks fails too.
type MongoArchiveValidator struct {
	w io.Writer

	n         int64
	head      [4]byte // pending length/terminator or magic bytes
	headLen   int
	remaining int64 // bytes left of the current document
	lastByte  byte
	inBlock   bool // a header has been read and the terminator not yet
	blocks    int
	bodyDocs  int    // body documents in the current block
	doc       []byte // the document being kept for parsing
	keep      bool   // whether the current document is kept
	eofBlock  bool   // the current block's header has EOF:true
	expected  map[string]string
	open      map[string]bool
	closed    map[string]bool
	err       error
}

// NewMongoArchiveValidator returns a validator that passes every byte on to w.
func NewMongoArchiveValidator(w io.Writer) *MongoArchiveValidator {
	return &MongoArchiveValidator{w: w, expected: map[string]string{}, open: map[string]bool{}, closed: map[string]bool{}}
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
			if v.keep {
				v.doc = append(v.doc, p[:take]...)
			}
			v.lastByte = p[take-1]
			v.remaining -= take
			v.n += take
			p = p[take:]
			if v.remaining == 0 {
				v.endDocument()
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
			if v.inBlock {
				v.bodyDocs++
			} else {
				v.inBlock, v.bodyDocs, v.eofBlock = true, 0, false
			}
			// Headers, and the prelude's metadata documents, are parsed;
			// collection data only streams through.
			v.keep = v.bodyDocs == 0 || v.blocks == 0
			v.doc = append(v.doc[:0], v.head[:]...)
			v.remaining = int64(word) - 4
		}
	}
}

// endDocument checks a complete document and, for a kept one, accounts for
// the namespace it names.
func (v *MongoArchiveValidator) endDocument() {
	if v.lastByte != 0 {
		v.err = fmt.Errorf("BSON document ending at byte %d does not end with a null byte", v.n)
		return
	}
	if v.blocks > 0 && v.eofBlock {
		v.err = fmt.Errorf("namespace end-of-file block has a body document at byte %d", v.n)
		return
	}
	if !v.keep {
		return
	}
	v.keep = false
	if v.blocks == 0 && v.bodyDocs == 0 {
		return // the archive header
	}
	fields, err := bsonHeaderFields(v.doc)
	if err != nil {
		v.err = fmt.Errorf("unreadable archive header at byte %d: %w", v.n, err)
		return
	}
	ns := fields.db + "." + fields.collection
	switch {
	case v.blocks == 0:
		// Prelude metadata. A view has no data block; a time-series
		// collection's data may be stored under its buckets namespace.
		switch fields.kind {
		case "view":
		case "timeseries":
			v.expected[ns] = fields.db + ".system.buckets." + fields.collection
		default:
			v.expected[ns] = ns
		}
	case v.closed[ns]:
		v.err = fmt.Errorf("namespace %q continues after its end-of-file block", ns)
	case fields.eof:
		v.eofBlock = true
		v.closed[ns] = true
	default:
		v.open[ns] = true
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
	for ns := range v.open {
		if !v.closed[ns] {
			return fmt.Errorf("not a valid mongodump archive: truncated, namespace %q never reached its end-of-file block", ns)
		}
	}
	for ns, alt := range v.expected {
		if !v.closed[ns] && !v.closed[alt] {
			return fmt.Errorf("not a valid mongodump archive: truncated, namespace %q never reached its end-of-file block", ns)
		}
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

// archiveHeader is what the validator reads from an archive header or
// prelude metadata document.
type archiveHeader struct {
	db, collection, kind string
	eof                  bool
}

// bsonHeaderFields reads the db, collection, type and EOF fields of a BSON
// document, skipping every other field. It understands the element types a
// mongodump header or metadata document holds.
func bsonHeaderFields(doc []byte) (archiveHeader, error) {
	var h archiveHeader
	if len(doc) < mongoMinBSONSize || int(binary.LittleEndian.Uint32(doc)) != len(doc) {
		return h, errors.New("bad document length")
	}
	b := doc[4 : len(doc)-1]
	for len(b) > 0 {
		typ := b[0]
		nameEnd := bytes.IndexByte(b[1:], 0)
		if nameEnd < 0 {
			return h, errors.New("unterminated field name")
		}
		name := string(b[1 : 1+nameEnd])
		b = b[2+nameEnd:]
		size, err := bsonValueSize(typ, b)
		if err != nil {
			return h, fmt.Errorf("field %q: %w", name, err)
		}
		val := b[:size]
		b = b[size:]
		switch {
		case typ == 0x02 && (name == "db" || name == "collection" || name == "type"):
			s := string(val[4 : len(val)-1])
			switch name {
			case "db":
				h.db = s
			case "collection":
				h.collection = s
			default:
				h.kind = s
			}
		case typ == 0x08 && name == "EOF":
			h.eof = val[0] == 1
		}
	}
	return h, nil
}

// bsonFixedSizes are the encoded sizes of the fixed-width BSON types.
var bsonFixedSizes = map[byte]int{0x01: 8, 0x07: 12, 0x08: 1, 0x09: 8, 0x0a: 0, 0x10: 4, 0x11: 8, 0x12: 8, 0x13: 16, 0x7f: 0, 0xff: 0}

// bsonValueSize returns the encoded size of a BSON value of type typ at the
// start of b.
func bsonValueSize(typ byte, b []byte) (int, error) {
	size, ok := bsonFixedSizes[typ]
	if !ok {
		if len(b) < 4 {
			return 0, errors.New("truncated value")
		}
		n := int(binary.LittleEndian.Uint32(b))
		switch typ {
		case 0x02, 0x0d, 0x0e: // string, JavaScript, symbol: int32 length + bytes
			size = 4 + n
		case 0x03, 0x04: // document, array: the length includes itself
			size = n
		case 0x05: // binary: int32 length + subtype + bytes
			size = 5 + n
		default:
			return 0, fmt.Errorf("unsupported BSON type 0x%02x", typ)
		}
		if size < 5 {
			return 0, errors.New("bad value length")
		}
	}
	if size > len(b) {
		return 0, errors.New("truncated value")
	}
	if typ == 0x02 && b[size-1] != 0 {
		return 0, errors.New("bad string")
	}
	return size, nil
}

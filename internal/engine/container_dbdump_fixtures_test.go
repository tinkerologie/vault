package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
)

// Fixtures for the MongoDB and Redis/Valkey engines (#792). The tool output
// mirrors the real formats: the mongodump archive layout from mongo-tools
// common/archive/spec.md, RDB headers as written by Redis 7.2 ("REDIS0011")
// and Valkey 9 ("VALKEY080"), INFO persistence and CONFIG GET as redis-cli
// prints them with --raw, and the stderr lines the tools write. Sources are
// in the lane's research notes.

// bsonDoc encodes a BSON document from ordered key/value pairs. Supported
// values: string, int32, int64, bool.
func bsonDoc(kv ...any) []byte {
	var body bytes.Buffer
	for i := 0; i < len(kv); i += 2 {
		key := kv[i].(string)
		switch v := kv[i+1].(type) {
		case string:
			body.WriteByte(0x02)
			body.WriteString(key)
			body.WriteByte(0)
			_ = binary.Write(&body, binary.LittleEndian, int32(len(v)+1))
			body.WriteString(v)
			body.WriteByte(0)
		case int32:
			body.WriteByte(0x10)
			body.WriteString(key)
			body.WriteByte(0)
			_ = binary.Write(&body, binary.LittleEndian, v)
		case int64:
			body.WriteByte(0x12)
			body.WriteString(key)
			body.WriteByte(0)
			_ = binary.Write(&body, binary.LittleEndian, v)
		case bool:
			body.WriteByte(0x08)
			body.WriteString(key)
			body.WriteByte(0)
			if v {
				body.WriteByte(1)
			} else {
				body.WriteByte(0)
			}
		default:
			panic(fmt.Sprintf("bsonDoc: unsupported %T", v))
		}
	}
	body.WriteByte(0)
	out := binary.LittleEndian.AppendUint32(nil, uint32(body.Len()+4)) // #nosec G115 -- tiny test docs
	return append(out, body.Bytes()...)
}

var archiveTerminator = []byte{0xff, 0xff, 0xff, 0xff}

// mongoArchiveFixture builds a complete mongodump archive of one collection
// holding docs documents.
func mongoArchiveFixture(docs int) []byte {
	b, _ := mongoArchiveBuild([]archiveNS{{db: "unifi", coll: "device", docs: docs}})
	return b
}

// archiveNS is one namespace of a built archive: kind is the prelude type
// ("" for a collection, "view", "timeseries"), dataColl the collection its
// data blocks name (coll when empty), docs its document count, and
// segments how many data blocks the documents are split into.
type archiveNS struct {
	db, coll, kind, dataColl string
	docs, segments           int
}

// mongoArchiveBuild builds a mongodump archive the way mongodump's
// multiplexer writes it, returning the bytes and the offset just past every
// block terminator.
func mongoArchiveBuild(nss []archiveNS) ([]byte, []int) {
	var b bytes.Buffer
	var ends []int
	term := func() {
		b.Write(archiveTerminator)
		ends = append(ends, b.Len())
	}
	b.Write(binary.LittleEndian.AppendUint32(nil, mongoArchiveMagic))
	// Prelude: header, one metadata document per namespace, terminator.
	b.Write(bsonDoc("concurrent_collections", int32(4), "version", "0.1", "server_version", "7.0.14", "tool_version", "100.10.0"))
	for _, ns := range nss {
		b.Write(bsonDoc("db", ns.db, "collection", ns.coll, "metadata", `{"indexes":[{"v":{"$numberInt":"2"},"key":{"_id":{"$numberInt":"1"}},"name":"_id_"}]}`, "size", int32(ns.docs*40), "type", ns.kind))
	}
	term()
	for _, ns := range nss {
		if ns.kind == "view" {
			continue
		}
		coll := ns.coll
		if ns.dataColl != "" {
			coll = ns.dataColl
		}
		segments := max(ns.segments, 1)
		for s := range segments {
			if ns.docs == 0 {
				break
			}
			b.Write(bsonDoc("db", ns.db, "collection", coll, "EOF", false, "CRC", int64(0)))
			for i := s; i < ns.docs; i += segments {
				b.Write(bsonDoc("_id", int32(i), "name", fmt.Sprintf("ap-%d", i)))
			}
			term()
		}
		b.Write(bsonDoc("db", ns.db, "collection", coll, "EOF", true, "CRC", int64(0x1234)))
		term()
	}
	return b.Bytes(), ends
}

// mongodumpStderr is what mongodump logs while it writes an archive.
const mongodumpStderr = "2026-12-13T10:00:00.000+0000\twriting unifi.device to archive on stdout\n" +
	"2026-12-13T10:00:00.010+0000\tdone dumping unifi.device (3 documents)\n"

// rdbFixture builds an RDB snapshot with the given 9-byte header: aux fields
// as Redis 7.2 writes them, one string key, the EOF opcode and its CRC-64.
func rdbFixture(header string) []byte {
	b := rdbFixtureNoChecksum(header)
	sum := rdbCRC64(0, b[:len(b)-8])
	return binary.LittleEndian.AppendUint64(b[:len(b)-8], sum)
}

// rdbFixtureNoChecksum is rdbFixture as saved with rdbchecksum no: the
// checksum bytes are zero.
func rdbFixtureNoChecksum(header string) []byte {
	var b bytes.Buffer
	b.WriteString(header)
	b.Write([]byte{0xfa, 0x09})
	b.WriteString("redis-ver")
	b.WriteByte(0x05)
	b.WriteString("7.2.4")
	b.Write([]byte{0xfe, 0x00, 0xfb, 0x01, 0x00}) // SELECTDB 0, RESIZEDB 1 0
	b.Write([]byte{0x00, 0x03})
	b.WriteString("key")
	b.WriteByte(0x05)
	b.WriteString("value")
	b.WriteByte(0xff)
	b.Write(make([]byte, 8))
	return b.Bytes()
}

const redisRDBStderr = "sending REPLCONF capa eof\nsending REPLCONF rdb-only 1\n" +
	"SYNC sent to master, writing bytes of bulk transfer until EOF marker to '-'\n" +
	"Transfer finished with success after 64 bytes\n"

// redisInfoPersistence renders INFO persistence the way redis-cli --raw
// prints it (CRLF line ends, as the server sends them).
func redisInfoPersistence(inProgress int, lastSave int64, status string, saves int) string {
	lines := []string{
		"# Persistence", "loading:0", "async_loading:0", "current_cow_peak:0", "current_cow_size:0",
		"current_cow_size_age:0", "current_fork_perc:0.00", "current_save_keys_processed:0",
		"current_save_keys_total:0", "rdb_changes_since_last_save:3",
		fmt.Sprintf("rdb_bgsave_in_progress:%d", inProgress),
		fmt.Sprintf("rdb_last_save_time:%d", lastSave),
		"rdb_last_bgsave_status:" + status,
		"rdb_last_bgsave_time_sec:0", "rdb_current_bgsave_time_sec:-1",
	}
	if saves >= 0 {
		lines = append(lines, fmt.Sprintf("rdb_saves:%d", saves))
	}
	lines = append(lines, "rdb_last_cow_size:0", "aof_enabled:0", "aof_rewrite_in_progress:0")
	return strings.Join(lines, "\r\n") + "\r\n"
}

// routedCall is one exec the routed fake saw.
type routedCall struct {
	opts client.ExecCreateOptions
	conn *fakeExecConn
}

func (c routedCall) joined() string { return strings.Join(c.opts.Cmd, " ") }

// stdin returns what the command received on stdin.
func (c routedCall) stdin() string {
	if c.conn == nil {
		return ""
	}
	return c.conn.stdinString()
}

// routedExec is a fake exec that answers each command by content, the way a
// real container would, rather than by call order.
type routedExec struct {
	mu      sync.Mutex
	calls   []routedCall
	scripts map[string]execScript
}

func (r *routedExec) snapshot() []routedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]routedCall(nil), r.calls...)
}

// find returns the calls whose command line contains every needle.
func (r *routedExec) find(needles ...string) []routedCall {
	var out []routedCall
	for _, c := range r.snapshot() {
		ok := true
		for _, n := range needles {
			ok = ok && strings.Contains(c.joined(), n)
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

// fileWrites returns the execs that remove files or name a /tmp path: a
// MongoDB dump or restore passes its credentials on a pipe and must need
// neither.
func (r *routedExec) fileWrites() []routedCall {
	var out []routedCall
	for _, c := range r.snapshot() {
		if c.opts.Cmd[0] == "rm" || strings.Contains(c.joined(), "/tmp/") {
			out = append(out, c)
		}
	}
	return out
}

func installRoutedExec(f *fakeDocker458, route func(o client.ExecCreateOptions) execScript) *routedExec {
	r := &routedExec{scripts: map[string]execScript{}}
	f.execCreate = func(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
		s := route(o)
		r.mu.Lock()
		id := fmt.Sprintf("exec-%d", len(r.calls)+1)
		r.calls = append(r.calls, routedCall{opts: o})
		r.scripts[id] = s
		r.mu.Unlock()
		if s.createErr != nil {
			return client.ExecCreateResult{}, s.createErr
		}
		return client.ExecCreateResult{ID: id}, nil
	}
	f.execAttach = func(_ context.Context, id string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
		r.mu.Lock()
		s := r.scripts[id]
		conn := newFakeExecConn()
		var idx int
		_, _ = fmt.Sscanf(id, "exec-%d", &idx)
		r.calls[idx-1].conn = conn
		r.mu.Unlock()
		res := client.ExecAttachResult{}
		res.Conn = net.Conn(halfCloseConn{conn})
		res.Reader = fakeExecOutput(conn, s.output, false, nil)
		return res, nil
	}
	f.execInspect = func(_ context.Context, id string) (client.ExecInspectResult, error) {
		r.mu.Lock()
		s := r.scripts[id]
		r.mu.Unlock()
		return client.ExecInspectResult{ID: id, ExitCode: s.exitCode}, nil
	}
	return r
}

// execOut is an execScript printing stdout (and optionally stderr) and exiting 0.
func execOut(stdout string, stderr ...string) execScript {
	frames := [][]byte{}
	if stdout != "" {
		frames = append(frames, muxFrame(1, stdout))
	}
	for _, e := range stderr {
		frames = append(frames, muxFrame(2, e))
	}
	return execScript{output: muxStream(frames...)}
}

// execFail is an execScript that prints stderr and exits with code.
func execFail(code int, stderr string) execScript {
	return execScript{output: muxFrame(2, stderr), exitCode: code}
}

func cmdHas(o client.ExecCreateOptions, needle string) bool {
	return strings.Contains(strings.Join(o.Cmd, " "), needle)
}

// assertNoSecretOnArgv fails when secret appears in any exec's argv.
func assertNoSecretOnArgv(t *testing.T, r *routedExec, secret string) {
	t.Helper()
	for _, c := range r.snapshot() {
		for _, a := range c.opts.Cmd {
			if strings.Contains(a, secret) {
				t.Fatalf("secret on argv of %q", c.joined())
			}
		}
	}
}

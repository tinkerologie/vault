package engine

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const mongoSecret792 = "s3cr3t'pa ss"

func mongoContainer792(t *testing.T, image string, env, cmd []string) containertypes.InspectResponse {
	t.Helper()
	vol := t.TempDir()
	writeFile458(t, filepath.Join(vol, "WiredTiger"), "wt")
	return containertypes.InspectResponse{
		ID: "mongoid", Name: "/mongo",
		Config: &containertypes.Config{Image: image, Env: env, Cmd: cmd},
		State:  &containertypes.State{Running: true, Status: containertypes.ContainerState("running")},
		Mounts: []containertypes.MountPoint{{Type: mounttypes.TypeBind, Source: vol, Destination: "/data/db"}},
	}
}

// mongoRoute answers like a MongoDB container: the topology probe reports
// topology, mongodump writes archive, rm succeeds.
func mongoRoute(topology string, archive []byte) func(o client.ExecCreateOptions) execScript {
	return func(o client.ExecCreateOptions) execScript {
		switch {
		case cmdHas(o, "vault-topology"):
			return execOut(topology + "\n")
		case cmdHas(o, "mongodump"):
			return execOut(string(archive), mongodumpStderr)
		case o.Cmd[0] == "rm":
			return execOut("")
		}
		return execFail(127, "unexpected command")
	}
}

func dumpItem792(name string) BackupItem {
	return BackupItem{Name: name, Compression: CompressionZstd, Settings: map[string]any{"appdata_only": false, "id": name + "id", "database_dump": true, "no_stop": true}}
}

// A replica-set member is dumped with --oplog; credentials reach mongodump
// only through --config on a pipe filled from stdin, with no file written
// and nothing to remove; the classic Restore Point holds database.archive
// and its metadata records the oplog.
func TestMongoReplicaSetDumpUsesOplogAndConfigFile(t *testing.T) {
	t.Parallel()

	archive := mongoArchiveFixture(3)
	f := backupFake458(mongoContainer792(t, "mongo:7.0",
		[]string{"MONGO_INITDB_ROOT_USERNAME=admin", "MONGO_INITDB_ROOT_PASSWORD=" + mongoSecret792},
		[]string{"--replSet", "rs0", "--port", "27018"}))
	rec := installRoutedExec(f, mongoRoute("vault-topology:replset:rs0", archive))
	dest := t.TempDir()
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("mongo"), dest, noopProgress)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}

	if names := backupFileNames790(res); !names[MongoDumpFile+".zst"] || !names[DatabaseDumpMetaFile] || !names[DatabaseReplayMarker] {
		t.Fatalf("files = %v, want %s.zst, metadata and the replay marker", names, MongoDumpFile)
	}
	rep := dumpReport790(t, res)
	want := DatabaseDumpMeta{Kind: DatabaseMongoDB, UncompressedBytes: int64(len(archive)), Validated: true, Oplog: true}
	if !rep.Captured || rep.Meta != want || len(rep.Warnings) != 0 {
		t.Fatalf("report = %+v, want meta %+v", rep, want)
	}
	if meta, ok, err := ReadDatabaseDumpMeta(dest); err != nil || !ok || meta != want {
		t.Fatalf("metadata = %+v, %v, %v", meta, ok, err)
	}
	// The stored artefact is the archive byte for byte.
	stored := readCompressed792(t, filepath.Join(dest, MongoDumpFile+".zst"))
	if !bytes.Equal(stored, archive) {
		t.Error("stored archive differs from mongodump's output")
	}

	dumps := rec.find("mongodump")
	if len(dumps) != 1 {
		t.Fatalf("mongodump execs = %d", len(dumps))
	}
	argv := dumps[0].opts.Cmd
	if argv[4] != mongoToolAuth || !strings.Contains(argv[2], "--config=/dev/fd/3") {
		t.Fatalf("argv = %q", argv)
	}
	if got := strings.Join(argv[5:], " "); got != "mongodump --archive --oplog" {
		t.Errorf("tool argv = %q", got)
	}
	// The config line is YAML carrying the uri (account, host, port) and
	// the password; the tools accept password and uri in --config.
	wantLine := `{uri: 'mongodb://admin@localhost:27018/?authSource=admin&directConnection=true', password: 's3cr3t''pa ss'}` + "\n"
	if got := dumps[0].stdin(); got != wantLine {
		t.Errorf("stdin = %q, want %q", got, wantLine)
	}
	if len(dumps[0].opts.Env) != 0 {
		t.Errorf("mongodump exec env = %v, want none", dumps[0].opts.Env)
	}
	if w := rec.fileWrites(); len(w) != 0 {
		t.Errorf("execs touching files: %q", w[0].joined())
	}
	probes := rec.find("vault-topology")
	if len(probes) != 1 || !strings.Contains(probes[0].joined(), "--port 27018") || probes[0].stdin() != "" || len(probes[0].opts.Env) != 0 {
		t.Errorf("topology probe = %+v", probes)
	}
	assertNoSecretOnArgv(t, rec, "s3cr3t")
}

func readCompressed792(t *testing.T, path string) []byte {
	t.Helper()
	fh, err := os.Open(path) // #nosec G304 -- test temp file
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	r, closeR, err := detectingReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeR() }()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A standalone server is never dumped with --oplog, and an unauthenticated
// container is dumped with no config file at all.
func TestMongoStandaloneUnauthenticatedDump(t *testing.T) {
	t.Parallel()

	archive := mongoArchiveFixture(1)
	f := backupFake458(mongoContainer792(t, "bitnami/mongodb:8.0", nil, nil))
	rec := installRoutedExec(f, mongoRoute("vault-topology:standalone", archive))
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("mongo"), t.TempDir(), noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	rep := dumpReport790(t, res)
	if !rep.Captured || rep.Meta.Oplog || rep.Meta.Kind != DatabaseMongoDB {
		t.Fatalf("report = %+v", rep)
	}
	dump := rec.find("mongodump")[0]
	if tool := strings.Join(dump.opts.Cmd[4:], " "); tool != " mongodump --archive" {
		t.Errorf("argv = %q", dump.joined())
	}
	if dump.opts.AttachStdin {
		t.Error("an unauthenticated dump needs no stdin")
	}
	if len(rec.fileWrites()) != 0 {
		t.Error("an unauthenticated dump touches no file")
	}
}

// Credential sources across the official and Bitnami images.
func TestMongoConnectionFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  []string
		args []string
		want MongoConnection
	}{
		{name: "none", want: MongoConnection{}},
		{name: "official root", env: []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=p"},
			want: MongoConnection{User: "u", Password: "p", AuthDB: "admin"}},
		{name: "official user without password is ignored", env: []string{"MONGO_INITDB_ROOT_USERNAME=u"}, want: MongoConnection{}},
		{name: "bitnami root default user", env: []string{"MONGODB_ROOT_PASSWORD=p", "MONGODB_PORT_NUMBER=27999"},
			want: MongoConnection{Port: 27999, User: "root", Password: "p", AuthDB: "admin"}},
		{name: "bitnami named root", env: []string{"MONGODB_ROOT_USER=boss", "MONGODB_ROOT_PASSWORD=p"},
			want: MongoConnection{User: "boss", Password: "p", AuthDB: "admin"}},
		{name: "bitnami application user", env: []string{"MONGODB_USERNAME=app", "MONGODB_PASSWORD=p", "MONGODB_DATABASE=appdb"},
			want: MongoConnection{User: "app", Password: "p", AuthDB: "appdb", Database: "appdb"}},
		{name: "port flag in one argument", args: []string{"mongod --port=28000 --bind_ip_all"}, want: MongoConnection{Port: 28000}},
		{name: "bad port ignored", args: []string{"--port", "99999"}, want: MongoConnection{}},
	}
	for _, tt := range tests {
		if got := MongoConnectionFor(tt.env, tt.args); got != tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// An application user's dump is scoped to its database and never uses
// --oplog, with an advisory warning; a failed topology probe degrades to a
// dump without --oplog, also with a warning.
func TestMongoDumpScopingAndProbeFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		env       []string
		probe     execScript
		wantArgv  string
		wantWarn  string
		wantOplog bool
	}{
		{name: "application user on a replica set", env: []string{"MONGODB_USERNAME=app", "MONGODB_PASSWORD=pw", "MONGODB_DATABASE=appdb"},
			probe: execOut("vault-topology:replset:rs0\n"), wantArgv: "mongodump --archive --db=appdb", wantWarn: `only database "appdb" was dumped and without --oplog`},
		{name: "application user standalone", env: []string{"MONGODB_USERNAME=app", "MONGODB_PASSWORD=pw", "MONGODB_DATABASE=appdb"},
			probe: execOut("vault-topology:standalone\n"), wantArgv: "mongodump --archive --db=appdb", wantWarn: `only database "appdb" was dumped`},
		{name: "probe exec fails", probe: execFail(127, "neither mongosh nor mongo is installed in the container"),
			wantArgv: "mongodump --archive", wantWarn: "could not determine the MongoDB topology"},
		{name: "probe prints no marker", probe: execOut("MongoServerError: something\n"),
			wantArgv: "mongodump --archive", wantWarn: "printed no topology"},
		{name: "mongos", probe: execOut("vault-topology:mongos\n"), wantArgv: "mongodump --archive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := backupFake458(mongoContainer792(t, "mongo:7", tt.env, nil))
			archive := mongoArchiveFixture(2)
			rec := installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
				if cmdHas(o, "vault-topology") {
					return tt.probe
				}
				return mongoRoute("", archive)(o)
			})
			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("mongo"), t.TempDir(), noopProgress)
			if err != nil {
				t.Fatal(err)
			}
			rep := dumpReport790(t, res)
			if !rep.Captured || rep.Meta.Oplog != tt.wantOplog {
				t.Fatalf("report = %+v", rep)
			}
			dump := rec.find("mongodump")[0]
			if got := strings.Join(dump.opts.Cmd[5:], " "); got != tt.wantArgv {
				t.Errorf("argv = %q, want %q", got, tt.wantArgv)
			}
			if tt.wantWarn == "" && len(rep.Warnings) != 0 || tt.wantWarn != "" && (len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], tt.wantWarn)) {
				t.Errorf("warnings = %q, want one containing %q", rep.Warnings, tt.wantWarn)
			}
			assertNoSecretOnArgv(t, rec, "pw")
		})
	}
}

// Every mongodump failure fails soft, and none leaves a credentials file to
// clean up. Database tools too old for --config get a clear message.
func TestMongoDumpFailuresFailSoft(t *testing.T) {
	t.Parallel()

	good := mongoArchiveFixture(2)
	tests := []struct {
		name        string
		dump        execScript
		env         []string
		wantFailure string
	}{
		{name: "authentication failed", dump: execFail(1, "Failed: can't create session: failed to connect to mongodb://localhost:27017/: connection() error occurred during connection handshake: auth error: sasl conversation error: unable to authenticate using mechanism \"SCRAM-SHA-256\": (AuthenticationFailed) Authentication failed.\n"),
			env: []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=wrong"}, wantFailure: "Authentication failed"},
		{name: "tools older than 100.3.0", dump: execFail(2, "error parsing command line options: unknown option \"config\"\n"),
			env: []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=pw"}, wantFailure: "older than 100.3.0"},
		{name: "empty output", dump: execOut(""), wantFailure: "the dump was empty"},
		{name: "not an archive", dump: execOut("this is not an archive at all"), wantFailure: "missing the mongodump archive magic number"},
		{name: "truncated archive", dump: execOut(string(good[:len(good)-7])), wantFailure: "truncated"},
		{name: "corrupt document", dump: execOut(string(append(append([]byte{}, good[:4]...), 0x02, 0x00, 0x00, 0x00))), wantFailure: "neither a BSON document length nor a terminator"},
		{name: "credentials with a line break", env: []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=a\nb"}, dump: execOut(string(good)), wantFailure: "control character"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := backupFake458(mongoContainer792(t, "mongo:7", tt.env, nil))
			rec := installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
				if cmdHas(o, "mongodump") {
					return tt.dump
				}
				return mongoRoute("vault-topology:standalone", nil)(o)
			})
			dest := t.TempDir()
			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("mongo"), dest, noopProgress)
			if err != nil {
				t.Fatalf("must fail soft: %v", err)
			}
			rep := dumpReport790(t, res)
			if rep.Captured || !strings.Contains(rep.Failure, tt.wantFailure) || rep.Meta.Kind != DatabaseMongoDB {
				t.Fatalf("report = %+v, want failure containing %q", rep, tt.wantFailure)
			}
			names := backupFileNames790(res)
			if names[MongoDumpFile+".zst"] || names[DatabaseDumpMetaFile] || !hasVolumeArchive790(names) {
				t.Errorf("files = %v", names)
			}
			if _, err := os.Stat(filepath.Join(dest, MongoDumpFile+".zst")); !os.IsNotExist(err) {
				t.Error("a failed dump must leave no partial artefact")
			}
			if w := rec.fileWrites(); len(w) != 0 {
				t.Errorf("execs touching files: %q", w[0].joined())
			}
		})
	}
}

// The wrapper hands the configuration line to the tool on /dev/fd/3 and the
// rest of stdin on the tool's stdin, writing no file. Run with the local sh
// against a stand-in tool that records what it read.
func TestMongoToolScriptPipesConfig(t *testing.T) {
	t.Parallel()

	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	cfgOut, stdinOut := filepath.Join(dir, "cfg"), filepath.Join(dir, "stdin")
	// The stand-in tool: its last argument is --config=<path>.
	tool := []string{"sh", "-c", `for a; do c="$a"; done; cat "${c#--config=}" > "$1"; cat > "$2"`, "tool", cfgOut, stdinOut}
	line := `{uri: 'mongodb://u@localhost:27017/?authSource=admin', password: 'p w'}`
	archive := "\x6d\xe2\x99\x81 archive bytes\nsecond line"
	run := func(mode string, stdin string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), sh, append([]string{"-c", mongoToolScript, "sh", mode}, tool...)...) // #nosec G204 -- fixed test script
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(stdin)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("script: %v: %s", err, out)
		}
	}
	run(mongoToolAuth, line+"\n"+archive)
	if got := readFile458(t, cfgOut); got != line+"\n" {
		t.Errorf("config read = %q", got)
	}
	if got := readFile458(t, stdinOut); got != archive {
		t.Errorf("stdin read = %q", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("files left: %v", entries)
	}

	// Without credentials the tool runs as given and gets stdin untouched.
	tool[2] = `cat > "$2"; echo none > "$1"`
	run("", archive)
	if got := readFile458(t, stdinOut); got != archive {
		t.Errorf("unauthenticated stdin = %q", got)
	}
	// No configuration line at all is an error.
	cmd := exec.CommandContext(t.Context(), sh, "-c", mongoToolScript, "sh", mongoToolAuth, "true") // #nosec G204 -- fixed test script
	cmd.Stdin = strings.NewReader("")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "no tool configuration") {
		t.Errorf("empty stdin: %v %s", err, out)
	}
}

// The username is escaped by the URI userinfo rules, so "@", ":" and "/"
// cannot change the host or the authentication source.
func TestMongoConfigLineEscapesUser(t *testing.T) {
	t.Parallel()

	line, err := MongoConnection{User: "a@b:c/d%", Password: "p", AuthDB: "admin", Port: 27018}.configLine()
	if err != nil {
		t.Fatal(err)
	}
	want := `{uri: 'mongodb://a%40b%3Ac%2Fd%25@localhost:27018/?authSource=admin&directConnection=true', password: 'p'}` + "\n"
	if line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
	u, err := url.Parse(strings.TrimSuffix(strings.TrimPrefix(line, "{uri: '"), "', password: 'p'}\n"))
	if err != nil || u.User.Username() != "a@b:c/d%" || u.Host != "localhost:27018" {
		t.Errorf("parsed back: %v %+v", err, u)
	}
}

// The dedup path stores the archive under __dbdump__ and a restore
// materialises it as database.archive beside its metadata.
func TestMongoChunkedDumpRestoresAsArchive(t *testing.T) {
	t.Parallel()

	archive := mongoArchiveFixture(4)
	f := backupFake458(mongoContainer792(t, "mongo:7", nil, nil))
	installRoutedExec(f, mongoRoute("vault-topology:replset:rs0", archive))
	repo := newChunkTestRepo(t)
	var reports []DatabaseDumpReport
	ctx := WithDatabaseDumpStageDir(WithDatabaseDumpReporter(t.Context(), func(r DatabaseDumpReport) { reports = append(reports, r) }), t.TempDir())
	id, err := (&ContainerHandler{cli: f}).BackupChunked(ctx, dumpItem792("mongo"), repo, nil, noopProgress)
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
	if _, ok := m.Files[ContainerDBDumpKey]; !ok {
		t.Fatalf("no %s in manifest", ContainerDBDumpKey)
	}
	if len(reports) != 1 || !reports[0].Captured || !reports[0].Meta.Oplog {
		t.Fatalf("reports = %+v", reports)
	}
	dir, cleanup, err := writeChunkedRestoreSidecars("", repo, m)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got := findDatabaseDump(dir)
	if filepath.Base(got) != MongoDumpFile {
		t.Fatalf("restored dump = %q, want %s", got, MongoDumpFile)
	}
	if b := readFile458(t, got); b != string(archive) {
		t.Error("restored archive differs")
	}
	if r := restoreDumpReplay(dir, got, restoreInspect{}); r.Kind != DatabaseMongoDB || !r.Oplog {
		t.Errorf("replay = %+v", r)
	}
}

// Replay pipes the archive into mongorestore --archive --drop, adding
// --oplogReplay for an oplog dump, with credentials in the config line ahead
// of the archive on stdin.
func TestReplayMongoArchive(t *testing.T) {
	t.Parallel()

	for _, oplog := range []bool{false, true} {
		f := &fakeDocker458{}
		rec := installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
			if cmdHas(o, "mongorestore") {
				return execOut("", "2026-12-13T10:00:00.000+0000\t3 document(s) restored successfully. 0 document(s) failed to restore.\n")
			}
			return execOut("")
		})
		archive := mongoArchiveFixture(1)
		c := MongoConnection{User: "u", Password: "pw", AuthDB: "admin"}
		if err := (&ContainerHandler{cli: f}).ReplayMongoArchive(t.Context(), "cid", c, bytes.NewReader(archive), oplog); err != nil {
			t.Fatal(err)
		}
		call := rec.find("mongorestore")[0]
		want := "mongorestore --archive --drop"
		if oplog {
			want += " --oplogReplay"
		}
		if got := strings.Join(call.opts.Cmd[5:], " "); got != want {
			t.Errorf("argv = %q, want %q", got, want)
		}
		line, rest, _ := strings.Cut(call.stdin(), "\n")
		if !strings.Contains(line, "password: 'pw'") || rest != string(archive) {
			t.Errorf("stdin = config %q + %d archive bytes", line, len(rest))
		}
		if call.opts.Cmd[4] != mongoToolAuth || len(rec.fileWrites()) != 0 {
			t.Errorf("replay argv = %q", call.opts.Cmd)
		}
		assertNoSecretOnArgv(t, rec, "pw")
	}
}

// WaitForMongoReady polls until the readiness script reports ready.
func TestWaitForMongoReady(t *testing.T) {
	t.Parallel()

	f := &fakeDocker458{}
	n := 0
	installRoutedExec(f, func(client.ExecCreateOptions) execScript {
		n++
		if n < 2 {
			return execFail(1, "MongoNetworkError: connect ECONNREFUSED 127.0.0.1:27017")
		}
		return execOut("vault-ready\n")
	})
	h := &ContainerHandler{cli: f}
	if err := waitMongoFast(t, h); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("probes = %d, want 2", n)
	}
}

func waitMongoFast(t *testing.T, h *ContainerHandler) error {
	t.Helper()
	return h.WaitForMongoReady(t.Context(), "cid", MongoConnection{Port: 27018})
}

// The archive validator accepts a real-format archive written in any chunk
// sizes and rejects structural damage.
func TestValidateMongoArchive(t *testing.T) {
	t.Parallel()

	good := mongoArchiveFixture(3)
	if n, err := ValidateMongoArchive(bytes.NewReader(good)); err != nil || n != int64(len(good)) {
		t.Fatalf("valid archive: %d, %v", n, err)
	}
	// Byte-at-a-time writes exercise every split point.
	v := NewMongoArchiveValidator(io.Discard)
	for i := range good {
		_, _ = v.Write(good[i : i+1])
	}
	if err := v.Finish(); err != nil {
		t.Fatalf("byte-wise: %v", err)
	}

	noNull := append([]byte{}, good...)
	noNull[4+bsonLen792(good[4:])-1] = 0x01
	headerless := append(append([]byte{}, good[:4]...), archiveTerminator...)
	bad := map[string][]byte{
		"empty":                 {},
		"magic only":            good[:4],
		"document without null": noNull,
		"terminator first":      headerless,
		"cut mid-document":      good[:20],
	}
	for name, b := range bad {
		if _, err := ValidateMongoArchive(bytes.NewReader(b)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func bsonLen792(b []byte) int {
	return int(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
}

// Every namespace must reach its end-of-file block: an archive cut at any
// block boundary short of the end is rejected, views (which have no data)
// are exempt, and a time-series collection may close under its buckets
// namespace.
func TestMongoArchiveNamespaceAccounting(t *testing.T) {
	t.Parallel()

	full, ends := mongoArchiveBuild([]archiveNS{
		{db: "app", coll: "users", docs: 4, segments: 2},
		{db: "app", coll: "empty"},
		{db: "app", coll: "active_users", kind: "view"},
		{db: "app", coll: "metrics", kind: "timeseries", dataColl: "system.buckets.metrics", docs: 2},
		{db: "admin", coll: "system.users", docs: 1},
	})
	if _, err := ValidateMongoArchive(bytes.NewReader(full)); err != nil {
		t.Fatalf("complete archive: %v", err)
	}
	if ends[len(ends)-1] != len(full) {
		t.Fatal("fixture does not end on a terminator")
	}
	for _, end := range ends[:len(ends)-1] {
		if _, err := ValidateMongoArchive(bytes.NewReader(full[:end])); err == nil || !strings.Contains(err.Error(), "never reached its end-of-file block") {
			t.Errorf("cut after %d of %d bytes: %v", end, len(full), err)
		}
	}

	// A prelude-only archive of an empty server is complete.
	if empty, _ := mongoArchiveBuild(nil); func() error { _, err := ValidateMongoArchive(bytes.NewReader(empty)); return err }() != nil {
		t.Error("archive of an empty server rejected")
	}

	header := func(db, coll string, eof bool) []byte {
		return bsonDoc("db", db, "collection", coll, "EOF", eof, "CRC", int64(0))
	}
	doc := bsonDoc("_id", int32(1))
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	prelude, _ := mongoArchiveBuild(nil)
	bad := map[string]struct {
		b    []byte
		want string
	}{
		"body after an EOF header": {cat(prelude, header("a", "c", true), doc, archiveTerminator), "has a body document"},
		"data after EOF":           {cat(prelude, header("a", "c", true), archiveTerminator, header("a", "c", false), doc, archiveTerminator), "continues after its end-of-file block"},
		"unparseable header":       {cat(prelude, []byte{9, 0, 0, 0, 0x02, 'd', 'b', 0, 0}, archiveTerminator), "unreadable archive header"},
	}
	for name, tc := range bad {
		if _, err := ValidateMongoArchive(bytes.NewReader(tc.b)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// bsonHeaderFields skips every BSON type a header can hold and refuses
// malformed values rather than looping or reading past the document.
func TestBSONHeaderFields(t *testing.T) {
	t.Parallel()

	elem := func(typ byte, name string, val []byte) []byte {
		return append(append([]byte{typ}, append([]byte(name), 0)...), val...)
	}
	doc := func(elems ...[]byte) []byte {
		body := append(bytes.Join(elems, nil), 0)
		return append(binary.LittleEndian.AppendUint32(nil, uint32(len(body)+4)), body...) // #nosec G115 -- tiny test docs
	}
	str := func(s string) []byte {
		return append(append(binary.LittleEndian.AppendUint32(nil, uint32(len(s)+1)), s...), 0) // #nosec G115 -- tiny test strings
	}
	sub := doc(elem(0x10, "x", []byte{1, 0, 0, 0}))
	good := doc(
		elem(0x01, "d", make([]byte, 8)), elem(0x07, "oid", make([]byte, 12)), elem(0x09, "t", make([]byte, 8)),
		elem(0x0a, "n", nil), elem(0x11, "ts", make([]byte, 8)), elem(0x13, "dec", make([]byte, 16)),
		elem(0x7f, "max", nil), elem(0xff, "min", nil), elem(0x03, "sub", sub), elem(0x04, "arr", sub),
		elem(0x05, "bin", append(binary.LittleEndian.AppendUint32(nil, 2), 0, 'a', 'b')), elem(0x0e, "sym", str("s")),
		elem(0x02, "db", str("app")), elem(0x02, "collection", str("users")), elem(0x02, "type", str("timeseries")),
		elem(0x08, "EOF", []byte{1}),
	)
	h, err := bsonHeaderFields(good)
	if err != nil || h != (archiveHeader{db: "app", collection: "users", kind: "timeseries", eof: true}) {
		t.Fatalf("fields = %+v, %v", h, err)
	}
	bad := map[string][]byte{
		"length mismatch":     append(doc(elem(0x0a, "n", nil)), 0),
		"unterminated name":   append(binary.LittleEndian.AppendUint32(nil, 8), 0x0a, 'n', 'n', 0),
		"unsupported type":    doc(elem(0x06, "undef", []byte{1, 0, 0, 0})),
		"truncated length":    doc(elem(0x02, "s", []byte{1, 0})),
		"zero-length subdoc":  doc(elem(0x03, "sub", []byte{0, 0, 0, 0})),
		"value past the end":  doc(elem(0x02, "s", str("abc")[:6])),
		"string without null": doc(elem(0x02, "s", []byte{2, 0, 0, 0, 'a', 'b'})),
		"truncated fixed":     doc(elem(0x12, "i", []byte{1, 2})),
	}
	for name, b := range bad {
		if _, err := bsonHeaderFields(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

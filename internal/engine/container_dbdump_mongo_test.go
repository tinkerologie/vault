package engine

import (
	"bytes"
	"context"
	"io"
	"os"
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
// only through the ephemeral --config file written from stdin, which is
// removed afterwards; the classic Restore Point holds database.archive and
// its metadata records the oplog.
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
	cfg := argv[4]
	if !strings.HasPrefix(cfg, "/tmp/.vault-mongo-") || !strings.HasSuffix(cfg, ".yaml") {
		t.Fatalf("config path = %q", cfg)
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
	rms := rec.removals(cfg)
	if len(rms) != 1 {
		t.Errorf("config file removals = %d, want 1", len(rms))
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
	if len(rec.removals("")) != 0 {
		t.Error("no config file, so nothing to remove")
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

// Every mongodump failure fails soft and still removes the config file.
func TestMongoDumpFailuresFailSoftAndRemoveConfig(t *testing.T) {
	t.Parallel()

	good := mongoArchiveFixture(2)
	tests := []struct {
		name        string
		dump        execScript
		env         []string
		wantFailure string
		wantRemoval bool
	}{
		{name: "authentication failed", dump: execFail(1, "Failed: can't create session: failed to connect to mongodb://localhost:27017/: connection() error occurred during connection handshake: auth error: sasl conversation error: unable to authenticate using mechanism \"SCRAM-SHA-256\": (AuthenticationFailed) Authentication failed.\n"),
			env: []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=wrong"}, wantFailure: "Authentication failed", wantRemoval: true},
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
			if got := len(rec.removals("/tmp/.vault-mongo-")); (got == 1) != tt.wantRemoval {
				t.Errorf("config removals = %d, want removal %t", got, tt.wantRemoval)
			}
		})
	}
}

// A cancelled dump still removes the config file: the removal exec runs on
// a context detached from the cancelled one.
func TestMongoConfigRemovedOnCancel(t *testing.T) {
	t.Parallel()

	f := backupFake458(mongoContainer792(t, "mongo:7", []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=pw"}, nil))
	ctx, cancel := context.WithCancel(t.Context())
	var removalCtxErr error
	removed := false
	installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
		switch {
		case cmdHas(o, "mongodump"):
			cancel()
			return execFail(130, "killed")
		case o.Cmd[0] == "rm":
			removed = true
			return execOut("")
		}
		return execOut("vault-topology:standalone\n")
	})
	inner := f.execCreate
	f.execCreate = func(c context.Context, id string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
		if o.Cmd[0] == "rm" {
			removalCtxErr = c.Err()
		}
		return inner(c, id, o)
	}
	h := &ContainerHandler{cli: f}
	dump := h.PreStopDatabaseDump(ctx, LiveDumpRequest{ContainerID: "mongoid", ItemName: "mongo", Image: "mongo:7",
		Env: []string{"MONGO_INITDB_ROOT_USERNAME=u", "MONGO_INITDB_ROOT_PASSWORD=pw"}, Running: true, StageDir: t.TempDir()})
	defer dump.Cleanup()
	if dump.Report.Captured || dump.Report.Failure == "" {
		t.Fatalf("report = %+v", dump.Report)
	}
	if !removed || removalCtxErr != nil {
		t.Fatalf("removed = %t, removal ctx err = %v", removed, removalCtxErr)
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
	dir, cleanup, err := writeChunkedRestoreSidecars(repo, m)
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
		if len(rec.removals(call.opts.Cmd[4])) != 1 {
			t.Error("config file not removed after replay")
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

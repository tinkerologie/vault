package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const redisSecret792 = "r3dis-pw"

func redisContainer792(t *testing.T, image string, env, cmd []string) containertypes.InspectResponse {
	t.Helper()
	vol := t.TempDir()
	writeFile458(t, filepath.Join(vol, "dump.rdb"), "old")
	return containertypes.InspectResponse{
		ID: "redisid", Name: "/redis",
		Config: &containertypes.Config{Image: image, Env: env, Cmd: cmd},
		State:  &containertypes.State{Running: true, Status: containertypes.ContainerState("running")},
		Mounts: []containertypes.MountPoint{{Type: mounttypes.TypeBind, Source: vol, Destination: "/data"}},
	}
}

// A healthy server streams its snapshot through `--rdb -`; the password is
// only in REDISCLI_AUTH and the Restore Point holds database.rdb.
func TestRedisDumpStreamsRDBWithEnvPassword(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, image, header, wantCLI string
		kind                         DatabaseKind
		env, cmd                     []string
	}{
		{name: "official redis with --requirepass", image: "redis:7.2-alpine", header: "REDIS0011", wantCLI: "redis-cli",
			kind: DatabaseRedis, cmd: []string{"redis-server", "--requirepass", redisSecret792, "--port", "6380"}},
		{name: "redis-stack REDIS_ARGS", image: "redis/redis-stack-server:7.4.0-v1", header: "REDIS0012", wantCLI: "redis-cli",
			kind: DatabaseRedis, env: []string{"REDIS_ARGS=--requirepass " + redisSecret792 + " --port 6380"}},
		{name: "bitnami valkey 9", image: "bitnami/valkey:9.0", header: "VALKEY080", wantCLI: "valkey-cli",
			kind: DatabaseValkey, env: []string{"VALKEY_PASSWORD=" + redisSecret792, "VALKEY_PORT_NUMBER=6380"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rdb := rdbFixture(tt.header)
			f := backupFake458(redisContainer792(t, tt.image, tt.env, tt.cmd))
			rec := installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
				if cmdHas(o, "--rdb") {
					return execOut(string(rdb), redisRDBStderr)
				}
				return execFail(127, "unexpected")
			})
			dest := t.TempDir()
			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("redis"), dest, noopProgress)
			if err != nil {
				t.Fatal(err)
			}
			rep := dumpReport790(t, res)
			want := DatabaseDumpMeta{Kind: tt.kind, UncompressedBytes: int64(len(rdb)), Validated: true}
			if !rep.Captured || rep.Meta != want || len(rep.Warnings) != 0 {
				t.Fatalf("report = %+v, want %+v", rep, want)
			}
			if names := backupFileNames790(res); !names[RedisDumpFile+".zst"] || !names[DatabaseDumpMetaFile] || !names[DatabaseReplayMarker] {
				t.Fatalf("files = %v", names)
			}
			if got := readCompressed792(t, filepath.Join(dest, RedisDumpFile+".zst")); !bytes.Equal(got, rdb) {
				t.Error("stored snapshot differs")
			}
			call := rec.find("--rdb")[0]
			if call.opts.Cmd[4] != tt.wantCLI || strings.Join(call.opts.Cmd[6:], " ") != "-p 6380 --rdb -" {
				t.Errorf("argv = %q", call.opts.Cmd[4:])
			}
			if len(call.opts.Env) != 1 || call.opts.Env[0] != "REDISCLI_AUTH="+redisSecret792 {
				t.Errorf("env = %v", call.opts.Env)
			}
			assertNoSecretOnArgv(t, rec, redisSecret792)
		})
	}
}

// redisFallbackRoute answers like a server whose ACL refuses SYNC: --rdb
// fails, INFO reports a BGSAVE completing on the second poll.
type redisFallbackServer struct {
	mu        sync.Mutex
	infos     int
	saved     bool
	configErr bool
	saves     int // -1 for a server without rdb_saves
	rdb       []byte
	bgsaveOut execScript
	finalOK   string
}

func (s *redisFallbackServer) route(o client.ExecCreateOptions) execScript {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case cmdHas(o, "--rdb"):
		// redis-cli prints the refusal and exits 1 (sendSync in redis-cli.c).
		return execFail(1, "SYNC with master failed: -NOPERM User vault has no permissions to run the 'sync' command\n")
	case cmdHas(o, "INFO persistence"):
		s.infos++
		switch {
		case !s.saved:
			return execOut(redisInfoPersistence(0, 1765600000, "ok", s.saves))
		case s.infos < 3:
			return execOut(redisInfoPersistence(1, 1765600000, "ok", s.saves))
		}
		after := s.saves
		if after >= 0 {
			after++
		}
		status := s.finalOK
		if status == "" {
			status = "ok"
		}
		return execOut(redisInfoPersistence(0, 1765600042, status, after))
	case cmdHas(o, "BGSAVE SCHEDULE"):
		s.saved = true
		if s.bgsaveOut.output != nil || s.bgsaveOut.exitCode != 0 {
			return s.bgsaveOut
		}
		return execOut("Background saving started\n")
	case cmdHas(o, "CONFIG GET dir"):
		if s.configErr {
			return execOut("NOPERM User vault has no permissions to run the 'config|get' command\n")
		}
		return execOut("dir\n/srv/redis\n")
	case cmdHas(o, "CONFIG GET dbfilename"):
		if s.configErr {
			return execOut("NOPERM User vault has no permissions to run the 'config|get' command\n")
		}
		return execOut("dbfilename\nsnap.rdb\n")
	case len(o.Cmd) == 3 && o.Cmd[0] == "cat":
		return execOut(string(s.rdb))
	}
	return execFail(127, "unexpected")
}

func init() {
	redisBGSavePoll = 0 // tests poll without waiting
}

// When SYNC is refused the dump falls back to BGSAVE, waits for the save to
// complete, reads the file CONFIG GET names (or the image default when
// CONFIG is refused too) and records a warning.
func TestRedisDumpFallsBackToBGSave(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		configErr bool
		saves     int
		wantPath  string
	}{
		{name: "redis 7 with CONFIG", saves: 4, wantPath: "/srv/redis/snap.rdb"},
		{name: "CONFIG refused uses the image layout", configErr: true, saves: 4, wantPath: "/data/dump.rdb"},
		{name: "server without rdb_saves", saves: -1, wantPath: "/srv/redis/snap.rdb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rdb := rdbFixture("REDIS0009")
			srv := &redisFallbackServer{configErr: tt.configErr, saves: tt.saves, rdb: rdb}
			f := backupFake458(redisContainer792(t, "redis:6.2", []string{"REDIS_PASSWORD=" + redisSecret792}, nil))
			rec := installRoutedExec(f, srv.route)
			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("redis"), t.TempDir(), noopProgress)
			if err != nil {
				t.Fatal(err)
			}
			rep := dumpReport790(t, res)
			if !rep.Captured || rep.Meta.UncompressedBytes != int64(len(rdb)) {
				t.Fatalf("report = %+v", rep)
			}
			if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "snapshot was taken with BGSAVE instead") || !strings.Contains(rep.Warnings[0], "NOPERM") {
				t.Errorf("warnings = %q", rep.Warnings)
			}
			cats := rec.find("cat --")
			if len(cats) != 1 || cats[0].opts.Cmd[2] != tt.wantPath {
				t.Errorf("cat = %+v, want %s", cats, tt.wantPath)
			}
			for _, c := range rec.find("--raw") {
				if len(c.opts.Env) != 1 || c.opts.Env[0] != "REDISCLI_AUTH="+redisSecret792 {
					t.Errorf("%q env = %v", c.joined(), c.opts.Env)
				}
			}
			assertNoSecretOnArgv(t, rec, redisSecret792)
		})
	}
}

// Every Redis dump failure fails soft and leaves no artefact behind.
func TestRedisDumpFailuresFailSoft(t *testing.T) {
	t.Parallel()

	good := rdbFixture("REDIS0011")
	tests := []struct {
		name        string
		route       func(o client.ExecCreateOptions) execScript
		wantFailure string
	}{
		{name: "not an RDB, BGSAVE refused", wantFailure: "BGSAVE fallback failed too", route: func(o client.ExecCreateOptions) execScript {
			if cmdHas(o, "--rdb") {
				return execOut("sending REPLCONF capa eof\nREDIS")
			}
			return execOut("NOPERM User vault has no permissions to run the 'info' command\n")
		}},
		{name: "short output", wantFailure: "only 5 bytes", route: func(o client.ExecCreateOptions) execScript {
			if cmdHas(o, "--rdb") {
				return execOut("REDIS")
			}
			return execFail(1, "Could not connect to Redis at 127.0.0.1:6379: Connection refused")
		}},
		{name: "truncated snapshot then BGSAVE error status", wantFailure: "BGSAVE finished with status \"err\"", route: (&redisFallbackServer{saves: 1, rdb: good, finalOK: "err"}).route},
		{name: "BGSAVE unexpected reply", wantFailure: "unexpected reply", route: (&redisFallbackServer{saves: 1, rdb: good, bgsaveOut: execOut("OK\n")}).route},
		{name: "snapshot file unreadable", wantFailure: "reading the BGSAVE snapshot", route: unreadableSnapshot792(good)},
		{name: "snapshot file not an RDB", wantFailure: "no REDIS or VALKEY magic", route: (&redisFallbackServer{saves: 1, rdb: []byte("garbage-file-contents")}).route},
		{name: "snapshot truncated", wantFailure: "no end-of-file marker", route: (&redisFallbackServer{saves: 1, rdb: good[:len(good)-12]}).route},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := backupFake458(redisContainer792(t, "redis:7", nil, nil))
			installRoutedExec(f, tt.route)
			dest := t.TempDir()
			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("redis"), dest, noopProgress)
			if err != nil {
				t.Fatalf("must fail soft: %v", err)
			}
			rep := dumpReport790(t, res)
			if rep.Captured || !strings.Contains(rep.Failure, tt.wantFailure) || rep.Meta.Kind != DatabaseRedis {
				t.Fatalf("report = %+v, want failure containing %q", rep, tt.wantFailure)
			}
			if _, err := os.Stat(filepath.Join(dest, RedisDumpFile+".zst")); !os.IsNotExist(err) {
				t.Error("partial artefact left behind")
			}
			if !hasVolumeArchive790(backupFileNames790(res)) {
				t.Error("volume not archived")
			}
		})
	}
}

func unreadableSnapshot792(rdb []byte) func(o client.ExecCreateOptions) execScript {
	srv := &redisFallbackServer{saves: 1, rdb: rdb}
	return func(o client.ExecCreateOptions) execScript {
		if len(o.Cmd) == 3 && o.Cmd[0] == "cat" {
			return execFail(1, "cat: /srv/redis/snap.rdb: Permission denied")
		}
		return srv.route(o)
	}
}

// A cancelled --rdb exec is not retried through BGSAVE.
func TestRedisDumpCancelledDoesNotFallBack(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	f := &fakeDocker458{}
	rec := installRoutedExec(f, func(client.ExecCreateOptions) execScript {
		cancel()
		return execFail(130, "")
	})
	dump := (&ContainerHandler{cli: f}).PreStopDatabaseDump(ctx, LiveDumpRequest{ContainerID: "c", ItemName: "redis", Image: "valkey/valkey:8", Running: true, StageDir: t.TempDir()})
	defer dump.Cleanup()
	if dump.Report.Captured || dump.Report.Meta.Kind != DatabaseValkey || len(rec.snapshot()) != 1 {
		t.Fatalf("report = %+v, execs = %d", dump.Report, len(rec.snapshot()))
	}
}

// Detection is by image name alone and does not mistake tools that share a
// name prefix for servers.
func TestDetectExecDumpDatabases(t *testing.T) {
	t.Parallel()

	tests := map[string]DatabaseKind{
		"mongo":                                         DatabaseMongoDB,
		"mongo:7.0.14-jammy":                            DatabaseMongoDB,
		"docker.io/library/mongo:8@sha256:abc":          DatabaseMongoDB,
		"bitnami/mongodb:8.0":                           DatabaseMongoDB,
		"mongodb/mongodb-community-server:7.0-ubi8":     DatabaseMongoDB,
		"percona/percona-server-mongodb:7.0":            DatabaseMongoDB,
		"redis:7-alpine":                                DatabaseRedis,
		"registry.local:5000/library/redis:7":           DatabaseRedis,
		"bitnami/redis:7.4":                             DatabaseRedis,
		"redis/redis-stack:latest":                      DatabaseRedis,
		"redis/redis-stack-server:7.4.0-v1":             DatabaseRedis,
		"valkey/valkey:9.0":                             DatabaseValkey,
		"bitnami/valkey:8.1":                            DatabaseValkey,
		"mongo-express":                                 DatabaseNone,
		"percona/mongodb_exporter:0.40":                 DatabaseNone,
		"rediscommander/redis-commander":                DatabaseNone,
		"redis/redisinsight:latest":                     DatabaseNone,
		"oliver006/redis_exporter":                      DatabaseNone,
		"bitnami/redis-sentinel:7":                      DatabaseNone,
		"bitnami/redis-cluster:7":                       DatabaseNone,
		"bitnami/valkey-cluster:8":                      DatabaseNone,
		"lscr.io/linuxserver/unifi-network-application": DatabaseNone,
		"": DatabaseNone,
	}
	for image, want := range tests {
		if got := DetectDatabase(image, nil); got != want {
			t.Errorf("DetectDatabase(%q) = %q, want %q", image, got, want)
		}
		if got := DetectDatabaseByImage(image); got != want {
			t.Errorf("DetectDatabaseByImage(%q) = %q, want %q", image, got, want)
		}
	}
	// The SQL engines still need their environment to corroborate.
	if got := DetectDatabase("postgres:16", nil); got != DatabaseNone {
		t.Errorf("postgres without env = %q", got)
	}
}

func TestRedisConnectionAndLayout(t *testing.T) {
	t.Parallel()

	c := RedisConnectionFor(DatabaseRedis, []string{"REDIS_PASSWORD=envpw", "REDIS_PORT_NUMBER=7000"}, []string{"redis-server --requirepass=cmdpw"})
	if c != (RedisConnection{CLI: "redis-cli", Port: 7000, Password: "cmdpw"}) {
		t.Errorf("connection = %+v", c)
	}
	if c := RedisConnectionFor(DatabaseValkey, nil, nil); c != (RedisConnection{CLI: "valkey-cli"}) {
		t.Errorf("unauthenticated = %+v", c)
	}
	if _, env := (RedisConnection{CLI: "redis-cli"}).command("PING"); env != nil {
		t.Errorf("no password must set no REDISCLI_AUTH, got %v", env)
	}

	tests := []struct {
		image string
		kind  DatabaseKind
		env   []string
		args  []string
		want  RedisDataLayout
	}{
		{image: "redis:7", kind: DatabaseRedis, want: RedisDataLayout{Dir: "/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "bitnami/redis:7", kind: DatabaseRedis, want: RedisDataLayout{Dir: "/bitnami/redis/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "bitnami/valkey:8", kind: DatabaseValkey, env: []string{"VALKEY_EXTRA_FLAGS=--dbfilename snap.rdb"},
			want: RedisDataLayout{Dir: "/bitnami/valkey/data", DBFilename: "snap.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "redis:7", kind: DatabaseRedis, args: []string{"redis-server", "--dir", "/var/lib/redis/", "--appendfilename", "a.aof", "--appenddirname", "aofs"},
			want: RedisDataLayout{Dir: "/var/lib/redis", DBFilename: "dump.rdb", AppendFilename: "a.aof", AppendDirname: "aofs"}},
	}
	if got := RedisDataLayoutFor(DatabaseRedis, "redis:7", nil, []string{"--dir", "relative"}); got.Dir != "/data" {
		t.Errorf("relative --dir must be ignored, got %q", got.Dir)
	}
	for _, tt := range tests {
		if got := RedisDataLayoutFor(tt.kind, tt.image, tt.env, tt.args); got != tt.want {
			t.Errorf("%s %v: layout = %+v, want %+v", tt.image, tt.args, got, tt.want)
		}
	}
}

func TestValidateRDB(t *testing.T) {
	t.Parallel()

	for _, header := range []string{"REDIS0009", "REDIS0011", "REDIS0012", "VALKEY080"} {
		good := rdbFixture(header)
		if n, err := ValidateRDB(bytes.NewReader(good)); err != nil || n != int64(len(good)) {
			t.Errorf("%s: %d, %v", header, n, err)
		}
	}
	// An RDB before version 5 has no checksum trailer.
	if _, err := ValidateRDB(strings.NewReader("REDIS0003\xfe\x00\xff")); err != nil {
		t.Errorf("RDB v3: %v", err)
	}
	bad := map[string]string{
		"empty":        "",
		"short":        "REDIS001",
		"bad magic":    "MYSQL0011xxxxxxxxxxxxxxxx",
		"bad version":  "REDISabcd\xff12345678",
		"no eof":       "REDIS0011\xfa\x09redis-ver\x057.2.4\x00\x00",
		"header only":  "REDIS0011",
		"zero version": "REDIS0000\xff12345678",
	}
	for name, b := range bad {
		if _, err := ValidateRDB(strings.NewReader(b)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Byte-at-a-time writes keep the trailer.
	v := NewRDBValidator(&bytes.Buffer{})
	for _, c := range rdbFixture("REDIS0011") {
		_, _ = v.Write([]byte{c})
	}
	if err := v.Finish(); err != nil {
		t.Errorf("byte-wise: %v", err)
	}
}

// PlaceRedisRDB writes the snapshot only when no AOF state exists, keeps
// the existing file's mode, and never touches the data directory on a bad
// snapshot.
func TestPlaceRedisRDB(t *testing.T) {
	t.Parallel()

	layout := RedisDataLayoutFor(DatabaseRedis, "redis:7", nil, nil)
	rdb := rdbFixture("REDIS0011")

	t.Run("placed over an existing dump.rdb", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		existing := filepath.Join(dir, "dump.rdb")
		writeFile458(t, existing, "old")
		if err := os.Chmod(existing, 0o640); err != nil {
			t.Fatal(err)
		}
		res, err := PlaceRedisRDB(dir, layout, bytes.NewReader(rdb))
		if err != nil || !res.Placed || res.Path != existing {
			t.Fatalf("res = %+v, %v", res, err)
		}
		if got := readFile458(t, existing); got != string(rdb) {
			t.Error("content not placed")
		}
		if info, _ := os.Stat(existing); info.Mode().Perm() != 0o640 {
			t.Errorf("mode = %v", info.Mode().Perm())
		}
		assertNoStagingLeft792(t, dir)
	})
	t.Run("new file gets 0644", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		res, err := PlaceRedisRDB(dir, layout, bytes.NewReader(rdb))
		if err != nil || !res.Placed {
			t.Fatalf("res = %+v, %v", res, err)
		}
		if info, _ := os.Stat(res.Path); info.Mode().Perm() != 0o644 {
			t.Errorf("mode = %v", info.Mode().Perm())
		}
	})
	for _, aof := range []string{"appendonly.aof", "appendonlydir"} {
		t.Run("refused with "+aof, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFile458(t, filepath.Join(dir, "dump.rdb"), "old")
			if aof == "appendonlydir" {
				if err := os.Mkdir(filepath.Join(dir, aof), 0o750); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFile458(t, filepath.Join(dir, aof), "*2\r\n")
			}
			res, err := PlaceRedisRDB(dir, layout, bytes.NewReader(rdb))
			if err != nil || res.Placed || !strings.Contains(res.Reason, aof) {
				t.Fatalf("res = %+v, %v", res, err)
			}
			if got := readFile458(t, filepath.Join(dir, "dump.rdb")); got != "old" {
				t.Error("dump.rdb overwritten despite AOF")
			}
		})
	}
	t.Run("invalid snapshot leaves the directory alone", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFile458(t, filepath.Join(dir, "dump.rdb"), "old")
		if _, err := PlaceRedisRDB(dir, layout, strings.NewReader("REDIS0011 truncated")); err == nil {
			t.Fatal("accepted a truncated snapshot")
		}
		if got := readFile458(t, filepath.Join(dir, "dump.rdb")); got != "old" {
			t.Error("existing dump.rdb replaced by an invalid snapshot")
		}
		assertNoStagingLeft792(t, dir)
	})
	t.Run("refusals", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := t.TempDir()
		if err := os.Symlink(filepath.Join(target, "x"), filepath.Join(dir, "dump.rdb")); err != nil {
			t.Fatal(err)
		}
		if res, err := PlaceRedisRDB(dir, layout, bytes.NewReader(rdb)); err != nil || res.Placed || !strings.Contains(res.Reason, "not a regular file") {
			t.Errorf("symlinked dump.rdb: %+v, %v", res, err)
		}
		bad := layout
		bad.DBFilename = "../escape.rdb"
		if res, err := PlaceRedisRDB(t.TempDir(), bad, bytes.NewReader(rdb)); err != nil || res.Placed {
			t.Errorf("escaping name: %+v, %v", res, err)
		}
		if _, err := PlaceRedisRDB("relative/dir", layout, bytes.NewReader(rdb)); err == nil {
			t.Error("relative directory accepted")
		}
		if _, err := PlaceRedisRDB(filepath.Join(dir, "missing"), layout, bytes.NewReader(rdb)); err == nil {
			t.Error("missing directory accepted")
		}
		file := filepath.Join(t.TempDir(), "f")
		writeFile458(t, file, "x")
		if res, err := PlaceRedisRDB(file, layout, bytes.NewReader(rdb)); err != nil || res.Placed {
			t.Errorf("file as directory: %+v, %v", res, err)
		}
	})
}

func assertNoStagingLeft792(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".vault-restore-") {
			t.Errorf("staging file %s left behind", e.Name())
		}
	}
}

func TestContainerHostPath(t *testing.T) {
	t.Parallel()

	binds := []string{"/mnt/user/appdata/redis:/data:rw", "appvol:/named", "/mnt/cache/x:/"}
	mounts := []hostMount{{Source: "/var/lib/docker/volumes/v/_data", Target: "/bitnami/redis/data"}}
	tests := map[string]string{
		"/data":               "/mnt/user/appdata/redis",
		"/data/sub/":          "/mnt/user/appdata/redis/sub",
		"/bitnami/redis/data": "/var/lib/docker/volumes/v/_data",
		"/database":           "/mnt/cache/x/database",
		"/named":              "/mnt/cache/x/named",
	}
	for in, want := range tests {
		if got, ok := containerHostPath(in, binds, mounts); !ok || got != want {
			t.Errorf("%s -> %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := containerHostPath("/data", nil, nil); ok {
		t.Error("no mounts must not resolve")
	}
}

// restoreWithDump792 prepares a restore fixture whose backup carried dump
// (as artefact) with metadata meta and, when replay, the replay marker.
func restoreWithDump792(t *testing.T, image string, env []string, artifact string, dump []byte, meta DatabaseDumpMeta, replay bool) restoreFixture458 {
	t.Helper()
	fx := newRestoreFixture458(t, true)
	rewriteConfig458(t, fx.sourceDir, func(m map[string]any) {
		cfg := m["Config"].(map[string]any)
		cfg["Image"] = image
		cfg["Env"] = env
	})
	writeFile458(t, filepath.Join(fx.sourceDir, artifact), string(dump))
	if err := WriteDatabaseDumpMeta(fx.sourceDir, meta); err != nil {
		t.Fatal(err)
	}
	if replay {
		writeFile458(t, filepath.Join(fx.sourceDir, DatabaseReplayMarker), "")
	}
	return fx
}

// A live (no_stop) Redis backup restores its snapshot as dump.rdb in the
// restored data directory before the container starts; nothing is exec'd.
func TestRestorePlacesRedisSnapshotBeforeStart(t *testing.T) {
	t.Parallel()

	rdb := rdbFixture("REDIS0011")
	fx := restoreWithDump792(t, "redis:7", nil, RedisDumpFile, rdb, DatabaseDumpMeta{Kind: DatabaseRedis, UncompressedBytes: int64(len(rdb)), Validated: true}, true)
	f, d := newRestoreDaemon458()
	var atStart string
	start := f.containerStart
	f.containerStart = func(ctx context.Context, id string) (client.ContainerStartResult, error) {
		b, _ := os.ReadFile(filepath.Join(fx.namedDir, "dump.rdb")) // #nosec G304 -- test path
		atStart = string(b)
		return start(ctx, id)
	}
	rec := installRoutedExec(f, func(client.ExecCreateOptions) execScript { return execFail(127, "no exec expected") })
	var saved string
	progress := func(_ string, _ int, msg string) {
		if after, ok := strings.CutPrefix(msg, "database dump saved to "); ok {
			saved = after
		}
	}
	if err := (&ContainerHandler{cli: f}).Restore(sameServerRestore(t), BackupItem{Name: "redis"}, fx.sourceDir, progress); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if atStart != string(rdb) {
		t.Fatalf("dump.rdb at container start = %q", atStart)
	}
	if len(d.started) != 1 || len(rec.snapshot()) != 0 || saved != "" {
		t.Errorf("started = %v, execs = %d, preserved = %q", d.started, len(rec.snapshot()), saved)
	}
}

// With AOF files in the restored data directory the snapshot is not placed:
// it is preserved beside appdata and the AOF state is left alone. A stopped
// backup (no replay marker) is preserved too.
func TestRestorePreservesRedisSnapshotWhenNotPlaced(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		aof    bool
		replay bool
	}{{name: "AOF present", aof: true, replay: true}, {name: "stopped backup", replay: false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rdb := rdbFixture("VALKEY080")
			fx := restoreWithDump792(t, "valkey/valkey:9", nil, RedisDumpFile+".zst", compressed792(t, rdb), DatabaseDumpMeta{Kind: DatabaseValkey, Validated: true}, tc.replay)
			if tc.aof {
				if err := os.MkdirAll(filepath.Join(fx.namedDir, "appendonlydir"), 0o750); err != nil {
					t.Fatal(err)
				}
			}
			f, _ := newRestoreDaemon458()
			var saved string
			progress := func(_ string, _ int, msg string) {
				if after, ok := strings.CutPrefix(msg, "database dump saved to "); ok {
					saved = after
				}
			}
			if err := (&ContainerHandler{cli: f}).Restore(sameServerRestore(t), BackupItem{Name: "valkey"}, fx.sourceDir, progress); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if _, err := os.Stat(filepath.Join(fx.namedDir, "dump.rdb")); !os.IsNotExist(err) {
				t.Error("dump.rdb placed although it must not be")
			}
			if filepath.Base(saved) != "app-"+RedisDumpFile+".zst" {
				t.Fatalf("preserved = %q", saved)
			}
			if got := readCompressed792(t, saved); !bytes.Equal(got, rdb) {
				t.Error("preserved snapshot differs")
			}
		})
	}
}

func compressed792(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, closeW, err := compressedWriter(&buf, CompressionZstd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := closeW(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A live MongoDB backup is replayed after start with mongorestore
// --archive --drop --oplogReplay once the server reports ready.
func TestRestoreReplaysMongoArchive(t *testing.T) {
	t.Parallel()

	archive := mongoArchiveFixture(2)
	env := []string{"MONGO_INITDB_ROOT_USERNAME=admin", "MONGO_INITDB_ROOT_PASSWORD=" + mongoSecret792}
	fx := restoreWithDump792(t, "mongo:7", env, MongoDumpFile, archive, DatabaseDumpMeta{Kind: DatabaseMongoDB, Validated: true, Oplog: true}, true)
	f, _ := newRestoreDaemon458()
	rec := installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
		switch {
		case cmdHas(o, "vault-ready"):
			return execOut("vault-ready\n")
		case cmdHas(o, "mongorestore"):
			return execOut("", "2026-12-13T10:00:00.000+0000\t2 document(s) restored successfully. 0 document(s) failed to restore.\n")
		}
		return execOut("")
	})
	if err := (&ContainerHandler{cli: f}).Restore(sameServerRestore(t), BackupItem{Name: "mongo"}, fx.sourceDir, noopProgress); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restores := rec.find("mongorestore")
	if len(restores) != 1 || strings.Join(restores[0].opts.Cmd[5:], " ") != "mongorestore --archive --drop --oplogReplay" {
		t.Fatalf("mongorestore execs = %+v", restores)
	}
	if _, rest, _ := strings.Cut(restores[0].stdin(), "\n"); rest != string(archive) {
		t.Error("archive not streamed after the config line")
	}
	if len(rec.removals(restores[0].opts.Cmd[4])) != 1 {
		t.Error("config file not removed")
	}
	assertNoSecretOnArgv(t, rec, "s3cr3t")
}

// The legacy name fallback: with no metadata, the artefact name decides the
// engine (database.rdb is Valkey on a Valkey image).
func TestRestoreDumpReplayWithoutMeta(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var ins restoreInspect
	ins.Config.Image = "valkey/valkey:8"
	if r := restoreDumpReplay(dir, filepath.Join(dir, RedisDumpFile+".gz"), ins); r.Kind != DatabaseValkey || !r.beforeStart() {
		t.Errorf("rdb = %+v", r)
	}
	if r := restoreDumpReplay(dir, filepath.Join(dir, MongoDumpFile), ins); r.Kind != DatabaseMongoDB || r.beforeStart() {
		t.Errorf("archive = %+v", r)
	}
	ins.Config.Image, ins.Config.Env = "postgres:16", []string{"POSTGRES_PASSWORD=x"}
	if r := restoreDumpReplay(dir, filepath.Join(dir, DatabaseDumpFile), ins); r.Kind != DatabasePostgres {
		t.Errorf("sql = %+v", r)
	}
	writeFile458(t, filepath.Join(dir, DatabaseDumpMetaFile), "{not json")
	if r := restoreDumpReplay(dir, filepath.Join(dir, MongoDumpFile), ins); r.Kind != DatabaseMongoDB {
		t.Errorf("unreadable metadata must fall back to the name, got %+v", r)
	}
	if r := restoreDumpReplay(dir, "", ins); r.Kind != DatabaseNone {
		t.Errorf("no dump = %+v", r)
	}
}

// placeDumpBeforeStart reports why a snapshot was not placed instead of
// failing the restore.
func TestPlaceDumpBeforeStartReasons(t *testing.T) {
	t.Parallel()

	rdb := rdbFixture("REDIS0011")
	dataDir := t.TempDir()
	staged := filepath.Join(t.TempDir(), RedisDumpFile)
	writeFile458(t, staged, string(rdb))
	broken := filepath.Join(t.TempDir(), RedisDumpFile)
	writeFile458(t, broken, "REDIS0011-not-really")
	r := dumpReplay{Kind: DatabaseRedis, Image: "redis:7"}
	var ins restoreInspect
	mounts := structuredHostMounts([]mounttypes.Mount{{Type: mounttypes.TypeBind, Source: dataDir, Target: "/data"}, {Type: mounttypes.TypeTmpfs, Target: "/tmp"}}, ins)
	if len(mounts) != 1 {
		t.Fatalf("mounts = %+v", mounts)
	}

	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, nil, nil); placed || !strings.Contains(reason, "no restored mount") {
		t.Errorf("no mount: %t %q", placed, reason)
	}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, filepath.Join(dataDir, "missing"), nil, mounts); placed || !strings.Contains(reason, "opening the dump failed") {
		t.Errorf("missing dump: %t %q", placed, reason)
	}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, broken, nil, mounts); placed || !strings.Contains(reason, "placing the snapshot failed") {
		t.Errorf("broken dump: %t %q", placed, reason)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if placed, _ := placeDumpBeforeStart(ctx, "r", r, staged, nil, mounts); placed {
		t.Error("placed despite a cancelled restore")
	}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, nil, mounts); !placed || reason != "" {
		t.Errorf("placement: %t %q", placed, reason)
	}
	if got := readFile458(t, filepath.Join(dataDir, "dump.rdb")); got != string(rdb) {
		t.Error("snapshot not placed")
	}
}

// A save that ends in an error status without advancing is reported.
func TestRedisBGSaveFailedStatus(t *testing.T) {
	t.Parallel()

	f := &fakeDocker458{}
	infos := 0
	installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
		switch {
		case cmdHas(o, "INFO"):
			infos++
			if infos == 1 {
				return execOut(redisInfoPersistence(0, 100, "ok", 2))
			}
			return execOut(redisInfoPersistence(0, 100, "err", 2))
		case cmdHas(o, "BGSAVE"):
			return execOut("Background saving scheduled\n")
		}
		return execFail(1, "")
	})
	err := (&ContainerHandler{cli: f}).redisBGSave(t.Context(), "c", RedisConnection{CLI: "redis-cli"})
	if err == nil || !strings.Contains(err.Error(), "rdb_last_bgsave_status:err") {
		t.Fatalf("err = %v", err)
	}
	if _, err := parseRedisPersistence("# Persistence\r\nloading:0\r\n"); err == nil {
		t.Error("INFO without rdb_bgsave_in_progress accepted")
	}
}

func TestDatabaseDumpArtifactNames(t *testing.T) {
	t.Parallel()

	want := map[DatabaseKind]string{DatabaseMongoDB: "database.archive", DatabaseRedis: "database.rdb", DatabaseValkey: "database.rdb", DatabasePostgres: "database.sql", DatabaseNone: "database.sql"}
	for kind, name := range want {
		if got := DatabaseDumpArtifact(kind); got != name {
			t.Errorf("%q -> %q, want %q", kind, got, name)
		}
	}
	for name, ok := range map[string]bool{"database.archive.zst": true, "database.rdb": true, "database.sql.gz": true, "database.rdb.bz2": false, "dump.rdb": false} {
		if isDatabaseDumpFile(name) != ok {
			t.Errorf("isDatabaseDumpFile(%q) != %t", name, ok)
		}
	}
	dir := t.TempDir()
	writeFile458(t, filepath.Join(dir, "database.rdb.gz"), "x")
	if got := findDatabaseDump(dir); filepath.Base(got) != "database.rdb.gz" {
		t.Errorf("findDatabaseDump = %q", got)
	}
}

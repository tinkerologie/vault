package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
		{image: "bitnami/redis:7", kind: DatabaseRedis, want: RedisDataLayout{Dir: "/bitnami/redis/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir", AppendOnly: true}},
		{image: "bitnami/valkey:8", kind: DatabaseValkey, env: []string{"VALKEY_EXTRA_FLAGS=--dbfilename snap.rdb", "VALKEY_AOF_ENABLED=no"},
			want: RedisDataLayout{Dir: "/bitnami/valkey/data", DBFilename: "snap.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "docker.io/bitnamilegacy/redis:7.2", kind: DatabaseRedis, env: []string{"REDIS_AOF_ENABLED=no"},
			want: RedisDataLayout{Dir: "/bitnami/redis/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "registry.example.com/mirror/bitnami/redis:7", kind: DatabaseRedis, env: []string{"REDIS_AOF_ENABLED=no"},
			want: RedisDataLayout{Dir: "/bitnami/redis/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "mycorp/cache:1", kind: DatabaseValkey, env: []string{"BITNAMI_APP_NAME=valkey", "VALKEY_AOF_ENABLED=no"},
			want: RedisDataLayout{Dir: "/bitnami/valkey/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "bitnamisecure/redis:latest", kind: DatabaseRedis, env: []string{"REDIS_DATA_DIR=/srv/redis/", "REDIS_AOF_ENABLED=no"},
			want: RedisDataLayout{Dir: "/srv/redis", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "redis:7", kind: DatabaseRedis, args: []string{"redis-server", "--dir", "/var/lib/redis/", "--appendfilename", "a.aof", "--appenddirname", "aofs", "--appendonly", "yes"},
			want: RedisDataLayout{Dir: "/var/lib/redis", DBFilename: "dump.rdb", AppendFilename: "a.aof", AppendDirname: "aofs", AppendOnly: true}},
		{image: "redis:7", kind: DatabaseRedis, args: []string{"redis-server --appendonly yes --appendonly no"},
			want: RedisDataLayout{Dir: "/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
		{image: "redis-bitnami-lookalike/redis:7", kind: DatabaseRedis,
			want: RedisDataLayout{Dir: "/data", DBFilename: "dump.rdb", AppendFilename: "appendonly.aof", AppendDirname: "appendonlydir"}},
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

	// Redis's CRC-64 check value (src/crc64.c).
	if got := rdbCRC64(0, []byte("123456789")); got != 0xe9c6d914c4b8d9ca {
		t.Fatalf("crc64(123456789) = %016x", got)
	}
	for _, header := range []string{"REDIS0009", "REDIS0011", "REDIS0012", "VALKEY080"} {
		good := rdbFixture(header)
		if n, err := ValidateRDB(bytes.NewReader(good)); err != nil || n != int64(len(good)) {
			t.Errorf("%s: %d, %v", header, n, err)
		}
	}
	good := rdbFixture("REDIS0011")
	flipped := append([]byte{}, good...)
	flipped[15] ^= 0x01
	// A stream cut so that the byte 9 from its end happens to be 0xFF
	// passed the old end-marker check; the checksum catches it.
	cut := append(rdbFixture("REDIS0011")[:20], 0xff, 1, 2, 3, 4, 5, 6, 7, 8)
	bad := map[string]string{
		"empty":                 "",
		"short":                 "REDIS001",
		"bad magic":             "MYSQL0011xxxxxxxxxxxxxxxx",
		"bad version":           "REDISabcd\xff12345678",
		"no eof":                "REDIS0011\xfa\x09redis-ver\x057.2.4\x00\x00",
		"header only":           "REDIS0011",
		"zero version":          "REDIS0000\xff12345678",
		"pre-checksum version":  "REDIS0003\xfe\x00\xff",
		"flipped byte":          string(flipped),
		"truncated at a 0xff":   string(cut),
		"truncated before tail": string(good[:len(good)-3]),
	}
	for name, b := range bad {
		if _, err := ValidateRDB(strings.NewReader(b)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Writes of every chunk size keep the running checksum and the tail.
	for chunk := 1; chunk <= len(good); chunk++ {
		v := NewRDBValidator(&bytes.Buffer{})
		for i := 0; i < len(good); i += chunk {
			_, _ = v.Write(good[i:min(i+chunk, len(good))])
		}
		if err := v.Finish(); err != nil || !v.ChecksumVerified() {
			t.Fatalf("chunk %d: %v, verified %t", chunk, err, v.ChecksumVerified())
		}
	}
	// A snapshot saved with rdbchecksum no is accepted but not verified.
	v := NewRDBValidator(io.Discard)
	_, _ = v.Write(rdbFixtureNoChecksum("REDIS0011"))
	if err := v.Finish(); err != nil || v.ChecksumVerified() {
		t.Errorf("no checksum: %v, verified %t", err, v.ChecksumVerified())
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
		if resolved, _ := filepath.EvalSymlinks(existing); err != nil || !res.Placed || res.Path != resolved {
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
		aof := layout
		aof.AppendOnly = true
		if res, err := PlaceRedisRDB(t.TempDir(), aof, bytes.NewReader(rdb)); err != nil || res.Placed || !strings.Contains(res.Reason, "appendonly yes") {
			t.Errorf("AOF enabled: %+v, %v", res, err)
		}
		oddAOF := layout
		oddAOF.AppendFilename, oddAOF.AppendDirname = "sub/a.aof", ""
		if res, err := PlaceRedisRDB(t.TempDir(), oddAOF, bytes.NewReader(rdb)); err != nil || !res.Placed {
			t.Errorf("AOF names with a path are not looked up: %+v, %v", res, err)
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
		if got, _, ok := containerHostPath(in, binds, mounts); !ok || got != want {
			t.Errorf("%s -> %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, src, _ := containerHostPath("/data/sub", binds, mounts); src != "/mnt/user/appdata/redis" {
		t.Errorf("mount source = %q", src)
	}
	if _, _, ok := containerHostPath("/data", nil, nil); ok {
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
	if restores[0].opts.Cmd[4] != mongoToolAuth || len(rec.fileWrites()) != 0 {
		t.Errorf("mongorestore argv = %q", restores[0].opts.Cmd)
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
	// A named volume whose name cannot be a path component is dropped.
	if err := json.Unmarshal([]byte(`{"Mounts":[{"Type":"volume","Name":"../evil","Source":"/root","Destination":"/x"}]}`), &ins); err != nil {
		t.Fatal(err)
	}
	mounts := restoredHostMounts([]mounttypes.Mount{{Type: mounttypes.TypeBind, Source: dataDir, Target: "/data"}, {Type: mounttypes.TypeTmpfs, Target: "/tmp"}}, ins, "/mnt/user/restore")
	if len(mounts) != 1 {
		t.Fatalf("mounts = %+v", mounts)
	}

	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, nil, nil, nil); placed || !strings.Contains(reason, "no restored mount") {
		t.Errorf("no mount: %t %q", placed, reason)
	}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, filepath.Join(dataDir, "missing"), nil, mounts, nil); placed || !strings.Contains(reason, "opening the dump failed") {
		t.Errorf("missing dump: %t %q", placed, reason)
	}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, broken, nil, mounts, nil); placed || !strings.Contains(reason, "placing the snapshot failed") {
		t.Errorf("broken dump: %t %q", placed, reason)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if placed, _ := placeDumpBeforeStart(ctx, "r", r, staged, nil, mounts, nil); placed {
		t.Error("placed despite a cancelled restore")
	}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, nil, mounts, nil); !placed || reason != "" {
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

// placeFixture792 stages a snapshot and returns placement inputs for a
// server whose /data is bind-mounted from a fresh temporary directory.
func placeFixture792(t *testing.T) (dataDir, staged string) {
	t.Helper()
	dataDir = t.TempDir()
	staged = filepath.Join(t.TempDir(), RedisDumpFile)
	writeFile458(t, staged, string(rdbFixture("REDIS0011")))
	return dataDir, staged
}

// A tampered backup cannot steer the snapshot outside the restore's own
// in-place locations: a bind (or named volume) sourced from /root/.ssh with
// --dbfilename authorized_keys is refused before anything is written. The
// refusal comes from the path as written, so it holds without reading /root.
func TestPlaceDumpBeforeStartRefusesTamperedBackup(t *testing.T) {
	t.Parallel()

	_, staged := placeFixture792(t)
	r := dumpReplay{Kind: DatabaseRedis, Image: "redis:7", Args: []string{"redis-server", "--dbfilename", "authorized_keys"}}

	placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, []string{"/root/.ssh:/data"}, nil, nil)
	if placed || !strings.Contains(reason, "/root/.ssh") || !strings.Contains(reason, "outside the approved locations") {
		t.Errorf("bind: %t %q", placed, reason)
	}

	var ins restoreInspect
	if err := json.Unmarshal([]byte(`{"Mounts":[{"Type":"volume","Name":"keys","Source":"/root/.ssh","Destination":"/data"}]}`), &ins); err != nil {
		t.Fatal(err)
	}
	placed, reason = placeDumpBeforeStart(t.Context(), "r", r, staged, nil, restoredHostMounts(nil, ins, ""), nil)
	if placed || !strings.Contains(reason, "outside the approved locations") {
		t.Errorf("named volume: %t %q", placed, reason)
	}

	// A path the data directory reaches through the mount may not be one
	// either: /mnt itself is not an in-place target.
	placed, reason = placeDumpBeforeStart(t.Context(), "r", r, staged, []string{"/mnt:/data"}, nil, nil)
	if placed || !strings.Contains(reason, "outside the approved locations") {
		t.Errorf("mount at /mnt: %t %q", placed, reason)
	}

	// File names are checked too: a dbfilename with a path is refused.
	dataDir, _ := placeFixture792(t)
	r.Args = []string{"redis-server", "--dbfilename", "../../etc/cron.d/x"}
	if placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, []string{dataDir + ":/data"}, nil, nil); placed || !strings.Contains(reason, "not a plain file name") {
		t.Errorf("path in dbfilename: %t %q", placed, reason)
	}
}

// A symlink planted in the restored data tree cannot carry the snapshot
// outside its mount: a symlinked intermediate directory, or a symlinked data
// directory, is refused and the target is untouched.
func TestPlaceDumpBeforeStartRefusesPlantedSymlink(t *testing.T) {
	t.Parallel()

	for _, dir := range []string{"/data/link/sub", "/data/link"} {
		dataDir, staged := placeFixture792(t)
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dataDir, "link")); err != nil {
			t.Fatal(err)
		}
		r := dumpReplay{Kind: DatabaseRedis, Image: "redis:7", Args: []string{"redis-server", "--dir", dir}}
		placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, []string{dataDir + ":/data"}, nil, nil)
		if placed || !strings.Contains(reason, "through a symlink") {
			t.Errorf("%s: %t %q", dir, placed, reason)
		}
		for _, p := range []string{filepath.Join(outside, "dump.rdb"), filepath.Join(outside, "sub", "dump.rdb")} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s: snapshot written through the symlink to %s", dir, p)
			}
		}
	}
}

// The server's mounted redis.conf decides AOF and the data layout; flags
// override it; and when the config cannot be read, or includes other files,
// the snapshot is preserved rather than placed.
func TestPlaceDumpBeforeStartHonoursRedisConf(t *testing.T) {
	t.Parallel()

	const confPath = "/usr/local/etc/redis/redis.conf"
	tests := []struct {
		name       string
		conf       string // "" for no config mount
		args       []string
		workDir    string
		env        []string
		image      string
		mkdir      string
		wantPlaced string // path under dataDir; "" when refused
		wantReason string
		// bitnamiConf files are mounted at /opt/bitnami/redis/mounted-etc.
		bitnamiConf map[string]string
	}{
		{name: "appendonly yes", conf: "# comment\n\nappendonly\nappendonly yes\n", args: []string{"redis-server", confPath}, wantReason: "AOF persistence is enabled"},
		{name: "layout from config", conf: "dir /data/db\ndbfilename \"snap.rdb\"\nappendonly no\n", args: []string{"redis-server", confPath}, mkdir: "db", wantPlaced: "db/snap.rdb"},
		{name: "flags override config", conf: "appendonly yes\n", args: []string{"redis-server", confPath, "--appendonly", "no"}, wantPlaced: "dump.rdb"},
		{name: "leading .conf argument", conf: "APPENDONLY YES\n", args: []string{confPath}, wantReason: "AOF persistence is enabled"},
		{name: "relative dir with working dir", conf: "dir ./\n", args: []string{"redis-server", confPath}, workDir: "/data", wantPlaced: "dump.rdb"},
		{name: "relative dir without working dir", conf: "dir ./\n", args: []string{"redis-server", confPath}, wantReason: "relative"},
		{name: "include", conf: "include /etc/redis/extra.conf\n", args: []string{"redis-server", confPath}, wantReason: "includes other config files"},
		{name: "config not on a restored mount", args: []string{"redis-server", "/etc/redis/redis.conf"}, wantReason: "cannot read"},
		{name: "bitnami default AOF", image: "bitnami/redis:7.4", wantReason: "AOF persistence is enabled"},
		{name: "bitnami AOF disabled", image: "bitnami/redis:7.4", env: []string{"REDIS_AOF_ENABLED=no"}, mkdir: "data", wantPlaced: "data/dump.rdb"},
		{name: "bitnami mounted overrides enable AOF", image: "bitnami/redis:7.4", env: []string{"REDIS_AOF_ENABLED=no"}, mkdir: "data",
			bitnamiConf: map[string]string{"overrides.conf": "appendonly yes\n"}, wantReason: "AOF persistence is enabled"},
		{name: "bitnami full config wins over overrides", image: "bitnami/redis:7.4", mkdir: "data",
			bitnamiConf: map[string]string{"redis.conf": "appendonly no\ndir /bitnami/redis/data\n", "overrides.conf": "appendonly yes\n"}, wantPlaced: "data/dump.rdb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dataDir, staged := placeFixture792(t)
			if tt.mkdir != "" {
				if err := os.MkdirAll(filepath.Join(dataDir, tt.mkdir), 0o750); err != nil {
					t.Fatal(err)
				}
			}
			image := tt.image
			if image == "" {
				image = "redis:7"
			}
			target := "/data"
			if strings.HasPrefix(image, "bitnami/") {
				target = "/bitnami/redis"
			}
			binds := []string{dataDir + ":" + target}
			if tt.conf != "" {
				confDir := t.TempDir()
				writeFile458(t, filepath.Join(confDir, "redis.conf"), tt.conf)
				binds = append(binds, confDir+":/usr/local/etc/redis:ro")
			}
			if tt.bitnamiConf != nil {
				confDir := t.TempDir()
				for name, body := range tt.bitnamiConf {
					writeFile458(t, filepath.Join(confDir, name), body)
				}
				binds = append(binds, confDir+":/opt/bitnami/redis/mounted-etc")
			}
			r := dumpReplay{Kind: DatabaseRedis, Image: image, Env: tt.env, Args: tt.args, WorkingDir: tt.workDir}
			placed, reason := placeDumpBeforeStart(t.Context(), "r", r, staged, binds, nil, nil)
			if tt.wantPlaced != "" {
				if !placed || readFile458(t, filepath.Join(dataDir, tt.wantPlaced)) != string(rdbFixture("REDIS0011")) {
					t.Fatalf("placed %t %q, want %s", placed, reason, tt.wantPlaced)
				}
				return
			}
			if placed || !strings.Contains(reason, tt.wantReason) {
				t.Fatalf("placed %t %q, want reason %q", placed, reason, tt.wantReason)
			}
			if _, err := os.Stat(filepath.Join(dataDir, "dump.rdb")); !os.IsNotExist(err) {
				t.Error("snapshot placed although refused")
			}
		})
	}
}

// Bitnami Valkey's optional mounted config is named after the app.
func TestRedisConfigFileBitnamiValkey(t *testing.T) {
	t.Parallel()

	if f, optional := redisConfigFiles(DatabaseValkey, "bitnami/valkey:8", nil, nil); len(f) != 2 || f[0] != "/opt/bitnami/valkey/mounted-etc/valkey.conf" || f[1] != "/opt/bitnami/valkey/mounted-etc/overrides.conf" || !optional {
		t.Errorf("config = %q, %t", f, optional)
	}
	if f, _ := redisConfigFiles(DatabaseRedis, "redis:7", nil, []string{"redis-server", "--port", "6380"}); f != nil {
		t.Errorf("flags only = %q", f)
	}
}

// readRestoredFile refuses anything but a small regular file.
func TestReadRestoredFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("#", redisConfigMaxBytes+1)
	writeFile458(t, filepath.Join(dir, "big.conf"), big)
	binds := []string{dir + ":/etc/redis"}
	for p, wantAbsent := range map[string]bool{"/etc/redis/sub": false, "/etc/redis/big.conf": false, "/etc/redis/missing.conf": true} {
		if _, reason, absent := readRestoredFile(p, binds, nil); !strings.Contains(reason, "not a readable regular file") || absent != wantAbsent {
			t.Errorf("%s: %q absent %t", p, reason, absent)
		}
	}
	if _, _, absent := readRestoredFile("/elsewhere/x.conf", binds, nil); !absent {
		t.Error("unmounted path not absent")
	}
	if _, reason, absent := readRestoredFile("/etc/redis/no/such/dir/x.conf", binds, nil); !absent || reason == "" {
		t.Errorf("missing directory: %q absent %t", reason, absent)
	}
}

// A BGSAVE refused because another save is running waits for that save to
// finish, then asks again, so the snapshot is never older than the request.
func TestRedisBGSaveWaitsForRunningSave(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	bgsaves, saves, running := 0, 5, true
	f := &fakeDocker458{}
	route := func(o client.ExecCreateOptions) execScript {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case cmdHas(o, "INFO"):
			if running {
				running = false // the other save finishes after this poll
				return execOut(redisInfoPersistence(1, 100, "ok", saves))
			}
			return execOut(redisInfoPersistence(0, 100, "ok", saves))
		case cmdHas(o, "BGSAVE"):
			bgsaves++
			if bgsaves == 1 {
				saves++ // the running save completes
				return execOut("ERR Background save already in progress\n")
			}
			saves++ // ours completes by the next poll
			return execOut("Background saving started\n")
		}
		return execFail(1, "")
	}
	installRoutedExec(f, route)
	if err := (&ContainerHandler{cli: f}).redisBGSave(t.Context(), "c", RedisConnection{CLI: "redis-cli"}); err != nil {
		t.Fatal(err)
	}
	if bgsaves != 2 {
		t.Errorf("BGSAVE sent %d times, want 2", bgsaves)
	}

	// Cancelled while waiting for the running save.
	f2 := &fakeDocker458{}
	ctx, cancel := context.WithCancel(t.Context())
	installRoutedExec(f2, func(o client.ExecCreateOptions) execScript {
		switch {
		case cmdHas(o, "INFO"):
			return execOut(redisInfoPersistence(1, 100, "ok", 1))
		case cmdHas(o, "BGSAVE"):
			cancel()
			return execOut("ERR Background save already in progress\n")
		}
		return execFail(1, "")
	})
	if err := (&ContainerHandler{cli: f2}).redisBGSave(ctx, "c", RedisConnection{CLI: "redis-cli"}); err == nil {
		t.Error("cancelled wait succeeded")
	}
}

// A snapshot saved without a checksum is kept, but recorded as not
// validated, with a warning.
func TestRedisDumpWithoutChecksumIsUnverified(t *testing.T) {
	t.Parallel()

	rdb := rdbFixtureNoChecksum("REDIS0011")
	f := backupFake458(redisContainer792(t, "redis:7", nil, nil))
	installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
		if cmdHas(o, "--rdb") {
			return execOut(string(rdb), redisRDBStderr)
		}
		return execFail(127, "unexpected")
	})
	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), dumpItem792("redis"), t.TempDir(), noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	rep := dumpReport790(t, res)
	if !rep.Captured || rep.Meta.Validated || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "rdbchecksum no") {
		t.Fatalf("report = %+v", rep)
	}
}

// The snapshot goes only into a mount this restore wrote: a data directory
// the restore left alone (excluded at backup, or outside the selected
// files) keeps its own dump.rdb, and the snapshot is preserved instead.
func TestRestoreDoesNotPlaceRedisSnapshotInAMountItDidNotRestore(t *testing.T) {
	t.Parallel()

	rdb := rdbFixture("REDIS0011")
	fx := restoreWithDump792(t, "redis:7", nil, RedisDumpFile, rdb, DatabaseDumpMeta{Kind: DatabaseRedis, UncompressedBytes: int64(len(rdb)), Validated: true}, true)
	writeFile458(t, filepath.Join(fx.namedDir, "dump.rdb"), "live data")
	f, _ := newRestoreDaemon458()
	var saved string
	progress := func(_ string, _ int, msg string) {
		if after, ok := strings.CutPrefix(msg, "database dump saved to "); ok {
			saved = after
		}
	}
	item := BackupItem{Name: "redis", Settings: map[string]any{"restore_file_paths": []any{"/config/a.txt"}}}
	if err := (&ContainerHandler{cli: f}).Restore(sameServerRestore(t), item, fx.sourceDir, progress); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(fx.namedDir, "dump.rdb")); string(b) != "live data" { // #nosec G304 -- test path
		t.Fatalf("dump.rdb in the unrestored /data = %q", b)
	}
	if saved == "" {
		t.Fatal("the snapshot was neither placed nor preserved")
	}
}

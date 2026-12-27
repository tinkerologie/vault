package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	cerrdefs "github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// drillDocker fakes the Docker Engine API calls a Restore Drill makes, in
// the shapes the moby client returns them. Any call that could reach the
// network or a production container (pull, stop, tag, load, save) fails the
// test.
type drillDocker struct {
	mockDockerClient
	t *testing.T

	mu         sync.Mutex
	images     map[string]image.InspectResponse // by reference or ID
	inspectErr error
	// inspectHook, when set, runs before each image lookup.
	inspectHook func()
	creates     []client.ContainerCreateOptions
	created     map[string]bool // live drill containers by ID
	removed     []client.ContainerRemoveOptions
	removedIDs  []string
	started     []string
	state       container.State
	list        []container.Summary
	reaping     bool
	logs        string
	execs       []execCall
	// exec decides each command's output, stderr and exit code.
	exec   func(cmd, env []string) (stdout, stderr string, exit int)
	execID int
	exits  map[string]int
	conns  map[string]*fakeExecConn
	// blockStart makes ContainerStart wait for ctx, modelling a hung daemon.
	onCreate func()
}

type execCall struct {
	Cmd, Env []string
	ID       string
}

func newDrillDocker(t *testing.T) *drillDocker {
	return &drillDocker{
		t: t, images: map[string]image.InspectResponse{}, created: map[string]bool{},
		exits: map[string]int{}, conns: map[string]*fakeExecConn{},
		state: container.State{Status: container.StateRunning, Running: true},
	}
}

func (d *drillDocker) addImage(id string, refs []string, volumes []string, user string) {
	cfg := &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{User: user, Volumes: map[string]struct{}{}}}
	for _, v := range volumes {
		cfg.Volumes[v] = struct{}{}
	}
	resp := image.InspectResponse{ID: id, Config: cfg}
	d.images[id] = resp
	for _, r := range refs {
		d.images[r] = resp
	}
}

func (d *drillDocker) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if d.inspectHook != nil {
		d.inspectHook()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inspectErr != nil {
		return client.ImageInspectResult{}, d.inspectErr
	}
	img, ok := d.images[ref]
	if !ok {
		return client.ImageInspectResult{}, cerrdefs.ErrNotFound.WithMessage("No such image: " + ref)
	}
	return client.ImageInspectResult{InspectResponse: img}, nil
}

func (d *drillDocker) ImagePull(context.Context, string, client.ImagePullOptions) (client.ImagePullResponse, error) {
	d.t.Errorf("a Restore Drill pulled an image")
	return nil, errors.New("pull refused")
}

func (d *drillDocker) ImageTag(context.Context, client.ImageTagOptions) (client.ImageTagResult, error) {
	d.t.Errorf("a Restore Drill tagged an image")
	return client.ImageTagResult{}, errors.New("tag refused")
}

func (d *drillDocker) ContainerStop(context.Context, string, client.ContainerStopOptions) (client.ContainerStopResult, error) {
	d.t.Errorf("a Restore Drill stopped a container")
	return client.ContainerStopResult{}, errors.New("stop refused")
}

func (d *drillDocker) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	d.mu.Lock()
	d.creates = append(d.creates, o)
	id := fmt.Sprintf("drill%02d", len(d.creates))
	d.created[id] = true
	cb := d.onCreate
	d.mu.Unlock()
	if cb != nil {
		cb()
	}
	return client.ContainerCreateResult{ID: id}, nil
}

func (d *drillDocker) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, id)
	return client.ContainerStartResult{}, nil
}

func (d *drillDocker) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.state
	return client.ContainerInspectResult{Container: container.InspectResponse{ID: id, State: &st}}, nil
}

func (d *drillDocker) ContainerRemove(_ context.Context, id string, o client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, o)
	d.removedIDs = append(d.removedIDs, id)
	delete(d.created, id)
	return client.ContainerRemoveResult{}, nil
}

func (d *drillDocker) ContainerList(_ context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	// The reaper filters by the drill label; ListItems lists everything.
	if !o.All || (d.reaping && !o.Filters["label"][DrillLabel+"=true"]) {
		d.t.Errorf("list options = %+v; want all containers (filtered by the drill label when reaping)", o)
	}
	return client.ContainerListResult{Items: d.list}, nil
}

func (d *drillDocker) ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	return io.NopCloser(bytes.NewReader(muxStream(muxFrame(2, d.logs)))), nil
}

func (d *drillDocker) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.execID++
	id := fmt.Sprintf("exec-%d", d.execID)
	d.execs = append(d.execs, execCall{Cmd: o.Cmd, Env: o.Env, ID: id})
	return client.ExecCreateResult{ID: id}, nil
}

func (d *drillDocker) ExecAttach(_ context.Context, id string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	d.mu.Lock()
	var call execCall
	for _, c := range d.execs {
		if c.ID == id {
			call = c
		}
	}
	d.mu.Unlock()
	stdout, stderr, exit := "", "", 0
	if d.exec != nil {
		stdout, stderr, exit = d.exec(call.Cmd, call.Env)
	}
	conn := newFakeExecConn()
	d.mu.Lock()
	d.exits[id] = exit
	d.conns[id] = conn
	d.mu.Unlock()
	var frames [][]byte
	if stdout != "" {
		frames = append(frames, muxFrame(1, stdout))
	}
	if stderr != "" {
		frames = append(frames, muxFrame(2, stderr))
	}
	res := client.ExecAttachResult{}
	res.Conn = halfCloseConn{conn}
	res.Reader = bufio.NewReader(bytes.NewReader(muxStream(frames...)))
	return res, nil
}

func (d *drillDocker) ExecInspect(_ context.Context, id string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return client.ExecInspectResult{ID: id, ExitCode: d.exits[id]}, nil
}

func (d *drillDocker) stdinOf(match string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.execs {
		if strings.Contains(strings.Join(c.Cmd, " "), match) {
			if conn := d.conns[c.ID]; conn != nil {
				return conn.stdinString()
			}
		}
	}
	return ""
}

var _ dockerClient = (*drillDocker)(nil)

const pgImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// healthyExec answers like healthy servers of every engine.
func healthyExec(cmd, _ []string) (string, string, int) {
	line := strings.Join(cmd, " ")
	switch {
	case strings.Contains(line, "pg_isready"):
		return "", "", 0
	case strings.Contains(line, "SELECT count(*) FROM pg_database"):
		return "3\n", "", 0
	case strings.HasPrefix(line, "psql"):
		return "", "", 0
	case strings.Contains(line, "SHOW DATABASES"):
		return "information_schema\nmysql\nnextcloud\nperformance_schema\nsys\n", "", 0
	case strings.Contains(line, "mysqladmin") && strings.Contains(line, "ping"):
		return "mysqld is alive\n", "", 0
	case strings.Contains(line, mysqlClientScript):
		return "", "", 0
	case strings.Contains(line, "vault-ready"):
		return "vault-ready\n", "", 0
	case strings.Contains(line, "listDatabases"):
		return "vault-dbs:4\n", "", 0
	case strings.Contains(line, "mongorestore"):
		return "", "2026-12-13T10:00:00.000+0000\t3 document(s) restored successfully. 0 document(s) failed to restore.\n", 0
	case strings.Contains(line, "check-rdb"):
		return "[offset 0] Checking RDB file dump.rdb\n[offset 123] \\o/ RDB looks OK! \\o/\n", "", 0
	case strings.HasSuffix(line, "PING"):
		return "PONG\n", "", 0
	case strings.HasSuffix(line, "DBSIZE"):
		return "42\n", "", 0
	}
	return "", "unexpected command " + line, 127
}

func drillRequest(t *testing.T, kind DatabaseKind, body string) DumpDrillRequest {
	t.Helper()
	stage := t.TempDir()
	dump := filepath.Join(stage, "dump")
	if err := os.WriteFile(dump, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	server := filepath.Join(stage, "server")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	return DumpDrillRequest{Kind: kind, DumpPath: dump, ServerDir: server,
		Image: DrillImage{Ref: "postgres:16", ID: pgImageID}}
}

func TestDrillDatabaseDumpPostgresIsolatedAndReplayed(t *testing.T) {
	d := newDrillDocker(t)
	d.addImage(pgImageID, []string{"postgres:16"}, []string{"/var/lib/postgresql/data"}, "")
	d.exec = healthyExec
	h := &ContainerHandler{cli: d}
	req := drillRequest(t, DatabasePostgres, "CREATE ROLE app;\nCREATE DATABASE app;\n")
	req.Limits = DumpDrillLimits{MemoryBytes: 512 << 20}

	res := h.DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillPassed {
		t.Fatalf("status = %q (%s), want passed", res.Status, res.Error)
	}
	if res.UsedTagFallback || !strings.Contains(res.ImageRef, "postgres:16") {
		t.Fatalf("image = %q fallback=%v; want the pinned image", res.ImageRef, res.UsedTagFallback)
	}
	if !strings.Contains(res.ProbeDetail, "3 databases") {
		t.Fatalf("probe = %q", res.ProbeDetail)
	}
	if len(d.creates) != 1 {
		t.Fatalf("creates = %d", len(d.creates))
	}
	o := d.creates[0]
	hc := o.HostConfig
	if o.Config.Image != pgImageID {
		t.Errorf("image = %q, want the pinned ID", o.Config.Image)
	}
	if hc.NetworkMode != "none" || hc.Privileged || hc.AutoRemove || hc.PublishAllPorts ||
		len(hc.PortBindings) != 0 || len(hc.VolumesFrom) != 0 || len(hc.Devices) != 0 || len(hc.Binds) != 0 ||
		hc.RestartPolicy.Name != container.RestartPolicyDisabled || len(o.Config.ExposedPorts) != 0 || o.NetworkingConfig != nil {
		t.Errorf("isolation = %+v", hc)
	}
	if !slices.Equal(hc.SecurityOpt, []string{"no-new-privileges:true"}) || !slices.Equal(hc.CapDrop, []string{"ALL"}) {
		t.Errorf("security = %v drop=%v", hc.SecurityOpt, hc.CapDrop)
	}
	for _, c := range hc.CapAdd {
		if !slices.Contains(drillCaps, c) {
			t.Errorf("unexpected capability %s", c)
		}
	}
	if hc.Memory != 512<<20 || hc.MemorySwap != hc.Memory || hc.NanoCPUs != DefaultDrillNanoCPUs || hc.PidsLimit == nil || *hc.PidsLimit != DefaultDrillPids {
		t.Errorf("limits = mem %d swap %d cpu %d", hc.Memory, hc.MemorySwap, hc.NanoCPUs)
	}
	if len(hc.Mounts) != 1 || hc.Mounts[0].Target != "/var/lib/postgresql/data" || !strings.HasPrefix(hc.Mounts[0].Source, req.ServerDir+string(os.PathSeparator)) {
		t.Errorf("mounts = %+v; want the image volume on the drill's own staging", hc.Mounts)
	}
	if o.Config.Labels[DrillLabel] != "true" || !strings.HasPrefix(o.Name, DrillContainerPrefix+"postgres-") {
		t.Errorf("label/name = %v %q", o.Config.Labels, o.Name)
	}
	// Generated credentials only: nothing else in the environment.
	var pw string
	for _, e := range o.Config.Env {
		k, v, _ := strings.Cut(e, "=")
		switch k {
		case "POSTGRES_PASSWORD":
			pw = v
		case "POSTGRES_USER":
			if !strings.HasPrefix(v, "vault_drill_") {
				t.Errorf("bootstrap user %q", v)
			}
		case "POSTGRES_DB":
		default:
			t.Errorf("unexpected env %s", k)
		}
	}
	if len(pw) < 32 {
		t.Fatalf("password %q is not a generated secret", pw)
	}
	// Replay streams the dump with ON_ERROR_STOP and the password in the
	// exec environment, never on argv.
	var replay execCall
	for _, c := range d.execs {
		if c.Cmd[0] == "psql" && slices.Contains(c.Cmd, "ON_ERROR_STOP=1") {
			replay = c
		}
		if strings.Contains(strings.Join(c.Cmd, " "), pw) {
			t.Errorf("password on argv: %v", c.Cmd)
		}
	}
	if replay.ID == "" || !slices.Contains(replay.Env, "PGPASSWORD="+pw) {
		t.Fatalf("replay exec = %+v", replay)
	}
	if got := d.stdinOf("ON_ERROR_STOP=1"); got != "CREATE ROLE app;\nCREATE DATABASE app;\n" {
		t.Errorf("replayed %q", got)
	}
	if len(d.removedIDs) != 1 || !d.removed[0].Force || !d.removed[0].RemoveVolumes {
		t.Errorf("removed = %v %+v; want forced removal with volumes", d.removedIDs, d.removed)
	}
}

func TestDrillDatabaseDumpEveryEngine(t *testing.T) {
	cases := []struct {
		kind    DatabaseKind
		ref     string
		volumes []string
		want    string
		envKeys []string
	}{
		{DatabaseMySQL, "mysql:8.4", []string{"/var/lib/mysql"}, "5 databases", []string{"MYSQL_ROOT_PASSWORD", "MARIADB_ROOT_PASSWORD"}},
		{DatabaseMariaDB, "mariadb:11", []string{"/var/lib/mysql"}, "5 databases", []string{"MYSQL_ROOT_PASSWORD", "MARIADB_ROOT_PASSWORD"}},
		{DatabaseMongoDB, "mongo:7", []string{"/data/configdb", "/data/db"}, "4 databases", nil},
		{DatabaseRedis, "redis:7.2", []string{"/data"}, "DBSIZE 42", nil},
		{DatabaseValkey, "valkey/valkey:8", []string{"/data"}, "DBSIZE 42", nil},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			d := newDrillDocker(t)
			id := "sha256:" + strings.Repeat("2", 64)
			d.addImage(id, []string{tc.ref}, tc.volumes, "")
			d.exec = healthyExec
			h := &ContainerHandler{cli: d}
			req := drillRequest(t, tc.kind, "dump-bytes")
			req.Image = DrillImage{Ref: tc.ref, ID: id}
			req.Oplog = tc.kind == DatabaseMongoDB
			res := h.DrillDatabaseDump(context.Background(), req)
			if res.Status != DumpDrillPassed || !strings.Contains(res.ProbeDetail, tc.want) {
				t.Fatalf("result = %+v", res)
			}
			o := d.creates[0]
			if len(o.HostConfig.Mounts) != len(tc.volumes) || o.HostConfig.NetworkMode != "none" {
				t.Fatalf("mounts = %+v", o.HostConfig.Mounts)
			}
			var keys []string
			for _, e := range o.Config.Env {
				k, _, _ := strings.Cut(e, "=")
				keys = append(keys, k)
			}
			if !slices.Equal(keys, tc.envKeys) {
				t.Errorf("env keys = %v, want %v", keys, tc.envKeys)
			}
			switch tc.kind {
			case DatabaseMongoDB:
				if got := d.stdinOf("mongorestore"); got != "dump-bytes" {
					t.Errorf("mongorestore stdin = %q", got)
				}
				var restore []string
				for _, c := range d.execs {
					if slices.Contains(c.Cmd, "mongorestore") {
						restore = c.Cmd
					}
				}
				if !slices.Contains(restore, "--drop") || !slices.Contains(restore, "--oplogReplay") || !slices.Contains(restore, "--archive") {
					t.Errorf("mongorestore = %v", restore)
				}
			case DatabaseRedis, DatabaseValkey:
				cmd := o.Config.Cmd
				if !slices.Contains(cmd, "--appendonly") || cmd[slices.Index(cmd, "--appendonly")+1] != "no" || cmd[slices.Index(cmd, "--dir")+1] != "/data" {
					t.Errorf("server command = %v", cmd)
				}
				placed := filepath.Join(o.HostConfig.Mounts[0].Source, "dump.rdb")
				if b, err := os.ReadFile(placed); err != nil || string(b) != "dump-bytes" {
					t.Errorf("snapshot not placed in the server's data dir: %v %q", err, b)
				}
				if tc.kind == DatabaseValkey && !strings.Contains(strings.Join(cmd, " "), "valkey-server") {
					t.Errorf("valkey command = %v", cmd)
				}
			default:
				if got := d.stdinOf(mysqlClientScript + " sh -h"); got != "dump-bytes" {
					t.Errorf("mysql replay stdin = %q", got)
				}
			}
			if len(d.created) != 0 {
				t.Errorf("containers left: %v", d.created)
			}
		})
	}
}

func TestDrillDatabaseDumpImageFallbacks(t *testing.T) {
	digest := "postgres@sha256:" + strings.Repeat("a", 64)
	t.Run("digest", func(t *testing.T) {
		d := newDrillDocker(t)
		d.addImage("sha256:other", []string{digest, "docker.io/library/" + digest}, nil, "")
		d.exec = healthyExec
		req := drillRequest(t, DatabasePostgres, "x")
		req.Image.RepoDigests = []string{digest}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillPassed || res.UsedTagFallback || !strings.HasSuffix(res.ImageRef, digest) {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("tag", func(t *testing.T) {
		d := newDrillDocker(t)
		d.addImage("sha256:newer", []string{"postgres:16"}, nil, "")
		d.exec = healthyExec
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), drillRequest(t, DatabasePostgres, "x"))
		if res.Status != DumpDrillPassed || !res.UsedTagFallback {
			t.Fatalf("result = %+v", res)
		}
		if d.creates[0].Config.Image != "sha256:newer" {
			t.Errorf("created from %q", d.creates[0].Config.Image)
		}
	})
	t.Run("missing", func(t *testing.T) {
		d := newDrillDocker(t)
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), drillRequest(t, DatabasePostgres, "x"))
		if res.Status != DumpDrillImageMissing || !strings.Contains(res.Error, "postgres:16") || len(d.creates) != 0 {
			t.Fatalf("result = %+v creates=%d", res, len(d.creates))
		}
	})
	t.Run("digest config never falls back to a tag", func(t *testing.T) {
		d := newDrillDocker(t)
		req := drillRequest(t, DatabasePostgres, "x")
		req.Image = DrillImage{Ref: digest}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillImageMissing {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("tag of another engine is not used", func(t *testing.T) {
		d := newDrillDocker(t)
		// An imported point names a local image that is not PostgreSQL.
		d.addImage("sha256:web", []string{"nginx:latest"}, nil, "")
		req := drillRequest(t, DatabasePostgres, "x")
		req.Image = DrillImage{Ref: "nginx:latest", ID: "sha256:" + strings.Repeat("9", 64)}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillImageMissing || !strings.Contains(res.Error, "does not look like a PostgreSQL image") || len(d.creates) != 0 {
			t.Fatalf("result = %+v", res)
		}
		// MariaDB reads a MySQL dump; Valkey a Redis one.
		if !drillImageMatchesKind(DatabaseMySQL, "mariadb:11") || !drillImageMatchesKind(DatabaseRedis, "valkey/valkey:8") || drillImageMatchesKind(DatabaseMongoDB, "redis:7") {
			t.Fatal("engine families")
		}
	})
	t.Run("time limit during image lookup is a timeout", func(t *testing.T) {
		d := newDrillDocker(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := drillRequest(t, DatabasePostgres, "x")
		req.Limits = DumpDrillLimits{Timeout: 20 * time.Millisecond}
		d.inspectErr = context.DeadlineExceeded
		d.inspectHook = func() { time.Sleep(40 * time.Millisecond) }
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(ctx, req)
		if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "did not finish within") || strings.Contains(res.Error, "not available") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("docker unavailable", func(t *testing.T) {
		d := newDrillDocker(t)
		d.inspectErr = errors.New("Cannot connect to the Docker daemon")
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), drillRequest(t, DatabasePostgres, "x"))
		if res.Status != DumpDrillSkipped {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestDrillDatabaseDumpReplayFailureCarriesSanitisedLog(t *testing.T) {
	d := newDrillDocker(t)
	d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
	var pw string
	d.exec = func(cmd, env []string) (string, string, int) {
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "PGPASSWORD="); ok {
				pw = v
			}
		}
		if slices.Contains(cmd, "ON_ERROR_STOP=1") {
			return "", "psql:<stdin>:12: ERROR:  duplicate key value violates unique constraint \"users_email_key\"\nDETAIL:  Key (email)=(alice@example.com) already exists.\nCONTEXT:  COPY users, line 2", 3
		}
		return healthyExec(cmd, env)
	}
	d.mu.Lock()
	// The server log quotes the dump's data; only its error line is kept.
	d.logs = "LOG:  database system is ready\n" +
		"ERROR:  duplicate key value violates unique constraint \"users_email_key\"\x1b[31m\n" +
		"DETAIL:  Key (email)=(alice@example.com) already exists.\n" +
		"STATEMENT:  COPY public.users (id, email) FROM stdin;\n" +
		"LOG:  checkpoint starting: time\n"
	d.mu.Unlock()
	h := &ContainerHandler{cli: d}
	res := h.DrillDatabaseDump(context.Background(), drillRequest(t, DatabasePostgres, "COPY users;"))
	if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "duplicate key value") || !strings.Contains(res.Error, "Server log: ERROR:") {
		t.Fatalf("result = %+v", res)
	}
	for _, leak := range []string{"alice@example.com", "STATEMENT", "DETAIL", "COPY public.users", "checkpoint", "\x1b"} {
		if strings.Contains(res.Error, leak) {
			t.Fatalf("error keeps %q: %q", leak, res.Error)
		}
	}
	if len(res.Error) > maxDrillErrorBytes {
		t.Fatalf("error is %d bytes", len(res.Error))
	}
	if pw == "" || strings.Contains(res.Error, pw) {
		t.Fatalf("error leaks the password or none was used: %q", res.Error)
	}
	if len(d.created) != 0 {
		t.Fatal("container left behind")
	}
}

func TestDrillDatabaseDumpOOMKilled(t *testing.T) {
	d := newDrillDocker(t)
	d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
	d.exec = func(cmd, env []string) (string, string, int) {
		if slices.Contains(cmd, "ON_ERROR_STOP=1") {
			d.mu.Lock()
			d.state = container.State{Status: container.StateExited, OOMKilled: true, ExitCode: 137}
			d.mu.Unlock()
			return "", "server closed the connection unexpectedly", 2
		}
		return healthyExec(cmd, env)
	}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), drillRequest(t, DatabasePostgres, "x"))
	if res.Status != DumpDrillFailed || !res.OOMKilled || !strings.Contains(res.Error, "memory limit") {
		t.Fatalf("result = %+v", res)
	}
}

func TestDrillDatabaseDumpServerExitsDuringStartup(t *testing.T) {
	d := newDrillDocker(t)
	d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
	d.state = container.State{Status: container.StateExited, ExitCode: 1}
	d.logs = "Error: Database is uninitialized"
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), drillRequest(t, DatabasePostgres, "x"))
	if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "exit code 1") || !strings.Contains(res.Error, "uninitialized") {
		t.Fatalf("result = %+v", res)
	}
}

func TestDrillDatabaseDumpTimeoutAndCancel(t *testing.T) {
	old := drillPoll
	drillPoll = 5 * time.Millisecond
	t.Cleanup(func() { drillPoll = old })
	notReady := func(cmd, env []string) (string, string, int) { return "", "no response", 2 }

	d := newDrillDocker(t)
	d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
	d.exec = notReady
	req := drillRequest(t, DatabasePostgres, "x")
	req.Limits.Timeout = 50 * time.Millisecond
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "did not finish within") {
		t.Fatalf("timeout result = %+v", res)
	}
	if len(d.created) != 0 {
		t.Fatal("container left after timeout")
	}

	d = newDrillDocker(t)
	d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
	d.exec = notReady
	ctx, cancel := context.WithCancel(context.Background())
	d.onCreate = func() { cancel() }
	res = (&ContainerHandler{cli: d}).DrillDatabaseDump(ctx, drillRequest(t, DatabasePostgres, "x"))
	if res.Status != DumpDrillCancelled {
		t.Fatalf("cancel result = %+v", res)
	}
	if len(d.created) != 0 || len(d.removedIDs) != 1 {
		t.Fatal("cancelled drill left its container")
	}
}

func TestDrillMountsOwnership(t *testing.T) {
	t.Run("named user", func(t *testing.T) {
		dir := t.TempDir()
		m, err := drillMounts(dir, map[string]struct{}{"/bitnami/redis": {}}, []string{"/bitnami/redis/data"}, "redis")
		if err != nil || len(m) != 2 {
			t.Fatalf("mounts = %v, %v", m, err)
		}
		info, _ := os.Stat(m[0].host)
		if info.Mode().Perm() != 0o777 {
			t.Errorf("mode = %v", info.Mode())
		}
		got, ok := mountFor(m, "/bitnami/redis/data")
		if !ok || got.target != "/bitnami/redis/data" {
			t.Errorf("mountFor = %+v", got)
		}
	})
	t.Run("root user", func(t *testing.T) {
		m, err := drillMounts(t.TempDir(), map[string]struct{}{"/data": {}}, nil, "0:0")
		if err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(m[0].host)
		// From PostgreSQL 18 the data is some folders below the volume, and the
		// database user has to reach it through this one (#1095).
		if info.Mode().Perm() != 0o711 {
			t.Errorf("mode = %v, want one that lets the database user through", info.Mode())
		}
	})
	t.Run("bad paths", func(t *testing.T) {
		for _, v := range []string{"relative", "/", "/a/../b"} {
			if _, err := drillMounts(t.TempDir(), map[string]struct{}{v: {}}, nil, ""); err == nil {
				t.Errorf("%q accepted", v)
			}
		}
		many := map[string]struct{}{}
		for i := range drillMaxVolumes + 1 {
			many[fmt.Sprintf("/v%d", i)] = struct{}{}
		}
		if _, err := drillMounts(t.TempDir(), many, nil, ""); err == nil {
			t.Error("too many volumes accepted")
		}
	})
	if u, g, ok := numericImageUser("1001:1002"); !ok || u != 1001 || g != 1002 {
		t.Errorf("numeric = %d %d %v", u, g, ok)
	}
	if _, _, ok := numericImageUser("redis"); ok {
		t.Error("named user parsed as numeric")
	}
}

func TestReapDrillContainersRemovesOnlyLabelled(t *testing.T) {
	d := newDrillDocker(t)
	drill := map[string]string{DrillLabel: "true", drillLabelKind: "postgres"}
	d.list = []container.Summary{
		{ID: "a1", Names: []string{"/vault-drill-postgres-0123456789ab"}, Labels: drill},
		// A daemon that ignored the filter must still not cost the user a
		// container.
		{ID: "prod", Names: []string{"/nextcloud"}, Labels: map[string]string{"net.unraid.docker.managed": "dockerman"}},
		{ID: "b2", Names: []string{"/vault-drill-postgres-1"}, Labels: map[string]string{DrillLabel: "false", drillLabelKind: "postgres"}},
		// A user's container that copied the label, or a restored drill
		// container under another name, is not Vault's to remove.
		{ID: "copied", Names: []string{"/my-postgres"}, Labels: drill},
		{ID: "nokind", Names: []string{"/vault-drill-postgres-2"}, Labels: map[string]string{DrillLabel: "true"}},
		{ID: "oddkind", Names: []string{"/vault-drill-sqlite-3"}, Labels: map[string]string{DrillLabel: "true", drillLabelKind: "sqlite"}},
		{ID: "wrongkind", Names: []string{"/vault-drill-redis-4"}, Labels: drill},
	}
	d.reaping = true
	n, err := (&ContainerHandler{cli: d}).ReapDrillContainers(context.Background())
	if err != nil || n != 1 || !slices.Equal(d.removedIDs, []string{"a1"}) || !d.removed[0].RemoveVolumes || !d.removed[0].Force {
		t.Fatalf("reaped %d %v %v %+v", n, err, d.removedIDs, d.removed)
	}
}

func TestDrillDatabaseDumpUnknownKind(t *testing.T) {
	res := (&ContainerHandler{cli: newDrillDocker(t)}).DrillDatabaseDump(context.Background(), DumpDrillRequest{Kind: DatabaseSQLite})
	if res.Status != DumpDrillSkipped || DrillsDatabaseKind(DatabaseSQLite) || !DrillsDatabaseKind(DatabaseValkey) {
		t.Fatalf("result = %+v", res)
	}
}

// Each engine's checks and probes fail the drill, with what they saw, when
// the server answers wrongly (#794).
func TestDrillDatabaseDumpProbeFailures(t *testing.T) {
	old := drillPoll
	drillPoll = 5 * time.Millisecond
	t.Cleanup(func() { drillPoll = old })
	type override struct {
		match  string
		stdout string
		exit   int
	}
	cases := []struct {
		name string
		kind DatabaseKind
		ref  string
		o    override
		want string
	}{
		{"pg count fails", DatabasePostgres, "postgres:16", override{"SELECT count(*)", "", 1}, "counting databases"},
		{"pg count garbage", DatabasePostgres, "postgres:16", override{"SELECT count(*)", "abc\n", 0}, "unexpected reply"},
		{"mysql show fails", DatabaseMySQL, "mysql:8.4", override{"SHOW DATABASES", "", 1}, "SHOW DATABASES"},
		{"mysql show empty", DatabaseMySQL, "mysql:8.4", override{"SHOW DATABASES", "\n", 0}, "returned nothing"},
		{"mongo list fails", DatabaseMongoDB, "mongo:7", override{"listDatabases", "", 1}, "listDatabases"},
		{"mongo list garbage", DatabaseMongoDB, "mongo:7", override{"listDatabases", "hello\n", 0}, "unexpected reply"},
		{"redis check fails", DatabaseRedis, "redis:7.2", override{"check-rdb", "", 1}, "redis-check-rdb"},
		{"redis dbsize garbage", DatabaseRedis, "redis:7.2", override{"DBSIZE", "x\n", 0}, "unexpected reply"},
		{"redis never ready", DatabaseRedis, "redis:7.2", override{"PING", "LOADING\n", 0}, "did not"},
		{"mongo never ready", DatabaseMongoDB, "mongo:7", override{"vault-ready", "starting\n", 0}, "did not"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newDrillDocker(t)
			id := "sha256:" + strings.Repeat("3", 64)
			d.addImage(id, []string{tc.ref}, []string{"/data"}, "")
			d.exec = func(cmd, env []string) (string, string, int) {
				if strings.Contains(strings.Join(cmd, " "), tc.o.match) {
					return tc.o.stdout, "", tc.o.exit
				}
				return healthyExec(cmd, env)
			}
			h := &ContainerHandler{cli: d}
			req := drillRequest(t, tc.kind, "dump-bytes")
			req.Image = DrillImage{Ref: tc.ref, ID: id}
			req.Limits = DumpDrillLimits{Timeout: 300 * time.Millisecond}
			res := h.DrillDatabaseDump(context.Background(), req)
			if res.Status != DumpDrillFailed || !strings.Contains(res.Error, tc.want) {
				t.Fatalf("result = %+v, want failed with %q", res, tc.want)
			}
			if len(d.removedIDs) != 1 {
				t.Fatalf("removes = %v", d.removedIDs)
			}
		})
	}
}

func TestDescribeDrillImageWithoutRef(t *testing.T) {
	if got := describeDrillImage("", "sha256:"+strings.Repeat("a", 64)); got != "sha256:aaaaaaaaaaaa" {
		t.Fatalf("got %q", got)
	}
	if got := describeDrillImage("redis:7", "sha256:abc"); got != "redis:7 (image abc)" {
		t.Fatalf("got %q", got)
	}
}

// A throwaway drill container never appears as a Backup Item, so no
// listing, inventory or auto-include Job can adopt it (#794 review).
func TestListItemsHidesDrillContainers(t *testing.T) {
	d := newDrillDocker(t)
	d.list = []container.Summary{
		{ID: "u1", Names: []string{"/nextcloud-db"}, Image: "postgres:16", State: "running"},
		{ID: "dr", Names: []string{"/vault-drill-postgres-0123456789ab"}, Image: "sha256:x", State: "running",
			Labels: map[string]string{DrillLabel: "true", drillLabelKind: "postgres", VaultExcludeLabel: "true"}},
		// Only Vault's own drill containers are hidden.
		{ID: "u2", Names: []string{"/copycat"}, Image: "redis:7", Labels: map[string]string{DrillLabel: "true", drillLabelKind: "redis"}},
	}
	items, err := (&ContainerHandler{cli: d}).ListItems()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		names = append(names, it.Name)
	}
	if !slices.Equal(names, []string{"nextcloud-db", "copycat"}) {
		t.Fatalf("listed %v", names)
	}
}

func TestSummarizeDrillErrorCaps(t *testing.T) {
	long := strings.Repeat("é", 400)
	got := summarizeDrillError("Replaying failed: " + long)
	if len(got) > maxDrillErrorBytes || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("got %d bytes %q", len(got), got)
	}
	if lastDrillLogError("LOG: ready\nLOG: shutting down") != "" {
		t.Fatal("a log without errors gave a line")
	}
	if got := lastDrillLogError(`{"t":1,"s":"F","msg":"Fatal assertion"}`); got == "" {
		t.Fatal("MongoDB fatal line missed")
	}
}

// The engine's data directory is always on a drill mount, even when the
// image declares no VOLUME for it, so replayed data never fills docker.img;
// one inside a declared volume is not mounted twice (#794 review).
func TestDrillDatabaseDumpBindsTheDataDirectory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    DatabaseKind
		ref     string
		volumes []string
		env     []string
		want    []string
	}{
		{"pg without volume", DatabasePostgres, "custom/postgres:16", nil, []string{"PGDATA=/srv/pg/data"}, []string{"/srv/pg/data"}},
		{"pg18 nested", DatabasePostgres, "postgres:18", []string{"/var/lib/postgresql"}, []string{"PGDATA=/var/lib/postgresql/18/docker"}, []string{"/var/lib/postgresql"}},
		{"mysql without volume", DatabaseMySQL, "my/mysql:8", nil, nil, []string{"/var/lib/mysql"}},
		{"mongo without volume", DatabaseMongoDB, "my/mongo:7", nil, nil, []string{"/data/db"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDrillDocker(t)
			id := "sha256:" + strings.Repeat("4", 64)
			d.addImage(id, []string{tc.ref}, tc.volumes, "")
			img := d.images[id]
			img.Config.Env = tc.env
			d.images[id], d.images[tc.ref] = img, img
			d.exec = healthyExec
			req := drillRequest(t, tc.kind, "dump-bytes")
			req.Image = DrillImage{Ref: tc.ref, ID: id}
			if res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req); res.Status != DumpDrillPassed {
				t.Fatalf("result = %+v", res)
			}
			var got []string
			for _, m := range d.creates[0].HostConfig.Mounts {
				got = append(got, m.Target)
				if !strings.HasPrefix(m.Source, req.ServerDir) {
					t.Errorf("mount %s is outside the drill staging", m.Source)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("mounts = %v, want %v", got, tc.want)
			}
		})
	}
}

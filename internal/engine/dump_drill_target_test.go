package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/db"
)

// targetDocker fakes the Docker Engine for a drill into a Drill Target
// (#856): one designated container whose run state and networks the drill
// changes, and other containers that only appear in listings. It never
// creates a container.
type targetDocker struct {
	drillDocker

	tmu     sync.Mutex
	target  container.InspectResponse
	running bool
	nets    map[string]*network.EndpointSettings
	// calls records every state change, in order.
	calls []string
	// netsDuringExec are the networks attached at each exec.
	netsDuringExec [][]string
	// connectErr makes every NetworkConnect fail.
	connectErr error
	// startAttaches attaches this network when the target starts.
	startAttaches string
	// stopErr, disconnectErr and targetInspectErr fail those calls.
	stopErr, disconnectErr, targetInspectErr error
	// raw is the inspect's raw JSON, for fields the typed API dropped.
	raw string
	// listErr fails ContainerList.
	listErr error
	// stopAttaches attaches this network when the target stops;
	// stopKeepsRunning leaves it running; startErr fails ContainerStart.
	stopAttaches     string
	stopKeepsRunning bool
	startErr         error
}

// generatedMAC is the MAC the fake Docker gives an endpoint connected without
// one, as Docker generates a random one.
var generatedMAC = network.HardwareAddr{0x02, 0x42, 0xac, 0x11, 0xff, 0x01}

const targetID = "4c1d0000000000000000000000000000000000000000000000000000000000aa"

func newTargetDocker(t *testing.T, image string, env []string, dataSource, dataDest string) *targetDocker {
	d := &targetDocker{drillDocker: *newDrillDocker(t), running: true}
	d.target = container.InspectResponse{
		ID: targetID, Name: "/pg-drill",
		Config:     &container.Config{Image: image, Env: env},
		HostConfig: &container.HostConfig{NetworkMode: "br0"},
		Mounts:     []container.MountPoint{{Type: mounttypes.TypeBind, Source: dataSource, Destination: dataDest, RW: true}},
	}
	d.nets = map[string]*network.EndpointSettings{
		"br0": {
			IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("192.168.1.50")},
			Aliases:    []string{"pg", ShortID(targetID)},
			MacAddress: network.HardwareAddr{0x02, 0x42, 0xc0, 0xa8, 0x01, 0x32},
		},
		"apps": {Aliases: []string{"db"}, IPAMConfig: &network.EndpointIPAMConfig{IPv6Address: netip.MustParseAddr("fd00::50")}},
	}
	d.exec = func(cmd, env []string) (string, string, int) {
		d.tmu.Lock()
		d.netsDuringExec = append(d.netsDuringExec, d.netNames())
		d.tmu.Unlock()
		return healthyExec(cmd, env)
	}
	return d
}

func (d *targetDocker) netNames() []string {
	var out []string
	for n := range d.nets {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func (d *targetDocker) ContainerInspect(_ context.Context, ref string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	if d.targetInspectErr != nil {
		return client.ContainerInspectResult{}, d.targetInspectErr
	}
	if ref != d.target.ID && ref != strings.TrimPrefix(d.target.Name, "/") {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound.WithMessage("No such container: " + ref)
	}
	c := d.target
	st := container.State{Running: d.running, Status: container.StateExited}
	if d.running {
		st.Status = container.StateRunning
	}
	c.State = &st
	nets := map[string]*network.EndpointSettings{}
	for n, ep := range d.nets {
		cp := *ep
		if !d.running {
			// Docker 29 reports no MAC address for a stopped container's
			// endpoints, configured or not, though it keeps it (#856).
			cp.MacAddress = nil
		}
		nets[n] = &cp
	}
	c.NetworkSettings = &container.NetworkSettings{Networks: nets}
	return client.ContainerInspectResult{Container: c, Raw: []byte(d.raw)}, nil
}

func (d *targetDocker) ContainerStop(_ context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	if id != d.target.ID {
		d.t.Errorf("stopped %s, not the drill target", id)
	}
	if o.Timeout == nil || *o.Timeout <= 0 {
		d.t.Errorf("stop without a grace period")
	}
	if d.stopErr != nil {
		return client.ContainerStopResult{}, d.stopErr
	}
	d.running = d.stopKeepsRunning
	d.calls = append(d.calls, "stop")
	if d.stopAttaches != "" {
		d.nets[d.stopAttaches] = &network.EndpointSettings{Aliases: []string{"late"}}
	}
	return client.ContainerStopResult{}, nil
}

func (d *targetDocker) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	if id != d.target.ID {
		d.t.Errorf("started %s, not the drill target", id)
	}
	if d.startErr != nil {
		return client.ContainerStartResult{}, d.startErr
	}
	d.running = true
	d.calls = append(d.calls, "start")
	if d.startAttaches != "" {
		d.nets[d.startAttaches] = &network.EndpointSettings{}
	}
	return client.ContainerStartResult{}, nil
}

func (d *targetDocker) ContainerCreate(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	d.t.Errorf("a drill into a Drill Target created a container")
	return client.ContainerCreateResult{}, errors.New("create refused")
}

func (d *targetDocker) ContainerRemove(context.Context, string, client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	d.t.Errorf("a drill into a Drill Target removed a container")
	return client.ContainerRemoveResult{}, errors.New("remove refused")
}

func (d *targetDocker) NetworkDisconnect(_ context.Context, n string, o client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	if o.Container != d.target.ID || o.Force {
		d.t.Errorf("disconnect %+v", o)
	}
	if d.running {
		d.t.Errorf("disconnected %s while the target ran", n)
	}
	if d.disconnectErr != nil {
		return client.NetworkDisconnectResult{}, d.disconnectErr
	}
	delete(d.nets, n)
	d.calls = append(d.calls, "disconnect "+n)
	return client.NetworkDisconnectResult{}, nil
}

func (d *targetDocker) NetworkConnect(_ context.Context, n string, o client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	d.calls = append(d.calls, "connect "+n)
	if d.connectErr != nil {
		return client.NetworkConnectResult{}, d.connectErr
	}
	if o.Container != d.target.ID || o.EndpointConfig == nil {
		d.t.Errorf("connect %+v", o)
	}
	ep := *o.EndpointConfig
	if len(ep.MacAddress) == 0 {
		ep.MacAddress = slices.Clone(generatedMAC)
	}
	d.nets[n] = &ep
	return client.NetworkConnectResult{}, nil
}

func (d *targetDocker) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	if d.listErr != nil {
		return client.ContainerListResult{}, d.listErr
	}
	return client.ContainerListResult{Items: d.list}, nil
}

func (d *targetDocker) stateChanges() []string {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	return slices.Clone(d.calls)
}

// targetData is a target's data directory with a file in it the drill must
// remove.
func targetData(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "appdata", "pg-drill")
	if err := os.MkdirAll(filepath.Join(dir, "base", "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base", "1", "old"), []byte("production data"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

var pgTargetEnv = []string{"POSTGRES_PASSWORD=s3cret-target", "POSTGRES_USER=app", "PGDATA=/var/lib/postgresql/data"}

func targetRequest(t *testing.T, body string) DumpDrillRequest {
	req := drillRequest(t, DatabasePostgres, body)
	req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID, JobContainers: backedUp("nextcloud", "postgres")}
	return req
}

// assertRestored checks the target is back on its saved networks, with its
// static addresses, aliases and MAC, and in its prior run state.
func assertRestored(t *testing.T, d *targetDocker, running bool) {
	t.Helper()
	d.tmu.Lock()
	defer d.tmu.Unlock()
	if d.running != running {
		t.Errorf("running = %v after the drill; want %v (calls %v)", d.running, running, d.calls)
	}
	br0, apps := d.nets["br0"], d.nets["apps"]
	if br0 == nil || apps == nil || len(d.nets) != 2 {
		t.Fatalf("networks after the drill = %v; want br0 and apps", d.netNames())
	}
	if br0.IPAMConfig == nil || br0.IPAMConfig.IPv4Address != netip.MustParseAddr("192.168.1.50") ||
		!slices.Equal(br0.Aliases, []string{"pg"}) || br0.MacAddress.String() != "02:42:c0:a8:01:32" {
		t.Errorf("br0 reconnected with %+v", br0)
	}
	if apps.IPAMConfig == nil || apps.IPAMConfig.IPv6Address != netip.MustParseAddr("fd00::50") || !slices.Equal(apps.Aliases, []string{"db"}) {
		t.Errorf("apps reconnected with %+v", apps)
	}
}

func TestDrillIntoTargetPostgresPassesWithoutNetworkAndRestores(t *testing.T) {
	data := targetData(t)
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
	h := &ContainerHandler{cli: d}
	dump := "CREATE ROLE app;\nALTER ROLE app WITH SUPERUSER LOGIN PASSWORD 'SCRAM-SHA-256$4096:src';\nALTER ROLE app SET search_path = public;\nCREATE ROLE reader;\nCREATE DATABASE app WITH TEMPLATE = template0;\n" +
		"COPY public.t (v) FROM stdin;\nCREATE ROLE app;\n\\.\nSELECT 1;\n"

	res := h.DrillDatabaseDump(context.Background(), targetRequest(t, dump))
	if res.Status != DumpDrillPassed {
		t.Fatalf("status = %q (%s); want passed", res.Status, res.Error)
	}
	if res.DesignatedContainer != "pg-drill" || res.CustomImage || res.ImageRef != "postgres:16" {
		t.Errorf("result = %+v", res)
	}
	if !strings.Contains(res.ProbeDetail, "3 databases") {
		t.Errorf("probe = %q", res.ProbeDetail)
	}
	for i, nets := range d.netsDuringExec {
		if len(nets) != 0 {
			t.Errorf("exec %d ran with networks %v attached", i, nets)
		}
	}
	if len(d.netsDuringExec) == 0 {
		t.Fatal("no command ran in the target")
	}
	entries, _ := os.ReadDir(data)
	if len(entries) != 0 {
		t.Errorf("data directory still holds %v", entries)
	}
	if _, err := os.Stat(data); err != nil {
		t.Errorf("the data directory itself was removed: %v", err)
	}
	want := []string{"stop", "disconnect apps", "disconnect br0", "start", "stop", "connect apps", "connect br0", "start"}
	if got := d.stateChanges(); !slices.Equal(got, want) {
		t.Errorf("state changes = %v; want %v", got, want)
	}
	assertRestored(t, d, true)
	// The bootstrap role and database are dropped from the replay; a COPY
	// row that looks like one is not.
	replayed := d.stdinOf("ON_ERROR_STOP=1")
	// The target's own role keeps its password and attributes (#856).
	wantReplay := "ALTER ROLE app SET search_path = public;\nCREATE ROLE reader;\nCOPY public.t (v) FROM stdin;\nCREATE ROLE app;\n\\.\nSELECT 1;\n"
	if replayed != wantReplay {
		t.Errorf("replayed %q; want %q", replayed, wantReplay)
	}
	// Replay and probe use the local socket, which the dump's ALTER ROLE of
	// the target's own user cannot lock out (#856).
	for _, c := range d.execs {
		if (slices.Contains(c.Cmd, "ON_ERROR_STOP=1") || strings.Contains(strings.Join(c.Cmd, " "), "pg_database")) && slices.Contains(c.Cmd, "-h") {
			t.Errorf("replay or probe over TCP: %v", c.Cmd)
		}
	}
	// The target's own credentials, through the environment only.
	for _, c := range d.execs {
		if strings.Contains(strings.Join(c.Cmd, " "), "s3cret-target") {
			t.Errorf("password on a command line: %v", c.Cmd)
		}
		if !slices.Contains(c.Env, "PGPASSWORD=s3cret-target") {
			t.Errorf("exec %v without the target's password", c.Cmd)
		}
	}
}

func TestDrillIntoTargetRestoresOnEveryExitPath(t *testing.T) {
	cases := []struct {
		name       string
		running    bool
		setup      func(d *targetDocker, cancel context.CancelFunc)
		wantStatus string
		wantErr    string
	}{
		{name: "probe failed", running: true, wantStatus: DumpDrillFailed, wantErr: "smoke probe",
			setup: func(d *targetDocker, _ context.CancelFunc) {
				d.exec = func(cmd, env []string) (string, string, int) {
					if strings.Contains(strings.Join(cmd, " "), "pg_database") {
						return "", "FATAL: broken s3cret-target", 2
					}
					return healthyExec(cmd, env)
				}
			}},
		{name: "replay failed", running: true, wantStatus: DumpDrillFailed, wantErr: "Replaying the dump failed",
			setup: func(d *targetDocker, _ context.CancelFunc) {
				d.exec = func(cmd, env []string) (string, string, int) {
					if slices.Contains(cmd, "ON_ERROR_STOP=1") {
						return "", "ERROR: syntax error", 3
					}
					return healthyExec(cmd, env)
				}
			}},
		{name: "cancelled during replay", running: true, wantStatus: DumpDrillCancelled,
			setup: func(d *targetDocker, cancel context.CancelFunc) {
				d.exec = func(cmd, env []string) (string, string, int) {
					if slices.Contains(cmd, "ON_ERROR_STOP=1") {
						cancel()
						return "", "terminated", 1
					}
					return healthyExec(cmd, env)
				}
			}},
		{name: "a network attached at start", running: true, wantStatus: DumpDrillFailed, wantErr: "network attached",
			setup: func(d *targetDocker, _ context.CancelFunc) { d.startAttaches = "bridge" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
			d.running = tc.running
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.setup != nil {
				tc.setup(d, cancel)
			}
			res := (&ContainerHandler{cli: d}).DrillDatabaseDump(ctx, targetRequest(t, "SELECT 1;\n"))
			if res.Status != tc.wantStatus || !strings.Contains(res.Error, tc.wantErr) {
				t.Fatalf("result = %q %q; want %q containing %q", res.Status, res.Error, tc.wantStatus, tc.wantErr)
			}
			if strings.Contains(res.Error, "s3cret-target") {
				t.Errorf("error leaks the password: %q", res.Error)
			}
			d.tmu.Lock()
			delete(d.nets, "bridge") // attached by the fake at start, not saved
			d.tmu.Unlock()
			assertRestored(t, d, tc.running)
		})
	}
}

func TestDrillIntoTargetReportsAFailedCleanup(t *testing.T) {
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
	d.connectErr = errors.New("address already in use")
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
	if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "Putting the drill target pg-drill back failed") ||
		!strings.Contains(res.Error, "address already in use") {
		t.Fatalf("result = %q %q", res.Status, res.Error)
	}
	// Cleanup tried every network and still restored the run state.
	got := d.stateChanges()
	if !slices.Contains(got, "connect apps") || !slices.Contains(got, "connect br0") || got[len(got)-1] != "start" {
		t.Errorf("state changes = %v", got)
	}
}

// Every refusal happens before the target is touched: no stop, no network
// change, nothing removed.
func TestDrillIntoTargetGuardrailsRefuseBeforeTouching(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(d *targetDocker, req *DumpDrillRequest, data string)
		status  string
		wantErr string
	}{
		{"backed up by a Job", func(_ *targetDocker, req *DumpDrillRequest, _ string) {
			req.Target.JobContainers.Add("pg-drill", nil)
		}, DumpDrillSkipped, "a Job backs it up"},
		{"host network", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.HostConfig.NetworkMode = "host" }, DumpDrillSkipped, "host network mode"},
		{"container network", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.HostConfig.NetworkMode = "container:vpn"
		}, DumpDrillSkipped, "container:vpn network mode"},
		{"another database", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Config.Image = "mariadb:11"
			d.target.Config.Env = []string{"MARIADB_ROOT_PASSWORD=x"}
		}, DumpDrillSkipped, "does not run a PostgreSQL server"},
		{"recreated", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.ID = "other" }, DumpDrillSkipped, "gone or was recreated"},
		{"gone", func(_ *targetDocker, req *DumpDrillRequest, _ string) { req.Target.Name = "nope" }, DumpDrillSkipped, "gone or was recreated"},
		{"no data mount", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.Mounts = nil }, DumpDrillSkipped, "not on a mount"},
		{"read-only data mount", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.Mounts[0].RW = false }, DumpDrillSkipped, "read-only"},
		{"share root", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.Mounts[0].Source = "/mnt/user/appdata" }, DumpDrillSkipped, "appdata root"},
		{"pool root", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.Mounts[0].Source = "/mnt/cache" }, DumpDrillSkipped, "appdata root"},
		{"filesystem root", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.Mounts[0].Source = "/" }, DumpDrillSkipped, "control the host"},
		{"system path", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.Mounts[0].Source = "/etc/pg" }, DumpDrillSkipped, "Vault does not write there"},
		{"mount shared with another container", func(d *targetDocker, _ *DumpDrillRequest, data string) {
			d.list = []container.Summary{{ID: "x", Names: []string{"/adminer"}, Mounts: []container.MountPoint{{Source: data}}}}
		}, DumpDrillSkipped, "also mounted by the container adminer"},
		{"a folder inside it mounted elsewhere", func(d *targetDocker, _ *DumpDrillRequest, data string) {
			d.list = []container.Summary{{ID: "x", Names: []string{"/sidecar"}, Mounts: []container.MountPoint{{Source: filepath.Join(data, "base")}}}}
		}, DumpDrillSkipped, "also mounted by the container sidecar"},
		{"parent mounted by a backed-up container", func(d *targetDocker, _ *DumpDrillRequest, data string) {
			d.list = []container.Summary{{ID: "x", Names: []string{"/nextcloud"}, Mounts: []container.MountPoint{{Source: filepath.Dir(data), RW: true}}}}
		}, DumpDrillSkipped, "backed-up container nextcloud"},
		{"a throwaway Drill Container", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.target.Name = "/" + DrillContainerPrefix + "postgres-abc"
			d.target.Config.Labels = map[string]string{DrillLabel: "true", drillLabelKind: "postgres"}
			req.Target.Name = DrillContainerPrefix + "postgres-abc"
		}, DumpDrillSkipped, "throwaway Drill Container"},
		{"with a drill image too", func(_ *targetDocker, req *DumpDrillRequest, _ string) { req.CustomImage = "postgres:17" }, DumpDrillSkipped, "not both"},
		// Unraid shares: /mnt/user/X, /mnt/user0/X, /mnt/diskN/X and a
		// pool's /mnt/<pool>/X are the same files.
		{"the same share folder through a pool", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Mounts[0].Source = "/mnt/cache/appdata/pg-drill"
			d.list = []container.Summary{{ID: "x", Names: []string{"/adminer"}, Mounts: []container.MountPoint{{Source: "/mnt/user/appdata/pg-drill"}}}}
		}, DumpDrillSkipped, "also mounted by the container adminer"},
		{"a share parent through a disk, backed up", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.target.Mounts[0].Source = "/mnt/user/appdata/pg-drill"
			d.list = []container.Summary{{ID: "x", Names: []string{"/code-server"}, Mounts: []container.MountPoint{{Source: "/mnt/disk1/appdata", RW: true}}}}
			req.Target.JobContainers = backedUp("code-server")
		}, DumpDrillSkipped, "backed-up container code-server"},
		{"a folder inside it through user0", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Mounts[0].Source = "/mnt/ssd/appdata/pg-drill"
			d.list = []container.Summary{{ID: "x", Names: []string{"/sidecar"}, Mounts: []container.MountPoint{{Source: "/mnt/user0/appdata/pg-drill/base"}}}}
		}, DumpDrillSkipped, "also mounted by the container sidecar"},
		{"another mount nested in the data directory", func(d *targetDocker, _ *DumpDrillRequest, data string) {
			d.target.Mounts = append(d.target.Mounts, container.MountPoint{Type: mounttypes.TypeBind, Source: filepath.Join(data, "..", "wal"),
				Destination: "/var/lib/postgresql/data/pg_wal", RW: true})
		}, DumpDrillSkipped, "/var/lib/postgresql/data/pg_wal is mounted separately"},
		{"a data directory set on the command line, off the mount", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Config.Cmd = []string{"postgres", "-D", "/srv/pg"}
		}, DumpDrillSkipped, "its data directory /srv/pg is not on a mount"},
		{"a backed-up container mounts the host root writable", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.list = []container.Summary{{ID: "x", Names: []string{"/glances"}, Mounts: []container.MountPoint{{Source: "/", Destination: "/rootfs", RW: true}}}}
			req.Target.JobContainers = backedUp("glances")
		}, DumpDrillSkipped, "backed-up container glances mounts writable"},
		{"a container Docker removes when it stops", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.HostConfig.AutoRemove = true
		}, DumpDrillSkipped, "Docker removes it when it stops"},
		{"a replica-set MongoDB dump", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.target.Config.Image = "mongo:7"
			d.target.Config.Env = []string{"MONGO_INITDB_ROOT_USERNAME=root", "MONGO_INITDB_ROOT_PASSWORD=m0ngo-pw"}
			d.target.Mounts[0].Destination = "/data/db"
			req.Kind, req.Oplog = DatabaseMongoDB, true
		}, DumpDrillSkipped, "oplog"},
		{"too little space for the replay", func(_ *targetDocker, _ *DumpDrillRequest, _ string) {
			setTargetFreeSpace(func(string) (uint64, error) { return 1 << 20, nil })
		}, DumpDrillSkipped, "free space"},
		{"free space unknown", func(_ *targetDocker, _ *DumpDrillRequest, _ string) {
			setTargetFreeSpace(func(string) (uint64, error) { return 0, errors.New("statfs failed") })
		}, DumpDrillSkipped, "free space"},
		{"a port Vault cannot read", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Config.Cmd = []string{"postgres", "-c", "port=${PORT}"}
		}, DumpDrillSkipped, "port"},
		{"a MySQL config folder", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.target.Config.Image = "mariadb:11"
			d.target.Config.Env = []string{"MARIADB_ROOT_PASSWORD=r00t-pw"}
			d.target.Mounts[0].Destination = "/var/lib/mysql"
			d.target.Mounts = append(d.target.Mounts, container.MountPoint{Type: mounttypes.TypeBind, Source: t.TempDir(), Destination: "/etc/mysql/conf.d"})
			req.Kind = DatabaseMariaDB
		}, DumpDrillSkipped, "/etc/mysql/conf.d"},
		{"a MongoDB config file", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.target.Config.Image = "mongo:7"
			d.target.Config.Cmd = []string{"mongod", "--config", "/etc/mongod.conf"}
			req.Kind = DatabaseMongoDB
		}, DumpDrillSkipped, "config file"},
		{"a Redis snapshot with a path for a name", func(d *targetDocker, req *DumpDrillRequest, _ string) {
			d.target.Config.Image = "redis:7"
			d.target.Config.Cmd = []string{"redis-server", "--dir", "/var/lib/postgresql/data", "--dbfilename", ".."}
			req.Kind = DatabaseRedis
		}, DumpDrillSkipped, "is not a plain file name"},
		{"a Redis config inside its data", func(d *targetDocker, req *DumpDrillRequest, data string) {
			if err := os.WriteFile(filepath.Join(data, "redis.conf"), []byte("dir /var/lib/postgresql/data\nappendonly no\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			d.target.Config.Image = "redis:7"
			d.target.Config.Cmd = []string{"redis-server", "/var/lib/postgresql/data/redis.conf"}
			req.Kind = DatabaseRedis
		}, DumpDrillSkipped, "inside its data directory"},
		{"a relative Redis config inside its data", func(d *targetDocker, req *DumpDrillRequest, data string) {
			if err := os.WriteFile(filepath.Join(data, "redis.conf"), []byte("dir /var/lib/postgresql/data\nappendonly no\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			d.target.Config.Image = "redis:7"
			d.target.Config.WorkingDir = "/var/lib/postgresql/data"
			d.target.Config.Cmd = []string{"redis-server", "redis.conf"}
			req.Kind = DatabaseRedis
		}, DumpDrillSkipped, "which Vault cannot read"},
		{"the Docker socket mounted", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Mounts = append(d.target.Mounts, container.MountPoint{Type: mounttypes.TypeBind, Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock"})
		}, DumpDrillSkipped, "control the host"},
		{"the host's /run mounted", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Mounts = append(d.target.Mounts, container.MountPoint{Type: mounttypes.TypeBind, Source: "/run", Destination: "/host-run"})
		}, DumpDrillSkipped, "control the host"},
		{"another app's folder mounted writable", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Mounts = append(d.target.Mounts, container.MountPoint{Type: mounttypes.TypeBind, Source: t.TempDir(), Destination: "/other", RW: true})
		}, DumpDrillSkipped, "another writable mount (/other)"},
		{"a second writable volume", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Mounts = append(d.target.Mounts, container.MountPoint{Type: mounttypes.TypeVolume, Name: "shared", Source: t.TempDir(), Destination: "/backups", RW: true})
		}, DumpDrillSkipped, "another writable mount (/backups)"},
		{"privileged", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.HostConfig.Privileged = true }, DumpDrillSkipped, "privileged"},
		{"host PID namespace", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.HostConfig.PidMode = "host" }, DumpDrillSkipped, "host's processes"},
		{"SYS_ADMIN", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.HostConfig.CapAdd = []string{"CAP_SYS_ADMIN"}
		}, DumpDrillSkipped, "SYS_ADMIN"},
		{"an incomplete inspect", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.target.HostConfig = nil }, DumpDrillSkipped, "is incomplete"},
		{"Docker cannot inspect it", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.targetInspectErr = errors.New("daemon down") }, DumpDrillSkipped, "daemon down"},
		{"Docker cannot list containers", func(d *targetDocker, _ *DumpDrillRequest, _ string) { d.listErr = errors.New("daemon down") }, DumpDrillSkipped, "listing containers"},
		{"a server config file", func(d *targetDocker, _ *DumpDrillRequest, _ string) {
			d.target.Config.Cmd = []string{"postgres", "-c", "config_file=/etc/postgresql/postgresql.conf"}
		}, DumpDrillSkipped, "config file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := targetData(t)
			d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
			req := targetRequest(t, "SELECT 1;\n")
			t.Cleanup(func() { setTargetFreeSpace(nil) })
			tc.mutate(d, &req, data)
			res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
			if res.Status != tc.status || !strings.Contains(res.Error, tc.wantErr) {
				t.Fatalf("result = %q %q; want %q containing %q", res.Status, res.Error, tc.status, tc.wantErr)
			}
			if got := d.stateChanges(); len(got) != 0 {
				t.Errorf("the target was touched: %v", got)
			}
			if _, err := os.Stat(filepath.Join(data, "base", "1", "old")); err != nil {
				t.Errorf("data removed by a refused drill: %v", err)
			}
			if len(d.netsDuringExec) != 0 {
				t.Errorf("commands ran in a refused target")
			}
		})
	}
}

func TestDrillIntoTargetMySQLNeedsAKnownRootPassword(t *testing.T) {
	d := newTargetDocker(t, "mariadb:11", []string{"MARIADB_RANDOM_ROOT_PASSWORD=1", "MARIADB_USER=app", "MARIADB_PASSWORD=x"}, targetData(t), "/var/lib/mysql")
	req := targetRequest(t, "SELECT 1;\n")
	req.Kind = DatabaseMariaDB
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "no root password") {
		t.Fatalf("result = %q %q", res.Status, res.Error)
	}
}

func TestDrillIntoTargetMariaDBUsesTheTargetsRoot(t *testing.T) {
	d := newTargetDocker(t, "mariadb:11", []string{"MARIADB_ROOT_PASSWORD=r00t-target"}, targetData(t), "/var/lib/mysql")
	req := targetRequest(t, "CREATE DATABASE app;\n")
	req.Kind = DatabaseMySQL // a MySQL dump replays into the MariaDB target
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillPassed || !strings.HasPrefix(res.ProbeDetail, "MariaDB: ") {
		t.Fatalf("result = %+v", res)
	}
	if d.stdinOf(mysqlClientScript) != "CREATE DATABASE app;\n" {
		t.Errorf("replayed %q", d.stdinOf(mysqlClientScript))
	}
	for _, c := range d.execs {
		if !slices.Contains(c.Env, "MYSQL_PWD=r00t-target") {
			t.Errorf("exec %v without the target's root password", c.Cmd)
		}
	}
	assertRestored(t, d, true)
}

func TestDrillIntoTargetRedisPlacesTheSnapshotBeforeStart(t *testing.T) {
	data := targetData(t)
	d := newTargetDocker(t, "redis:7", nil, data, "/data")
	req := drillRequest(t, DatabaseRedis, string(rdbFixture("REDIS0011")))
	req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillPassed || !strings.Contains(res.ProbeDetail, "redis-check-rdb passed") {
		t.Fatalf("result = %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(data, "dump.rdb"))
	if err != nil || !bytes.Equal(got, rdbFixture("REDIS0011")) {
		t.Fatalf("placed snapshot = %d bytes, %v", len(got), err)
	}
	if _, err := os.Stat(filepath.Join(data, "base")); !os.IsNotExist(err) {
		t.Errorf("old data kept: %v", err)
	}
	assertRestored(t, d, true)
}

func TestDrillIntoTargetRedisWithAOFIsRefused(t *testing.T) {
	d := newTargetDocker(t, "redis:7", nil, targetData(t), "/data")
	d.target.Config.Cmd = []string{"redis-server", "--appendonly", "yes"}
	req := drillRequest(t, DatabaseRedis, string(rdbFixture("REDIS0011")))
	req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "AOF") {
		t.Fatalf("result = %q %q", res.Status, res.Error)
	}
}

func TestDrillIntoTargetMongoUsesTheTargetsCredentials(t *testing.T) {
	d := newTargetDocker(t, "mongo:7", []string{"MONGO_INITDB_ROOT_USERNAME=root", "MONGO_INITDB_ROOT_PASSWORD=m0ngo-target"}, targetData(t), "/data/db")
	req := drillRequest(t, DatabaseMongoDB, "archive")
	req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillPassed || !strings.Contains(res.ProbeDetail, "listDatabases lists 4") {
		t.Fatalf("result = %+v", res)
	}
	assertRestored(t, d, true)
	// The probe logs in as the target's root, the password through the
	// exec environment only.
	probed := false
	for _, c := range d.execs {
		line := strings.Join(c.Cmd, " ")
		if strings.Contains(line, "m0ngo-target") {
			t.Errorf("password on a command line: %v", c.Cmd)
		}
		if strings.Contains(line, "listDatabases") {
			probed = true
			if !strings.Contains(line, `auth("root"`) || !slices.Contains(c.Env, "VAULT_MONGO_PASSWORD=m0ngo-target") {
				t.Errorf("probe without the target's login: %v %v", c.Cmd, c.Env)
			}
		}
	}
	if !probed {
		t.Error("no listDatabases probe ran")
	}
}

func TestCheckDrillTarget(t *testing.T) {
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
	h := &ContainerHandler{cli: d}
	info, err := h.CheckDrillTarget(context.Background(), "pg-drill", DatabasePostgres, nil)
	if err != nil || info.ID != targetID || info.Kind != DatabasePostgres || info.Name != "pg-drill" {
		t.Fatalf("check = %+v, %v", info, err)
	}
	if _, err := h.CheckDrillTarget(context.Background(), "nope", DatabasePostgres, nil); err == nil || !strings.Contains(err.Error(), "no container named nope") {
		t.Fatalf("missing = %v", err)
	}
	if _, err := h.CheckDrillTarget(context.Background(), "pg-drill", DatabaseMongoDB, nil); err == nil {
		t.Fatal("a kind mismatch was accepted")
	}
	if _, err := h.CheckDrillTarget(context.Background(), "pg-drill", "sqlite", nil); err == nil {
		t.Fatal("a kind without container drills was accepted")
	}
	if got := d.stateChanges(); len(got) != 0 {
		t.Errorf("checking changed the target: %v", got)
	}
}

func TestPGBootstrapFilterPassesLongLines(t *testing.T) {
	long := strings.Repeat("x", 200<<10)
	in := "CREATE ROLE \"App\";\n" + long + "\nCREATE DATABASE \"App\";\nCREATE ROLE other;"
	got, err := io.ReadAll(newPGBootstrapFilter(strings.NewReader(in), "App", "App"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != long+"\nCREATE ROLE other;" {
		t.Fatalf("filtered %d bytes: %.80q…", len(got), got)
	}
	// The postgres database is never dropped: the entrypoint creates none.
	got, _ = io.ReadAll(newPGBootstrapFilter(strings.NewReader("CREATE DATABASE postgres WITH x;\n"), "postgres", "postgres"))
	if string(got) != "CREATE DATABASE postgres WITH x;\n" {
		t.Fatalf("filtered %q", got)
	}
}

func TestDrillTargetPathProblem(t *testing.T) {
	for p, bad := range map[string]bool{
		"/": true, "/mnt": true, "/mnt/user": true, "/mnt/user/appdata": true, "/mnt/cache/appdata": true, "/mnt/disk1/x": true,
		"/mnt/user/appdata/pg": false, "/mnt/cache/appdata/pg/data": false, "/var/lib/docker/volumes/pg/_data": false, "/srv": true,
	} {
		if got := drillTargetPathProblem(p) != ""; got != bad {
			t.Errorf("%s refused = %v; want %v", p, got, bad)
		}
	}
}

// A Docker failure before the data is touched leaves the target in its
// prior state, and the error says which step failed.
func TestDrillIntoTargetDockerFailures(t *testing.T) {
	t.Run("stop fails", func(t *testing.T) {
		data := targetData(t)
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
		d.stopErr = errors.New("timeout")
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "Stopping the drill target failed") {
			t.Fatalf("result = %q %q", res.Status, res.Error)
		}
		if _, err := os.Stat(filepath.Join(data, "base", "1", "old")); err != nil {
			t.Errorf("data removed: %v", err)
		}
		if got := d.stateChanges(); len(got) != 0 {
			t.Errorf("state changes = %v", got)
		}
	})
	t.Run("disconnect fails", func(t *testing.T) {
		data := targetData(t)
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
		d.disconnectErr = errors.New("busy")
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "Disconnecting the drill target from network apps failed") {
			t.Fatalf("result = %q %q", res.Status, res.Error)
		}
		if _, err := os.Stat(filepath.Join(data, "base", "1", "old")); err != nil {
			t.Errorf("data removed: %v", err)
		}
		// apps was never detached; br0 was, and is back; it runs again.
		if len(d.nets) != 2 || !d.running {
			t.Errorf("networks %v running %v", d.netNames(), d.running)
		}
	})
	t.Run("Docker unavailable", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.targetInspectErr = errors.New("Cannot connect to the Docker daemon")
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "Cannot connect") || res.DesignatedContainer != "pg-drill" {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestWipeDrillTargetData(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := wipeDrillTargetData(filepath.Join(tmp, "a", "missing")); err != nil {
		t.Fatalf("missing directory: %v", err)
	}
	if err := wipeDrillTargetData("/mnt/user/appdata"); err == nil {
		t.Fatal("a share root was emptied")
	}
	dir, err := filepath.EvalSymlinks(targetData(t))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(tmp, "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := wipeDrillTargetData(dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("a link target outside was removed: %v", err)
	}
}

func TestDrillIntoTargetValkeyTargetForARedisDump(t *testing.T) {
	data := targetData(t)
	d := newTargetDocker(t, "valkey/valkey:8", []string{"VALKEY_PASSWORD=v4lkey"}, data, "/data")
	req := drillRequest(t, DatabaseRedis, string(rdbFixture("REDIS0011")))
	req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillPassed || !strings.HasPrefix(res.ProbeDetail, "Valkey: valkey-check-rdb passed") {
		t.Fatalf("result = %+v", res)
	}
	for _, c := range d.execs {
		if !slices.Contains(c.Env, "REDISCLI_AUTH=v4lkey") && !strings.Contains(strings.Join(c.Cmd, " "), "check-rdb") {
			t.Errorf("exec %v without the target's password", c.Cmd)
		}
	}
}

// A target that is already stopped shows no MAC address on Docker 29, so a
// configured one could be lost on reconnect. Without static addresses
// nothing is lost and the drill runs; the legacy Config.MacAddress still
// counts; with a static address and no readable MAC it is refused before
// anything changes.
func TestDrillIntoTargetStoppedTargetMACs(t *testing.T) {
	t.Run("no static address", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.running = false
		d.nets = map[string]*network.EndpointSettings{"bridge": {Aliases: []string{"pg"}}}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillPassed {
			t.Fatalf("result = %q %q", res.Status, res.Error)
		}
		if d.running || len(d.nets) != 1 || !slices.Equal(d.nets["bridge"].Aliases, []string{"pg"}) {
			t.Errorf("after the drill running %v nets %+v", d.running, d.nets)
		}
	})
	t.Run("static address, MAC from the legacy config", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.running = false
		delete(d.nets, "apps")
		d.raw = `{"Config":{"MacAddress":"02:42:c0:a8:01:32"}}`
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillPassed {
			t.Fatalf("result = %q %q", res.Status, res.Error)
		}
		if got := d.nets["br0"].MacAddress.String(); got != "02:42:c0:a8:01:32" {
			t.Errorf("br0 MAC = %s", got)
		}
	})
	t.Run("static address, MAC unknown", func(t *testing.T) {
		data := targetData(t)
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
		d.running = false
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "start pg-drill") {
			t.Fatalf("result = %q %q", res.Status, res.Error)
		}
		if got := d.stateChanges(); len(got) != 0 {
			t.Errorf("state changes = %v", got)
		}
		if _, err := os.Stat(filepath.Join(data, "base", "1", "old")); err != nil {
			t.Errorf("data removed: %v", err)
		}
		if d.nets["br0"].MacAddress.String() != "02:42:c0:a8:01:32" {
			t.Errorf("br0 MAC changed: %s", d.nets["br0"].MacAddress)
		}
	})
}

// The Drill targets picker lists every database container with whether it
// can be a target, and the reason it cannot (#856), by the drill's own rules.
func TestDrillTargetCandidates(t *testing.T) {
	data := targetData(t)
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
	d.list = []container.Summary{
		{ID: targetID, Names: []string{"/pg-drill"}, Mounts: []container.MountPoint{{Source: data}}},
		{ID: "gone", Names: []string{"/web"}},
		{ID: "drill", Names: []string{"/vault-drill-x"}, Labels: map[string]string{"vault.restore_drill": "true"}},
	}
	h := &ContainerHandler{cli: d}
	got, err := h.DrillTargetCandidates(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "pg-drill" || got[0].Kind != DatabasePostgres || !got[0].Eligible || got[0].Reason != "" {
		t.Fatalf("candidates = %+v", got)
	}
	got, err = h.DrillTargetCandidates(context.Background(), backedUp("pg-drill"))
	if err != nil || len(got) != 1 || got[0].Eligible || !strings.Contains(got[0].Reason, "a Job backs it up") {
		t.Fatalf("candidates with the target backed up = %+v, %v", got, err)
	}
	if calls := d.stateChanges(); len(calls) != 0 {
		t.Errorf("listing candidates changed state: %v", calls)
	}
	d.listErr = errors.New("daemon down")
	if _, err := h.DrillTargetCandidates(context.Background(), nil); err == nil {
		t.Fatal("a listing error was ignored")
	}
}

// The data directory a target's server really uses: its command line and
// environment, or a refusal when a config file Vault does not read may move
// it (#856).
func TestTargetDataDir(t *testing.T) {
	cases := []struct {
		kind DatabaseKind
		env  []string
		args []string
		want string
		why  string
	}{
		{DatabasePostgres, nil, []string{"docker-entrypoint.sh", "postgres"}, "/var/lib/postgresql/data", ""},
		{DatabasePostgres, []string{"PGDATA=/pg"}, nil, "/pg", ""},
		{DatabasePostgres, []string{"PGDATA=/pg"}, []string{"postgres", "-D", "/srv/pg"}, "/srv/pg", ""},
		{DatabasePostgres, nil, []string{"postgres", "-D/srv/pg"}, "/srv/pg", ""},
		{DatabasePostgres, nil, []string{"postgres", "-c", "data_directory=/srv/pg"}, "/srv/pg", ""},
		{DatabasePostgres, nil, []string{"postgres", "--data_directory=/srv/pg"}, "/srv/pg", ""},
		{DatabasePostgres, nil, []string{"postgres", "--config-file=/etc/pg.conf"}, "", "config file"},
		{DatabasePostgres, nil, []string{"postgres", "-D", "pg"}, "", "not an absolute path"},
		{DatabaseMySQL, nil, []string{"mysqld", "--datadir=/srv/my"}, "/srv/my", ""},
		{DatabaseMariaDB, nil, []string{"mariadbd", "--datadir", "/srv/my"}, "/srv/my", ""},
		{DatabaseMariaDB, nil, []string{"mariadbd", "--defaults-file=/etc/my.cnf"}, "", "config file"},
		{DatabaseMySQL, nil, []string{"mysqld", "--defaults-extra-file=/x.cnf"}, "", "config file"},
		{DatabaseMySQL, nil, nil, "/var/lib/mysql", ""},
		{DatabaseMongoDB, nil, []string{"mongod", "--dbpath", "/srv/mongo"}, "/srv/mongo", ""},
		{DatabaseMongoDB, nil, []string{"mongod", "--dbpath=/srv/mongo"}, "/srv/mongo", ""},
		{DatabaseMongoDB, nil, []string{"mongod", "--config", "/etc/mongod.conf"}, "", "config file"},
		{DatabaseMongoDB, nil, []string{"mongod", "-f", "/etc/mongod.conf"}, "", "config file"},
		{DatabaseMongoDB, nil, nil, "/data/db", ""},
	}
	for _, tc := range cases {
		got, why := targetDataDir(tc.kind, tc.env, tc.args)
		if got != tc.want || !strings.Contains(why, tc.why) || (tc.why == "" && why != "") {
			t.Errorf("%s %v %v = %q %q; want %q %q", tc.kind, tc.env, tc.args, got, why, tc.want, tc.why)
		}
	}
}

func TestUnraidShareView(t *testing.T) {
	for in, want := range map[string]string{
		"/mnt/user/appdata/pg":   "/mnt/user/appdata/pg",
		"/mnt/user0/appdata/pg":  "/mnt/user/appdata/pg",
		"/mnt/cache/appdata/pg":  "/mnt/user/appdata/pg",
		"/mnt/disk12/appdata":    "/mnt/user/appdata",
		"/mnt/nvme_pool/x/y":     "/mnt/user/x/y",
		"/mnt/disks/ud1/pg":      "/mnt/disks/ud1/pg",
		"/mnt/remotes/nas/pg":    "/mnt/remotes/nas/pg",
		"/mnt/addons/x":          "/mnt/addons/x",
		"/mnt/rootshare/x":       "/mnt/rootshare/x",
		"/mnt":                   "/mnt",
		"/mnt/cache":             "/mnt/user",
		"/mnt/user0":             "/mnt/user",
		"/var/lib/docker/vol/x":  "/var/lib/docker/vol/x",
		"/mnt/cache/../user/a/b": "/mnt/user/a/b",
	} {
		if got := unraidShareView(in); got != want {
			t.Errorf("unraidShareView(%q) = %q; want %q", in, got, want)
		}
	}
}

// fakeJournal records the drill target recovery records (#856).
type fakeJournal struct {
	d        *targetDocker
	begun    []DrillTargetRecovery
	updated  []DrillTargetRecovery
	ended    []string
	beginErr error
	// changesAtBegin is how many state changes the target had seen when the
	// record was written.
	changesAtBegin int
}

func (j *fakeJournal) BeginDrillTargetRecovery(_ context.Context, rec DrillTargetRecovery) error {
	j.changesAtBegin = len(j.d.stateChanges())
	if j.beginErr != nil {
		return j.beginErr
	}
	j.begun = append(j.begun, rec)
	return nil
}

func (j *fakeJournal) UpdateDrillTargetRecovery(_ context.Context, rec DrillTargetRecovery) error {
	j.updated = append(j.updated, rec)
	return nil
}

func (j *fakeJournal) EndDrillTargetRecovery(_ context.Context, id string) error {
	j.ended = append(j.ended, id)
	return nil
}

// The drill holds the target and rechecks its approval and the Jobs right
// before touching it, and records how to put it back first (#856).
func TestDrillIntoTargetHoldsAndJournals(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		j := &fakeJournal{d: d}
		req := targetRequest(t, "SELECT 1;\n")
		req.Target.JobContainers = nil
		released, changesAtRelease := false, 0
		req.Target.Hold = func(context.Context) (BackedUpContainers, func(), error) {
			return backedUp("nextcloud"), func() { released, changesAtRelease = true, len(d.stateChanges()) }, nil
		}
		req.Target.Journal = j
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillPassed || !res.TargetChanged {
			t.Fatalf("result = %+v", res)
		}
		if len(j.begun) != 1 || j.changesAtBegin != 0 || !j.begun[0].WasRunning || j.begun[0].ContainerID != targetID ||
			j.begun[0].Networks["br0"].MacAddress.String() != "02:42:c0:a8:01:32" {
			t.Fatalf("journal = %+v (changes at begin %d)", j.begun, j.changesAtBegin)
		}
		if !slices.Equal(j.ended, []string{targetID}) {
			t.Errorf("ended = %v", j.ended)
		}
		if !released || changesAtRelease != len(d.stateChanges()) {
			t.Errorf("released %v after %d of %d changes", released, changesAtRelease, len(d.stateChanges()))
		}
		assertRestored(t, d, true)
	})
	t.Run("hold refused", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		req := targetRequest(t, "SELECT 1;\n")
		req.Target.Hold = func(context.Context) (BackedUpContainers, func(), error) {
			return nil, nil, errors.New("pg-drill is no longer a drill target")
		}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "no longer a drill target") || res.TargetChanged {
			t.Fatalf("result = %+v", res)
		}
		if got := d.stateChanges(); len(got) != 0 {
			t.Errorf("state changes = %v", got)
		}
	})
	t.Run("a Job claimed it since the drill started", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		req := targetRequest(t, "SELECT 1;\n")
		req.Target.JobContainers = nil
		released := false
		req.Target.Hold = func(context.Context) (BackedUpContainers, func(), error) {
			return backedUp("pg-drill"), func() { released = true }, nil
		}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "a Job backs it up") || !released {
			t.Fatalf("result = %+v, released %v", res, released)
		}
		if got := d.stateChanges(); len(got) != 0 {
			t.Errorf("state changes = %v", got)
		}
	})
	t.Run("the record cannot be written", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		req := targetRequest(t, "SELECT 1;\n")
		req.Target.Journal = &fakeJournal{d: d, beginErr: errors.New("an earlier drill did not finish putting it back")}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillSkipped || !strings.Contains(res.Error, "an earlier drill did not finish") {
			t.Fatalf("result = %+v", res)
		}
		if got := d.stateChanges(); len(got) != 0 {
			t.Errorf("state changes = %v", got)
		}
	})
	t.Run("cleanup failed keeps the record", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.connectErr = errors.New("address already in use")
		j := &fakeJournal{d: d}
		req := targetRequest(t, "SELECT 1;\n")
		req.Target.Journal = j
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillFailed || !res.TargetCleanupFailed || len(j.ended) != 0 {
			t.Fatalf("result = %+v, ended %v", res, j.ended)
		}
	})
}

// At start-up Vault puts back a target a crash left mid-drill (#856).
func TestRestoreInterruptedDrillTarget(t *testing.T) {
	setup := func(t *testing.T) (*targetDocker, *ContainerHandler, DrillTargetRecovery) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		saved := map[string]*network.EndpointSettings{}
		for n, ep := range d.nets {
			saved[n] = savedEndpoint(targetID, ep)
		}
		return d, &ContainerHandler{cli: d}, DrillTargetRecovery{ContainerID: targetID, ContainerName: "pg-drill", Networks: saved, WasRunning: true}
	}
	ctx := context.Background()
	t.Run("mid-replay: running with no network", func(t *testing.T) {
		d, h, rec := setup(t)
		d.nets = map[string]*network.EndpointSettings{}
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if got := d.stateChanges(); !slices.Equal(got, []string{"stop", "connect apps", "connect br0", "start"}) {
			t.Errorf("calls = %v", got)
		}
		assertRestored(t, d, true)
	})
	// A crash between two disconnects or reconnects leaves some networks
	// attached: the rest and the run state are put back (#856).
	t.Run("partial: stopped with one network", func(t *testing.T) {
		d, h, rec := setup(t)
		delete(d.nets, "apps")
		d.running = false
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if got := d.stateChanges(); !slices.Equal(got, []string{"connect apps", "start"}) {
			t.Errorf("calls = %v", got)
		}
		if d.nets["apps"] == nil || !d.running {
			t.Errorf("networks %v running %v", d.netNames(), d.running)
		}
	})
	t.Run("stopped before the disconnect", func(t *testing.T) {
		d, h, rec := setup(t)
		d.running = false
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if got := d.stateChanges(); !slices.Equal(got, []string{"start"}) {
			t.Errorf("calls = %v", got)
		}
	})
	t.Run("already back", func(t *testing.T) {
		d, h, rec := setup(t)
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err != nil || len(d.stateChanges()) != 0 {
			t.Fatalf("restore = %v, calls %v", err, d.stateChanges())
		}
	})
	t.Run("recreated under the same name", func(t *testing.T) {
		d, h, rec := setup(t)
		d.nets = map[string]*network.EndpointSettings{}
		rec.ContainerID = "pg-drill"
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err != nil || len(d.stateChanges()) != 0 {
			t.Fatalf("restore = %v, calls %v", err, d.stateChanges())
		}
	})
	t.Run("gone", func(t *testing.T) {
		_, h, rec := setup(t)
		rec.ContainerID = "gone"
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err != nil {
			t.Errorf("gone target: %v", err)
		}
	})
	t.Run("inspect error", func(t *testing.T) {
		d, h, rec := setup(t)
		d.targetInspectErr = errors.New("daemon down")
		if err := h.RestoreInterruptedDrillTarget(ctx, rec); err == nil {
			t.Error("an inspect error was ignored")
		}
	})
	// A target that will not stop stays isolated: a replay still running in
	// it must not get its networks back (#856).
	t.Run("will not stop: left disconnected", func(t *testing.T) {
		d, h, rec := setup(t)
		d.nets = map[string]*network.EndpointSettings{}
		d.stopErr = errors.New("timeout")
		err := h.RestoreInterruptedDrillTarget(ctx, rec)
		if err == nil || !strings.Contains(err.Error(), "left it disconnected") {
			t.Fatalf("restore = %v", err)
		}
		if len(d.nets) != 0 {
			t.Errorf("networks reconnected while it runs: %v", d.netNames())
		}
	})
}

// The drill's own cleanup never reconnects a target that did not stop.
func TestDrillIntoTargetCleanupKeepsARunningTargetIsolated(t *testing.T) {
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
	d.exec = func(cmd, env []string) (string, string, int) {
		if slices.Contains(cmd, "ON_ERROR_STOP=1") {
			d.stopErr = errors.New("timeout") // the stop after the drill fails
			return "", "ERROR: boom", 3
		}
		return healthyExec(cmd, env)
	}
	j := &fakeJournal{d: d}
	req := targetRequest(t, "SELECT 1;\n")
	req.Target.Journal = j
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
	if res.Status != DumpDrillFailed || !res.TargetCleanupFailed || !strings.Contains(res.Error, "left it disconnected") || len(j.ended) != 0 {
		t.Fatalf("result = %+v, ended %v", res, j.ended)
	}
	if len(d.nets) != 0 {
		t.Errorf("networks reconnected while it runs: %v", d.netNames())
	}
}

// The replay stops when the target's filesystem runs low (#856).
func TestDrillIntoTargetStopsWhenItsFilesystemRunsLow(t *testing.T) {
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
	var low atomic.Bool
	lowSeen := make(chan struct{})
	var once sync.Once
	setTargetFreeSpace(func(string) (uint64, error) {
		if low.Load() {
			once.Do(func() { close(lowSeen) })
			return 1 << 20, nil
		}
		return 1 << 40, nil
	})
	oldPoll := targetSpacePoll
	targetSpacePoll = time.Millisecond
	t.Cleanup(func() { setTargetFreeSpace(nil); targetSpacePoll = oldPoll })
	d.exec = func(cmd, env []string) (string, string, int) {
		if slices.Contains(cmd, "ON_ERROR_STOP=1") {
			low.Store(true)
			<-lowSeen
			time.Sleep(20 * time.Millisecond)
			return "", "ERROR: could not extend file: No space left on device", 3
		}
		return healthyExec(cmd, env)
	}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
	if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "ran low on free space") {
		t.Fatalf("result = %+v", res)
	}
	assertRestored(t, d, true)
}

// Dollar-quoted bodies and string literals are never filtered: only
// top-level bootstrap statements are (#856).
func TestPGBootstrapFilterLeavesQuotedBodies(t *testing.T) {
	in := "CREATE ROLE app;\n" +
		"CREATE FUNCTION f() RETURNS void AS $fn$\nCREATE ROLE app;\nALTER ROLE app WITH LOGIN;\n$fn$ LANGUAGE sql;\n" +
		"CREATE FUNCTION g() RETURNS void AS $$\nCREATE ROLE app;\n$$ LANGUAGE sql;\n" +
		"COMMENT ON TABLE t IS 'it costs $$\nCREATE ROLE app;\n';\n" +
		"SELECT $1; -- $x$ in a comment\nALTER ROLE app WITH SUPERUSER;\n"
	want := "CREATE FUNCTION f() RETURNS void AS $fn$\nCREATE ROLE app;\nALTER ROLE app WITH LOGIN;\n$fn$ LANGUAGE sql;\n" +
		"CREATE FUNCTION g() RETURNS void AS $$\nCREATE ROLE app;\n$$ LANGUAGE sql;\n" +
		"COMMENT ON TABLE t IS 'it costs $$\nCREATE ROLE app;\n';\n" +
		"SELECT $1; -- $x$ in a comment\n"
	got, err := io.ReadAll(newPGBootstrapFilter(strings.NewReader(in), "app", "app"))
	if err != nil || string(got) != want {
		t.Fatalf("filtered = %q, %v\nwant %q", got, err, want)
	}
}

// A MongoDB target keeps its own admin users: the replay leaves out the
// archive's users, roles and auth version, so the probe logs in with the
// target's own password (#856).
func TestDrillIntoTargetMongoKeepsItsOwnUsers(t *testing.T) {
	d := newTargetDocker(t, "mongo:7", []string{"MONGO_INITDB_ROOT_USERNAME=root", "MONGO_INITDB_ROOT_PASSWORD=m0ngo-target"}, targetData(t), "/data/db")
	req := drillRequest(t, DatabaseMongoDB, "archive")
	req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID}
	if res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req); res.Status != DumpDrillPassed {
		t.Fatalf("result = %+v", res)
	}
	found := false
	for _, c := range d.execs {
		if !slices.Contains(c.Cmd, "mongorestore") {
			continue
		}
		found = true
		for _, ns := range []string{"admin.system.users", "admin.system.roles", "admin.system.version"} {
			if !slices.Contains(c.Cmd, "--nsExclude="+ns) {
				t.Errorf("replay %v does not leave out %s", c.Cmd, ns)
			}
		}
	}
	if !found {
		t.Fatal("no mongorestore ran")
	}
}

// A cleanup failure leads the error, so truncation never drops it (#856).
func TestDrillIntoTargetCleanupWarningComesFirst(t *testing.T) {
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
	d.connectErr = errors.New("address already in use")
	d.exec = func(cmd, env []string) (string, string, int) {
		if slices.Contains(cmd, "ON_ERROR_STOP=1") {
			return "", strings.Repeat("ERROR: syntax error near x ", 200), 3
		}
		return healthyExec(cmd, env)
	}
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
	if res.Status != DumpDrillFailed || !strings.HasPrefix(res.Error, "Putting the drill target pg-drill back failed") || !strings.Contains(res.Error, "Replaying the dump failed") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestMongoShellLoginJS(t *testing.T) {
	js := mongoShellLoginJS(MongoConnection{User: `ad"min`})
	if !strings.Contains(js, `getSiblingDB("admin").auth("ad\"min", vaultPw)`) || !strings.Contains(js, "process.env.VAULT_MONGO_PASSWORD") {
		t.Fatalf("js = %s", js)
	}
}

// Every engine's probe failure fails the drill and still puts the target
// back (#856).
func TestDrillIntoTargetProbeFailures(t *testing.T) {
	rdb := string(rdbFixture("REDIS0011"))
	mongoEnv := []string{"MONGO_INITDB_ROOT_USERNAME=root", "MONGO_INITDB_ROOT_PASSWORD=m0ngo-pw"}
	cases := []struct {
		name, image string
		env         []string
		dest        string
		kind        DatabaseKind
		body, match string
		out         string
		code        int
		want        string
	}{
		{"postgres odd count", "postgres:16", pgTargetEnv, "/var/lib/postgresql/data", DatabasePostgres, "SELECT 1;\n", "pg_database", "many\n", 0, "unexpected reply"},
		{"mysql probe error", "mariadb:11", []string{"MARIADB_ROOT_PASSWORD=r00t-pw"}, "/var/lib/mysql", DatabaseMariaDB, "SELECT 1;\n", "SHOW DATABASES", "", 1, "SHOW DATABASES"},
		{"mysql no databases", "mariadb:11", []string{"MARIADB_ROOT_PASSWORD=r00t-pw"}, "/var/lib/mysql", DatabaseMariaDB, "SELECT 1;\n", "SHOW DATABASES", "\n", 0, "returned nothing"},
		{"mongo probe error", "mongo:7", mongoEnv, "/data/db", DatabaseMongoDB, "archive", "listDatabases", "", 2, "listDatabases"},
		{"mongo odd reply", "mongo:7", mongoEnv, "/data/db", DatabaseMongoDB, "archive", "listDatabases", "hello\n", 0, "unexpected reply"},
		{"redis check failed", "redis:7", nil, "/data", DatabaseRedis, rdb, "check-rdb", "", 1, "redis-check-rdb"},
		{"redis dbsize error", "redis:7", nil, "/data", DatabaseRedis, rdb, "DBSIZE", "", 1, "DBSIZE"},
		{"redis dbsize odd", "redis:7", nil, "/data", DatabaseRedis, rdb, "DBSIZE", "lots\n", 0, "unexpected reply"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTargetDocker(t, tc.image, tc.env, targetData(t), tc.dest)
			d.exec = func(cmd, env []string) (string, string, int) {
				if strings.Contains(strings.Join(cmd, " "), tc.match) {
					return tc.out, "boom", tc.code
				}
				return healthyExec(cmd, env)
			}
			req := drillRequest(t, tc.kind, tc.body)
			req.Target = DrillTargetRequest{Name: "pg-drill", ID: targetID}
			res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
			if res.Status != DumpDrillFailed || !strings.Contains(res.Error, tc.want) || !res.TargetChanged {
				t.Fatalf("result = %+v", res)
			}
			assertRestored(t, d, true)
		})
	}
}

// A network attached between the first look and the stop is saved too, and
// the record updated; a target that will not stop, or start again, fails
// the drill (#856).
func TestDrillIntoTargetStopEdges(t *testing.T) {
	t.Run("network attached during the stop", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.stopAttaches = "late-net"
		j := &fakeJournal{d: d}
		req := targetRequest(t, "SELECT 1;\n")
		req.Target.Journal = j
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillPassed || len(j.updated) != 1 || j.updated[0].Networks["late-net"] == nil {
			t.Fatalf("result = %+v, updated %+v", res, j.updated)
		}
		if _, ok := d.nets["late-net"]; !ok || !d.running {
			t.Errorf("networks %v running %v", d.netNames(), d.running)
		}
	})
	t.Run("still running after the stop", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.stopKeepsRunning = true
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "still running after it was stopped") || res.TargetChanged {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("inspect fails after the stop", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.stopAttaches = "x"
		inspects := 0
		h := &ContainerHandler{cli: &inspectFailAfter{targetDocker: d, n: 1, count: &inspects}}
		res := h.DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillFailed || !strings.Contains(res.Error, "Inspecting the stopped drill target failed") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("start fails", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.startErr = errors.New("port in use")
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillFailed || !res.TargetCleanupFailed || !strings.Contains(res.Error, "starting it again") {
			t.Fatalf("result = %+v", res)
		}
	})
}

// inspectFailAfter fails every ContainerInspect after the first n.
type inspectFailAfter struct {
	*targetDocker
	n     int
	count *int
}

func (d *inspectFailAfter) ContainerInspect(ctx context.Context, ref string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	*d.count++
	if *d.count > d.n {
		return client.ContainerInspectResult{}, errors.New("daemon hiccup")
	}
	return d.targetDocker.ContainerInspect(ctx, ref, o)
}

// setTargetFreeSpace replaces the free-space reader; nil restores it.
func setTargetFreeSpace(fn func(string) (uint64, error)) {
	if fn == nil {
		fn = defaultTargetFreeSpace
	}
	targetFreeSpace = fn
}

// The port a target's server listens on is read from its command line and
// environment, and anything Vault cannot be sure of is refused (#856).
func TestTargetServerPort(t *testing.T) {
	cases := []struct {
		name string
		kind DatabaseKind
		env  []string
		args []string
		port int
		why  string
	}{
		{"pg default", DatabasePostgres, nil, []string{"docker-entrypoint.sh", "postgres"}, 0, ""},
		{"pg -c port=", DatabasePostgres, nil, []string{"postgres", "-c", "port=5433"}, 5433, ""},
		{"pg -p", DatabasePostgres, nil, []string{"postgres", "-p", "5434"}, 5434, ""},
		{"pg -pN", DatabasePostgres, nil, []string{"postgres", "-p5435"}, 5435, ""},
		{"pg --port=", DatabasePostgres, nil, []string{"postgres", "--port=5436"}, 5436, ""},
		{"pg shell form", DatabasePostgres, nil, []string{"sh", "-c", "exec postgres -c port=5437"}, 5437, ""},
		{"pg shell with an assignment", DatabasePostgres, nil, []string{"sh", "-c", "TZ=UTC exec docker-entrypoint.sh postgres -p 5433"}, 5433, ""},
		{"pg bash -ec", DatabasePostgres, nil, []string{"/bin/bash", "-ec", "postgres -c port=5444"}, 5444, ""},
		{"pg shell quoted value", DatabasePostgres, nil, []string{"sh", "-c", "postgres -c 'listen_addresses=10.0.0.5, 127.0.0.1' -p 5445"}, 5445, ""},
		{"pg shell variable port", DatabasePostgres, nil, []string{"sh", "-c", "postgres -p $PORT"}, 0, "port"},
		{"pg PGPORT", DatabasePostgres, []string{"PGPORT=5438"}, nil, 5438, ""},
		{"pg flag beats env", DatabasePostgres, []string{"PGPORT=5438"}, []string{"postgres", "-c", "port=5439"}, 5439, ""},
		{"pg bitnami", DatabasePostgres, []string{"POSTGRESQL_PORT_NUMBER=5440"}, nil, 5440, ""},
		{"pg bad port", DatabasePostgres, nil, []string{"postgres", "-c", "port=abc"}, 0, "port"},
		{"pg bad env port", DatabasePostgres, []string{"PGPORT=0"}, nil, 0, "port"},
		{"pg listen all", DatabasePostgres, nil, []string{"postgres", "-c", "listen_addresses=*"}, 0, ""},
		{"pg option and value in one argument", DatabasePostgres, nil, []string{"postgres", "-c port=5442"}, 5442, ""},
		{"pg listen list with a space", DatabasePostgres, nil, []string{"postgres", "-c", "listen_addresses=192.168.1.50, 127.0.0.1"}, 0, ""},
		{"pg -c with a spaced value", DatabasePostgres, nil, []string{"postgres", "-c", "listen_addresses=::1, 127.0.0.1", "-c", "port=5441"}, 5441, ""},
		{"pg IPv6 loopback only", DatabasePostgres, nil, []string{"postgres", "-c", "listen_addresses=::1"}, 0, "not on 127.0.0.1"},
		{"pg IPv6 any only", DatabasePostgres, nil, []string{"postgres", "-c", "listen_addresses=::"}, 0, "not on 127.0.0.1"},
		{"mysql IPv6 loopback only", DatabaseMySQL, nil, []string{"mysqld", "--bind-address=::1"}, 0, "not on 127.0.0.1"},
		{"mongo IPv6 loopback only", DatabaseMongoDB, nil, []string{"mongod", "--ipv6", "--bind_ip", "::1"}, 0, "not on 127.0.0.1"},
		{"pg listen elsewhere", DatabasePostgres, nil, []string{"postgres", "-c", "listen_addresses=10.0.0.5"}, 0, "listens"},
		{"pg -h elsewhere", DatabasePostgres, nil, []string{"postgres", "-h", "10.0.0.5"}, 0, "listens"},
		{"pg socket moved", DatabasePostgres, nil, []string{"postgres", "-c", "unix_socket_directories=/tmp/x"}, 0, "socket"},
		{"pg -k", DatabasePostgres, nil, []string{"postgres", "-k", "/tmp/x"}, 0, "socket"},
		{"mysql default", DatabaseMySQL, nil, []string{"mysqld"}, 0, ""},
		{"mysql --port=", DatabaseMySQL, nil, []string{"mysqld", "--port=3307"}, 3307, ""},
		{"mysql --port N", DatabaseMariaDB, nil, []string{"mariadbd", "--port", "3308"}, 3308, ""},
		{"mysql -P", DatabaseMariaDB, nil, []string{"mariadbd", "-P", "3309"}, 3309, ""},
		{"mysql -PN", DatabaseMariaDB, nil, []string{"mariadbd", "-P3310"}, 3310, ""},
		{"mysql env", DatabaseMySQL, []string{"MYSQL_TCP_PORT=3311"}, nil, 3311, ""},
		{"mariadb bitnami", DatabaseMariaDB, []string{"MARIADB_PORT_NUMBER=3312"}, nil, 3312, ""},
		{"mysql bad", DatabaseMySQL, nil, []string{"mysqld", "--port=99999"}, 0, "port"},
		{"mysql no networking", DatabaseMySQL, nil, []string{"mysqld", "--skip-networking"}, 0, "TCP"},
		{"mysql no networking ON", DatabaseMySQL, nil, []string{"mysqld", "--skip_networking=ON"}, 0, "TCP"},
		{"mysql networking kept", DatabaseMySQL, nil, []string{"mysqld", "--skip-networking=0"}, 0, ""},
		{"mysql networking kept OFF", DatabaseMariaDB, nil, []string{"mariadbd", "--skip-networking=OFF"}, 0, ""},
		{"mysql bind all", DatabaseMySQL, nil, []string{"mysqld", "--bind-address=0.0.0.0"}, 0, ""},
		{"mysql bind elsewhere", DatabaseMySQL, nil, []string{"mysqld", "--bind_address=10.0.0.5"}, 0, "listens"},
		{"mongo --port", DatabaseMongoDB, nil, []string{"mongod", "--port", "27018"}, 27018, ""},
		{"mongo bad", DatabaseMongoDB, nil, []string{"mongod", "--port=x"}, 0, "port"},
		{"mongo bind elsewhere", DatabaseMongoDB, nil, []string{"mongod", "--bind_ip", "10.0.0.5"}, 0, "listens"},
		{"mongo bind localhost too", DatabaseMongoDB, nil, []string{"mongod", "--bind_ip", "localhost,10.0.0.5"}, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port, why := targetServerPort(tc.kind, tc.env, tc.args)
			if port != tc.port || (tc.why == "") != (why == "") || !strings.Contains(why, tc.why) {
				t.Fatalf("port = %d, %q; want %d, %q", port, why, tc.port, tc.why)
			}
		})
	}
}

// A target on another port is reached on it: PostgreSQL through PGPORT
// (socket and TCP alike), MySQL and MariaDB through --port (#856).
func TestDrillIntoTargetUsesItsPort(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
		d.target.Config.Cmd = []string{"postgres", "-c", "port=5433"}
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
		if res.Status != DumpDrillPassed {
			t.Fatalf("result = %+v", res)
		}
		for _, c := range d.execs {
			if !slices.Contains(c.Env, "PGPORT=5433") {
				t.Errorf("exec %v without PGPORT", c.Cmd)
			}
		}
	})
	t.Run("mariadb", func(t *testing.T) {
		d := newTargetDocker(t, "mariadb:11", []string{"MARIADB_ROOT_PASSWORD=r00t-target"}, targetData(t), "/var/lib/mysql")
		d.target.Config.Cmd = []string{"mariadbd", "--port=3307"}
		req := targetRequest(t, "SELECT 1;\n")
		req.Kind = DatabaseMariaDB
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillPassed {
			t.Fatalf("result = %+v", res)
		}
		for _, c := range d.execs {
			if !slices.Contains(c.Cmd, "--port=3307") {
				t.Errorf("exec %v without the port", c.Cmd)
			}
		}
	})
}

// A lookup that runs out of time is an error, not a shorter list (#856).
func TestDrillTargetCandidatesTimedOut(t *testing.T) {
	data := targetData(t)
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
	d.list = []container.Summary{{ID: targetID, Names: []string{"/pg-drill"}, Mounts: []container.MountPoint{{Source: data}}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := (&ContainerHandler{cli: d}).DrillTargetCandidates(ctx, nil); err == nil || !strings.Contains(err.Error(), "did not answer in time") {
		t.Fatalf("candidates = %+v, %v", got, err)
	}
}

// Read-only and tmpfs mounts beside the data mount are allowed: a replay
// cannot change anything through them (#856).
func TestDrillIntoTargetAllowsReadOnlyExtraMounts(t *testing.T) {
	d := newTargetDocker(t, "postgres:16", pgTargetEnv, targetData(t), "/var/lib/postgresql/data")
	d.target.Mounts = append(d.target.Mounts,
		container.MountPoint{Type: mounttypes.TypeBind, Source: t.TempDir(), Destination: "/docker-entrypoint-initdb.d", RW: false},
		container.MountPoint{Type: mounttypes.TypeTmpfs, Destination: "/run/postgresql", RW: true})
	res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), targetRequest(t, "SELECT 1;\n"))
	if res.Status != DumpDrillPassed {
		t.Fatalf("result = %+v", res)
	}
}

// backedUp names containers Jobs back up with no exclusions.
func backedUp(names ...string) BackedUpContainers {
	b := BackedUpContainers{}
	for _, n := range names {
		b.Add(n, nil)
	}
	return b
}

// The shared-data guard (#856): a backed-up container's writable mount
// blocks a target when it overlaps the data either way, a read-only one
// only when it is the data or inside it; a read-only mount the Jobs exclude
// is ignored, a writable one never is.
func TestDrillTargetSharedMounts(t *testing.T) {
	excludeRootfs := map[string]any{"exclude_paths": []any{"/rootfs"}}
	cases := []struct {
		name     string
		mount    func(data string) container.MountPoint
		settings map[string]any
		backedUp bool
		want     string
	}{
		{"telegraf: read-only /", func(string) container.MountPoint { return container.MountPoint{Source: "/", Destination: "/rootfs"} }, nil, true, ""},
		{"writable /", func(string) container.MountPoint {
			return container.MountPoint{Source: "/", Destination: "/rootfs", RW: true}
		}, nil, true,
			"inside /, which the backed-up container telegraf mounts writable at /rootfs"},
		{"read-only, the data itself", func(d string) container.MountPoint { return container.MountPoint{Source: d, Destination: "/pg"} }, nil, true,
			"the backed-up container telegraf mounts it read-only at /pg"},
		{"read-only, inside the data", func(d string) container.MountPoint {
			return container.MountPoint{Source: filepath.Join(d, "base"), Destination: "/pg-base"}
		}, nil, true, "the backed-up container telegraf mounts " + "%DATA%/base read-only at /pg-base"},
		{"writable ancestor", func(d string) container.MountPoint {
			return container.MountPoint{Source: filepath.Dir(d), Destination: "/appdata", RW: true}
		}, nil, true, "which the backed-up container telegraf mounts writable at /appdata"},
		{"read-only ancestor", func(d string) container.MountPoint {
			return container.MountPoint{Source: filepath.Dir(d), Destination: "/appdata"}
		}, nil, true, ""},
		{"excluded, read-only, inside the data", func(d string) container.MountPoint {
			return container.MountPoint{Source: filepath.Join(d, "base"), Destination: "/rootfs"}
		}, excludeRootfs, true, ""},
		{"excluded, writable /", func(string) container.MountPoint {
			return container.MountPoint{Source: "/", Destination: "/rootfs", RW: true}
		},
			excludeRootfs, true, "mounts writable at /rootfs"},
		{"not backed up: read-only, the data itself", func(d string) container.MountPoint { return container.MountPoint{Source: d, Destination: "/pg"} }, nil, false,
			"also mounted by the container telegraf"},
		{"not backed up: writable /", func(string) container.MountPoint {
			return container.MountPoint{Source: "/", Destination: "/rootfs", RW: true}
		}, nil, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := targetData(t)
			d := newTargetDocker(t, "postgres:16", pgTargetEnv, data, "/var/lib/postgresql/data")
			d.list = []container.Summary{{ID: "x", Names: []string{"/telegraf"}, Mounts: []container.MountPoint{tc.mount(data)}}}
			jobs := BackedUpContainers{}
			if tc.backedUp {
				jobs.Add("telegraf", tc.settings)
			}
			_, err := (&ContainerHandler{cli: d}).CheckDrillTarget(context.Background(), "pg-drill", DatabasePostgres, jobs)
			want := strings.ReplaceAll(tc.want, "%DATA%", filepath.Clean(data))
			if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
				t.Fatalf("check = %v; want %q", err, want)
			}
		})
	}
}

// Two Jobs back up a container: a mount counts as excluded only when both
// exclude it (#856).
func TestBackedUpContainersExcludes(t *testing.T) {
	b := BackedUpContainersFromItems([]db.JobItem{
		{ItemType: "container", ItemName: "telegraf", Settings: `{"exclude_paths":["/rootfs"]}`},
		{ItemType: "container", ItemName: "glances", Settings: `{"excluded_mounts":["/rootfs"]}`},
		{ItemType: "container", ItemName: "glances", Settings: `{}`},
		{ItemType: "folder", ItemName: "/mnt/user/x"},
		{ItemType: "container", ItemName: "bad", Settings: `{`},
	})
	if !b.Has("telegraf") || !b.Has("bad") || b.Has("/mnt/user/x") || !slices.Equal(b.Names(), []string{"bad", "glances", "telegraf"}) {
		t.Fatalf("names = %v", b.Names())
	}
	if !b.Excludes("telegraf", "/rootfs/etc") || b.Excludes("glances", "/rootfs") || b.Excludes("bad", "/rootfs") || b.Excludes("nobody", "/rootfs") {
		t.Fatal("exclusions misread")
	}
}

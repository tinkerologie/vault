package engine

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	appRef801    = "lscr.io/linuxserver/app:latest"
	oldImageID   = "sha256:0ld0000000000000000000000000000000000000000000000000000000000000"
	newImageID   = "sha256:9e90000000000000000000000000000000000000000000000000000000000000"
	appID801     = "app0000000000000000000000000000000000000000000000000000000000000"
	oldDigest801 = "lscr.io/linuxserver/app@" + shaA801
	newDigest801 = "lscr.io/linuxserver/app@" + shaB801
)

// fastUpdates801 shortens every wait of the update so the tests run in
// milliseconds.
func fastUpdates801(t *testing.T) {
	t.Helper()
	origPoll, origObserve, origHealth, origRetry := healthPollInterval, updateObserveDefault, updateHealthTimeout, updateRetryDelay
	healthPollInterval, updateObserveDefault, updateHealthTimeout, updateRetryDelay = time.Millisecond, 5*time.Millisecond, 2*time.Second, time.Millisecond
	t.Cleanup(func() {
		healthPollInterval, updateObserveDefault, updateHealthTimeout, updateRetryDelay = origPoll, origObserve, origHealth, origRetry
	})
}

// appDaemon801 is a server running "app" from appRef801 on oldImageID with
// an Unraid-style config: a bind, an image-provided env var, a static IP on
// br0 plus a second network, and an anonymous volume. The registry has
// newImageID for the tag.
func appDaemon801(t *testing.T) *updateDaemon801 {
	t.Helper()
	fastUpdates801(t)
	d := newUpdateDaemon801()
	imgCfg := ocispec.ImageConfig{
		Env:        []string{"PATH=/usr/bin", "APP_VERSION=1.0"},
		Labels:     map[string]string{"org.opencontainers.image.version": "1.0"},
		WorkingDir: "/app",
		Entrypoint: []string{"/init"},
		Volumes:    map[string]struct{}{"/cache": {}},
	}
	d.addImage(oldImageID, []string{appRef801}, []string{oldDigest801}, imgCfg)
	newCfg := imgCfg
	newCfg.Env = []string{"PATH=/usr/bin", "APP_VERSION=2.0"}
	newCfg.Labels = map[string]string{"org.opencontainers.image.version": "2.0"}
	d.registry[appRef801] = d.addImage(newImageID, nil, []string{newDigest801}, newCfg)
	delete(d.images, newImageID) // only in the registry until pulled

	staticIP := netip.MustParseAddr("192.168.1.50")
	d.addContainer(containertypes.InspectResponse{
		ID: appID801, Name: "/app", Image: oldImageID, RestartCount: 0,
		State: &containertypes.State{Running: true, Status: "running"},
		Config: &containertypes.Config{
			Hostname:   appID801[:12],
			Image:      appRef801,
			Env:        []string{"PATH=/usr/bin", "APP_VERSION=1.0", "PUID=99", "TZ=Europe/London"},
			Labels:     map[string]string{"org.opencontainers.image.version": "1.0", "net.unraid.docker.managed": "dockerman"},
			WorkingDir: "/app",
			Entrypoint: []string{"/init"},
			Volumes:    map[string]struct{}{"/cache": {}},
		},
		HostConfig: &containertypes.HostConfig{
			Binds:         []string{"/mnt/user/appdata/app:/config"},
			NetworkMode:   "br0",
			RestartPolicy: containertypes.RestartPolicy{Name: "unless-stopped"},
		},
		Mounts: []containertypes.MountPoint{
			{Type: "bind", Source: "/mnt/user/appdata/app", Destination: "/config"},
			{Type: "volume", Name: strings.Repeat("ab", 32), Destination: "/cache"},
		},
		NetworkSettings: &containertypes.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"br0": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: staticIP}, Aliases: []string{appID801[:12], "app"},
				NetworkID: "n1", EndpointID: "e1", IPAddress: staticIP},
			"proxy": {Aliases: []string{"app"}, NetworkID: "n2"},
		}},
	})
	return d
}

func updateTarget801() ContainerUpdateTarget {
	return ContainerUpdateTarget{ID: appID801, Name: "app"}
}

// runUpdate801 prepares, stops and replaces like the runner does.
func runUpdate801(t *testing.T, h *ContainerHandler) ContainerUpdateOutcome {
	t.Helper()
	ctx := context.Background()
	p, out := h.NewUpdater(h.cli.(*updateDaemon801)).Prepare(ctx, updateTarget801())
	if p == nil {
		return out
	}
	if err := p.Stop(ctx, context.Background()); err != nil {
		return p.Failed(err)
	}
	return p.Replace(ctx)
}

func TestContainerUpdateReplacesTheContainerAndCleansUp(t *testing.T) {
	status := withUnraidStatusFixture801(t)
	d := appDaemon801(t)
	h := &ContainerHandler{cli: d}

	out := runUpdate801(t, h)

	if out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v, want updated", out)
	}
	if out.OldDigest != shortSHA(shaA801) || out.NewDigest != shortSHA(shaB801) {
		t.Errorf("digests = %s -> %s", out.OldDigest, out.NewDigest)
	}
	app := d.byName("app")
	if app == nil || app.inspect.Image != newImageID || !app.inspect.State.Running {
		t.Fatalf("app = %+v, want running on the new image", app)
	}
	if d.find(appID801) != nil || d.byName(rollbackName("app", appID801)) != nil {
		t.Error("the replaced container is still there")
	}
	// The replaced image stays until the next update, so this run's
	// Restore Point can be restored without the registry.
	if slices.Contains(d.removedImages, oldImageID) || out.RetainedImageID != oldImageID {
		t.Errorf("old image not retained: removed %v, outcome %+v", d.removedImages, out)
	}
	entry := readStatus458(t, status)[appRef801]
	if entry["local"] != shaB801 || entry["remote"] != shaB801 || entry["status"] != "true" {
		t.Errorf("update status = %v", entry)
	}
}

// The new container keeps everything the operator configured and takes the
// image's own defaults from the new image (Watchtower's rule), so a new
// APP_VERSION is not pinned to the old one.
func TestContainerUpdatePreservesTheOperatorConfig(t *testing.T) {
	d := appDaemon801(t)
	if out := runUpdate801(t, &ContainerHandler{cli: d}); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
	c := d.lastCreate
	if c.Name != "app" || c.Config.Image != appRef801 {
		t.Fatalf("created %q from %q", c.Name, c.Config.Image)
	}
	if !slices.Equal(c.Config.Env, []string{"PUID=99", "TZ=Europe/London"}) {
		t.Errorf("env = %v, want only the operator's variables", c.Config.Env)
	}
	if _, ok := c.Config.Labels["org.opencontainers.image.version"]; ok || c.Config.Labels["net.unraid.docker.managed"] != "dockerman" {
		t.Errorf("labels = %v", c.Config.Labels)
	}
	if c.Config.Hostname != "" || c.Config.WorkingDir != "" || c.Config.Entrypoint != nil || c.Config.Volumes != nil {
		t.Errorf("image defaults copied: %+v", c.Config)
	}
	if !slices.Equal(c.HostConfig.Binds, []string{"/mnt/user/appdata/app:/config"}) || c.HostConfig.RestartPolicy.Name != "unless-stopped" {
		t.Errorf("host config = %+v", c.HostConfig)
	}
	var anon bool
	for _, m := range c.HostConfig.Mounts {
		if m.Type == "volume" && m.Source == strings.Repeat("ab", 32) && m.Target == "/cache" {
			anon = true
		}
	}
	if !anon {
		t.Errorf("anonymous volume not carried over: %+v", c.HostConfig.Mounts)
	}
	br0 := c.NetworkingConfig.EndpointsConfig["br0"]
	if len(c.NetworkingConfig.EndpointsConfig) != 1 || br0 == nil || br0.IPAMConfig.IPv4Address.String() != "192.168.1.50" {
		t.Fatalf("primary endpoint = %+v", c.NetworkingConfig.EndpointsConfig)
	}
	if slices.Contains(br0.Aliases, appID801[:12]) || br0.NetworkID != "" || br0.EndpointID != "" {
		t.Errorf("operational endpoint data copied: %+v", br0)
	}
	if _, ok := d.connected["proxy"]; !ok {
		t.Error("second network not connected")
	}
}

func TestContainerUpdateUpToDate(t *testing.T) {
	status := withUnraidStatusFixture801(t)
	d := appDaemon801(t)
	d.registry[appRef801] = d.images[oldImageID]
	h := &ContainerHandler{cli: d}
	p, out := h.NewUpdater(h.cli.(*updateDaemon801)).Prepare(context.Background(), updateTarget801())
	if p != nil || out.Status != UpdateUpToDate {
		t.Fatalf("outcome = %+v", out)
	}
	if slices.ContainsFunc(d.calls, func(c string) bool { return strings.HasPrefix(c, "stop") }) {
		t.Fatal("an up-to-date container was stopped")
	}
	if e := readStatus458(t, status)[appRef801]; e["status"] != "true" || e["local"] != shaA801 {
		t.Errorf("status = %v", e)
	}
}

// Offline, registry and rate-limit errors skip with a warning; nothing is
// stopped.
func TestContainerUpdatePullFailureSkips(t *testing.T) {
	d := appDaemon801(t)
	d.pullErr = errors.New("toomanyrequests: You have reached your pull rate limit")
	p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if p != nil || out.Status != UpdateSkipped || !out.Warning || !strings.Contains(out.Reason, "rate limit") {
		t.Fatalf("outcome = %+v", out)
	}
	if !d.byName("app").inspect.State.Running {
		t.Fatal("container stopped")
	}
}

func TestContainerUpdateAutomaticSkips(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(d *updateDaemon801)
		want   string
	}{
		{"digest pinned", func(d *updateDaemon801) { d.find(appID801).inspect.Config.Image = oldDigest801 }, "pinned to an immutable digest"},
		{"image ID", func(d *updateDaemon801) { d.find(appID801).inspect.Config.Image = oldImageID }, "no pullable repository tag"},
		{"compose", func(d *updateDaemon801) {
			d.find(appID801).inspect.Config.Labels["com.docker.compose.project"] = "media"
		}, "Docker Compose"},
		{"local-only", func(d *updateDaemon801) { d.images[oldImageID].RepoDigests = nil }, "local-only"},
		{"dangling", func(d *updateDaemon801) { d.images[oldImageID].RepoTags = nil }, "no pullable repository tag"},
		{"not running", func(d *updateDaemon801) { d.find(appID801).inspect.State.Running = false }, "not running"},
		{"replaced", func(d *updateDaemon801) { d.find(appID801).inspect.Name = "/other" }, "replaced"},
		{"auto remove", func(d *updateDaemon801) { d.find(appID801).inspect.HostConfig.AutoRemove = true }, "removed when it stops"},
		{"network dependants", func(d *updateDaemon801) {
			d.addContainer(containertypes.InspectResponse{ID: "vpnclient", Name: "/qbit",
				State: &containertypes.State{}, Config: &containertypes.Config{Image: "x"},
				HostConfig: &containertypes.HostConfig{NetworkMode: "container:app"}})
		}, "share its network (qbit)"},
		{"leftover rollback", func(d *updateDaemon801) {
			d.addContainer(containertypes.InspectResponse{ID: "left", Name: "/" + rollbackName("app", appID801),
				State: &containertypes.State{}, Config: &containertypes.Config{Image: "x"}, HostConfig: &containertypes.HostConfig{}})
		}, "already exists"},
		{"gone", func(d *updateDaemon801) { delete(d.containers, appID801) }, "cannot inspect"},
		{"list fails", func(d *updateDaemon801) { d.listErr = errors.New("daemon busy") }, "cannot check"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := appDaemon801(t)
			tc.mutate(d)
			p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
			if p != nil || out.Status != UpdateSkipped || !strings.Contains(out.Reason, tc.want) {
				t.Fatalf("outcome = %+v, want skipped containing %q", out, tc.want)
			}
			if slices.ContainsFunc(d.calls, func(c string) bool { return strings.HasPrefix(c, "pull") || strings.HasPrefix(c, "stop") }) {
				t.Fatalf("calls = %v, want no pull or stop", d.calls)
			}
		})
	}
}

// assertRolledBack checks the original container is back under its name,
// running its old image, the broken one is gone and the old image kept.
func assertRolledBack801(t *testing.T, d *updateDaemon801, out ContainerUpdateOutcome, want string) {
	t.Helper()
	if out.Status != UpdateRolledBack || !strings.Contains(out.Error, want) {
		t.Fatalf("outcome = %+v, want rolled_back with %q", out, want)
	}
	app := d.byName("app")
	if app == nil || app.inspect.ID != appID801 || app.inspect.Image != oldImageID || !app.inspect.State.Running {
		t.Fatalf("app = %+v, want the original container running", app)
	}
	if len(d.containers) != 1 {
		t.Fatalf("containers left: %d", len(d.containers))
	}
	if _, ok := d.images[oldImageID]; !ok || slices.Contains(d.removedImages, oldImageID) {
		t.Fatal("old image removed after a rollback")
	}
}

func TestContainerUpdateRollsBackOnCreateFailure(t *testing.T) {
	status := withUnraidStatusFixture801(t)
	d := appDaemon801(t)
	d.createErr = errors.New("invalid mount config")
	out := runUpdate801(t, &ContainerHandler{cli: d})
	assertRolledBack801(t, d, out, "invalid mount config")
	if e := readStatus458(t, status)[appRef801]; e["local"] != shaA801 || e["remote"] != shaB801 || e["status"] != "false" {
		t.Errorf("status after rollback = %v", e)
	}
}

func TestContainerUpdateRollsBackOnStartFailure(t *testing.T) {
	d := appDaemon801(t)
	d.startErr = func(c *fakeContainer801) error {
		if c.inspect.Image == newImageID {
			return errors.New("port is already allocated")
		}
		return nil
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "port is already allocated")
}

func TestContainerUpdateRollsBackOnNetworkConnectFailure(t *testing.T) {
	d := appDaemon801(t)
	d.connectErr = errors.New("network proxy not found")
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "network proxy not found")
}

func TestContainerUpdateRollsBackWhenTheNewContainerExits(t *testing.T) {
	d := appDaemon801(t)
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.State.Running, c.inspect.State.Status, c.inspect.State.ExitCode = false, "exited", 1
		}
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "exit code 1")
}

func TestContainerUpdateRollsBackWhenUnhealthy(t *testing.T) {
	d := appDaemon801(t)
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.State.Health = &containertypes.Health{Status: containertypes.Unhealthy}
		}
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "unhealthy")
}

// A rollback during a shutdown says so, whatever the health check saw: Docker
// may be stopping the container as well.
func TestContainerUpdateRollbackReportsAShutdown(t *testing.T) {
	for name, exits := range map[string]bool{"health check cut short": false, "container exited": true} {
		t.Run(name, func(t *testing.T) {
			d := appDaemon801(t)
			abort, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			d.afterStart = func(c *fakeContainer801) {
				if c.inspect.Image != newImageID {
					return
				}
				if exits {
					c.inspect.State.Running, c.inspect.State.Status = false, "exited"
				}
				shutdown()
			}
			ctx := context.Background()
			p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(ctx, updateTarget801())
			if err := p.Stop(ctx, abort); err != nil {
				t.Fatal(err)
			}
			if out := p.Replace(abort); out.Status != UpdateRolledBack || !out.Interrupted {
				t.Fatalf("outcome = %+v, want an interrupted rollback", out)
			}
		})
	}
	d := appDaemon801(t)
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.State.Running, c.inspect.State.Status = false, "exited"
		}
	}
	if out := runUpdate801(t, &ContainerHandler{cli: d}); out.Status != UpdateRolledBack || out.Interrupted {
		t.Fatalf("outcome = %+v, want a rollback that is the image's fault", out)
	}
}

func TestContainerUpdateRollsBackWhenCrashLooping(t *testing.T) {
	d := appDaemon801(t)
	orig := updateObserveDefault
	updateObserveDefault = 50 * time.Millisecond
	t.Cleanup(func() { updateObserveDefault = orig })
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image != newImageID {
			return
		}
		go func() {
			time.Sleep(10 * time.Millisecond)
			d.mu.Lock()
			c.inspect.RestartCount++
			d.mu.Unlock()
		}()
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "restarted")
}

// The image kept from the previous update is removed once this update
// succeeds; one another container still uses stays (#801).
func TestContainerUpdateRemovesThePreviouslyRetainedImage(t *testing.T) {
	for _, tc := range []struct{ retained, removed string }{{"sha256:prev", "sha256:prev"}, {"sha256:inuse", ""}} {
		d := appDaemon801(t)
		d.addImage("sha256:prev", nil, nil, ocispec.ImageConfig{})
		d.addImage("sha256:inuse", nil, nil, ocispec.ImageConfig{})
		d.addContainer(containertypes.InspectResponse{ID: "sibling", Name: "/app2", Image: "sha256:inuse",
			State: &containertypes.State{Running: true}, Config: &containertypes.Config{Image: "x"},
			HostConfig: &containertypes.HostConfig{}})
		h := &ContainerHandler{cli: d}
		target := updateTarget801()
		target.RetainedImageID = tc.retained
		p, out := h.NewUpdater(d).Prepare(context.Background(), target)
		if p == nil {
			t.Fatalf("outcome = %+v", out)
		}
		if err := p.Stop(context.Background(), context.Background()); err != nil {
			t.Fatal(err)
		}
		out = p.Replace(context.Background())
		if out.Status != UpdateUpdated || out.RemovedImageID != tc.removed || out.RetainedImageID != oldImageID {
			t.Fatalf("retained %s: outcome = %+v", tc.retained, out)
		}
		if _, ok := d.images[oldImageID]; !ok {
			t.Fatal("the image just replaced was removed")
		}
	}
}

// A cancel before the stop abandons the update and leaves the container
// running untouched (#801).
func TestContainerUpdateCancelBeforeTheStopAbandons(t *testing.T) {
	d := appDaemon801(t)
	h := &ContainerHandler{cli: d}
	ctx, cancel := context.WithCancel(context.Background())
	p, out := h.NewUpdater(d).Prepare(ctx, updateTarget801())
	if p == nil {
		t.Fatalf("outcome = %+v", out)
	}
	cancel()
	if err := p.Stop(ctx, context.Background()); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("Stop after cancel = %v", err)
	}
	if out := p.Abandon(ctx, "cancelled"); out.Status != UpdateSkipped || out.ContainerDown {
		t.Fatalf("outcome = %+v", out)
	}
	if slices.ContainsFunc(d.calls, func(c string) bool { return strings.HasPrefix(c, "stop") }) {
		t.Fatal("a cancelled update stopped the container")
	}
}

// Once stopped, a cancelled run still finishes the replacement: only the
// daemon shutting down (Replace's abort) cuts it short.
func TestContainerUpdateIgnoresRunCancellationAfterTheStop(t *testing.T) {
	d := appDaemon801(t)
	h := &ContainerHandler{cli: d}
	ctx, cancel := context.WithCancel(context.Background())
	p, out := h.NewUpdater(d).Prepare(ctx, updateTarget801())
	if p == nil {
		t.Fatalf("outcome = %+v", out)
	}
	if err := p.Stop(ctx, context.Background()); err != nil {
		t.Fatal(err)
	}
	cancel()
	if out := p.Replace(context.Background()); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
	if app := d.byName("app"); app == nil || !app.inspect.State.Running {
		t.Fatal("app not running")
	}
}

// A stopped update that is abandoned (the group stopped short, a panic)
// starts the original container again.
func TestContainerUpdateAbandonRestartsTheOriginal(t *testing.T) {
	d := appDaemon801(t)
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if err := p.Stop(context.Background(), context.Background()); err != nil {
		t.Fatal(err)
	}
	out := p.Abandon(context.Background(), "the group did not stop")
	if out.Status != UpdateSkipped || !strings.Contains(out.Reason, "did not stop") {
		t.Fatalf("outcome = %+v", out)
	}
	if !d.byName("app").inspect.State.Running {
		t.Fatal("not restarted")
	}
	p.Abandon(context.Background(), "twice") // no-op
}

func TestContainerUpdateStopFailureLeavesItRunning(t *testing.T) {
	d := appDaemon801(t)
	d.stopErr = errors.New("timeout")
	out := runUpdate801(t, &ContainerHandler{cli: d})
	if out.Status != UpdateFailed || !strings.Contains(out.Error, "timeout") {
		t.Fatalf("outcome = %+v", out)
	}
	if !d.byName("app").inspect.State.Running {
		t.Fatal("container left down")
	}
}

// If even the rollback cannot rename the original back, the outcome says
// where it is.
func TestContainerUpdateRollbackFailureNamesTheContainer(t *testing.T) {
	d := appDaemon801(t)
	d.createErr = errors.New("bad config")
	d.renameErr = func(newName string) error {
		if newName == "app" {
			return errors.New("daemon error")
		}
		return nil
	}
	out := runUpdate801(t, &ContainerHandler{cli: d})
	if out.Status != UpdateFailed || !strings.Contains(out.Error, rollbackName("app", appID801)) {
		t.Fatalf("outcome = %+v", out)
	}
	if c := d.byName(rollbackName("app", appID801)); c == nil || !c.inspect.State.Running {
		t.Fatal("original not started under its rollback name")
	}
}

func TestContainerUpdateRenameFailureKeepsTheOriginal(t *testing.T) {
	d := appDaemon801(t)
	d.renameErr = func(string) error { return errors.New("rename refused") }
	out := runUpdate801(t, &ContainerHandler{cli: d})
	if out.Status != UpdateFailed || !strings.Contains(out.Error, "rename refused") {
		t.Fatalf("outcome = %+v", out)
	}
	if app := d.byName("app"); app == nil || app.inspect.ID != appID801 || !app.inspect.State.Running {
		t.Fatal("original not running")
	}
}

// A Docker client without rename/remove/connect cannot update.
func TestContainerUpdateNeedsAFullDockerClient(t *testing.T) {
	_, out := (&ContainerHandler{cli: &mockDockerClient{}}).NewUpdater(nil).Prepare(context.Background(), updateTarget801())
	if out.Status != UpdateSkipped {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestUpdateCreateConfigHostAndContainerNetwork(t *testing.T) {
	d := appDaemon801(t)
	c := d.find(appID801)
	c.inspect.HostConfig.NetworkMode = "container:vpn"
	c.inspect.Config.Hostname = "custom"
	c.inspect.NetworkSettings.Networks = nil
	if out := runUpdate801(t, &ContainerHandler{cli: d}); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
	if d.lastCreate.Config.Hostname != "" || len(d.lastCreate.NetworkingConfig.EndpointsConfig) != 0 {
		t.Fatalf("create = %+v / %+v", d.lastCreate.Config, d.lastCreate.NetworkingConfig)
	}
}

// Ports and a healthcheck from the image are left to the new image; ports
// the owner exposed or published stay (#801).
func TestContainerUpdateKeepsOnlyTheOwnersPortsAndHealthcheck(t *testing.T) {
	d := appDaemon801(t)
	hc := &dockerspec.HealthcheckConfig{Test: []string{"CMD", "true"}, Interval: time.Minute}
	for _, img := range []*imagetypes.InspectResponse{d.images[oldImageID], d.registry[appRef801]} {
		img.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}}
		img.Config.Healthcheck = hc
	}
	c := d.find(appID801)
	c.inspect.Config.ExposedPorts = network.PortSet{network.MustParsePort("80/tcp"): {}, network.MustParsePort("9000/tcp"): {}}
	c.inspect.Config.Healthcheck = &containertypes.HealthConfig{Test: []string{"CMD", "true"}, Interval: time.Minute}
	c.inspect.HostConfig.PortBindings = network.PortMap{network.MustParsePort("443/tcp"): {{HostPort: "8443"}}}

	if out := runUpdate801(t, &ContainerHandler{cli: d}); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
	got := d.lastCreate.Config
	want := network.PortSet{network.MustParsePort("9000/tcp"): {}, network.MustParsePort("443/tcp"): {}}
	if len(got.ExposedPorts) != len(want) {
		t.Fatalf("exposed ports = %v, want %v", got.ExposedPorts, want)
	}
	for p := range want {
		if _, ok := got.ExposedPorts[p]; !ok {
			t.Fatalf("exposed ports = %v, missing %v", got.ExposedPorts, p)
		}
	}
	if got.Healthcheck != nil {
		t.Fatalf("image healthcheck copied: %+v", got.Healthcheck)
	}
}

// If the original cannot be started again after a failed update, the
// outcome is a failure that says so; the original is back under its name.
func TestContainerUpdateRollbackStartFailureIsReported(t *testing.T) {
	d := appDaemon801(t)
	d.createErr = errors.New("bad config")
	d.startErr = func(c *fakeContainer801) error {
		if c.inspect.ID == appID801 {
			return errors.New("port already allocated")
		}
		return nil
	}
	out := runUpdate801(t, &ContainerHandler{cli: d})
	if out.Status != UpdateFailed || !strings.Contains(out.Error, "starting the original again failed") || !strings.Contains(out.Error, "port already allocated") {
		t.Fatalf("outcome = %+v", out)
	}
	if app := d.byName("app"); app == nil || app.inspect.ID != appID801 {
		t.Fatal("original not renamed back")
	}
}

// A tag that moves between the pull and the create is caught before the
// new container starts, and the original is restored.
func TestContainerUpdateRollsBackWhenTheTagMoves(t *testing.T) {
	d := appDaemon801(t)
	d.beforeCreate = func() { d.tags[appRef801] = oldImageID }
	out := runUpdate801(t, &ContainerHandler{cli: d})
	if out.Status != UpdateRolledBack || !strings.Contains(out.Error, "moved to another image") {
		t.Fatalf("outcome = %+v", out)
	}
}

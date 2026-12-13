package engine

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// batchDocker records the batch stop/start calls the runner's stop_all and
// Container Group paths make (#798). running lists the containers that are
// up; stopFail / startFail make a named container fail.
type batchDocker struct {
	*mockDockerClient
	running   map[string]bool
	stopFail  map[string]bool
	startFail map[string]bool
	stops     []string
	timeouts  []*int
	starts    []string
	// stopsAnyway makes a failing stop still take the container down, as
	// when the daemon finishes a stop whose HTTP call was cancelled.
	stopsAnyway bool
	// onStop runs inside ContainerStop before it returns; tests use it to
	// cancel the Backup Run mid-stop and to observe the stop's own context.
	onStop func(ctx context.Context)
	closed bool
	// own is a container's own StopTimeout (Config.StopTimeout).
	own map[string]*int
	// deadlines records how long each stop call was allowed to take.
	deadlines []time.Duration
}

func (b *batchDocker) Close() error { b.closed = true; return nil }

func (b *batchDocker) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if id == "ghost" {
		return client.ContainerInspectResult{}, errors.New("no such container")
	}
	return client.ContainerInspectResult{Container: containertypes.InspectResponse{
		ID: id, State: &containertypes.State{Running: b.running[id]},
		Config: &containertypes.Config{StopTimeout: b.own[id]},
	}}, nil
}

func (b *batchDocker) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	b.stops = append(b.stops, id)
	b.timeouts = append(b.timeouts, o.Timeout)
	if dl, ok := ctx.Deadline(); ok {
		b.deadlines = append(b.deadlines, time.Until(dl))
	}
	if b.onStop != nil {
		b.onStop(ctx)
	}
	if err := ctx.Err(); err != nil {
		b.running[id] = false // the daemon finishes the stop regardless
		return client.ContainerStopResult{}, err
	}
	if b.stopFail[id] {
		if b.stopsAnyway {
			b.running[id] = false
		}
		return client.ContainerStopResult{}, errors.New("stop refused")
	}
	b.running[id] = false
	return client.ContainerStopResult{}, nil
}

func (b *batchDocker) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	b.starts = append(b.starts, id)
	if b.startFail[id] {
		return client.ContainerStartResult{}, errors.New("start refused")
	}
	b.running[id] = true
	return client.ContainerStartResult{}, nil
}

func TestStopContainersInOrderSkipsStoppedAndContinuesPastFailures(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{},
		running:  map[string]bool{"app": true, "db": true, "vpn": true},
		stopFail: map[string]bool{"db": true},
	}
	h := &ContainerHandler{cli: m}
	res := h.StopContainersInOrder(context.Background(), []ContainerStopTarget{
		{ID: "app", Name: "app", TimeoutSeconds: 30},
		{ID: "idle", Name: "idle"}, // not running: never stopped, never restarted
		{ID: "db", Name: "db"},
		{ID: "ghost", Name: "ghost"},
		{ID: "vpn", Name: "vpn", TimeoutSeconds: 5},
	})
	if got := idsOf(res.Stopped); got != "app,vpn" {
		t.Errorf("stopped = %s, want app,vpn", got)
	}
	if len(res.Failed) != 2 || res.Failed["db"] == nil || res.Failed["ghost"] == nil {
		t.Errorf("failed = %v, want db and ghost", res.Failed)
	}
	if got := join(m.stops); got != "app,db,vpn" {
		t.Errorf("stop calls = %s", got)
	}
	if m.timeouts[0] == nil || *m.timeouts[0] != 30 || m.timeouts[1] != nil || *m.timeouts[2] != 5 {
		t.Errorf("stop timeouts not passed through: %v", m.timeouts)
	}
}

func TestStopContainersInOrderHonoursCancellation(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{}, running: map[string]bool{"a": true, "b": true}}
	h := &ContainerHandler{cli: m}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := h.StopContainersInOrder(ctx, []ContainerStopTarget{{ID: "a", Name: "a"}, {ID: "b", Name: "b"}})
	if len(res.Stopped) != 0 || len(m.stops) != 0 {
		t.Fatalf("cancelled run must not stop anything: %v", m.stops)
	}
}

func TestStartContainerUsesDetachedContext(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{}, running: map[string]bool{}, startFail: map[string]bool{"bad": true}}
	h := &ContainerHandler{cli: m}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A cancelled Backup Run must still restart what it stopped.
	if err := h.StartContainer(ctx, "ok"); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if err := h.StartContainer(ctx, "bad"); err == nil {
		t.Fatal("want start error")
	}
	if join(m.starts) != "ok,bad" {
		t.Fatalf("starts = %v", m.starts)
	}
}

func TestStopTimeoutOption(t *testing.T) {
	if StopTimeoutOption(0) != nil || StopTimeoutOption(-4) != nil {
		t.Fatal("unset timeout must defer to Docker's default")
	}
	if p := StopTimeoutOption(700); p == nil || *p != 600 {
		t.Fatalf("timeout must cap at 600, got %v", p)
	}
	if p := StopTimeoutOption(12); p == nil || *p != 12 {
		t.Fatalf("got %v", p)
	}
	for _, tc := range []struct {
		in   any
		want int
	}{{float64(20), 20}, {20, 20}, {int64(7), 7}, {"9", 0}, {nil, 0}} {
		got := containerStopOptions(map[string]any{"stop_timeout_seconds": tc.in})
		if (tc.want == 0) != (got.Timeout == nil) || (got.Timeout != nil && *got.Timeout != tc.want) {
			t.Errorf("containerStopOptions(%v) = %v, want %d", tc.in, got.Timeout, tc.want)
		}
	}
}

func idsOf(ts []ContainerStopTarget) string {
	ids := make([]string, len(ts))
	for i, t := range ts {
		ids[i] = t.ID
	}
	return join(ids)
}

func join(s []string) string { return strings.Join(s, ",") }

// A stop that errors after Docker already took the container down (daemon
// timeout, cancelled request) must still count as stopped so it is restarted.
func TestStopContainersInOrderRestartsContainersAStopErrorTookDown(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{},
		running: map[string]bool{"db": true, "app": true}, stopFail: map[string]bool{"db": true}, stopsAnyway: true}
	h := &ContainerHandler{cli: m}
	res := h.StopContainersInOrder(context.Background(), []ContainerStopTarget{{ID: "db", Name: "db"}, {ID: "app", Name: "app"}})
	if got := idsOf(res.Stopped); got != "db,app" {
		t.Fatalf("stopped = %s, want db,app", got)
	}
	if res.Failed["db"] == nil {
		t.Fatal("the stop error must still be reported")
	}
}

// An operator cancel during a slow graceful stop must not abort that stop
// half way; the next container is not stopped.
func TestStopContainersInOrderStopIsDetachedFromCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &batchDocker{mockDockerClient: &mockDockerClient{}, running: map[string]bool{"db": true, "app": true}}
	m.onStop = func(context.Context) { cancel() }
	h := &ContainerHandler{cli: m}
	res := h.StopContainersInOrder(ctx, []ContainerStopTarget{{ID: "db", Name: "db"}, {ID: "app", Name: "app"}})
	if got := idsOf(res.Stopped); got != "db" || len(res.Failed) != 0 {
		t.Fatalf("stopped=%s failed=%v; want db stopped cleanly and app untouched", got, res.Failed)
	}
	if join(m.stops) != "db" {
		t.Fatalf("stops = %v", m.stops)
	}
}

func TestStopForBackupRestartsAContainerAFailedStopTookDown(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{},
		running: map[string]bool{"db": true}, stopFail: map[string]bool{"db": true}, stopsAnyway: true}
	h := &ContainerHandler{cli: m}
	err := h.stopForBackup(context.Background(), "db", "db", map[string]any{"stop_timeout_seconds": 30})
	if err == nil || !strings.Contains(err.Error(), "stopping container db") {
		t.Fatalf("err = %v", err)
	}
	if join(m.starts) != "db" || !m.running["db"] {
		t.Fatalf("container left down: starts=%v", m.starts)
	}
}

func TestStopForBackupLeavesARunningContainerAlone(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{}, running: map[string]bool{"db": true}, stopFail: map[string]bool{"db": true}}
	h := &ContainerHandler{cli: m}
	if err := h.stopForBackup(context.Background(), "db", "db", nil); err == nil {
		t.Fatal("want stop error")
	}
	if len(m.starts) != 0 {
		t.Fatalf("a container still running must not be started again: %v", m.starts)
	}
}

func TestStopForBackupIsDetachedFromCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &batchDocker{mockDockerClient: &mockDockerClient{}, running: map[string]bool{"db": true}}
	m.onStop = func(context.Context) { cancel() }
	h := &ContainerHandler{cli: m}
	if err := h.stopForBackup(ctx, "db", "db", nil); err != nil {
		t.Fatalf("a cancel mid-stop must let the stop finish: %v", err)
	}
}

func TestContainerHandlerCloseClosesClient(t *testing.T) {
	m := &batchDocker{mockDockerClient: &mockDockerClient{}}
	if err := (&ContainerHandler{cli: m}).Close(); err != nil || !m.closed {
		t.Fatalf("Close: err=%v closed=%v", err, m.closed)
	}
	if err := (&ContainerHandler{cli: &mockDockerClient{}}).Close(); err != nil {
		t.Fatalf("a client without Close must be a no-op: %v", err)
	}
}

// The web editor clamps stop timeouts with MAX_STOP_TIMEOUT_SECONDS; it must
// stay equal to the cap the engine applies.
func TestMaxStopTimeoutMatchesWebConstant(t *testing.T) {
	src, err := os.ReadFile("../../web/src/lib/jobForm.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`export const MAX_STOP_TIMEOUT_SECONDS = (\d+)`).FindSubmatch(src)
	if m == nil {
		t.Fatal("MAX_STOP_TIMEOUT_SECONDS not found in web/src/lib/jobForm.js")
	}
	if got := string(m[1]); got != strconv.Itoa(MaxStopTimeoutSeconds) {
		t.Fatalf("web MAX_STOP_TIMEOUT_SECONDS = %s, engine.MaxStopTimeoutSeconds = %d", got, MaxStopTimeoutSeconds)
	}
}

// With no Vault timeout Docker waits for the container's own StopTimeout, so
// the stop call must be allowed that long; an unlimited or oversized own
// timeout is capped explicitly, so the stop always ends.
func TestStopsFollowTheContainersOwnStopTimeout(t *testing.T) {
	own120, unlimited := 120, -1
	for name, stop := range map[string]func(h *ContainerHandler) error{
		"batch": func(h *ContainerHandler) error {
			res := h.StopContainersInOrder(context.Background(), []ContainerStopTarget{{ID: "slow", Name: "slow"}, {ID: "forever", Name: "forever"}})
			return errors.Join(res.Failed["slow"], res.Failed["forever"])
		},
		"one_by_one": func(h *ContainerHandler) error {
			return errors.Join(h.stopForBackup(context.Background(), "slow", "slow", nil), h.stopForBackup(context.Background(), "forever", "forever", nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := &batchDocker{mockDockerClient: &mockDockerClient{}, running: map[string]bool{"slow": true, "forever": true},
				own: map[string]*int{"slow": &own120, "forever": &unlimited}}
			if err := stop(&ContainerHandler{cli: m}); err != nil {
				t.Fatal(err)
			}
			if len(m.deadlines) != 2 || m.deadlines[0] < 120*time.Second || m.deadlines[1] < MaxStopTimeoutSeconds*time.Second {
				t.Fatalf("stop bounds = %v, want at least 120s and %ds", m.deadlines, MaxStopTimeoutSeconds)
			}
			if m.timeouts[1] == nil || *m.timeouts[1] != MaxStopTimeoutSeconds {
				t.Fatalf("unlimited own timeout sent as %v, want the %ds cap", m.timeouts[1], MaxStopTimeoutSeconds)
			}
		})
	}
}

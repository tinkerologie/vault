package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// networkDaemon is a Docker that has the built-in networks and "present", and
// accepts a restore of "app".
func networkDaemon(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/v1.") {
			_, rest, _ := strings.Cut(p[1:], "/")
			p = "/" + rest
		}
		switch p {
		case "/_ping":
			w.Header().Set("API-Version", "1.53")
			w.Header().Set("OSType", "linux")
		case "/networks":
			_, _ = io.WriteString(w, `[{"Name":"bridge","Id":"b"},{"Name":"host","Id":"h"},{"Name":"none","Id":"n"},{"Name":"present","Id":"p"}]`)
		case "/containers/json":
			_, _ = io.WriteString(w, `[{"Id":"aaaaaaaaaaaabbbb","Names":["/vpn"]},{"Id":"ccccccccccccdddd","Names":["/app"]}]`)
		case "/images/load":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{"stream":"Loaded image: fixture/app:backup"}`)
		case "/containers/create":
			_, _ = io.WriteString(w, `{"Id":"restored-app"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
}

func networkConfig(mode string, networks ...string) string {
	endpoints := map[string]any{}
	for _, n := range networks {
		endpoints[n] = map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{
		"Name": "/app", "Config": map[string]any{"Image": "fixture/app:backup"},
		"HostConfig":      map[string]any{"NetworkMode": mode},
		"NetworkSettings": map[string]any{"Networks": endpoints},
	})
	return string(b)
}

func classicPoint(t *testing.T, fx *ctrcovRunnerFixture, config string) db.RestorePoint {
	t.Helper()
	return fx.point(t, "full", "", 0, map[string][]byte{"config.json": []byte(config), "image.tar": []byte("fixture image")}).Point
}

func networksCheck(t *testing.T, fx *ctrcovRunnerFixture, rp db.RestorePoint, items ...string) PreflightCheck {
	t.Helper()
	res := fx.r.PreflightRestore(t.Context(), fx.job, rp, PreflightRestoreOptions{Items: items})
	c := checkByID(res, "networks")
	if c.Status == "fail" {
		t.Errorf("a missing network must never block: %+v", c)
	}
	return c
}

func TestPreflightReportsMissingNetworks(t *testing.T) {
	networkDaemon(t)
	for _, tc := range []struct {
		name, config, status string
		want                 []string
	}{
		{"missing", networkConfig("media", "media"), "warn", []string{"app", `"media"`}},
		{"second network missing", networkConfig("present", "present", "extra"), "warn", []string{`"extra"`}},
		{"present", networkConfig("present", "present"), "ok", nil},
		{"bridge", networkConfig("bridge", "bridge"), "ok", nil},
		{"default", networkConfig("default", "bridge"), "ok", nil},
		{"host", networkConfig("host", "host"), "ok", nil},
		{"none", networkConfig("none", "none"), "ok", nil},
		{"container by name", networkConfig("container:vpn"), "ok", nil},
		{"container by ID", networkConfig("container:aaaaaaaaaaaabbbb"), "ok", nil},
		{"missing container", networkConfig("container:gone"), "warn", []string{"app", `"gone"`}},
		{"container restored with it gets a new ID", networkConfig("container:cccccccccccc"), "warn", []string{"by its ID", `"app"`}},
		{"container restored with it", networkConfig("container:app"), "ok", nil},
		{"unreadable settings", "not json", "skip", []string{"app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newCtrcovRunnerFixture(t)
			c := networksCheck(t, fx, classicPoint(t, fx, tc.config), "app")
			if c.Status != tc.status {
				t.Fatalf("check = %+v, want %s", c, tc.status)
			}
			for _, w := range tc.want {
				if !strings.Contains(c.Detail, w) {
					t.Errorf("detail %q does not name %s", c.Detail, w)
				}
			}
		})
	}

	t.Run("whole Restore Point", func(t *testing.T) {
		fx := newCtrcovRunnerFixture(t)
		if c := networksCheck(t, fx, classicPoint(t, fx, networkConfig("media", "media"))); c.Status != "warn" {
			t.Fatalf("check = %+v", c)
		}
	})
	t.Run("settings from an earlier chain step", func(t *testing.T) {
		fx := newCtrcovRunnerFixture(t)
		base := classicPoint(t, fx, networkConfig("media", "media"))
		step := fx.point(t, "inc", "", base.ID, nil).Point
		step.BackupType = "incremental"
		if err := os.RemoveAll(filepath.Join(fx.root, step.StoragePath, "app")); err != nil {
			t.Fatal(err)
		}
		if c := networksCheck(t, fx, step, "app"); c.Status != "warn" || !strings.Contains(c.Detail, `"media"`) {
			t.Fatalf("check = %+v", c)
		}
	})
	t.Run("deduplicated", func(t *testing.T) {
		fx := newCtrcovRunnerFixture(t)
		fx.r.serverKey = make([]byte, 32)
		step, _ := fx.dedupPoint(t, fx.r.serverKey, func(repo *dedup.Repo) dedup.Manifest {
			return dedup.Manifest{Files: map[string]dedup.ManifestEntry{engine.ContainerInspectKey: ctrcovPut(t, repo, []byte(networkConfig("media", "media")))}}
		})
		if c := networksCheck(t, fx, step.Point, "app"); c.Status != "warn" || !strings.Contains(c.Detail, `"media"`) {
			t.Fatalf("check = %+v", c)
		}
		fx.r.serverKey = []byte(strings.Repeat("x", 32))
		if c := networksCheck(t, fx, step.Point, "app"); c.Status != "skip" {
			t.Fatalf("locked repository: %+v", c)
		}
	})
	t.Run("no container selected", func(t *testing.T) {
		fx := newCtrcovRunnerFixture(t)
		rp := classicPoint(t, fx, networkConfig("media", "media"))
		res := fx.r.PreflightRestore(t.Context(), fx.job, rp, PreflightRestoreOptions{Items: []string{"docs"}, ItemTypes: map[string]string{"docs": "folder"}})
		if c := checkByID(res, "networks"); c.ID != "" {
			t.Fatalf("check = %+v, want none", c)
		}
	})
	t.Run("Docker cannot be asked", func(t *testing.T) {
		orig := readDockerNetworks
		t.Cleanup(func() { readDockerNetworks = orig })
		readDockerNetworks = func(context.Context) (engine.DockerNetworks, error) {
			return engine.DockerNetworks{}, errors.New("dial /var/run/docker.sock")
		}
		fx := newCtrcovRunnerFixture(t)
		c := networksCheck(t, fx, classicPoint(t, fx, networkConfig("media", "media")), "app")
		if c.Status != "skip" || strings.Contains(c.Detail, "media") || strings.Contains(c.Detail, "docker.sock") {
			t.Fatalf("check = %+v", c)
		}
	})
	t.Run("one missing, one unreadable", func(t *testing.T) {
		fx := newCtrcovRunnerFixture(t)
		rp := classicPoint(t, fx, networkConfig("media", "media"))
		res := fx.r.PreflightRestore(t.Context(), fx.job, rp, PreflightRestoreOptions{
			Items: []string{"app", "other"}, ItemTypes: map[string]string{"other": "container"}})
		if c := checkByID(res, "networks"); c.Status != "warn" || !strings.Contains(c.Detail, `"media"`) || !strings.Contains(c.Detail, "other") {
			t.Fatalf("check = %+v", c)
		}
	})
}

// Storage that does not answer ends the check instead of the request.
func TestSavedNetworkNeedsGivesUpOnSlowStorage(t *testing.T) {
	orig := networkReadBudget
	t.Cleanup(func() { networkReadBudget = orig })
	networkReadBudget = 20 * time.Millisecond
	fx := newCtrcovRunnerFixture(t)
	rp := classicPoint(t, fx, networkConfig("media", "media"))
	release, closed := make(chan struct{}), make(chan struct{})
	adapter := &closeSpy{Adapter: &cancelOnListAdapter{Adapter: b458LocalAdapter(t, fx.root), onList: func(string) { <-release }}, closed: closed}
	needs, unread := savedNetworkNeeds(t.Context(), savedContainers{
		needs: func(ctx context.Context, name string) (engine.ContainerNetworkNeeds, error) {
			return fx.r.savedContainerNeeds(ctx, adapter, nil, rp, name, "")
		},
		close: func() { storage.CloseAdapter(adapter) },
	}, []string{"app"})
	if len(needs) != 0 || len(unread) != 1 || unread[0] != "app" {
		t.Fatalf("needs = %v, unread = %v", needs, unread)
	}
	// A read that is still running keeps the adapter: closing it would let an
	// NFS read mount the share again, with nobody left to unmount it.
	select {
	case <-closed:
		t.Fatal("the adapter was closed under a running read")
	default:
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the adapter was never closed")
	}
}

type closeSpy struct {
	storage.Adapter
	closed chan struct{}
}

func (a *closeSpy) Close() error {
	close(a.closed)
	return nil
}

// The restore itself succeeds, and History names the network.
func TestRestoreRunRecordsMissingNetwork(t *testing.T) {
	networkDaemon(t)
	fx := newCtrcovRunnerFixture(t)
	rp := classicPoint(t, fx, networkConfig("media", "media"))
	fx.r.RunRestore(rp, []RestoreTarget{{Name: "app", Type: "container"}}, "", "")

	runs, err := fx.d.GetJobRuns(fx.job.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var run db.JobRun
	for _, candidate := range runs {
		if candidate.RunType == "restore" {
			run = candidate
		}
	}
	var items []struct {
		Status   string   `json:"status"`
		Error    string   `json:"error"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(run.Log), &items); err != nil {
		t.Fatalf("run %+v: %v", run, err)
	}
	if run.Status != "completed" || len(items) != 1 || items[0].Status != "ok" ||
		len(items[0].Warnings) != 1 || !strings.Contains(items[0].Warnings[0], `"media"`) {
		t.Fatalf("status %q, items %+v", run.Status, items)
	}
	entries, err := fx.d.ListActivityLogs(50, "restore", 0)
	if err != nil {
		t.Fatal(err)
	}
	var warned bool
	for _, e := range entries {
		warned = warned || e.Level == "warn" && strings.Contains(e.Details, "media")
	}
	if !warned {
		t.Errorf("no activity entry names the network: %+v", entries)
	}
}

// A restore only reads, so its pre-flight must not need write access (#1005).
func TestPreflightRestoreOnlyReadsTheDestination(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	networkDaemon(t)
	rp := classicPoint(t, fx, networkConfig("bridge", "bridge"))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(fx.root, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fx.root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(fx.root, 0o755) })

	res := fx.r.PreflightRestore(t.Context(), fx.job, rp, PreflightRestoreOptions{Items: []string{"app"}})
	for _, id := range []string{"reachable", "present"} {
		if c := checkByID(res, id); c.Status != "ok" {
			t.Errorf("%s = %+v, want ok", id, c)
		}
	}
	if checkByID(res, "space").ID == "" {
		t.Error("the later checks did not run")
	}
	// A created and removed probe file would change the folder's time.
	if info, err := os.Stat(fx.root); err != nil || !info.ModTime().Equal(past) {
		t.Errorf("the pre-flight wrote to the destination: %v, %v", info.ModTime(), err)
	}
	if os.Geteuid() != 0 {
		adapter, err := storage.NewAdapter(fx.dest.Type, fx.dest.Config)
		if err != nil {
			t.Fatal(err)
		}
		if err := adapter.TestConnection(); err == nil {
			t.Error("Test connection must still need write access")
		}
	}

	if err := os.Chmod(fx.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(fx.root); err != nil {
		t.Fatal(err)
	}
	res = fx.r.PreflightRestore(t.Context(), fx.job, rp, PreflightRestoreOptions{Items: []string{"app"}})
	if c := checkByID(res, "reachable"); c.Status != "fail" || !strings.Contains(c.Detail, "cannot read the storage") {
		t.Errorf("missing destination: %+v", c)
	}
}

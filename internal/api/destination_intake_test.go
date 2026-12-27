package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/scheduler"
)

// REST and MCP share one Destination Intake, so either way a saved change
// schedules one configuration flush and sends one change broadcast, and a
// refused one does neither (#1072, #1073).
func TestDestinationChangesFlushAndBroadcastFromRESTAndMCP(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0"})
	var flushes atomic.Int64
	// The daemon sets its hook after the routes are built.
	srv.SetConfigChangeHook(func() { flushes.Add(1) })
	ts := httptest.NewServer(srv.router)
	t.Cleanup(ts.Close)
	wsServer := httptest.NewServer(http.HandlerFunc(srv.hub.HandleWS))
	t.Cleanup(wsServer.Close)
	go srv.hub.Run()
	t.Cleanup(srv.hub.Stop)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/v1/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	rest := func(method, path string, body map[string]any) bool {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+"/api/v1/storage"+path, strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode < 300
	}
	tool := func(name string, args map[string]any) bool {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return !res.IsError
	}
	config := func() string {
		raw, _ := json.Marshal(map[string]string{"path": t.TempDir()})
		return string(raw)
	}
	remap := func(updates ...map[string]any) bool {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"updates": updates})
		resp, err := http.Post(ts.URL+"/api/v1/recovery/path-remap", "application/json", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Results []struct{ Applied bool } }
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Results) != len(updates) {
			t.Fatalf("path-remap results = %+v (err %v)", out, err)
		}
		return out.Results[0].Applied
	}

	hold := func(id int64, change func() bool) bool {
		release := maintlock.HoldDestination(srv.db, id)
		defer release()
		return change()
	}

	steps := []struct {
		name  string
		saved bool
		run   func() bool
	}{
		{"REST create", true, func() bool {
			return rest(http.MethodPost, "", map[string]any{"name": "rest", "type": "local", "config": config()})
		}},
		{"REST update", true, func() bool { return rest(http.MethodPut, "/1", map[string]any{"name": "rest-2"}) }},
		{"refused REST update", false, func() bool { return rest(http.MethodPut, "/1", map[string]any{"name": " "}) }},
		{"MCP create", true, func() bool {
			return tool("create_storage", map[string]any{"name": "mcp", "type": "local", "config": config()})
		}},
		{"MCP update", true, func() bool { return tool("update_storage", map[string]any{"id": 2, "name": "mcp-2"}) }},
		{"refused MCP create", false, func() bool {
			return tool("create_storage", map[string]any{"name": "bad", "type": "local", "config": `{"path":"/"}`})
		}},
		{"refused MCP update", false, func() bool { return tool("update_storage", map[string]any{"id": 2, "config": `{"path":"/"}`}) }},
		{"path remap", true, func() bool {
			return remap(map[string]any{"kind": "storage", "id": 1, "new_path": t.TempDir()})
		}},
		{"refused path remap", false, func() bool {
			return remap(map[string]any{"kind": "storage", "id": 1, "new_path": "/"})
		}},
		{"refused REST delete", false, func() bool { return hold(1, func() bool { return rest(http.MethodDelete, "/1", nil) }) }},
		{"refused MCP delete", false, func() bool {
			return hold(2, func() bool { return tool("delete_storage", map[string]any{"id": 2}) })
		}},
		{"REST delete", true, func() bool { return rest(http.MethodDelete, "/1", nil) }},
		{"MCP delete", true, func() bool { return tool("delete_storage", map[string]any{"id": 2}) }},
	}
	for n, step := range steps {
		flushes.Store(0)
		if got := step.run(); got != step.saved {
			t.Fatalf("%s: saved = %v, want %v", step.name, got, step.saved)
		}
		want := int64(0)
		if step.saved {
			want = 1
		}
		if got := flushes.Load(); got != want {
			t.Errorf("%s: configuration flushes = %d, want %d", step.name, got, want)
		}
		// Everything the step broadcast arrives before this marker.
		marker := fmt.Sprintf("step-%d", n)
		srv.runner.Broadcast(map[string]any{"type": marker})
		broadcasts := int64(0)
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("%s: read broadcast: %v", step.name, err)
			}
			var event struct{ Type, Entity string }
			if err := json.Unmarshal(data, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type == marker {
				break
			}
			if event.Type == "config_changed" && event.Entity == "storage" {
				broadcasts++
			}
		}
		if broadcasts != want {
			t.Errorf("%s: change broadcasts = %d, want %d", step.name, broadcasts, want)
		}
	}
}

// A Replication Source deleted through MCP stops being scheduled at once, and
// the change is flushed and broadcast, as after a REST delete (#1073).
func TestReplicationSourceDeleteEffectsFromRESTAndMCP(t *testing.T) {
	for _, via := range []string{"REST", "MCP"} {
		t.Run(via, func(t *testing.T) {
			d := testDB(t)
			srv := NewServer(d, ServerConfig{Addr: ":0"})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			id, err := d.CreateReplicationSource(db.ReplicationSource{
				Name: "peer", Type: "remote_vault", URL: "http://fixture.invalid", Config: "{}", Schedule: "@every 1s", Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			var flushes atomic.Int64
			srv.SetConfigChangeHook(func() { flushes.Add(1) })
			// The real scheduler, so the test sees whether the schedule is gone.
			fired := make(chan struct{}, 100)
			sched := scheduler.New(d, func(int64) {})
			sched.SetReplicationRunner(func(int64) { fired <- struct{}{} })
			if err := sched.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sched.Stop)
			srv.SetScheduleReloader(sched.Reload)
			ts := httptest.NewServer(srv.router)
			t.Cleanup(ts.Close)
			wsServer := httptest.NewServer(http.HandlerFunc(srv.hub.HandleWS))
			t.Cleanup(wsServer.Close)
			go srv.hub.Run()
			t.Cleanup(srv.hub.Stop)
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.CloseNow() })
			select {
			case <-fired:
			case <-ctx.Done():
				t.Fatal("premise: the schedule never fired")
			}

			if via == "REST" {
				req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/api/v1/replication/%d", ts.URL, id), nil)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("status = %d, want 204", resp.StatusCode)
				}
			} else {
				session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
					Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/v1/mcp"}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = session.Close() })
				res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "delete_replication", Arguments: map[string]any{"id": id}})
				if err != nil || res.IsError {
					t.Fatalf("delete_replication = %+v (err %v)", res, err)
				}
			}

			if got := flushes.Load(); got != 1 {
				t.Errorf("configuration flushes = %d, want 1", got)
			}
			srv.runner.Broadcast(map[string]any{"type": "marker"})
			var events []string
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var event struct{ Type, Entity string }
				if err := json.Unmarshal(data, &event); err != nil {
					t.Fatal(err)
				}
				if event.Type == "marker" {
					break
				}
				events = append(events, event.Type+":"+event.Entity)
			}
			if want := []string{"config_changed:replication", "anomaly.bulk_resolved:"}; !slices.Equal(events, want) {
				t.Errorf("broadcasts = %v, want %v", events, want)
			}
			// A firing that was already due may still arrive; none may follow
			// it for longer than the schedule's period.
			for len(fired) > 0 {
				<-fired
			}
			select {
			case <-fired:
				t.Error("the deleted source is still scheduled")
			case <-time.After(1500 * time.Millisecond):
			}
		})
	}
}

// A forced delete disables the Jobs on the Destination, and the scheduler drops
// them at once (#1081).
func TestForcedDestinationDeleteUnschedulesItsJobs(t *testing.T) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{Addr: ":0"})
	var jobs, dests [2]int64
	for i := range jobs {
		var err error
		if dests[i], err = d.CreateStorageDestination(db.StorageDestination{
			Name: fmt.Sprintf("nas-%d", i), Type: "local", Config: fmt.Sprintf(`{"path":%q}`, t.TempDir()),
		}); err != nil {
			t.Fatal(err)
		}
		if jobs[i], err = d.CreateJob(db.Job{Name: fmt.Sprintf("daily-%d", i), StorageDestID: dests[i], Enabled: true, Schedule: "0 3 * * *"}); err != nil {
			t.Fatal(err)
		}
	}
	sched := scheduler.New(d, func(int64) {})
	if err := sched.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sched.Stop)
	srv.SetScheduleReloader(sched.Reload)
	if _, ok := sched.NextRun(jobs[0]); !ok {
		t.Fatal("premise: the Job is not scheduled")
	}

	ts := httptest.NewServer(srv.router)
	t.Cleanup(ts.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, fmt.Sprintf("%s/api/v1/storage/%d?force=true", ts.URL, dests[0]), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	if next, ok := sched.NextRun(jobs[0]); ok {
		t.Errorf("the disabled Job still runs at %s", next)
	}
	if _, ok := sched.NextRun(jobs[1]); !ok {
		t.Error("the Job on another Destination is no longer scheduled")
	}
}

// While REST deletes a Destination with its backup files, neither REST nor MCP
// lets a Job start to use it, so the delete cannot be refused after the files
// are gone (#1071).
func TestJobsAreRefusedOnADestinationBeingEmptied(t *testing.T) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{Addr: ":0", ServerKey: make([]byte, 32)})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ts := httptest.NewServer(srv.router)
	t.Cleanup(ts.Close)

	// The cleanup lists the storage first, and waits here for an answer.
	cleaning, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(cleaning) })
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(dav.Close)
	id, err := d.CreateStorageDestination(db.StorageDestination{Name: "going", Type: "webdav", Config: fmt.Sprintf(`{"url":%q}`, dav.URL)})
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body string) (int, string) {
		req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	deleted := make(chan string, 1)
	go func() {
		status, body := send(http.MethodDelete, fmt.Sprintf("/api/v1/storage/%d?deleteFiles=true", id), "")
		deleted <- fmt.Sprintf("%d %s", status, body)
	}()
	select {
	case <-cleaning:
	case got := <-deleted:
		t.Fatalf("premise: the delete finished without looking at the storage: %s", got)
	case <-ctx.Done():
		t.Fatal("premise: the cleanup never started")
	}

	const reason = "is being deleted together with its backup files"
	if status, body := send(http.MethodPost, "/api/v1/jobs", fmt.Sprintf(`{"name":"rest","backup_type_chain":"full","storage_dest_id":%d}`, id)); status != http.StatusConflict || !strings.Contains(body, reason) {
		t.Errorf("REST = %d %s, want 409 with the reason", status, body)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/v1/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "create_job", Arguments: map[string]any{"name": "mcp", "schedule": "", "items": []any{}, "storage_dest_id": id}})
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := json.Marshal(res.Content); !res.IsError || !strings.Contains(string(text), reason) {
		t.Errorf("MCP create_job = %s (error %v), want a refusal with the reason", text, res.IsError)
	}
	close(release)
	if got := <-deleted; !strings.HasPrefix(got, "2") {
		t.Errorf("delete = %s, want it done", got)
	}
}

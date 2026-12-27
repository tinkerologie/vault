package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// REST and MCP share one Destination Intake, so either way a saved change
// schedules one configuration flush and sends one change broadcast, and a
// refused one does neither (#1072).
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

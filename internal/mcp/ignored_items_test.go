package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/tinkerologie/vault/internal/api/handlers"
)

func TestMCPHealthSummaryIgnoredKeysParity(t *testing.T) {
	session, d := setupTest(t)

	// Empty state: both MCP and REST emit [] (not null).
	emptyMCP := healthSummaryOverMCP(t, func() string {
		return callTool(t, session, context.Background(), "get_health_summary", map[string]any{})
	})
	if got, ok := emptyMCP["ignored_keys"].([]any); !ok || len(got) != 0 {
		t.Fatalf("empty MCP ignored_keys = %#v, want []", emptyMCP["ignored_keys"])
	}

	// Add ignored items out of order.
	for _, pair := range [][2]string{
		{"vm", "test-ubuntu"},
		{"container", "gluetun"},
		{"container", "bazarr"},
	} {
		if _, _, err := d.AddIgnoredItem(pair[0], pair[1]); err != nil {
			t.Fatalf("AddIgnoredItem %v: %v", pair, err)
		}
	}

	overMCP := healthSummaryOverMCP(t, func() string {
		return callTool(t, session, context.Background(), "get_health_summary", map[string]any{})
	})
	w := httptest.NewRecorder()
	handlers.NewHealthHandler(d).Summary(w, httptest.NewRequest(http.MethodGet, "/api/v1/health/summary", nil))
	var overREST map[string]any
	if err := json.NewDecoder(w.Body).Decode(&overREST); err != nil {
		t.Fatalf("decode REST summary: %v", err)
	}

	want := []any{"container:bazarr", "container:gluetun", "vm:test-ubuntu"}
	if !reflect.DeepEqual(overMCP["ignored_keys"], want) {
		t.Fatalf("MCP ignored_keys = %#v, want %#v", overMCP["ignored_keys"], want)
	}
	if !reflect.DeepEqual(overREST["ignored_keys"], want) {
		t.Fatalf("REST ignored_keys = %#v, want %#v", overREST["ignored_keys"], want)
	}
}

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The batch run-log route (#915) is registered beside /runs/{runId}/logs,
// and chi must route "logs" to it rather than read it as a run id.
func TestRunLogBatchRouteIsWired(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0"})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runs/logs?ids=424242&tail=true&limit=1000", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Host = "127.0.0.1:24085"
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"remaining_ids":[],"runs":{}}` {
		t.Fatalf("GET /runs/logs = %d %s, want 200 {\"remaining_ids\":[],\"runs\":{}}", w.Code, w.Body.String())
	}
}

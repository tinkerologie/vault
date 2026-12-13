package api

import (
	"net/http"
	"strings"
	"testing"
)

// PUT /jobs/{id}/drill-schedule (#855): a replica and an Assistant Key are
// refused; the host itself reaches it.
func TestDrillScheduleRouteGuards(t *testing.T) {
	const path = "/api/v1/jobs/1/drill-schedule"
	replica := NewServer(testDB(t), ServerConfig{Addr: ":0", ReadOnly: true})
	if w := serve(replica, boundaryRequest(http.MethodPut, path, loopbackPeer, daemonHost, nil)); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read-only replica") {
		t.Errorf("replica PUT = %d %s", w.Code, w.Body)
	}
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0"})
	key := issueAssistantKey(t, srv, "drills").Key
	if w := serve(srv, boundaryRequest(http.MethodPut, path, loopbackPeer, daemonHost, map[string]string{"X-API-Key": key})); w.Code != http.StatusForbidden {
		t.Errorf("Assistant Key PUT = %d", w.Code)
	}
	if w := serve(srv, boundaryRequest(http.MethodPut, path, loopbackPeer, daemonHost, nil)); w.Code != http.StatusBadRequest {
		t.Errorf("local PUT without a body = %d %s", w.Code, w.Body)
	}
}

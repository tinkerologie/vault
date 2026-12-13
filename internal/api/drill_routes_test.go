package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// Restore Drill routes (#793): a replica refuses to start or cancel a drill
// but still reads history, and an Assistant Key is refused on every route.
func TestDrillRoutesGuards(t *testing.T) {
	writes := []string{"/api/v1/jobs/1/drills", "/api/v1/jobs/1/restore-points/1/drills", "/api/v1/jobs/1/drills/1/cancel"}
	reads := []string{"/api/v1/recovery/drills", "/api/v1/jobs/1/drills", "/api/v1/jobs/1/drills/1"}

	replica := NewServer(testDB(t), ServerConfig{Addr: ":0", ReadOnly: true})
	for _, p := range writes {
		w := serve(replica, boundaryRequest(http.MethodPost, p, loopbackPeer, daemonHost, nil))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read-only replica") {
			t.Errorf("replica POST %s = %d %s", p, w.Code, w.Body)
		}
	}
	if w := serve(replica, boundaryRequest(http.MethodGet, "/api/v1/recovery/drills", loopbackPeer, daemonHost, nil)); w.Code != http.StatusOK {
		t.Errorf("replica GET drills = %d %s", w.Code, w.Body)
	}

	database := testDB(t)
	srv := NewServer(database, ServerConfig{Addr: ":0"})
	if srv.Drills() == nil {
		t.Fatal("the server has no drill service")
	}
	key := issueAssistantKey(t, srv, "drills").Key
	for _, p := range append(writes, reads...) {
		method := http.MethodGet
		for _, wp := range writes {
			if wp == p {
				method = http.MethodPost
			}
		}
		w := serve(srv, boundaryRequest(method, p, loopbackPeer, daemonHost, map[string]string{"X-API-Key": key}))
		if w.Code != http.StatusForbidden {
			t.Errorf("Assistant Key %s %s = %d", method, p, w.Code)
		}
	}
	// The host itself reaches the routes.
	if _, err := database.CreateJob(db.Job{Name: "j", BackupTypeChain: "full"}); err != nil {
		t.Fatal(err)
	}
	if w := serve(srv, boundaryRequest(http.MethodGet, "/api/v1/jobs/1/drills", loopbackPeer, daemonHost, nil)); w.Code != http.StatusOK {
		t.Errorf("local GET history = %d %s", w.Code, w.Body)
	}
	if w := serve(srv, boundaryRequest(http.MethodPost, "/api/v1/jobs/1/drills", loopbackPeer, daemonHost, nil)); w.Code != http.StatusNotFound {
		t.Errorf("local POST with no Restore Point = %d %s", w.Code, w.Body)
	}
}

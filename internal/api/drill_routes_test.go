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

// Drill Target routes (#856): a replica refuses both changes, and an
// Assistant Key is refused.
func TestDrillTargetRoutesGuards(t *testing.T) {
	replica := NewServer(testDB(t), ServerConfig{Addr: ":0", ReadOnly: true})
	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/recovery/drill-targets"}, {http.MethodDelete, "/api/v1/recovery/drill-targets/1"},
	} {
		w := serve(replica, boundaryRequest(req.method, req.path, loopbackPeer, daemonHost, nil))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read-only replica") {
			t.Errorf("replica %s %s = %d %s", req.method, req.path, w.Code, w.Body)
		}
	}
	// A replica lists no candidates: it never designates a target.
	if w := serve(replica, boundaryRequest(http.MethodGet, "/api/v1/recovery/drill-targets/candidates", loopbackPeer, daemonHost, nil)); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"available":false`) {
		t.Errorf("replica candidates = %d %s", w.Code, w.Body)
	}
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0"})
	key := issueAssistantKey(t, srv, "targets").Key
	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/recovery/drill-targets"}, {http.MethodDelete, "/api/v1/recovery/drill-targets/1"},
		{http.MethodGet, "/api/v1/recovery/drill-targets/candidates"},
	} {
		if w := serve(srv, boundaryRequest(req.method, req.path, loopbackPeer, daemonHost, map[string]string{"X-API-Key": key})); w.Code != http.StatusForbidden {
			t.Errorf("Assistant Key %s %s = %d", req.method, req.path, w.Code)
		}
	}
	// The host reaches them: an unconfirmed request is refused on its merits.
	if w := serve(srv, boundaryRequest(http.MethodDelete, "/api/v1/recovery/drill-targets/9", loopbackPeer, daemonHost, nil)); w.Code != http.StatusNotFound {
		t.Errorf("local DELETE = %d %s", w.Code, w.Body)
	}
}

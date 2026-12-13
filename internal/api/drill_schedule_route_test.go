package api

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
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

// The daemon installs its flush hook after the routes are built, so a drill
// schedule edit must still reach it (#855). A hook captured at route-build
// time would be nil here and the edit would never reach the USB snapshot.
func TestDrillScheduleEditFiresLateConfigHook(t *testing.T) {
	d := testDB(t)
	jobID, err := d.CreateJob(db.Job{Name: "Drilled"})
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(d, ServerConfig{Addr: ":0"})
	flushes := 0
	srv.SetConfigChangeHook(func() { flushes++ })
	req := boundaryRequest(http.MethodPut, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/drill-schedule", loopbackPeer, daemonHost, nil)
	req.Body = io.NopCloser(strings.NewReader(`{"drill_schedule":"0 5 * * 0"}`))
	if w := serve(srv, req); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if flushes != 1 {
		t.Errorf("config change hook fired %d times, want 1", flushes)
	}
}

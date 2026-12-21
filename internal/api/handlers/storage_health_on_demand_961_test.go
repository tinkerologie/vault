package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The on-demand health check setting (#961) is accepted on create and
// update, reported on every storage response, and left alone by an update
// that omits it. Turning it on clears the failed status and open breaker the
// periodic check left behind, since that check no longer runs.
func TestStorageHealthCheckOnDemandSetting(t *testing.T) {
	t.Parallel()
	h := newStorageHandlerForTest(t)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})

	body, _ := json.Marshal(map[string]any{"name": "nas-" + nextUnique(), "type": "local", "config": string(cfg)})
	w := httptest.NewRecorder()
	h.Create(w, httptest.NewRequest(http.MethodPost, "/api/v1/storage", strings.NewReader(string(body))))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	created := decodeStorage(t, w)
	if created["health_check_on_demand"] != false {
		t.Fatalf("default health_check_on_demand = %v, want false", created["health_check_on_demand"])
	}
	destID := int64(created["id"].(float64))
	id := idStr(destID)
	if err := h.db.UpdateStorageDestinationHealth(destID, "failed", "no route to host"); err != nil {
		t.Fatal(err)
	}
	if err := h.db.OpenBreaker(destID, 3); err != nil {
		t.Fatal(err)
	}

	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"health_check_on_demand":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	got := decodeStorage(t, w)
	if got["health_check_on_demand"] != true {
		t.Fatalf("health_check_on_demand after update = %v", got["health_check_on_demand"])
	}
	if got["last_health_check_status"] != "" || got["breaker_state"] != "closed" {
		t.Fatalf("stale periodic state kept: status=%v breaker=%v", got["last_health_check_status"], got["breaker_state"])
	}

	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"name":"renamed-`+nextUnique()+`"}`)))
	if got := decodeStorage(t, w); got["health_check_on_demand"] != true {
		t.Fatalf("omitted field changed the setting: %v", got["health_check_on_demand"])
	}

	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"health_check_on_demand":"yes"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-boolean value: %d %s", w.Code, w.Body.String())
	}

	body, _ = json.Marshal(map[string]any{"name": "rtc-" + nextUnique(), "type": "local", "config": string(cfg), "health_check_on_demand": true})
	w = httptest.NewRecorder()
	h.Create(w, httptest.NewRequest(http.MethodPost, "/api/v1/storage", strings.NewReader(string(body))))
	if got := decodeStorage(t, w); got["health_check_on_demand"] != true {
		t.Fatalf("create with health_check_on_demand=true returned %v", got["health_check_on_demand"])
	}
}

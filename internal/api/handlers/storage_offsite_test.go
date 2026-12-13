package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeStorage(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	return out
}

func TestStorageOffsiteDefaultsAndOverride(t *testing.T) {
	t.Parallel()
	h := newStorageHandlerForTest(t)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})

	// A local destination defaults to not offsite and reports no override.
	body, _ := json.Marshal(map[string]any{"name": "usb-" + nextUnique(), "type": "local", "config": string(cfg)})
	w := httptest.NewRecorder()
	h.Create(w, httptest.NewRequest(http.MethodPost, "/api/v1/storage", strings.NewReader(string(body))))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	created := decodeStorage(t, w)
	if created["counts_as_offsite"] != nil || created["offsite"] != false {
		t.Fatalf("local default: counts_as_offsite=%v offsite=%v", created["counts_as_offsite"], created["offsite"])
	}
	id := idStr(int64(created["id"].(float64)))

	// Promote it, e.g. a removable drive taken off-site.
	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"counts_as_offsite":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("promote: %d %s", w.Code, w.Body.String())
	}
	if got := decodeStorage(t, w); got["counts_as_offsite"] != true || got["offsite"] != true {
		t.Fatalf("promoted: %v / %v", got["counts_as_offsite"], got["offsite"])
	}

	// A patch that leaves the field out keeps the override.
	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"name":"renamed-`+nextUnique()+`"}`)))
	if got := decodeStorage(t, w); got["counts_as_offsite"] != true {
		t.Fatalf("omitted field changed override: %v", got["counts_as_offsite"])
	}

	// null clears the override and returns to the backend default.
	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"counts_as_offsite":null}`)))
	if got := decodeStorage(t, w); got["counts_as_offsite"] != nil || got["offsite"] != false {
		t.Fatalf("cleared: %v / %v", got["counts_as_offsite"], got["offsite"])
	}

	// Anything but true, false or null is rejected.
	w = httptest.NewRecorder()
	h.Update(w, reqWithID(http.MethodPut, "/x", id, []byte(`{"counts_as_offsite":"yes"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid value: status %d, want 400", w.Code)
	}
}

func TestStorageCreateAcceptsOffsiteOverride(t *testing.T) {
	t.Parallel()
	h := newStorageHandlerForTest(t)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	body, _ := json.Marshal(map[string]any{"name": "promoted-" + nextUnique(), "type": "local", "config": string(cfg), "counts_as_offsite": true})
	w := httptest.NewRecorder()
	h.Create(w, httptest.NewRequest(http.MethodPost, "/api/v1/storage", strings.NewReader(string(body))))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if got := decodeStorage(t, w); got["counts_as_offsite"] != true || got["offsite"] != true {
		t.Fatalf("create override: %v / %v", got["counts_as_offsite"], got["offsite"])
	}

	w = httptest.NewRecorder()
	h.List(w, httptest.NewRequest(http.MethodGet, "/api/v1/storage", nil))
	var list []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0]["offsite"] != true {
		t.Fatalf("list = %v (%v)", list, err)
	}
}

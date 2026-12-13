package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/health"
)

func TestSettingsOffsiteAcknowledgementToggles(t *testing.T) {
	d := newTestDB(t)
	h := NewSettingsHandler(d, nil)

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(body)))
		return w
	}

	w := put(`{"offsite_copy_acknowledged":"TRUE"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("acknowledge: %d %s", w.Code, w.Body.String())
	}
	var settings map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings["offsite_copy_acknowledged"] != "true" || !health.OffsiteAcknowledged(d) {
		t.Fatalf("after acknowledge: setting=%q acknowledged=%v", settings["offsite_copy_acknowledged"], health.OffsiteAcknowledged(d))
	}

	if w := put(`{"offsite_copy_acknowledged":"false"}`); w.Code != http.StatusOK || health.OffsiteAcknowledged(d) {
		t.Fatalf("withdraw: %d acknowledged=%v", w.Code, health.OffsiteAcknowledged(d))
	}

	if w := put(`{"offsite_copy_acknowledged":"sure"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid value: status %d, want 400", w.Code)
	}
	if health.OffsiteAcknowledged(d) {
		t.Fatal("rejected value changed the acknowledgement")
	}
}

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPresetsFlash(t *testing.T) {
	w := httptest.NewRecorder()
	NewPresetsHandler().GetFlash(w, newReq(http.MethodGet, "/api/v1/presets/flash", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", w.Code, w.Body.String())
	}
	var resp struct {
		DefaultScope string `json:"default_scope"`
		Scopes       []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"scopes"`
		LogsPattern      string `json:"logs_pattern"`
		SafetyExclusions []struct {
			Pattern string `json:"pattern"`
			Reason  string `json:"reason"`
		} `json:"safety_exclusions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.DefaultScope != "full" || len(resp.Scopes) != 2 ||
		resp.Scopes[0].ID != "full" || resp.Scopes[0].Path != "/boot" ||
		resp.Scopes[1].ID != "config" || resp.Scopes[1].Path != "/boot/config" {
		t.Errorf("scopes = %+v default %q", resp.Scopes, resp.DefaultScope)
	}
	if resp.LogsPattern != "logs" {
		t.Errorf("logs_pattern = %q", resp.LogsPattern)
	}
	if len(resp.SafetyExclusions) != 17 || resp.SafetyExclusions[0].Pattern != "prev" {
		t.Errorf("safety_exclusions = %+v", resp.SafetyExclusions)
	}
}

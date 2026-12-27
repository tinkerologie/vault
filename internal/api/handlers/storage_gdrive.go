package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/storage"
)

// gdriveAuthClient is a variable only so that a test can stand in for Google.
var gdriveAuthClient *http.Client

// decodeGDriveConfig reads the {id?, config} of a Google Drive form, as
// TestConfig does: a masked client secret resolves to the stored one.
func (h *StorageHandler) decodeGDriveConfig(w http.ResponseWriter, r *http.Request) (cfg storage.GDriveConfig, deviceCode string, ok bool) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return cfg, "", false
	}
	var form struct {
		DeviceCode string `json:"device_code"`
	}
	_ = json.Unmarshal(body, &form) // decodeUnsavedDestination reports bad JSON
	r.Body = io.NopCloser(bytes.NewReader(body))
	badRequest := func(msg string) { respondError(w, http.StatusBadRequest, msg) }
	dest, ok := h.decodeUnsavedDestination(w, r, badRequest)
	if !ok {
		return cfg, "", false
	}
	if dest.Type != "gdrive" {
		badRequest("type must be gdrive")
		return cfg, "", false
	}
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		badRequest("invalid config")
		return cfg, "", false
	}
	if err := cfg.CheckClient(); err != nil {
		badRequest(err.Error())
		return cfg, "", false
	}
	return cfg, form.DeviceCode, true
}

// GDriveStatus handles GET /api/v1/storage/gdrive. The form asks for a Google
// OAuth client of the user only when this build has none.
//
//	→ 200 { "built_in_client": true|false }
func (h *StorageHandler) GDriveStatus(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, map[string]any{"built_in_client": storage.GDriveBuiltInClient()})
}

// GDriveConnect handles POST /api/v1/storage/gdrive/connect. It starts a sign-in
// to Google for an unsaved destination. The user enters the user_code at the
// verification_url, while the caller asks GDrivePoll every interval seconds.
//
//	→ 200 { "device_code", "user_code", "verification_url", "expires_in", "interval" }
//	→ 400 { "error": "<invalid request>" }
//	→ 502 { "error": "<answer of Google>" }
func (h *StorageHandler) GDriveConnect(w http.ResponseWriter, r *http.Request) {
	cfg, _, ok := h.decodeGDriveConfig(w, r)
	if !ok {
		return
	}
	auth, err := storage.StartGDriveAuth(r.Context(), gdriveAuthClient, cfg)
	if err != nil {
		respondError(w, http.StatusBadGateway, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, auth)
}

// GDrivePoll handles POST /api/v1/storage/gdrive/poll, which takes the same body
// plus the device_code. It asks Google once. The new refresh token goes back to
// the form that asked for it, which saves it like a typed password.
//
//	→ 200 { "status": "pending"|"slow_down"|"denied"|"expired" }
//	→ 200 { "status": "connected", "refresh_token": "…" }
//	→ 400 { "error": "<invalid request>" }
//	→ 502 { "error": "<answer of Google>" }
func (h *StorageHandler) GDrivePoll(w http.ResponseWriter, r *http.Request) {
	cfg, deviceCode, ok := h.decodeGDriveConfig(w, r)
	if !ok {
		return
	}
	if deviceCode == "" {
		respondError(w, http.StatusBadRequest, "device_code is required")
		return
	}
	state, token, err := storage.PollGDriveAuth(r.Context(), gdriveAuthClient, cfg, deviceCode)
	if err != nil {
		respondError(w, http.StatusBadGateway, err.Error())
		return
	}
	out := map[string]any{"status": state}
	if token != "" {
		w.Header().Set("Cache-Control", "no-store")
		out["refresh_token"] = token
	}
	respondJSON(w, http.StatusOK, out)
}

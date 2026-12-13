package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dms"
	"github.com/tinkerologie/vault/internal/outbound"
)

// maxDeadMansSwitchBody bounds a Dead Man's Switch request body.
const maxDeadMansSwitchBody = 8 << 10

// deadMansSwitchTestTimeout bounds a Test Ping: two 10-second attempts and
// the 3-second wait between them.
const deadMansSwitchTestTimeout = 25 * time.Second

// DeadMansSwitchHandler serves the Global (/dead-mans-switch) and per-Job
// (/jobs/{id}/dead-mans-switch) Dead Man's Switch settings and Test Pings
// (#788). Push URLs are masked on every read.
type DeadMansSwitchHandler struct {
	db          *db.DB
	version     string
	client      *dms.Client
	onChange    ConfigChangeHook
	reconfigure func()
}

// NewDeadMansSwitchHandler returns the handler.
func NewDeadMansSwitchHandler(database *db.DB, version string) *DeadMansSwitchHandler {
	return &DeadMansSwitchHandler{db: database, version: version, client: dms.NewClient(outbound.Options{})}
}

// SetOutboundOptions replaces the transport options. Tests use it to reach
// local servers through the outbound policy.
func (h *DeadMansSwitchHandler) SetOutboundOptions(opts outbound.Options) {
	h.client = dms.NewClient(opts)
}

// SetConfigChangeHook installs the hook that flushes configuration to flash.
func (h *DeadMansSwitchHandler) SetConfigChangeHook(fn ConfigChangeHook) { h.onChange = fn }

// SetReconfigure installs the callback that wakes the Global check-in loop
// after the Global switch changes.
func (h *DeadMansSwitchHandler) SetReconfigure(fn func()) { h.reconfigure = fn }

// deadMansSwitchResponse is a switch as the API returns it. The Global
// switch uses interval, treat_partial_unhealthy and withhold_unhealthy; a
// per-Job switch uses job_id and partial_healthy.
type deadMansSwitchResponse struct {
	JobID                 int64      `json:"job_id"`
	Configured            bool       `json:"configured"`
	Enabled               bool       `json:"enabled"`
	Mode                  string     `json:"mode"`
	PushURL               string     `json:"push_url"`
	Interval              string     `json:"interval,omitempty"`
	TreatPartialUnhealthy bool       `json:"treat_partial_unhealthy"`
	WithholdUnhealthy     bool       `json:"withhold_unhealthy"`
	PartialHealthy        bool       `json:"partial_healthy"`
	CredentialsLocked     bool       `json:"credentials_locked"`
	PlaintextHTTP         bool       `json:"plaintext_http"`
	LastPingAt            *time.Time `json:"last_ping_at"`
	LastStatus            string     `json:"last_status"`
	LastError             string     `json:"last_error"`
	LastErrorAt           *time.Time `json:"last_error_at"`
	Modes                 []string   `json:"modes"`
	Intervals             []string   `json:"intervals,omitempty"`
}

func toDeadMansSwitchResponse(s db.DeadMansSwitch, configured bool) deadMansSwitchResponse {
	masked := ""
	if s.PushURL() != "" {
		masked = credentials.RedactionMarker
	}
	locked := credentials.IsLocked(s.Config)
	out := deadMansSwitchResponse{
		JobID: s.JobID, Configured: configured, Enabled: s.Enabled, Mode: s.Mode, PushURL: masked,
		TreatPartialUnhealthy: s.TreatPartialUnhealthy, WithholdUnhealthy: s.WithholdUnhealthy, PartialHealthy: s.PartialHealthy,
		CredentialsLocked: locked, PlaintextHTTP: !locked && outbound.IsPlaintext(s.PushURL()),
		LastPingAt: s.LastPingAt, LastStatus: s.LastStatus, LastError: s.LastError, LastErrorAt: s.LastErrorAt,
		Modes: dms.Modes,
	}
	if s.JobID == 0 {
		out.Interval = s.Interval
		out.Intervals = dms.IntervalPresets
	}
	return out
}

// deadMansSwitchRequest is a PUT or Test Ping body. Omitted fields keep
// their saved values; push_url may be the redaction marker to keep the
// stored URL.
type deadMansSwitchRequest struct {
	Enabled               *bool   `json:"enabled"`
	Mode                  *string `json:"mode"`
	PushURL               *string `json:"push_url"`
	Interval              *string `json:"interval"`
	TreatPartialUnhealthy *bool   `json:"treat_partial_unhealthy"`
	WithholdUnhealthy     *bool   `json:"withhold_unhealthy"`
	PartialHealthy        *bool   `json:"partial_healthy"`
}

// decode reads an optional body; an empty body is the zero request.
func decodeDeadMansSwitchRequest(w http.ResponseWriter, r *http.Request) (deadMansSwitchRequest, bool) {
	var req deadMansSwitchRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDeadMansSwitchBody))
	if err != nil {
		respondError(w, http.StatusBadRequest, "request body is too large")
		return req, false
	}
	if len(raw) == 0 {
		return req, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return req, false
	}
	return req, true
}

// apply merges req into stored, keeping a masked push URL only as the
// stored URL, and validates the result. global says which fields apply.
func applyDeadMansSwitchRequest(stored db.DeadMansSwitch, req deadMansSwitchRequest, global bool) (db.DeadMansSwitch, error) {
	if global && req.PartialHealthy != nil {
		return stored, errors.New("partial_healthy applies only to a Job's Dead Man's Switch")
	}
	if !global && (req.Interval != nil || req.TreatPartialUnhealthy != nil || req.WithholdUnhealthy != nil) {
		return stored, errors.New("interval, treat_partial_unhealthy and withhold_unhealthy apply only to the Global Dead Man's Switch")
	}
	s := stored
	if req.Enabled != nil {
		s.Enabled = *req.Enabled
	}
	if req.Mode != nil {
		if !dms.ValidMode(*req.Mode) {
			return stored, errors.New("mode must be healthchecks, uptime_kuma or generic")
		}
		s.Mode = *req.Mode
	}
	if req.Interval != nil {
		if _, ok := dms.ParseInterval(*req.Interval); !ok {
			return stored, errors.New("interval must be one of 5m, 15m, 30m, 1h, 6h or 24h")
		}
		s.Interval = *req.Interval
	}
	if req.TreatPartialUnhealthy != nil {
		s.TreatPartialUnhealthy = *req.TreatPartialUnhealthy
	}
	if req.WithholdUnhealthy != nil {
		s.WithholdUnhealthy = *req.WithholdUnhealthy
	}
	if req.PartialHealthy != nil {
		s.PartialHealthy = *req.PartialHealthy
	}
	if req.PushURL != nil {
		incoming, _ := json.Marshal(map[string]string{"push_url": *req.PushURL})
		storedConfig := stored.Config
		if storedConfig == "" {
			storedConfig = "{}"
		}
		merged, err := credentials.MergeConfigEdit(false, []string{}, string(incoming), storedConfig)
		if err != nil {
			return stored, err
		}
		if credentials.HasMarker(merged) {
			return stored, errors.New("enter the push URL; there is no saved value to keep")
		}
		s.Config = merged
	}
	url := s.PushURL()
	if url == "" {
		if s.Enabled {
			return stored, errors.New("a push URL is required to enable the Dead Man's Switch")
		}
		return s, nil
	}
	if credentials.IsLocked(s.Config) {
		// Credentials Locked: metadata stays editable; the sealed URL is
		// kept until the original vault.key returns or it is re-entered.
		return s, nil
	}
	if err := dms.Validate(s.Mode, url); err != nil {
		return stored, err
	}
	return s, nil
}

// GetGlobal returns the Global Dead Man's Switch.
//
//	GET /api/v1/dead-mans-switch
func (h *DeadMansSwitchHandler) GetGlobal(w http.ResponseWriter, _ *http.Request) {
	g, err := h.db.GetGlobalDeadMansSwitch()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, toDeadMansSwitchResponse(g, g.ID != 0))
}

// UpdateGlobal saves the Global Dead Man's Switch and wakes its loop.
//
//	PUT /api/v1/dead-mans-switch
func (h *DeadMansSwitchHandler) UpdateGlobal(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeDeadMansSwitchRequest(w, r)
	if !ok {
		return
	}
	stored, err := h.db.GetGlobalDeadMansSwitch()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	next, err := applyDeadMansSwitchRequest(stored, req, true)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := h.db.SaveDeadMansSwitch(next)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	h.changed()
	if h.reconfigure != nil {
		h.reconfigure()
	}
	respondJSON(w, http.StatusOK, toDeadMansSwitchResponse(saved, true))
}

// TestGlobal sends a Test Ping with the saved Global switch, or with a draft
// in the body. A masked push URL means the saved one.
//
//	POST /api/v1/dead-mans-switch/test
func (h *DeadMansSwitchHandler) TestGlobal(w http.ResponseWriter, r *http.Request) {
	stored, err := h.db.GetGlobalDeadMansSwitch()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	h.test(w, r, stored, true)
}

func (h *DeadMansSwitchHandler) jobID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return 0, false
	}
	if _, err := h.db.GetJob(jobID); errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "job not found")
		return 0, false
	} else if err != nil {
		respondInternalError(w, err)
		return 0, false
	}
	return jobID, true
}

// loadJob returns the Job's switch, or defaults when it has none.
func (h *DeadMansSwitchHandler) loadJob(w http.ResponseWriter, jobID int64) (db.DeadMansSwitch, bool, bool) {
	s, err := h.db.GetJobDeadMansSwitch(jobID)
	if errors.Is(err, db.ErrNotFound) {
		return db.DeadMansSwitch{JobID: jobID, Mode: dms.ModeHealthchecks, Config: "{}"}, false, true
	}
	if err != nil {
		respondInternalError(w, err)
		return s, false, false
	}
	return s, true, true
}

// GetJob returns a Job's Dead Man's Switch (configured false when none).
//
//	GET /api/v1/jobs/{id}/dead-mans-switch
func (h *DeadMansSwitchHandler) GetJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := h.jobID(w, r)
	if !ok {
		return
	}
	s, configured, ok := h.loadJob(w, jobID)
	if !ok {
		return
	}
	respondJSON(w, http.StatusOK, toDeadMansSwitchResponse(s, configured))
}

// UpdateJob creates or edits a Job's Dead Man's Switch.
//
//	PUT /api/v1/jobs/{id}/dead-mans-switch
func (h *DeadMansSwitchHandler) UpdateJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := h.jobID(w, r)
	if !ok {
		return
	}
	req, ok := decodeDeadMansSwitchRequest(w, r)
	if !ok {
		return
	}
	stored, _, ok := h.loadJob(w, jobID)
	if !ok {
		return
	}
	next, err := applyDeadMansSwitchRequest(stored, req, false)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := h.db.SaveDeadMansSwitch(next)
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	h.changed()
	respondJSON(w, http.StatusOK, toDeadMansSwitchResponse(saved, true))
}

// DeleteJob removes a Job's Dead Man's Switch.
//
//	DELETE /api/v1/jobs/{id}/dead-mans-switch
func (h *DeadMansSwitchHandler) DeleteJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := h.jobID(w, r)
	if !ok {
		return
	}
	err := h.db.DeleteJobDeadMansSwitch(jobID)
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "this job has no dead man's switch")
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	h.changed()
	respondJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// TestJob sends a Test Ping for a Job's saved switch or a draft.
//
//	POST /api/v1/jobs/{id}/dead-mans-switch/test
func (h *DeadMansSwitchHandler) TestJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := h.jobID(w, r)
	if !ok {
		return
	}
	stored, _, ok := h.loadJob(w, jobID)
	if !ok {
		return
	}
	h.test(w, r, stored, false)
}

// test sends one healthy signal (every mode sends it, Generic URL included)
// and reports the HTTP status and latency. It records nothing on the
// switch: Last ping reflects real check-ins only.
func (h *DeadMansSwitchHandler) test(w http.ResponseWriter, r *http.Request, stored db.DeadMansSwitch, global bool) {
	req, ok := decodeDeadMansSwitchRequest(w, r)
	if !ok {
		return
	}
	s, err := applyDeadMansSwitchRequest(stored, req, global)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.PushURL() == "" {
		respondError(w, http.StatusBadRequest, "enter a push URL to test")
		return
	}
	if credentials.IsLocked(s.Config) {
		respondError(w, http.StatusConflict, credentials.ErrLocked.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadMansSwitchTestTimeout)
	defer cancel()
	res, err := h.client.Send(ctx, s.Mode, s.PushURL(), dms.SignalHealthy, "Vault "+h.version+": Test ping from Vault")
	body := map[string]any{"ok": err == nil, "sent": res.Sent, "status_code": res.StatusCode, "latency_ms": res.Latency.Milliseconds()}
	if err != nil {
		body["error"] = "Test ping failed: " + err.Error()
		respondJSON(w, http.StatusBadGateway, body)
		return
	}
	respondJSON(w, http.StatusOK, body)
}

func (h *DeadMansSwitchHandler) changed() {
	if h.onChange != nil {
		h.onChange()
	}
}

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/notify"
)

// maxChannelNameRunes caps a Notification Channel name.
const maxChannelNameRunes = 64

// channelTestTimeout bounds a test send. HTTP providers stop at 10 seconds and
// the Unraid helper at 30.
const channelTestTimeout = 35 * time.Second

// ChannelTestRatePerMinute limits Notification Channel test sends per minute
// across REST and MCP.
const ChannelTestRatePerMinute = 10

// NotificationHandler serves /api/v1/notifications (ADR 0015).
type NotificationHandler struct {
	db       *db.DB
	env      notify.Env
	onChange ConfigChangeHook
}

// SetConfigChangeHook installs the hook that flushes configuration to flash
// after a channel changes.
func (h *NotificationHandler) SetConfigChangeHook(fn ConfigChangeHook) { h.onChange = fn }

func (h *NotificationHandler) changed() {
	if h.onChange != nil {
		h.onChange()
	}
}

// NewNotificationHandler returns the Notification Channel handler.
func NewNotificationHandler(database *db.DB) *NotificationHandler {
	return &NotificationHandler{db: database}
}

// SetEnv replaces the provider environment. Tests use it to reach local
// servers through the outbound transport.
func (h *NotificationHandler) SetEnv(env notify.Env) { h.env = env }

// ChannelResponse is a Notification Channel as the API and MCP return it:
// secrets are always masked with credentials.RedactionMarker.
type ChannelResponse struct {
	ID                 int64           `json:"id"`
	Name               string          `json:"name"`
	Type               string          `json:"type"`
	Enabled            bool            `json:"enabled"`
	Builtin            bool            `json:"builtin"`
	Events             []string        `json:"events"`
	MinAnomalySeverity string          `json:"min_anomaly_severity"`
	Config             json.RawMessage `json:"config"`
	CredentialsLocked  bool            `json:"credentials_locked"`
	Warnings           []string        `json:"warnings"`
	JobCount           int             `json:"job_count"`
	Jobs               []db.JobRef     `json:"jobs,omitempty"`
	LastSentAt         *time.Time      `json:"last_sent_at"`
	LastError          string          `json:"last_error"`
	LastErrorAt        *time.Time      `json:"last_error_at"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

type channelResponse = ChannelResponse

// ToChannelResponse converts a persisted NotificationChannel into its masked
// API/MCP representation.
func ToChannelResponse(ch db.NotificationChannel, jobCount int) ChannelResponse {
	cfg, _ := notify.ParseConfig(ch.Config)
	warnings := notify.Warnings(ch.Type, cfg)
	if warnings == nil {
		warnings = []string{}
	}
	return ChannelResponse{
		ID: ch.ID, Name: ch.Name, Type: ch.Type, Enabled: ch.Enabled, Builtin: ch.Builtin,
		Events: ch.Events, MinAnomalySeverity: ch.MinAnomalySeverity,
		Config:            json.RawMessage(credentials.Mask(ch.Config)),
		CredentialsLocked: credentials.IsLocked(ch.Config),
		Warnings:          warnings,
		JobCount:          jobCount,
		LastSentAt:        ch.LastSentAt, LastError: ch.LastError, LastErrorAt: ch.LastErrorAt,
		CreatedAt: ch.CreatedAt, UpdatedAt: ch.UpdatedAt,
	}
}

func toChannelResponse(ch db.NotificationChannel, jobCount int) channelResponse {
	return ToChannelResponse(ch, jobCount)
}

// ListNotificationChannels returns every Notification Channel with masked
// secrets and its explicit Job count.
func ListNotificationChannels(database *db.DB) ([]ChannelResponse, error) {
	channels, err := database.ListNotificationChannels()
	if err != nil {
		return nil, err
	}
	counts, err := database.NotificationChannelJobCounts()
	if err != nil {
		return nil, err
	}
	out := make([]ChannelResponse, 0, len(channels))
	for _, ch := range channels {
		out = append(out, ToChannelResponse(ch, counts[ch.ID]))
	}
	return out, nil
}

// Events lists the registered events and providers.
//
//	GET /api/v1/notifications/events
func (h *NotificationHandler) Events(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, map[string]any{
		"events":    notify.Events(),
		"providers": notify.Providers(),
	})
}

// List returns every channel with masked secrets.
//
//	GET /api/v1/notifications/channels
func (h *NotificationHandler) List(w http.ResponseWriter, _ *http.Request) {
	out, err := ListNotificationChannels(h.db)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, out)
}

// Get returns one channel and the Jobs that select it explicitly.
//
//	GET /api/v1/notifications/channels/{id}
func (h *NotificationHandler) Get(w http.ResponseWriter, r *http.Request) {
	ch, ok := h.load(w, r)
	if !ok {
		return
	}
	jobs, err := h.db.NotificationChannelJobs(ch.ID)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	out := toChannelResponse(ch, len(jobs))
	out.Jobs = jobs
	respondJSON(w, http.StatusOK, out)
}

func (h *NotificationHandler) load(w http.ResponseWriter, r *http.Request) (db.NotificationChannel, bool) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return db.NotificationChannel{}, false
	}
	ch, err := h.db.GetNotificationChannel(id)
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "notification channel not found")
		return ch, false
	}
	if err != nil {
		respondInternalError(w, err)
		return ch, false
	}
	return ch, true
}

type channelRequest struct {
	ID                 *int64          `json:"id"`
	Name               *string         `json:"name"`
	Type               string          `json:"type"`
	Enabled            *bool           `json:"enabled"`
	Events             *[]string       `json:"events"`
	MinAnomalySeverity *string         `json:"min_anomaly_severity"`
	Config             json.RawMessage `json:"config"`
}

func decodeChannelRequest(w http.ResponseWriter, r *http.Request) (channelRequest, bool) {
	var req channelRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return req, false
	}
	return req, true
}

func validChannelName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("name is required")
	}
	if len([]rune(name)) > maxChannelNameRunes {
		return "", errors.New("name must be at most 64 characters")
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("name must not contain control characters")
	}
	return name, nil
}

func validEvents(events []string) ([]string, error) {
	out := make([]string, 0, len(events))
	for _, e := range events {
		if _, ok := notify.LookupEvent(notify.Event(e)); !ok {
			return nil, errors.New("unknown event: " + e)
		}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out, nil
}

func validSeverity(s string) bool {
	switch s {
	case "", "info", "warning", "critical":
		return true
	}
	return false
}

// configString returns the request config as a JSON object string. A sealed
// value is never accepted from a client: reads only ever return markers.
func configString(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "{}", nil
	}
	if _, err := notify.ParseConfig(string(raw)); err != nil {
		return "", err
	}
	if credentials.IsLocked(string(raw)) {
		return "", errors.New("config must not contain sealed values")
	}
	return string(raw), nil
}

// Create adds a channel. The Unraid channel is built in and cannot be added.
//
//	POST /api/v1/notifications/channels
func (h *NotificationHandler) Create(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeChannelRequest(w, r)
	if !ok {
		return
	}
	provider, ok := notify.LookupProvider(req.Type)
	if !ok || req.Type == db.UnraidChannelType {
		respondError(w, http.StatusBadRequest, "type must be a supported notification channel type")
		return
	}
	ch := db.NotificationChannel{Type: req.Type, Enabled: true, Events: notify.DefaultEventKeys()}
	var err error
	if req.Name == nil {
		respondError(w, http.StatusBadRequest, "name is required")
		return
	}
	if ch.Name, err = validChannelName(*req.Name); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !h.applyCommon(w, &ch, req) {
		return
	}
	if ch.Config, err = configString(req.Config); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if credentials.HasMarker(ch.Config) {
		respondError(w, http.StatusBadRequest, "enter the channel's secrets; there is no saved value to keep")
		return
	}
	if !validateProvider(w, provider, ch.Config) {
		return
	}
	saved, err := h.db.CreateNotificationChannel(ch)
	if err != nil {
		respondChannelWriteError(w, err)
		return
	}
	h.changed()
	respondJSON(w, http.StatusCreated, toChannelResponse(saved, 0))
}

func (h *NotificationHandler) applyCommon(w http.ResponseWriter, ch *db.NotificationChannel, req channelRequest) bool {
	if req.Enabled != nil {
		ch.Enabled = *req.Enabled
	}
	if req.Events != nil {
		events, err := validEvents(*req.Events)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return false
		}
		ch.Events = events
	}
	if req.MinAnomalySeverity != nil {
		if !validSeverity(*req.MinAnomalySeverity) {
			respondError(w, http.StatusBadRequest, "min_anomaly_severity must be empty, info, warning or critical")
			return false
		}
		ch.MinAnomalySeverity = *req.MinAnomalySeverity
	}
	return true
}

func validateProvider(w http.ResponseWriter, p notify.Provider, config string) bool {
	cfg, err := notify.ParseConfig(config)
	if err == nil {
		err = p.Validate(cfg)
	}
	if err != nil {
		respondError(w, http.StatusBadRequest, notify.SafeError(err, config).Error())
		return false
	}
	return true
}

// mergeConfig applies an edited config to a stored channel: unchanged masked
// secrets keep their stored value unless the edit sends them somewhere else.
func mergeConfig(w http.ResponseWriter, p notify.Provider, stored db.NotificationChannel, raw json.RawMessage) (string, bool) {
	incoming, err := configString(raw)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	merged, err := credentials.MergeConfigEdit(false, p.DestinationFields(), incoming, stored.Config)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	if credentials.HasMarker(merged) {
		respondError(w, http.StatusBadRequest, "enter the channel's secrets; there is no saved value to keep")
		return "", false
	}
	return merged, true
}

// Update edits a channel. Its type cannot change. The built-in Unraid channel
// keeps its name and has no settings.
//
//	PUT /api/v1/notifications/channels/{id}
func (h *NotificationHandler) Update(w http.ResponseWriter, r *http.Request) {
	stored, ok := h.load(w, r)
	if !ok {
		return
	}
	req, ok := decodeChannelRequest(w, r)
	if !ok {
		return
	}
	if req.Type != "" && req.Type != stored.Type {
		respondError(w, http.StatusBadRequest, "a channel's type cannot be changed; create a new channel instead")
		return
	}
	provider, ok := notify.LookupProvider(stored.Type)
	if !ok {
		respondError(w, http.StatusConflict, "this channel's type is not supported by this version of Vault")
		return
	}
	ch := stored
	if req.Name != nil {
		name, err := validChannelName(*req.Name)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if stored.Builtin && name != stored.Name {
			respondError(w, http.StatusBadRequest, "the built-in Unraid channel cannot be renamed")
			return
		}
		ch.Name = name
	}
	if !h.applyCommon(w, &ch, req) {
		return
	}
	if req.Config != nil && !stored.Builtin {
		merged, ok := mergeConfig(w, provider, stored, req.Config)
		if !ok {
			return
		}
		if !validateProvider(w, provider, merged) {
			return
		}
		ch.Config = merged
	}
	if err := h.db.UpdateNotificationChannel(ch); err != nil {
		respondChannelWriteError(w, err)
		return
	}
	h.changed()
	saved, err := h.db.GetNotificationChannel(ch.ID)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	counts, _ := h.db.NotificationChannelJobCounts()
	respondJSON(w, http.StatusOK, toChannelResponse(saved, counts[saved.ID]))
}

// Delete removes a channel. Jobs that selected only this channel revert to
// every enabled channel; the response says how many.
//
//	DELETE /api/v1/notifications/channels/{id}
func (h *NotificationHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	reverted, err := h.db.DeleteNotificationChannel(id)
	switch {
	case errors.Is(err, db.ErrNotFound):
		respondError(w, http.StatusNotFound, "notification channel not found")
	case errors.Is(err, db.ErrBuiltinNotificationChannel):
		respondError(w, http.StatusConflict, err.Error())
	case err != nil:
		respondInternalError(w, err)
	default:
		h.changed()
		respondJSON(w, http.StatusOK, map[string]any{"deleted": true, "jobs_reverted": reverted})
	}
}

// SendNotificationTest sends a test message through one channel configuration,
// bounded by channelTestTimeout, returning a sanitised error or
// credentials.ErrLocked.
func SendNotificationTest(ctx context.Context, env notify.Env, typ, config string) error {
	ctx, cancel := context.WithTimeout(ctx, channelTestTimeout)
	defer cancel()
	return notify.Deliver(ctx, env, typ, config, notify.TestMessage())
}

// TestSavedNotificationChannel sends a test message through a saved channel
// and records the outcome as its delivery status.
//
// If the channel is not found, err wraps db.ErrNotFound. If its credentials
// are locked, err is credentials.ErrLocked and delivery status is untouched.
// Otherwise err is non-nil only on database error, and sendErr holds the
// sanitised provider error (nil on success).
func TestSavedNotificationChannel(ctx context.Context, database *db.DB, env notify.Env, id int64) (sendErr error, err error) {
	ch, err := database.GetNotificationChannel(id)
	if err != nil {
		return nil, err
	}
	sendErr = SendNotificationTest(ctx, env, ch.Type, ch.Config)
	if errors.Is(sendErr, credentials.ErrLocked) {
		return nil, sendErr
	}
	errMsg := ""
	if sendErr != nil {
		errMsg = sendErr.Error()
	}
	if rerr := database.RecordNotificationDelivery(ch.ID, time.Now(), errMsg); rerr != nil {
		return nil, rerr
	}
	return sendErr, nil
}

// TestSaved sends a test message through a saved channel and records the
// outcome as its delivery status.
//
//	POST /api/v1/notifications/channels/{id}/test
func (h *NotificationHandler) TestSaved(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	sendErr, err := TestSavedNotificationChannel(r.Context(), h.db, h.env, id)
	switch {
	case errors.Is(err, db.ErrNotFound):
		respondError(w, http.StatusNotFound, "notification channel not found")
	case errors.Is(err, credentials.ErrLocked):
		respondError(w, http.StatusConflict, err.Error())
	case err != nil:
		respondInternalError(w, err)
	default:
		respondTestResult(w, sendErr)
	}
}

// TestDraft sends a test message through an unsaved channel. With an id, the
// draft edits that saved channel: unchanged masked secrets use the stored
// values, but only while they keep going to the same destination.
//
//	POST /api/v1/notifications/channels/test
func (h *NotificationHandler) TestDraft(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeChannelRequest(w, r)
	if !ok {
		return
	}
	provider, ok := notify.LookupProvider(req.Type)
	if !ok {
		respondError(w, http.StatusBadRequest, "type must be a supported notification channel type")
		return
	}
	var config string
	if req.ID != nil {
		stored, err := h.db.GetNotificationChannel(*req.ID)
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "notification channel not found")
			return
		}
		if err != nil {
			respondInternalError(w, err)
			return
		}
		if stored.Type != req.Type {
			respondError(w, http.StatusBadRequest, credentials.ErrSecretRetarget.Error())
			return
		}
		if config, ok = mergeConfig(w, provider, stored, req.Config); !ok {
			return
		}
	} else {
		var err error
		if config, err = configString(req.Config); err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if credentials.HasMarker(config) {
			respondError(w, http.StatusBadRequest, "enter the channel's secrets; there is no saved value to keep")
			return
		}
	}
	// A draft is about to be saved, so it gets the save-time checks; a saved
	// channel's own test sends exactly as alerts do.
	if !credentials.IsLocked(config) && !validateProvider(w, provider, config) {
		return
	}
	err := h.send(r.Context(), req.Type, config)
	if errors.Is(err, credentials.ErrLocked) {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	respondTestResult(w, err)
}

func (h *NotificationHandler) send(ctx context.Context, typ, config string) error {
	return SendNotificationTest(ctx, h.env, typ, config)
}

func respondTestResult(w http.ResponseWriter, err error) {
	if err != nil {
		respondError(w, http.StatusBadGateway, "Test notification failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"message": "Test notification sent"})
}

func respondChannelWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotificationChannelName):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrNotFound):
		respondError(w, http.StatusNotFound, "notification channel not found")
	default:
		respondInternalError(w, err)
	}
}

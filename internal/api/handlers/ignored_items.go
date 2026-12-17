package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
)

const maxIgnoredItemNameLen = 255

// IgnoredItemsHandler serves REST endpoints for managing Ignored Items (#834).
type IgnoredItemsHandler struct {
	db             *db.DB
	broadcaster    Broadcaster
	onConfigChange ConfigChangeHook
}

// NewIgnoredItemsHandler creates an IgnoredItemsHandler.
func NewIgnoredItemsHandler(database *db.DB, broadcaster Broadcaster) *IgnoredItemsHandler {
	return &IgnoredItemsHandler{
		db:          database,
		broadcaster: broadcaster,
	}
}

// SetConfigChangeHook registers a function called after mutations to flush
// persistent configuration snapshots.
func (h *IgnoredItemsHandler) SetConfigChangeHook(fn ConfigChangeHook) {
	h.onConfigChange = fn
}

func (h *IgnoredItemsHandler) notifyChange() {
	if h.onConfigChange != nil {
		h.onConfigChange()
	}
	if h.broadcaster != nil {
		h.broadcaster.Broadcast(map[string]any{
			"type":   "config_changed",
			"entity": "ignored_items",
		})
	}
}

// validateIgnoredItem trims and validates item_type and item_name. It returns
// the cleaned values and an error message (empty when valid).
func validateIgnoredItem(itemType, itemName string) (string, string, string) {
	itemType = strings.TrimSpace(itemType)
	switch itemType {
	case "container", "vm":
	default:
		return "", "", `item_type must be "container" or "vm"`
	}

	itemName = strings.TrimSpace(itemName)
	if itemName == "" {
		return "", "", "item_name is required"
	}
	if !utf8.ValidString(itemName) {
		return "", "", "item_name must be valid UTF-8"
	}
	if len(itemName) > maxIgnoredItemNameLen {
		return "", "", "item_name must be at most 255 characters"
	}
	for _, r := range itemName {
		if r < 0x20 || r == 0x7f {
			return "", "", "item_name cannot contain control characters"
		}
		if r == '/' {
			return "", "", "item_name cannot contain '/'"
		}
	}
	return itemType, itemName, ""
}

// List returns all persisted Ignored Items.
//
//	GET /api/v1/ignored-items
func (h *IgnoredItemsHandler) List(w http.ResponseWriter, r *http.Request) {
	items, err := h.db.ListIgnoredItemsContext(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, items)
}

type addIgnoredItemRequest struct {
	ItemType string `json:"item_type"`
	ItemName string `json:"item_name"`
}

// Add idempotently adds a container or VM to the Ignored Items list.
//
//	POST /api/v1/ignored-items
func (h *IgnoredItemsHandler) Add(w http.ResponseWriter, r *http.Request) {
	var req addIgnoredItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	itemType, itemName, msg := validateIgnoredItem(req.ItemType, req.ItemName)
	if msg != "" {
		respondError(w, http.StatusBadRequest, msg)
		return
	}

	item, created, err := h.db.AddIgnoredItemContext(r.Context(), itemType, itemName)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if created {
		h.notifyChange()
		respondJSON(w, http.StatusCreated, item)
		return
	}
	respondJSON(w, http.StatusOK, item)
}

// Delete removes a container or VM from the Ignored Items list.
//
//	DELETE /api/v1/ignored-items/{type}/{name}
func (h *IgnoredItemsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	rawType := chi.URLParam(r, "type")
	rawName := chi.URLParam(r, "name")
	if r.URL != nil && r.URL.RawPath != "" {
		unescaped, err := url.PathUnescape(rawName)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid item_name encoding")
			return
		}
		rawName = unescaped
	}

	itemType, itemName, msg := validateIgnoredItem(rawType, rawName)
	if msg != "" {
		respondError(w, http.StatusBadRequest, msg)
		return
	}

	err := h.db.DeleteIgnoredItemContext(r.Context(), itemType, itemName)
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "ignored item not found")
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}

	h.notifyChange()
	respondJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

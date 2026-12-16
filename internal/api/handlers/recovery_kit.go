package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drkit"
	"github.com/tinkerologie/vault/internal/health"
)

// DRKitExportedFingerprintSetting records the Server Key fingerprint at the
// time the Disaster Recovery Kit was last exported (#841). Unlike
// db.ServerKeyFingerprintSetting, daemon start-up never overwrites it, so
// comparing the two detects a kit exported before a Server Key change.
const DRKitExportedFingerprintSetting = "dr_kit_exported_fingerprint"

func init() {
	protectedSettingKeys[DRKitExportedFingerprintSetting] = true
}

// RecoveryKitStatus values reported by ReadRecoveryKitStatus and MCP
// get_recovery_kit_status.
const (
	RecoveryKitStatusNever   = "never"
	RecoveryKitStatusCurrent = "current"
	RecoveryKitStatusStale   = "stale"
	RecoveryKitStatusUnknown = "unknown"
)

// RecoveryKitStatus describes when the Disaster Recovery Kit was last exported
// and whether that export matches the currently loaded Server Key. It never
// carries key material, fingerprints, kit contents, or Destination details.
type RecoveryKitStatus struct {
	ExportedAt              *string `json:"exported_at"`
	Status                  string  `json:"status"`
	MatchesCurrentServerKey *bool   `json:"matches_current_server_key"`
}

// ReadRecoveryKitStatus reads the recorded Disaster Recovery Kit export status
// from database and compares the export-time fingerprint against the loaded
// Server Key fingerprint.
//
// Exports recorded before export-time fingerprints were persisted (or without
// a configured Server Key) report status "unknown" with matches_current_server_key
// null, rather than "stale".
func ReadRecoveryKitStatus(database *db.DB) (RecoveryKitStatus, error) {
	rawExportedAt, err := database.GetSetting(drkit.ExportedAtSetting, "")
	if err != nil {
		return RecoveryKitStatus{}, fmt.Errorf("reading %s: %w", drkit.ExportedAtSetting, err)
	}
	exportedAt := strings.TrimSpace(rawExportedAt)
	if exportedAt == "" {
		return RecoveryKitStatus{Status: RecoveryKitStatusNever}, nil
	}
	if _, err := time.Parse(time.RFC3339, exportedAt); err != nil {
		return RecoveryKitStatus{Status: RecoveryKitStatusNever}, nil
	}

	status := RecoveryKitStatus{
		ExportedAt: &exportedAt,
		Status:     RecoveryKitStatusUnknown,
	}

	exportedFP, err := database.GetSetting(DRKitExportedFingerprintSetting, "")
	if err != nil {
		return RecoveryKitStatus{}, fmt.Errorf("reading %s: %w", DRKitExportedFingerprintSetting, err)
	}
	currentFP, err := database.GetSetting(db.ServerKeyFingerprintSetting, "")
	if err != nil {
		return RecoveryKitStatus{}, fmt.Errorf("reading %s: %w", db.ServerKeyFingerprintSetting, err)
	}
	exportedFP = strings.TrimSpace(exportedFP)
	currentFP = strings.TrimSpace(currentFP)
	if exportedFP == "" || currentFP == "" {
		return status, nil
	}

	matches := exportedFP == currentFP
	status.MatchesCurrentServerKey = &matches
	if matches {
		status.Status = RecoveryKitStatusCurrent
	} else {
		status.Status = RecoveryKitStatusStale
	}
	return status, nil
}

// MaxRecoveryKitRequestBytes bounds the body of POST /recovery/kit, which
// carries one boolean.
const MaxRecoveryKitRequestBytes = 1024

// RecoveryKitRequest is the body of POST /recovery/kit. An empty body means
// the defaults: no Server Key.
type RecoveryKitRequest struct {
	IncludeServerKey bool `json:"include_server_key"`
}

// ParseRecoveryKitRequest decodes and validates a POST /recovery/kit body:
// one JSON object with known fields only, or nothing.
func ParseRecoveryKitRequest(body []byte) (RecoveryKitRequest, error) {
	var req RecoveryKitRequest
	if len(bytes.TrimSpace(body)) == 0 {
		return req, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, errors.New(`body must be {"include_server_key": true|false}`)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return req, errors.New("body must be a single JSON object")
	}
	return req, nil
}

type serverKeyReleaseKey struct{}

// WithServerKeyRelease marks a request as having passed the Server Key guards
// (local host and rate limit). Only the router sets it; without it the kit
// handler refuses to include vault.key, so a route registered without the
// guards fails closed.
func WithServerKeyRelease(ctx context.Context) context.Context {
	return context.WithValue(ctx, serverKeyReleaseKey{}, true)
}

func serverKeyReleased(ctx context.Context) bool {
	ok, _ := ctx.Value(serverKeyReleaseKey{}).(bool)
	return ok
}

// RecoveryKitHandler serves the Disaster Recovery Kit (#784).
type RecoveryKitHandler struct {
	db                *db.DB
	version           string
	serverKey         []byte
	hostname          func() (string, error)
	unraidVersionPath string
	now               func() time.Time
}

// NewRecoveryKitHandler creates a RecoveryKitHandler.
func NewRecoveryKitHandler(database *db.DB, version string, serverKey []byte) *RecoveryKitHandler {
	return &RecoveryKitHandler{
		db: database, version: version, serverKey: serverKey,
		hostname: os.Hostname, unraidVersionPath: "/etc/unraid-version", now: time.Now,
	}
}

// Export streams the Disaster Recovery Kit ZIP and records the export.
//
//	POST /api/v1/recovery/kit
func (h *RecoveryKitHandler) Export(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRecoveryKitRequestBytes+1))
	if err != nil || len(body) > MaxRecoveryKitRequestBytes {
		respondError(w, http.StatusBadRequest, "request body is too large")
		return
	}
	req, err := ParseRecoveryKitRequest(body)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	var includeKey []byte
	if req.IncludeServerKey {
		if !serverKeyReleased(r.Context()) {
			respondError(w, http.StatusForbidden, "vault.key can only be exported from the Vault host")
			return
		}
		if len(h.serverKey) != crypto.ServerKeySize {
			respondError(w, http.StatusServiceUnavailable, "server key is not configured")
			return
		}
		includeKey = h.serverKey
	}

	now := h.now()
	host, err := h.hostname()
	if err != nil {
		host = ""
	}
	var key []byte
	if len(h.serverKey) == crypto.ServerKeySize {
		key = h.serverKey
	}
	kit, err := drkit.Collect(r.Context(), h.db, drkit.Options{
		Now: now, Hostname: host, VaultVersion: h.version, ServerKey: key,
		UnraidVersion: drkit.ReadUnraidVersion(h.unraidVersionPath),
	})
	if err != nil {
		respondInternalError(w, fmt.Errorf("collecting the disaster recovery kit: %w", err))
		return
	}
	// Built in memory first (it is small) so a failure is a clean error, not a
	// truncated download.
	var zipped bytes.Buffer
	if err := drkit.Write(&zipped, kit, includeKey); err != nil {
		respondInternalError(w, fmt.Errorf("writing the disaster recovery kit: %w", err))
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+drkit.Filename(host, now)+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(zipped.Len()))
	w.WriteHeader(http.StatusOK)
	if n, err := w.Write(zipped.Bytes()); err != nil || n != zipped.Len() {
		// A kit the daemon could not send doesn't count as exported. A nil
		// error means the bytes were handed to the connection (or the Unraid
		// proxy), not that the browser saved the file.
		return
	}
	h.recordExport(now, includeKey != nil)
}

// recordExport, called once the daemon has sent the ZIP, notes the export for the Setup Readiness Checklist (#789) and,
// when vault.key went with it, the off-server copy that clears
// server_key_at_risk (#714). The response is already sent, so failures are
// logged.
func (h *RecoveryKitHandler) recordExport(now time.Time, keyIncluded bool) {
	if err := h.db.SetSetting(drkit.ExportedAtSetting, now.UTC().Format(time.RFC3339)); err != nil {
		log.Printf("recovery kit: recording the export: %v", err)
	}
	if len(h.serverKey) != crypto.ServerKeySize {
		if err := h.db.SetSetting(DRKitExportedFingerprintSetting, ""); err != nil {
			log.Printf("recovery kit: clearing the exported server key fingerprint: %v", err)
		}
		return
	}
	fp := crypto.ServerKeyFingerprint(h.serverKey)
	if err := h.db.SetSetting(db.ServerKeyFingerprintSetting, fp); err != nil {
		log.Printf("recovery kit: recording the server key fingerprint: %v", err)
	}
	if err := h.db.SetSetting(DRKitExportedFingerprintSetting, fp); err != nil {
		log.Printf("recovery kit: recording the exported server key fingerprint: %v", err)
	}
	if keyIncluded {
		if err := health.RecordServerKeyCopy(h.db, h.serverKey, now); err != nil {
			log.Printf("recovery kit: recording the vault.key copy: %v", err)
		}
	}
}

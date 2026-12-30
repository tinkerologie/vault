package handlers

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/config"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/drkit"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/memlimit"
	"github.com/tinkerologie/vault/internal/restorerequest"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/snapresume"
	"github.com/tinkerologie/vault/internal/tempdir"
)

type databaseSnapshotManager interface {
	SnapshotPath() string
	DefaultSnapshotPath() string
	SetSnapshotPathContext(context.Context, string) (*db.SnapshotMigration, error)
	LastSnapshot() time.Time
	RestorationSource() *db.RestorationInfo
	USBBackupEnabled() bool
	SetUSBBackupEnabledContext(context.Context, bool) db.FlushResult
	SetUSBBackupPolicy(bool)
	FlushToUSBResultContext(context.Context) db.FlushResult
	RefreshUSBBackupContext(context.Context) db.FlushResult
}

type snapshotPathCommitter interface {
	SetSnapshotPathWithCommitContext(context.Context, string, func() error) (*db.SnapshotMigration, error)
}

// SettingsHandler handles global application settings.
type SettingsHandler struct {
	db                   *db.DB
	serverKey            []byte // AES-256 key for sealing secrets at rest.
	snapshotManager      databaseSnapshotManager
	diagnosticsCollector *diagnostics.Collector
	onConfigChange       ConfigChangeHook
	onScheduleReload     ScheduleReloader
	onLogLevelChange     func(string)
	onMemoryLimitChange  func(int64)
	cfgPath              string
	logLevelMu           sync.Mutex
	apiKeyMu             sync.Mutex // Held while the API key is created, replaced or revoked.
	encryptionMu         sync.Mutex // Held while the Backup Passphrase is checked and changed.
	databaseMu           *sync.Mutex
	// probeSnapshotFS reports whether a path is on a single ZFS or btrfs
	// pool (Snapshot-and-Resume hint, #799); nil uses snapresume.Default.
	probeSnapshotFS func(path string) snapresume.Filesystem
}

// NewSettingsHandler creates a new SettingsHandler.
func NewSettingsHandler(database *db.DB, serverKey []byte) *SettingsHandler {
	return &SettingsHandler{
		db:         database,
		serverKey:  serverKey,
		cfgPath:    config.DefaultCfgPath,
		databaseMu: &sync.Mutex{},
	}
}

// SetMaintenanceLock shares StorageHandler's restore lifecycle lock so
// database location updates never race with an in-flight RestoreDB swap.
func (h *SettingsHandler) SetMaintenanceLock(mu *sync.Mutex) {
	if mu != nil {
		h.databaseMu = mu
	}
}

// SetCfgPath sets the vault.cfg path persisted by database location and USB
// shadow settings updates. Defaults to config.DefaultCfgPath when empty.
func (h *SettingsHandler) SetCfgPath(path string) {
	if path == "" {
		path = config.DefaultCfgPath
	}
	h.cfgPath = path
}

// SetSnapshotManager sets the snapshot manager used by the database info endpoint.
func (h *SettingsHandler) SetSnapshotManager(sm databaseSnapshotManager) {
	h.snapshotManager = sm
}

// SetConfigChangeHook registers a function called after settings mutations to
// flush the database to USB flash.
func (h *SettingsHandler) SetConfigChangeHook(fn ConfigChangeHook) {
	h.onConfigChange = fn
}

// SetScheduleReloadHook registers a function called to reload the scheduler
// when a setting that affects scheduling (e.g. replication_enabled) changes.
func (h *SettingsHandler) SetScheduleReloadHook(fn ScheduleReloader) {
	h.onScheduleReload = fn
}

// SetLogLevelChangeHook registers a function called when the log_level setting changes.
func (h *SettingsHandler) SetLogLevelChangeHook(fn func(string)) {
	h.onLogLevelChange = fn
}

// notifyConfigChange calls the config change hook if set.
func (h *SettingsHandler) notifyConfigChange() {
	if h.onConfigChange != nil {
		h.onConfigChange()
	}
}

// SetMemoryLimitChangeHook registers a function called with the new value
// in MiB (0 = off) when the memory_limit_mb setting changes (issue #500).
func (h *SettingsHandler) SetMemoryLimitChangeHook(fn func(int64)) {
	h.onMemoryLimitChange = fn
}

// SetDiagnosticsCollector sets the diagnostics collector for the handler.
func (h *SettingsHandler) SetDiagnosticsCollector(dc *diagnostics.Collector) {
	h.diagnosticsCollector = dc
}

// GetDiagnostics generates and returns a diagnostic bundle as a ZIP file.
//
//	GET /api/v1/settings/diagnostics
func (h *SettingsHandler) GetDiagnostics(w http.ResponseWriter, _ *http.Request) {
	if h.diagnosticsCollector == nil {
		respondError(w, http.StatusServiceUnavailable, "diagnostics not configured")
		return
	}

	bundle, err := h.diagnosticsCollector.Collect()
	if err != nil {
		respondInternalError(w, fmt.Errorf("collecting diagnostics: %w", err))
		return
	}

	zipReader, err := diagnostics.PackageAsZip(bundle)
	if err != nil {
		respondInternalError(w, fmt.Errorf("packaging diagnostics: %w", err))
		return
	}
	if closer, ok := zipReader.(io.Closer); ok {
		defer closer.Close()
	}

	date := time.Now().Format("2006-01-02")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vault-diagnostics-%s.zip"`, date))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, zipReader); err != nil {
		log.Printf("streaming diagnostics ZIP: %v", err)
	}
}

// GetDatabaseInfo returns information about the database mode and location.
//
//	GET /api/v1/settings/database
func (h *SettingsHandler) GetDatabaseInfo(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, h.databaseInfo())
}

// databaseInfo builds the database mode/location payload shared by
// GetDatabaseInfo and SetSnapshotPath, so a location change can return the
// updated state alongside the migration outcome.
func (h *SettingsHandler) databaseInfo() map[string]any {
	info := map[string]any{
		"mode":         "legacy_usb",
		"working_path": h.db.Path(),
	}

	// Include the configured snapshot path override (may be empty).
	override, _ := h.db.GetSetting("snapshot_path_override", docsmeta.DefaultFor("snapshot_path_override"))
	info["snapshot_path_override"] = override

	usbBackupEnabled, _ := h.db.GetSettingBool("usb_backup_enabled", docsmeta.DefaultBool("usb_backup_enabled"))
	if h.snapshotManager != nil {
		usbBackupEnabled = h.snapshotManager.USBBackupEnabled()
	}
	info["usb_backup_enabled"] = usbBackupEnabled

	if h.snapshotManager != nil {
		snapPath := h.snapshotManager.SnapshotPath()
		info["mode"] = "hybrid"
		info["snapshot_path"] = snapPath

		// Use in-memory timestamp if available, fall back to file mtime.
		lastSnap := h.snapshotManager.LastSnapshot()
		if fi, err := os.Stat(snapPath); err == nil {
			info["snapshot_size_bytes"] = fi.Size()
			if lastSnap.IsZero() {
				lastSnap = fi.ModTime()
			}
		}
		if !lastSnap.IsZero() {
			info["last_snapshot"] = lastSnap
		}

		// Include restoration info so the UI can display warnings.
		if ri := h.snapshotManager.RestorationSource(); ri != nil {
			info["restoration_source"] = ri.Source
			info["restoration_reason"] = ri.Reason
			if ri.Source == "usb_backup" || ri.Source == "fresh" {
				info["degraded"] = true
			}
		}
	}

	return info
}

// SetSnapshotPath sets or clears the snapshot path override and/or updates the
// Hybrid-mode USB flash shadow backup toggle.
// Changes are applied immediately — a fresh snapshot or shadow update is
// executed so that the next daemon restart sees up-to-date data.
//
//	PUT /api/v1/settings/database
func (h *SettingsHandler) SetSnapshotPath(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil || raw == nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	rawSnap, hasSnap := raw["snapshot_path"]
	rawUSB, hasUSB := raw["usb_backup_enabled"]
	if !hasSnap && !hasUSB {
		respondError(w, http.StatusBadRequest, "snapshot_path or usb_backup_enabled is required")
		return
	}

	var snapPath string
	if hasSnap {
		if bytes.Equal(bytes.TrimSpace(rawSnap), []byte("null")) {
			respondError(w, http.StatusBadRequest, "snapshot_path must be a string")
			return
		}
		if err := json.Unmarshal(rawSnap, &snapPath); err != nil {
			respondError(w, http.StatusBadRequest, "snapshot_path must be a string")
			return
		}
	}

	var usbEnabled bool
	if hasUSB {
		trimmed := bytes.TrimSpace(rawUSB)
		switch string(trimmed) {
		case "true":
			usbEnabled = true
		case "false":
			usbEnabled = false
		default:
			respondError(w, http.StatusBadRequest, "usb_backup_enabled must be a boolean")
			return
		}
		if h.snapshotManager == nil {
			respondError(w, http.StatusBadRequest, "usb_backup_enabled can only be changed in Hybrid mode")
			return
		}
	}

	if h.databaseMu == nil {
		h.databaseMu = &sync.Mutex{}
	}
	h.databaseMu.Lock()
	defer h.databaseMu.Unlock()

	if hasSnap && snapPath != "" {
		normalizedPath, err := normalizeConfigurablePath(snapPath)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		// If the path points to an existing directory, automatically append
		// the default database filename so the user can just pick a folder.
		if fi, err := os.Stat(normalizedPath); err == nil && fi.IsDir() {
			normalizedPath = filepath.Join(normalizedPath, "vault.db")
		}
		if _, err := safepath.CheckSnapshotLocation(normalizedPath); err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := db.CheckSnapshotDedupCollision(normalizedPath, h.db.DedupPath()); err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		dir := filepath.Dir(normalizedPath)
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			respondError(w, http.StatusBadRequest, "parent directory does not exist")
			return
		}
		snapPath = normalizedPath
	}

	cfgPath := h.cfgPath
	if cfgPath == "" {
		cfgPath = config.DefaultCfgPath
	}

	var (
		origCfg      []byte
		origExisted  bool
		prevDBUSB    string
		prevOverride string
	)
	if hasUSB {
		if b, err := os.ReadFile(cfgPath); err == nil { // #nosec G304 — cfgPath is DefaultCfgPath or daemon-injected cfg path
			origCfg = b
			origExisted = true
		} else if !os.IsNotExist(err) {
			respondInternalError(w, fmt.Errorf("reading vault.cfg before update: %w", err))
			return
		}
		prevDBUSB, _ = h.db.GetSetting("usb_backup_enabled", "")

		valStr := strconv.FormatBool(usbEnabled)
		if err := config.WriteCfgValue(cfgPath, config.USBBackupEnabledCfgKey, valStr); err != nil {
			respondInternalError(w, fmt.Errorf("persisting %s to vault.cfg: %w", config.USBBackupEnabledCfgKey, err))
			return
		}
		if err := h.db.SetSetting("usb_backup_enabled", valStr); err != nil {
			rollbackCfgFile(cfgPath, origCfg, origExisted)
			respondInternalError(w, err)
			return
		}
	}

	if hasSnap {
		prevOverride, _ = h.db.GetSetting("snapshot_path_override", "")
		if err := h.db.SetSetting("snapshot_path_override", snapPath); err != nil {
			if hasUSB {
				rollbackCfgFile(cfgPath, origCfg, origExisted)
				if rbErr := h.db.SetSetting("usb_backup_enabled", prevDBUSB); rbErr != nil {
					log.Printf("Warning: failed to roll back usb_backup_enabled in SQLite: %v", rbErr)
				}
			}
			respondInternalError(w, err)
			return
		}
	}

	ctx := r.Context()
	var (
		migration     *db.SnapshotMigration
		applyErr      error
		cfgPersistErr error
		usbWarning    string
	)
	commitSnapshotCfg := func() error {
		return config.WriteCfgValue(cfgPath, "SNAPSHOT_PATH", snapPath)
	}
	applySnapshotMove := func() (*db.SnapshotMigration, error) {
		if h.snapshotManager == nil {
			return nil, nil
		}
		if committer, ok := h.snapshotManager.(snapshotPathCommitter); ok {
			return committer.SetSnapshotPathWithCommitContext(ctx, snapPath, commitSnapshotCfg)
		}
		return h.snapshotManager.SetSnapshotPathContext(ctx, snapPath)
	}
	prevUSBEnabled := false
	if h.snapshotManager != nil {
		prevUSBEnabled = h.snapshotManager.USBBackupEnabled()
	}
	switch {
	case hasUSB && !hasSnap:
		res := h.snapshotManager.SetUSBBackupEnabledContext(ctx, usbEnabled)
		usbWarning = usbBackupWarningFromFlush(res, usbEnabled)
	case hasSnap && !hasUSB:
		migration, applyErr = applySnapshotMove()
	case hasSnap && hasUSB:
		if usbEnabled {
			h.snapshotManager.SetUSBBackupPolicy(true)
		}
		migration, applyErr = applySnapshotMove()
	}
	if hasSnap {
		var commitErr *db.SnapshotCommitError
		if errors.As(applyErr, &commitErr) {
			cfgPersistErr = commitErr.Err
			applyErr = nil
		} else if applyErr == nil {
			if _, ok := h.snapshotManager.(snapshotPathCommitter); !ok {
				cfgPersistErr = commitSnapshotCfg()
			}
		}

		if cfgPersistErr != nil {
			if rbErr := h.db.SetSetting("snapshot_path_override", prevOverride); rbErr != nil {
				log.Printf("Warning: failed to roll back snapshot_path_override: %v", rbErr)
			}
			if hasUSB {
				rollbackCfgFile(cfgPath, origCfg, origExisted)
				if rbErr := h.db.SetSetting("usb_backup_enabled", prevDBUSB); rbErr != nil {
					log.Printf("Warning: failed to roll back usb_backup_enabled in SQLite: %v", rbErr)
				}
				if h.snapshotManager != nil {
					h.snapshotManager.SetUSBBackupPolicy(prevUSBEnabled)
				}
			}
			respondInternalError(w, fmt.Errorf("persisting SNAPSHOT_PATH to vault.cfg: %w", cfgPersistErr))
			return
		}

		if applyErr != nil {
			log.Printf("Warning: failed to apply snapshot path change at runtime: %v", applyErr)
			if rbErr := h.db.SetSetting("snapshot_path_override", prevOverride); rbErr != nil {
				log.Printf("Warning: failed to roll back snapshot_path_override: %v", rbErr)
			} else if hasUSB && usbEnabled {
				res := h.snapshotManager.FlushToUSBResultContext(ctx)
				usbWarning = usbBackupWarningFromFlush(res, true)
			}
			if hasUSB && !usbEnabled {
				rollbackCfgFile(cfgPath, origCfg, origExisted)
				if rbErr := h.db.SetSetting("usb_backup_enabled", prevDBUSB); rbErr != nil {
					log.Printf("Warning: failed to roll back usb_backup_enabled in SQLite: %v", rbErr)
				}
			}
		} else if hasUSB && !usbEnabled {
			res := h.snapshotManager.SetUSBBackupEnabledContext(ctx, false)
			usbWarning = usbBackupWarningFromFlush(res, false)
		} else if hasUSB && usbEnabled {
			res := h.snapshotManager.RefreshUSBBackupContext(ctx)
			usbWarning = usbBackupWarningFromFlush(res, true)
		}
	}
	if usbWarning != "" {
		log.Printf("Warning: %s", usbWarning)
	}

	h.notifyConfigChange()

	// Report the migration / USB shadow outcome alongside the updated state.
	info := h.databaseInfo()
	switch {
	case applyErr != nil:
		info["migration"] = &db.SnapshotMigration{
			To:      snapPath,
			Warning: "the database could not be written to the new location; it remains at the previous one",
		}
	case migration != nil:
		info["migration"] = migration
	}
	if usbWarning != "" {
		info["usb_backup_warning"] = usbWarning
	}
	respondJSON(w, http.StatusOK, info)
}

func rollbackCfgFile(cfgPath string, origCfg []byte, origExisted bool) {
	if !origExisted {
		if err := os.Remove(cfgPath); err != nil && !os.IsNotExist(err) {
			log.Printf("Warning: failed to remove vault.cfg during rollback: %v", err)
		}
		return
	}
	if err := os.WriteFile(cfgPath, origCfg, 0o600); err != nil { // #nosec G703 — cfgPath is DefaultCfgPath or daemon-injected cfg path
		log.Printf("Warning: failed to restore vault.cfg during rollback: %v", err)
	}
}

func usbBackupWarningFromFlush(res db.FlushResult, enabling bool) string {
	if !enabling {
		if res.ShadowErr != nil {
			return fmt.Sprintf("USB Database Shadow was disabled, but removing existing shadow files failed: %v", res.ShadowErr)
		}
		return ""
	}
	switch res.ShadowOutcome {
	case db.USBShadowSkipped:
		if res.ShadowReason != "" {
			return "USB Database Shadow enabled, but immediate shadow copy was skipped: " + res.ShadowReason
		}
		return "USB Database Shadow enabled, but immediate shadow copy was skipped"
	case db.USBShadowFailed:
		return fmt.Sprintf("USB Database Shadow enabled, but immediate shadow refresh failed: %v", res.ShadowErr)
	default:
		return ""
	}
}

// List returns all settings as a JSON object.
// Sensitive keys (hashes, sealed values) are excluded from the response.
func (h *SettingsHandler) List(w http.ResponseWriter, r *http.Request) {
	settings, err := h.db.GetAllSettings()
	if err != nil {
		respondInternalError(w, err)
		return
	}

	// Provide defaults for known settings if not yet stored.
	defaults := map[string]string{
		"container_backup_enabled": "true",
		"vm_backup_enabled":        "true",
		"folder_backup_enabled":    "true",
		"flash_backup_enabled":     "true",
		"memory_limit_mb":          docsmeta.DefaultFor("memory_limit_mb"),
		// Restore Drill throwaway container limits (#794).
		drill.SettingContainerMemoryMiB:     docsmeta.DefaultFor(drill.SettingContainerMemoryMiB),
		drill.SettingContainerTimeoutMinute: docsmeta.DefaultFor(drill.SettingContainerTimeoutMinute),
		// Restore Drills on or off (#855).
		drill.SettingEnabled: docsmeta.DefaultFor(drill.SettingEnabled),
	}
	for k, v := range defaults {
		if _, ok := settings[k]; !ok {
			settings[k] = v
		}
	}

	// Remove sensitive keys from the response.
	for _, key := range sensitiveSettingKeys {
		delete(settings, key)
	}
	for key := range settings {
		if strings.HasPrefix(key, db.DedupEscrowConfirmedPrefix) {
			delete(settings, key)
		}
	}
	delete(settings, db.DiscordBackupMuteMigrationKey)
	delete(settings, db.NotificationChannelsMigrationKey)
	delete(settings, db.PBSServerIDSetting)
	for key := range retiredSettingKeys {
		delete(settings, key)
	}

	respondJSON(w, http.StatusOK, settings)
}

// sensitiveSettingKeys are setting keys that must never be returned in API responses.
var sensitiveSettingKeys = []string{
	"encryption_passphrase",
	"encryption_passphrase_hash",
	"encryption_passphrase_sealed",
	"api_key_hash",
	"api_key_sealed",
}

// retiredSettingKeys were replaced by Notification Channels (#783 / ADR 0015).
// Upgrades migrate them once; writes are refused so a stale client cannot
// believe it changed an alert that Vault no longer reads.
var retiredSettingKeys = map[string]bool{
	"notifications_enabled":   true,
	"discord_webhook_url":     true,
	"discord_notify_on":       true,
	"discord_bot_username":    true,
	"discord_bot_avatar_url":  true,
	"discord_mention_role_id": true,
	"discord_mention_on":      true,
}

// protectedSettingKeys are keys that cannot be modified via the generic Update
// endpoint. They must be managed through their dedicated handlers.
var protectedSettingKeys = map[string]bool{
	"api_key_hash":                      true,
	"api_key_sealed":                    true,
	"encryption_passphrase":             true,
	"encryption_passphrase_hash":        true,
	"encryption_passphrase_sealed":      true,
	db.DiscordBackupMuteMigrationKey:    true,
	db.NotificationChannelsMigrationKey: true,
	// Path settings are validated by PUT /settings/database, /settings/staging
	// and /settings/appdata. Later code treats them as authorized locations.
	"snapshot_path_override": true,
	"usb_backup_enabled":     true,
	"staging_dir_override":   true,
	"appdata_path":           true,
	// The vault.key copy record and the loaded key's fingerprint are written
	// only by the download, the acknowledge endpoint and daemon start-up (#714).
	health.ServerKeySavedSetting:   true,
	db.ServerKeyFingerprintSetting: true,
	// The PBS Backup Groups of this server start with it (#1119).
	db.PBSServerIDSetting: true,
	// Written only by a Disaster Recovery Kit export (#784).
	drkit.ExportedAtSetting: true,
	// Written only by the health summary when every checklist step is met (#789).
	health.SetupChecklistCompletedSetting: true,
}

// Update accepts a JSON object of key-value pairs and upserts them.
func (h *SettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	var incoming map[string]string
	if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	for k := range incoming {
		if retiredSettingKeys[k] {
			respondError(w, http.StatusBadRequest, "setting "+k+" was replaced by Notification Channels: use /api/v1/notifications/channels")
			return
		}
		if protectedSettingKeys[k] || strings.HasPrefix(k, db.SFTPHostKeyPinPrefix) || strings.HasPrefix(k, db.DedupEscrowConfirmedPrefix) {
			respondError(w, http.StatusBadRequest, "cannot modify protected setting: "+k)
			return
		}
	}

	for _, k := range slices.Sorted(maps.Keys(incoming)) {
		rule, known := settingRules[k]
		if !known {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("unknown setting %q", k))
			return
		}
		v, err := rule(incoming[k])
		if err != nil {
			respondError(w, http.StatusBadRequest, k+" "+err.Error())
			return
		}
		incoming[k] = v
	}

	h.logLevelMu.Lock()
	for k, v := range incoming {
		if err := h.db.SetSetting(k, v); err != nil {
			h.logLevelMu.Unlock()
			respondInternalError(w, err)
			return
		}
	}

	if _, ok := incoming["replication_enabled"]; ok && h.onScheduleReload != nil {
		if err := h.onScheduleReload(); err != nil {
			log.Printf("settings: scheduler reload after replication_enabled change failed: %v", err)
		}
	}

	if v, ok := incoming["log_level"]; ok && h.onLogLevelChange != nil {
		h.onLogLevelChange(v)
	}
	if v, ok := incoming["memory_limit_mb"]; ok && h.onMemoryLimitChange != nil {
		mb, _ := memlimit.ParseMB(v) // Its rule has already accepted it.
		h.onMemoryLimitChange(mb)
	}
	h.logLevelMu.Unlock()

	// Return the full settings object.
	h.notifyConfigChange()
	h.List(w, r)
}

// Codes for a refused Backup Passphrase change (#1068).
const (
	codeCurrentPassphraseRequired = "current_passphrase_required"
	codeCurrentPassphraseWrong    = "current_passphrase_wrong"
)

// SetEncryption sets the global encryption passphrase, or removes it when the
// passphrase is empty. The passphrase is stored as a bcrypt hash (for
// verification) and sealed with the server key (for the runner to use). No
// plaintext is stored.
//
// Once a passphrase is set, a request that doesn't come from the Vault host
// must also send current_passphrase: an API key can't read the passphrase, so
// it must not be enough to destroy Vault's copy either (#1068).
//
//	POST /api/v1/settings/encryption
func (h *SettingsHandler) SetEncryption(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Passphrase        string `json:"passphrase"`
		CurrentPassphrase string `json:"current_passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	// Held from the check to the write, so a passphrase set in between can't
	// be replaced by a request that was checked before it existed.
	h.encryptionMu.Lock()
	defer h.encryptionMu.Unlock()

	if !restorerequest.PrincipalFrom(r.Context()).LocalReview {
		configured, matches, err := h.checkCurrentPassphrase(req.CurrentPassphrase)
		if err != nil {
			respondInternalError(w, err)
			return
		}
		if configured && req.CurrentPassphrase == "" {
			respondJSON(w, http.StatusForbidden, map[string]string{
				"error": "send the current Backup Passphrase as current_passphrase, or make this change from the Vault host",
				"code":  codeCurrentPassphraseRequired,
			})
			return
		}
		if configured && !matches {
			respondJSON(w, http.StatusForbidden, map[string]string{
				"error": "the current Backup Passphrase is wrong",
				"code":  codeCurrentPassphraseWrong,
			})
			return
		}
	}

	if req.Passphrase == "" {
		// Disable encryption: clear hash, sealed value, and any legacy plaintext.
		if err := h.storePassphrase("", ""); err != nil {
			respondInternalError(w, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{
			"encryption_enabled": false,
			"message":            "encryption disabled",
		})
		return
	}

	if err := crypto.CheckPassphraseStrength(req.Passphrase); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	hash, err := crypto.HashPassphrase(req.Passphrase)
	if err != nil {
		respondInternalError(w, err)
		return
	}

	// Seal the passphrase at rest using the server key.
	sealed := ""
	if len(h.serverKey) > 0 {
		sealed, err = crypto.Seal(h.serverKey, req.Passphrase)
		if err != nil {
			respondInternalError(w, fmt.Errorf("sealing passphrase: %w", err))
			return
		}
	}
	if err := h.storePassphrase(hash, sealed); err != nil {
		respondInternalError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"encryption_enabled": true,
		"message":            "encryption passphrase set",
	})
}

// storePassphrase replaces the stored passphrase as one change, and clears any
// legacy plaintext.
func (h *SettingsHandler) storePassphrase(hash, sealed string) error {
	return h.db.SetSettings(map[string]string{
		"encryption_passphrase_hash":   hash,
		"encryption_passphrase_sealed": sealed,
		"encryption_passphrase":        "",
	})
}

// checkCurrentPassphrase reports whether any form of the Backup Passphrase is
// stored, and whether given matches it. Databases from before the hash existed
// hold only a sealed or plaintext passphrase. One that this server's key can't
// open matches nothing.
func (h *SettingsHandler) checkCurrentPassphrase(given string) (configured, matches bool, err error) {
	var hash, sealed, legacy string
	for key, value := range map[string]*string{
		"encryption_passphrase_hash":   &hash,
		"encryption_passphrase_sealed": &sealed,
		"encryption_passphrase":        &legacy,
	} {
		if *value, err = h.db.GetSetting(key, docsmeta.DefaultFor(key)); err != nil {
			return false, false, fmt.Errorf("reading the stored passphrase: %w", err)
		}
	}
	switch {
	case hash != "":
		return true, crypto.VerifyPassphrase(given, hash) == nil, nil
	case sealed != "":
		current, unsealErr := crypto.Unseal(h.serverKey, sealed)
		return true, unsealErr == nil && subtle.ConstantTimeCompare([]byte(given), []byte(current)) == 1, nil
	default:
		return legacy != "", subtle.ConstantTimeCompare([]byte(given), []byte(legacy)) == 1, nil
	}
}

// VerifyEncryption verifies a passphrase against the stored hash.
//
//	POST /api/v1/settings/encryption/verify
func (h *SettingsHandler) VerifyEncryption(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	hash, _ := h.db.GetSetting("encryption_passphrase_hash", docsmeta.DefaultFor("encryption_passphrase_hash"))
	if hash == "" {
		respondJSON(w, http.StatusOK, map[string]any{
			"valid":   false,
			"message": "no encryption passphrase configured",
		})
		return
	}

	if err := crypto.VerifyPassphrase(req.Passphrase, hash); err != nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"valid":   false,
			"message": "passphrase does not match",
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"valid":   true,
		"message": "passphrase verified",
	})
}

// GetEncryptionStatus returns whether encryption is configured.
//
//	GET /api/v1/settings/encryption
func (h *SettingsHandler) GetEncryptionStatus(w http.ResponseWriter, _ *http.Request) {
	hash, _ := h.db.GetSetting("encryption_passphrase_hash", docsmeta.DefaultFor("encryption_passphrase_hash"))
	respondJSON(w, http.StatusOK, map[string]any{
		"encryption_enabled": hash != "",
	})
}

// GetServerKey downloads the server key (vault.key) so it can be kept off the
// server (issue #451). Dedup destinations are sealed with it; without it, or
// a backup passphrase that was set when their last backup ran, they cannot
// be read after the server is lost. The raw 32-byte file is returned, the
// same format vault.key has on disk, so it can be copied back as-is. The key
// is never logged.
func (h *SettingsHandler) GetServerKey(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if len(h.serverKey) != crypto.ServerKeySize {
		respondError(w, http.StatusServiceUnavailable, "server key is not configured")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="vault.key"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(h.serverKey)))
	w.WriteHeader(http.StatusOK)
	n, err := w.Write(h.serverKey)
	if err != nil || n != len(h.serverKey) {
		return
	}
	// The Dashboard and Disaster Recovery stop warning that vault.key exists
	// only on this server once a copy has been sent (#714). A download that
	// never reached the client doesn't count.
	if err := health.RecordServerKeyCopy(h.db, h.serverKey, time.Now()); err != nil {
		log.Printf("settings: recording the vault.key download: %v", err)
	}
}

// AcknowledgeServerKey records the operator's confirmation that a copy of
// this vault.key is kept off the server, clearing the Dashboard and Disaster
// Recovery caution for this key only (#714).
//
//	POST /api/v1/settings/server-key/acknowledge
func (h *SettingsHandler) AcknowledgeServerKey(w http.ResponseWriter, _ *http.Request) {
	if len(h.serverKey) != crypto.ServerKeySize {
		respondError(w, http.StatusServiceUnavailable, "server key is not configured")
		return
	}
	if err := health.RecordServerKeyCopy(h.db, h.serverKey, time.Now()); err != nil {
		respondInternalError(w, fmt.Errorf("recording the vault.key copy: %w", err))
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"acknowledged": true})
}

// GetEncryptionPassphrase returns the recoverable encryption passphrase.
//
//	GET /api/v1/settings/encryption/passphrase
func (h *SettingsHandler) GetEncryptionPassphrase(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	sealed, _ := h.db.GetSetting("encryption_passphrase_sealed", docsmeta.DefaultFor("encryption_passphrase_sealed"))
	if sealed != "" {
		if len(h.serverKey) == 0 {
			respondInternalError(w, fmt.Errorf("server key is not configured"))
			return
		}

		passphrase, err := crypto.Unseal(h.serverKey, sealed)
		if err != nil {
			respondInternalError(w, fmt.Errorf("unsealing passphrase: %w", err))
			return
		}

		respondJSON(w, http.StatusOK, map[string]string{"passphrase": passphrase})
		return
	}

	legacyPassphrase, _ := h.db.GetSetting("encryption_passphrase", docsmeta.DefaultFor("encryption_passphrase"))
	if legacyPassphrase != "" {
		respondJSON(w, http.StatusOK, map[string]string{"passphrase": legacyPassphrase})
		return
	}

	respondError(w, http.StatusNotFound, "encryption passphrase not configured")
}

// GetStagingInfo returns info about the current staging directory.
func (h *SettingsHandler) GetStagingInfo(w http.ResponseWriter, r *http.Request) {
	override, _ := h.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	dests, err := h.db.ListStorageDestinations()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	configs := make([]tempdir.StorageConfig, len(dests))
	for i, d := range dests {
		configs[i] = tempdir.StorageConfig{Type: d.Type, Config: d.Config, StageBeside: d.StageBesideDestination}
	}
	info := tempdir.ResolveInfo(configs, override)
	respondJSON(w, http.StatusOK, info)
}

// SetStagingOverride sets or clears the staging directory override.
func (h *SettingsHandler) SetStagingOverride(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Override string `json:"override"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	if req.Override != "" {
		normalizedPath, err := normalizeConfigurablePath(req.Override)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !safepath.ResolvesUnderRoots(normalizedPath, configurablePathRoots) {
			respondError(w, http.StatusBadRequest, "path must not lead outside approved roots through a symlink")
			return
		}
		if fi, err := os.Stat(normalizedPath); err != nil || !fi.IsDir() {
			respondError(w, http.StatusBadRequest, "path does not exist or is not a directory")
			return
		}
		req.Override = normalizedPath
	}

	if err := h.db.SetSetting("staging_dir_override", req.Override); err != nil {
		respondInternalError(w, err)
		return
	}

	// Return updated staging info.
	h.notifyConfigChange()
	h.GetStagingInfo(w, r)
}

// GetAppdataPath returns the configured appdata path and its default.
//
//	GET /api/v1/settings/appdata
//
// snapshot_filesystem is "zfs" or "btrfs" when the appdata path sits on a
// single ZFS or btrfs pool, so the Job editor can suggest
// Snapshot-and-Resume; "" otherwise. The probe only reads (statfs, xattr,
// mount table) and runs no command.
func (h *SettingsHandler) GetAppdataPath(w http.ResponseWriter, _ *http.Request) {
	current, _ := h.db.GetSetting("appdata_path", docsmeta.DefaultFor("appdata_path"))
	probe := h.probeSnapshotFS
	if probe == nil {
		probe = snapresume.Default.ProbeFilesystem
	}
	respondJSON(w, http.StatusOK, map[string]string{
		"path":                current,
		"default":             docsmeta.DefaultFor("appdata_path"),
		"snapshot_filesystem": string(probe(current)),
	})
}

// SetAppdataPath sets or resets the global appdata path.
//
//	PUT /api/v1/settings/appdata
func (h *SettingsHandler) SetAppdataPath(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	path := strings.TrimSpace(req.Path)
	if path == "" {
		path = docsmeta.DefaultFor("appdata_path")
	} else {
		normalizedPath, err := normalizeConfigurablePath(path)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		resolvedPath := normalizedPath
		if target, err := filepath.EvalSymlinks(normalizedPath); err == nil {
			resolvedPath = target
		}
		if resolvedPath == "/" || resolvedPath == "/mnt" || resolvedPath == "/mnt/user" || resolvedPath == "/mnt/cache" ||
			normalizedPath == "/" || normalizedPath == "/mnt" || normalizedPath == "/mnt/user" || normalizedPath == "/mnt/cache" {
			respondError(w, http.StatusBadRequest, "path cannot be root, /mnt, /mnt/user, or /mnt/cache")
			return
		}
		for _, prefix := range []string{"/dev", "/proc", "/sys", "/run"} {
			if resolvedPath == prefix || strings.HasPrefix(resolvedPath, prefix+"/") ||
				normalizedPath == prefix || strings.HasPrefix(normalizedPath, prefix+"/") {
				respondError(w, http.StatusBadRequest, "device and virtual filesystem paths are not allowed as appdata path")
				return
			}
		}
		if rest := strings.TrimPrefix(resolvedPath, "/mnt/disk"); rest != resolvedPath && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			respondError(w, http.StatusBadRequest, "direct disk paths are not allowed as appdata path")
			return
		}
		if !safepath.ResolvesUnderRoots(normalizedPath, configurablePathRoots) {
			respondError(w, http.StatusBadRequest, "path must not lead outside approved roots through a symlink")
			return
		}
		if rest := strings.TrimPrefix(normalizedPath, "/mnt/disk"); rest != normalizedPath && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			respondError(w, http.StatusBadRequest, "direct disk paths are not allowed as appdata path")
			return
		}
		if fi, err := os.Stat(resolvedPath); err != nil || !fi.IsDir() {
			respondError(w, http.StatusBadRequest, "path does not exist or is not a directory")
			return
		}
		path = normalizedPath
	}

	if err := h.db.SetSetting("appdata_path", path); err != nil {
		respondInternalError(w, err)
		return
	}

	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, map[string]string{
		"path":    path,
		"default": docsmeta.DefaultFor("appdata_path"),
	})
}

// GetAPIKeyStatus returns whether an API key has been configured.
//
//	GET /api/v1/settings/api-key
func (h *SettingsHandler) GetAPIKeyStatus(w http.ResponseWriter, _ *http.Request) {
	hash, _ := h.db.GetSetting("api_key_hash", docsmeta.DefaultFor("api_key_hash"))
	respondJSON(w, http.StatusOK, map[string]any{
		"enabled": hash != "",
	})
}

// GenerateAPIKey creates the first API key. It refuses to replace a key that
// exists, since every client that uses it would lose access: RotateAPIKey does
// that on purpose. Subsequent reads use GetAPIKey.
//
//	POST /api/v1/settings/api-key/generate
func (h *SettingsHandler) GenerateAPIKey(w http.ResponseWriter, _ *http.Request) {
	h.apiKeyMu.Lock()
	defer h.apiKeyMu.Unlock()
	hash, err := h.db.GetSetting("api_key_hash", docsmeta.DefaultFor("api_key_hash"))
	if err != nil {
		respondInternalError(w, fmt.Errorf("reading API key hash: %w", err))
		return
	}
	if hash != "" {
		respondError(w, http.StatusConflict, "an API key already exists — rotate it to replace it")
		return
	}
	h.issueAPIKey(w)
}

// issueAPIKey stores a new API key sealed + hashed and responds with it. The
// caller holds apiKeyMu.
func (h *SettingsHandler) issueAPIKey(w http.ResponseWriter) {
	key, err := crypto.GenerateAPIKey()
	if err != nil {
		respondInternalError(w, fmt.Errorf("generating API key: %w", err))
		return
	}

	hash, err := crypto.HashPassphrase(key)
	if err != nil {
		respondInternalError(w, fmt.Errorf("hashing API key: %w", err))
		return
	}

	if len(h.serverKey) == 0 {
		respondInternalError(w, fmt.Errorf("server key is not configured"))
		return
	}

	sealed, err := crypto.Seal(h.serverKey, key)
	if err != nil {
		respondInternalError(w, fmt.Errorf("sealing API key: %w", err))
		return
	}

	// Write sealed key first so that if the hash write fails no auth is
	// enabled yet, avoiding a state where remote clients get locked out.
	if err := h.db.SetSetting("api_key_sealed", sealed); err != nil {
		respondInternalError(w, fmt.Errorf("storing sealed API key: %w", err))
		return
	}
	if err := h.db.SetSetting("api_key_hash", hash); err != nil {
		// Roll back the sealed value to avoid a dangling sealed key.
		_ = h.db.SetSetting("api_key_sealed", "")
		respondInternalError(w, fmt.Errorf("storing API key hash: %w", err))
		return
	}

	h.notifyConfigChange()
	w.Header().Set("Cache-Control", "no-store")
	respondJSON(w, http.StatusCreated, map[string]string{
		"api_key": key,
		"message": "API key generated — you can reveal it later from Settings › Security",
	})
}

// GetAPIKey returns the stored API key by unsealing it. This allows the
// user to view/copy the key from the Settings UI.
//
//	GET /api/v1/settings/api-key/key
func (h *SettingsHandler) GetAPIKey(w http.ResponseWriter, _ *http.Request) {
	sealed, _ := h.db.GetSetting("api_key_sealed", docsmeta.DefaultFor("api_key_sealed"))
	if sealed == "" {
		respondError(w, http.StatusNotFound, "no API key configured")
		return
	}

	if len(h.serverKey) == 0 {
		respondInternalError(w, fmt.Errorf("server key is not configured"))
		return
	}

	key, err := crypto.Unseal(h.serverKey, sealed)
	if err != nil {
		respondInternalError(w, fmt.Errorf("unsealing API key: %w", err))
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	respondJSON(w, http.StatusOK, map[string]string{"api_key": key})
}

// RotateAPIKey replaces the existing API key with a new random one.
//
//	POST /api/v1/settings/api-key/rotate
func (h *SettingsHandler) RotateAPIKey(w http.ResponseWriter, _ *http.Request) {
	h.apiKeyMu.Lock()
	defer h.apiKeyMu.Unlock()
	// Verify an existing key is set.
	hash, _ := h.db.GetSetting("api_key_hash", docsmeta.DefaultFor("api_key_hash"))
	if hash == "" {
		respondError(w, http.StatusBadRequest, "no existing API key to rotate — generate one first")
		return
	}

	h.issueAPIKey(w)
}

// RevokeAPIKey removes the stored API key. Remote callers are then refused until
// a new key is generated.
//
//	DELETE /api/v1/settings/api-key
func (h *SettingsHandler) RevokeAPIKey(w http.ResponseWriter, _ *http.Request) {
	h.apiKeyMu.Lock()
	defer h.apiKeyMu.Unlock()
	if err := h.db.SetSetting("api_key_hash", ""); err != nil {
		respondInternalError(w, fmt.Errorf("clearing API key hash: %w", err))
		return
	}
	if err := h.db.SetSetting("api_key_sealed", ""); err != nil {
		respondInternalError(w, fmt.Errorf("clearing sealed API key: %w", err))
		return
	}

	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, map[string]string{
		"message": "API key revoked — remote access is disabled until a new key is generated",
	})
}

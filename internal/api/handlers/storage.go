package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

type StorageHandler struct {
	db             *db.DB
	runner         *runner.Runner
	serverKey      []byte
	schedReload    ScheduleReloader
	onConfigChange ConfigChangeHook

	// restoreMu serializes RestoreDB: the close→swap→reopen sequence must
	// never run concurrently. A field (not package-level) so this package's
	// parallel tests with separate handlers don't contend. Production shares
	// this instance with RecoveryHandler.PathRemap via MaintenanceLock so a
	// remap can never commit mid-swap and be lost.
	restoreMu sync.Mutex
}

// RewrapDedupKeys makes this server's dedup destinations openable with its
// own vault.key after a recovery onto a server whose key differs (#451). The
// Recovery wizard calls it after restoring the database, with the backup
// passphrase. A destination this server's key already opens is untouched;
// otherwise its master key is recovered through the passphrase escrow and
// re-sealed. With an empty passphrase nothing is written and the response
// only reports which destinations are locked.
func (h *StorageHandler) RewrapDedupKeys(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			respondError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	if h.runner == nil {
		respondError(w, http.StatusServiceUnavailable, "runner not configured")
		return
	}
	results, err := h.runner.RewrapDedupKeysContext(r.Context(), req.Passphrase)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if results == nil {
		results = []runner.DedupKeyResult{}
	}
	respondJSON(w, http.StatusOK, map[string]any{"destinations": results})
}

// MaintenanceLock exposes the restore lifecycle lock so other handlers
// (PathRemap) can coordinate with in-flight database restores.
func (h *StorageHandler) MaintenanceLock() *sync.Mutex {
	return &h.restoreMu
}

// NewStorageHandler creates a storage destinations handler. serverKey is
// used to re-seal the encryption passphrase after a database restore.
func NewStorageHandler(database *db.DB, r *runner.Runner, serverKey []byte) *StorageHandler {
	return &StorageHandler{db: database, runner: r, serverKey: serverKey}
}

// SetScheduleReloadHook installs the scheduler reload used after a DB restore.
func (h *StorageHandler) SetScheduleReloadHook(reload ScheduleReloader) {
	h.schedReload = reload
}

// SetConfigChangeHook registers a function called after storage mutations
// (typically used by the daemon to flush the DB snapshot to USB flash).
func (h *StorageHandler) SetConfigChangeHook(fn ConfigChangeHook) {
	h.onConfigChange = fn
}

// notifyConfigChange invokes the persistence hook if one is registered.
func (h *StorageHandler) notifyConfigChange() {
	if h.onConfigChange != nil {
		h.onConfigChange()
	}
}

// broadcastConfigChange sends a `config_changed` WebSocket event so that
// dashboards / 3-2-1 compliance widgets re-fetch derived state without
// requiring a full page reload. Safe to call when the runner is nil
// (e.g., in tests).
func (h *StorageHandler) broadcastConfigChange(entity string) {
	if h.runner == nil {
		return
	}
	h.runner.Broadcast(map[string]any{
		"type":   "config_changed",
		"entity": entity,
	})
}

func (h *StorageHandler) List(w http.ResponseWriter, r *http.Request) {
	dests, err := h.db.ListStorageDestinations()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	out := make([]map[string]any, len(dests))
	for i, d := range dests {
		out[i] = storageResponseWithCapacity(d)
	}
	respondJSON(w, http.StatusOK, out)
}

func (h *StorageHandler) Create(w http.ResponseWriter, r *http.Request) {
	var dest db.StorageDestination
	if err := json.NewDecoder(r.Body).Decode(&dest); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	dest.Name = strings.TrimSpace(dest.Name)
	dest.Type = strings.TrimSpace(dest.Type)
	if dest.Name == "" {
		respondError(w, http.StatusBadRequest, "name is required")
		return
	}
	if dest.Type == "" {
		respondError(w, http.StatusBadRequest, "type is required")
		return
	}
	if dest.StageBesideDestination && dest.Type != "local" {
		respondError(w, http.StatusBadRequest, "stage_beside_destination is only supported for local storage destinations")
		return
	}
	// Validate the config can construct a working adapter before persisting.
	// Catches typos like type:"bogus", empty configs, malformed JSON in the
	// config blob, and other misconfigurations that would otherwise sit in
	// the dropdown as a permanently-broken destination.
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	storage.CloseAdapter(adapter)

	if err := runner.CheckDedupLocation(h.db, dest); err != nil {
		respondDedupLocationError(w, err)
		return
	}

	id, err := h.db.CreateStorageDestination(dest)
	if err != nil {
		respondWriteError(w, err, "storage destination")
		return
	}
	// Re-fetch the row so the response includes server-assigned timestamps
	// and the canonical, redacted config blob (never the plaintext one the
	// caller just sent — would leak passwords and S3 secret keys via the
	// response body even though Get redacts).
	saved, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusCreated, storageResponseWithCapacity(saved))
	h.broadcastConfigChange("storage")
	h.notifyConfigChange()
}

func respondDedupLocationError(w http.ResponseWriter, err error) {
	if errors.Is(err, runner.ErrDedupLocationShared) {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	respondInternalError(w, err)
}

func (h *StorageHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	respondJSON(w, http.StatusOK, storageResponseWithCapacity(dest))
}

func (h *StorageHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	existing, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	if existing.IsReadOnlyLegacy() {
		respondError(w, http.StatusConflict, "read-only legacy storage destinations cannot be modified")
		return
	}
	// Decode into a partial payload so we can distinguish "field omitted"
	// from "field explicitly set to empty". Previously the handler decoded
	// into a zero-valued db.StorageDestination and wrote the whole row,
	// which silently blanked name/type/dedup_enabled when the caller sent a
	// partial body (e.g. {config:"..."}) — orphaning every job that pointed
	// at the destination. dest.Type and dest.DedupEnabled are immutable
	// after creation; we reject attempts to change them rather than
	// silently ignore.
	var patch struct {
		Name                   *string `json:"name"`
		Type                   *string `json:"type"`
		Config                 *string `json:"config"`
		DedupEnabled           *bool   `json:"dedup_enabled"`
		BackupDatabaseEnabled  *bool   `json:"backup_database_enabled"`
		StageBesideDestination *bool   `json:"stage_beside_destination"`
		HealthCheckOnDemand    *bool   `json:"health_check_on_demand"`
		// Raw so null (clear the override) differs from an omitted field.
		CountsAsOffsite json.RawMessage `json:"counts_as_offsite"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if patch.Type != nil && strings.TrimSpace(*patch.Type) != existing.Type {
		respondError(w, http.StatusBadRequest, "type cannot be changed after creation")
		return
	}
	if patch.DedupEnabled != nil && *patch.DedupEnabled != existing.DedupEnabled {
		respondError(w, http.StatusBadRequest, "dedup_enabled cannot be changed after creation")
		return
	}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			respondError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		existing.Name = name
	}
	if patch.Config != nil {
		// Reads never return sealed values, so one in a request is not ours to
		// keep: it would be stored as if it were already encrypted.
		if credentials.IsLocked(*patch.Config) {
			respondError(w, http.StatusBadRequest, "config must not contain sealed values")
			return
		}
		// The edit modal round-trips secrets as the "••••••••" marker. Keep the
		// stored value for those, unless the edit moves the destination, which
		// would hand the stored secret to the new server.
		merged, mErr := credentials.MergeStorageEdit(existing.Type, existing.Type, *patch.Config, existing.Config)
		if mErr != nil {
			respondError(w, http.StatusBadRequest, mErr.Error())
			return
		}
		before := existing
		existing.Config = merged
		// Re-validate; the user may have broken the config blob. Secrets that
		// stay locked don't block saving other fields.
		if err := storage.ValidateConfig(existing.Type, existing.Config); err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !runner.SameStorageLocation(before, existing) {
			if err := runner.CheckDedupLocation(h.db, existing); err != nil {
				respondDedupLocationError(w, err)
				return
			}
		}
	}
	if patch.BackupDatabaseEnabled != nil {
		existing.BackupDatabaseEnabled = *patch.BackupDatabaseEnabled
	}
	if patch.StageBesideDestination != nil {
		if *patch.StageBesideDestination && existing.Type != "local" {
			respondError(w, http.StatusBadRequest, "stage_beside_destination is only supported for local storage destinations")
			return
		}
		existing.StageBesideDestination = *patch.StageBesideDestination
	}
	if patch.CountsAsOffsite != nil {
		override, ok := parseOffsiteOverride(patch.CountsAsOffsite)
		if !ok {
			respondError(w, http.StatusBadRequest, "counts_as_offsite must be true, false or null")
			return
		}
		existing.CountsAsOffsite = override
	}
	if patch.HealthCheckOnDemand != nil {
		// Switching it on also clears the periodic check's stale failure
		// and breaker, atomically (#961).
		existing.HealthCheckOnDemand = *patch.HealthCheckOnDemand
	}
	if err := h.db.UpdateStorageDestination(existing); err != nil {
		respondWriteError(w, err, "storage destination")
		return
	}
	saved, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, storageResponseWithCapacity(saved))
	h.broadcastConfigChange("storage")
	h.notifyConfigChange()
}

// Delete handles DELETE /api/v1/storage/{id}. With force=true, dependent jobs
// are disabled first. With deleteFiles=true, Vault-managed backup data is
// removed before the record: the request fails without deleting anything
// when cleanup cannot run, and reports cleanup_error on a partial cleanup.
func (h *StorageHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if existing, err := h.db.GetStorageDestination(id); err == nil && existing.IsReadOnlyLegacy() {
		respondError(w, http.StatusConflict, "read-only legacy storage destinations cannot be deleted")
		return
	} else if err != nil && !errors.Is(err, db.ErrNotFound) {
		respondInternalError(w, err)
		return
	}

	// Check for dependent jobs (Primary vs Secondary-only, #803 / ADR 0014).
	jobCount, err := h.db.CountJobsByStorageDestID(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	secondaryCount, err := h.db.CountSecondaryJobsByStorageDestID(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	// Restore Points stored here become unrestorable once the Destination is
	// gone, even when no Job targets it any more (#857).
	pointCount, err := h.db.CountRestorePointsByStorageDestID(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	// Refuse before the destructive file cleanup below; the delete re-checks
	// inside its own transaction in any case.
	force := r.URL.Query().Get("force") == "true"
	deleteFiles := r.URL.Query().Get("deleteFiles") == "true"
	if (jobCount > 0 || pointCount > 0) && !force && deleteFiles {
		respondStorageInUse(w, jobCount, secondaryCount, pointCount)
		return
	}

	// Claim the Destination exclusively (ADR 0006) for the whole delete, file
	// cleanup included, so no Backup Run, import or replication sync can use
	// it or record a Restore Point on it while it goes away (#857).
	release, claimed := maintlock.TryExclusiveDestination(h.db, id)
	if !claimed {
		respondError(w, http.StatusConflict, "storage destination is in use by a backup, import or maintenance task; try again when it finishes")
		return
	}
	defer release()

	// Optionally delete backup files from storage. The cleanup removes only
	// Vault-managed restore points (#514). When it cannot run at all (the
	// destination is missing or its config is invalid, such as an unsafe
	// local root) the request fails before the record is deleted, so the
	// user can retry with "Keep backup files". A partial cleanup still
	// deletes the record and reports cleanup_error instead of success.
	var cleanupErr error
	if deleteFiles {
		dest, err := h.db.GetStorageDestination(id)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				respondError(w, http.StatusNotFound, "not found")
				return
			}
			respondInternalError(w, err)
			return
		}
		if h.runner == nil {
			respondError(w, http.StatusServiceUnavailable, "runner not configured")
			return
		}
		if err := h.runner.CleanupStorageDestinationHeld(dest); err != nil {
			if errors.Is(err, runner.ErrCleanupUnavailable) {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("cannot delete backup files: %v. Nothing was deleted; delete the destination with \"Keep backup files\" instead", err))
				return
			}
			log.Printf("Warning: failed to clean up files for storage %d: %s", id, err.Error()) // #nosec G706 //nolint:gosec // id is int64 from URL param
			cleanupErr = err
		}
	}

	// Forced delete with dependents: disable them and clear the reference
	// before the destination row disappears. Leaving them enabled pointed a
	// scheduled job at a destination that no longer exists — the UI showed
	// "Unknown" and the scheduler kept firing runs that could never write.
	disabled := 0
	if force && jobCount > 0 {
		var disableErr error
		if disabled, disableErr = h.db.DisableJobsByStorageDestID(id); disableErr != nil {
			respondInternalError(w, disableErr)
			return
		}
	}

	// Without force, re-check inside the delete's write transaction: a backup
	// or import may have recorded a Restore Point here since the count above.
	deleteDest := h.db.DeleteStorageDestinationUnlessInUse
	if force {
		deleteDest = h.db.DeleteStorageDestination
	}
	if err := deleteDest(id); err != nil {
		var inUse *db.StorageDestinationInUseError
		if errors.As(err, &inUse) {
			respondStorageInUse(w, inUse.PrimaryJobs, secondaryCount, inUse.RestorePoints)
			return
		}
		respondInternalError(w, err)
		return
	}
	if disabled > 0 || secondaryCount > 0 || pointCount > 0 || cleanupErr != nil {
		body := map[string]any{"deleted": true}
		if pointCount > 0 {
			body["orphaned_restore_points"] = pointCount
		}
		if disabled > 0 {
			log.Printf("storage: deleted destination %d and disabled %d dependent job(s)", id, disabled) // #nosec G706 //nolint:gosec // ids are ints, not request-controlled strings
			body["disabled_jobs"] = disabled
			body["disabled_notice"] = "dependent jobs were disabled and must be re-pointed at a storage destination"
		}
		if secondaryCount > 0 {
			log.Printf("storage: deleted destination %d and detached %d secondary job reference(s) without disabling jobs", id, secondaryCount) // #nosec G706 //nolint:gosec // ids are ints
			body["detached_jobs"] = secondaryCount
			body["detached_notice"] = "secondary destination was detached from affected jobs without disabling them"
		}
		if cleanupErr != nil {
			body["cleanup_error"] = cleanupErr.Error()
		}
		respondJSON(w, http.StatusOK, body)
	} else {
		w.WriteHeader(http.StatusNoContent)
	}
	h.broadcastConfigChange("storage")
	h.notifyConfigChange()
	h.broadcastConfigChange("jobs")
	if h.runner != nil {
		h.runner.Broadcast(anomaly.ScopeDeletedEvent("destination_id", id))
	}
}

func (h *StorageHandler) TestConnection(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer storage.CloseAdapter(adapter)
	if err := adapter.TestConnection(); err != nil {
		respondJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"success": true})
}

// TestConfig handles POST /api/v1/storage/test — tests an unsaved config blob so
// the add/edit modal can validate a destination before persisting it (issue
// #206 / E8). Mirrors TestConnection but builds an ephemeral adapter from the
// posted {type, config} instead of loading a saved row.
func (h *StorageHandler) TestConfig(w http.ResponseWriter, r *http.Request) {
	dest, ok := h.decodeUnsavedDestination(w, r, func(msg string) {
		respondJSON(w, http.StatusOK, map[string]any{"success": false, "error": msg})
	})
	if !ok {
		return
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}
	defer storage.CloseAdapter(adapter)
	if err := adapter.TestConnection(); err != nil {
		respondJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"success": true})
}

// decodeUnsavedDestination reads the {id?, type, config} an add/edit form
// posts. While editing, the form also posts the row's id so masked secrets
// resolve to the stored values, under the same rule as saving. The mask itself
// is never sent to a server as a password. A config that cannot be used goes
// to configError; a malformed request gets 400 and an unknown id 404.
func (h *StorageHandler) decodeUnsavedDestination(w http.ResponseWriter, r *http.Request, configError func(msg string)) (db.StorageDestination, bool) {
	var dest db.StorageDestination
	if err := json.NewDecoder(r.Body).Decode(&dest); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return dest, false
	}
	dest.Type = strings.TrimSpace(dest.Type)
	if dest.Type == "" {
		respondError(w, http.StatusBadRequest, "type is required")
		return dest, false
	}
	if dest.ID != 0 {
		stored, err := h.db.GetStorageDestination(dest.ID)
		if err != nil {
			respondError(w, http.StatusNotFound, "not found")
			return dest, false
		}
		dest.Config, err = credentials.MergeStorageEdit(stored.Type, dest.Type, dest.Config, stored.Config)
		if err != nil {
			configError(err.Error())
			return dest, false
		}
	}
	if credentials.HasMarker(dest.Config) {
		configError("enter the password or secret to test this connection")
		return dest, false
	}
	return dest, true
}

// DetectDedup handles POST /api/v1/storage/detect-dedup. Disaster Recovery
// Step 1 calls it with the unsaved connection before saving, so the
// connection records whether the storage holds deduplicated backups even if
// the wizard is abandoned (#900). It is read-only: the adapter is a bounded
// metadata probe (no retries; NFS mounts read-only) and the check is one Stat.
//
//	→ 200 { "dedup_repository": true|false }
//	→ 400 { "error": "<invalid request or config>" }
//	→ 404 { "error": "not found" }  (unknown id)
//	→ 502 { "error": "<storage error>" }  (the storage could not be read)
//	→ 504 { "error": "probe timed out" }
func (h *StorageHandler) DetectDedup(w http.ResponseWriter, r *http.Request) {
	dest, ok := h.decodeUnsavedDestination(w, r, func(msg string) {
		respondError(w, http.StatusBadRequest, msg)
	})
	if !ok {
		return
	}
	// Must finish before the server's WriteTimeout so the 504/502 is flushed
	// (see probeTimeoutHeadroom).
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout())
	defer cancel()
	adapter, err := storage.NewAdapterWithOptions(dest.Type, dest.Config, storage.Options{
		MetadataProbeLimit: 1, MetadataProbeContext: ctx,
	})
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	type outcome struct {
		found bool
		err   error
	}
	// The probe runs apart so a stalled remote Stat cannot outlive the
	// deadline; it owns the adapter and closes it when it returns.
	done := make(chan outcome, 1)
	go func() {
		defer storage.CloseAdapter(adapter)
		found, err := dedup.DetectRepository(ctx, adapter)
		done <- outcome{found, err}
	}()
	var res outcome
	select {
	case res = <-done:
	case <-ctx.Done():
		res.err = ctx.Err()
	}
	if res.err != nil {
		if errors.Is(res.err, context.DeadlineExceeded) {
			respondError(w, http.StatusGatewayTimeout, "probe timed out")
			return
		}
		respondError(w, http.StatusBadGateway, res.err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"dedup_repository": res.found})
}

// CloseBreaker handles POST /api/v1/storage/{id}/breaker/close.
// Forcibly resets the destination's circuit breaker to closed.
func (h *StorageHandler) CloseBreaker(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "destination not found")
		return
	}
	if h.runner == nil {
		respondError(w, http.StatusInternalServerError, "runner unavailable")
		return
	}
	if err := h.runner.Breaker().ManualClose(h.db, id); err != nil {
		respondInternalError(w, err)
		return
	}
	log.Printf("breaker: manually closed for dest id=%d", id) // #nosec G706 //nolint:gosec // id is parsed via strconv.ParseInt — already a validated int64
	_ = dest                                                  // dest fetched only to verify existence
	w.WriteHeader(http.StatusNoContent)
	h.broadcastConfigChange("storage")
	h.notifyConfigChange()
}

// HealthCheck is the manual-trigger sibling of the scheduler's daily
// storage-destination health sweep. Runs TestConnection synchronously,
// persists the result on the storage_destinations row, and returns it.
//
//	POST /api/v1/storage/{id}/health-check
func (h *StorageHandler) HealthCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	if h.runner == nil {
		respondError(w, http.StatusServiceUnavailable, "runner not configured")
		return
	}
	status, errMsg := h.runner.CheckStorageDestination(dest)
	h.notifyConfigChange()
	respondJSON(w, http.StatusOK, map[string]any{
		"status": status,
		"error":  errMsg,
	})
}

// ScanOrphans walks the storage destination and returns the list of paths
// that don't belong to any known restore point. Safe to call repeatedly:
// no state is modified. The user clicks DeleteOrphans to actually delete.
//
//	POST /api/v1/storage/{id}/scan-orphans
//
// Returns: {"orphans": ["path/a", "path/b"], "total_bytes": N}
func (h *StorageHandler) ScanOrphans(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	orphans, totalBytes, err := h.runner.ScanStorageOrphans(dest)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"orphans":     orphans,
		"total_bytes": totalBytes,
	})
}

// DeleteOrphans accepts the same orphan list the UI got from ScanOrphans
// and deletes those files. The body shape is {"paths":["a","b"]}; only
// paths actually in the current orphan set are deleted (so a stale list
// from a prior scan can't accidentally delete a fresh restore point).
//
//	POST /api/v1/storage/{id}/delete-orphans  {"paths":[...]}
func (h *StorageHandler) DeleteOrphans(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(req.Paths) == 0 {
		respondJSON(w, http.StatusOK, map[string]any{"deleted": 0, "errors": []string{}})
		return
	}
	deleted, errs := h.runner.DeleteStorageOrphans(dest, req.Paths)
	respondJSON(w, http.StatusOK, map[string]any{
		"deleted": deleted,
		"errors":  errs,
	})
}

// Scan discovers existing backups on a storage destination by reading
// manifest.json files from each backup run directory.
//
// A passphrase is accepted only in the JSON body. One in the query string is
// refused, because URLs end up in proxy logs and browser history.
//
//	POST /api/v1/storage/{id}/scan
func (h *StorageHandler) Scan(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if r.URL.Query().Has("passphrase") {
		respondError(w, http.StatusBadRequest, "passphrase must be sent in the JSON request body, not the URL")
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "storage destination not found")
		return
	}

	var req struct {
		Path       string `json:"path"`
		Passphrase string `json:"passphrase"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
	}
	path := req.Path
	if path == "" {
		path = r.URL.Query().Get("path")
	}

	scan, err := h.runner.ScanStorageManifestsContext(r.Context(), dest, req.Passphrase)
	if err != nil {
		respondInternalError(w, err)
		return
	}

	// Detect appdata.backup (ab_*) directories without returning them as
	// importable native container backups (#765); guide users to /migration.
	appdataSetsFound, abErr := h.runner.CountAppdataBackupSets(dest, path)
	if abErr != nil {
		log.Printf("Warning: appdata.backup set detection failed: %v", abErr)
	}

	manifests, skipped := scan.Manifests, scan.Skipped
	if manifests == nil {
		manifests = []map[string]any{}
	}
	if skipped == nil {
		skipped = []runner.ImportOutcome{}
	}

	// Offer the newest database backup, or the _vault/vault.db that older
	// versions wrote.
	var vaultDB map[string]any
	adapter, adapterErr := storage.NewAdapter(dest.Type, dest.Config)
	if adapterErr == nil {
		if entries, listErr := dbBackups(adapter); listErr != nil {
			log.Printf("Warning: listing database backups on destination %d failed: %v", id, listErr) // #nosec G706 //nolint:gosec // id is int64 from URL param, err is from an admin-configured adapter
		} else if len(entries) > 0 {
			vaultDB = map[string]any{
				"path":        entries[0].Path,
				"modified_at": entries[0].Timestamp,
				"encrypted":   entries[0].Encrypted,
			}
		} else if info, statErr := adapter.Stat("_vault/vault.db"); statErr == nil {
			vaultDB = map[string]any{
				"path":        "_vault",
				"modified_at": info.ModTime,
				"encrypted":   false,
			}
		}
		storage.CloseAdapter(adapter)
	}

	resp := map[string]any{
		"backups":                    manifests,
		"skipped":                    skipped,
		"vault_db":                   vaultDB,
		"appdata_migration_required": appdataSetsFound > 0,
		"appdata_sets_found":         appdataSetsFound,
	}
	if appdataSetsFound > 0 {
		resp["migration_url"] = "/migration"
	}

	respondJSON(w, http.StatusOK, resp)
}

// Import creates job and restore point records from previously scanned
// backup manifests. Jobs are matched by name; new jobs are created if
// they don't already exist.
//
//	POST /api/v1/storage/{id}/import
func (h *StorageHandler) Import(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}

	// Verify the storage destination exists.
	if _, err := h.db.GetStorageDestination(id); err != nil {
		respondError(w, http.StatusNotFound, "storage destination not found")
		return
	}

	var req struct {
		Backups    []map[string]any `json:"backups"`
		Passphrase string           `json:"passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	result, err := h.runner.ImportBackups(id, req.Backups, req.Passphrase)
	if err != nil {
		if errors.Is(err, runner.ErrAppdataMigrationRequired) {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		respondInternalError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"imported":         result.Count(runner.ImportStatusImported),
		"total":            len(req.Backups),
		"already_imported": result.Count(runner.ImportStatusAlreadyImported),
		"not_imported":     result.NotImported(),
	})
}

// RestoreDB downloads a vault.db snapshot from a backup directory on
// storage and replaces the current database file.
//
//	POST /api/v1/storage/{id}/restore-db
//
// sqliteMagic is the 16-byte header every SQLite 3 database file starts with.
const sqliteMagic = "SQLite format 3\x00"

func (h *StorageHandler) RestoreDB(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "storage destination not found")
		return
	}

	var req struct {
		StoragePath string `json:"storage_path"`
		Passphrase  string `json:"passphrase"`
		VerifyOnly  bool   `json:"verify_only"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.StoragePath == "" {
		respondError(w, http.StatusBadRequest, "storage_path is required")
		return
	}
	cleanedStoragePath := path.Clean("/" + req.StoragePath)
	if cleanedStoragePath == "/" || strings.Contains(req.StoragePath, "..") {
		respondError(w, http.StatusBadRequest, "invalid storage_path")
		return
	}

	// Serialize restores: the close→swap→reopen sequence must never race
	// another restore (verify_only requests also queue here — they're quick).
	if !h.restoreMu.TryLock() {
		respondError(w, http.StatusConflict, "a database restore is already in progress")
		return
	}
	defer h.restoreMu.Unlock()
	if !req.VerifyOnly && h.runner != nil && h.runner.Status().RestoreRequestID != "" {
		respondError(w, http.StatusConflict, "wait for the Restore Request run to finish before replacing the database")
		return
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	defer storage.CloseAdapter(adapter)

	dbPath := strings.TrimPrefix(cleanedStoragePath, "/")
	if !strings.HasSuffix(dbPath, ".db") && !strings.HasSuffix(dbPath, ".age") {
		// Legacy form: storage_path is a directory containing a plaintext vault.db.
		dbPath += "/vault.db"
	}
	encrypted := strings.HasSuffix(dbPath, ".age")

	if encrypted && req.Passphrase == "" {
		respondError(w, http.StatusBadRequest, "this backup is encrypted — enter your Backup Passphrase")
		return
	}
	// No pre-check against the CURRENT db's passphrase hash here: the age
	// header parse in DecryptReader below is the authoritative check, and a
	// pre-check would hard-lock restores after a passphrase rotation.

	rc, err := adapter.Read(dbPath)
	if err != nil {
		// Only a genuine not-found reads as "no backup" — a transport or
		// auth failure must not send a DR user hunting for a missing file.
		if storage.IsNotExist(err) {
			respondError(w, http.StatusNotFound, "no Vault backup found at "+dbPath+" — look for a folder named _vault on your backup storage")
			return
		}
		log.Printf("RestoreDB: reading %s from destination %d: %v", dbPath, id, err) // #nosec G706 //nolint:gosec // id is int64 from URL param, err is from an admin-configured adapter
		respondError(w, http.StatusBadGateway, "could not read your backup storage — check the connection and try again")
		return
	}
	defer rc.Close()

	var src io.Reader = rc
	if encrypted {
		dec, derr := crypto.DecryptReader(req.Passphrase, rc)
		if derr != nil {
			if crypto.IsWrongPassphrase(derr) {
				respondError(w, http.StatusBadRequest, "incorrect passphrase — check for typos; this is the Backup Passphrase you set in Settings → Security on your old server")
				return
			}
			respondInternalError(w, derr)
			return
		}
		defer dec.Close()
		src = dec
	}

	if req.VerifyOnly {
		// A wrong passphrase on .age already errored above. Now confirm the
		// (decrypted) payload actually is a SQLite database — otherwise a
		// plaintext verify validates nothing.
		header := make([]byte, len(sqliteMagic))
		if _, rerr := io.ReadFull(src, header); rerr != nil || string(header) != sqliteMagic {
			respondError(w, http.StatusBadRequest, "that file doesn't look like a Vault database backup")
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"valid": true})
		return
	}

	// Write to a temporary file first.
	tmpFile, err := os.CreateTemp("", "vault-restore-*.db")
	if err != nil {
		respondInternalError(w, err)
		return
	}
	tmpPath := tmpFile.Name()

	if _, err := io.Copy(tmpFile, src); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		respondInternalError(w, err)
		return
	}
	_ = tmpFile.Close()

	// Validate the downloaded database cache-free. Open catches gross damage;
	// the integrity check catches corrupt pages that still open fine.
	testDB, err := db.OpenWithoutDedup(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		respondError(w, http.StatusBadRequest, "downloaded file is not a valid Vault database: "+err.Error())
		return
	}
	if err := testDB.IntegrityCheck(); err != nil {
		_ = testDB.Close()
		_ = os.Remove(tmpPath)
		log.Printf("RestoreDB: candidate DB failed integrity check: %v", err)
		respondError(w, http.StatusBadRequest, "that backup file failed the database integrity check")
		return
	}
	// A backup file proves nothing about who may use this server, so the API
	// key in force now survives the replacement.
	if err := db.CarryAPIKey(h.db, testDB); err != nil {
		_ = testDB.Close()
		_ = os.Remove(tmpPath)
		respondInternalError(w, fmt.Errorf("preserving API key: %w", err))
		return
	}
	if err := db.CarryAssistantKeys(r.Context(), h.db, testDB); err != nil {
		_ = testDB.Close()
		_ = os.Remove(tmpPath)
		// The database driver may include bound values in errors.
		respondError(w, http.StatusInternalServerError, "could not preserve Assistant Keys")
		return
	}
	_ = testDB.Close()

	// Replace the current database.
	currentPath := h.db.Path()
	if currentPath == "" || currentPath == ":memory:" {
		_ = os.Remove(tmpPath)
		respondError(w, http.StatusInternalServerError, "cannot replace in-memory database")
		return
	}

	dedupPath := h.db.DedupPath()

	// Close current DB before swapping files. Aborting on close failure avoids
	// overwriting the live DB while another goroutine still holds it.
	if err := h.db.Close(); err != nil {
		_ = os.Remove(tmpPath)
		respondInternalError(w, fmt.Errorf("closing current DB before restore: %w", err))
		return
	}

	// Atomic-replace pattern: rename current → .bak, copy temp → current,
	// remove .bak on success or restore .bak on failure. This guarantees
	// we never end up without a usable DB on disk.
	backupPath := currentPath + ".bak"
	_ = os.Remove(backupPath) // clear any stale backup
	backupExists := false

	dedupBackupPath := ""
	dedupBackupExists := false
	if dedupPath != "" && !strings.Contains(strings.ToLower(dedupPath), ":memory:") {
		dedupBackupPath = dedupPath + ".bak"
		_ = os.Remove(dedupBackupPath)
	}

	// restoreBackup undoes a failed swap: put the original file back (when we
	// got far enough to move it) AND reopen the handle — otherwise the daemon
	// keeps a closed DB and fails every request until a manual restart.
	restoreBackup := func() {
		if backupExists {
			_ = os.Rename(backupPath, currentPath)
		}
		if dedupBackupExists {
			_ = os.Rename(dedupBackupPath, dedupPath)
		}
		if err := h.db.Reopen(); err != nil {
			log.Printf("RestoreDB: reopening DB after failed restore: %v — restart Vault from the plugin page", err)
		}
	}
	if _, statErr := os.Stat(currentPath); statErr == nil {
		if err := os.Rename(currentPath, backupPath); err != nil {
			restoreBackup()
			_ = os.Remove(tmpPath)
			respondInternalError(w, fmt.Errorf("backup current DB: %w", err))
			return
		}
		backupExists = true
	}

	srcFile, err := os.Open(tmpPath) // #nosec G304 — tmpPath is os.CreateTemp result, vault-controlled
	if err != nil {
		restoreBackup()
		_ = os.Remove(tmpPath)
		respondInternalError(w, err)
		return
	}

	dstFile, err := os.Create(currentPath) // #nosec G304 //nolint:gosec // currentPath is from h.db.Path(), set at daemon startup — not user input
	if err != nil {
		_ = srcFile.Close()
		restoreBackup()
		_ = os.Remove(tmpPath)
		respondInternalError(w, err)
		return
	}

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = srcFile.Close()
		_ = dstFile.Close()
		_ = os.Remove(currentPath)
		restoreBackup()
		_ = os.Remove(tmpPath)
		respondInternalError(w, err)
		return
	}
	if err := dstFile.Sync(); err != nil {
		_ = srcFile.Close()
		_ = dstFile.Close()
		_ = os.Remove(currentPath)
		restoreBackup()
		_ = os.Remove(tmpPath)
		respondInternalError(w, err)
		return
	}
	if err := srcFile.Close(); err != nil {
		log.Printf("Warning: closing source temp DB: %v", err)
	}
	if err := dstFile.Close(); err != nil {
		_ = os.Remove(currentPath)
		restoreBackup()
		_ = os.Remove(tmpPath)
		respondInternalError(w, err)
		return
	}

	// Remove WAL and SHM files (stale after replacement).
	_ = os.Remove(currentPath + "-wal")
	_ = os.Remove(currentPath + "-shm")

	// Rotate the live dedup.db aside so Reopen activates a fresh dedup.db
	// (importing any legacy rows from the restored backup), while keeping the
	// previous dedup.db recoverable if Reopen fails.
	if dedupBackupPath != "" {
		_ = os.Remove(dedupPath + "-wal")
		_ = os.Remove(dedupPath + "-shm")
		_ = os.Remove(dedupPath + "-journal")
		if _, statErr := os.Stat(dedupPath); statErr == nil {
			if err := os.Rename(dedupPath, dedupBackupPath); err != nil {
				_ = os.Remove(currentPath)
				restoreBackup()
				_ = os.Remove(tmpPath)
				respondInternalError(w, fmt.Errorf("backup current dedup.db: %w", err))
				return
			}
			dedupBackupExists = true
		} else if !os.IsNotExist(statErr) {
			_ = os.Remove(currentPath)
			restoreBackup()
			_ = os.Remove(tmpPath)
			respondInternalError(w, fmt.Errorf("inspect current dedup.db: %w", statErr))
			return
		}
	}

	// Reopen in-process so the daemon keeps working without a restart. The
	// .bak safety copy is only dropped once the reopen succeeds — if it
	// fails, .bak is the pre-restore DB and the only rollback artifact left.
	if err := h.db.Reopen(); err != nil {
		log.Printf("RestoreDB: reopen after restore failed: %v — pre-restore DB kept at %s", err, backupPath)
		// The temp file is the decrypted DB copy — don't leave it in the
		// temp dir. The .bak safety copy stays.
		_ = os.Remove(tmpPath)
		respondError(w, http.StatusInternalServerError,
			"database restored, but the daemon could not reload it — restart Vault from the plugin page to finish")
		return
	}

	// Success — drop the safety copy and temp.
	if backupExists {
		_ = os.Remove(backupPath)
	}
	if dedupBackupExists {
		_ = os.Remove(dedupBackupPath)
	}
	_ = os.Remove(tmpPath)

	// The restored database may come from another server: publish the key
	// this daemon runs with, so that server's saved-copy record no longer
	// silences the vault.key caution (#714).
	if len(h.serverKey) > 0 {
		if err := h.db.SetSetting(db.ServerKeyFingerprintSetting, crypto.ServerKeyFingerprint(h.serverKey)); err != nil {
			log.Printf("RestoreDB: recording the server key fingerprint: %v", err)
		}
	}

	// The restored DB's sealed passphrase used the old server's vault.key.
	// Re-seal with the current key so scheduled DB backups stay encrypted.
	resealed := false
	if req.Passphrase != "" && len(h.serverKey) > 0 {
		if hash, _ := h.db.GetSetting("encryption_passphrase_hash", ""); hash != "" &&
			crypto.VerifyPassphrase(req.Passphrase, hash) == nil {
			sealed, err := crypto.Seal(h.serverKey, req.Passphrase)
			if err == nil {
				err = h.db.SetSetting("encryption_passphrase_sealed", sealed)
			}
			if err == nil {
				resealed = true
			} else {
				// Not fatal, but future DB backups would use the stale seal
				// (plaintext fallback) — make the failure findable in logs.
				log.Printf("RestoreDB: re-sealing passphrase failed: %v", err)
			}
		}
	}

	// A plaintext restore can't re-seal: warn when the restored DB carries a
	// seal made with the OLD server's vault.key, which this server can't open.
	if req.Passphrase == "" && len(h.serverKey) > 0 {
		if sealed, _ := h.db.GetSetting("encryption_passphrase_sealed", ""); sealed != "" {
			if _, err := crypto.Unseal(h.serverKey, sealed); err != nil {
				log.Printf("RestoreDB: restored DB has a sealed passphrase that cannot be unsealed with this server's key — re-enter it in Settings → Security")
			}
		}
	}

	if h.schedReload != nil {
		if err := h.schedReload(); err != nil {
			log.Printf("RestoreDB: scheduler reload after restore failed: %v", err)
		}
	}

	// Flush the restored DB to the cache snapshot + USB shadow now — a power
	// loss before the next periodic flush would revert the restore at boot.
	h.notifyConfigChange()

	// A database from another server keeps its secrets sealed with that
	// server's vault.key. Say so, rather than letting the next backup find out.
	lockedCredentials, err := h.db.CountLockedCredentials()
	if err != nil {
		log.Printf("RestoreDB: counting locked credentials: %v", err)
	} else if lockedCredentials > 0 {
		log.Printf("RestoreDB: %d restored destination(s) or source(s) need the original vault.key or their credentials re-entered", lockedCredentials)
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"message":            "Database restored successfully.",
		"resealed":           resealed,
		"locked_credentials": lockedCredentials,
	})
}

type dbBackupEntry struct {
	Path      string    `json:"path"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	Size      int64     `json:"size"`
	Encrypted bool      `json:"encrypted"`
	IsLatest  bool      `json:"is_latest"`
}

// ListDBBackups lists vault.db snapshots in _vault/ on a destination,
// newest first with the latest pointer on top. Absent _vault/ is an empty
// list, not an error — a destination that never held a DB backup is normal.
//
//	GET /api/v1/storage/{id}/db-backups
func (h *StorageHandler) ListDBBackups(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "storage destination not found")
		return
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	defer storage.CloseAdapter(adapter)

	entries, err := dbBackups(adapter)
	if err != nil {
		log.Printf("ListDBBackups: listing _vault on destination %d: %v", id, err) // #nosec G706 //nolint:gosec // id is int64 from URL param, err is from an admin-configured adapter
		respondError(w, http.StatusBadGateway, "could not read your backup storage — check the connection and try again")
		return
	}
	respondJSON(w, http.StatusOK, entries)
}

// dbBackups lists the database backups Vault wrote under _vault/, the latest
// copy first, then newest to oldest.
func dbBackups(adapter storage.Adapter) ([]dbBackupEntry, error) {
	entries := []dbBackupEntry{}
	files, err := adapter.List("_vault")
	if err != nil {
		if storage.IsNotExist(err) {
			// A destination that never held a DB backup is normal.
			return entries, nil
		}
		return nil, err
	}
	for _, f := range files {
		name := path.Base(f.Path)
		if f.IsDir || !strings.HasPrefix(name, "vault.db.") {
			continue
		}
		e := dbBackupEntry{
			Path:      "_vault/" + name,
			Name:      name,
			Timestamp: f.ModTime,
			Size:      f.Size,
			Encrypted: strings.HasSuffix(name, ".age"),
			IsLatest:  strings.HasPrefix(name, "vault.db.latest"),
		}
		if !e.IsLatest {
			stamp := strings.TrimPrefix(name, "vault.db.")
			stamp = strings.TrimSuffix(strings.TrimSuffix(stamp, ".age"), ".db")
			if ts, perr := time.Parse("2006-01-02T15-04-05", stamp); perr == nil {
				e.Timestamp = ts
			}
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsLatest != entries[j].IsLatest {
			return entries[i].IsLatest
		}
		return entries[i].Timestamp.After(entries[j].Timestamp)
	})
	return entries, nil
}

// DependentJobs returns the list of jobs that reference a storage destination
// plus a count for convenience. Front-ends can render which jobs would be
// orphaned by a delete.
//
//	GET /api/v1/storage/{id}/jobs
func (h *StorageHandler) DependentJobs(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	// 404 on an unknown destination instead of reporting zero dependents,
	// which read as "safe to delete" for an id that never existed.
	if _, err := h.db.GetStorageDestination(id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "storage not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	jobs, err := h.db.ListJobsByStorageDestID(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	secondaryJobs, err := h.db.ListSecondaryJobsByStorageDestID(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	pointCount, err := h.db.CountRestorePointsByStorageDestID(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"restore_point_count": pointCount,
		"jobs":                jobs,
		"job_count":           len(jobs),
		"primary_jobs":        jobs,
		"primary_job_count":   len(jobs),
		"secondary_jobs":      secondaryJobs,
		"secondary_job_count": len(secondaryJobs),
	})
}

// ListFiles lists files/directories at a given prefix on the storage.
//
//	GET /api/v1/storage/{id}/list?prefix=some/path
func (h *StorageHandler) ListFiles(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "storage not found")
		return
	}

	// Traversal guard — adapters treat the prefix as relative to the
	// destination root; never let it climb out. Validate per path component
	// and across BOTH separator styles: the SMB adapter converts '/' to '\',
	// so a backslash-smuggled ".." would survive a POSIX-only path.Clean.
	prefix := r.URL.Query().Get("prefix")
	if prefix != "" {
		normalized := strings.ReplaceAll(prefix, "\\", "/")
		if strings.HasPrefix(normalized, "/") {
			respondError(w, http.StatusBadRequest, "invalid prefix")
			return
		}
		for seg := range strings.SplitSeq(normalized, "/") {
			if seg == "." || seg == ".." {
				respondError(w, http.StatusBadRequest, "invalid prefix")
				return
			}
		}
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	defer storage.CloseAdapter(adapter)

	files, err := adapter.List(prefix)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, files)
}

// DownloadFile streams a file from the storage.
//
//	GET /api/v1/storage/{id}/files?path=some/file.tar.zst
func (h *StorageHandler) DownloadFile(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "storage not found")
		return
	}

	filePath := r.URL.Query().Get("path")
	if filePath == "" {
		respondError(w, http.StatusBadRequest, "path query parameter required")
		return
	}

	// Reject path traversal attempts.
	cleaned := path.Clean(filePath)
	if cleaned != filePath || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		respondError(w, http.StatusBadRequest, "invalid path")
		return
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	defer storage.CloseAdapter(adapter)

	rc, err := adapter.Read(filePath)
	if err != nil {
		respondError(w, http.StatusNotFound, "file not found: "+err.Error())
		return
	}
	defer rc.Close()

	// Try to get file size for Content-Length.
	fi, statErr := adapter.Stat(filePath)
	if statErr == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size, 10))
	}
	filename := path.Base(cleaned)
	filename = strings.ReplaceAll(filename, "\r", "")
	filename = strings.ReplaceAll(filename, "\n", "")
	escapedFilename := strings.ReplaceAll(filename, `\`, `\\`)
	escapedFilename = strings.ReplaceAll(escapedFilename, `"`, `\"`)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, escapedFilename))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, rc); err != nil {
		log.Printf("Warning: error streaming file %q: %v", filePath, err) // #nosec G706 //nolint:gosec // filePath is admin-configured storage path
	}
}

// GetDedupStats returns the dedup stats snapshot for a destination's chunk
// repository, computed from SQL aggregates and the latest persisted GC run.
// Returns 404 if the destination is not dedup-enabled — the field-level
// "enabled" key in the response body lets the UI render a friendly empty
// state on the same endpoint when 404 handling would be noisy.
//
//	GET /api/v1/storage/{id}/dedup-stats
func (h *StorageHandler) GetDedupStats(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "destination not found")
		return
	}
	if !dest.DedupEnabled {
		respondError(w, http.StatusNotFound, "destination is not dedup-enabled")
		return
	}
	stats, err := h.runner.GetDedupStatsContext(r.Context(), dest)
	if err != nil {
		if respondDedupLocked(w, err) {
			return
		}
		respondInternalError(w, err)
		return
	}

	out := map[string]any{
		"enabled":               true,
		"total_chunks":          stats.TotalChunks,
		"total_packs":           stats.TotalPacks,
		"logical_bytes":         stats.LogicalBytes,
		"physical_bytes":        stats.PhysicalBytes,
		"wasted_bytes_estimate": stats.WastedBytesEstimate,
		"last_gc_at":            stats.LastGCAt,
		"last_gc_freed_bytes":   stats.LastGCFreedBytes,
	}
	if stats.PhysicalBytes > 0 {
		out["dedup_ratio"] = float64(stats.LogicalBytes) / float64(stats.PhysicalBytes)
	} else {
		out["dedup_ratio"] = 1.0
	}
	respondJSON(w, http.StatusOK, out)
}

// RunDedupGC kicks off an asynchronous mark-and-sweep GC against a
// dedup-enabled destination. Returns 202 with a `gc_run_id` immediately;
// the result is broadcast over the WebSocket hub as `dedup_gc_complete`
// when the run finishes.
//
//	POST /api/v1/storage/{id}/gc
func (h *StorageHandler) RunDedupGC(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "destination not found")
		return
	}
	if !dest.DedupEnabled {
		respondError(w, http.StatusBadRequest, "destination is not dedup-enabled")
		return
	}
	if h.runner == nil {
		respondError(w, http.StatusInternalServerError, "runner unavailable")
		return
	}
	runID, err := newGCRunID()
	if err != nil {
		respondInternalError(w, fmt.Errorf("generate gc id: %w", err))
		return
	}
	if err := h.runner.StartDedupGC(dest, runID); err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]string{"gc_run_id": runID})
}

// newGCRunID returns a short random hex identifier for a GC run. Used to
// correlate the 202-Accepted response with the eventual
// `dedup_gc_complete` WebSocket event.
func newGCRunID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// redactConfig masks a config for an API response. See credentials.Mask.
func redactConfig(configJSON string) string {
	return credentials.Mask(configJSON)
}

// storageResponseWithCapacity adapts a StorageDestination into the
// public JSON shape: it (a) redacts the config blob and (b) hoists the
// flat capacity_* columns into a single nested "capacity" sub-object.
// When the destination has never been probed (capacity_probed_at IS NULL),
// "capacity" is null — the UI uses that to render a "Check now" prompt.
//
// The flat columns are still present on the StorageDestination struct
// (and would otherwise appear in the JSON via the existing tags), so
// this helper returns a map[string]any rather than mutating the struct
// in place — JSON-marshalling a map is the cleanest way to omit the
// flat fields in favour of the nested object.
// parseOffsiteOverride reads a counts_as_offsite patch value: true or false
// set the override, null clears it so the backend default applies (#785).
func parseOffsiteOverride(raw json.RawMessage) (*bool, bool) {
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, true
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	return &v, true
}

func storageResponseWithCapacity(d db.StorageDestination) map[string]any {
	out := map[string]any{
		"id":                       d.ID,
		"name":                     d.Name,
		"type":                     d.Type,
		"config":                   redactConfig(d.Config),
		"credentials_locked":       credentials.IsLocked(d.Config),
		"dedup_enabled":            d.DedupEnabled,
		"stage_beside_destination": d.StageBesideDestination,
		"counts_as_offsite":        d.CountsAsOffsite,
		"health_check_on_demand":   d.HealthCheckOnDemand,
		"offsite":                  d.IsOffsite(),
		"read_only":                d.ReadOnly,
		"migration_source":         d.MigrationSource,
		"last_health_check_at":     d.LastHealthCheckAt,
		"last_health_check_status": d.LastHealthCheckStatus,
		"last_health_check_error":  d.LastHealthCheckError,
		"consecutive_failures":     d.ConsecutiveFailures,
		"breaker_state":            d.BreakerState,
		"breaker_opened_at":        d.BreakerOpenedAt,
		"backup_database_enabled":  d.BackupDatabaseEnabled,
		"created_at":               d.CreatedAt,
		"updated_at":               d.UpdatedAt,
	}
	if d.CapacityProbedAt != nil {
		cap := map[string]any{
			"probed_at": *d.CapacityProbedAt,
			"source":    d.CapacitySource,
			"error":     d.CapacityError,
		}
		if d.CapacityTotalBytes != nil {
			cap["total_bytes"] = *d.CapacityTotalBytes
		} else {
			cap["total_bytes"] = int64(0)
		}
		if d.CapacityUsedBytes != nil {
			cap["used_bytes"] = *d.CapacityUsedBytes
		} else {
			cap["used_bytes"] = int64(0)
		}
		if d.CapacityFreeBytes != nil {
			cap["free_bytes"] = *d.CapacityFreeBytes
		} else {
			cap["free_bytes"] = int64(0)
		}
		out["capacity"] = cap
	} else {
		out["capacity"] = nil
	}
	return out
}

// RefreshCapacity runs an on-demand capacity probe against a destination
// and persists the result. 30s ceiling (tighter than the scheduler's 60s
// because a human is waiting). Failures store the error in capacity_error
// but still return a non-2xx so the UI can show a toast.
//
// On success, broadcasts storage_capacity_updated on the WebSocket so
// any open Storage page repaints without a full GET round-trip.
//
//	POST /api/v1/storage/{id}/capacity-check
//	→ 200 { "capacity": { ...Capacity... } }
//	→ 404 { "error": "not found" }
//	→ 502 { "error": "<adapter or probe error>" }
//	→ 504 { "error": "probe timed out" }
func (h *StorageHandler) RefreshCapacity(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	dest, err := h.db.GetStorageDestination(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer storage.CloseAdapter(adapter)

	// Must finish before the server's WriteTimeout or the 504/502 below can
	// never be flushed and the caller sees an empty reply (see
	// probeTimeoutHeadroom).
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout())
	defer cancel()
	cap, capErr := adapter.GetCapacity(ctx)
	if capErr != nil {
		_ = h.db.UpdateStorageDestinationCapacity(id, db.CapacityRecord{}, capErr.Error())
		if errors.Is(capErr, context.DeadlineExceeded) {
			respondError(w, http.StatusGatewayTimeout, "probe timed out")
			return
		}
		respondError(w, http.StatusBadGateway, capErr.Error())
		return
	}
	if persistErr := h.db.UpdateStorageDestinationCapacity(id, db.CapacityRecord{
		TotalBytes: cap.TotalBytes,
		UsedBytes:  cap.UsedBytes,
		FreeBytes:  cap.FreeBytes,
		ProbedAt:   cap.ProbedAt,
		Source:     cap.Source,
	}, ""); persistErr != nil {
		respondInternalError(w, persistErr)
		return
	}
	if h.runner != nil {
		h.runner.BroadcastStorageCapacity(id, cap)
	}
	respondJSON(w, http.StatusOK, map[string]any{"capacity": cap})
}

// respondStorageInUse answers 409 for a Destination delete refused because
// Primary Jobs use it or Restore Points are still stored on it.
func respondStorageInUse(w http.ResponseWriter, primaryJobs, secondaryJobs, restorePoints int) {
	msg := "storage destination has dependent jobs"
	if primaryJobs == 0 {
		msg = "storage destination holds restore points"
	}
	respondJSON(w, http.StatusConflict, map[string]any{
		"error":               msg,
		"job_count":           primaryJobs,
		"primary_job_count":   primaryJobs,
		"secondary_job_count": secondaryJobs,
		"restore_point_count": restorePoints,
	})
}

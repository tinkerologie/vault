package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/health"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/restorerequest"
	"github.com/tinkerologie/vault/internal/retention"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// subManifestFunc resolves a nested sub-manifest by chunk ID. Container
// manifests reference volume file data only indirectly, so browsing one
// requires a second fetch per volume.
type subManifestFunc func(dedup.ID) (dedup.Manifest, error)

// validatedManifests refuses a manifest whose link record a restore would
// refuse, so the picker never offers what cannot be restored.
func validatedManifests(get func(dedup.ID) (dedup.Manifest, error)) subManifestFunc {
	return func(id dedup.ID) (dedup.Manifest, error) {
		m, err := get(id)
		if err != nil {
			return dedup.Manifest{}, err
		}
		if err := m.ValidateLinks(); err != nil {
			return dedup.Manifest{}, err
		}
		return m, nil
	}
}

// linkIndexEntry lists a symbolic link the way a classic archive's index does.
// The target is untrusted and is left out.
func linkIndexEntry(p string, l dedup.ManifestLink) engine.TarIndexEntry {
	return engine.TarIndexEntry{Path: p, Mode: "0777", ModTime: l.ModTime, IsSymlink: true}
}

// dedupManifestToTarIndex synthesizes a TarIndex-shaped response from a
// dedup manifest so the restore wizard's file picker can render dedup
// restore points using the same UI as classic tar-backed restore points.
// The "archive" field is set to the item name (there is no single archive
// in dedup mode — content lives in /_vault/packs/) so the picker still has
// a label to show.
//
// Folder and plugin manifests map one key to one file, so they pass through
// unchanged. Container manifests do not: their Files map holds only synthetic
// keys (see the contract above engine.BackupChunked), and the real per-file
// entries live one level down in a FolderHandler sub-manifest per volume.
// Emitting the top-level keys verbatim surfaced engine metadata as files,
// listed excluded volumes as restorable, and rendered the skipped-volume
// sentinel as "-1 B" (issue #333). So container entries are resolved:
// synthetic metadata is dropped, skipped volumes are dropped, and each
// backed-up volume is expanded from its sub-manifest with paths prefixed by
// the volume's container-internal destination.
//
// The synthetic-key rules apply ONLY to container items. A folder or plugin
// manifest maps one key to one real path, so a user file legitimately named
// "__inspect" or living under a "__vol__…" directory must pass through
// untouched rather than be dropped or mis-expanded as a volume.
//
// getSub may be nil, in which case volumes cannot be expanded and are omitted
// rather than reported with pointer-entry sizes.
func dedupManifestToTarIndex(itemName, itemType string, m dedup.Manifest, getSub subManifestFunc) engine.TarIndex {
	isContainer := itemType == "container"
	idx := engine.TarIndex{
		Version: 1,
		Archive: itemName,
		Files:   make([]engine.TarIndexEntry, 0, len(m.Files)+len(m.Links)),
	}
	var mounts []string
	if isContainer {
		for p, e := range m.Files {
			if dest, ok := engine.ContainerVolumeDest(p); ok && !engine.IsSkippedVolumeEntry(e) {
				mounts = append(mounts, dest)
			} else if dest, ok := engine.ContainerVolumeFileDest(p); ok {
				mounts = append(mounts, dest)
			}
		}
	}
	for p, e := range m.Files {
		if isContainer && engine.IsSyntheticContainerKey(p) {
			continue
		}
		// A single-file bind mount holds its chunks directly, so it needs no
		// expansion — only its container-internal path, which is what the
		// user recognises in the picker (issue #380).
		if dest, isVolFile := engine.ContainerVolumeFileDest(p); isVolFile && isContainer {
			idx.Files = append(idx.Files, engine.TarIndexEntry{
				Path:    dest,
				Size:    e.Size,
				Mode:    fmt.Sprintf("%04o", e.Mode&0o7777),
				ModTime: e.ModTime,
			})
			continue
		}
		if dest, isVol := engine.ContainerVolumeDest(p); isVol && isContainer {
			if engine.IsSkippedVolumeEntry(e) || getSub == nil {
				continue
			}
			idx.Files = append(idx.Files, expandVolumeEntry(dest, e, mounts, getSub)...)
			continue
		}
		idx.Files = append(idx.Files, engine.TarIndexEntry{
			Path:    p,
			Size:    e.Size,
			Mode:    fmt.Sprintf("%04o", e.Mode&0o7777),
			ModTime: e.ModTime,
			IsDir:   e.IsDir,
		})
	}
	// A container's links are in its volumes' sub-manifests.
	if !isContainer {
		for p, l := range m.Links {
			idx.Files = append(idx.Files, linkIndexEntry(p, l))
		}
	}
	sort.Slice(idx.Files, func(i, j int) bool { return idx.Files[i].Path < idx.Files[j].Path })
	return idx
}

// expandVolumeEntry resolves one __vol__<dest> entry into the real file list
// held by its sub-manifest, with every path rewritten to the container-internal
// absolute path the user recognises (e.g. "/config/settings.yml").
//
// A volume whose sub-manifest cannot be read yields no entries: showing nothing
// is better than showing a pointer entry whose size describes the manifest
// rather than the volume.
//
// A link that a deeper one of mounts covers is left out: picking its path
// restores that mount's data instead.
func expandVolumeEntry(dest string, e dedup.ManifestEntry, mounts []string, getSub subManifestFunc) []engine.TarIndexEntry {
	sub, err := getSub(e.Chunks[0])
	if err != nil {
		log.Printf("api: restore contents: volume %s sub-manifest unreadable, omitting from picker: %v", dest, err)
		return nil
	}
	out := make([]engine.TarIndexEntry, 0, len(sub.Files)+len(sub.Links))
	for p, se := range sub.Files {
		out = append(out, engine.TarIndexEntry{
			Path:    path.Join(dest, p),
			Size:    se.Size,
			Mode:    fmt.Sprintf("%04o", se.Mode&0o7777),
			ModTime: se.ModTime,
			IsDir:   se.IsDir,
		})
	}
	for p, l := range sub.Links {
		if full := path.Join(dest, p); engine.ContainerVolumeOwns(dest, full, mounts) {
			out = append(out, linkIndexEntry(full, l))
		}
	}
	return out
}

// ScheduleReloader is called after job CRUD to reload the cron scheduler.
type ScheduleReloader = func() error

// NextRunResolver returns the next scheduled run time for a job.
type NextRunResolver = func(jobID int64) (string, bool)

type JobHandler struct {
	db     *db.DB
	runner *runner.Runner
	// readOnly is set on a replica: reads must not persist anything.
	readOnly bool
	// intake owns every Job write. It is shared with the MCP adapter so both
	// enforce the same policy by construction rather than by convention.
	intake      *jobintake.Intake
	schedReload ScheduleReloader
	nextRun     NextRunResolver
	// host is what the stale-item scan checks job items against. Nil reads
	// the machine Vault runs on.
	host           Host
	onConfigChange ConfigChangeHook
	// icons answers has_icon for listed job items (#939). Nil (a read-only
	// replica, which serves no icons) reports no icon for every item.
	icons IconLocator
	// now is the clock for Restore Point freshness; nil means time.Now.
	now func() time.Time
}

// clock returns the current time from the injected clock, or time.Now.
func (h *JobHandler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// SetReadOnly marks the handler as serving a read-only replica.
func (h *JobHandler) SetReadOnly(readOnly bool) { h.readOnly = readOnly }

func NewJobHandler(database *db.DB, r *runner.Runner, reload ScheduleReloader, intake *jobintake.Intake) *JobHandler {
	return &JobHandler{db: database, runner: r, schedReload: reload, intake: intake}
}

// respondIntakeError maps a Job Intake error onto an HTTP status. Only
// jobintake.ValidationError is the caller's fault; everything else is a server
// fault and must not be reported as bad input.
func respondIntakeError(w http.ResponseWriter, err error, entity string) {
	switch {
	case errors.Is(err, jobintake.ErrJobNotFound):
		respondError(w, http.StatusNotFound, "not found")
	case errors.Is(err, jobintake.ErrRestoreInProgress), errors.Is(err, jobintake.ErrScheduleLocked), errors.Is(err, jobintake.ErrLegacyHistoryProtected), errors.Is(err, jobintake.ErrJobChanged):
		respondError(w, http.StatusConflict, err.Error())
	default:
		if ve, ok := jobintake.IsValidation(err); ok {
			respondError(w, http.StatusBadRequest, ve.Message)
			return
		}
		respondWriteError(w, err, entity)
	}
}

// SetIconLocator sets how listed job items report has_icon.
func (h *JobHandler) SetIconLocator(icons IconLocator) {
	h.icons = icons
}

// listedJobItem is a job item plus whether it has an icon, so the UI never
// requests one that doesn't exist (#939).
type listedJobItem struct {
	db.JobItem
	HasIcon bool `json:"has_icon"`
	// LatestRestorePoint is set only with history=true, for an item a
	// retained Restore Point holds (#927).
	LatestRestorePoint *latestRestorePoint `json:"latest_restore_point,omitempty"`
}

// latestRestorePoint says how fresh and how trustworthy an item's newest
// Restore Point in one job is, for restore wizard step 1 (#927).
type latestRestorePoint struct {
	CreatedAt string `json:"created_at"`
	// Verified is true when the backup passed Verification, the same flag
	// step 2's Verified badge reads. It never means Proven Restorable.
	Verified bool `json:"verified"`
	// OutOfDate uses the protection summary's rule: every job covering the
	// item has a newest Restore Point older than its schedule allows.
	OutOfDate bool `json:"out_of_date"`
}

// SetNextRunResolver sets the function used to look up the next scheduled run.
func (h *JobHandler) SetNextRunResolver(fn NextRunResolver) {
	h.nextRun = fn
}

// SetHost sets what the stale-item scan checks job items against.
func (h *JobHandler) SetHost(host Host) {
	h.host = host
}

// SetConfigChangeHook registers a function called after job mutations to flush
// the database to USB flash.
func (h *JobHandler) SetConfigChangeHook(fn ConfigChangeHook) {
	h.onConfigChange = fn
}

// notifyConfigChange calls the config change hook if set.
func (h *JobHandler) notifyConfigChange() {
	if h.onConfigChange != nil {
		h.onConfigChange()
	}
}

// broadcastConfigChange sends a `config_changed` WebSocket event so that
// dashboards / 3-2-1 compliance widgets / recovery plans re-fetch derived
// state without requiring a full page reload. The `entity` field tells
// the client what changed (e.g., "job", "storage", "replication").
func (h *JobHandler) broadcastConfigChange(entity string) {
	if h.runner == nil {
		return
	}
	h.runner.Broadcast(map[string]any{
		"type":   "config_changed",
		"entity": entity,
	})
}

// reloadScheduler triggers a scheduler reload, logging any errors.
func (h *JobHandler) reloadScheduler() {
	if h.schedReload != nil {
		if err := h.schedReload(); err != nil {
			log.Printf("Warning: scheduler reload failed: %v", err)
		}
	}
}

func (h *JobHandler) List(w http.ResponseWriter, r *http.Request) {
	jobs, err := h.db.ListJobs()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if r.URL.Query().Get("details") != "true" {
		respondJSON(w, http.StatusOK, jobs)
		return
	}
	items, err := h.db.ListJobItems(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	baselines, err := h.db.ListJobBaselines(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	itemsByJob := make(map[int64][]db.JobItem, len(jobs))
	for _, item := range items {
		itemsByJob[item.JobID] = append(itemsByJob[item.JobID], item)
	}
	baselineByJob := make(map[int64]db.JobBaseline, len(baselines))
	for _, baseline := range baselines {
		baselineByJob[baseline.JobID] = baseline
	}
	type detailedJob struct {
		db.Job
		Items    []listedJobItem `json:"items"`
		Baseline db.JobBaseline  `json:"baseline"`
		// HistoricalItems is set only with history=true (#669).
		HistoricalItems []historicalItem `json:"historical_items,omitempty"`
	}
	withHistory := r.URL.Query().Get("history") == "true"
	var pointsByJob map[int64][]db.RestorePoint
	var classes *health.ProtectionClassifier
	if withHistory {
		pointsByJob = make(map[int64][]db.RestorePoint, len(jobs))
		classes = health.NewProtectionClassifier(h.clock())
		for _, job := range jobs {
			// One job's unreadable history shouldn't hide every job from the
			// restore wizard; the health summary handles the same error this way.
			points, err := h.db.ListRestorePointsContext(r.Context(), job.ID)
			if err != nil {
				log.Printf("jobs: listing restore points for job %d: %v", job.ID, err)
				continue
			}
			pointsByJob[job.ID] = points
			classes.AddJob(job, itemsByJob[job.ID], points)
		}
	}
	icons := requestIcons(h.icons)
	result := make([]detailedJob, 0, len(jobs))
	for _, job := range jobs {
		jobItems := itemsByJob[job.ID]
		if jobItems == nil {
			jobItems = []db.JobItem{}
		}
		baseline := baselineByJob[job.ID]
		baseline.JobID = job.ID
		points, havePoints := pointsByJob[job.ID]
		var newest map[string]db.RestorePoint
		if havePoints {
			newest = health.NewestRestorePoints(jobItems, points)
		}
		listed := make([]listedJobItem, len(jobItems))
		for i, item := range jobItems {
			listed[i] = listedJobItem{JobItem: item, HasIcon: hasIcon(icons, item.ItemType, item.ItemName)}
			key := health.ItemKey(item.ItemType, item.ItemName)
			if rp, ok := newest[key]; ok {
				listed[i].LatestRestorePoint = &latestRestorePoint{
					CreatedAt: rp.CreatedAt.UTC().Format(time.RFC3339),
					Verified:  restorePointVerified(rp),
					OutOfDate: classes.IsOutOfDate(key),
				}
			}
		}
		entry := detailedJob{Job: job, Items: listed, Baseline: baseline}
		if havePoints {
			entry.HistoricalItems = historicalItems(jobItems, points, h.resolvedItemTypes(r.Context(), points))
			for i := range entry.HistoricalItems {
				item := &entry.HistoricalItems[i]
				item.HasIcon = hasIcon(icons, item.ItemType, item.ItemName)
			}
		}
		result = append(result, entry)
	}
	respondJSON(w, http.StatusOK, result)
}

// restorePointVerified reports whether the backup that made rp passed
// Verification, as recorded in its metadata.
func restorePointVerified(rp db.RestorePoint) bool {
	var meta struct {
		Verified bool `json:"verified"`
	}
	return json.Unmarshal([]byte(rp.Metadata), &meta) == nil && meta.Verified
}

// historicalItem is a Backup Item that a job's retained Restore Points hold
// but the job no longer lists, such as a deleted container (#669).
type historicalItem struct {
	ItemName      string `json:"item_name"`
	ItemType      string `json:"item_type"`
	LastBackupAt  string `json:"last_backup_at"`
	RestorePoints int    `json:"restore_points"`
	HasIcon       bool   `json:"has_icon"`
}

// resolvedItemTypes returns each point's recorded item types, plus resolved
// types for untyped members (#835, #843) so historicalItems can filter
// strictly by (name, type). If the evidence can't be read, it falls back to
// the recorded types alone: an older untyped item then stays hidden, as
// before, rather than the job's whole history disappearing.
func (h *JobHandler) resolvedItemTypes(ctx context.Context, points []db.RestorePoint) map[int64]map[string]string {
	resolved, err := h.db.ResolveItemTypesContext(ctx, points, nil)
	if err == nil {
		return resolved
	}
	log.Printf("jobs: resolving historical item types: %v", err)
	resolved = make(map[int64]map[string]string, len(points))
	for _, point := range points {
		resolved[point.ID] = point.RecordedItemTypes()
	}
	return resolved
}

type historicalItemKey struct {
	name string
	kind string
}

// historicalItems lists the items recorded in points that are not in the job
// with the same name and type (#843). Only (name, type) pairs with a recorded
// or resolved type (see db.ResolveItemTypesContext) are listed, because a
// restore needs one; a current job item hides only the matching (name, type).
// types holds each point's types, keyed by point ID.
func historicalItems(jobItems []db.JobItem, points []db.RestorePoint, types map[int64]map[string]string) []historicalItem {
	current := make(map[historicalItemKey]struct{}, len(jobItems))
	for _, item := range jobItems {
		current[historicalItemKey{name: item.ItemName, kind: item.ItemType}] = struct{}{}
	}
	byKey := map[historicalItemKey]*historicalItem{}
	var order []historicalItemKey
	for _, point := range points {
		members, known := point.BackedUpItems()
		if !known {
			continue
		}
		for name, kind := range types[point.ID] {
			if kind == "" {
				continue
			}
			if _, member := members[name]; !member {
				continue
			}
			key := historicalItemKey{name: name, kind: kind}
			if _, inJob := current[key]; inJob {
				continue
			}
			created := point.CreatedAt.UTC().Format(time.RFC3339)
			item, seen := byKey[key]
			if !seen {
				item = &historicalItem{ItemName: name, ItemType: kind}
				byKey[key] = item
				order = append(order, key)
			}
			item.RestorePoints++
			if created > item.LastBackupAt {
				item.LastBackupAt = created
			}
		}
	}
	slices.SortFunc(order, func(a, b historicalItemKey) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(a.kind, b.kind)
	})
	out := make([]historicalItem, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out
}

func (h *JobHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		db.Job
		Items []db.JobItem `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	// Everything past decoding — validation, normalisation, persistence, the
	// scheduler reload, the USB flush and the WebSocket broadcast — belongs to
	// Job Intake. This handler's job is HTTP: decode, call, encode.
	job, items, err := h.intake.Create(req.Job, req.Items)
	if err != nil {
		respondIntakeError(w, err, "job")
		return
	}
	// Keep the Job fields at the top level for backwards compatibility
	// (front-end reads result.id) and add the persisted items, with their
	// server-assigned IDs, alongside.
	respondJSON(w, http.StatusCreated, struct {
		db.Job
		Items      []db.JobItem  `json:"items"`
		Advisories []JobAdvisory `json:"advisories,omitempty"`
	}{job, items, h.jobAdvisories(job, items)})
}

func (h *JobHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	job, err := h.db.GetJob(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	items, _ := h.db.GetJobItems(id)
	resp := map[string]any{"job": job, "items": items}
	if rpd := restorePointDestinations(h.db, job); len(rpd) > 0 {
		resp["restore_point_destinations"] = rpd
	}
	if adv := h.jobAdvisories(job, items); len(adv) > 0 {
		resp["advisories"] = adv
	}
	respondJSON(w, http.StatusOK, resp)
}

func (h *JobHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	var req struct {
		db.Job
		Items []db.JobItem `json:"items"`
		// IfUpdatedAt is the updated_at the caller read. When the Job was
		// saved again since, the answer is 409 (#1046).
		IfUpdatedAt time.Time `json:"if_updated_at"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	// A PUT that omits items leaves the persisted items in place; Job Intake
	// applies that rule (and checks source/destination overlap against the
	// persisted items in that case).
	job, items, err := h.intake.UpdateUnchanged(id, req.Job, req.Items, req.IfUpdatedAt)
	if err != nil {
		respondIntakeError(w, err, "job")
		return
	}
	respondJSON(w, http.StatusOK, struct {
		db.Job
		Items      []db.JobItem  `json:"items"`
		Advisories []JobAdvisory `json:"advisories,omitempty"`
	}{job, items, h.jobAdvisories(job, items)})
}

// Patch changes a Job's name, its enabled switch, or both, and nothing else
// (#1046).
//
//	PATCH /api/v1/jobs/{id}
func (h *JobHandler) Patch(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	var req struct {
		Name    *string `json:"name"`
		Enabled *bool   `json:"enabled"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "only name and enabled can be changed here; use PUT for the other settings")
		return
	}
	job, items, err := h.intake.Patch(id, req.Name, req.Enabled)
	if err != nil {
		respondIntakeError(w, err, "job")
		return
	}
	respondJSON(w, http.StatusOK, struct {
		db.Job
		Items      []db.JobItem  `json:"items"`
		Advisories []JobAdvisory `json:"advisories,omitempty"`
	}{job, items, h.jobAdvisories(job, items)})
}

func (h *JobHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	// The asynchronous storage sweep (issue #111) is why this is 202 rather
	// than 204: a large backup on a slow remote takes far longer than an HTTP
	// client will wait, which used to surface as a spurious "daemon
	// unavailable" even though the server kept working. Job Intake decides
	// whether a sweep started; this handler only picks the status code.
	outcome, err := h.intake.Delete(id, jobintake.DeleteOptions{
		DeleteFiles: r.URL.Query().Get("deleteFiles") == "true",
	})
	if err != nil {
		respondIntakeError(w, err, "job")
		return
	}
	if outcome.CleanupStarted {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *JobHandler) GetHistory(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	// Reject unknown jobs with 404 rather than returning an empty list, which
	// masked typos and was inconsistent with the sibling restore-points route.
	if _, err := h.db.GetJob(id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	const maxLimit = 1000
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		parsed, err := strconv.Atoi(l)
		if err != nil || parsed < 1 {
			respondError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		if parsed > maxLimit {
			parsed = maxLimit
		}
		limit = parsed
	}
	runs, err := h.db.GetJobRuns(id, limit)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	// Always return an array shape — never JSON null. Front-ends call
	// .length and .map on the response and would throw on null.
	if runs == nil {
		runs = []db.JobRun{}
	}
	respondJSON(w, http.StatusOK, runs)
}

func (h *JobHandler) GetRestorePoints(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	job, err := h.db.GetJob(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	rps, err := h.db.ListRestorePoints(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	annotated := runner.AnnotateRestorePoints(job, rps)
	if annotated == nil {
		annotated = []runner.AnnotatedRestorePoint{}
	}
	respondJSON(w, http.StatusOK, annotated)
}

// RestorePointContents returns the list of files inside an archive at a
// restore point, sourced from the engine-side tar index sidecar.
//
//	GET /api/v1/jobs/{id}/restore-points/{rpid}/contents?item=<itemName>&file=<archiveName>
//
// `item` selects the per-item subdirectory under the restore point's storage
// path (e.g. "Flash Drive"). `file` is the archive basename — when omitted
// the handler scans for any "*.index.json[.age]" sidecar and uses the first
// it finds (so callers can omit the file parameter for single-archive items
// like folders / plugins).
//
// On encrypted jobs the sidecar is uploaded as `<archive>.index.json.age`
// and is decrypted on the fly using the runner's configured passphrase.
// Returns 404 when no index sidecar exists (e.g. backups produced before
// this feature was added); the restore wizard falls back to whole-archive
// extraction in that case.
func (h *JobHandler) RestorePointContents(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	rpID, ok := parseID(w, r, "rpid")
	if !ok {
		return
	}

	rp, err := h.db.GetRestorePoint(rpID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "restore point not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	if rp.JobID != jobID {
		respondError(w, http.StatusNotFound, "restore point not found")
		return
	}

	itemName := strings.TrimSpace(r.URL.Query().Get("item"))
	if itemName == "" {
		respondError(w, http.StatusBadRequest, "item query parameter is required")
		return
	}
	// Guard against browsing an item that this restore point never captured
	// (e.g. an item added to the job after these backups ran). Without this
	// the storage lookup below fails with a generic 500.
	if members, known := rp.BackedUpItems(); known {
		if _, ok := members[itemName]; !ok {
			respondError(w, http.StatusNotFound, "this item is not in the selected restore point")
			return
		}
	}
	archiveName := strings.TrimSpace(r.URL.Query().Get("file"))
	// Container manifests need synthetic-key resolution; folder and plugin
	// manifests must pass through untouched (see dedupManifestToTarIndex).
	itemType := h.itemType(r.Context(), jobID, rp, itemName)

	job, err := h.db.GetJob(jobID)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	dest, err := h.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		respondInternalError(w, err)
		return
	}

	// Dedup points carry a complete manifest and restore directly from it —
	// no chain merge (and no resurrection, issue #231). Check before the
	// chain branch so dedup increments browse as exactly their manifest.
	if mID, isDedup := runner.ResolveItemManifestID(rp, itemName); isDedup {
		// One repo open serves the item manifest and every volume
		// sub-manifest it points at.
		getManifest, closeSession, err := h.runner.OpenDedupManifestsContext(r.Context(), dest)
		if err != nil {
			if respondDedupLocked(w, err) {
				return
			}
			respondInternalError(w, err)
			return
		}
		defer closeSession()
		getValid := validatedManifests(getManifest)
		manifest, err := getValid(mID)
		if err != nil {
			respondInternalError(w, err)
			return
		}
		respondJSON(w, http.StatusOK, dedupManifestToTarIndex(itemName, itemType, manifest, getValid))
		return
	}

	// Restoring a classic incremental/differential point replays the whole
	// chain, so the file picker must show the merged chain contents — this
	// point's own index only lists the files that changed in this increment
	// (often none, which rendered as an empty picker).
	if rp.BackupType == "incremental" || rp.BackupType == "differential" {
		chain, chainErr := h.runner.BuildRestoreChain(rp)
		if chainErr != nil || len(chain) < 2 {
			// Fail closed: a broken/incomplete chain must not silently browse
			// as just this increment's delta.
			log.Printf("api: restore point %d: chain walk failed (len=%d): %v", rp.ID, len(chain), chainErr) // #nosec G706 //nolint:gosec // IDs are validated int64s, err is from the internal DB layer
			respondError(w, http.StatusNotFound, "restore chain is incomplete; file browsing is unavailable for this restore point")
			return
		}
		h.respondMergedChainContents(r.Context(), w, chain, dest, itemName, itemType, archiveName)
		return
	}

	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	defer storage.CloseAdapter(adapter)

	idx, err := h.classicItemIndex(adapter, rp.StoragePath, itemName, itemType, archiveName)
	switch {
	case errors.Is(err, errNoIndexSidecar):
		respondError(w, http.StatusNotFound, errNoIndexSidecar.Error())
		return
	case errors.Is(err, errIndexEncryptedNoPassphrase):
		respondError(w, http.StatusFailedDependency, errIndexEncryptedNoPassphrase.Error())
		return
	case err != nil:
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, idx)
}

// dedupKeyMismatchCode is the stable error code for a dedup destination this
// server's vault.key cannot open (#451), so clients need not match text.
const dedupKeyMismatchCode = "dedup_key_mismatch"

// respondDedupLocked answers err when no key opened a dedup destination, and
// reports whether it did. The request is fine but depends on the original
// vault.key or a backup passphrase (424), or on storage that failed (503; 502
// would tell the UI that the daemon is down).
func respondDedupLocked(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, dedup.ErrServerKeyMismatch):
		respondJSON(w, http.StatusFailedDependency, map[string]string{
			"error": dedup.UnlockHint(err),
			"code":  dedupKeyMismatchCode,
		})
	case errors.Is(err, dedup.ErrEscrowUnreadable):
		log.Printf("api: open dedup destination: %v", err)
		respondError(w, http.StatusServiceUnavailable, dedup.UnlockHint(err))
	default:
		return false
	}
	return true
}

// errIndexEncryptedNoPassphrase marks a chain-step index that cannot be read
// because it is age-encrypted and no passphrase is configured.
var errIndexEncryptedNoPassphrase = errors.New("index is encrypted but no passphrase is configured")

// respondMergedChainContents merges the per-item indexes of every restore
// point in the chain (oldest full first) and responds with the union, later
// steps overriding earlier ones by path — mirroring what a chain restore
// actually produces on disk. A step is skipped only when its metadata
// conclusively shows the item was not captured by that step; a missing or
// unreadable index otherwise fails the request (fail closed) so the wizard
// falls back to whole-item restore instead of presenting a partial file list.
func (h *JobHandler) respondMergedChainContents(ctx context.Context, w http.ResponseWriter, chain []db.RestorePoint, dest db.StorageDestination, itemName, itemType, archiveName string) {
	var adapter storage.Adapter
	getAdapter := func() (storage.Adapter, error) {
		if adapter == nil {
			a, err := storage.NewAdapter(dest.Type, dest.Config)
			if err != nil {
				return nil, err
			}
			adapter = a
		}
		return adapter, nil
	}
	defer func() {
		if adapter != nil {
			storage.CloseAdapter(adapter)
		}
	}()

	merged := make(map[string]engine.TarIndexEntry)
	for i, step := range chain {
		// Skip steps that conclusively did not capture this item (e.g. the
		// item was added to the job after this step's backup ran).
		if members, known := step.BackedUpItems(); known {
			if _, ok := members[itemName]; !ok {
				continue
			}
		}
		// The `file` query targets the selected (newest) point's archive;
		// parent steps auto-discover their own sidecar.
		stepArchive := ""
		if i == len(chain)-1 {
			stepArchive = archiveName
		}
		idx, err := h.itemIndexForPoint(ctx, getAdapter, step, dest, itemName, itemType, stepArchive)
		if err != nil {
			if errors.Is(err, errIndexEncryptedNoPassphrase) {
				respondError(w, http.StatusFailedDependency, errIndexEncryptedNoPassphrase.Error())
				return
			}
			if respondDedupLocked(w, err) {
				return
			}
			if i < len(chain)-1 && itemType == "plugin" && errors.Is(err, errNoIndexSidecar) &&
				pluginStepHasNoConfig(getAdapter, path.Join(step.StoragePath, itemName)) {
				continue
			}
			log.Printf("api: restore point %d: chain step %d index unavailable: %v", chain[len(chain)-1].ID, step.ID, err) // #nosec G706 //nolint:gosec // IDs are validated int64s, err is from an admin-configured adapter
			respondError(w, http.StatusNotFound, fmt.Sprintf(
				"index for chain step %d is missing or unreadable; file browsing is unavailable for this restore point", step.ID))
			return
		}
		for _, f := range idx.Files {
			merged[f.Path] = f
		}
	}

	// When the newest point has an authoritative listing, drop merged
	// entries absent from it — the chain-restore prune pass removes those
	// files, so the picker must not offer them (issue #231). Without a
	// listing (pre-listing backups) the union stays, matching the restore.
	newest := chain[len(chain)-1]
	if listing, ok := h.effectiveListing(getAdapter, dest, newest, itemName, itemType); ok {
		keep := make(map[string]struct{}, len(listing.Files))
		for _, f := range listing.Files {
			keep[f.Path] = struct{}{}
		}
		for p := range merged {
			if _, ok := keep[p]; !ok {
				delete(merged, p)
			}
		}
	}

	files := make([]engine.TarIndexEntry, 0, len(merged))
	for _, f := range merged {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	respondJSON(w, http.StatusOK, engine.TarIndex{Version: 1, Archive: itemName, Files: files})
}

// pluginStepHasNoConfig reports whether a classic plugin backup holds only the
// installer. It then has no index because there is nothing to list, not because
// the index was lost (#1025).
func pluginStepHasNoConfig(getAdapter func() (storage.Adapter, error), itemPrefix string) bool {
	adapter, err := getAdapter()
	if err != nil {
		return false
	}
	entries, err := adapter.List(itemPrefix)
	if err != nil {
		return false
	}
	installer := false
	for _, e := range entries {
		name := path.Base(e.Path)
		if strings.HasPrefix(name, "config.tar") {
			return false
		}
		if strings.HasSuffix(strings.TrimSuffix(name, ".age"), ".plg") {
			installer = true
		}
	}
	return installer
}

// itemType resolves an item's type ("container", "folder", "plugin", …).
//
// The Restore Point's own record comes first: it describes the data being
// browsed, and it outlives the item's place in the job (#669). For untyped
// points that hold the item, evidence from the backup run and sibling points
// is checked next (#835, #843) so a current job item that later reused the
// same name with a different type cannot misclassify the older point. The
// job's current item is the last fallback for legacy points with neither
// recorded types nor run-log evidence. Returns "" when nothing knows the item.
// Callers treat that as "not a container", which is the safe default: it
// leaves manifest keys untouched rather than dropping paths that only look
// synthetic.
func (h *JobHandler) itemType(ctx context.Context, jobID int64, rp db.RestorePoint, itemName string) string {
	if kind := rp.RecordedItemTypes()[itemName]; kind != "" {
		return kind
	}
	// Only an item this point holds can have evidence worth reading.
	if members, known := rp.BackedUpItems(); known {
		if _, member := members[itemName]; member {
			if kind := h.resolvedPointItemTypes(ctx, rp)([]string{itemName})[itemName]; kind != "" {
				return kind
			}
		}
	}
	items, err := h.db.GetJobItems(jobID)
	if err != nil {
		// The item name is caller-supplied, so it is deliberately left out of the
		// log line; the job ID identifies the failure well enough.
		log.Printf("api: restore contents: cannot resolve item types for job %d: %v", jobID, err) // #nosec G706 //nolint:gosec // jobID is a validated int64, err is from the internal DB layer
		return ""
	}
	for _, it := range items {
		if it.ItemName == itemName {
			return it.ItemType
		}
	}
	return ""
}

// resolvedPointItemTypes returns a function that resolves the types of the
// given names in rp from evidence (see db.ResolvePointItemTypesContext). If
// the evidence can't be read it returns no types, so an untyped item stays
// unresolved and is refused rather than restored with a guessed type.
func (h *JobHandler) resolvedPointItemTypes(ctx context.Context, rp db.RestorePoint) func(names []string) map[string]string {
	return func(names []string) map[string]string {
		resolved, err := h.db.ResolvePointItemTypesContext(ctx, rp, names)
		if err != nil {
			log.Printf("api: restore point %d: resolving item types: %v", rp.ID, err) // #nosec G706 -- rp.ID is an int64 from the DB; err is from the internal DB layer
			return nil
		}
		return resolved
	}
}

// itemIndexForPoint fetches one restore point's index for an item: the dedup
// manifest for chunked points, otherwise the tar-index sidecar (decrypting
// .age sidecars with the configured passphrase).
func (h *JobHandler) itemIndexForPoint(ctx context.Context, getAdapter func() (storage.Adapter, error), rp db.RestorePoint, dest db.StorageDestination, itemName, itemType, archiveName string) (engine.TarIndex, error) {
	if mID, isDedup := runner.ResolveItemManifestID(rp, itemName); isDedup {
		getManifest, closeSession, err := h.runner.OpenDedupManifestsContext(ctx, dest)
		if err != nil {
			return engine.TarIndex{}, err
		}
		defer closeSession()
		getValid := validatedManifests(getManifest)
		manifest, err := getValid(mID)
		if err != nil {
			return engine.TarIndex{}, err
		}
		return dedupManifestToTarIndex(itemName, itemType, manifest, getValid), nil
	}

	adapter, err := getAdapter()
	if err != nil {
		return engine.TarIndex{}, err
	}
	return h.classicItemIndex(adapter, rp.StoragePath, itemName, itemType, archiveName)
}

// effectiveListing reads the newest chain step's authoritative listing, in the
// same path vocabulary as the merged chain contents it prunes.
//
// That last part is the whole point. A container's listing sidecars are
// per-volume and volume-relative (`settings.yml`), while the merged listing is
// container-absolute (`/config/settings.yml`) — comparing the two directly
// keeps nothing and empties the picker. Containers therefore go through the
// same volume merge the index listing uses, and everything else keeps reading
// its single sidecar.
func (h *JobHandler) effectiveListing(getAdapter func() (storage.Adapter, error), dest db.StorageDestination, rp db.RestorePoint, itemName, itemType string) (engine.TarIndex, bool) {
	if itemType == "container" {
		adapter, err := getAdapter()
		if err == nil {
			idx, ok, complete, err := h.containerVolumeIndex(adapter, path.Join(rp.StoragePath, itemName), itemName, engine.ListingSuffix)
			if err == nil && ok {
				if !complete {
					// A volume's listing is missing or unreadable, so this
					// listing under-reports. Pruning against it would delete
					// every inherited path for that volume; keeping the union
					// shows a file the restore may no longer write, which is
					// the safer of the two.
					log.Printf("api: restore contents: incomplete volume listing for restore point %d — skipping the chain prune", rp.ID) // #nosec G706 //nolint:gosec // rp.ID is a validated int64
					return engine.TarIndex{}, false
				}
				return idx, true
			}
		}
		// No volumes manifest (or the adapter is unavailable): fall through to
		// the single-sidecar read, whose paths match the single-archive
		// listing this point would then have produced.
	}
	return h.runner.ReadItemSidecar(dest, rp, itemName, engine.ListingSuffix)
}

// errNoIndexSidecar marks an item whose tar index sidecar is absent or
// unreadable at every candidate path.
var errNoIndexSidecar = errors.New("no readable tar index sidecar found for this item")

// classicItemIndex reads one non-dedup restore point's file listing for an item.
//
// A container is listed across ALL of its volumes at once, in container-internal
// absolute paths — the same vocabulary the dedup listing uses. Before this, the
// item directory was listed and the FIRST readable *.index.json won, so a
// multi-volume container showed one arbitrary volume's files under bare
// volume-relative names, with no way to tell which mount they belonged to and
// nothing to map a selection back onto at restore time (issue #275).
//
// An explicit archiveName still addresses one archive directly and is returned
// verbatim; so is a container backed up before volumes.json existed, since
// without it there is nothing to attribute paths to.
func (h *JobHandler) classicItemIndex(adapter storage.Adapter, storagePath, itemName, itemType, archiveName string) (engine.TarIndex, error) {
	itemPrefix := path.Join(storagePath, itemName)
	if itemType == "container" && archiveName == "" {
		idx, ok, _, err := h.containerVolumeIndex(adapter, itemPrefix, itemName, engine.IndexSuffix)
		if err != nil {
			return engine.TarIndex{}, err
		}
		if ok {
			return idx, nil
		}
		log.Printf("api: restore contents: no volumes manifest under %q — falling back to the single-archive listing", itemPrefix) // #nosec G706 //nolint:gosec // itemPrefix is built from vault-controlled storage paths
	}
	return h.singleArchiveIndex(adapter, itemPrefix, archiveName)
}

// containerVolumeIndex merges every backed-up volume's sidecar into one
// listing, each entry prefixed with the volume's container-internal mount
// destination. suffix selects which sidecar to merge: engine.IndexSuffix for
// the browsable contents, engine.ListingSuffix for the effective listing the
// chain prune compares against.
//
// ok=false means this restore point has no volumes.json to attribute paths
// with, so the caller must fall back. complete=false means at least one
// backed-up volume's sidecar was missing or unreadable and its entries are
// absent: fine for a listing, which degrades by a volume rather than failing,
// but never safe to prune a chain against — an omitted volume would take every
// inherited path with it.
func (h *JobHandler) containerVolumeIndex(adapter storage.Adapter, itemPrefix, itemName, suffix string) (engine.TarIndex, bool, bool, error) {
	entries, err := adapter.List(itemPrefix)
	if err != nil {
		return engine.TarIndex{}, false, false, err
	}
	byName := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.IsDir {
			byName[path.Base(e.Path)] = e.Path
		}
	}
	open := func(name string) (io.ReadCloser, error) {
		p, ok := byName[name]
		if !ok {
			if p, ok = byName[name+".age"]; !ok {
				return nil, errNoIndexSidecar
			}
		}
		return h.openMaybeEncrypted(adapter, p)
	}

	manifestRC, err := open("volumes.json")
	if err != nil {
		// No manifest (or it cannot be decrypted): nothing to attribute
		// volume paths with.
		return engine.TarIndex{}, false, false, nil
	}
	var volumes []struct {
		Destination string `json:"destination"`
		BackedUp    bool   `json:"backed_up"`
		Archive     string `json:"archive,omitempty"`
		IsFile      bool   `json:"is_file,omitempty"`
	}
	decodeErr := bounded.DecodeJSON(manifestRC, bounded.ManifestBytes, &volumes)
	_ = manifestRC.Close()
	if decodeErr != nil {
		return engine.TarIndex{}, false, false, nil
	}

	complete := true
	mounts := make([]string, 0, len(volumes))
	for _, v := range volumes {
		if v.Destination != "" {
			mounts = append(mounts, v.Destination)
		}
	}
	files := make([]engine.TarIndexEntry, 0, len(volumes))
	for _, v := range volumes {
		if !v.BackedUp || v.Archive == "" || v.Destination == "" {
			continue
		}
		rc, openErr := open(v.Archive + suffix)
		if openErr != nil {
			// A volume archived in an earlier step of a chain has no index
			// here; the chain merge picks it up from that step. Degrading the
			// listing beats failing the whole request over one volume.
			complete = false
			log.Printf("api: restore contents: no %s sidecar for a volume archive under %q — omitting it", suffix, itemPrefix) // #nosec G706 //nolint:gosec // itemPrefix is built from vault-controlled storage paths
			continue
		}
		volIdx, readErr := engine.ReadTarIndex(rc)
		_ = rc.Close()
		if readErr != nil {
			complete = false
			log.Printf("api: restore contents: unreadable volume %s under %q: %v — omitting it", suffix, itemPrefix, readErr) // #nosec G706 //nolint:gosec // itemPrefix is vault-controlled, err is from the index decoder
			continue
		}
		if v.IsFile {
			// A single-file bind mount: the destination IS the file, and the
			// archive holds it under its base name.
			for _, f := range volIdx.Files {
				f.Path = engine.ContainerVolumePath(v.Destination, "")
				files = append(files, f)
			}
			continue
		}
		for _, f := range volIdx.Files {
			f.Path = engine.ContainerVolumePath(v.Destination, f.Path)
			if f.IsSymlink && !engine.ContainerVolumeOwns(v.Destination, f.Path, mounts) {
				continue // a deeper mount covers this link, and a pick restores that
			}
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return engine.TarIndex{Version: 1, Archive: itemName, Files: files}, true, complete, nil
}

// openMaybeEncrypted opens a stored sidecar, transparently decrypting an .age
// path with the configured passphrase.
func (h *JobHandler) openMaybeEncrypted(adapter storage.Adapter, storedPath string) (io.ReadCloser, error) {
	rc, err := adapter.Read(storedPath)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(storedPath, ".age") {
		return rc, nil
	}
	pass := h.runner.ResolvePassphrase()
	if pass == "" {
		_ = rc.Close()
		return nil, errIndexEncryptedNoPassphrase
	}
	dec, err := crypto.DecryptReader(pass, rc)
	if err != nil {
		_ = rc.Close()
		return nil, err
	}
	return multiCloseReader{Reader: dec, closes: []io.Closer{dec, rc}}, nil
}

// multiCloseReader closes a decrypting reader and the underlying storage reader
// together, so a caller only has to close what it was handed.
type multiCloseReader struct {
	io.Reader
	closes []io.Closer
}

func (r multiCloseReader) Close() error {
	var firstErr error
	for _, c := range r.closes {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// singleArchiveIndex reads one archive's tar index sidecar — the pre-existing
// behaviour, still used for non-container items and for an explicitly
// addressed archive.
func (h *JobHandler) singleArchiveIndex(adapter storage.Adapter, itemPrefix, archiveName string) (engine.TarIndex, error) {
	candidates, err := resolveIndexCandidates(adapter, itemPrefix, archiveName)
	if err != nil {
		return engine.TarIndex{}, err
	}
	for _, candidate := range candidates {
		rc, openErr := h.openMaybeEncrypted(adapter, candidate)
		if errors.Is(openErr, errIndexEncryptedNoPassphrase) {
			return engine.TarIndex{}, openErr
		}
		if openErr != nil {
			continue
		}
		idx, readErr := engine.ReadTarIndex(rc)
		_ = rc.Close()
		if readErr != nil {
			return engine.TarIndex{}, readErr
		}
		return idx, nil
	}
	return engine.TarIndex{}, errNoIndexSidecar
}

// resolveIndexCandidates returns the list of storage paths to probe for the
// requested archive's tar index sidecar. When `archiveName` is supplied the
// list is just the two encryption variants of `<itemPrefix>/<archive>.index.json`.
// Otherwise the item directory is listed and any `*.index.json[.age]` files
// found are returned in their natural order (alphabetical from List()).
func resolveIndexCandidates(adapter storage.Adapter, itemPrefix, archiveName string) ([]string, error) {
	if archiveName != "" {
		// Strip any user-supplied .age suffix so we always probe the plain
		// path first then the encrypted variant.
		base := strings.TrimSuffix(archiveName, ".age")
		stem := path.Join(itemPrefix, base+engine.IndexSuffix)
		return []string{stem, stem + ".age"}, nil
	}
	entries, err := adapter.List(itemPrefix)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		base := path.Base(e.Path)
		if strings.HasSuffix(base, engine.IndexSuffix) || strings.HasSuffix(base, engine.IndexSuffix+".age") {
			out = append(out, e.Path)
		}
	}
	return out, nil
}

// RetentionPreview returns the impact of a hypothetical Long-Term Retention
// (LTR) policy against the job's current restore points without actually
// applying it. Used by the Jobs wizard to show "would keep X of Y" as the
// user tunes the keep_* fields. The lists cover every Destination that holds
// the Job's points: a Secondary with its own retention keeps it, and points
// that retention never deletes count as kept directly.
//
//	GET /api/v1/jobs/{id}/retention-preview?keep_latest=3&keep_daily=7&keep_weekly=4&keep_monthly=12&keep_yearly=5
//
//	Returns: {
//	  "total_restore_points": N,
//	  "kept_directly":        []int64,  // IDs the policy would keep outright
//	  "kept_with_ancestors":  []int64,  // IDs kept once chain protection is layered on
//	  "would_delete":         []int64,  // IDs that would be pruned
//	}
func (h *JobHandler) RetentionPreview(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	job, err := h.db.GetJob(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "job not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	rps, err := h.db.ListRestorePoints(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if job.IsLegacyHistory() {
		keptIDs := make([]int64, 0, len(rps))
		for _, rp := range rps {
			keptIDs = append(keptIDs, rp.ID)
		}
		respondJSON(w, http.StatusOK, map[string]any{
			"total_restore_points": len(rps),
			"kept_directly":        keptIDs,
			"kept_with_ancestors":  keptIDs,
			"would_delete":         []int64{},
			"policy_active":        false,
			"legacy_exempt":        true,
		})
		return
	}
	q := r.URL.Query()
	parseN := func(key string) int {
		if s := q.Get(key); s != "" {
			if n, err := strconv.Atoi(s); err == nil && n >= 0 {
				return n
			}
		}
		return 0
	}
	draft := retention.Policy{
		Latest:  parseN("keep_latest"),
		Daily:   parseN("keep_daily"),
		Weekly:  parseN("keep_weekly"),
		Monthly: parseN("keep_monthly"),
		Yearly:  parseN("keep_yearly"),
	}
	if !draft.Active() {
		respondJSON(w, http.StatusOK, map[string]any{
			"total_restore_points": len(rps),
			"kept_directly":        []int64{},
			"kept_with_ancestors":  []int64{},
			"would_delete":         []int64{},
			"policy_active":        false,
		})
		return
	}

	untouched, err := h.untouchedByRetention(job, rps)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	plan := retention.Preview(retention.Input{
		Job: job, Points: rps, Draft: &draft, Untouched: untouched, Now: time.Now(),
	})
	directIDs := make([]int64, 0, len(rps))
	protectedIDs := make([]int64, 0, len(rps))
	deleteIDs := make([]int64, 0, len(rps))
	for _, rp := range rps {
		switch plan.Of(rp.ID).Outcome {
		case retention.Expired:
			deleteIDs = append(deleteIDs, rp.ID)
			continue
		case retention.KeptDirectly, retention.Exempt:
			directIDs = append(directIDs, rp.ID)
		}
		protectedIDs = append(protectedIDs, rp.ID)
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"total_restore_points": len(rps),
		"kept_directly":        directIDs,
		"kept_with_ancestors":  protectedIDs,
		"would_delete":         deleteIDs,
		"policy_active":        true,
	})
}

// untouchedByRetention returns the Destinations among points that no sweep
// deletes from: read-only ones, and those Vault no longer has.
func (h *JobHandler) untouchedByRetention(job db.Job, points []db.RestorePoint) (map[int64]bool, error) {
	untouched := make(map[int64]bool)
	for _, rp := range points {
		destID := db.EffectiveStorageDestID(rp, job)
		if _, checked := untouched[destID]; checked {
			continue
		}
		dest, err := h.db.GetStorageDestination(destID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
		untouched[destID] = err != nil || dest.IsReadOnlyLegacy()
	}
	return untouched, nil
}

// VerifyRestorePoint kicks off a verification of a restore point.
//
//	POST /api/v1/jobs/{id}/restore-points/{rpid}/verify  {"mode": "quick"|"deep", "passphrase": "..."}
//
// Returns 202 + {"verify_run_id": N} so the caller can poll
// GET /verify-runs/{vrid} or subscribe to WebSocket verify_progress events.
func (h *JobHandler) VerifyRestorePoint(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	rpID, ok := parseID(w, r, "rpid")
	if !ok {
		return
	}
	var req struct {
		Mode       string `json:"mode"`
		Passphrase string `json:"passphrase,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.Mode == "" {
		req.Mode = string(runner.VerifyModeQuick)
	}
	mode := runner.VerifyMode(strings.ToLower(req.Mode))
	if !mode.IsValid() {
		respondError(w, http.StatusBadRequest, "mode must be 'quick' or 'deep'")
		return
	}

	rp, err := h.db.GetRestorePoint(rpID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "restore point not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	if rp.JobID != jobID {
		respondError(w, http.StatusNotFound, "restore point not found")
		return
	}

	id, err := h.runner.RunVerifyWithPassphrase(rp, mode, req.Passphrase)
	if errors.Is(err, runner.ErrRunnerDraining) {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]any{
		"verify_run_id":    id,
		"restore_point_id": rp.ID,
		"mode":             string(mode),
	})
}

// GetVerifyRun returns the current state of a verify run.
//
//	GET /api/v1/jobs/{id}/verify-runs/{vrid}
func (h *JobHandler) GetVerifyRun(w http.ResponseWriter, r *http.Request) {
	_, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	vrID, ok := parseID(w, r, "vrid")
	if !ok {
		return
	}
	vr, err := h.db.GetVerifyRun(vrID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "verify run not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, vr)
}

// ListRestorePointVerifyRuns returns recent verify runs for a restore
// point. Used by the UI to render the per-restore-point verify-history
// badge ("Verified Deep · 2h ago ✓").
//
//	GET /api/v1/jobs/{id}/restore-points/{rpid}/verify-runs?limit=10
func (h *JobHandler) ListRestorePointVerifyRuns(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	rpID, ok := parseID(w, r, "rpid")
	if !ok {
		return
	}
	rp, err := h.db.GetRestorePoint(rpID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "restore point not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	if rp.JobID != jobID {
		respondError(w, http.StatusNotFound, "restore point not found")
		return
	}
	limit := 10
	if s := r.URL.Query().Get("limit"); s != "" {
		if n, parseErr := strconv.Atoi(s); parseErr == nil && n > 0 {
			limit = n
		}
	}
	rows, err := h.db.ListVerifyRunsForRestorePoint(rpID, limit)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, rows)
}

// DeleteRestorePoint deletes a single restore point and its storage files.
//
//	DELETE /api/v1/jobs/{id}/restore-points/{rpid}
func (h *JobHandler) DeleteRestorePoint(w http.ResponseWriter, r *http.Request) {
	jobID, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	rpID, ok := parseID(w, r, "rpid")
	if !ok {
		return
	}

	rp, err := h.db.GetRestorePoint(rpID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "restore point not found")
			return
		}
		respondInternalError(w, err)
		return
	}
	if rp.JobID != jobID {
		respondError(w, http.StatusNotFound, "restore point not found")
		return
	}
	if rp.IsLegacy() {
		respondError(w, http.StatusConflict, "legacy history restore points cannot be deleted through ordinary restore point deletion")
		return
	}
	if job, jErr := h.db.GetJob(jobID); jErr == nil && job.IsLegacyHistory() {
		respondError(w, http.StatusConflict, "legacy history restore points cannot be deleted through ordinary restore point deletion")
		return
	}

	// Capture the storage destination before deleting the DB row, then sweep
	// the files asynchronously (issue #111) — deleting a large restore point on
	// a slow remote can outlast the HTTP client and surface as a spurious
	// "daemon unavailable" even though the delete succeeds.
	var (
		cleanupDest db.StorageDestination
		doCleanup   bool
	)
	if rp.StoragePath != "" {
		job, jErr := h.db.GetJob(jobID)
		switch {
		case jErr == nil:
			dest, dErr := h.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
			switch {
			case dErr == nil:
				cleanupDest, doCleanup = dest, true
			case errors.Is(dErr, db.ErrNotFound):
				// Orphaned job (issue #113): no destination to clean.
				log.Printf("handlers: restore point %d's job %d has no storage destination; deleting record only", rpID, jobID) // #nosec G706 //nolint:gosec // jobID and rpID are int64 from URL params
			default:
				respondInternalError(w, dErr)
				return
			}
		case errors.Is(jErr, db.ErrNotFound):
			// Job gone but the restore point row lingers; delete the record only.
		default:
			respondInternalError(w, jErr)
			return
		}
	}

	if err := h.db.DeleteRestorePoint(rpID); err != nil {
		respondInternalError(w, err)
		return
	}

	h.db.LogActivity("info", "system", fmt.Sprintf("Restore point #%d deleted", rpID),
		fmt.Sprintf(`{"restore_point_id":%d,"job_id":%d}`, rpID, jobID))

	if doCleanup {
		h.runner.CleanupRestorePointStorageAsync(jobID, rpID, cleanupDest, rp.StoragePath)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RunNow triggers an immediate backup run for a job.
//
//	POST /api/v1/jobs/{id}/run
func (h *JobHandler) RunNow(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	job, err := h.db.GetJob(id)
	if err != nil {
		respondError(w, http.StatusNotFound, "job not found")
		return
	}
	if job.IsLegacyHistory() {
		respondError(w, http.StatusBadRequest, runner.ErrLegacyHistoryJobExecution.Error())
		return
	}

	// Run the backup asynchronously. Manual "run now" invocations bypass
	// automatic retry scheduling — the user can re-press the button.
	if err := h.runner.StartJobManual(id); err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"message": "backup started",
		"job_id":  id,
	})
}

// Cancel requests cancellation of a currently running job.
//
//	POST /api/v1/jobs/{id}/cancel
func (h *JobHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if err := h.runner.CancelJob(id); err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]any{
		"message": "cancellation requested",
		"job_id":  id,
	})
}

// CancelQueueEntry requests cancellation of a queued job or restore operation before it runs.
//
//	POST /api/v1/queue/{id}/cancel
func (h *JobHandler) CancelQueueEntry(w http.ResponseWriter, r *http.Request) {
	entryID := chi.URLParam(r, "id")
	if entryID == "" {
		respondError(w, http.StatusBadRequest, "missing queue entry id")
		return
	}
	if err := h.runner.CancelQueueEntry(entryID); err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	respondJSON(w, http.StatusAccepted, map[string]any{
		"message":  "queue entry cancellation requested",
		"entry_id": entryID,
	})
}

// RunnerStatus returns the current state of the backup/restore runner.
//
//	GET /api/v1/runner/status
func (h *JobHandler) RunnerStatus(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, h.runner.Status())
}

// RestorePointPreflight runs cheap pre-restore validation (storage reachable,
// backup present, decryptable, free space) so the UI can show a go/no-go
// checklist before a restore is started. It returns only the checks: the
// exact container and VM host paths come from RestorePointWriteTargets, so
// their slower metadata review never delays these checks.
//
//	POST /api/v1/jobs/{id}/restore-points/{rpid}/preflight
func (h *JobHandler) RestorePointPreflight(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.parseRestoreScope(w, r)
	if !ok {
		return
	}
	respondJSON(w, http.StatusOK, h.runner.PreflightRestore(r.Context(), scope.job, scope.point, scope.opts))
}

// RestorePointWriteTargets lists the exact host paths each selected
// container and VM restore writes, resolved with the review a Restore Request
// uses (#716). It takes the pre-flight's body and answers within
// writeTargetsBudget; items not reviewed in time report cancelled. Assistant
// Keys cannot reach this route, so these paths stay out of assistant
// responses.
//
//	POST /api/v1/jobs/{id}/restore-points/{rpid}/write-targets
func (h *JobHandler) RestorePointWriteTargets(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.parseRestoreScope(w, r)
	if !ok {
		return
	}
	respondJSON(w, http.StatusOK, writeTargetsResponse{
		Items: h.previewWriteTargets(r.Context(), scope),
	})
}

type writeTargetsResponse struct {
	Items []restorerequest.ItemWriteTargets `json:"items"`
}

// maxWriteTargetItems bounds the bounded-metadata reviews one request runs;
// later items report too_many_items. A var for tests.
var maxWriteTargetItems = 32

// writeTargetsBudget bounds one write-targets request. It stays well inside
// the smallest limit on the route: the Unraid proxy's 10 s default
// (VAULT_HTTP_TIMEOUT_DEFAULT in plugin/pages/include/api.php), then the
// browser's 15 s and ServerWriteTimeout. A var for tests.
var writeTargetsBudget = 8 * time.Second

// previewWriteTarget reviews one item. A var so tests can slow it down.
var previewWriteTarget = restorerequest.PreviewWriteTargets

// restoreScope is a validated pre-flight or write-targets request.
type restoreScope struct {
	job        db.Job
	point      db.RestorePoint
	targets    []restoreTarget
	opts       runner.PreflightRestoreOptions
	passphrase string
}

// parseRestoreScope decodes and validates the body the pre-flight and
// write-targets routes share, writing the error response when it fails.
func (h *JobHandler) parseRestoreScope(w http.ResponseWriter, r *http.Request) (restoreScope, bool) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return restoreScope{}, false
	}
	rpID, ok := parseID(w, r, "rpid")
	if !ok {
		return restoreScope{}, false
	}
	var req struct {
		Passphrase  string            `json:"passphrase"`
		Destination string            `json:"destination"`
		Items       []string          `json:"items"`
		ItemTypes   map[string]string `json:"item_types"`
	}
	// The body can be empty or contain exactly one JSON value.
	decoder := json.NewDecoder(r.Body)
	decodeErr := decoder.Decode(&req)
	if decodeErr == nil {
		decodeErr = decoder.Decode(new(json.RawMessage))
	}
	if !errors.Is(decodeErr, io.EOF) {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return restoreScope{}, false
	}
	opts := runner.PreflightRestoreOptions{Passphrase: req.Passphrase, Destination: req.Destination, Items: req.Items}
	// Unscoped requests still accept either kind of destination.
	if len(req.Items) == 0 && req.Destination != "" {
		opts.DestinationIsZFS = engine.ValidZFSDatasetName(req.Destination)
		normalized, err := restoreDestinationFor(req.Destination, opts.DestinationIsZFS)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid destination: "+err.Error())
			return restoreScope{}, false
		}
		opts.Destination = normalized
	}

	job, err := h.db.GetJob(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "job not found")
			return restoreScope{}, false
		}
		respondInternalError(w, err)
		return restoreScope{}, false
	}
	rp, err := h.db.GetRestorePoint(rpID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			respondError(w, http.StatusNotFound, "restore point not found")
			return restoreScope{}, false
		}
		respondInternalError(w, err)
		return restoreScope{}, false
	}
	if rp.JobID != id {
		respondError(w, http.StatusNotFound, "restore point not found")
		return restoreScope{}, false
	}
	var targets []restoreTarget
	if len(req.Items) > 0 {
		jobItems, err := h.db.GetJobItems(id)
		if err != nil {
			respondInternalError(w, fmt.Errorf("fetching job items: %w", err))
			return restoreScope{}, false
		}
		targets, err = resolveNamedRestoreTargets(jobItems, rp, req.Items, req.ItemTypes, h.resolvedPointItemTypes(r.Context(), rp))
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return restoreScope{}, false
		}
		if err := validateRestorePointTargets(rp, targets); err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return restoreScope{}, false
		}
		opts.ItemTypes = make(map[string]string, len(targets))
		for _, target := range targets {
			opts.ItemTypes[target.Name] = target.Type
		}
		if req.Destination != "" {
			opts.Destination, opts.DestinationIsZFS, err = restoreDestinationForTargets(req.Destination, targets)
			if err != nil {
				respondError(w, http.StatusBadRequest, "invalid destination: "+err.Error())
				return restoreScope{}, false
			}
		}
	}
	return restoreScope{job: job, point: rp, targets: targets, opts: opts, passphrase: req.Passphrase}, true
}

// previewWriteTargets resolves each selected container and VM restore's host
// paths with the review the restore itself applies. Other item types are
// left out: the wizard already knows their location, unless several items go
// to one custom location and each gets its own folder there. Reviews run in order on
// one goroutine; when the budget ends the reply goes out at once, even if a
// review ignores cancellation, and every unfinished item reports cancelled.
func (h *JobHandler) previewWriteTargets(ctx context.Context, scope restoreScope) []restorerequest.ItemWriteTargets {
	// A ZFS dataset destination selects only ZFS items, so none reach here.
	destinations := runner.RestoreDestinations(scope.opts.Destination, restoreTargetNames(scope.targets))
	unavailable := func(target restoreTarget, reason string) restorerequest.ItemWriteTargets {
		return restorerequest.ItemWriteTargets{Name: target.Name, Type: target.Type, Status: "unavailable",
			Reason: reason, WriteTargets: []restorerequest.WriteTarget{}}
	}
	var selected []restoreTarget
	for _, target := range scope.targets {
		if target.Type == "container" || target.Type == "vm" {
			selected = append(selected, target)
		}
	}
	items := make([]restorerequest.ItemWriteTargets, len(selected))
	reviewed := min(len(selected), maxWriteTargetItems)
	for i, target := range selected[reviewed:] {
		items[reviewed+i] = unavailable(target, "too_many_items")
	}

	ctx, cancel := context.WithTimeout(ctx, writeTargetsBudget)
	defer cancel()
	// Buffered so the reviewing goroutine never blocks after the reply.
	results := make(chan restorerequest.ItemWriteTargets, reviewed)
	review := previewWriteTarget
	go func() {
		for _, target := range selected[:reviewed] {
			if ctx.Err() != nil {
				return
			}
			results <- review(ctx, h.db, h.runner, restorerequest.Input{
				JobID: scope.job.ID, RestorePointID: scope.point.ID, ItemName: target.Name, ItemType: target.Type, Destination: destinations[target.Name],
			}, scope.passphrase)
		}
	}()
	done := 0
collect:
	for done < reviewed {
		select {
		case item := <-results:
			items[done] = item
			done++
		case <-ctx.Done():
			break collect
		}
	}
	for i := done; i < reviewed; i++ {
		items[i] = unavailable(selected[i], "cancelled")
	}
	if scope.opts.Destination != "" && len(destinations) > 1 {
		for _, target := range scope.targets {
			if target.Type != "folder" && target.Type != "plugin" {
				continue
			}
			folder := destinations[target.Name]
			items = append(items, restorerequest.ItemWriteTargets{Name: target.Name, Type: target.Type, Status: "resolved",
				WriteTargets: []restorerequest.WriteTarget{{Kind: "folder", Path: folder, Clearable: engine.CanClearRestoreTarget(folder)}}})
		}
	}
	return items
}

type restoreTarget struct {
	Name string
	Type string
}

func restoreTargetNames(targets []restoreTarget) []string {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.Name)
	}
	return names
}

// resolveNamedRestoreTargets resolves each requested name to a type. When
// requestedTypes names a type for an item (e.g. a historical entry chosen from
// the Restore wizard when the job now holds another type under the same name,
// #843), that type is validated against the Restore Point's recorded or
// resolved type (or a matching current job item on legacy untyped points).
// Otherwise, the job's item is used first, then the type the Restore Point
// recorded (#669), refusing a name the job and the point record with different
// types. A name neither knows takes the type resolved from evidence, when
// resolve is given and finds one (#835). Membership of the point is still
// checked by validateRestorePointTargets.
func resolveNamedRestoreTargets(jobItems []db.JobItem, point db.RestorePoint, names []string, requestedTypes map[string]string, resolve func(names []string) map[string]string) ([]restoreTarget, error) {
	types := make(map[string]string, len(jobItems))
	jobPairs := make(map[historicalItemKey]bool, len(jobItems))
	for _, item := range jobItems {
		types[item.ItemName] = item.ItemType
		jobPairs[historicalItemKey{name: item.ItemName, kind: item.ItemType}] = true
	}
	recorded := point.RecordedItemTypes()
	var unknown []string
	for _, name := range names {
		if recorded[name] != "" {
			continue
		}
		if requestedTypes[name] != "" {
			unknown = append(unknown, name)
		} else if _, inJob := types[name]; !inJob {
			unknown = append(unknown, name)
		}
	}
	var inferred map[string]string
	if len(unknown) > 0 && resolve != nil {
		inferred = resolve(unknown)
	}
	targets := make([]restoreTarget, 0, len(names))
	for _, name := range names {
		if reqType := requestedTypes[name]; reqType != "" {
			pointType := recorded[name]
			if pointType == "" {
				pointType = inferred[name]
			}
			if pointType != "" {
				if pointType != reqType {
					return nil, itemTypeChangedError(name, pointType, reqType)
				}
				targets = append(targets, restoreTarget{Name: name, Type: reqType})
				continue
			}
			if jobPairs[historicalItemKey{name: name, kind: reqType}] {
				targets = append(targets, restoreTarget{Name: name, Type: reqType})
				continue
			}
			if jobType, inJob := types[name]; inJob {
				return nil, itemTypeChangedError(name, jobType, reqType)
			}
			return nil, fmt.Errorf("item not found in job or restore point: %s", name)
		}
		itemType, ok := types[name]
		pointType := recorded[name]
		if !ok && pointType == "" {
			pointType = inferred[name]
		}
		if !ok {
			itemType, ok = pointType, pointType != ""
		} else if pointType != "" && pointType != itemType {
			// Browsing shows the point's recorded type; restoring the same data
			// with the job's current type would write it in the wrong layout.
			return nil, itemTypeChangedError(name, pointType, itemType)
		}
		if !ok || itemType == "" {
			return nil, fmt.Errorf("item not found in job or restore point: %s", name)
		}
		targets = append(targets, restoreTarget{Name: name, Type: itemType})
	}
	return targets, nil
}

// removedItemWithoutLocation returns the first folder or ZFS target that is no
// longer in the job with that name and type. Its original location comes from
// the job's item, so restoring it needs an explicit destination (#669, #843).
// Containers and VMs restore from their saved configuration and don't need one.
func removedItemWithoutLocation(jobID int64, targets []restoreTarget, database *db.DB) (string, error) {
	items, err := database.GetJobItems(jobID)
	if err != nil {
		return "", fmt.Errorf("loading job items: %w", err)
	}
	inJob := make(map[historicalItemKey]bool, len(items))
	for _, item := range items {
		inJob[historicalItemKey{name: item.ItemName, kind: item.ItemType}] = true
	}
	for _, t := range targets {
		if !inJob[historicalItemKey{name: t.Name, kind: t.Type}] && (t.Type == "folder" || t.Type == "zfs") {
			return t.Name, nil
		}
	}
	return "", nil
}

// itemTypeChangedError explains why a restore was refused: the Restore Point
// recorded the item as one type and the job or request now names another.
func itemTypeChangedError(name, recorded, current string) error {
	return fmt.Errorf("item type changed since this backup: %s was a %s, now a %s", name, recorded, current)
}

func validateRestorePointTargets(point db.RestorePoint, targets []restoreTarget) error {
	members, known := point.BackedUpItems()
	if !known {
		return nil
	}
	for _, target := range targets {
		if _, ok := members[target.Name]; !ok {
			return fmt.Errorf("%s is not in this restore point", target.Name)
		}
	}
	return nil
}

func restoreDestinationForTargets(dest string, targets []restoreTarget) (string, bool, error) {
	allZFS := !slices.ContainsFunc(targets, func(t restoreTarget) bool { return t.Type != "zfs" })
	// Each ZFS item force-receives into the destination.
	if allZFS && len(targets) > 1 {
		return "", true, errors.New("a destination can be given only when restoring one ZFS item; restore each item separately")
	}
	normalized, err := restoreDestinationFor(dest, allZFS)
	return normalized, allZFS, err
}

// Restore triggers a restore from a specific restore point.
//
//	POST /api/v1/jobs/{id}/restore
func (h *JobHandler) Restore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RestorePointID int64             `json:"restore_point_id"`
		Items          []string          `json:"items"`
		ItemTypes      map[string]string `json:"item_types"`
		ItemName       string            `json:"item_name"`
		ItemType       string            `json:"item_type"`
		Destination    string            `json:"destination"`
		Passphrase     string            `json:"passphrase"`
		// FilePaths is the optional per-item include-list used by the
		// partial-restore file picker. Keys are item names; values are
		// tar entry paths chosen from the index sidecar. Items absent
		// from this map (or with an empty slice) restore everything.
		FilePaths map[string][]string `json:"file_paths"`
		// CleanDestination asks each item's restore to replace its target's
		// contents rather than merge the backup on top of them (issue #321).
		// Omitted means false (#944): clearing deletes files the backup does
		// not hold, so a caller has to ask for it explicitly.
		CleanDestination bool `json:"clean_destination"`
		// AllowHostPrivileges approves host-level container settings from a
		// backup this server cannot vouch for, such as an imported one.
		AllowHostPrivileges bool `json:"allow_host_privileges"`
		// AllowUnpinnedImage accepts a container image's current tag when the
		// backup-time digest is missing or cannot be obtained.
		AllowUnpinnedImage bool `json:"allow_unpinned_image"`
		// DisableAutostart sets startArray="no" in a restored Flash Drive
		// Backup's config/disk.cfg. A pointer so an omitted field keeps the
		// safe default, on.
		DisableAutostart *bool `json:"disable_autostart"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.RestorePointID == 0 {
		respondError(w, http.StatusBadRequest, "restore_point_id is required")
		return
	}
	// The destination's kind depends on the items, resolved below; reject one
	// that is neither kind now, so a malformed request fails before any lookup.
	if req.Destination != "" && !engine.ValidZFSDatasetName(req.Destination) {
		if _, err := normalizeRestoreDestination(req.Destination); err != nil {
			respondError(w, http.StatusBadRequest, "invalid destination: "+err.Error())
			return
		}
	}
	for item, paths := range req.FilePaths {
		for _, p := range paths {
			if strings.Contains(p, "../") || strings.Contains(p, "..\\") {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid file path in item %q: path traversal not allowed", item))
				return
			}
			if slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid file path in item %q: path traversal not allowed", item))
				return
			}
		}
	}

	// Find the restore point in the database.
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	rps, err := h.db.ListRestorePoints(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}

	var found *db.RestorePoint
	for _, rp := range rps {
		if rp.ID == req.RestorePointID {
			found = &rp
			break
		}
	}
	if found == nil {
		respondError(w, http.StatusNotFound, "restore point not found")
		return
	}

	// Build the list of items to restore. Supports three modes:
	// 1. Legacy single item: item_name + item_type
	// 2. Named list: items array (types resolved from job_items)
	// 3. All items: no items/item_name → restore everything in the job
	var targets []restoreTarget

	if req.ItemName != "" && req.ItemType != "" {
		// Legacy single-item restore. A type that differs from the one the
		// Restore Point recorded is refused, as for named items.
		if recorded := found.RecordedItemTypes()[req.ItemName]; recorded != "" && recorded != req.ItemType {
			respondError(w, http.StatusBadRequest, itemTypeChangedError(req.ItemName, recorded, req.ItemType).Error())
			return
		}
		targets = append(targets, restoreTarget{Name: req.ItemName, Type: req.ItemType})
	} else {
		// Look up job items to resolve types.
		jobItems, itemsErr := h.db.GetJobItems(id)
		if itemsErr != nil {
			respondInternalError(w, fmt.Errorf("fetching job items: %w", itemsErr))
			return
		}
		if len(req.Items) > 0 {
			targets, err = resolveNamedRestoreTargets(jobItems, *found, req.Items, req.ItemTypes, h.resolvedPointItemTypes(r.Context(), *found))
			if err != nil {
				respondError(w, http.StatusBadRequest, err.Error())
				return
			}
		} else {
			// Restore all items from the job, with the same recorded-type
			// check as named items.
			recorded := found.RecordedItemTypes()
			for _, ji := range jobItems {
				if pointType := recorded[ji.ItemName]; pointType != "" && pointType != ji.ItemType {
					respondError(w, http.StatusBadRequest, itemTypeChangedError(ji.ItemName, pointType, ji.ItemType).Error())
					return
				}
				targets = append(targets, restoreTarget{Name: ji.ItemName, Type: ji.ItemType})
			}
		}
	}

	if len(targets) == 0 {
		respondError(w, http.StatusBadRequest, "no items to restore")
		return
	}
	if req.Destination == "" {
		name, err := removedItemWithoutLocation(id, targets, h.db)
		if err != nil {
			respondInternalError(w, err)
			return
		}
		if name != "" {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("%s is no longer in this job, so its original location isn't recorded: choose a restore destination", name))
			return
		}
	}

	if req.Destination != "" {
		dest, _, err := restoreDestinationForTargets(req.Destination, targets)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid destination: "+err.Error())
			return
		}
		req.Destination = dest
	}

	// Reject items this restore point never captured (e.g. added to the job
	// after these backups ran). Restoring them would fail mid-run; fail fast
	// with a clear message instead. Skipped for legacy restore points whose
	// per-item membership is unknown.
	if err := validateRestorePointTargets(*found, targets); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The boot-drive boundary is enforced again inside the runner; checking
	// here answers the caller straight away instead of failing the run.
	destinations := runner.RestoreDestinations(req.Destination, restoreTargetNames(targets))
	for _, t := range targets {
		if err := h.runner.CheckOriginalLocation(id, t.Name, t.Type, req.Destination); err != nil {
			if errors.Is(err, runner.ErrAmbiguousRestoreItem) {
				respondError(w, http.StatusBadRequest, err.Error())
				return
			}
			respondInternalError(w, err)
			return
		}
		if err := h.runner.CheckFlashRestoreTarget(*found, t.Name, t.Type, destinations[t.Name]); err != nil {
			respondFlashRestoreError(w, err)
			return
		}
	}
	keepAutostart := req.DisableAutostart != nil && !*req.DisableAutostart

	// Build runner targets and execute tracked restore asynchronously.
	runnerTargets := make([]runner.RestoreTarget, 0, len(targets))
	for _, t := range targets {
		runnerTargets = append(runnerTargets, runner.RestoreTarget{
			Name:             t.Name,
			Type:             t.Type,
			FilePaths:        req.FilePaths[t.Name],
			CleanDestination: req.CleanDestination,

			AllowHostPrivileges: req.AllowHostPrivileges,
			AllowUnpinnedImage:  req.AllowUnpinnedImage,
			KeepArrayAutostart:  keepAutostart,
		})
	}

	if err := h.runner.StartRestore(*found, runnerTargets, req.Destination, req.Passphrase); err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"message":          "restore started",
		"restore_point_id": found.ID,
		"items":            len(targets),
	})
}

// NextRun returns the next scheduled run time for a single job.
//
//	GET /api/v1/jobs/{id}/next-run
func (h *JobHandler) NextRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if h.nextRun == nil {
		respondJSON(w, http.StatusOK, map[string]any{"scheduled": false})
		return
	}
	next, ok := h.nextRun(id)
	if !ok {
		respondJSON(w, http.StatusOK, map[string]any{"scheduled": false})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"scheduled": true, "next_run": next})
}

// scanStale loads the job's items, classifies each against live inventory,
// persists missing_since (marking newly-missing, clearing reappeared), and
// returns the items currently classified Missing.
func (h *JobHandler) scanStale(jobID int64) ([]db.JobItem, error) {
	items, err := h.db.GetJobItems(jobID)
	if err != nil {
		return nil, err
	}
	inv := hostOrLocal(h.host).Inventory()
	var stale []db.JobItem
	var markIDs, clearIDs []int64
	for _, item := range items {
		settings, err := item.ParsedSettings()
		if err != nil {
			log.Printf("Warning: job item %d has malformed settings JSON: %v", item.ID, err)
		}
		status := inv.Status(item.ItemType, item.ItemName, settings)
		if status == engine.StatusMissing {
			stale = append(stale, item)
			if item.MissingSince == nil {
				markIDs = append(markIDs, item.ID)
			}
		} else if status == engine.StatusPresent && item.MissingSince != nil {
			// Only clear when confirmed PRESENT — StatusUnknown (engine down)
			// must not clear a real stale mark.
			clearIDs = append(clearIDs, item.ID)
		}
	}
	// A read-only server reports the scan but records nothing. A replica has
	// none of the backed-up items, so it would mark every one missing.
	if h.readOnly {
		return stale, nil
	}
	if len(markIDs) > 0 {
		if err := h.db.MarkJobItemsMissing(markIDs, time.Now().UTC().Format(time.RFC3339)); err != nil {
			log.Printf("Warning: failed to mark job items missing %v: %v", markIDs, err)
		}
	}
	if len(clearIDs) > 0 {
		if err := h.db.ClearJobItemsMissing(clearIDs); err != nil {
			log.Printf("Warning: failed to clear missing_since on %v: %v", clearIDs, err)
		}
	}
	return stale, nil
}

// GetStaleItems runs a live scan and returns the job's currently-missing items.
//
//	GET /api/v1/jobs/{id}/stale-items
func (h *JobHandler) GetStaleItems(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if _, err := h.db.GetJob(id); err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	stale, err := h.scanStale(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if stale == nil {
		stale = []db.JobItem{}
	}
	respondJSON(w, http.StatusOK, map[string]any{"stale_items": stale, "count": len(stale)})
}

// DeleteJobItem removes a single item from a job (per-item remediation). Only
// the item row is deleted; existing restore points are preserved.
//
//	DELETE /api/v1/jobs/{id}/items/{itemId}
func (h *JobHandler) DeleteJobItem(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	itemID, ok := parseID(w, r, "itemId")
	if !ok {
		return
	}
	items, err := h.db.GetJobItems(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	found := false
	for _, it := range items {
		if it.ID == itemID {
			found = true
			break
		}
	}
	if !found {
		respondError(w, http.StatusNotFound, "item not found in job")
		return
	}
	if err := h.db.DeleteJobItem(itemID); err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"deleted": itemID})
	h.reloadScheduler()
	h.notifyConfigChange()
	h.broadcastConfigChange("job")
}

// RemoveStaleItems re-validates and deletes all items that are STILL missing,
// returning what was removed. Re-validation avoids removing an item that
// reappeared between the scan and the click.
//
//	POST /api/v1/jobs/{id}/stale-items/remove
func (h *JobHandler) RemoveStaleItems(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	if _, err := h.db.GetJob(id); err != nil {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	stale, err := h.scanStale(id)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	ids := make([]int64, 0, len(stale))
	for _, it := range stale {
		ids = append(ids, it.ID)
	}
	if err := h.db.DeleteJobItemsByIDs(ids); err != nil {
		respondInternalError(w, err)
		return
	}
	if stale == nil {
		stale = []db.JobItem{}
	}
	respondJSON(w, http.StatusOK, map[string]any{"removed": stale, "count": len(stale)})
	if len(ids) > 0 {
		h.reloadScheduler()
		h.notifyConfigChange()
		h.broadcastConfigChange("job")
	}
}

// AllNextRuns returns next scheduled run times for all jobs.
//
//	GET /api/v1/jobs/next-runs
func (h *JobHandler) AllNextRuns(w http.ResponseWriter, r *http.Request) {
	jobs, err := h.db.ListJobs()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	result := make(map[string]any)
	for _, job := range jobs {
		if h.nextRun != nil {
			if next, ok := h.nextRun(job.ID); ok {
				result[strconv.FormatInt(job.ID, 10)] = next
			}
		}
	}
	respondJSON(w, http.StatusOK, result)
}

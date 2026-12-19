package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
)

// RunLogHandler serves per-run streaming log entries (issue #328).
type RunLogHandler struct {
	db *db.DB
}

// NewRunLogHandler creates a new RunLogHandler.
func NewRunLogHandler(database *db.DB) *RunLogHandler {
	return &RunLogHandler{db: database}
}

// List returns a run's log entries oldest-first.
//
//	GET /api/v1/runs/{runId}/logs?after=0&limit=500&tail=true
//
// `after` supports tailing: a client that already rendered entries up to
// id N passes after=N and receives only newer lines, so live views poll
// cheaply and WebSocket events reconcile after a reconnect. `limit` is
// clamped the same way the activity handler clamps (positive integers
// only; the repo clamps the ceiling to 1000). With `tail=true` the fetch
// flips to the run's NEWEST lines: the response is the last `limit`
// entries (oldest-first within that window), so the end-of-run summary —
// the status/size/duration line the console must show — is always
// included, even when the run's log exceeds the limit. The unified
// console fetches tail-first for exactly this reason (#328). Unknown runs
// return 404 so a deleted run reads differently from an empty one.
func (h *RunLogHandler) List(w http.ResponseWriter, r *http.Request) {
	runID, err := strconv.ParseInt(chi.URLParam(r, "runId"), 10, 64)
	if err != nil || runID < 1 {
		respondError(w, http.StatusBadRequest, "invalid run id")
		return
	}
	afterID := int64(0)
	if a := r.URL.Query().Get("after"); a != "" {
		parsed, perr := strconv.ParseInt(a, 10, 64)
		if perr != nil || parsed < 0 {
			respondError(w, http.StatusBadRequest, "after must be a non-negative integer")
			return
		}
		afterID = parsed
	}
	limit := 500
	if l := r.URL.Query().Get("limit"); l != "" {
		parsed, perr := strconv.Atoi(l)
		if perr != nil || parsed < 1 {
			respondError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	tail := r.URL.Query().Get("tail") == "true"

	if _, gerr := h.db.GetJobRun(runID); gerr != nil {
		respondError(w, http.StatusNotFound, "run not found")
		return
	}

	var entries []db.RunLogEntry
	var lerr error
	if tail {
		entries, lerr = h.db.TailRunLogEntries(r.Context(), runID, limit)
	} else {
		entries, lerr = h.db.ListRunLogEntries(r.Context(), runID, afterID, limit)
	}
	if lerr != nil {
		respondInternalError(w, lerr)
		return
	}
	if entries == nil {
		entries = []db.RunLogEntry{}
	}
	var lastID int64
	if n := len(entries); n > 0 {
		lastID = entries[n-1].ID
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"run_id":  runID,
		"entries": entries,
		"last_id": lastID,
	})
}

// MaxRunLogBatchIDs caps the run ids one batch request may name (#915). With
// the repo's 1000-line ceiling per run, it bounds one response to 200,000
// lines; the Logs page splits a larger activity page into several requests.
const MaxRunLogBatchIDs = 200

// runLogBatchEntry is one run's tail in a batch response, shaped like the
// single-run response so the client handles both the same way.
type runLogBatchEntry struct {
	Entries []db.RunLogEntry `json:"entries"`
	LastID  int64            `json:"last_id"`
}

// ListBatch returns the tail of several runs' logs in one request (#915).
//
//	GET /api/v1/runs/logs?ids=1,2,3&tail=true&limit=1000
//
// The response is {"runs": {"<id>": {"entries": [...], "last_id": N}}}, each
// run's newest `limit` lines oldest-first, exactly as List with tail=true.
// Unknown ids are left out rather than failing the batch (the activity list
// already flags them with run_gone); a run with no lines maps to empty
// entries. `ids` must be 1 to MaxRunLogBatchIDs comma-separated positive
// integers (duplicates fold); `limit` must be a positive integer and is
// clamped to 1000. Only tail mode exists, so tail=false is a 400.
func (h *RunLogHandler) ListBatch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ids, msg := parseRunLogBatchIDs(q.Get("ids"))
	if msg != "" {
		respondError(w, http.StatusBadRequest, msg)
		return
	}
	limit := 500
	if l := q.Get("limit"); l != "" {
		parsed, err := strconv.Atoi(l)
		if err != nil || parsed < 1 {
			respondError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	if t := q.Get("tail"); t != "" && t != "true" {
		respondError(w, http.StatusBadRequest, "only tail=true is supported")
		return
	}

	byRun, err := h.db.TailRunLogEntriesForRuns(r.Context(), ids, limit)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	runs := make(map[string]runLogBatchEntry, len(byRun))
	for runID, entries := range byRun {
		var lastID int64
		if n := len(entries); n > 0 {
			lastID = entries[n-1].ID
		}
		runs[strconv.FormatInt(runID, 10)] = runLogBatchEntry{Entries: entries, LastID: lastID}
	}
	respondJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// parseRunLogBatchIDs validates the ids query value: 1 to MaxRunLogBatchIDs
// positive integers, comma-separated. It returns them de-duplicated in first
// seen order, or a message for a 400.
func parseRunLogBatchIDs(raw string) ([]int64, string) {
	if raw == "" {
		return nil, "ids is required"
	}
	// Count before splitting so an oversized list is refused without
	// allocating one string per element.
	if strings.Count(raw, ",")+1 > MaxRunLogBatchIDs {
		return nil, "at most " + strconv.Itoa(MaxRunLogBatchIDs) + " ids per request"
	}
	parts := strings.Split(raw, ",")
	ids := make([]int64, 0, len(parts))
	seen := make(map[int64]struct{}, len(parts))
	for _, p := range parts {
		id, err := strconv.ParseInt(p, 10, 64)
		if err != nil || id < 1 {
			return nil, "ids must be positive integers"
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, ""
}

// Get returns one run, however old. A replicating peer uses it to read the
// outcome of a backup that has fallen outside the newest page of the job's
// history, so it does not have to guess the outcome from the restore point.
//
//	GET /api/v1/runs/{runId}
func (h *RunLogHandler) Get(w http.ResponseWriter, r *http.Request) {
	runID, err := strconv.ParseInt(chi.URLParam(r, "runId"), 10, 64)
	if err != nil || runID < 1 {
		respondError(w, http.StatusBadRequest, "invalid run id")
		return
	}
	run, err := h.db.GetJobRun(runID)
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, run)
}

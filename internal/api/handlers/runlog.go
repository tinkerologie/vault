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
	// maxBatchLines caps the lines of one batch response (#915).
	maxBatchLines int
}

// NewRunLogHandler creates a new RunLogHandler.
func NewRunLogHandler(database *db.DB) *RunLogHandler {
	return &RunLogHandler{db: database, maxBatchLines: MaxRunLogBatchLines}
}

// parseLogLimit reads the optional `limit` query value: a positive integer,
// 500 when absent. ok is false for any other value.
func parseLogLimit(r *http.Request) (limit int, ok bool) {
	l := r.URL.Query().Get("limit")
	if l == "" {
		return 500, true
	}
	parsed, err := strconv.Atoi(l)
	if err != nil || parsed < 1 {
		return 0, false
	}
	return parsed, true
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
	limit, ok := parseLogLimit(r)
	if !ok {
		respondError(w, http.StatusBadRequest, "limit must be a positive integer")
		return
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

// MaxRunLogBatchIDs caps the run ids one batch request may name (#915); the
// Logs page splits a larger activity page into several requests.
const MaxRunLogBatchIDs = 200

// MaxRunLogBatchLines caps the lines of one batch response (#915). Runs past
// it are named in remaining_ids for the client to ask for next. It is at
// least the 1000-line per-run ceiling, so every request returns a run.
const MaxRunLogBatchLines = 50000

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
// The response is {"runs": {"<id>": {"entries": [...], "last_id": N}},
// "remaining_ids": [...]}, each run's newest `limit` lines oldest-first,
// exactly as List with tail=true. Runs are added whole while the response
// stays within MaxRunLogBatchLines lines; the known runs left out are listed
// in remaining_ids (empty when none) for the client to request next.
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
	limit, ok := parseLogLimit(r)
	if !ok {
		respondError(w, http.StatusBadRequest, "limit must be a positive integer")
		return
	}
	if t := q.Get("tail"); t != "" && t != "true" {
		respondError(w, http.StatusBadRequest, "only tail=true is supported")
		return
	}

	byRun, remaining, err := h.db.TailRunLogEntriesForRuns(r.Context(), ids, limit, h.maxBatchLines)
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
	if remaining == nil {
		remaining = []int64{}
	}
	respondJSON(w, http.StatusOK, map[string]any{"runs": runs, "remaining_ids": remaining})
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

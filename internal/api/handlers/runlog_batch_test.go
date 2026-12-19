package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
)

type batchRunLog struct {
	Entries []db.RunLogEntry `json:"entries"`
	LastID  int64            `json:"last_id"`
}

// newRunLogBatchServer seeds two runs: `long` with 5 lines and `empty` with
// none, and mounts the batch route next to the single-run one like routes.go.
func newRunLogBatchServer(t *testing.T) (r *chi.Mux, long, empty int64) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	jobID, err := database.CreateJob(db.Job{Name: "runlog-batch"})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	for _, p := range []*int64{&long, &empty} {
		if *p, err = database.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"}); err != nil {
			t.Fatalf("create run: %v", err)
		}
	}
	for i := 1; i <= 5; i++ {
		if _, err := database.AppendRunLog(context.Background(), db.RunLogEntry{RunID: long, Level: "info", Message: fmt.Sprintf("line %d", i)}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	h := NewRunLogHandler(database)
	r = chi.NewRouter()
	r.Get("/runs/logs", h.ListBatch)
	r.Get("/runs/{runId}", h.Get)
	r.Get("/runs/{runId}/logs", h.List)
	return r, long, empty
}

func getBatch(t *testing.T, r http.Handler, query string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/logs"+query, nil))
	return rec
}

func TestRunLogHandlerListBatch(t *testing.T) {
	r, long, empty := newRunLogBatchServer(t)
	rec := getBatch(t, r, fmt.Sprintf("?ids=%d,%d,999999,%d&tail=true&limit=2", long, empty, long))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Runs map[string]batchRunLog `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Runs) != 2 {
		t.Fatalf("runs = %v, want the 2 known runs (unknown dropped, duplicate folded)", body.Runs)
	}
	got := body.Runs[fmt.Sprint(long)]
	var msgs []string
	for _, e := range got.Entries {
		msgs = append(msgs, e.Message)
	}
	if strings.Join(msgs, "|") != "line 4|line 5" {
		t.Errorf("long run entries = %v, want the newest 2 oldest-first [line 4 line 5]", msgs)
	}
	if got.LastID != got.Entries[len(got.Entries)-1].ID {
		t.Errorf("last_id = %d, want the last entry's id %d", got.LastID, got.Entries[1].ID)
	}
	e := body.Runs[fmt.Sprint(empty)]
	if e.Entries == nil || len(e.Entries) != 0 || e.LastID != 0 {
		t.Errorf("empty run = %+v, want entries [] and last_id 0", e)
	}
	if !strings.Contains(rec.Body.String(), `"entries":[]`) {
		t.Errorf("empty run must serialise entries as [] not null: %s", rec.Body.String())
	}
}

func TestRunLogHandlerListBatchDefaultsToTail(t *testing.T) {
	r, long, _ := newRunLogBatchServer(t)
	rec := getBatch(t, r, fmt.Sprintf("?ids=%d&limit=1", long))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "line 5") || strings.Contains(rec.Body.String(), "line 1") {
		t.Errorf("no tail param: status %d body %s, want the newest line only", rec.Code, rec.Body.String())
	}
}

func TestRunLogHandlerListBatchRejectsBadInput(t *testing.T) {
	r, long, _ := newRunLogBatchServer(t)
	tooMany := make([]string, MaxRunLogBatchIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprint(i + 1)
	}
	tests := []struct{ name, query string }{
		{"missing ids", ""},
		{"empty ids", "?ids="},
		{"non-numeric id", fmt.Sprintf("?ids=%d,abc", long)},
		{"zero id", "?ids=0"},
		{"negative id", "?ids=-3"},
		{"empty element", fmt.Sprintf("?ids=%d,,%d", long, long)},
		{"too many ids", "?ids=" + strings.Join(tooMany, ",")},
		{"zero limit", fmt.Sprintf("?ids=%d&limit=0", long)},
		{"non-numeric limit", fmt.Sprintf("?ids=%d&limit=x", long)},
		{"head mode not supported", fmt.Sprintf("?ids=%d&tail=false", long)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := getBatch(t, r, tt.query); rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRunLogHandlerListBatchAcceptsTheCap(t *testing.T) {
	r, long, _ := newRunLogBatchServer(t)
	ids := make([]string, MaxRunLogBatchIDs)
	for i := range ids {
		ids[i] = fmt.Sprint(long + int64(i))
	}
	if rec := getBatch(t, r, "?ids="+strings.Join(ids, ",")); rec.Code != http.StatusOK {
		t.Errorf("exactly %d ids: status = %d, want 200", MaxRunLogBatchIDs, rec.Code)
	}
}

func TestRunLogHandlerListBatchDBError(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	h := NewRunLogHandler(database)
	_ = database.Close()
	rec := httptest.NewRecorder()
	h.ListBatch(rec, httptest.NewRequest(http.MethodGet, "/runs/logs?ids=1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("closed db: status = %d, want 500", rec.Code)
	}
}

// A batch whose lines would pass the handler's cap returns the runs that fit
// and names the rest in remaining_ids; under the cap remaining_ids is [] (#915).
func TestRunLogHandlerListBatchCapsTotalLines(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	jobID, err := database.CreateJob(db.Job{Name: "runlog-cap"})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	var runs [2]int64
	for i := range runs {
		if runs[i], err = database.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"}); err != nil {
			t.Fatalf("create run: %v", err)
		}
		for j := 1; j <= 3; j++ {
			if _, err := database.AppendRunLog(context.Background(), db.RunLogEntry{RunID: runs[i], Level: "info", Message: fmt.Sprintf("line %d", j)}); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}
	h := NewRunLogHandler(database)
	type response struct {
		Runs         map[string]batchRunLog `json:"runs"`
		RemainingIDs []int64                `json:"remaining_ids"`
	}
	call := func() (response, string) {
		rec := httptest.NewRecorder()
		h.ListBatch(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/runs/logs?ids=%d,%d&tail=true&limit=3", runs[0], runs[1]), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body %s)", rec.Code, rec.Body.String())
		}
		var body response
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body, rec.Body.String()
	}

	if h.maxBatchLines != MaxRunLogBatchLines {
		t.Fatalf("default cap = %d, want MaxRunLogBatchLines", h.maxBatchLines)
	}
	body, raw := call()
	if len(body.Runs) != 2 || !strings.Contains(raw, `"remaining_ids":[]`) {
		t.Errorf("under the cap: %s, want both runs and remaining_ids []", raw)
	}

	h.maxBatchLines = 4
	body, _ = call()
	if _, ok := body.Runs[fmt.Sprint(runs[0])]; !ok || len(body.Runs) != 1 {
		t.Errorf("runs = %v, want only run %d", body.Runs, runs[0])
	}
	if len(body.RemainingIDs) != 1 || body.RemainingIDs[0] != runs[1] {
		t.Errorf("remaining_ids = %v, want [%d]", body.RemainingIDs, runs[1])
	}
}

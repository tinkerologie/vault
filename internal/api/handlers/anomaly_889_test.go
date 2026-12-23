package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/testutil"
)

// seedAgedAnomaly inserts an anomaly in the given state last seen `age` ago.
func seedAgedAnomaly(t *testing.T, d *db.DB, severity, state string, age time.Duration) int64 {
	t.Helper()
	seen := time.Now().Add(-age)
	a := db.Anomaly{
		Fingerprint: "fp-aged-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Detector:    "duration_drift",
		Severity:    severity,
		ScopeKind:   "job",
		ScopeID:     1,
		Metric:      "duration_seconds",
		Observed:    1,
		Summary:     "aged anomaly",
		Details:     "{}",
		State:       "open",
		FirstSeenAt: seen,
		LastSeenAt:  seen,
	}
	testutil.EnsureScope(t, d, "job", 1)
	if inserted, err := d.InsertOpenAnomaly(a); err != nil || !inserted {
		t.Fatalf("insert: inserted=%v err=%v", inserted, err)
	}
	row, err := d.GetOpenAnomalyByFingerprint(a.Fingerprint)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if state != "open" {
		if _, err := d.Exec(`UPDATE anomalies SET state = ? WHERE id = ?`, state, row.ID); err != nil {
			t.Fatalf("set state: %v", err)
		}
	}
	return row.ID
}

func listAnomalyIDs(t *testing.T, h *AnomalyHandler, query string) []int64 {
	t.Helper()
	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/anomalies"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d (%s)", query, w.Code, w.Body.String())
	}
	var resp struct {
		Anomalies []struct {
			ID int64 `json:"id"`
		} `json:"anomalies"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := make([]int64, 0, len(resp.Anomalies))
	for _, a := range resp.Anomalies {
		ids = append(ids, a.ID)
	}
	return ids
}

func containsID(ids []int64, id int64) bool { return slices.Contains(ids, id) }

// An open anomaly stays listed until it is resolved, dismissed or marked
// expected, however long ago it was last seen (#889). Before the fix the list
// silently applied a 30-day window, so the Dashboard and the Anomalies page
// showed "No anomalies" while critical anomalies were still open.
func TestAnomalyList_OpenAnomalyNotSeenFor45DaysIsListed(t *testing.T) {
	t.Parallel()
	h, d := newAnomalyHandler(t)
	old := seedAgedAnomaly(t, d, "critical", "open", 45*24*time.Hour)

	for _, q := range []string{"", "?state=open", "?state=open&limit=100"} {
		if ids := listAnomalyIDs(t, h, q); !containsID(ids, old) {
			t.Errorf("GET /anomalies%s = %v, want it to include open anomaly %d last seen 45 days ago", q, ids, old)
		}
	}
}

// Without since, every state is unbounded in time ("All time" on the page).
func TestAnomalyList_NoSinceIsAllTime(t *testing.T) {
	t.Parallel()
	h, d := newAnomalyHandler(t)
	resolved := seedAgedAnomaly(t, d, "warning", "resolved", 400*24*time.Hour)

	if ids := listAnomalyIDs(t, h, "?state=resolved"); !containsID(ids, resolved) {
		t.Errorf("state=resolved without since = %v, want anomaly %d from 400 days ago", ids, resolved)
	}
}

// An explicit since still bounds the list.
func TestAnomalyList_ExplicitSinceStillFilters(t *testing.T) {
	t.Parallel()
	h, d := newAnomalyHandler(t)
	old := seedAgedAnomaly(t, d, "critical", "open", 45*24*time.Hour)
	recent := seedAgedAnomaly(t, d, "warning", "open", time.Hour)

	ids := listAnomalyIDs(t, h, "?state=open&since=-30d")
	if containsID(ids, old) {
		t.Errorf("since=-30d = %v, want anomaly %d (45 days old) excluded", ids, old)
	}
	if !containsID(ids, recent) {
		t.Errorf("since=-30d = %v, want anomaly %d (1 hour old) included", ids, recent)
	}
}

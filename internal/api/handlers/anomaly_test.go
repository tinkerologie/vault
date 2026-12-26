package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/testutil"
	"github.com/tinkerologie/vault/internal/ws"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// newAnomalyHandler creates an AnomalyHandler backed by a real temp-file DB.
func newAnomalyHandler(t *testing.T) (*AnomalyHandler, *db.DB) {
	t.Helper()
	d := newTestDB(t)
	h := NewAnomalyHandler(d)
	return h, d
}

// newAnomalyHandlerWithEvaluator creates a handler wired to a real evaluator
// (started, with a real hub). Use for ack tests that need WS broadcast.
func newAnomalyHandlerWithEvaluator(t *testing.T) (*AnomalyHandler, *db.DB) {
	t.Helper()
	d := newTestDB(t)
	h := NewAnomalyHandler(d)

	hub := ws.NewHub()
	go hub.Run()
	reg := &anomaly.Registry{}
	ev := anomaly.NewEvaluator(d, hub, reg, anomaly.RealClock{})
	ev.Start()
	h.SetEvaluator(ev)
	return h, d
}

// seedAnomaly inserts a minimal open anomaly and returns its ID.
func seedAnomaly(t *testing.T, d *db.DB) int64 {
	t.Helper()
	now := time.Now()
	a := db.Anomaly{
		Fingerprint: "fp-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Detector:    "test.detector",
		Severity:    "warning",
		ScopeKind:   "job",
		ScopeID:     1,
		Metric:      "bytes",
		Observed:    100,
		Summary:     "test anomaly",
		Details:     "{}",
		State:       "open",
		FirstSeenAt: now,
		LastSeenAt:  now,
	}
	testutil.EnsureScope(t, d, "job", 1)
	inserted, err := d.InsertOpenAnomaly(a)
	if err != nil || !inserted {
		t.Fatalf("seedAnomaly: inserted=%v err=%v", inserted, err)
	}
	// Retrieve to get the DB-assigned ID.
	row, err := d.GetOpenAnomalyByFingerprint(a.Fingerprint)
	if err != nil {
		t.Fatalf("seedAnomaly fetch: %v", err)
	}
	return row.ID
}

// seedAnomalyN inserts n anomalies with LastSeenAt spaced 1 second apart and
// returns their IDs (oldest first).
func seedAnomalyN(t *testing.T, d *db.DB, n int) []int64 {
	t.Helper()
	base := time.Now().Add(-time.Duration(n) * time.Second)
	ids := make([]int64, 0, n)
	for i := range n {
		ts := base.Add(time.Duration(i) * time.Second)
		a := db.Anomaly{
			Fingerprint: "fp-bulk-" + strconv.Itoa(i) + "-" + strconv.FormatInt(ts.UnixNano(), 10),
			Detector:    "test.bulk",
			Severity:    "info",
			ScopeKind:   "job",
			ScopeID:     1,
			Metric:      "bytes",
			Observed:    float64(i),
			Summary:     "bulk anomaly " + strconv.Itoa(i),
			Details:     "{}",
			State:       "open",
			FirstSeenAt: ts,
			LastSeenAt:  ts,
		}
		testutil.EnsureScope(t, d, "job", 1)
		if _, err := d.InsertOpenAnomaly(a); err != nil {
			t.Fatalf("seedAnomalyN[%d]: %v", i, err)
		}
		row, err := d.GetOpenAnomalyByFingerprint(a.Fingerprint)
		if err != nil {
			t.Fatalf("seedAnomalyN fetch[%d]: %v", i, err)
		}
		ids = append(ids, row.ID)
	}
	return ids
}

// ---------------------------------------------------------------------------
// List
// ---------------------------------------------------------------------------

func TestAnomalyList_DefaultFilterReturnsOpenAnomalies(t *testing.T) {
	h, d := newAnomalyHandler(t)
	seedAnomaly(t, d)

	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/anomalies", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	anomalies, _ := resp["anomalies"].([]any)
	if len(anomalies) == 0 {
		t.Error("expected at least 1 open anomaly by default")
	}
}

func TestAnomalyList_EmptyWhenNoRows(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/anomalies", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	anomalies, _ := resp["anomalies"].([]any)
	if len(anomalies) != 0 {
		t.Errorf("expected 0 anomalies, got %d", len(anomalies))
	}
	if resp["next_cursor"] != "" {
		t.Errorf("expected empty next_cursor, got %q", resp["next_cursor"])
	}
}

func TestAnomalyList_FilterBySeverity(t *testing.T) {
	h, d := newAnomalyHandler(t)
	// Seed a warning anomaly.
	seedAnomaly(t, d)

	// Request only critical severity — should return nothing.
	req := newReq(http.MethodGet, "/api/v1/anomalies?severity=critical", nil)
	req.URL.RawQuery = "severity=critical&state=open"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	anomalies, _ := resp["anomalies"].([]any)
	if len(anomalies) != 0 {
		t.Errorf("expected 0 critical anomalies, got %d", len(anomalies))
	}
}

func TestAnomalyList_FilterByScopeKind(t *testing.T) {
	h, d := newAnomalyHandler(t)
	seedAnomaly(t, d)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "scope_kind=destination&state=open"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	anomalies, _ := resp["anomalies"].([]any)
	// Seeded anomaly has scope_kind=job, not destination.
	if len(anomalies) != 0 {
		t.Errorf("expected 0 destination anomalies, got %d", len(anomalies))
	}
}

func TestAnomalyList_LimitCappedAt500(t *testing.T) {
	h, _ := newAnomalyHandler(t)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "limit=9999&state=open"
	w := httptest.NewRecorder()
	h.List(w, req)

	// Should not return an error; limit is silently capped.
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyList_InvalidLimit(t *testing.T) {
	h, _ := newAnomalyHandler(t)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "limit=abc"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestAnomalyList_InvalidSinceParam(t *testing.T) {
	h, _ := newAnomalyHandler(t)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "since=notadate"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyList_InvalidCursor(t *testing.T) {
	h, _ := newAnomalyHandler(t)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "cursor=garbage-not-a-cursor"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyList_InvalidScopeID(t *testing.T) {
	h, _ := newAnomalyHandler(t)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "scope_id=notanumber"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyList_SinceRelative(t *testing.T) {
	h, d := newAnomalyHandler(t)
	seedAnomaly(t, d)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "since=-7d&state=open"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyList_CursorPagination(t *testing.T) {
	h, d := newAnomalyHandler(t)
	// Seed 5 anomalies; page size = 3 → two pages, no overlap.
	seedAnomalyN(t, d, 5)

	// Page 1: limit=3.
	req1 := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req1.URL.RawQuery = "limit=3&state=open&since=-1d&order=id"
	w1 := httptest.NewRecorder()
	h.List(w1, req1)

	if w1.Code != http.StatusOK {
		t.Fatalf("page1 status = %d; body: %s", w1.Code, w1.Body.String())
	}
	var resp1 map[string]any
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("page1 decode: %v", err)
	}
	page1Items, _ := resp1["anomalies"].([]any)
	nextCursor, _ := resp1["next_cursor"].(string)
	if len(page1Items) != 3 {
		t.Fatalf("page1 want 3 items, got %d", len(page1Items))
	}
	if nextCursor == "" {
		t.Fatal("expected non-empty next_cursor after page1")
	}

	// Collect page1 IDs.
	page1IDs := make(map[float64]bool)
	for _, item := range page1Items {
		m, _ := item.(map[string]any)
		page1IDs[m["id"].(float64)] = true
	}

	// Page 2: follow the cursor.
	req2 := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req2.URL.RawQuery = "limit=3&state=open&since=-1d&order=id&cursor=" + nextCursor
	w2 := httptest.NewRecorder()
	h.List(w2, req2)

	if w2.Code != http.StatusOK {
		t.Fatalf("page2 status = %d; body: %s", w2.Code, w2.Body.String())
	}
	var resp2 map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("page2 decode: %v", err)
	}
	page2Items, _ := resp2["anomalies"].([]any)
	if len(page2Items) == 0 {
		t.Fatal("page2 should have at least 1 item")
	}

	// Assert no overlap between page1 and page2.
	for _, item := range page2Items {
		m, _ := item.(map[string]any)
		if page1IDs[m["id"].(float64)] {
			t.Errorf("anomaly id=%.0f appears in both pages (overlap)", m["id"].(float64))
		}
	}

	// Total coverage: page1 + page2 must equal 5 seeded rows.
	if len(page1Items)+len(page2Items) != 5 {
		t.Errorf("total items = %d, want 5", len(page1Items)+len(page2Items))
	}
}

func TestAnomalyList_NextCursorAbsentWhenLastPage(t *testing.T) {
	h, d := newAnomalyHandler(t)
	seedAnomalyN(t, d, 2)

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "limit=10&state=open&since=-1d"
	w := httptest.NewRecorder()
	h.List(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Only 2 rows, limit=10 → next_cursor must be empty.
	if next := resp["next_cursor"]; next != "" {
		t.Errorf("expected empty next_cursor on last page, got %q", next)
	}
}

// listAnomalyPage fetches one page of open anomalies and returns its ids and
// next_cursor.
func listAnomalyPage(t *testing.T, h *AnomalyHandler, limit int, cursor string) ([]int64, string) {
	t.Helper()
	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	q := url.Values{"state": {"open"}, "since": {"-1d"}, "limit": {strconv.Itoa(limit)}, "order": {"id"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req.URL.RawQuery = q.Encode()
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Anomalies  []db.Anomaly `json:"anomalies"`
		NextCursor string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := make([]int64, len(resp.Anomalies))
	for i, a := range resp.Anomalies {
		ids[i] = a.ID
	}
	return ids, resp.NextCursor
}

// seedSameSecondAnomalies inserts n open anomalies whose timestamps all fall
// inside one wall-clock second, and returns their ids.
func seedSameSecondAnomalies(t *testing.T, d *db.DB, n int) []int64 {
	t.Helper()
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	ids := make([]int64, 0, n)
	for i := range n {
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		a := db.Anomaly{
			Fingerprint: "fp-same-second-" + strconv.Itoa(i),
			Detector:    "test.page",
			Severity:    "info",
			ScopeKind:   "job",
			ScopeID:     1,
			Metric:      "bytes",
			Summary:     "same-second anomaly",
			Details:     "{}",
			State:       "open",
			FirstSeenAt: ts,
			LastSeenAt:  ts,
		}
		testutil.EnsureScope(t, d, "job", 1)
		if _, err := d.InsertOpenAnomaly(a); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		row, err := d.GetOpenAnomalyByFingerprint(a.Fingerprint)
		if err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
		ids = append(ids, row.ID)
	}
	return ids
}

// assertEachOnce fails unless got holds every id in want exactly once.
func assertEachOnce(t *testing.T, got, want []int64) {
	t.Helper()
	count := make(map[int64]int, len(got))
	for _, id := range got {
		count[id]++
	}
	for _, id := range want {
		if count[id] != 1 {
			t.Errorf("anomaly %d returned %d times across pages, want 1", id, count[id])
		}
	}
	if len(got) != len(want) {
		t.Errorf("returned %d rows across pages, want %d", len(got), len(want))
	}
}

// Rows sharing one second must not be lost at a page boundary (#587).
func TestAnomalyList_PagesSameSecondRowsExactlyOnce(t *testing.T) {
	h, d := newAnomalyHandler(t)
	want := seedSameSecondAnomalies(t, d, 12)

	var got []int64
	cursor := ""
	for range 10 {
		ids, next := listAnomalyPage(t, h, 5, cursor)
		got = append(got, ids...)
		if next == "" {
			break
		}
		cursor = next
	}
	assertEachOnce(t, got, want)
}

// A row seen again while a client is paging must still be returned exactly
// once: the page order does not move when last_seen_at changes (#587).
func TestAnomalyList_RefreshDuringPagingKeepsRow(t *testing.T) {
	h, d := newAnomalyHandler(t)
	want := seedSameSecondAnomalies(t, d, 6)

	got, cursor := listAnomalyPage(t, h, 3, "")
	if cursor == "" {
		t.Fatal("expected a next_cursor after the first page")
	}
	// want[0] is the oldest row, so it is not on the first page yet.
	if err := d.RefreshOpenAnomaly(want[0], db.AnomalyRefresh{Observed: 1, LastSeenAt: time.Now(), Severity: "info"}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	for range 10 {
		ids, next := listAnomalyPage(t, h, 3, cursor)
		got = append(got, ids...)
		if next == "" {
			break
		}
		cursor = next
	}
	assertEachOnce(t, got, want)
}

// The Anomalies page's first page and the pages after it share one order,
// so an old row seen again before paging starts is neither repeated nor
// skipped (#587).
func TestAnomalyList_RefreshBeforeFirstPageKeepsOrder(t *testing.T) {
	h, d := newAnomalyHandler(t)
	want := seedSameSecondAnomalies(t, d, 7)
	if err := d.RefreshOpenAnomaly(want[0], db.AnomalyRefresh{Observed: 1, LastSeenAt: time.Now(), Severity: "info"}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	var got []int64
	cursor := ""
	for range 10 {
		ids, next := listAnomalyPage(t, h, 3, cursor)
		got = append(got, ids...)
		if next == "" {
			break
		}
		cursor = next
	}
	assertEachOnce(t, got, want)
}

// The Dashboard asks for one page without order=id. An old anomaly seen
// again must come first there, and no cursor is issued, because following
// one would switch to id order mid-list.
func TestAnomalyList_SnapshotPutsRecentlySeenFirst(t *testing.T) {
	h, d := newAnomalyHandler(t)
	ids := seedSameSecondAnomalies(t, d, 3)
	if err := d.RefreshOpenAnomaly(ids[0], db.AnomalyRefresh{Observed: 1, LastSeenAt: time.Now(), Severity: "critical"}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "state=open&limit=3"
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Anomalies  []db.Anomaly `json:"anomalies"`
		NextCursor string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Anomalies) != 3 || resp.Anomalies[0].ID != ids[0] {
		t.Errorf("first anomaly = %v, want the re-seen id %d", resp.Anomalies, ids[0])
	}
	if resp.NextCursor != "" {
		t.Errorf("next_cursor = %q, want none without order=id", resp.NextCursor)
	}
}

func TestAnomalyList_InvalidOrder(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "order=last_seen"
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

// A cursor issued before the upgrade still returns 200, so a browser tab
// that was open across the upgrade keeps working. It ends the list rather
// than repeating rows that tab already shows (#587).
func TestAnomalyList_LegacyCursorEndsList(t *testing.T) {
	h, d := newAnomalyHandler(t)
	ids := seedSameSecondAnomalies(t, d, 4)
	legacy := strconv.FormatInt(time.Now().Unix(), 10) + ":" + strconv.FormatInt(ids[len(ids)-1], 10)

	got, next := listAnomalyPage(t, h, 2, legacy)
	if len(got) != 0 || next != "" {
		t.Fatalf("legacy cursor: got rows %v, next_cursor %q; want an empty last page", got, next)
	}
}

func TestAnomalyList_MultiValueState(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "state=open&state=resolved"
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

// The All filter of the Anomalies page asks for every state; a request without
// one still means open (#1028).
func TestAnomalyList_StateAll(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)
	if _, err := d.AckAnomaly(id, "dismiss", "user", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{"": 0, "state=open": 0, "state=all": 1, "state=open,all": 1} {
		req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
		req.URL.RawQuery = query
		w := httptest.NewRecorder()
		h.List(w, req)
		var body struct {
			Anomalies []db.Anomaly `json:"anomalies"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Anomalies) != want {
			t.Errorf("%q lists %d anomalies, want %d", query, len(body.Anomalies), want)
		}
	}
}

// The limit is 500 characters, whatever language they are in (#1028).
func TestAnomalyAck_ReasonLimitCountsCharacters(t *testing.T) {
	for reason, want := range map[string]int{
		strings.Repeat("é", 500): http.StatusOK,
		strings.Repeat("é", 501): http.StatusUnprocessableEntity,
	} {
		h, d := newAnomalyHandler(t)
		id := strconv.FormatInt(seedAnomaly(t, d), 10)

		w := httptest.NewRecorder()
		h.AckBulk(w, newReq(http.MethodPost, "/api/v1/anomalies/ack-bulk", []byte(`{"ids":[999],"action":"dismiss","reason":"`+reason+`"}`)))
		if w.Code != want {
			t.Errorf("ack-bulk with %d characters = %d, want %d", utf8.RuneCountInString(reason), w.Code, want)
		}

		w = httptest.NewRecorder()
		h.Ack(w, withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+id+"/ack", []byte(`{"action":"dismiss","reason":"`+reason+`"}`)), "id", id))
		if w.Code != want {
			t.Errorf("ack with %d characters = %d, want %d", utf8.RuneCountInString(reason), w.Code, want)
		}
	}
}

func TestAnomalyList_CSVState(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	req := newReq(http.MethodGet, "/api/v1/anomalies", nil)
	req.URL.RawQuery = "state=open,resolved"
	w := httptest.NewRecorder()
	h.List(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Get
// ---------------------------------------------------------------------------

func TestAnomalyGet_Found(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/anomalies/"+strconv.FormatInt(id, 10), nil), "id", strconv.FormatInt(id, 10))
	h.Get(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["id"] == nil {
		t.Error("response missing 'id' field")
	}
}

func TestAnomalyGet_NotFound(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/anomalies/9999", nil), "id", "9999")
	h.Get(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestAnomalyGet_InvalidID(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/anomalies/abc", nil), "id", "abc")
	h.Get(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Ack
// ---------------------------------------------------------------------------

func TestAnomalyAck_ValidDismiss(t *testing.T) {
	h, d := newAnomalyHandlerWithEvaluator(t)
	id := seedAnomaly(t, d)

	body, _ := json.Marshal(map[string]any{
		"action": "dismiss",
		"reason": "expected",
		"by":     "test-user",
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body), "id", strconv.FormatInt(id, 10))
	h.Ack(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// State should be "acknowledged" after dismiss.
	if state, _ := resp["state"].(string); state != "acknowledged" {
		t.Errorf("state = %q, want 'acknowledged'", state)
	}
}

func TestAnomalyAck_ValidMarkExpected(t *testing.T) {
	h, d := newAnomalyHandler(t) // use db-fallback path
	id := seedAnomaly(t, d)

	body, _ := json.Marshal(map[string]any{
		"action": "mark_expected",
		"reason": "this is fine",
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body), "id", strconv.FormatInt(id, 10))
	h.Ack(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	// Verify DB state changed.
	updated, err := d.GetAnomaly(id)
	if err != nil {
		t.Fatalf("get updated anomaly: %v", err)
	}
	if updated.State != "expected" {
		t.Errorf("state = %q, want 'expected'", updated.State)
	}
}

func TestAnomalyAck_ByDefaultsToAPI(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)

	body, _ := json.Marshal(map[string]any{
		"action": "dismiss",
		// by is omitted → should default to "api"
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body), "id", strconv.FormatInt(id, 10))
	h.Ack(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	updated, err := d.GetAnomaly(id)
	if err != nil {
		t.Fatalf("get updated: %v", err)
	}
	if updated.AckBy != "api" {
		t.Errorf("ack_by = %q, want 'api'", updated.AckBy)
	}
}

func TestAnomalyAck_InvalidAction(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)

	body, _ := json.Marshal(map[string]any{"action": "delete_all"})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body), "id", strconv.FormatInt(id, 10))
	h.Ack(w, r)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyAck_ReasonTooLong(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)

	longReason := make([]byte, 501)
	for i := range longReason {
		longReason[i] = 'x'
	}
	body, _ := json.Marshal(map[string]any{
		"action": "dismiss",
		"reason": string(longReason),
	})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body), "id", strconv.FormatInt(id, 10))
	h.Ack(w, r)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyAck_AlreadyTerminal_Returns409(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)

	// First ack succeeds.
	body, _ := json.Marshal(map[string]any{"action": "dismiss"})
	r1 := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body), "id", strconv.FormatInt(id, 10))
	w1 := httptest.NewRecorder()
	h.Ack(w1, r1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first ack status = %d; body: %s", w1.Code, w1.Body.String())
	}

	// Second ack must return 409 (already terminal).
	body2, _ := json.Marshal(map[string]any{"action": "dismiss"})
	r2 := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", body2), "id", strconv.FormatInt(id, 10))
	w2 := httptest.NewRecorder()
	h.Ack(w2, r2)
	if w2.Code != http.StatusConflict {
		t.Fatalf("second ack status = %d, want 409; body: %s", w2.Code, w2.Body.String())
	}
}

func TestAnomalyAck_MissingID_Returns404(t *testing.T) {
	h, _ := newAnomalyHandler(t)

	body, _ := json.Marshal(map[string]any{"action": "dismiss"})
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/9999/ack", body), "id", "9999")
	h.Ack(w, r)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyAck_InvalidJSON(t *testing.T) {
	h, d := newAnomalyHandler(t)
	id := seedAnomaly(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodPost, "/api/v1/anomalies/"+strconv.FormatInt(id, 10)+"/ack", []byte("!bad")), "id", strconv.FormatInt(id, 10))
	h.Ack(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// AckBulk
// ---------------------------------------------------------------------------

func TestAnomalyAckBulk_MixedIDs(t *testing.T) {
	h, d := newAnomalyHandler(t)
	ids := seedAnomalyN(t, d, 3)

	// Dismiss 2 open + 1 already-terminal (the third will be dismissed first).
	_, err := d.AckAnomaly(ids[2], "dismiss", "api", "", time.Now())
	if err != nil {
		t.Fatalf("pre-ack: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"ids":    ids,
		"action": "dismiss",
		"reason": "bulk test",
		"by":     "test",
	})
	w := httptest.NewRecorder()
	h.AckBulk(w, newReq(http.MethodPost, "/api/v1/anomalies/ack-bulk", body))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 2 open → acknowledged, 1 already terminal → skipped.
	if resp["acknowledged"].(float64) != 2 {
		t.Errorf("acknowledged = %.0f, want 2", resp["acknowledged"].(float64))
	}
	if resp["skipped"].(float64) != 1 {
		t.Errorf("skipped = %.0f, want 1", resp["skipped"].(float64))
	}
}

func TestAnomalyAckBulk_EmptyIDs(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	body, _ := json.Marshal(map[string]any{
		"ids":    []int64{},
		"action": "dismiss",
	})
	w := httptest.NewRecorder()
	h.AckBulk(w, newReq(http.MethodPost, "/api/v1/anomalies/ack-bulk", body))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["acknowledged"].(float64) != 0 {
		t.Errorf("acknowledged = %.0f, want 0", resp["acknowledged"].(float64))
	}
}

func TestAnomalyAckBulk_InvalidAction(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	body, _ := json.Marshal(map[string]any{
		"ids":    []int64{1},
		"action": "nuke",
	})
	w := httptest.NewRecorder()
	h.AckBulk(w, newReq(http.MethodPost, "/api/v1/anomalies/ack-bulk", body))

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyAckBulk_ReasonTooLong(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	longReason := make([]byte, 501)
	for i := range longReason {
		longReason[i] = 'y'
	}
	body, _ := json.Marshal(map[string]any{
		"ids":    []int64{1},
		"action": "dismiss",
		"reason": string(longReason),
	})
	w := httptest.NewRecorder()
	h.AckBulk(w, newReq(http.MethodPost, "/api/v1/anomalies/ack-bulk", body))

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", w.Code, w.Body.String())
	}
}

func TestAnomalyAckBulk_InvalidJSON(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	h.AckBulk(w, newReq(http.MethodPost, "/api/v1/anomalies/ack-bulk", []byte("!bad")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// GetBaseline
// ---------------------------------------------------------------------------

func TestAnomalyGetBaseline_NoBaseline(t *testing.T) {
	h, d := newAnomalyHandler(t)
	jobID := seedJob(t, d)

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/baseline", nil), "id", strconv.FormatInt(jobID, 10))
	h.GetBaseline(w, r)

	// A missing baseline is "still learning" — not an error. Must return 200
	// with a zero-valued payload so the UI can show "Learning baseline (0/10)"
	// without logging a console 404.
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["job_id"] == nil {
		t.Error("response missing 'job_id'")
	}
	if sc, _ := resp["sample_count"].(float64); sc != 0 {
		t.Errorf("sample_count = %.0f, want 0", sc)
	}
	if jid, _ := resp["job_id"].(float64); int64(jid) != jobID {
		t.Errorf("job_id = %.0f, want %d", jid, jobID)
	}
}

func TestAnomalyGetBaseline_Found(t *testing.T) {
	h, d := newAnomalyHandler(t)
	jobID := seedJob(t, d)

	now := time.Now()
	if err := d.UpsertJobBaseline(db.JobBaseline{
		JobID:          jobID,
		SampleCount:    5,
		BytesMedian:    1024,
		BytesMAD:       100,
		DurationMedian: 60,
		DurationMAD:    5,
		FailureRate:    0.1,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatalf("upsert baseline: %v", err)
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10)+"/baseline", nil), "id", strconv.FormatInt(jobID, 10))
	h.GetBaseline(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["job_id"] == nil {
		t.Error("response missing 'job_id'")
	}
}

func TestAnomalyGetBaseline_InvalidID(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/jobs/abc/baseline", nil), "id", "abc")
	h.GetBaseline(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// GetTrajectory
// ---------------------------------------------------------------------------

func TestAnomalyGetTrajectory_EmptySamples(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/destinations/1/capacity-trajectory", nil), "id", "1")
	h.GetTrajectory(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	samples, _ := resp["samples"].([]any)
	if len(samples) != 0 {
		t.Errorf("expected empty samples, got %d", len(samples))
	}
}

func TestAnomalyGetTrajectory_WithSamples(t *testing.T) {
	h, d := newAnomalyHandler(t)
	destID := seedStorageDest(t, d)

	// Insert two capacity samples.
	now := time.Now()
	for i := range 2 {
		if err := d.InsertCapacitySample(db.CapacitySample{
			DestID:     destID,
			SampledAt:  now.Add(-time.Duration(i) * time.Hour),
			FreeBytes:  int64(1000 - i*100),
			TotalBytes: 2000,
		}); err != nil {
			t.Fatalf("insert sample %d: %v", i, err)
		}
	}

	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/destinations/"+strconv.FormatInt(destID, 10)+"/capacity-trajectory", nil), "id", strconv.FormatInt(destID, 10))
	h.GetTrajectory(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	samples, _ := resp["samples"].([]any)
	if len(samples) != 2 {
		t.Errorf("expected 2 samples, got %d", len(samples))
	}
}

func TestAnomalyGetTrajectory_InvalidID(t *testing.T) {
	h, _ := newAnomalyHandler(t)
	w := httptest.NewRecorder()
	r := withURLParam(newReq(http.MethodGet, "/api/v1/destinations/xyz/capacity-trajectory", nil), "id", "xyz")
	h.GetTrajectory(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

func TestParseMultiParam_CSV(t *testing.T) {
	got := parseMultiParam([]string{"open,resolved", "expected"})
	want := map[string]bool{"open": true, "resolved": true, "expected": true}
	if len(got) != 3 {
		t.Fatalf("want 3 items, got %d: %v", len(got), got)
	}
	for _, v := range got {
		if !want[v] {
			t.Errorf("unexpected value %q", v)
		}
	}
}

func TestParseMultiParam_Dedup(t *testing.T) {
	got := parseMultiParam([]string{"open", "open"})
	if len(got) != 1 {
		t.Errorf("want 1 (deduped), got %d: %v", len(got), got)
	}
}

func TestParseSince_RFC3339(t *testing.T) {
	ts := "2026-01-01T00:00:00Z"
	got, err := parseSince(ts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.IsZero() {
		t.Error("expected non-zero time")
	}
}

func TestParseSince_RelativeDay(t *testing.T) {
	got, err := parseSince("-7d")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if time.Since(got) < 6*24*time.Hour || time.Since(got) > 8*24*time.Hour {
		t.Errorf("expected ~7 days ago, got %v", got)
	}
}

func TestParseSince_Invalid(t *testing.T) {
	if _, err := parseSince("notadate"); err == nil {
		t.Error("expected error for invalid since value")
	}
}

func TestValidateAckAction_Valid(t *testing.T) {
	for _, action := range []string{"dismiss", "mark_expected"} {
		if _, err := validateAckAction(action); err != nil {
			t.Errorf("action %q should be valid but got error: %v", action, err)
		}
	}
}

func TestValidateAckAction_Invalid(t *testing.T) {
	if _, err := validateAckAction("delete"); err == nil {
		t.Error("expected error for invalid action")
	}
}

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

const (
	pushA = "https://hc-ping.com/aaaaaaaa-1111-2222-3333-444444444444"
	pushB = "https://evil.example/collect"
)

type dmsFixture struct {
	t           *testing.T
	db          *db.DB
	router      chi.Router
	mu          sync.Mutex
	requests    []string
	status      atomic.Int32
	body        atomic.Value // string; "" means "OK"
	changes     atomic.Int32
	reconfigure atomic.Int32
	jobID       int64
}

func newDMSFixture(t *testing.T) *dmsFixture {
	t.Helper()
	f := &dmsFixture{t: t}
	f.status.Store(http.StatusOK)
	f.db = newTestDB(t)
	f.db.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	srv := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path+" "+string(body))
		f.mu.Unlock()
		w.WriteHeader(int(f.status.Load()))
		reply, _ := f.body.Load().(string)
		if reply == "" {
			reply = "OK"
		}
		_, _ = io.WriteString(w, reply)
	}), map[string]string{"hc-ping.com": "203.0.113.5", "evil.example": "203.0.113.66"})
	h := NewDeadMansSwitchHandler(f.db, "v2026.12.01")
	h.SetOutboundOptions(srv.Options())
	h.SetConfigChangeHook(func() { f.changes.Add(1) })
	h.SetReconfigure(func() { f.reconfigure.Add(1) })
	r := chi.NewRouter()
	r.Get("/dead-mans-switch", h.GetGlobal)
	r.Put("/dead-mans-switch", h.UpdateGlobal)
	r.Post("/dead-mans-switch/test", h.TestGlobal)
	r.Get("/jobs/{id}/dead-mans-switch", h.GetJob)
	r.Put("/jobs/{id}/dead-mans-switch", h.UpdateJob)
	r.Delete("/jobs/{id}/dead-mans-switch", h.DeleteJob)
	r.Post("/jobs/{id}/dead-mans-switch/test", h.TestJob)
	f.router = r
	jobID, err := f.db.CreateJob(db.Job{Name: "Appdata", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	f.jobID = jobID
	return f
}

func (f *dmsFixture) do(method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	f.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = bytes.NewBufferString(body)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), method, path, rd))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func (f *dmsFixture) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func TestGlobalDeadMansSwitchDefaultsAndChoices(t *testing.T) {
	f := newDMSFixture(t)
	w, out := f.do(http.MethodGet, "/dead-mans-switch", "")
	if w.Code != http.StatusOK || out["enabled"] != false || out["configured"] != false || out["mode"] != "healthchecks" ||
		out["interval"] != "15m" || out["push_url"] != "" || out["last_status"] != "" {
		t.Fatalf("GET = %d %v", w.Code, out)
	}
	if modes, _ := out["modes"].([]any); len(modes) != 3 {
		t.Errorf("modes = %v", out["modes"])
	}
	if presets, _ := out["intervals"].([]any); len(presets) != 6 {
		t.Errorf("intervals = %v", out["intervals"])
	}
}

func TestGlobalDeadMansSwitchSaveMasksAndKeepsURL(t *testing.T) {
	f := newDMSFixture(t)
	w, out := f.do(http.MethodPut, "/dead-mans-switch", `{"enabled":true,"mode":"healthchecks","push_url":"`+pushA+`","interval":"1h","treat_partial_unhealthy":true,"withhold_unhealthy":true}`)
	if w.Code != http.StatusOK || out["push_url"] != credentials.RedactionMarker || out["interval"] != "1h" ||
		out["treat_partial_unhealthy"] != true || out["withhold_unhealthy"] != true || out["configured"] != true {
		t.Fatalf("PUT = %d %v", w.Code, out)
	}
	if strings.Contains(w.Body.String(), "aaaaaaaa") {
		t.Fatal("push URL leaked in the response")
	}
	if f.changes.Load() != 1 || f.reconfigure.Load() != 1 {
		t.Errorf("changes=%d reconfigure=%d", f.changes.Load(), f.reconfigure.Load())
	}
	// Sending the marker back keeps the stored URL.
	w, _ = f.do(http.MethodPut, "/dead-mans-switch", `{"enabled":false,"push_url":"`+credentials.RedactionMarker+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT marker = %d %s", w.Code, w.Body.String())
	}
	g, _ := f.db.GetGlobalDeadMansSwitch()
	if g.PushURL() != pushA || g.Enabled || g.Interval != "1h" {
		t.Fatalf("stored = %+v", g)
	}
}

func TestDeadMansSwitchValidation(t *testing.T) {
	f := newDMSFixture(t)
	for _, body := range []string{
		`{"enabled":true}`, // no URL
		`{"mode":"pagerduty","push_url":"` + pushA + `"}`,
		`{"push_url":"http://127.0.0.1/ping"}`,
		`{"push_url":"http://203.0.113.5/ping"}`,
		`{"push_url":"https://user:pw@hc-ping.com/x"}`,
		`{"interval":"2h","push_url":"` + pushA + `"}`,
		`{"partial_healthy":true}`,
		`{"unknown":1}`,
		`{"push_url":"` + credentials.RedactionMarker + `"}`, // nothing stored to keep
		`not json`,
	} {
		if w, _ := f.do(http.MethodPut, "/dead-mans-switch", body); w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d %s", body, w.Code, w.Body.String())
		}
	}
	for _, body := range []string{`{"interval":"1h"}`, `{"withhold_unhealthy":true}`, `{"treat_partial_unhealthy":true}`} {
		if w, _ := f.do(http.MethodPut, "/jobs/"+id(f.jobID)+"/dead-mans-switch", body); w.Code != http.StatusBadRequest {
			t.Errorf("job PUT %s = %d", body, w.Code)
		}
	}
}

func TestDeadMansSwitchRefusesRetargetingWithMarker(t *testing.T) {
	f := newDMSFixture(t)
	if w, _ := f.do(http.MethodPut, "/dead-mans-switch", `{"enabled":true,"push_url":"`+pushA+`"}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	// Re-typing a different URL is fine; it replaces the secret.
	if w, _ := f.do(http.MethodPut, "/dead-mans-switch", `{"push_url":"`+pushB+`"}`); w.Code != http.StatusOK {
		t.Fatalf("retyped URL = %d %s", w.Code, w.Body.String())
	}
	g, _ := f.db.GetGlobalDeadMansSwitch()
	if g.PushURL() != pushB {
		t.Fatalf("stored = %s", g.PushURL())
	}
	// A draft test cannot send the stored secret to another host: the
	// marker only ever means "the stored URL".
	w, out := f.do(http.MethodPost, "/dead-mans-switch/test", `{"mode":"generic","push_url":"`+credentials.RedactionMarker+`"}`)
	if w.Code != http.StatusOK || out["status_code"] != float64(200) {
		t.Fatalf("draft test with marker = %d %v", w.Code, out)
	}
	if got := f.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "GET /collect") {
		t.Fatalf("requests = %v", got)
	}
}

func TestGlobalTestPingReportsStatusAndLatency(t *testing.T) {
	f := newDMSFixture(t)
	if w, _ := f.do(http.MethodPost, "/dead-mans-switch/test", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("test with nothing saved = %d", w.Code)
	}
	if w, _ := f.do(http.MethodPut, "/dead-mans-switch", `{"enabled":true,"push_url":"`+pushA+`"}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	w, out := f.do(http.MethodPost, "/dead-mans-switch/test", "")
	if w.Code != http.StatusOK || out["ok"] != true || out["status_code"] != float64(200) || out["latency_ms"] == nil {
		t.Fatalf("test = %d %v", w.Code, out)
	}
	got := f.sent()
	if len(got) != 1 || got[0] != "POST /aaaaaaaa-1111-2222-3333-444444444444 Vault v2026.12.01: Test ping from Vault" {
		t.Fatalf("requests = %v", got)
	}
	f.status.Store(http.StatusNotFound)
	w, out = f.do(http.MethodPost, "/dead-mans-switch/test", "")
	if w.Code != http.StatusBadGateway || out["ok"] != false || out["status_code"] != float64(404) ||
		!strings.Contains(out["error"].(string), "404") || strings.Contains(w.Body.String(), "aaaaaaaa") {
		t.Fatalf("failed test = %d %v", w.Code, out)
	}
	// A test never changes the switch's recorded status.
	if g, _ := f.db.GetGlobalDeadMansSwitch(); g.LastStatus != "" {
		t.Fatalf("test recorded status %q", g.LastStatus)
	}
}

func TestJobDeadMansSwitchCRUD(t *testing.T) {
	f := newDMSFixture(t)
	path := "/jobs/" + id(f.jobID) + "/dead-mans-switch"
	w, out := f.do(http.MethodGet, path, "")
	if w.Code != http.StatusOK || out["configured"] != false || out["job_id"] != float64(f.jobID) {
		t.Fatalf("GET unconfigured = %d %v", w.Code, out)
	}
	w, out = f.do(http.MethodPut, path, `{"enabled":true,"mode":"uptime_kuma","push_url":"`+pushA+`","partial_healthy":true}`)
	if w.Code != http.StatusOK || out["configured"] != true || out["mode"] != "uptime_kuma" || out["partial_healthy"] != true ||
		out["push_url"] != credentials.RedactionMarker {
		t.Fatalf("PUT = %d %v", w.Code, out)
	}
	if f.reconfigure.Load() != 0 || f.changes.Load() != 1 {
		t.Errorf("job switch save: reconfigure=%d changes=%d", f.reconfigure.Load(), f.changes.Load())
	}
	w, out = f.do(http.MethodPost, path+"/test", "")
	if w.Code != http.StatusOK || out["sent"] != true {
		t.Fatalf("job test = %d %v", w.Code, out)
	}
	if got := f.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "GET /aaaaaaaa-1111-2222-3333-444444444444 ") {
		t.Fatalf("requests = %v", got)
	}
	if w, _ := f.do(http.MethodDelete, path, ""); w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d", w.Code)
	}
	if w, _ := f.do(http.MethodDelete, path, ""); w.Code != http.StatusNotFound {
		t.Fatalf("DELETE again = %d", w.Code)
	}
	for _, p := range []string{"/jobs/999999/dead-mans-switch", "/jobs/abc/dead-mans-switch"} {
		if w, _ := f.do(http.MethodGet, p, ""); w.Code != http.StatusNotFound && w.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d", p, w.Code)
		}
	}
	if w, _ := f.do(http.MethodPut, "/jobs/999999/dead-mans-switch", `{"push_url":"`+pushA+`"}`); w.Code != http.StatusNotFound {
		t.Errorf("PUT missing job = %d", w.Code)
	}
}

func TestGenericTestPingIsAlwaysSentAsHealthy(t *testing.T) {
	f := newDMSFixture(t)
	w, out := f.do(http.MethodPost, "/dead-mans-switch/test", `{"mode":"generic","push_url":"https://hc-ping.com/generic"}`)
	if w.Code != http.StatusOK || out["sent"] != true {
		t.Fatalf("generic draft test = %d %v", w.Code, out)
	}
}

func TestLockedDeadMansSwitchStaysEditable(t *testing.T) {
	f := newDMSFixture(t)
	if w, _ := f.do(http.MethodPut, "/dead-mans-switch", `{"enabled":true,"push_url":"`+pushA+`"}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	f.db.SetCredentialKey([]byte("fedcba9876543210fedcba9876543210"))
	w, out := f.do(http.MethodGet, "/dead-mans-switch", "")
	if w.Code != http.StatusOK || out["credentials_locked"] != true || out["push_url"] != credentials.RedactionMarker {
		t.Fatalf("GET locked = %d %v", w.Code, out)
	}
	if w, _ := f.do(http.MethodPut, "/dead-mans-switch", `{"interval":"6h","push_url":"`+credentials.RedactionMarker+`"}`); w.Code != http.StatusOK {
		t.Fatalf("edit locked metadata = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/dead-mans-switch/test", ""); w.Code != http.StatusConflict {
		t.Fatalf("test locked = %d", w.Code)
	}
}

func TestDeadMansSwitchMissingJobAndBadRequests(t *testing.T) {
	f := newDMSFixture(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/jobs/999/dead-mans-switch", ""},
		{http.MethodPut, "/jobs/999/dead-mans-switch", `{"enabled":false}`},
		{http.MethodDelete, "/jobs/999/dead-mans-switch", ""},
		{http.MethodPost, "/jobs/999/dead-mans-switch/test", ""},
	} {
		if w, _ := f.do(c.method, c.path, c.body); w.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", c.method, c.path, w.Code)
		}
	}
	for _, path := range []string{"/jobs/x/dead-mans-switch", "/jobs/x/dead-mans-switch/test"} {
		if w, _ := f.do(http.MethodPost, path, ""); w.Code == http.StatusOK {
			t.Errorf("POST %s accepted a bad id", path)
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/jobs/x/dead-mans-switch"},
		{http.MethodPut, "/jobs/x/dead-mans-switch"},
		{http.MethodDelete, "/jobs/x/dead-mans-switch"},
	} {
		if w, _ := f.do(c.method, c.path, ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s %s = %d, want 400", c.method, c.path, w.Code)
		}
	}
	huge := `{"push_url":"` + strings.Repeat("a", 9<<10) + `"}`
	jobPath := "/jobs/" + strconv.FormatInt(f.jobID, 10) + "/dead-mans-switch"
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, "/dead-mans-switch", huge},
		{http.MethodPut, jobPath, `{"bogus":1}`},
		{http.MethodPut, jobPath, `{"interval":"15m"}`},
		{http.MethodPost, "/dead-mans-switch/test", `{"bogus":1}`},
		{http.MethodPost, "/dead-mans-switch/test", `{"mode":"smoke"}`},
		{http.MethodPost, jobPath + "/test", `{"push_url":"ftp://x"}`},
	} {
		if w, _ := f.do(c.method, c.path, c.body); w.Code != http.StatusBadRequest {
			t.Errorf("%s %s %.40s = %d, want 400", c.method, c.path, c.body, w.Code)
		}
	}
}

func TestDeadMansSwitchStorageFailuresAre500(t *testing.T) {
	f := newDMSFixture(t)
	jobPath := "/jobs/" + strconv.FormatInt(f.jobID, 10) + "/dead-mans-switch"
	if w, _ := f.do(http.MethodPut, jobPath, `{"push_url":"`+pushA+`"}`); w.Code != http.StatusOK {
		t.Fatalf("seed = %d", w.Code)
	}
	if _, err := f.db.Exec(`DROP TABLE dead_mans_switches`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/dead-mans-switch", ""},
		{http.MethodPut, "/dead-mans-switch", `{"enabled":false}`},
		{http.MethodPost, "/dead-mans-switch/test", ""},
		{http.MethodGet, jobPath, ""},
		{http.MethodPut, jobPath, `{"enabled":false}`},
		{http.MethodDelete, jobPath, ""},
		{http.MethodPost, jobPath + "/test", ""},
	} {
		if w, _ := f.do(c.method, c.path, c.body); w.Code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d, want 500", c.method, c.path, w.Code)
		}
	}
	if _, err := f.db.Exec(`DROP TABLE jobs`); err != nil {
		t.Fatal(err)
	}
	if w, _ := f.do(http.MethodGet, jobPath, ""); w.Code != http.StatusInternalServerError {
		t.Errorf("job lookup failure = %d, want 500", w.Code)
	}
}

func TestTestPingNeverEchoesMonitorText(t *testing.T) {
	f := newDMSFixture(t)
	f.body.Store("OK (\x1b[2J" + strings.Repeat("call 555-0100 now ", 100) + ")")
	w, body := f.do(http.MethodPost, "/dead-mans-switch/test", `{"mode":"healthchecks","push_url":"`+pushA+`"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", w.Code)
	}
	if got := body["error"]; got != "Test ping failed: monitor ignored the ping" {
		t.Fatalf("error = %q", got)
	}
}

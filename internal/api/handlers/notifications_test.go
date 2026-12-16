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
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

const (
	hookA = "https://discord.com/api/webhooks/111/token-aaaa"
	hookB = "https://discord.com/api/webhooks/222/token-bbbb"
)

type channelFixture struct {
	t       *testing.T
	db      *db.DB
	router  chi.Router
	hits    atomic.Int32
	paths   chan string
	status  atomic.Int32
	changes atomic.Int32
}

func newChannelFixture(t *testing.T) *channelFixture {
	t.Helper()
	f := &channelFixture{t: t, paths: make(chan string, 32)}
	f.status.Store(http.StatusNoContent)
	f.db = newTestDB(t)
	f.db.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	srv := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.paths <- r.URL.Path
		w.WriteHeader(int(f.status.Load()))
	}), map[string]string{"discord.com": "162.159.128.233"})
	h := NewNotificationHandler(f.db)
	h.SetEnv(notify.Env{Outbound: srv.Options(), Unraid: func(string, string, string, notify.Importance) error { return nil }})
	h.SetConfigChangeHook(func() { f.changes.Add(1) })
	r := chi.NewRouter()
	r.Get("/events", h.Events)
	r.Get("/channels", h.List)
	r.Post("/channels", h.Create)
	r.Post("/channels/test", h.TestDraft)
	r.Get("/channels/{id}", h.Get)
	r.Put("/channels/{id}", h.Update)
	r.Delete("/channels/{id}", h.Delete)
	r.Post("/channels/{id}/test", h.TestSaved)
	f.router = r
	return f
}

func (f *channelFixture) do(method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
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

func (f *channelFixture) create(body string) int64 {
	f.t.Helper()
	w, out := f.do(http.MethodPost, "/channels", body)
	if w.Code != http.StatusCreated {
		f.t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	return int64(out["id"].(float64))
}

func id(n int64) string { return strconv.FormatInt(n, 10) }

func TestChannelCRUDMasksSecrets(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","events":["backup.failure","anomaly"],"min_anomaly_severity":"warning","config":{"webhook_url":"` + hookA + `","bot_username":"Vault"}}`)
	if f.changes.Load() != 1 {
		t.Fatal("create did not flush configuration")
	}

	w, _ := f.do(http.MethodGet, "/channels", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "token-aaaa") {
		t.Fatalf("list = %d, leaks secret: %v", w.Code, strings.Contains(w.Body.String(), "token-aaaa"))
	}
	var list []channelResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 2 || list[0].Type != "unraid" || !list[0].Builtin {
		t.Fatalf("list = %s", w.Body.String())
	}
	if !strings.Contains(string(list[1].Config), credentials.RedactionMarker) || !strings.Contains(string(list[1].Config), `"bot_username":"Vault"`) {
		t.Fatalf("config = %s", list[1].Config)
	}

	// Editing a non-secret field keeps the masked webhook.
	w, out := f.do(http.MethodPut, "/channels/"+id(chID), `{"name":"Ops 2","enabled":false,"config":{"webhook_url":"`+credentials.RedactionMarker+`","bot_username":"Bot"}}`)
	if w.Code != http.StatusOK || out["name"] != "Ops 2" || out["enabled"] != false {
		t.Fatalf("update = %d %s", w.Code, w.Body.String())
	}
	stored, _ := f.db.GetNotificationChannel(chID)
	if !strings.Contains(stored.Config, hookA) || !strings.Contains(stored.Config, `"bot_username":"Bot"`) {
		t.Fatal("masked webhook was not preserved")
	}

	// A sealed value from a client is refused; so is a marker with nothing saved.
	for _, body := range []string{
		`{"name":"X","type":"discord","config":{"webhook_url":"vault-sealed:v1:` + strings.Repeat("A", 40) + `"}}`,
		`{"name":"X","type":"discord","config":{"webhook_url":"` + credentials.RedactionMarker + `"}}`,
		`{"name":"X","type":"unraid"}`,
		`{"name":"X","type":"nope"}`,
		`{"type":"discord","config":{"webhook_url":"` + hookB + `"}}`,
		`{"name":"` + strings.Repeat("n", 65) + `","type":"discord","config":{"webhook_url":"` + hookB + `"}}`,
		`{"name":"X","type":"discord","events":["drill.bogus"],"config":{"webhook_url":"` + hookB + `"}}`,
		`{"name":"X","type":"discord","min_anomaly_severity":"loud","config":{"webhook_url":"` + hookB + `"}}`,
		`{"name":"X","type":"discord","config":{"webhook_url":"https://evil.example/api/webhooks/1/t"}}`,
		`{"name":"X","type":"discord","unknown":1}`,
		`{"name":"X","type":"discord","config":[1]}`,
	} {
		if w, _ := f.do(http.MethodPost, "/channels", body); w.Code != http.StatusBadRequest {
			t.Errorf("create %s = %d, want 400", body, w.Code)
		}
	}
	if w, _ := f.do(http.MethodPost, "/channels", `{"name":"ops 2","type":"discord","config":{"webhook_url":"`+hookB+`"}}`); w.Code != http.StatusConflict {
		t.Errorf("duplicate name = %d, want 409", w.Code)
	}
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), `{"type":"unraid"}`); w.Code != http.StatusBadRequest {
		t.Errorf("type change = %d, want 400", w.Code)
	}
	if w, _ := f.do(http.MethodPut, "/channels/9999", `{}`); w.Code != http.StatusNotFound {
		t.Errorf("update missing = %d", w.Code)
	}
}

func TestBuiltinUnraidChannel(t *testing.T) {
	f := newChannelFixture(t)
	list, _ := f.db.ListNotificationChannels()
	unraid := list[0].ID
	if w, _ := f.do(http.MethodDelete, "/channels/"+id(unraid), ""); w.Code != http.StatusConflict {
		t.Fatalf("delete Unraid = %d, want 409", w.Code)
	}
	if w, _ := f.do(http.MethodPut, "/channels/"+id(unraid), `{"name":"Mine"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("rename Unraid = %d, want 400", w.Code)
	}
	w, out := f.do(http.MethodPut, "/channels/"+id(unraid), `{"name":"Unraid","enabled":false,"events":["backup.failure"],"config":{"x":"ignored"}}`)
	if w.Code != http.StatusOK || out["enabled"] != false {
		t.Fatalf("toggle Unraid = %d %s", w.Code, w.Body.String())
	}
	if stored, _ := f.db.GetNotificationChannel(unraid); stored.Config != "{}" {
		t.Fatalf("Unraid config changed to %s", stored.Config)
	}
	if w, _ := f.do(http.MethodPost, "/channels/"+id(unraid)+"/test", ""); w.Code != http.StatusOK {
		t.Fatalf("test Unraid = %d %s", w.Code, w.Body.String())
	}
}

func TestChannelRetargetingIsRefused(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)
	// The draft test with the saved id substitutes the masked webhook...
	w, _ := f.do(http.MethodPost, "/channels/test", `{"id":`+id(chID)+`,"type":"discord","config":{"webhook_url":"`+credentials.RedactionMarker+`"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("draft test with masked secret = %d %s", w.Code, w.Body.String())
	}
	if p := <-f.paths; p != "/api/webhooks/111/token-aaaa" {
		t.Fatalf("draft test used %s", p)
	}
	// ...but not for a different provider type.
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"id":`+id(chID)+`,"type":"unraid","config":{"webhook_url":"`+credentials.RedactionMarker+`"}}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "re-enter") {
		t.Fatalf("type retarget = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"id":9999,"type":"discord","config":{}}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown id = %d", w.Code)
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"type":"discord","config":{"webhook_url":"`+credentials.RedactionMarker+`"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("marker without id = %d", w.Code)
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"type":"nope"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown type = %d", w.Code)
	}
}

func TestChannelTestReportsSanitizedFailure(t *testing.T) {
	f := newChannelFixture(t)
	f.status.Store(http.StatusNotFound)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)
	w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", "")
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "token-aaaa") || !strings.Contains(w.Body.String(), "HTTP 404") {
		t.Fatalf("saved test = %d %s", w.Code, w.Body.String())
	}
	_, out := f.do(http.MethodGet, "/channels/"+id(chID), "")
	if out["last_error"] == "" || out["last_error_at"] == nil || strings.Contains(out["last_error"].(string), "token-aaaa") {
		t.Fatalf("delivery status = %v", out)
	}
	f.status.Store(http.StatusNoContent)
	if w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", ""); w.Code != http.StatusOK {
		t.Fatalf("second test = %d", w.Code)
	}
	if _, out = f.do(http.MethodGet, "/channels/"+id(chID), ""); out["last_error"] != "" || out["last_sent_at"] == nil {
		t.Fatalf("status after success = %v", out)
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"type":"discord","config":{"webhook_url":"`+hookB+`"}}`); w.Code != http.StatusOK {
		t.Fatalf("draft test = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/9999/test", ""); w.Code != http.StatusNotFound {
		t.Fatalf("missing test = %d", w.Code)
	}
}

func TestCredentialsLockedChannel(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `","bot_username":"Vault"}}`)
	f.db.SetCredentialKey([]byte("ffffffffffffffffffffffffffffffff"))
	_, out := f.do(http.MethodGet, "/channels/"+id(chID), "")
	if out["credentials_locked"] != true {
		t.Fatalf("locked channel = %v", out)
	}
	if w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", ""); w.Code != http.StatusConflict {
		t.Fatalf("test locked = %d", w.Code)
	}
	// Non-secret metadata stays editable while locked.
	w, _ := f.do(http.MethodPut, "/channels/"+id(chID), `{"name":"Ops renamed","config":{"webhook_url":"`+credentials.RedactionMarker+`","bot_username":"New"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("edit locked = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"id":`+id(chID)+`,"type":"discord","config":{"webhook_url":"`+credentials.RedactionMarker+`"}}`); w.Code != http.StatusConflict {
		t.Fatalf("draft test locked = %d", w.Code)
	}
	if f.hits.Load() != 0 {
		t.Fatal("a locked channel reached the network")
	}
}

func TestChannelDeleteRevertsJobs(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)
	ids := []int64{chID}
	job, _, err := f.db.CreateJobWithItems(context.Background(), db.Job{Name: "Nightly", NotificationChannelIDs: &ids}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, out := f.do(http.MethodGet, "/channels/"+id(chID), "")
	jobs, _ := out["jobs"].([]any)
	if out["job_count"] != float64(1) || len(jobs) != 1 || jobs[0].(map[string]any)["name"] != "Nightly" {
		t.Fatalf("channel jobs = %v", out)
	}
	w, out := f.do(http.MethodDelete, "/channels/"+id(chID), "")
	if w.Code != http.StatusOK || out["jobs_reverted"] != float64(1) {
		t.Fatalf("delete = %d %v", w.Code, out)
	}
	if got, _ := f.db.JobNotificationChannelIDs(job.ID); len(got) != 0 {
		t.Fatalf("job still selects %v", got)
	}
	if w, _ := f.do(http.MethodDelete, "/channels/"+id(chID), ""); w.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d", w.Code)
	}
	if w, _ := f.do(http.MethodGet, "/channels/abc", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d", w.Code)
	}
}

func TestNotificationEventsCatalog(t *testing.T) {
	f := newChannelFixture(t)
	w, out := f.do(http.MethodGet, "/events", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"type":"discord"`) {
		t.Fatalf("events = %d %v", w.Code, out)
	}
	var payload struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /events: %v", err)
	}
	want := []map[string]any{
		{"key": "backup.success", "label": "Backup succeeded", "group": "Backup Run"},
		{"key": "backup.partial", "label": "Partial Backup", "group": "Backup Run"},
		{"key": "backup.failure", "label": "Backup failed or stalled", "group": "Backup Run"},
		{"key": "backup.items_missing", "label": "Items missing", "group": "Backup Run"},
		{"key": "restore.success", "label": "Restore succeeded", "group": "Restore Run"},
		{"key": "restore.failure", "label": "Restore failed", "group": "Restore Run"},
		{"key": "anomaly", "label": "Anomaly raised", "group": "Anomaly"},
		{"key": "vm.forced_poweroff", "label": "VM forced off during backup", "group": "Backup Run"},
		{"key": "container.update_failed", "label": "Container auto-update needs attention", "group": "Backup Run"},
		{"key": "drill.failure", "label": "Restore Drill failed", "group": "Restore Drill"},
		{"key": "drill.success", "label": "Restore Drill passed", "group": "Restore Drill", "opt_in": true},
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(payload.Events)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("/events events =\n  %s\nwant\n  %s", gotJSON, wantJSON)
	}
}

func TestChannelHandlerDatabaseErrors(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)
	_ = f.db.Close()
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/channels", ""},
		{http.MethodGet, "/channels/" + id(chID), ""},
		{http.MethodDelete, "/channels/" + id(chID), ""},
		{http.MethodPost, "/channels", `{"name":"Y","type":"discord","config":{"webhook_url":"` + hookB + `"}}`},
		{http.MethodPost, "/channels/test", `{"id":` + id(chID) + `,"type":"discord","config":{}}`},
	} {
		if w, _ := f.do(tc.method, tc.path, tc.body); w.Code != http.StatusInternalServerError {
			t.Errorf("%s %s on a closed database = %d", tc.method, tc.path, w.Code)
		}
	}
}

func TestChannelUpdateValidation(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)
	f.create(`{"name":"Other","type":"discord","config":{"webhook_url":"` + hookB + `"}}`)
	marker := credentials.RedactionMarker
	for body, want := range map[string]int{
		`{"name":"other"}`:                http.StatusConflict,
		`{"name":" "}`:                    http.StatusBadRequest,
		"{\"name\":\"a\\u0007b\"}":        http.StatusBadRequest,
		`{"events":["nope"]}`:             http.StatusBadRequest,
		`{"min_anomaly_severity":"loud"}`: http.StatusBadRequest,
		`{"config":[1]}`:                  http.StatusBadRequest,
		`{"config":{"webhook_url":"vault-sealed:v1:` + strings.Repeat("A", 40) + `"}}`: http.StatusBadRequest,
		`{"config":{"webhook_url":"` + marker + `","secret":"` + marker + `"}}`:        http.StatusBadRequest,
		`{"config":{"webhook_url":"https://evil.example/api/webhooks/1/t"}}`:           http.StatusBadRequest,
		`not json`: http.StatusBadRequest,
		`{"events":["anomaly","anomaly"],"min_anomaly_severity":"critical","config":{"webhook_url":"` + marker + `"}}`: http.StatusOK,
	} {
		if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), body); w.Code != want {
			t.Errorf("update %s = %d, want %d (%s)", body, w.Code, want, w.Body.String())
		}
	}
	stored, _ := f.db.GetNotificationChannel(chID)
	if len(stored.Events) != 1 || stored.MinAnomalySeverity != "critical" {
		t.Fatalf("stored = %+v", stored)
	}
}

// twoSecretHook has the shape of a generic webhook (#786): a secret URL plus
// an auth header, and no visible destination field.
type twoSecretHook struct{ sends *atomic.Int32 }

func (twoSecretHook) Type() string                 { return "testonly-hook" }
func (twoSecretHook) Label() string                { return "Test Hook" }
func (twoSecretHook) Validate(notify.Config) error { return nil }
func (twoSecretHook) DestinationFields() []string  { return []string{} }
func (h twoSecretHook) Send(context.Context, notify.Env, notify.Config, notify.Message) error {
	h.sends.Add(1)
	return nil
}

var hookSends atomic.Int32

func init() {
	if err := notify.RegisterProvider(twoSecretHook{sends: &hookSends}); err != nil {
		panic(err)
	}
}

func TestChannelSecretsCannotFollowARetypedWebhookURL(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Hook","type":"testonly-hook","config":{"webhook_url":"https://hooks.good.example/x","auth_header":"Bearer s3cret"}}`)
	m := credentials.RedactionMarker
	moved := `"config":{"webhook_url":"https://evil.example/collect","auth_header":"` + m + `"}`
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), `{`+moved+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT moving the URL with a kept header = %d %s", w.Code, w.Body.String())
	}
	before := hookSends.Load()
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"id":`+id(chID)+`,"type":"testonly-hook",`+moved+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("draft test moving the URL with a kept header = %d %s", w.Code, w.Body.String())
	}
	if hookSends.Load() != before {
		t.Fatal("a refused draft test still sent")
	}
	stored, _ := f.db.GetNotificationChannel(chID)
	if !strings.Contains(stored.Config, "hooks.good.example") {
		t.Fatalf("stored config changed: %s", stored.Config)
	}
	// A new path on the same host is a new destination (#786 review): many
	// receivers put each tenant in the path. The unchanged URL keeps the header.
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), `{"config":{"webhook_url":"https://hooks.good.example/y","auth_header":"`+m+`"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("same-origin new path edit = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), `{"config":{"webhook_url":"https://hooks.good.example/x","auth_header":"`+m+`"}}`); w.Code != http.StatusOK {
		t.Fatalf("unchanged URL edit = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), `{"config":{"webhook_url":"https://new.example/z","auth_header":"Bearer typed"}}`); w.Code != http.StatusOK {
		t.Fatalf("fully retyped edit = %d %s", w.Code, w.Body.String())
	}
}

// A stored channel with settings that no longer validate keeps sending; a
// draft with the same settings is refused before it is saved.
func TestChannelWithInvalidOptionalSettingsStillSends(t *testing.T) {
	f := newChannelFixture(t)
	bad := `"webhook_url":"` + hookA + `","mention_role_id":"<@&123>","bot_avatar_url":"avatar.png"`
	saved, err := f.db.CreateNotificationChannel(db.NotificationChannel{Name: "Legacy", Type: "discord", Enabled: true, Events: notify.EventKeys(), Config: `{` + bad + `}`})
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := f.do(http.MethodPost, "/channels/"+id(saved.ID)+"/test", ""); w.Code != http.StatusOK {
		t.Fatalf("saved test = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"type":"discord","config":{`+bad+`}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("draft test = %d, want 400", w.Code)
	}
}

func TestChannelTestSavedErrorBranches(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)

	// Non-numeric ID -> 400.
	if w, _ := f.do(http.MethodPost, "/channels/not-an-id/test", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", w.Code)
	}

	// Credentials Locked -> 409 Conflict.
	f.db.SetCredentialKey([]byte("fedcba9876543210fedcba9876543210"))
	if w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", ""); w.Code != http.StatusConflict {
		t.Fatalf("locked test = %d, want 409", w.Code)
	}

	// Database closed during delivery recording -> 500.
	f.db.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	h := NewNotificationHandler(f.db)
	h.SetEnv(notify.Env{Unraid: func(string, string, string, notify.Importance) error {
		_ = f.db.Close()
		return nil
	}})
	r := chi.NewRouter()
	r.Post("/channels/{id}/test", h.TestSaved)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/channels/1/test", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("record delivery error = %d, want 500", w.Code)
	}
}

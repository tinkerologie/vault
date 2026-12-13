package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
)

type receivedEnvelope struct {
	SchemaVersion int     `json:"schema_version"`
	Event         string  `json:"event"`
	Severity      string  `json:"severity"`
	Title         string  `json:"title"`
	Summary       string  `json:"summary"`
	Details       string  `json:"details"`
	Timestamp     string  `json:"timestamp"`
	Job           *string `json:"job"`
	Fields        []Field `json:"fields"`
}

func decodeEnvelope(t *testing.T, r recordedRequest) receivedEnvelope {
	t.Helper()
	var e receivedEnvelope
	dec := json.NewDecoder(strings.NewReader(string(r.Body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		t.Fatalf("envelope: %v (%s)", err, r.Body)
	}
	return e
}

func TestWebhookPostsVersionedEnvelope(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"hooks.example.com": "203.0.113.30"}, http.StatusNoContent, "", "")
	msg := backupMsg(t, "failed")
	msg.Time = time.Date(2026, 12, 13, 1, 2, 3, 0, time.UTC)
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"https://hooks.example.com/vault/in?team=ops"}`, msg); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Method != http.MethodPost || r.Path != "/vault/in" || r.Query != "team=ops" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %s %s?%s %s", r.Method, r.Path, r.Query, r.Header.Get("Content-Type"))
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Vault-Signature-256") != "" {
		t.Fatalf("unsigned, unauthenticated hook sent %v", r.Header)
	}
	if r.Header.Get("X-Vault-Event") != "backup.failure" {
		t.Fatalf("X-Vault-Event = %q", r.Header.Get("X-Vault-Event"))
	}
	e := decodeEnvelope(t, r)
	if e.SchemaVersion != 1 || e.Event != "backup.failure" || e.Severity != "critical" || e.Timestamp != "2026-12-13T01:02:03Z" {
		t.Fatalf("envelope = %+v", e)
	}
	if e.Job == nil || *e.Job != "Nightly <Apps> & DBs" || !strings.Contains(e.Title, "Backup Failed") || !strings.Contains(e.Summary, "failed") {
		t.Fatalf("envelope = %+v", e)
	}
	if len(e.Fields) == 0 || e.Fields[len(e.Fields)-1] != (Field{Name: "Failed Items", Value: "plex"}) {
		t.Fatalf("fields = %+v", e.Fields)
	}
}

func TestWebhookTestAndAnomalyEnvelopes(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"hooks.example.com": "203.0.113.30"}, http.StatusOK, "{}", "application/json")
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"https://hooks.example.com/x"}`, TestMessage()); err != nil {
		t.Fatal(err)
	}
	if e := decodeEnvelope(t, f.last(t)); e.Event != "test" || e.Job != nil || e.Severity != "info" {
		t.Fatalf("test envelope = %+v", e)
	}
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"https://hooks.example.com/x"}`, AnomalyMessage(AnomalyParams{Severity: "warning", ScopeKind: "job", ScopeName: "Nightly", Summary: "size dropped"})); err != nil {
		t.Fatal(err)
	}
	if e := decodeEnvelope(t, f.last(t)); e.Event != "anomaly" || e.Severity != "warning" || e.Job != nil {
		t.Fatalf("anomaly envelope = %+v", e)
	}
}

func TestWebhookSignsTheRawBodyAndSendsAuthHeader(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"hooks.example.com": "203.0.113.30"}, http.StatusOK, "", "")
	const secret = "s3cr3t-signing-key"
	cfg := `{"webhook_url":"https://hooks.example.com/x","auth_header":"Bearer abc.def.ghi","secret":"` + secret + `"}`
	if err := deliver(t, f.env, "webhook", cfg, backupMsg(t, "completed")); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Header.Get("Authorization") != "Bearer abc.def.ghi" {
		t.Fatalf("Authorization = %q", r.Header.Get("Authorization"))
	}
	// Independent check, as a receiver would compute it.
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(r.Body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := r.Header.Get("X-Vault-Signature-256"); got != want {
		t.Fatalf("signature = %q, want %q", got, want)
	}
	if strings.Contains(string(r.Body), secret) || strings.Contains(string(r.Body), "abc.def.ghi") {
		t.Fatal("secrets leaked into the body")
	}
}

func TestWebhookOnTheLANAndBlockedTargets(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"n8n.lan": "172.17.0.5", "public.example": "203.0.113.30", "meta.example": "169.254.169.254"}, http.StatusOK, "", "")
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"http://n8n.lan:5678/webhook/abc"}`, TestMessage()); err != nil {
		t.Fatal(err)
	}
	// The URL is masked, so the plain-HTTP warning reads the opened config.
	if w := Warnings("webhook", Config{"webhook_url": "http://n8n.lan:5678/webhook/abc"}); len(w) != 1 || w[0] != "plaintext_lan" {
		t.Fatalf("warnings = %v", w)
	}
	if w := Warnings("webhook", Config{"webhook_url": "https://n8n.lan/webhook/abc"}); len(w) != 0 {
		t.Fatalf("https warnings = %v", w)
	}
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"http://public.example/hook"}`, TestMessage()); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Fatalf("plain http to a public host: %v", err)
	}
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"https://meta.example/hook"}`, TestMessage()); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Fatalf("metadata host: %v", err)
	}
	f.respond(http.StatusFound, "")
	if err := deliver(t, f.env, "webhook", `{"webhook_url":"http://n8n.lan:5678/webhook/abc"}`, TestMessage()); !errors.Is(err, outbound.ErrRedirect) {
		t.Fatalf("redirect: %v", err)
	}
}

func TestWebhookErrorHidesURLAndSecrets(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"hooks.example.com": "203.0.113.30"}, http.StatusUnauthorized, `{"error":"bad token Bearer tok-123456"}`, "application/json")
	cfg := `{"webhook_url":"https://hooks.example.com/hook/path-secret-123","auth_header":"Bearer tok-123456"}`
	err := deliver(t, f.env, "webhook", cfg, TestMessage())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("err = %v", err)
	}
	for _, leak := range []string{"path-secret-123", "tok-123456", "hooks.example.com"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
}

func TestWebhookValidate(t *testing.T) {
	p, ok := LookupProvider("webhook")
	if !ok {
		t.Fatal("webhook is not registered")
	}
	if p.Label() != "Generic Webhook" {
		t.Fatalf("label = %q", p.Label())
	}
	for _, c := range []Config{
		{"webhook_url": "https://hooks.example.com/x?y=1"},
		{"webhook_url": "http://192.168.1.10:8123/api/webhook/abc", "auth_header": "Bearer x", "secret": "0123456789abcdef"},
		{"webhook_url": sealedValue, "auth_header": sealedValue, "secret": sealedValue},
	} {
		if err := p.Validate(c); err != nil {
			t.Errorf("Validate(%v) = %v", c, err)
		}
	}
	for name, c := range map[string]Config{
		"missing":        {},
		"ftp":            {"webhook_url": "ftp://hooks.example.com/x"},
		"fragment":       {"webhook_url": "https://hooks.example.com/x#y"},
		"login":          {"webhook_url": "https://u:p@hooks.example.com/x"},
		"loopback":       {"webhook_url": "http://127.0.0.1:9000/x"},
		"public http":    {"webhook_url": "http://8.8.8.8/x"},
		"header newline": {"webhook_url": "https://h.example/x", "auth_header": "Bearer a\r\nX-Evil: 1"},
		"header long":    {"webhook_url": "https://h.example/x", "auth_header": strings.Repeat("a", 4097)},
		"short secret":   {"webhook_url": "https://h.example/x", "secret": "short"},
		"long secret":    {"webhook_url": "https://h.example/x", "secret": strings.Repeat("s", 513)},
	} {
		if err := p.Validate(c); err == nil {
			t.Errorf("%s: accepted %v", name, c)
		}
	}
	if got := p.DestinationFields(); got == nil || len(got) != 0 {
		t.Fatalf("DestinationFields = %#v", got)
	}
}

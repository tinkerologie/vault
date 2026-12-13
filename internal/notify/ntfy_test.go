package notify

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/outbound"
)

// ntfy answers a JSON publish with the stored message.
const ntfyOK = `{"id":"hwQ2YpKdmg","time":1635528741,"expires":1635571941,"event":"message","topic":"vault-alerts","title":"t","message":"m","priority":4}`

type ntfyPublish struct {
	Topic    string   `json:"topic"`
	Title    string   `json:"title"`
	Message  string   `json:"message"`
	Priority int      `json:"priority"`
	Tags     []string `json:"tags"`
}

func decodeNtfy(t *testing.T, r recordedRequest) ntfyPublish {
	t.Helper()
	var p ntfyPublish
	if err := json.Unmarshal(r.Body, &p); err != nil {
		t.Fatalf("ntfy body is not JSON: %v (%s)", err, r.Body)
	}
	return p
}

func TestNtfyPublishesJSONToTheServerRoot(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.sh": "159.203.148.75"}, http.StatusOK, ntfyOK, "application/json")
	if err := deliver(t, f.env, "ntfy", `{"topic":"vault-alerts"}`, backupMsg(t, "failed")); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Method != http.MethodPost || r.Path != "/" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %s %s %s", r.Method, r.Path, r.Header.Get("Content-Type"))
	}
	if r.Header.Get("Authorization") != "" {
		t.Fatalf("anonymous publish sent Authorization %q", r.Header.Get("Authorization"))
	}
	p := decodeNtfy(t, r)
	if p.Topic != "vault-alerts" || p.Priority != 4 || !strings.Contains(p.Title, "Backup Failed") {
		t.Fatalf("publish = %+v", p)
	}
	if !strings.Contains(p.Message, "Nightly <Apps> & DBs") || !strings.Contains(p.Message, "Failed Items: plex") {
		t.Fatalf("message = %q", p.Message)
	}
}

func TestNtfyMapsSeverityToPriority(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.sh": "159.203.148.75"}, http.StatusOK, ntfyOK, "application/json")
	for status, want := range map[string]int{"completed": 2, "partial": 3, "failed": 4, "stalled": 4} {
		if err := deliver(t, f.env, "ntfy", `{"topic":"t1"}`, backupMsg(t, status)); err != nil {
			t.Fatal(err)
		}
		if got := decodeNtfy(t, f.last(t)).Priority; got != want {
			t.Errorf("%s priority = %d, want %d", status, got, want)
		}
	}
	if err := deliver(t, f.env, "ntfy", `{"topic":"t1"}`, AnomalyMessage(AnomalyParams{Severity: "critical", Summary: "size"})); err != nil {
		t.Fatal(err)
	}
	if got := decodeNtfy(t, f.last(t)).Priority; got != 4 {
		t.Errorf("critical anomaly priority = %d", got)
	}
	// An override wins for every event; the UI sends numbers as strings.
	if err := deliver(t, f.env, "ntfy", `{"topic":"t1","priority":"5"}`, backupMsg(t, "completed")); err != nil {
		t.Fatal(err)
	}
	if got := decodeNtfy(t, f.last(t)).Priority; got != 5 {
		t.Errorf("override priority = %d", got)
	}
	// An invalid stored override is left out rather than failing the send.
	if err := deliver(t, f.env, "ntfy", `{"topic":"t1","priority":"9"}`, backupMsg(t, "failed")); err != nil {
		t.Fatal(err)
	}
	if got := decodeNtfy(t, f.last(t)).Priority; got != 4 {
		t.Errorf("invalid override priority = %d", got)
	}
}

func TestNtfyAuthentication(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.example.com": "203.0.113.10"}, http.StatusOK, ntfyOK, "application/json")
	cfg := `{"server_url":"https://ntfy.example.com","topic":"t1","token":"tk_AgQdq7mVBoFD37zQVN29RhuMzNIz2"}`
	if err := deliver(t, f.env, "ntfy", cfg, TestMessage()); err != nil {
		t.Fatal(err)
	}
	if got := f.last(t).Header.Get("Authorization"); got != "Bearer tk_AgQdq7mVBoFD37zQVN29RhuMzNIz2" {
		t.Fatalf("bearer = %q", got)
	}
	cfg = `{"server_url":"https://ntfy.example.com","topic":"t1","username":"vault","password":"fakepassword"}`
	if err := deliver(t, f.env, "ntfy", cfg, TestMessage()); err != nil {
		t.Fatal(err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("vault:fakepassword"))
	if got := f.last(t).Header.Get("Authorization"); got != want {
		t.Fatalf("basic = %q, want %q", got, want)
	}
	if q := f.last(t).Query; q != "" {
		t.Fatalf("credentials must not travel in the query string: %q", q)
	}
}

func TestNtfyServerUnderASubPath(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"nas.lan": "192.168.1.20"}, http.StatusOK, ntfyOK, "application/json")
	if err := deliver(t, f.env, "ntfy", `{"server_url":"http://nas.lan:8080/ntfy/","topic":"t1"}`, TestMessage()); err != nil {
		t.Fatal(err)
	}
	if p := f.last(t).Path; p != "/ntfy/" {
		t.Fatalf("path = %q", p)
	}
	if got := Warnings("ntfy", Config{"server_url": "http://nas.lan:8080/ntfy/"}); len(got) != 1 || got[0] != "plaintext_lan" {
		t.Fatalf("warnings = %v", got)
	}
}

func TestNtfyRefusesPlaintextToPublicAndBlockedHosts(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.example.com": "203.0.113.10", "meta.example.com": "169.254.169.254"}, http.StatusOK, ntfyOK, "application/json")
	err := deliver(t, f.env, "ntfy", `{"server_url":"http://ntfy.example.com","topic":"t1","token":"tk_secret_value"}`, TestMessage())
	if !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Fatalf("plain http to a public host: %v", err)
	}
	err = deliver(t, f.env, "ntfy", `{"server_url":"https://meta.example.com","topic":"t1"}`, TestMessage())
	if !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Fatalf("metadata host: %v", err)
	}
	if f.count() != 0 {
		t.Fatal("a refused destination was contacted")
	}
}

func TestNtfyErrorCarriesReasonButNoSecret(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.example.com": "203.0.113.10"}, http.StatusForbidden,
		`{"code":40301,"http":403,"error":"forbidden tk_leakytoken123","link":"https://ntfy.sh/docs/publish/#authentication"}`, "application/json")
	err := deliver(t, f.env, "ntfy", `{"server_url":"https://ntfy.example.com","topic":"t1","token":"tk_leakytoken123"}`, TestMessage())
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "tk_leakytoken123") || strings.Contains(err.Error(), "ntfy.example.com") {
		t.Fatalf("error leaks: %v", err)
	}
}

func TestNtfyValidate(t *testing.T) {
	p, ok := LookupProvider("ntfy")
	if !ok {
		t.Fatal("ntfy is not registered")
	}
	valid := []Config{
		{"topic": "vault-alerts"},
		{"server_url": "https://ntfy.example.com", "topic": "a_b-C9", "token": "tk_x"},
		{"server_url": "http://192.168.1.5:8080", "topic": "t", "username": "u", "password": "p", "priority": "1"},
		{"topic": "t", "token": "vault-sealed:v1:abc"},
	}
	for _, c := range valid {
		if err := p.Validate(c); err != nil {
			t.Errorf("Validate(%v) = %v", c, err)
		}
	}
	invalid := map[string]Config{
		"missing topic":     {},
		"bad topic":         {"topic": "has space"},
		"long topic":        {"topic": strings.Repeat("a", 65)},
		"bad scheme":        {"topic": "t", "server_url": "ftp://ntfy.example.com"},
		"login in url":      {"topic": "t", "server_url": "https://u:p@ntfy.example.com"},
		"query in url":      {"topic": "t", "server_url": "https://ntfy.example.com/?auth=x"},
		"loopback":          {"topic": "t", "server_url": "http://127.0.0.1"},
		"public plain http": {"topic": "t", "server_url": "http://8.8.8.8"},
		"token and login":   {"topic": "t", "token": "tk", "username": "u", "password": "p"},
		"password alone":    {"topic": "t", "password": "p"},
		"username alone":    {"topic": "t", "username": "u"},
		"priority range":    {"topic": "t", "priority": "6"},
		"priority text":     {"topic": "t", "priority": "high"},
		"token newline":     {"topic": "t", "token": "tk\nX-Evil: 1"},
	}
	for name, c := range invalid {
		if err := p.Validate(c); err == nil {
			t.Errorf("%s: Validate(%v) accepted", name, c)
		}
	}
	if got := p.DestinationFields(); len(got) != 1 || got[0] != "server_url" {
		t.Fatalf("DestinationFields = %v", got)
	}
}

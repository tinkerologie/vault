package notify

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestConfigIntAcceptsFormStringsAndJSONNumbers(t *testing.T) {
	cfg := Config{"s": " 7 ", "f": float64(3), "frac": 1.5, "huge": 1e12, "text": "x", "blank": "", "bool": true}
	cases := []struct {
		key    string
		n      int
		ok     bool
		hasErr bool
	}{
		{"s", 7, true, false},
		{"f", 3, true, false},
		{"frac", 0, true, true},
		{"huge", 0, true, true},
		{"text", 0, true, true},
		{"blank", 0, false, false},
		{"missing", 0, false, false},
		{"bool", 0, true, true},
	}
	for _, c := range cases {
		n, ok, err := cfg.Int(c.key)
		if n != c.n || ok != c.ok || (err != nil) != c.hasErr {
			t.Errorf("Int(%s) = %d %v %v", c.key, n, ok, err)
		}
	}
}

func TestTruncateBytesKeepsValidUTF8(t *testing.T) {
	if got := truncateBytes("short", 10); got != "short" {
		t.Fatalf("got %q", got)
	}
	got := truncateBytes(strings.Repeat("é", 10), 9) // 2 bytes each
	if !utf8.ValidString(got) || len(got) > 9 || !strings.HasSuffix(got, "…") {
		t.Fatalf("got %q (%d bytes)", got, len(got))
	}
}

func TestNtfyCapsLongMessages(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.sh": "159.203.148.75"}, http.StatusOK, ntfyOK, "application/json")
	m := TestMessage()
	m.Body = strings.Repeat("ü", 5000)
	if err := deliver(t, f.env, "ntfy", `{"topic":"t1"}`, m); err != nil {
		t.Fatal(err)
	}
	p := decodeNtfy(t, f.last(t))
	if len(p.Message) > 4096 || !utf8.ValidString(p.Message) {
		t.Fatalf("message is %d bytes", len(p.Message))
	}
}

// Send checks the settings it can't do without, so a stored channel missing
// them fails cleanly without contacting anything.
func TestPushSendsRefuseMissingEssentials(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"h.example": "203.0.113.5"}, http.StatusOK, "", "")
	for typ, cfg := range map[string]string{
		"ntfy":     `{"topic":"bad topic"}`,
		"gotify":   `{"server_url":"https://h.example"}`,
		"pushover": `{"token":"x"}`,
		"slack":    `{"webhook_url":"https://example.com/x"}`,
		"telegram": `{"token":"nope","chat_id":"1"}`,
		"webhook":  `{"webhook_url":"ftp://h.example/x"}`,
	} {
		if err := deliver(t, f.env, typ, cfg, TestMessage()); err == nil {
			t.Errorf("%s sent with %s", typ, cfg)
		}
	}
	if err := deliver(t, f.env, "telegram", `{"token":"`+telegramToken+`","chat_id":"not a chat"}`, TestMessage()); err == nil {
		t.Error("telegram sent without a chat")
	}
	if err := deliver(t, f.env, "telegram", `{"token":"`+telegramToken+`","chat_id":"99999999999999999999"}`, TestMessage()); err == nil {
		t.Error("telegram sent to an out-of-range chat")
	}
	if err := deliver(t, f.env, "gotify", `{"server_url":"::bad","token":"t"}`, TestMessage()); err == nil {
		t.Error("gotify sent to a bad URL")
	}
	if err := deliver(t, f.env, "ntfy", `{"server_url":"::bad","topic":"t"}`, TestMessage()); err == nil {
		t.Error("ntfy sent to a bad URL")
	}
	if f.count() != 0 {
		t.Fatal("a provider was contacted")
	}
}

func TestPushProvidersRespectCancellation(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"ntfy.sh": "159.203.148.75"}, http.StatusOK, ntfyOK, "application/json")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Deliver(ctx, f.env, "ntfy", `{"topic":"t1"}`, TestMessage()); err == nil {
		t.Fatal("a cancelled delivery succeeded")
	}
}

func TestProviderReasonsIgnoreUnusableBodies(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"push.example.de": "203.0.113.20"}, http.StatusInternalServerError, "<html>oops</html>", "text/html")
	err := deliver(t, f.env, "gotify", gotifyCfg(""), TestMessage())
	if err == nil || strings.Contains(err.Error(), "oops") || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v", err)
	}
	f.respond(http.StatusBadRequest, `{"errorDescription":"  multi\nline\treason  ","error":"Bad Request"}`)
	err = deliver(t, f.env, "gotify", gotifyCfg(""), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "(multi line reason)") {
		t.Fatalf("err = %v", err)
	}
	f.respond(http.StatusBadRequest, `{"errorDescription":"","error":"Bad Request"}`)
	if err = deliver(t, f.env, "gotify", gotifyCfg(""), TestMessage()); err == nil || !strings.Contains(err.Error(), "(Bad Request)") {
		t.Fatalf("fallback key err = %v", err)
	}
	// Slack with no response at all (transport failure) has no reason.
	if slackReason(nil) != "" || reasonFrom(nil, "x") != "" {
		t.Fatal("nil response produced a reason")
	}
}

func TestPlainBodyAndEnvelopeDefaults(t *testing.T) {
	m := Message{Subject: "same", Body: "same", Fields: []Field{{Name: "A", Value: "1"}}}
	if got := plainBody(m); got != "same\nA: 1" {
		t.Fatalf("plainBody = %q", got)
	}
	if got := plainBody(Message{}); got != "" {
		t.Fatalf("empty = %q", got)
	}
	env := webhookEnvelope(Message{Event: EventRestoreSuccess, Severity: SeveritySuccess, Source: "plex"})
	if env.Job != nil || env.Fields == nil || env.Timestamp == "" {
		t.Fatalf("envelope = %+v", env)
	}
	if _, err := time.Parse(time.RFC3339, env.Timestamp); err != nil {
		t.Fatal(err)
	}
	// Untitled messages still get a title on providers that need one.
	if p := slackPayload(Message{}); p.Blocks[0].Text.Text != "Vault" {
		t.Fatalf("slack header = %q", p.Blocks[0].Text.Text)
	}
	if got := telegramText(Message{}); got != "<b>Vault</b>" {
		t.Fatalf("telegram = %q", got)
	}
	if v := pushoverValues(Config{}, Message{}); v.Get("title") != "Vault" || v.Has("timestamp") {
		t.Fatalf("pushover = %v", v)
	}
}

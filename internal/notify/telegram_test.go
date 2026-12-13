package notify

import (
	"encoding/json"
	"html"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	// Telegram's documentation example token, split so secret scanners do
	// not mistake the fixture for a real bot token.
	telegramToken = "123456789:" + "AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw"
	telegramOK    = `{"ok":true,"result":{"message_id":42,"from":{"id":123456789,"is_bot":true,"first_name":"Vault"},"chat":{"id":-1001234567890,"title":"Ops","type":"supergroup"},"date":1765600000,"text":"t"}}`
)

var telegramHosts = map[string]string{"api.telegram.org": "149.154.167.220"}

type telegramBody struct {
	ChatID             any    `json:"chat_id"`
	MessageThreadID    *int64 `json:"message_thread_id"`
	Text               string `json:"text"`
	ParseMode          string `json:"parse_mode"`
	LinkPreviewOptions struct {
		IsDisabled bool `json:"is_disabled"`
	} `json:"link_preview_options"`
}

func telegramCfg(extra string) string {
	return `{"token":"` + telegramToken + `","chat_id":"-1001234567890"` + extra + `}`
}

func decodeTelegram(t *testing.T, r recordedRequest) telegramBody {
	t.Helper()
	var b telegramBody
	dec := json.NewDecoder(strings.NewReader(string(r.Body)))
	dec.UseNumber()
	if err := dec.Decode(&b); err != nil {
		t.Fatalf("telegram body: %v", err)
	}
	return b
}

func TestTelegramSendsEscapedHTMLToForumTopic(t *testing.T) {
	f := newFakeProvider(t, telegramHosts, http.StatusOK, telegramOK, "application/json")
	if err := deliver(t, f.env, "telegram", telegramCfg(`,"message_thread_id":"77"`), backupMsg(t, "failed")); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Method != http.MethodPost || r.Path != "/bot"+telegramToken+"/sendMessage" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %s %s %s", r.Method, r.Path, r.Header.Get("Content-Type"))
	}
	b := decodeTelegram(t, r)
	if b.ParseMode != "HTML" || !b.LinkPreviewOptions.IsDisabled {
		t.Fatalf("parse mode = %q preview = %+v", b.ParseMode, b.LinkPreviewOptions)
	}
	if n, ok := b.ChatID.(json.Number); !ok || n.String() != "-1001234567890" {
		t.Fatalf("chat_id = %#v, want the number", b.ChatID)
	}
	if b.MessageThreadID == nil || *b.MessageThreadID != 77 {
		t.Fatalf("message_thread_id = %v", b.MessageThreadID)
	}
	if !strings.Contains(b.Text, "Nightly &lt;Apps&gt; &amp; DBs") || strings.Contains(b.Text, "<Apps>") {
		t.Fatalf("text is not escaped: %q", b.Text)
	}
	if !strings.HasPrefix(b.Text, "<b>") || !strings.Contains(b.Text, "<b>Failed Items:</b> plex") {
		t.Fatalf("text = %q", b.Text)
	}
	// Only Vault's own tags remain once escaped text is accounted for.
	stripped := strings.NewReplacer("<b>", "", "</b>", "", "<i>", "", "</i>", "").Replace(b.Text)
	if strings.ContainsAny(stripped, "<>") {
		t.Fatalf("unexpected markup: %q", b.Text)
	}
}

func TestTelegramChannelUsernameAndNoThread(t *testing.T) {
	f := newFakeProvider(t, telegramHosts, http.StatusOK, telegramOK, "application/json")
	if err := deliver(t, f.env, "telegram", `{"token":"`+telegramToken+`","chat_id":"@vault_alerts"}`, TestMessage()); err != nil {
		t.Fatal(err)
	}
	b := decodeTelegram(t, f.last(t))
	if b.ChatID != "@vault_alerts" || b.MessageThreadID != nil {
		t.Fatalf("chat_id = %#v thread = %v", b.ChatID, b.MessageThreadID)
	}
}

func TestTelegramKeepsTextWithinLimit(t *testing.T) {
	f := newFakeProvider(t, telegramHosts, http.StatusOK, telegramOK, "application/json")
	m := TestMessage()
	m.Title = strings.Repeat("&", 500)
	m.Body = strings.Repeat("<", 6000)
	for i := 0; i < 30; i++ {
		m.Fields = append(m.Fields, Field{Name: strings.Repeat("n", 200), Value: strings.Repeat(">", 900)})
	}
	if err := deliver(t, f.env, "telegram", telegramCfg(""), m); err != nil {
		t.Fatal(err)
	}
	b := decodeTelegram(t, f.last(t))
	// The 4,096-character limit applies after entity parsing: count the text
	// a reader sees, with tags removed and entities decoded.
	visible := html.UnescapeString(strings.NewReplacer("<b>", "", "</b>", "", "<i>", "", "</i>", "").Replace(b.Text))
	if n := utf8.RuneCountInString(visible); n > 4096 || n == 0 {
		t.Fatalf("visible text = %d characters", n)
	}
	if strings.Contains(b.Text, "&a…") || strings.Contains(b.Text, "&l…") || strings.Contains(b.Text, "&g…") {
		t.Fatalf("an entity was cut: %q", b.Text[len(b.Text)-40:])
	}
}

func TestTelegramErrorsNeverCarryTheBotToken(t *testing.T) {
	f := newFakeProvider(t, telegramHosts, http.StatusBadRequest,
		`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`, "application/json")
	err := deliver(t, f.env, "telegram", telegramCfg(""), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("err = %v", err)
	}
	f.respond(http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized `+telegramToken+`"}`)
	err = deliver(t, f.env, "telegram", telegramCfg(""), TestMessage())
	if err == nil || strings.Contains(err.Error(), telegramToken) || strings.Contains(err.Error(), "AAHdqTcv") {
		t.Fatalf("err = %v", err)
	}
	// A transport failure produces a *url.Error that holds the request URL,
	// and with it the token; it must be stripped.
	broken := newFakeProvider(t, map[string]string{"unrelated.example": "203.0.113.1"}, http.StatusOK, telegramOK, "application/json")
	err = deliver(t, broken.env, "telegram", telegramCfg(""), TestMessage())
	if err == nil || strings.Contains(err.Error(), telegramToken) || strings.Contains(err.Error(), "AAHdqTcv") || strings.Contains(err.Error(), "/bot") {
		t.Fatalf("transport err = %v", err)
	}
	// A 200 with ok:false is still a failure.
	f.respond(http.StatusOK, `{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked from the supergroup chat"}`)
	err = deliver(t, f.env, "telegram", telegramCfg(""), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "bot was kicked") {
		t.Fatalf("ok:false err = %v", err)
	}
}

func TestTelegramValidate(t *testing.T) {
	p, ok := LookupProvider("telegram")
	if !ok {
		t.Fatal("telegram is not registered")
	}
	for _, c := range []Config{
		{"token": telegramToken, "chat_id": "-1001234567890"},
		{"token": telegramToken, "chat_id": "123456", "message_thread_id": "4"},
		{"token": telegramToken, "chat_id": "@vault_alerts"},
		{"token": sealedValue, "chat_id": "1"},
		{"token": telegramToken, "chat_id": "-9223372036854775808"},
	} {
		if err := p.Validate(c); err != nil {
			t.Errorf("Validate(%v) = %v", c, err)
		}
	}
	for name, c := range map[string]Config{
		"no token":      {"chat_id": "1"},
		"bad token":     {"token": "not-a-token", "chat_id": "1"},
		"token slash":   {"token": "123:abc/../../x", "chat_id": "1"},
		"no chat":       {"token": telegramToken},
		"bad chat":      {"token": telegramToken, "chat_id": "chat one"},
		"bad username":  {"token": telegramToken, "chat_id": "@a"},
		"thread zero":   {"token": telegramToken, "chat_id": "1", "message_thread_id": "0"},
		"thread text":   {"token": telegramToken, "chat_id": "1", "message_thread_id": "general"},
		"thread number": {"token": telegramToken, "chat_id": "1", "message_thread_id": 1.5},
		"chat overflow": {"token": telegramToken, "chat_id": "99999999999999999999"},
		"chat min-1":    {"token": telegramToken, "chat_id": "-9223372036854775809"},
	} {
		if err := p.Validate(c); err == nil {
			t.Errorf("%s: accepted %v", name, c)
		}
	}
	if got := p.DestinationFields(); got == nil || len(got) != 0 {
		t.Fatalf("DestinationFields = %#v", got)
	}
}

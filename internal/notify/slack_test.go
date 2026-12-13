package notify

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const slackHook = "https://hooks.slack.com/services/T00000000/B00000000/" + "XXXXXXXXXXXXXXXXXXXXXXXX"

var slackHosts = map[string]string{"hooks.slack.com": "34.226.36.50"}

type slackText struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Emoji bool   `json:"emoji"`
}

type slackBlockBody struct {
	Type     string      `json:"type"`
	Text     *slackText  `json:"text"`
	Fields   []slackText `json:"fields"`
	Elements []slackText `json:"elements"`
}

type slackBody struct {
	Text   string           `json:"text"`
	Blocks []slackBlockBody `json:"blocks"`
}

func decodeSlack(t *testing.T, r recordedRequest) slackBody {
	t.Helper()
	var b slackBody
	if err := json.Unmarshal(r.Body, &b); err != nil {
		t.Fatalf("slack body: %v", err)
	}
	return b
}

func TestSlackSendsBlockKitWithFallbackText(t *testing.T) {
	// Slack answers a successful post with a plain-text "ok".
	f := newFakeProvider(t, slackHosts, http.StatusOK, "ok", "text/html")
	if err := deliver(t, f.env, "slack", `{"webhook_url":"`+slackHook+`"}`, backupMsg(t, "partial")); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Method != http.MethodPost || r.Path != "/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXXXXXX" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %s %s %s", r.Method, r.Path, r.Header.Get("Content-Type"))
	}
	b := decodeSlack(t, r)
	if !strings.Contains(b.Text, "Backup Partially Completed") || !strings.Contains(b.Text, "Nightly &lt;Apps&gt; &amp; DBs") {
		t.Fatalf("fallback text = %q", b.Text)
	}
	if len(b.Blocks) < 3 || b.Blocks[0].Type != "header" || b.Blocks[0].Text.Type != "plain_text" {
		t.Fatalf("blocks = %+v", b.Blocks)
	}
	var fields []slackText
	for _, blk := range b.Blocks {
		fields = append(fields, blk.Fields...)
	}
	found := false
	for _, fl := range fields {
		if fl.Type != "mrkdwn" {
			t.Fatalf("field type = %q", fl.Type)
		}
		found = found || fl.Text == "*Failed Items*\nplex"
	}
	if !found {
		t.Fatalf("fields = %+v", fields)
	}
	if last := b.Blocks[len(b.Blocks)-1]; last.Type != "context" || len(last.Elements) == 0 {
		t.Fatalf("context block = %+v", last)
	}
}

func TestSlackRespectsBlockKitLimits(t *testing.T) {
	f := newFakeProvider(t, slackHosts, http.StatusOK, "ok", "text/html")
	m := TestMessage()
	m.Title = strings.Repeat("H", 300)
	m.Body = strings.Repeat("b", 5000)
	m.Fields = nil
	for i := 0; i < 14; i++ {
		m.Fields = append(m.Fields, Field{Name: "N", Value: strings.Repeat("v", 2500)})
	}
	if err := deliver(t, f.env, "slack", `{"webhook_url":"`+slackHook+`"}`, m); err != nil {
		t.Fatal(err)
	}
	b := decodeSlack(t, f.last(t))
	if n := len([]rune(b.Blocks[0].Text.Text)); n > 150 {
		t.Errorf("header = %d characters", n)
	}
	for _, blk := range b.Blocks {
		if blk.Text != nil && len([]rune(blk.Text.Text)) > 3000 {
			t.Errorf("%s text = %d characters", blk.Type, len([]rune(blk.Text.Text)))
		}
		if len(blk.Fields) > 10 {
			t.Errorf("section has %d fields", len(blk.Fields))
		}
		for _, fl := range blk.Fields {
			if len([]rune(fl.Text)) > 2000 {
				t.Errorf("field = %d characters", len([]rune(fl.Text)))
			}
		}
	}
	if len(b.Blocks) > 50 {
		t.Errorf("%d blocks", len(b.Blocks))
	}
}

func TestSlackErrorNamesSlackCodeWithoutWebhook(t *testing.T) {
	f := newFakeProvider(t, slackHosts, http.StatusNotFound, "no_service", "text/html")
	err := deliver(t, f.env, "slack", `{"webhook_url":"`+slackHook+`"}`, TestMessage())
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), "no_service") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "XXXXXXXX") || strings.Contains(err.Error(), "hooks.slack.com") {
		t.Fatalf("error leaks the webhook: %v", err)
	}
	// Arbitrary body text is not echoed.
	f.respond(http.StatusBadRequest, "<html>proxy says "+slackHook+"</html>")
	err = deliver(t, f.env, "slack", `{"webhook_url":"`+slackHook+`"}`, TestMessage())
	if err == nil || strings.Contains(err.Error(), "proxy") || strings.Contains(err.Error(), "XXXXXXXX") {
		t.Fatalf("err = %v", err)
	}
}

func TestSlackValidate(t *testing.T) {
	p, ok := LookupProvider("slack")
	if !ok {
		t.Fatal("slack is not registered")
	}
	for _, c := range []Config{
		{"webhook_url": slackHook},
		{"webhook_url": sealedValue},
	} {
		if err := p.Validate(c); err != nil {
			t.Errorf("Validate(%v) = %v", c, err)
		}
	}
	for name, raw := range map[string]string{
		"missing":       "",
		"http":          "http://hooks.slack.com/services/T0/B0/x",
		"other host":    "https://hooks.slack.com.evil.example/services/T0/B0/x",
		"other port":    "https://hooks.slack.com:8443/services/T0/B0/x",
		"workflow path": "https://hooks.slack.com/triggers/T0/1/x",
		"short path":    "https://hooks.slack.com/services/T0/B0",
		"query":         "https://hooks.slack.com/services/T0/B0/x?y=1",
		"login":         "https://u:p@hooks.slack.com/services/T0/B0/x",
	} {
		if err := p.Validate(Config{"webhook_url": raw}); err == nil {
			t.Errorf("%s: accepted %q", name, raw)
		}
	}
	if got := p.DestinationFields(); got == nil || len(got) != 0 {
		t.Fatalf("DestinationFields = %#v", got)
	}
}

func TestTruncateEscapedNeverSplitsAnEntity(t *testing.T) {
	if got := truncateEscaped("ab&amp;cd", 5); got != "ab…" {
		t.Fatalf("got %q", got)
	}
	if got := truncateEscaped("a&lt;b", 99); got != "a&lt;b" {
		t.Fatalf("got %q", got)
	}
	if got := truncateEscaped("a&lt;bcdef", 7); got != "a&lt;b…" {
		t.Fatalf("got %q", got)
	}
}

func TestSlackCapsMessagesAtFiftyBlocks(t *testing.T) {
	f := newFakeProvider(t, slackHosts, http.StatusOK, "ok", "text/html")
	m := TestMessage()
	m.Fields = nil
	for i := range 600 {
		m.Fields = append(m.Fields, Field{Name: "Item", Value: strconv.Itoa(i)})
	}
	if err := deliver(t, f.env, "slack", `{"webhook_url":"`+slackHook+`"}`, m); err != nil {
		t.Fatal(err)
	}
	b := decodeSlack(t, f.last(t))
	if len(b.Blocks) > 50 {
		t.Fatalf("%d blocks, Slack allows 50", len(b.Blocks))
	}
	if b.Blocks[0].Type != "header" || b.Blocks[len(b.Blocks)-1].Type != "context" {
		t.Fatalf("header or footer dropped: first %s, last %s", b.Blocks[0].Type, b.Blocks[len(b.Blocks)-1].Type)
	}
	shown := 0
	var last slackText
	for _, blk := range b.Blocks {
		if len(blk.Fields) > 10 {
			t.Fatalf("section has %d fields", len(blk.Fields))
		}
		shown += len(blk.Fields)
		if len(blk.Fields) > 0 {
			last = blk.Fields[len(blk.Fields)-1]
		}
	}
	// The last visible field says how many were left out.
	if want := "…and " + strconv.Itoa(600-shown+1) + " more fields"; last.Text != want {
		t.Fatalf("last field = %q, want %q (shown %d)", last.Text, want, shown)
	}
}

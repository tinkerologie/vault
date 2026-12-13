package notify

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Gotify answers POST /message with the created message.
const gotifyOK = `{"id":25,"appid":5,"message":"m","title":"t","priority":8,"date":"2026-12-13T10:00:00Z"}`

type gotifyBody struct {
	Title    string         `json:"title"`
	Message  string         `json:"message"`
	Priority *int           `json:"priority"`
	Extras   map[string]any `json:"extras"`
}

const gotifyToken = "AvKcy9o-yvVhyKd"

func gotifyCfg(extra string) string {
	return `{"server_url":"https://push.example.de/gotify/","token":"` + gotifyToken + `"` + extra + `}`
}

func TestGotifySendsTokenInHeaderOnly(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"push.example.de": "203.0.113.20"}, http.StatusOK, gotifyOK, "application/json")
	if err := deliver(t, f.env, "gotify", gotifyCfg(""), backupMsg(t, "failed")); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Method != http.MethodPost || r.Path != "/gotify/message" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("request = %s %s %s", r.Method, r.Path, r.Header.Get("Content-Type"))
	}
	if r.Header.Get("X-Gotify-Key") != gotifyToken {
		t.Fatalf("X-Gotify-Key = %q", r.Header.Get("X-Gotify-Key"))
	}
	if r.Query != "" || strings.Contains(string(r.Body), gotifyToken) {
		t.Fatalf("token leaked outside the header: query %q body %s", r.Query, r.Body)
	}
	var b gotifyBody
	if err := json.Unmarshal(r.Body, &b); err != nil {
		t.Fatal(err)
	}
	if b.Priority == nil || *b.Priority != 8 || !strings.Contains(b.Title, "Backup Failed") || !strings.Contains(b.Message, "Failed Items: plex") {
		t.Fatalf("body = %+v", b)
	}
	display, _ := b.Extras["client::display"].(map[string]any)
	if display["contentType"] != "text/plain" {
		t.Fatalf("extras = %v", b.Extras)
	}
}

func TestGotifyPriorityMappingAndOverride(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"push.example.de": "203.0.113.20"}, http.StatusOK, gotifyOK, "application/json")
	cases := []struct {
		cfg  string
		msg  Message
		want int
	}{
		{gotifyCfg(""), backupMsg(t, "completed"), 2},
		{gotifyCfg(""), backupMsg(t, "partial"), 5},
		{gotifyCfg(""), backupMsg(t, "failed"), 8},
		{gotifyCfg(""), TestMessage(), 4},
		{gotifyCfg(`,"priority":"10"`), backupMsg(t, "completed"), 10},
		{gotifyCfg(`,"priority":0`), backupMsg(t, "failed"), 0},
		{gotifyCfg(`,"priority":"11"`), backupMsg(t, "failed"), 8},
	}
	for _, c := range cases {
		if err := deliver(t, f.env, "gotify", c.cfg, c.msg); err != nil {
			t.Fatal(err)
		}
		var b gotifyBody
		_ = json.Unmarshal(f.last(t).Body, &b)
		if b.Priority == nil || *b.Priority != c.want {
			t.Errorf("%s %s: priority = %v, want %d", c.cfg, c.msg.Title, b.Priority, c.want)
		}
	}
}

func TestGotifyErrorUsesServerDescriptionWithoutToken(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"push.example.de": "203.0.113.20"}, http.StatusUnauthorized,
		`{"error":"Unauthorized","errorCode":401,"errorDescription":"you need to provide a valid access token or user credentials to access this api `+gotifyToken+`"}`, "application/json")
	err := deliver(t, f.env, "gotify", gotifyCfg(""), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "valid access token") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), gotifyToken) || strings.Contains(err.Error(), "push.example.de") {
		t.Fatalf("error leaks: %v", err)
	}
}

func TestGotifyOnTheLANOverPlainHTTP(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"gotify.lan": "10.0.0.8"}, http.StatusOK, gotifyOK, "application/json")
	cfg := `{"server_url":"http://gotify.lan","token":"` + gotifyToken + `"}`
	if err := deliver(t, f.env, "gotify", cfg, TestMessage()); err != nil {
		t.Fatal(err)
	}
	if got := f.last(t).Path; got != "/message" {
		t.Fatalf("path = %q", got)
	}
	if w := Warnings("gotify", Config{"server_url": "http://gotify.lan"}); len(w) != 1 {
		t.Fatalf("warnings = %v", w)
	}
}

func TestGotifyValidate(t *testing.T) {
	p, ok := LookupProvider("gotify")
	if !ok {
		t.Fatal("gotify is not registered")
	}
	for _, c := range []Config{
		{"server_url": "https://push.example.de", "token": gotifyToken},
		{"server_url": "http://10.0.0.8:8080/", "token": gotifyToken, "priority": "0"},
		{"server_url": "https://push.example.de", "token": "vault-sealed:v1:abc"},
	} {
		if err := p.Validate(c); err != nil {
			t.Errorf("Validate(%v) = %v", c, err)
		}
	}
	for name, c := range map[string]Config{
		"no server":      {"token": gotifyToken},
		"no token":       {"server_url": "https://push.example.de"},
		"token newline":  {"server_url": "https://push.example.de", "token": "a\nb"},
		"query":          {"server_url": "https://push.example.de/?token=x", "token": gotifyToken},
		"link-local":     {"server_url": "http://169.254.169.254", "token": gotifyToken},
		"priority range": {"server_url": "https://push.example.de", "token": gotifyToken, "priority": "11"},
		"priority neg":   {"server_url": "https://push.example.de", "token": gotifyToken, "priority": "-1"},
	} {
		if err := p.Validate(c); err == nil {
			t.Errorf("%s: accepted %v", name, c)
		}
	}
	if got := p.DestinationFields(); len(got) != 1 || got[0] != "server_url" {
		t.Fatalf("DestinationFields = %v", got)
	}
}

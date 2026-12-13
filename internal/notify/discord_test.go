package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/outbound"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

const testWebhook = "https://discord.com/api/webhooks/123456789/test-fixture-token"

// discordServer is a fake Discord webhook endpoint reached through the real
// outbound policy: discord.com resolves to a public address and must be
// contacted over https.
type discordServer struct {
	mu       sync.Mutex
	paths    []string
	payloads []DiscordPayload
	status   int
	body     string
	env      Env
}

func newDiscordServer(t *testing.T) *discordServer {
	t.Helper()
	s := &discordServer{status: http.StatusNoContent}
	srv := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request = %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		raw, _ := io.ReadAll(r.Body)
		var p DiscordPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Errorf("invalid JSON: %v", err)
		}
		s.mu.Lock()
		s.paths = append(s.paths, r.URL.Path)
		s.payloads = append(s.payloads, p)
		status, body := s.status, s.body
		s.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}), map[string]string{"discord.com": "162.159.128.233"})
	s.env = Env{Outbound: srv.Options()}
	return s
}

func (s *discordServer) last(t *testing.T) DiscordPayload {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.payloads) == 0 {
		t.Fatal("Discord received nothing")
	}
	return s.payloads[len(s.payloads)-1]
}

func discordConfig(extra string) string {
	return `{"webhook_url":"` + testWebhook + `"` + extra + `}`
}

func TestDiscordDeliversEmbed(t *testing.T) {
	s := newDiscordServer(t)
	msg, _ := BackupMessage(BackupOutcome{JobName: "Nightly", Status: "completed", Done: 2, SizeBytes: 2048})
	if err := Deliver(context.Background(), s.env, "discord", discordConfig(`,"bot_username":"Vault Bot","bot_avatar_url":"https://cdn.example/a.png"`), msg); err != nil {
		t.Fatal(err)
	}
	if s.paths[0] != "/api/webhooks/123456789/test-fixture-token" {
		t.Fatalf("path = %s", s.paths[0])
	}
	p := s.last(t)
	if p.Username != "Vault Bot" || p.AvatarURL != "https://cdn.example/a.png" || p.Content != "" {
		t.Fatalf("payload = %+v", p)
	}
	if p.AllowedMentions == nil || p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 || len(p.AllowedMentions.Roles) != 0 {
		t.Fatalf("mentions not locked down: %+v", p.AllowedMentions)
	}
	e := p.Embeds[0]
	if e.Title != "✅ Backup Completed" || e.Description != "Nightly" || e.Color != ColorSuccess || e.Timestamp == "" || e.Footer == nil || e.Footer.Text != "Vault Backup Manager" {
		t.Fatalf("embed = %+v", e)
	}
	if len(e.Fields) == 0 || e.Fields[0].Name != "Duration" || !e.Fields[0].Inline {
		t.Fatalf("fields = %+v", e.Fields)
	}
}

func TestDiscordMentionPolicy(t *testing.T) {
	s := newDiscordServer(t)
	ok, _ := BackupMessage(BackupOutcome{JobName: "j", Status: "completed"})
	bad, _ := BackupMessage(BackupOutcome{JobName: "j", Status: "failed"})
	for _, tc := range []struct {
		mentionOn string
		msg       Message
		want      bool
	}{
		{"failure", bad, true}, {"failure", ok, false}, {"always", ok, true}, {"never", bad, false}, {"", bad, false},
	} {
		cfg := discordConfig(`,"mention_role_id":"42","mention_on":"` + tc.mentionOn + `"`)
		if err := Deliver(context.Background(), s.env, "discord", cfg, tc.msg); err != nil {
			t.Fatal(err)
		}
		p := s.last(t)
		got := p.Content == "<@&42>" && len(p.AllowedMentions.Roles) == 1 && p.AllowedMentions.Roles[0] == "42"
		if got != tc.want || (!tc.want && p.Content != "") {
			t.Errorf("mention_on=%q severity=%s: content %q roles %v", tc.mentionOn, tc.msg.Severity, p.Content, p.AllowedMentions.Roles)
		}
	}
	if err := Deliver(context.Background(), s.env, "discord", discordConfig(`,"mention_role_id":"42","mention_on":"always"`), TestMessage()); err != nil {
		t.Fatal(err)
	}
	if p := s.last(t); p.Content != "" || p.Embeds[0].Description == "" {
		t.Fatalf("test message = %+v", p)
	}
}

func TestDiscordErrorsNeverLeakTheWebhook(t *testing.T) {
	s := newDiscordServer(t)
	s.status, s.body = http.StatusNotFound, `{"message": "Unknown Webhook", "code": 10015}`
	err := Deliver(context.Background(), s.env, "discord", discordConfig(""), TestMessage())
	var se *outbound.StatusError
	if !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "Unknown Webhook") {
		t.Fatalf("Discord's reason missing: %v", err)
	}
	if strings.Contains(err.Error(), "test-fixture-token") || strings.Contains(err.Error(), "webhooks/") {
		t.Fatalf("error leaks the webhook: %v", err)
	}
	s.body = `{"message":"echo https://discord.com/api/webhooks/123456789/test-fixture-token"}`
	if err := Deliver(context.Background(), s.env, "discord", discordConfig(""), TestMessage()); strings.Contains(err.Error(), "test-fixture-token") {
		t.Fatalf("echoed secret not redacted: %v", err)
	}
}

func TestDiscordUnreachableErrorIsSanitized(t *testing.T) {
	env := Env{Outbound: outbound.Options{Resolver: outboundtest.StaticResolver{}}}
	err := Deliver(context.Background(), env, "discord", discordConfig(""), TestMessage())
	if err == nil || strings.Contains(err.Error(), "test-fixture-token") {
		t.Fatalf("err = %v", err)
	}
}

func TestDiscordValidate(t *testing.T) {
	p := discordProvider{}
	sealed := `vault-sealed:v1:` + strings.Repeat("A", 40)
	for cfg, wantOK := range map[string]bool{
		discordConfig(""):                  true,
		`{"webhook_url":"` + sealed + `"}`: true,
		`{}`:                               false,
		`{"webhook_url":"https://evil.example/api/webhooks/1/t"}`:                                                   false,
		discordConfig(`,"bot_username":"` + strings.Repeat("n", 81) + `"`):                                          false,
		discordConfig(`,"bot_avatar_url":"javascript:alert(1)"`):                                                    false,
		discordConfig(`,"mention_role_id":"@everyone"`):                                                             false,
		discordConfig(`,"mention_on":"sometimes"`):                                                                  false,
		discordConfig(`,"mention_role_id":"123","mention_on":"failure","bot_avatar_url":"https://x.example/a.png"`): true,
	} {
		c, err := ParseConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Validate(c); (err == nil) != wantOK {
			t.Errorf("Validate(%s) = %v, want ok=%v", cfg, err, wantOK)
		}
	}
}

func TestDeliverRefusesLockedConfigAndUnknownTypes(t *testing.T) {
	locked := `{"webhook_url":"vault-sealed:v1:` + strings.Repeat("A", 40) + `"}`
	if err := Deliver(context.Background(), Env{}, "discord", locked, TestMessage()); !errors.Is(err, credentials.ErrLocked) {
		t.Fatalf("locked err = %v", err)
	}
	if err := Deliver(context.Background(), Env{}, "nope", "{}", TestMessage()); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("unknown err = %v", err)
	}
	if err := Deliver(context.Background(), Env{}, "discord", "[1]", TestMessage()); err == nil {
		t.Fatal("non-object config accepted")
	}
	if err := Deliver(context.Background(), Env{}, "discord", `{"webhook_url":"http://discord.com/api/webhooks/1/t"}`, TestMessage()); err == nil {
		t.Fatal("invalid config sent")
	}
}

func TestSanitizeSnowflake(t *testing.T) {
	for in, want := range map[string]string{"123": "123", " 42 ": "42", "": "", "12a": "", "<@&1>": "", strings.Repeat("1", 21): ""} {
		if got := sanitizeSnowflake(in); got != want {
			t.Errorf("sanitizeSnowflake(%q) = %q", in, got)
		}
	}
}

func TestProvidersAndWarnings(t *testing.T) {
	var types []string
	for _, p := range Providers() {
		types = append(types, p.Type)
	}
	if !slices.Contains(types, "discord") || !slices.Contains(types, "unraid") || !slices.IsSorted(types) {
		t.Fatalf("providers = %v", types)
	}
	if err := RegisterProvider(discordProvider{}); err == nil {
		t.Fatal("duplicate provider accepted")
	}
	if Warnings("discord", Config{"webhook_url": testWebhook}) != nil || Warnings("nope", nil) != nil {
		t.Fatal("unexpected warnings")
	}
	if got := Warnings("testonly-endpoint", Config{"server_url": "http://ntfy.lan"}); len(got) != 1 || got[0] != "plaintext_lan" {
		t.Fatalf("plaintext warning = %v", got)
	}
	if c, err := ParseConfig(""); err != nil || len(c) != 0 {
		t.Fatalf("empty config = %v, %v", c, err)
	}
	if Config(nil).String("x") != "" || (Config{"x": 3}).String("x") != "" {
		t.Fatal("String on missing or non-string field")
	}
}

// A saved channel with bad optional settings (from an upgrade, say) still
// sends: the bad settings are left out, as the pre-channel sender did.
func TestDiscordSendIgnoresInvalidOptionalSettings(t *testing.T) {
	s := newDiscordServer(t)
	cfg := discordConfig(`,"bot_username":"` + strings.Repeat("v", 100) + `","bot_avatar_url":"avatar.png","mention_role_id":"@Admins","mention_on":"sometimes"`)
	msg, _ := BackupMessage(BackupOutcome{JobName: "Nightly", Status: "failed"})
	if err := Deliver(context.Background(), s.env, "discord", cfg, msg); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	p := s.last(t)
	if p.AvatarURL != "" || p.Content != "" || len(p.AllowedMentions.Roles) != 0 || len([]rune(p.Username)) != 80 {
		t.Fatalf("payload = %+v", p)
	}
	// The webhook itself is still required.
	if err := Deliver(context.Background(), s.env, "discord", `{"webhook_url":"https://evil.example/api/webhooks/1/t"}`, msg); err == nil {
		t.Fatal("Deliver to a non-Discord host succeeded")
	}
}

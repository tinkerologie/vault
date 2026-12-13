package notify

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
)

// Anti-retargeting regression tests (ADR 0015): an edit that keeps a masked
// secret (sends the redaction marker back) must not move that secret to a
// new destination. Each push provider is checked through the same merge the
// API uses on PUT and on a draft test with an id.
func TestPushProvidersRefuseSecretRetargeting(t *testing.T) {
	m := credentials.RedactionMarker
	cases := []struct {
		name, typ, existing, incoming string
		refused                       bool
	}{
		{"ntfy: token to another server", "ntfy",
			`{"server_url":"https://ntfy.example.com","topic":"t","token":"tk_stored"}`,
			`{"server_url":"https://ntfy.evil.example","topic":"t","token":"` + m + `"}`, true},
		{"ntfy: password to another server", "ntfy",
			`{"server_url":"http://10.0.0.2","topic":"t","username":"u","password":"pw"}`,
			`{"server_url":"http://10.0.0.3","topic":"t","username":"u","password":"` + m + `"}`, true},
		{"ntfy: token from the default server to another", "ntfy",
			`{"topic":"t","token":"tk_stored"}`,
			`{"server_url":"https://ntfy.evil.example","topic":"t","token":"` + m + `"}`, true},
		{"ntfy: new topic on the same server", "ntfy",
			`{"server_url":"https://ntfy.example.com","topic":"t","token":"tk_stored"}`,
			`{"server_url":"https://NTFY.example.com:443/","topic":"other","priority":"5","token":"` + m + `"}`, false},
		{"gotify: token to another server", "gotify",
			`{"server_url":"https://push.example.de","token":"AppToken1"}`,
			`{"server_url":"https://push.evil.example","token":"` + m + `"}`, true},
		{"gotify: same server, new priority", "gotify",
			`{"server_url":"https://push.example.de","token":"AppToken1"}`,
			`{"server_url":"https://push.example.de/","priority":"9","token":"` + m + `"}`, false},
		{"pushover: keys stay on the fixed host", "pushover",
			`{"token":"` + pushoverAppToken + `","user_key":"` + pushoverUserKey + `"}`,
			`{"token":"` + m + `","user_key":"` + m + `","device":"phone"}`, false},
		{"slack: kept webhook", "slack",
			`{"webhook_url":"` + slackHook + `"}`,
			`{"webhook_url":"` + m + `"}`, false},
		{"telegram: kept token, new chat", "telegram",
			`{"token":"` + telegramToken + `","chat_id":"1"}`,
			`{"token":"` + m + `","chat_id":"2","message_thread_id":"3"}`, false},
		{"webhook: auth header and secret to another origin", "webhook",
			`{"webhook_url":"https://hooks.example.com/in","auth_header":"Bearer stored","secret":"0123456789abcdef"}`,
			`{"webhook_url":"https://evil.example/in","auth_header":"` + m + `","secret":"` + m + `"}`, true},
		{"webhook: secret alone to another port", "webhook",
			`{"webhook_url":"https://hooks.example.com/in","secret":"0123456789abcdef"}`,
			`{"webhook_url":"https://hooks.example.com:8443/in","secret":"` + m + `"}`, true},
		{"webhook: auth header to plain http on the same host", "webhook",
			`{"webhook_url":"https://hooks.example.com/in","auth_header":"Bearer stored"}`,
			`{"webhook_url":"http://hooks.example.com/in","auth_header":"` + m + `"}`, true},
		{"webhook: new path on the same origin", "webhook",
			`{"webhook_url":"https://hooks.zapier.com/hooks/catch/111/aaa/","auth_header":"Bearer stored","secret":"0123456789abcdef"}`,
			`{"webhook_url":"https://hooks.zapier.com/hooks/catch/999/zzz/","auth_header":"` + m + `","secret":"` + m + `"}`, true},
		{"webhook: URL retyped unchanged", "webhook",
			`{"webhook_url":"https://hooks.example.com/in?x=1","auth_header":"Bearer stored"}`,
			`{"webhook_url":"https://hooks.example.com/in?x=1","auth_header":"` + m + `"}`, false},
		{"slack: new webhook keeps nothing else", "slack",
			`{"webhook_url":"` + slackHook + `"}`,
			`{"webhook_url":"https://hooks.slack.com/services/T1/B1/other"}`, false},
		{"gotify: token to another app behind the same proxy", "gotify",
			`{"server_url":"https://proxy.example/gotify","token":"AppToken1"}`,
			`{"server_url":"https://proxy.example/otherapp","token":"` + m + `"}`, true},
		{"ntfy: token to another path on the same host", "ntfy",
			`{"server_url":"https://proxy.example/ntfy","topic":"t","token":"tk_stored"}`,
			`{"server_url":"https://proxy.example/","topic":"t","token":"` + m + `"}`, true},
		{"webhook: everything kept", "webhook",
			`{"webhook_url":"https://hooks.example.com/in","auth_header":"Bearer stored"}`,
			`{"webhook_url":"` + m + `","auth_header":"` + m + `"}`, false},
		{"webhook: everything re-entered", "webhook",
			`{"webhook_url":"https://hooks.example.com/in","auth_header":"Bearer stored"}`,
			`{"webhook_url":"https://elsewhere.example/in","auth_header":"Bearer new"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, ok := LookupProvider(c.typ)
			if !ok {
				t.Fatalf("%s is not registered", c.typ)
			}
			merged, err := credentials.MergeConfigEdit(false, p.DestinationFields(), c.incoming, c.existing)
			if c.refused {
				if !errors.Is(err, credentials.ErrSecretRetarget) {
					t.Fatalf("err = %v, merged = %s; want ErrSecretRetarget", err, merged)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if credentials.HasMarker(merged) {
				t.Fatalf("a marker survived the merge: %s", merged)
			}
			cfg, _ := ParseConfig(merged)
			if err := p.Validate(cfg); err != nil {
				t.Fatalf("merged config does not validate: %v", err)
			}
		})
	}
}

package notify

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A provider's error reply is redacted before it is shortened: a cut that
// lands inside an echoed secret would otherwise leave a prefix that exact
// redaction cannot match (Greptile #854 round 2).
func TestProviderReasonsRedactBeforeTruncating(t *testing.T) {
	longToken := "tk_" + strings.Repeat("s3cr3t", 33) // 201 characters
	// echo pads the reply so a cut at limit runes falls halfway into secret.
	echo := func(secret string, limit int) string {
		return strings.Repeat("x", limit-len(secret)/2-1) + " " + secret
	}
	cases := []struct {
		name, typ, config, body, secret string
		hosts                           map[string]string
	}{
		{name: "gotify", typ: "gotify", hosts: map[string]string{"push.example.de": "203.0.113.20"},
			config: `{"server_url":"https://push.example.de","token":"` + longToken + `"}`,
			body:   fmt.Sprintf(`{"error":"Unauthorized","errorCode":401,"errorDescription":%q}`, echo(longToken, 160)), secret: longToken},
		{name: "ntfy", typ: "ntfy", hosts: map[string]string{"ntfy.example.com": "203.0.113.10"},
			config: `{"server_url":"https://ntfy.example.com","topic":"t1","token":"` + longToken + `"}`,
			body:   fmt.Sprintf(`{"code":40101,"http":401,"error":%q}`, echo(longToken, 160)), secret: longToken},
		{name: "pushover", typ: "pushover", hosts: pushoverHosts, config: pushoverCfg(""),
			body: fmt.Sprintf(`{"status":0,"errors":[%q]}`, echo(pushoverAppToken, 160)), secret: pushoverAppToken},
		{name: "telegram", typ: "telegram", hosts: telegramHosts, config: telegramCfg(""),
			body: fmt.Sprintf(`{"ok":false,"error_code":401,"description":%q}`, echo(telegramToken, 160)), secret: telegramToken},
		{name: "discord", typ: "discord", hosts: map[string]string{"discord.com": "162.159.128.233"}, config: discordConfig(""),
			body: fmt.Sprintf(`{"message":%q}`, echo(testWebhook, 120)), secret: testWebhook},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProvider(t, tc.hosts, http.StatusUnauthorized, tc.body, "application/json")
			err := Deliver(context.Background(), f.env, tc.typ, tc.config, TestMessage())
			if err == nil {
				t.Fatal("expected an error")
			}
			if prefix := tc.secret[:len(tc.secret)/3]; strings.Contains(err.Error(), prefix) {
				t.Fatalf("error leaks a secret prefix: %v", err)
			}
			if !strings.Contains(err.Error(), "[redacted]") {
				t.Fatalf("the echoed secret was not redacted: %v", err)
			}
		})
	}
}

// A config that cannot be read back for its secrets yields no reason at all
// rather than an unredacted one.
func TestRedactTextDropsTextItCannotRedact(t *testing.T) {
	if got := redactText("echo secret-value", Config{"token": make(chan int)}); got != "" {
		t.Fatalf("redactText = %q", got)
	}
	if got := redactText("echo secret-value", Config{"token": "secret-value"}); got != "echo [redacted]" {
		t.Fatalf("redactText = %q", got)
	}
}

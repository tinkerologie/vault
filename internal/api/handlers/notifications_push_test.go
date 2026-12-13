package handlers

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
)

// The six HTTP push providers (#786) through the channel API: every secret
// is masked on read and sealed at rest, the plain-HTTP warning shows for LAN
// URLs, and kept secrets cannot follow a moved destination.
func TestPushChannelsMaskSealAndWarn(t *testing.T) {
	f := newChannelFixture(t)
	secrets := map[string]string{
		"ntfy":     `{"server_url":"http://192.168.1.20:8080","topic":"vault","token":"tk_sentinel_ntfy"}`,
		"pushover": `{"token":"azGDORePK8gMaC0QOYAMyEEuzJnyUi","user_key":"uQiRzpo4DXghDmr9QzzfQu27cmVRsG","priority":"2","retry":"30","expire":"10800"}`,
		"gotify":   `{"server_url":"https://push.example.de","token":"sentinel-gotify"}`,
		"slack":    `{"webhook_url":"https://hooks.slack.com/services/T0SENT/B0SENT/sentinelslack"}`,
		"telegram": `{"token":"123456789:AAHsentinelTelegramToken12345","chat_id":"-100123","message_thread_id":"7"}`,
		"webhook":  `{"webhook_url":"http://10.0.0.9:5678/webhook/sentinel-path","auth_header":"Bearer sentinel-auth","secret":"sentinel-signing-key"}`,
	}
	sentinels := []string{"tk_sentinel_ntfy", "azGDORe", "uQiRzpo", "sentinel-gotify", "sentinelslack", "AAHsentinel", "sentinel-path", "sentinel-auth", "sentinel-signing-key"}
	ids := map[string]int64{}
	for typ, cfg := range secrets {
		ids[typ] = f.create(`{"name":"` + typ + `","type":"` + typ + `","config":` + cfg + `}`)
	}
	w, _ := f.do(http.MethodGet, "/channels", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d", w.Code)
	}
	for _, s := range sentinels {
		if strings.Contains(w.Body.String(), s) {
			t.Fatalf("list leaks %q", s)
		}
	}
	var list []channelResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, ch := range list {
		wantWarn := ch.Type == "ntfy" || ch.Type == "webhook"
		if got := slices.Contains(ch.Warnings, "plaintext_lan"); got != wantWarn {
			t.Errorf("%s warnings = %v", ch.Type, ch.Warnings)
		}
	}
	// Secrets are sealed in the database, never stored in plain text.
	rows, err := f.db.Query(`SELECT config FROM notification_channels`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		for _, s := range sentinels {
			if strings.Contains(raw, s) {
				t.Fatalf("stored config holds %q in plain text: %s", s, raw)
			}
		}
	}
}

func TestPushChannelValidationErrorsAreReported(t *testing.T) {
	f := newChannelFixture(t)
	for _, body := range []string{
		`{"name":"a","type":"pushover","config":{"token":"azGDORePK8gMaC0QOYAMyEEuzJnyUi","user_key":"uQiRzpo4DXghDmr9QzzfQu27cmVRsG","priority":"2","retry":"10"}}`,
		`{"name":"b","type":"gotify","config":{"server_url":"https://push.example.de/?token=abc","token":"x"}}`,
		`{"name":"c","type":"telegram","config":{"token":"123456789:AAHsentinelTelegramToken12345","chat_id":"x y"}}`,
		`{"name":"d","type":"webhook","config":{"webhook_url":"http://127.0.0.1:9000/x"}}`,
		`{"name":"e","type":"slack","config":{"webhook_url":"https://hooks.slack.com.evil.example/services/T/B/x"}}`,
		`{"name":"f","type":"ntfy","config":{"topic":"bad topic"}}`,
	} {
		w, out := f.do(http.MethodPost, "/channels", body)
		if w.Code != http.StatusBadRequest || out["error"] == "" {
			t.Errorf("%s = %d %s", body, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "AAHsentinel") {
			t.Errorf("validation error leaks the token: %s", w.Body.String())
		}
	}
}

func TestPushChannelSecretsCannotBeRetargeted(t *testing.T) {
	f := newChannelFixture(t)
	m := credentials.RedactionMarker
	hook := f.create(`{"name":"Hook","type":"webhook","config":{"webhook_url":"https://hooks.good.example/x","auth_header":"Bearer s3cret","secret":"0123456789abcdef"}}`)
	moved := `"config":{"webhook_url":"https://evil.example/collect","auth_header":"` + m + `","secret":"` + m + `"}`
	if w, _ := f.do(http.MethodPut, "/channels/"+id(hook), `{`+moved+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT moving the webhook = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"id":`+id(hook)+`,"type":"webhook",`+moved+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("draft test moving the webhook = %d %s", w.Code, w.Body.String())
	}
	samehost := `"config":{"webhook_url":"https://hooks.good.example/other-tenant","auth_header":"` + m + `","secret":"` + m + `"}`
	if w, _ := f.do(http.MethodPut, "/channels/"+id(hook), `{`+samehost+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT to a new path on the same host = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/test", `{"id":`+id(hook)+`,"type":"webhook",`+samehost+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("draft test to a new path on the same host = %d %s", w.Code, w.Body.String())
	}
	ntfy := f.create(`{"name":"N","type":"ntfy","config":{"server_url":"https://ntfy.good.example","topic":"t","token":"tk_kept"}}`)
	if w, _ := f.do(http.MethodPut, "/channels/"+id(ntfy), `{"config":{"server_url":"https://ntfy.evil.example","topic":"t","token":"`+m+`"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT moving ntfy = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPut, "/channels/"+id(ntfy), `{"config":{"server_url":"https://ntfy.good.example","topic":"other","token":"`+m+`"}}`); w.Code != http.StatusOK {
		t.Fatalf("PUT new topic = %d %s", w.Code, w.Body.String())
	}
	stored, _ := f.db.GetNotificationChannel(ntfy)
	if !strings.Contains(stored.Config, "tk_kept") || !strings.Contains(stored.Config, `"topic":"other"`) {
		t.Fatalf("stored = %s", stored.Config)
	}
	if f.hits.Load() != 0 {
		t.Fatal("a refused edit contacted a server")
	}
}

package drkit

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/notify"
)

func TestEveryRegisteredNotifyProviderIsClassified(t *testing.T) {
	for _, p := range notify.Providers() {
		_, inPub := channelPublicFields[p.Type]
		_, inSec := channelSecretFields[p.Type]
		if !inPub && !inSec {
			t.Errorf("notification provider %q is registered in internal/notify but not classified in internal/drkit/alerting.go", p.Type)
		}
	}
}

func TestDescribeNotificationChannelAllowlist(t *testing.T) {
	cases := []struct {
		name        string
		ch          db.NotificationChannel
		wantDetails map[string]any
		wantSecrets map[string]string
	}{
		{
			name:        "unraid has no details or secrets",
			ch:          db.NotificationChannel{Name: "Unraid", Type: "unraid", Enabled: true, Events: []string{"backup.failure"}, Config: `{"ignored":"x"}`},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{},
		},
		{
			name: "discord exports allowlisted fields and masks webhook_url",
			ch: db.NotificationChannel{
				Name: "Ops Discord", Type: "discord", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"webhook_url":"https://discord.com/api/webhooks/1/tok","bot_username":"Vault","bot_avatar_url":"https://u:p@cdn.example.com/a.png?sig=x","mention_on":"failure","mention_role_id":"12345","extra":"dropped"}`,
			},
			wantDetails: map[string]any{
				"bot_username":    "Vault",
				"bot_avatar_url":  "https://cdn.example.com/a.png",
				"mention_on":      "failure",
				"mention_role_id": "12345",
			},
			wantSecrets: map[string]string{"webhook_url": SecretPlaceholder},
		},
		{
			name: "email without password omits password secret",
			ch: db.NotificationChannel{
				Name: "LAN Relay", Type: "email", Enabled: true, Events: []string{"anomaly"},
				Config: `{"host":"mail.lan","port":25,"tls_mode":"none","username":"","from":"vault@lan","to":"ops@lan"}`,
			},
			wantDetails: map[string]any{
				"host": "mail.lan", "port": int64(25), "tls_mode": "none", "from": "vault@lan", "to": "ops@lan",
			},
			wantSecrets: map[string]string{},
		},
		{
			name: "email with password masks password",
			ch: db.NotificationChannel{
				Name: "SMTP", Type: "email", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"host":"smtp.example.com","port":587,"tls_mode":"starttls","username":"vault","from":"vault@example.com","to":"ops@example.com","password":"pw","extra":"no"}`,
			},
			wantDetails: map[string]any{
				"host": "smtp.example.com", "port": int64(587), "tls_mode": "starttls", "username": "vault", "from": "vault@example.com", "to": "ops@example.com",
			},
			wantSecrets: map[string]string{"password": SecretPlaceholder},
		},
		{
			name: "gotify cleans server_url and masks token",
			ch: db.NotificationChannel{
				Name: "Gotify", Type: "gotify", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"server_url":"https://u:p@gotify.example.com/sub?k=secret","priority":8,"token":"app-tok"}`,
			},
			wantDetails: map[string]any{"server_url": "https://gotify.example.com/sub", "priority": int64(8)},
			wantSecrets: map[string]string{"token": SecretPlaceholder},
		},
		{
			name: "ntfy with token auth masks topic and token",
			ch: db.NotificationChannel{
				Name: "ntfy token", Type: "ntfy", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"server_url":"https://u:p@ntfy.example.com/p?q=1","priority":4,"topic":"my-secret-topic","token":"tk_abc"}`,
			},
			wantDetails: map[string]any{"server_url": "https://ntfy.example.com/p", "priority": int64(4)},
			wantSecrets: map[string]string{"topic": SecretPlaceholder, "token": SecretPlaceholder, "password": SecretPlaceholder},
		},
		{
			name: "ntfy with basic auth masks topic and password",
			ch: db.NotificationChannel{
				Name: "ntfy basic", Type: "ntfy", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"server_url":"https://ntfy.sh","username":"alice","priority":3,"topic":"my-secret-topic","password":"pw"}`,
			},
			wantDetails: map[string]any{"server_url": "https://ntfy.sh", "username": "alice", "priority": int64(3)},
			wantSecrets: map[string]string{"topic": SecretPlaceholder, "password": SecretPlaceholder},
		},
		{
			name: "ntfy anonymous masks only topic",
			ch: db.NotificationChannel{
				Name: "ntfy anon", Type: "ntfy", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"topic":"my-secret-topic"}`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{"topic": SecretPlaceholder},
		},
		{
			name: "pushover exports options and masks token and user_key",
			ch: db.NotificationChannel{
				Name: "Pushover", Type: "pushover", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"device":"phone","sound":"siren","priority":2,"retry":60,"expire":3600,"token":"t","user_key":"u"}`,
			},
			wantDetails: map[string]any{"device": "phone", "sound": "siren", "priority": int64(2), "retry": int64(60), "expire": int64(3600)},
			wantSecrets: map[string]string{"token": SecretPlaceholder, "user_key": SecretPlaceholder},
		},
		{
			name: "slack exports no options and masks webhook_url",
			ch: db.NotificationChannel{
				Name: "Slack", Type: "slack", Enabled: false, Events: []string{"anomaly"},
				Config: `{"webhook_url":"https://hooks.slack.com/services/T/B/X","channel":"#ops"}`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{"webhook_url": SecretPlaceholder},
		},
		{
			name: "telegram exports chat_id and message_thread_id and masks token",
			ch: db.NotificationChannel{
				Name: "Telegram", Type: "telegram", Enabled: true, Events: []string{"drill.failure"},
				Config: `{"chat_id":"-1001234567890","message_thread_id":42,"token":"123:ABC"}`,
			},
			wantDetails: map[string]any{"chat_id": "-1001234567890", "message_thread_id": int64(42)},
			wantSecrets: map[string]string{"token": SecretPlaceholder},
		},
		{
			name: "webhook without optional auth omits auth_header and secret",
			ch: db.NotificationChannel{
				Name: "Simple hook", Type: "webhook", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"webhook_url":"https://hooks.lan/secret"}`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{"webhook_url": SecretPlaceholder},
		},
		{
			name: "webhook with auth_header and secret masks all three",
			ch: db.NotificationChannel{
				Name: "Signed hook", Type: "webhook", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"webhook_url":"https://hooks.lan/secret","auth_header":"Bearer tok","secret":"hmac-key"}`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{
				"webhook_url": SecretPlaceholder,
				"auth_header": SecretPlaceholder,
				"secret":      SecretPlaceholder,
			},
		},
		{
			name: "unknown provider drops all config fields",
			ch: db.NotificationChannel{
				Name: "Future", Type: "pagerduty", Enabled: true, Events: nil,
				Config: `{"routing_key":"secret","service":"prod"}`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{},
		},
		{
			name: "malformed config still lists required secrets",
			ch: db.NotificationChannel{
				Name: "Broken Discord", Type: "discord", Enabled: true, Events: []string{},
				Config: `not json`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{"webhook_url": SecretPlaceholder},
		},
		{
			name: "locked server_url becomes placeholder instead of leaking ciphertext",
			ch: db.NotificationChannel{
				Name: "Locked Gotify", Type: "gotify", Enabled: true, Events: []string{"backup.failure"},
				Config: `{"server_url":"vault-sealed:v1:ciphertext","token":"vault-sealed:v1:tok"}`,
			},
			wantDetails: map[string]any{},
			wantSecrets: map[string]string{"server_url": SecretPlaceholder, "token": SecretPlaceholder},
		},
		{
			name: "structured secret value still triggers placeholder",
			ch: db.NotificationChannel{
				Name: "Odd Email", Type: "email", Enabled: true, Events: []string{},
				Config: `{"host":"smtp.example.com","password":{"nested":"secret"}}`,
			},
			wantDetails: map[string]any{"host": "smtp.example.com"},
			wantSecrets: map[string]string{"password": SecretPlaceholder},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := describeNotificationChannel(tc.ch)
			if got.Events == nil {
				t.Error("Events must be non-nil slice")
			}
			if len(got.Details) != len(tc.wantDetails) {
				t.Errorf("Details = %#v, want %#v", got.Details, tc.wantDetails)
			}
			for k, want := range tc.wantDetails {
				if got.Details[k] != want {
					t.Errorf("Details[%q] = %#v, want %#v", k, got.Details[k], want)
				}
			}
			if len(got.Secrets) != len(tc.wantSecrets) {
				t.Errorf("Secrets = %#v, want %#v", got.Secrets, tc.wantSecrets)
			}
			for k, want := range tc.wantSecrets {
				if got.Secrets[k] != want {
					t.Errorf("Secrets[%q] = %q, want %q", k, got.Secrets[k], want)
				}
			}
		})
	}
}

func TestKitIncludesNotificationChannelsAndDeadMansSwitch(t *testing.T) {
	d := openTestDB(t)
	key := bytes.Repeat([]byte{0x77}, crypto.ServerKeySize)
	d.SetCredentialKey(key)
	secrets := seedSecrets(t, d)

	files := buildKit(t, d, key, false)

	// Re-assert zero secret leakage across all ZIP entries.
	for name, body := range files {
		for _, sec := range secrets {
			if bytes.Contains(body, []byte(sec)) {
				t.Errorf("%s contains secret %q", name, sec)
			}
		}
	}

	var m Kit
	if err := json.Unmarshal(files[ManifestFile], &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}

	byName := map[string]NotificationChannel{}
	for _, ch := range m.NotificationChannels {
		byName[ch.Name] = ch
	}
	for _, wantName := range []string{
		"Unraid", "Ops Discord", "SMTP Alerts", "Gotify Alerts",
		"ntfy Token", "ntfy Basic", "Pushover Ops", "Slack Ops", "Telegram Ops", "LAN hook",
	} {
		if _, ok := byName[wantName]; !ok {
			t.Errorf("manifest missing notification channel %q (have %v)", wantName, slices.Collect(func(yield func(string) bool) {
				for k := range byName {
					if !yield(k) {
						return
					}
				}
			}))
		}
	}

	if ch := byName["Ops Discord"]; ch.Type != "discord" || !ch.Enabled || ch.Details["bot_username"] != "Vault" || ch.Secrets["webhook_url"] != SecretPlaceholder {
		t.Errorf("Ops Discord = %+v", ch)
	}
	if ch := byName["ntfy Token"]; ch.Details["server_url"] != "https://ntfy.example.com/custom" || ch.Secrets["topic"] != SecretPlaceholder || ch.Secrets["token"] != SecretPlaceholder {
		t.Errorf("ntfy Token = %+v", ch)
	}
	if ch := byName["ntfy Basic"]; ch.Details["username"] != "ntfy-user" || ch.Secrets["topic"] != SecretPlaceholder || ch.Secrets["password"] != SecretPlaceholder {
		t.Errorf("ntfy Basic = %+v", ch)
	}
	if ch := byName["SMTP Alerts"]; ch.Details["host"] != "smtp.example.com" || ch.Details["port"] != float64(587) || ch.Secrets["password"] != SecretPlaceholder {
		t.Errorf("SMTP Alerts = %+v", ch)
	}
	if ch := byName["Telegram Ops"]; ch.Details["chat_id"] != "-1001234567890" || ch.Details["message_thread_id"] != float64(42) || ch.Secrets["token"] != SecretPlaceholder {
		t.Errorf("Telegram Ops = %+v", ch)
	}

	if m.DeadMansSwitch.Global == nil {
		t.Fatalf("expected Global Dead Man's Switch in manifest")
	}
	g := m.DeadMansSwitch.Global
	if !g.Enabled || g.Mode != "healthchecks" || g.Interval != "30m" || !g.TreatPartialUnhealthy || !g.WithholdUnhealthy || g.PushURL != SecretPlaceholder {
		t.Errorf("Global DMS = %+v", g)
	}
	if len(m.DeadMansSwitch.Jobs) != 1 {
		t.Fatalf("Job DMS count = %d, want 1", len(m.DeadMansSwitch.Jobs))
	}
	j := m.DeadMansSwitch.Jobs[0]
	if j.JobName != "Nightly appdata" || !j.Enabled || j.Mode != "uptime_kuma" || !j.PartialHealthy || j.PushURL != SecretPlaceholder {
		t.Errorf("Job DMS = %+v", j)
	}

	// Verify HTML guide and README both render channels, DMS, and <ENTER_SECRET>.
	guide := string(files[GuideFile])
	readmeText := string(files[ReadmeFile])
	for _, want := range []string{
		"Notification Channels", "Ops Discord", "SMTP Alerts", "ntfy Token", "Pushover Ops", "Slack Ops", "Telegram Ops", "LAN hook",
		"Dead Man's Switch", "healthchecks", "30m", "uptime_kuma", "Nightly appdata",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("recovery-guide.html missing %q", want)
		}
	}
	for _, want := range []string{
		"NOTIFICATION CHANNELS", "Ops Discord", "SMTP Alerts", "ntfy Token", "Pushover Ops", "Slack Ops", "Telegram Ops", "LAN hook",
		"DEAD MAN'S SWITCH", "healthchecks", "30m", "uptime_kuma", "Nightly appdata", SecretPlaceholder,
	} {
		if !strings.Contains(readmeText, want) {
			t.Errorf("README.txt missing %q", want)
		}
	}
	if !strings.Contains(guide, "&lt;ENTER_SECRET&gt;") {
		t.Error("recovery-guide.html missing escaped <ENTER_SECRET> placeholder")
	}
}

func TestLockedAlertingSecretsStayPlaceholders(t *testing.T) {
	d := openTestDB(t)
	key1 := bytes.Repeat([]byte{0x81}, crypto.ServerKeySize)
	key2 := bytes.Repeat([]byte{0x82}, crypto.ServerKeySize)
	d.SetCredentialKey(key1)

	pushSecret := sentinel("locked-dms-push")
	webhookSecret := sentinel("locked-channel-webhook")
	if _, err := d.CreateNotificationChannel(db.NotificationChannel{
		Name: "Locked Hook", Type: "webhook", Enabled: true, Events: []string{"backup.failure"},
		Config: `{"webhook_url":"https://hooks.lan/` + webhookSecret + `","auth_header":"Bearer ` + sentinel("locked-auth") + `"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SaveDeadMansSwitch(db.DeadMansSwitch{
		Enabled: true, Mode: "healthchecks", Interval: "15m",
		Config: `{"push_url":"https://hc-ping.com/` + pushSecret + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	// Switch to a different vault.key so stored configs read as locked.
	d.SetCredentialKey(key2)
	files := buildKit(t, d, key2, false)
	for name, body := range files {
		for _, forbidden := range []string{pushSecret, webhookSecret, sentinel("locked-auth"), "vault-sealed:"} {
			if bytes.Contains(body, []byte(forbidden)) {
				t.Errorf("%s leaked %q when locked", name, forbidden)
			}
		}
	}

	var m Kit
	if err := json.Unmarshal(files[ManifestFile], &m); err != nil {
		t.Fatal(err)
	}
	if m.DeadMansSwitch.Global == nil || m.DeadMansSwitch.Global.PushURL != SecretPlaceholder {
		t.Errorf("locked global DMS = %+v", m.DeadMansSwitch.Global)
	}
	var found bool
	for _, ch := range m.NotificationChannels {
		if ch.Name == "Locked Hook" {
			found = true
			if ch.Secrets["webhook_url"] != SecretPlaceholder || ch.Secrets["auth_header"] != SecretPlaceholder {
				t.Errorf("locked channel secrets = %+v", ch.Secrets)
			}
		}
	}
	if !found {
		t.Error("Locked Hook missing from manifest")
	}
}

func TestGuideEscapesNotificationChannelHTML(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.CreateNotificationChannel(db.NotificationChannel{
		Name: `<img src=x onerror=alert(1)>`, Type: "discord", Enabled: true, Events: []string{"backup.failure"},
		MinAnomalySeverity: "critical",
		Config:             `{"webhook_url":"https://discord.com/api/webhooks/1/tok","bot_username":"<b>Vault</b>"}`,
	}); err != nil {
		t.Fatal(err)
	}
	files := buildKit(t, d, nil, false)
	guide := string(files[GuideFile])
	if strings.Contains(guide, "<img src=x") || strings.Contains(guide, "<b>Vault</b>") {
		t.Error("channel name or detail was not escaped in recovery-guide.html")
	}
}

func TestAlertingRecoveryStepsAndEmptyEventsRender(t *testing.T) {
	t.Run("global DMS alone adds alerting recovery step", func(t *testing.T) {
		kit := Kit{
			NotificationChannels: []NotificationChannel{{Name: "Quiet", Type: "unraid", Enabled: true, Events: []string{}, Details: map[string]any{}, Secrets: map[string]string{}}},
			DeadMansSwitch:       DeadMansSwitch{Global: &GlobalDeadMansSwitch{Enabled: true, Mode: "generic", Interval: "15m", PushURL: SecretPlaceholder}},
		}
		var buf bytes.Buffer
		if err := Write(&buf, kit, nil); err != nil {
			t.Fatal(err)
		}
		files := readZip(t, buf.Bytes())
		if !strings.Contains(string(files[ReadmeFile]), "Events: none") {
			t.Errorf("README should show Events: none:\n%s", files[ReadmeFile])
		}
		if !strings.Contains(string(files[ReadmeFile]), "Notification Channel secrets and Dead Man's Switch push URLs") {
			t.Errorf("README missing alerting recovery step:\n%s", files[ReadmeFile])
		}
	})

	t.Run("job DMS alone adds alerting recovery step", func(t *testing.T) {
		kit := Kit{
			DeadMansSwitch: DeadMansSwitch{Jobs: []JobDeadMansSwitch{{JobName: "Appdata", Enabled: true, Mode: "healthchecks", PushURL: SecretPlaceholder}}},
		}
		if !kit.hasAlertingSecrets() {
			t.Error("expected hasAlertingSecrets() = true for per-Job DMS with PushURL")
		}
	})
}

func TestCollectReportsAlertingDatabaseErrors(t *testing.T) {
	t.Run("missing notification_channels table", func(t *testing.T) {
		d := openTestDB(t)
		if _, err := d.Exec(`DROP TABLE notification_channels`); err != nil {
			t.Fatal(err)
		}
		if _, err := Collect(t.Context(), d, testOptions(nil)); err == nil || !strings.Contains(err.Error(), "notification channels") {
			t.Errorf("Collect err = %v, want notification channels error", err)
		}
	})

	t.Run("missing dead_mans_switches table for global switch", func(t *testing.T) {
		d := openTestDB(t)
		if _, err := d.Exec(`DROP TABLE dead_mans_switches`); err != nil {
			t.Fatal(err)
		}
		if _, err := Collect(t.Context(), d, testOptions(nil)); err == nil || !strings.Contains(err.Error(), "dead man's switch") {
			t.Errorf("Collect err = %v, want global dead man's switch error", err)
		}
	})

	t.Run("missing dead_mans_switches table for job switch", func(t *testing.T) {
		d := openTestDB(t)
		if _, err := d.CreateJob(db.Job{Name: "Nightly"}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`DROP TABLE dead_mans_switches`); err != nil {
			t.Fatal(err)
		}
		if _, err := Collect(t.Context(), d, testOptions(nil)); err == nil || !strings.Contains(err.Error(), "dead man's switch") {
			t.Errorf("Collect err = %v, want per-job dead man's switch error", err)
		}
	})
}

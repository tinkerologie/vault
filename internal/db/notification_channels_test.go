package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const fixtureWebhook = "https://discord.com/api/webhooks/123456789/test-fixture-token"

var allM1Events = []string{"backup.success", "backup.partial", "backup.failure", "restore.success", "restore.failure", "anomaly"}

// legacyDB writes a pre-upgrade database holding only the given settings.
func legacyDB(t *testing.T, settings map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vault.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	for k, v := range settings {
		if _, err := legacy.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func openAt(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func channelsByType(t *testing.T, d *DB) map[string][]NotificationChannel {
	t.Helper()
	list, err := d.ListNotificationChannels()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]NotificationChannel{}
	for _, ch := range list {
		out[ch.Type] = append(out[ch.Type], ch)
	}
	return out
}

func TestFreshDatabaseSeedsUnraidChannel(t *testing.T) {
	d := setupTestDB(t)
	byType := channelsByType(t, d)
	if len(byType) != 1 || len(byType["unraid"]) != 1 {
		t.Fatalf("channels = %+v, want only the Unraid channel", byType)
	}
	u := byType["unraid"][0]
	if u.Name != "Unraid" || !u.Builtin || !u.Enabled || !slices.Equal(u.Events, allM1Events) {
		t.Fatalf("Unraid channel = %+v", u)
	}
}

func TestUpgradeSeedsUnraidFromLegacySetting(t *testing.T) {
	for _, tc := range []struct {
		value   string
		enabled bool
	}{{"true", true}, {"false", false}, {"", false}} {
		d := openAt(t, legacyDB(t, map[string]string{"notifications_enabled": tc.value}))
		u := channelsByType(t, d)["unraid"]
		if len(u) != 1 || u[0].Enabled != tc.enabled {
			t.Errorf("notifications_enabled=%q: Unraid channel = %+v, want enabled=%v", tc.value, u, tc.enabled)
		}
	}
}

func TestUpgradeMigratesDiscordIntoChannel(t *testing.T) {
	for _, tc := range []struct {
		notifyOn string
		events   []string
	}{
		{"always", allM1Events},
		{"", allM1Events},
		{"failure", []string{"backup.partial", "backup.failure", "restore.failure", "anomaly"}},
		// Legacy "never" muted backup alerts but anomalies still reached Discord.
		{"never", []string{"anomaly"}},
	} {
		t.Run("notify_on="+tc.notifyOn, func(t *testing.T) {
			settings := map[string]string{
				"discord_webhook_url":     fixtureWebhook,
				"discord_bot_username":    "Vault Bot",
				"discord_bot_avatar_url":  "https://cdn.example/a.png",
				"discord_mention_role_id": "42",
				"discord_mention_on":      "failure",
			}
			if tc.notifyOn != "" {
				settings["discord_notify_on"] = tc.notifyOn
			}
			path := legacyDB(t, settings)
			d := openAt(t, path)
			discord := channelsByType(t, d)["discord"]
			if len(discord) != 1 {
				t.Fatalf("discord channels = %d, want 1", len(discord))
			}
			ch := discord[0]
			if ch.Name != "Discord" || !ch.Enabled || ch.Builtin || !slices.Equal(ch.Events, tc.events) {
				t.Fatalf("Discord channel = name %q enabled %v builtin %v events %v", ch.Name, ch.Enabled, ch.Builtin, ch.Events)
			}
			for _, want := range []string{`"webhook_url":"` + fixtureWebhook + `"`, `"bot_username":"Vault Bot"`, `"bot_avatar_url":"https://cdn.example/a.png"`, `"mention_role_id":"42"`, `"mention_on":"failure"`} {
				if !strings.Contains(ch.Config, want) {
					t.Errorf("config is missing %s", want)
				}
			}
			// The plaintext legacy copy is retired.
			if got, _ := d.GetSetting("discord_webhook_url", ""); got != "" {
				t.Error("legacy discord_webhook_url still holds the webhook")
			}
		})
	}
}

func TestDiscordMigrationIsOneTime(t *testing.T) {
	path := legacyDB(t, map[string]string{"discord_webhook_url": fixtureWebhook})
	d := openAt(t, path)
	discord := channelsByType(t, d)["discord"]
	if len(discord) != 1 {
		t.Fatalf("discord channels = %d", len(discord))
	}
	if _, err := d.DeleteNotificationChannel(discord[0].ID); err != nil {
		t.Fatal(err)
	}
	// A stale client writing the retired key must not resurrect the channel.
	if err := d.SetSetting("discord_webhook_url", fixtureWebhook); err != nil {
		t.Fatal(err)
	}
	if err := d.Reopen(); err != nil {
		t.Fatal(err)
	}
	byType := channelsByType(t, d)
	if len(byType["discord"]) != 0 || len(byType["unraid"]) != 1 {
		t.Fatalf("after reopen: %+v", byType)
	}
}

func TestDiscordChannelIsSealedAtRest(t *testing.T) {
	d := openAt(t, legacyDB(t, map[string]string{"discord_webhook_url": fixtureWebhook}))
	d.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	if _, err := d.SealSecretsAtRest(); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := d.QueryRow(`SELECT config FROM notification_channels WHERE type = 'discord'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "test-fixture-token") {
		t.Fatal("webhook stored in plaintext after sealing")
	}
	ch := channelsByType(t, d)["discord"][0]
	if !strings.Contains(ch.Config, fixtureWebhook) {
		t.Fatal("opened config lost the webhook")
	}
}

func TestNotificationChannelCRUD(t *testing.T) {
	d := setupTestDB(t)
	d.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	ch, err := d.CreateNotificationChannel(NotificationChannel{
		Name: "Ops", Type: "discord", Enabled: true, Events: []string{"backup.failure"},
		MinAnomalySeverity: "warning", Config: `{"webhook_url":"` + fixtureWebhook + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := d.QueryRow(`SELECT config FROM notification_channels WHERE id = ?`, ch.ID).Scan(&raw); err != nil || strings.Contains(raw, "fixture-token") {
		t.Fatalf("created config not sealed (err %v)", err)
	}
	got, err := d.GetNotificationChannel(ch.ID)
	if err != nil || got.Name != "Ops" || got.MinAnomalySeverity != "warning" || !strings.Contains(got.Config, fixtureWebhook) {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := d.CreateNotificationChannel(NotificationChannel{Name: "ops", Type: "discord", Config: "{}"}); !errors.Is(err, ErrNotificationChannelName) {
		t.Fatalf("duplicate name (any case) err = %v", err)
	}
	if _, err := d.CreateNotificationChannel(NotificationChannel{Name: "Second Unraid", Type: "unraid", Config: "{}"}); err == nil {
		t.Fatal("a second Unraid channel was created")
	}

	got.Name = "Ops renamed"
	got.Enabled = false
	got.Events = []string{"anomaly"}
	got.Config = `{"webhook_url":"••••••••","bot_username":"b"}`
	if err := d.UpdateNotificationChannel(got); err != nil {
		t.Fatal(err)
	}
	upd, _ := d.GetNotificationChannel(ch.ID)
	if upd.Name != "Ops renamed" || upd.Enabled || !slices.Equal(upd.Events, []string{"anomaly"}) ||
		!strings.Contains(upd.Config, fixtureWebhook) || !strings.Contains(upd.Config, `"bot_username":"b"`) {
		t.Fatalf("updated = %+v", upd)
	}
	if err := d.UpdateNotificationChannel(NotificationChannel{ID: 9999, Name: "x", Config: "{}"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing err = %v", err)
	}
	if _, err := d.GetNotificationChannel(9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing err = %v", err)
	}

	unraid := channelsByType(t, d)["unraid"][0]
	if _, err := d.DeleteNotificationChannel(unraid.ID); !errors.Is(err, ErrBuiltinNotificationChannel) {
		t.Fatalf("delete builtin err = %v", err)
	}
	if _, err := d.DeleteNotificationChannel(9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing err = %v", err)
	}
}

func TestNotificationDeliveryStatus(t *testing.T) {
	d := setupTestDB(t)
	unraid := channelsByType(t, d)["unraid"][0]
	failedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := d.RecordNotificationDelivery(unraid.ID, failedAt, "endpoint returned HTTP 500"); err != nil {
		t.Fatal(err)
	}
	got, _ := d.GetNotificationChannel(unraid.ID)
	if got.LastError != "endpoint returned HTTP 500" || got.LastErrorAt == nil || !got.LastErrorAt.Equal(failedAt) || got.LastSentAt != nil {
		t.Fatalf("after failure = %+v", got)
	}
	sentAt := failedAt.Add(time.Hour)
	if err := d.RecordNotificationDelivery(unraid.ID, sentAt, ""); err != nil {
		t.Fatal(err)
	}
	got, _ = d.GetNotificationChannel(unraid.ID)
	if got.LastSentAt == nil || !got.LastSentAt.Equal(sentAt) || got.LastError != "" || got.LastErrorAt != nil {
		t.Fatalf("after success = %+v", got)
	}
	long := strings.Repeat("é", 2000)
	if err := d.RecordNotificationDelivery(unraid.ID, sentAt, long); err != nil {
		t.Fatal(err)
	}
	got, _ = d.GetNotificationChannel(unraid.ID)
	if len([]rune(got.LastError)) > MaxNotificationErrorRunes {
		t.Fatalf("last_error not capped: %d runes", len([]rune(got.LastError)))
	}
}

func TestJobNotificationChannelAllowlist(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()
	a, _ := d.CreateNotificationChannel(NotificationChannel{Name: "A", Type: "discord", Config: "{}"})
	b, _ := d.CreateNotificationChannel(NotificationChannel{Name: "B", Type: "discord", Config: "{}"})

	ids := []int64{b.ID, a.ID, a.ID}
	job, _, err := d.CreateJobWithItems(ctx, Job{Name: "j1", NotificationChannelIDs: &ids}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.NotificationChannelIDs == nil || !slices.Equal(*job.NotificationChannelIDs, []int64{a.ID, b.ID}) {
		t.Fatalf("saved allowlist = %v", job.NotificationChannelIDs)
	}
	got, _ := d.GetJob(job.ID)
	if !slices.Equal(*got.NotificationChannelIDs, []int64{a.ID, b.ID}) {
		t.Fatalf("GetJob allowlist = %v", got.NotificationChannelIDs)
	}
	plain, _, _ := d.CreateJobWithItems(ctx, Job{Name: "j2"}, nil, nil)
	jobs, _ := d.ListJobs()
	for _, j := range jobs {
		want := []int64{}
		if j.ID == job.ID {
			want = []int64{a.ID, b.ID}
		}
		if j.NotificationChannelIDs == nil || !slices.Equal(*j.NotificationChannelIDs, want) {
			t.Errorf("ListJobs job %d allowlist = %v, want %v", j.ID, j.NotificationChannelIDs, want)
		}
	}
	if ids, _ := d.JobNotificationChannelIDs(plain.ID); len(ids) != 0 {
		t.Fatalf("job without selection = %v", ids)
	}

	// nil preserves, an explicit slice replaces.
	got.NotificationChannelIDs = nil
	if saved, _, err := d.UpdateJobWithItems(ctx, job.ID, got, nil, nil); err != nil || !slices.Equal(*saved.NotificationChannelIDs, []int64{a.ID, b.ID}) {
		t.Fatalf("nil update = %v, %v", saved.NotificationChannelIDs, err)
	}
	unknown := []int64{a.ID, 424242}
	got.NotificationChannelIDs = &unknown
	if _, _, err := d.UpdateJobWithItems(ctx, job.ID, got, nil, nil); !errors.Is(err, ErrUnknownNotificationChannel) {
		t.Fatalf("unknown channel err = %v", err)
	}
	if ids, _ := d.JobNotificationChannelIDs(job.ID); !slices.Equal(ids, []int64{a.ID, b.ID}) {
		t.Fatalf("failed update changed the allowlist: %v", ids)
	}

	refs, err := d.NotificationChannelJobs(a.ID)
	if err != nil || len(refs) != 1 || refs[0].ID != job.ID {
		t.Fatalf("channel jobs = %v, %v", refs, err)
	}
	counts, err := d.NotificationChannelJobCounts()
	if err != nil || counts[a.ID] != 1 || counts[b.ID] != 1 {
		t.Fatalf("counts = %v, %v", counts, err)
	}

	// Deleting A leaves B; deleting B reverts the Job to all channels.
	if reverted, err := d.DeleteNotificationChannel(a.ID); err != nil || reverted != 0 {
		t.Fatalf("delete A reverted %d, %v", reverted, err)
	}
	if reverted, err := d.DeleteNotificationChannel(b.ID); err != nil || reverted != 1 {
		t.Fatalf("delete B reverted %d, %v", reverted, err)
	}
	if ids, _ := d.JobNotificationChannelIDs(job.ID); len(ids) != 0 {
		t.Fatalf("allowlist after channel deletes = %v", ids)
	}

	// Deleting a Job removes its rows.
	c, _ := d.CreateNotificationChannel(NotificationChannel{Name: "C", Type: "discord", Config: "{}"})
	only := []int64{c.ID}
	got.NotificationChannelIDs = &only
	if _, _, err := d.UpdateJobWithItems(ctx, job.ID, got, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteJob(job.ID); err != nil {
		t.Fatal(err)
	}
	if counts, _ := d.NotificationChannelJobCounts(); counts[c.ID] != 0 {
		t.Fatalf("job delete left %d rows", counts[c.ID])
	}
}

func TestJobNotificationChannelAllowlistIsBounded(t *testing.T) {
	d := setupTestDB(t)
	ids := make([]int64, MaxJobNotificationChannels+1)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	if _, _, err := d.CreateJobWithItems(context.Background(), Job{Name: "j", NotificationChannelIDs: &ids}, nil, nil); !errors.Is(err, ErrUnknownNotificationChannel) {
		t.Fatalf("err = %v", err)
	}
}

func TestNotificationRepoReportsDatabaseErrors(t *testing.T) {
	d := setupTestDB(t)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ListNotificationChannels(); err == nil {
		t.Error("ListNotificationChannels on a closed database succeeded")
	}
	if _, err := d.CreateNotificationChannel(NotificationChannel{Name: "x", Type: "discord", Config: "{}"}); err == nil {
		t.Error("CreateNotificationChannel succeeded")
	}
	if err := d.UpdateNotificationChannel(NotificationChannel{ID: 1, Name: "x", Config: "{}"}); err == nil {
		t.Error("UpdateNotificationChannel succeeded")
	}
	if _, err := d.DeleteNotificationChannel(1); err == nil {
		t.Error("DeleteNotificationChannel succeeded")
	}
	if err := d.RecordNotificationDelivery(1, time.Now(), ""); err == nil {
		t.Error("RecordNotificationDelivery success succeeded")
	}
	if err := d.RecordNotificationDelivery(1, time.Now(), "boom"); err == nil {
		t.Error("RecordNotificationDelivery failure succeeded")
	}
	if _, err := d.JobNotificationChannelIDs(1); err == nil {
		t.Error("JobNotificationChannelIDs succeeded")
	}
	if _, err := d.NotificationChannelJobs(1); err == nil {
		t.Error("NotificationChannelJobs succeeded")
	}
	if _, err := d.NotificationChannelJobCounts(); err == nil {
		t.Error("NotificationChannelJobCounts succeeded")
	}
	if _, err := d.allJobChannelIDs(context.Background()); err == nil {
		t.Error("allJobChannelIDs succeeded")
	}
}

func TestUpdateNotificationChannelRejectsDuplicateName(t *testing.T) {
	d := setupTestDB(t)
	a, _ := d.CreateNotificationChannel(NotificationChannel{Name: "A", Type: "discord", Config: "{}"})
	if _, err := d.CreateNotificationChannel(NotificationChannel{Name: "B", Type: "discord", Config: "{}"}); err != nil {
		t.Fatal(err)
	}
	a.Name = "b"
	if err := d.UpdateNotificationChannel(a); !errors.Is(err, ErrNotificationChannelName) {
		t.Fatalf("err = %v", err)
	}
}

// A failed channel migration reports which step failed and changes nothing,
// so the next start retries it.
func TestNotificationChannelMigrationFailuresRollBack(t *testing.T) {
	open := func(t *testing.T, ddl ...string) *sql.DB {
		t.Helper()
		raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "raw.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		for _, s := range append([]string{
			`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`,
			`INSERT INTO settings (key, value) VALUES ('discord_webhook_url', 'https://discord.com/api/webhooks/1/t')`,
		}, ddl...) {
			if _, err := raw.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		return raw
	}
	channels := `CREATE TABLE notification_channels (id INTEGER PRIMARY KEY, name TEXT, type TEXT, enabled INTEGER,
		builtin INTEGER DEFAULT 0, events TEXT, config TEXT)`
	for name, tc := range map[string]struct {
		ddl  []string
		want string
	}{
		"no channel table": {nil, "seeding Unraid channel"},
		"discord insert refused": {[]string{channels, `CREATE TRIGGER no_discord BEFORE INSERT ON notification_channels
			WHEN NEW.type = 'discord' BEGIN SELECT RAISE(ABORT, 'refused'); END`}, "migrating Discord channel"},
		"webhook retire refused": {[]string{channels, `CREATE TRIGGER keep_hook BEFORE UPDATE ON settings
			WHEN OLD.key = 'discord_webhook_url' BEGIN SELECT RAISE(ABORT, 'refused'); END`}, "retiring Discord webhook setting"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := open(t, tc.ddl...)
			err := migrateNotificationChannels(raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			var n int
			_ = raw.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, NotificationChannelsMigrationKey).Scan(&n)
			if n != 0 {
				t.Fatal("a failed migration was marked done")
			}
		})
	}
	raw := open(t)
	_ = raw.Close()
	if err := migrateNotificationChannels(raw); err == nil {
		t.Fatal("migration on a closed database succeeded")
	}
}

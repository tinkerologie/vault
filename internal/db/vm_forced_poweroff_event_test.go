package db

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

// Channels subscribed to backup.failure also get vm.forced_poweroff on
// upgrade (#836); other channels are left alone, and an operator who later
// unsubscribes is not re-subscribed on the next open.
func TestUpgradeSubscribesFailureChannelsToForcedPoweroff(t *testing.T) {
	path := legacyDB(t, map[string]string{"discord_webhook_url": fixtureWebhook, "discord_notify_on": "failure"})
	d := openAt(t, path)
	byType := channelsByType(t, d)
	vmEvent := string(notifyevents.VMForcedPoweroff)
	if u := byType["unraid"][0]; !slices.Contains(u.Events, vmEvent) {
		t.Fatalf("Unraid events = %v", u.Events)
	}
	discord := byType["discord"][0]
	if !slices.Contains(discord.Events, vmEvent) {
		t.Fatalf("Discord events = %v", discord.Events)
	}

	// A channel without backup.failure is not subscribed.
	quiet, err := d.CreateNotificationChannel(NotificationChannel{Name: "Quiet", Type: "discord", Enabled: true, Events: []string{"anomaly"}, Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.writer().Exec(`DELETE FROM settings WHERE key = ?`, VMForcedPoweroffEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	if err := subscribeFailureChannelsOnce(d.writer(), notifyevents.VMForcedPoweroff, VMForcedPoweroffEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetNotificationChannel(quiet.ID)
	if err != nil || slices.Contains(got.Events, vmEvent) {
		t.Fatalf("quiet channel = %v, %v", got.Events, err)
	}
	// Already subscribed: no duplicate.
	got, _ = d.GetNotificationChannel(discord.ID)
	n := 0
	for _, e := range got.Events {
		if e == vmEvent {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("Discord events after re-run = %v", got.Events)
	}

	// The operator unsubscribes; the marker stops a later open re-adding it.
	got.Events = slices.DeleteFunc(got.Events, func(e string) bool { return e == vmEvent })
	if _, err := d.writer().Exec(`UPDATE notification_channels SET events = ? WHERE id = ?`, eventsJSON(got.Events), got.ID); err != nil {
		t.Fatal(err)
	}
	if err := subscribeFailureChannelsOnce(d.writer(), notifyevents.VMForcedPoweroff, VMForcedPoweroffEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	if again, _ := d.GetNotificationChannel(discord.ID); slices.Contains(again.Events, vmEvent) {
		t.Fatalf("unsubscribed channel was re-subscribed: %v", again.Events)
	}
}

func TestVMForcedPoweroffMigrationSkipsUnreadableEvents(t *testing.T) {
	d := setupTestDB(t)
	if _, err := d.writer().Exec(`INSERT INTO notification_channels (name, type, events) VALUES ('Broken', 'discord', 'not json')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.writer().Exec(`DELETE FROM settings WHERE key = ?`, VMForcedPoweroffEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	if err := subscribeFailureChannelsOnce(d.writer(), notifyevents.VMForcedPoweroff, VMForcedPoweroffEventMigrationKey); err != nil {
		t.Fatalf("migration failed on an unreadable row: %v", err)
	}
	var events string
	if err := d.writer().QueryRow(`SELECT events FROM notification_channels WHERE name = 'Broken'`).Scan(&events); err != nil || events != "not json" {
		t.Fatalf("broken row = %q, %v", events, err)
	}
}

func TestVMForcedPoweroffMigrationReportsDatabaseErrors(t *testing.T) {
	raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "bare.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := subscribeFailureChannelsOnce(raw, notifyevents.VMForcedPoweroff, VMForcedPoweroffEventMigrationKey); err == nil || !strings.Contains(err.Error(), "recording migration") {
		t.Fatalf("no settings table: err = %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if err := subscribeFailureChannelsOnce(raw, notifyevents.VMForcedPoweroff, VMForcedPoweroffEventMigrationKey); err == nil || !strings.Contains(err.Error(), "reading notification channels") {
		t.Fatalf("no channels table: err = %v", err)
	}
	// The failed attempt rolled back, so the marker is not left behind.
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM settings`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("marker rows = %d, %v", n, err)
	}
	_ = raw.Close()
	if err := subscribeFailureChannelsOnce(raw, notifyevents.VMForcedPoweroff, VMForcedPoweroffEventMigrationKey); err == nil {
		t.Fatal("closed database accepted")
	}
}

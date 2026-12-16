package db

import (
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

func TestNotificationMigrationEventListsAreKnown(t *testing.T) {
	lists := map[string][]notifyevents.Event{
		"m1NotificationEvents":             m1NotificationEvents,
		"unraidNotificationEvents":         unraidNotificationEvents,
		"unraidMutedNotificationEvents":    unraidMutedNotificationEvents,
		"discordFailureNotificationEvents": discordFailureNotificationEvents,
		"discordNeverNotificationEvents":   discordNeverNotificationEvents,
	}
	for name, keys := range lists {
		if len(keys) == 0 {
			t.Errorf("%s is empty", name)
		}
		for _, key := range keys {
			if !notifyevents.Known(key) {
				t.Errorf("%s contains unknown event key %q", name, key)
			}
		}
	}
	for _, m := range failureChannelEventMigrations {
		if !notifyevents.Known(m.event) {
			t.Errorf("failureChannelEventMigrations (%s) subscribes to unknown event key %q", m.markerKey, m.event)
		}
	}
}

func TestMigratedChannelsOnlySubscribeToKnownEvents(t *testing.T) {
	scenarios := []struct {
		name     string
		settings map[string]string
	}{
		{"fresh", nil},
		{"unraid enabled", map[string]string{"notifications_enabled": "true"}},
		{"unraid muted", map[string]string{"notifications_enabled": "false"}},
		{"discord always", map[string]string{"discord_webhook_url": fixtureWebhook, "discord_notify_on": "always"}},
		{"discord failure", map[string]string{"discord_webhook_url": fixtureWebhook, "discord_notify_on": "failure"}},
		{"discord never", map[string]string{"discord_webhook_url": fixtureWebhook, "discord_notify_on": "never"}},
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			var d *DB
			if tc.settings == nil {
				d = setupTestDB(t)
			} else {
				d = openAt(t, legacyDB(t, tc.settings))
			}
			channels, err := d.ListNotificationChannels()
			if err != nil {
				t.Fatal(err)
			}
			if len(channels) == 0 {
				t.Fatal("expected at least one migrated notification channel")
			}
			for _, ch := range channels {
				for _, key := range ch.Events {
					if !notifyevents.Known(notifyevents.Event(key)) {
						t.Errorf("channel %q (%s) subscribed to unknown event key %q", ch.Name, ch.Type, key)
					}
				}
			}
		})
	}
}

func TestSubscribeFailureChannelsOnceRejectsUnknownEventKey(t *testing.T) {
	d := setupTestDB(t)
	const unknownKey = notifyevents.Event("unknown.migration_event")
	const marker = "unknown_migration_event_migrated"

	err := subscribeFailureChannelsOnce(d.writer(), unknownKey, marker)
	if err == nil || !strings.Contains(err.Error(), "unknown notification event") {
		t.Fatalf("subscribeFailureChannelsOnce(unknown) = %v, want unknown notification event error", err)
	}

	var markerCount int
	if err := d.writer().QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, marker).Scan(&markerCount); err != nil {
		t.Fatal(err)
	}
	if markerCount != 0 {
		t.Fatalf("marker %q was recorded despite unknown event rejection", marker)
	}

	channels, err := d.ListNotificationChannels()
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range channels {
		if slices.Contains(ch.Events, string(unknownKey)) {
			t.Fatalf("channel %q unexpectedly subscribed to %q", ch.Name, unknownKey)
		}
	}
}

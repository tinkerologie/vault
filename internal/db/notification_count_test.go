package db

import (
	"context"
	"testing"
)

func TestCountEnabledAddedNotificationChannels(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()

	// The built-in Unraid channel is seeded enabled on every install, so it
	// never counts as an alert the operator configured (#789).
	if n, err := d.CountEnabledAddedNotificationChannels(ctx); err != nil || n != 0 {
		t.Fatalf("fresh install = %d, %v; want 0", n, err)
	}

	off, err := d.CreateNotificationChannel(NotificationChannel{Name: "Off", Type: "ntfy", Enabled: false, Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := d.CountEnabledAddedNotificationChannels(ctx); n != 0 {
		t.Fatalf("disabled channel counted: %d", n)
	}

	off.Enabled = true
	if err := d.UpdateNotificationChannel(off); err != nil {
		t.Fatal(err)
	}
	if n, _ := d.CountEnabledAddedNotificationChannels(ctx); n != 1 {
		t.Fatalf("enabled channel = %d, want 1", n)
	}
}

func TestCountEnabledAddedNotificationChannelsWrapsErrors(t *testing.T) {
	d := setupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.CountEnabledAddedNotificationChannels(ctx); err == nil {
		t.Fatal("want an error on a cancelled context")
	}
}

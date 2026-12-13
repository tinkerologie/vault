package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A fresh database stores drill_schedule through create and update; an
// existing Job keeps manual-only drills after the upgrade (#795).
func TestDrillScheduleRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateJob(Job{Name: "db", BackupTypeChain: "full", DrillSchedule: "0 5 * * 0"})
	if err != nil {
		t.Fatal(err)
	}
	j, err := d.GetJob(id)
	if err != nil || j.DrillSchedule != "0 5 * * 0" {
		t.Fatalf("created drill_schedule = %q, %v", j.DrillSchedule, err)
	}
	j.DrillSchedule = ""
	if err := d.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	if j, _ = d.GetJob(id); j.DrillSchedule != "" {
		t.Fatalf("cleared drill_schedule = %q", j.DrillSchedule)
	}
}

func TestDrillScheduleColumnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("ALTER TABLE jobs DROP COLUMN drill_schedule"); err != nil {
		t.Fatalf("dropping drill_schedule: %v", err)
	}
	if _, err := d.Exec("INSERT INTO jobs (name, backup_type_chain) VALUES ('old', 'full')"); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for pass := range 2 {
		d2, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", pass, err)
		}
		jobs, err := d2.ListJobs()
		if err != nil || len(jobs) != 1 || jobs[0].DrillSchedule != "" {
			t.Fatalf("pass %d: jobs = %+v, %v", pass, jobs, err)
		}
		_ = d2.Close()
	}
}

// Channels subscribed to backup.failure get drill.failure once on upgrade;
// drill.success is never added; an unsubscribe is respected afterwards.
func TestUpgradeSubscribesFailureChannelsToDrillFailure(t *testing.T) {
	path := legacyDB(t, map[string]string{"discord_webhook_url": fixtureWebhook, "discord_notify_on": "failure"})
	d := openAt(t, path)
	byType := channelsByType(t, d)
	for _, ch := range []NotificationChannel{byType["unraid"][0], byType["discord"][0]} {
		if !slices.Contains(ch.Events, DrillFailureEvent) || slices.Contains(ch.Events, "drill.success") {
			t.Fatalf("%s events = %v", ch.Type, ch.Events)
		}
	}
	quiet, err := d.CreateNotificationChannel(NotificationChannel{Name: "Quiet", Type: "discord", Enabled: true, Events: []string{"anomaly"}, Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	discord := byType["discord"][0]
	discord.Events = slices.DeleteFunc(discord.Events, func(e string) bool { return e == DrillFailureEvent })
	if _, err := d.writer().Exec(`UPDATE notification_channels SET events = ? WHERE id = ?`, eventsJSON(discord.Events), discord.ID); err != nil {
		t.Fatal(err)
	}
	if err := migrateDrillFailureEvent(d.writer()); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.GetNotificationChannel(discord.ID); slices.Contains(got.Events, DrillFailureEvent) {
		t.Fatalf("unsubscribed channel was re-subscribed: %v", got.Events)
	}
	// Marker removed: the quiet channel still has no backup.failure, and a
	// channel that has both is not duplicated.
	if _, err := d.writer().Exec(`DELETE FROM settings WHERE key = ?`, DrillFailureEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	if err := migrateDrillFailureEvent(d.writer()); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.GetNotificationChannel(quiet.ID); slices.Contains(got.Events, DrillFailureEvent) {
		t.Fatalf("quiet channel = %v", got.Events)
	}
	unraid, _ := d.GetNotificationChannel(byType["unraid"][0].ID)
	n := 0
	for _, e := range unraid.Events {
		if e == DrillFailureEvent {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("Unraid events = %v", unraid.Events)
	}
}

func TestDrillFailureMigrationSkipsUnreadableRowsAndReportsErrors(t *testing.T) {
	d := setupTestDB(t)
	if _, err := d.writer().Exec(`INSERT INTO notification_channels (name, type, events) VALUES ('Broken', 'discord', 'not json')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.writer().Exec(`DELETE FROM settings WHERE key = ?`, DrillFailureEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	if err := migrateDrillFailureEvent(d.writer()); err != nil {
		t.Fatalf("unreadable row: %v", err)
	}

	raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "bare.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := migrateDrillFailureEvent(raw); err == nil || !strings.Contains(err.Error(), "recording migration") {
		t.Fatalf("no settings table: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateDrillFailureEvent(raw); err == nil || !strings.Contains(err.Error(), "reading notification channels") {
		t.Fatalf("no channels table: %v", err)
	}
	_ = raw.Close()
	if err := migrateDrillFailureEvent(raw); err == nil {
		t.Fatal("closed database accepted")
	}
}

// Scheduled drills defer while a Backup Run or a Restore Run is active on
// the Destination; other Destinations and finished runs do not count.
func TestCountActiveRunsOnDestination(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()
	destA, _ := d.CreateStorageDestination(StorageDestination{Name: "A", Type: "local", Config: `{"path":"/tmp/a"}`})
	destB, _ := d.CreateStorageDestination(StorageDestination{Name: "B", Type: "local", Config: `{"path":"/tmp/b"}`})
	jobA, _ := d.CreateJob(Job{Name: "a", BackupTypeChain: "full", StorageDestID: destA})
	jobB, _ := d.CreateJob(Job{Name: "b", BackupTypeChain: "full", StorageDestID: destB})
	if n, err := d.CountActiveRunsOnDestination(ctx, destA); err != nil || n != 0 {
		t.Fatalf("idle: %d, %v", n, err)
	}
	for _, r := range []JobRun{
		{JobID: jobA, Status: "running", RunType: "backup"},
		{JobID: jobA, Status: "running", RunType: "restore"},
		{JobID: jobA, Status: "completed", RunType: "backup"},
		{JobID: jobB, Status: "running", RunType: "backup"},
	} {
		if _, err := d.CreateJobRun(r); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := d.CountActiveRunsOnDestination(ctx, destA); err != nil || n != 2 {
		t.Fatalf("active on A = %d, %v", n, err)
	}
}

// A restore_drill_failed Anomaly is resolved by fingerprint; anything not
// open is left alone.
func TestResolveOpenAnomalyByFingerprint(t *testing.T) {
	d := setupTestDB(t)
	now := time.Now()
	if _, err := d.InsertOpenAnomaly(Anomaly{Fingerprint: "fp", Detector: "restore_drill_failed", Severity: "critical",
		ScopeKind: "job", ScopeID: 1, Metric: "m", State: "open", FirstSeenAt: now, LastSeenAt: now}); err != nil {
		t.Fatal(err)
	}
	ok, err := d.ResolveOpenAnomalyByFingerprint("fp", now)
	if err != nil || !ok {
		t.Fatalf("resolve = %v, %v", ok, err)
	}
	if _, err := d.GetOpenAnomalyByFingerprint("fp"); err != ErrNotFound {
		t.Fatalf("still open: %v", err)
	}
	if ok, err := d.ResolveOpenAnomalyByFingerprint("fp", now); err != nil || ok {
		t.Fatalf("second resolve = %v, %v", ok, err)
	}
}

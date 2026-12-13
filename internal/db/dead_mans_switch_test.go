package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
)

const fixturePushURL = "https://hc-ping.com/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278"

func dmsJob(t *testing.T, d *DB, name string) int64 {
	t.Helper()
	id, err := d.CreateJob(Job{Name: name, Enabled: true, Schedule: "0 2 * * *"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestGlobalDeadMansSwitchDefaults(t *testing.T) {
	d := setupTestDB(t)
	g, err := d.GetGlobalDeadMansSwitch()
	if err != nil {
		t.Fatal(err)
	}
	if g.ID != 0 || g.JobID != 0 || g.Enabled || g.Mode != "healthchecks" || g.Interval != "15m" ||
		g.TreatPartialUnhealthy || g.WithholdUnhealthy || g.PushURL() != "" || g.LastStatus != "" {
		t.Fatalf("defaults = %+v", g)
	}
}

func TestSaveGlobalDeadMansSwitchSealsPushURL(t *testing.T) {
	d := setupTestDB(t)
	d.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	saved, err := d.SaveDeadMansSwitch(DeadMansSwitch{
		Enabled: true, Mode: "uptime_kuma", Interval: "1h", TreatPartialUnhealthy: true,
		Config: `{"push_url":"` + fixturePushURL + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID == 0 || saved.PushURL() != fixturePushURL || saved.Interval != "1h" || !saved.TreatPartialUnhealthy {
		t.Fatalf("saved = %+v", saved)
	}
	var raw string
	if err := d.QueryRow(`SELECT config FROM dead_mans_switches WHERE job_id = 0`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "5bf66975") || !strings.Contains(raw, "vault-sealed:") {
		t.Fatalf("push URL stored in plaintext: %s", raw)
	}
	// A second save updates the one global row; a marker keeps the URL.
	saved.Config = `{"push_url":"` + credentials.RedactionMarker + `"}`
	saved.Enabled = false
	again, err := d.SaveDeadMansSwitch(saved)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != saved.ID || again.Enabled || again.PushURL() != fixturePushURL {
		t.Fatalf("again = %+v", again)
	}
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM dead_mans_switches`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows = %d, want one global row", n)
	}
}

func TestJobDeadMansSwitchLifecycle(t *testing.T) {
	d := setupTestDB(t)
	jobID := dmsJob(t, d, "Appdata")
	if _, err := d.GetJobDeadMansSwitch(jobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unconfigured job: %v", err)
	}
	saved, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: jobID, Enabled: true, Mode: "generic",
		PartialHealthy: true, Config: `{"push_url":"https://example.com/beat"}`})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.GetJobDeadMansSwitch(jobID)
	if err != nil || got.ID != saved.ID || !got.PartialHealthy || got.PushURL() != "https://example.com/beat" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: 999999, Mode: "generic"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}
	// Deleting the Job deletes its switch.
	if err := d.DeleteJob(jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetJobDeadMansSwitch(jobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after job delete: %v", err)
	}
}

func TestDeleteJobDeadMansSwitch(t *testing.T) {
	d := setupTestDB(t)
	jobID := dmsJob(t, d, "VMs")
	if err := d.DeleteJobDeadMansSwitch(jobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: jobID, Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/b"}`}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteJobDeadMansSwitch(jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetJobDeadMansSwitch(jobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestRecordDeadMansSwitchPing(t *testing.T) {
	d := setupTestDB(t)
	s, err := d.SaveDeadMansSwitch(DeadMansSwitch{Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/b"}`})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	if err := d.RecordDeadMansSwitchPing(s.ID, at, DeadMansSwitchOK, true, ""); err != nil {
		t.Fatal(err)
	}
	g, _ := d.GetGlobalDeadMansSwitch()
	if g.LastStatus != DeadMansSwitchOK || g.LastPingAt == nil || !g.LastPingAt.Equal(at) || g.LastError != "" {
		t.Fatalf("after ok: %+v", g)
	}
	long := strings.Repeat("x", 900)
	if err := d.RecordDeadMansSwitchPing(s.ID, at.Add(time.Minute), DeadMansSwitchDeliveryError, false, long); err != nil {
		t.Fatal(err)
	}
	g, _ = d.GetGlobalDeadMansSwitch()
	if g.LastStatus != DeadMansSwitchDeliveryError || len([]rune(g.LastError)) != MaxNotificationErrorRunes ||
		g.LastErrorAt == nil || !g.LastPingAt.Equal(at) {
		t.Fatalf("after error: %+v", g)
	}
	// A withheld unhealthy check-in sent nothing, so the last ping time stays.
	if err := d.RecordDeadMansSwitchPing(s.ID, at.Add(2*time.Minute), DeadMansSwitchUnhealthy, false, ""); err != nil {
		t.Fatal(err)
	}
	g, _ = d.GetGlobalDeadMansSwitch()
	if g.LastStatus != DeadMansSwitchUnhealthy || g.LastError != "" || g.LastErrorAt != nil {
		t.Fatalf("after unhealthy: %+v", g)
	}
}

func TestClaimDeadMansSwitchWarningIsHourly(t *testing.T) {
	d := setupTestDB(t)
	s, err := d.SaveDeadMansSwitch(DeadMansSwitch{Mode: "generic"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{now, true},
		{now.Add(30 * time.Minute), false},
		{now.Add(59 * time.Minute), false},
		{now.Add(61 * time.Minute), true},
		{now.Add(62 * time.Minute), false},
	} {
		got, err := d.ClaimDeadMansSwitchWarning(s.ID, tc.at, time.Hour)
		if err != nil || got != tc.want {
			t.Errorf("claim at %v = %v, %v; want %v", tc.at, got, err, tc.want)
		}
	}
}

func TestDeadMansSwitchOverview(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()
	ov, err := d.DeadMansSwitchOverview(ctx)
	if err != nil || ov.AnyEnabled() || ov.DeliveryErrors != 0 {
		t.Fatalf("empty overview = %+v, %v", ov, err)
	}
	a := dmsJob(t, d, "A")
	b := dmsJob(t, d, "B")
	sa, _ := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: a, Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/a"}`})
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: b, Enabled: false, Mode: "generic", Config: `{"push_url":"https://example.com/b"}`}); err != nil {
		t.Fatal(err)
	}
	_ = d.RecordDeadMansSwitchPing(sa.ID, time.Now(), DeadMansSwitchDeliveryError, false, "boom")
	ov, err = d.DeadMansSwitchOverview(ctx)
	if err != nil || !ov.AnyEnabled() || ov.GlobalEnabled || ov.EnabledJobs != 1 || ov.DeliveryErrors != 1 {
		t.Fatalf("overview = %+v, %v", ov, err)
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/g"}`}); err != nil {
		t.Fatal(err)
	}
	ov, _ = d.DeadMansSwitchOverview(ctx)
	if !ov.GlobalEnabled || ov.GlobalStatus != "" {
		t.Fatalf("overview = %+v", ov)
	}
}

func TestDeadMansSwitchSealedAtRestAndCountedWhenLocked(t *testing.T) {
	d := setupTestDB(t)
	// Written before a key existed (key-less tooling), then sealed on boot.
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{Enabled: true, Mode: "healthchecks", Config: `{"push_url":"` + fixturePushURL + `"}`}); err != nil {
		t.Fatal(err)
	}
	d.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	if _, err := d.SealSecretsAtRest(); err != nil {
		t.Fatal(err)
	}
	var raw string
	_ = d.QueryRow(`SELECT config FROM dead_mans_switches`).Scan(&raw)
	if strings.Contains(raw, "5bf66975") {
		t.Fatalf("not sealed: %s", raw)
	}
	d.SetCredentialKey([]byte("fedcba9876543210fedcba9876543210"))
	g, _ := d.GetGlobalDeadMansSwitch()
	if !credentials.IsLocked(g.Config) {
		t.Fatalf("expected locked config, got %s", g.Config)
	}
	n, err := d.CountLockedCredentials()
	if err != nil || n != 1 {
		t.Fatalf("locked = %d, %v", n, err)
	}
}

func TestUpgradedDatabaseGainsDeadMansSwitchTable(t *testing.T) {
	path := legacyDB(t, map[string]string{"notifications_enabled": "true"})
	d := openAt(t, path)
	g, err := d.GetGlobalDeadMansSwitch()
	if err != nil || g.Enabled {
		t.Fatalf("upgraded global = %+v, %v", g, err)
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{Enabled: true, Mode: "generic", Config: `{"push_url":"https://example.com/g"}`}); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	// Re-opening re-runs every migration idempotently and keeps the row.
	d2 := openAt(t, path)
	g, err = d2.GetGlobalDeadMansSwitch()
	if err != nil || !g.Enabled {
		t.Fatalf("after reopen = %+v, %v", g, err)
	}
	var trigger string
	if err := d2.QueryRow(`SELECT name FROM sqlite_master WHERE type='trigger' AND name='dead_mans_switches_job_deleted'`).Scan(&trigger); errors.Is(err, sql.ErrNoRows) {
		t.Fatal("job delete trigger missing")
	}
}

func TestDeadMansSwitchRefusesBadIDs(t *testing.T) {
	d := setupTestDB(t)
	if _, err := d.GetJobDeadMansSwitch(0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job 0 = %v", err)
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: -1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job -1 = %v", err)
	}
}

func TestDeadMansSwitchStorageErrorsAreWrapped(t *testing.T) {
	d := setupTestDB(t)
	jobID := dmsJob(t, d, "Appdata")
	if _, err := d.Exec(`DROP TABLE dead_mans_switches`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetGlobalDeadMansSwitch(); err == nil {
		t.Error("GetGlobalDeadMansSwitch succeeded without a table")
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: jobID, Mode: "generic", Config: "{}"}); err == nil {
		t.Error("SaveDeadMansSwitch succeeded without a table")
	}
	if err := d.DeleteJobDeadMansSwitch(jobID); err == nil {
		t.Error("DeleteJobDeadMansSwitch succeeded without a table")
	}
	if err := d.RecordDeadMansSwitchPing(1, time.Now(), DeadMansSwitchOK, true, ""); err == nil {
		t.Error("RecordDeadMansSwitchPing succeeded without a table")
	}
	if _, err := d.ClaimDeadMansSwitchWarning(1, time.Now(), time.Hour); err == nil {
		t.Error("ClaimDeadMansSwitchWarning succeeded without a table")
	}
	if _, err := d.DeadMansSwitchOverview(context.Background()); err == nil {
		t.Error("DeadMansSwitchOverview succeeded without a table")
	}
	if _, err := d.CountLockedCredentials(); err == nil {
		t.Error("CountLockedCredentials succeeded without a table")
	}
	if _, err := d.Exec(`PRAGMA foreign_keys = OFF; DROP TABLE jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SaveDeadMansSwitch(DeadMansSwitch{JobID: jobID, Mode: "generic", Config: "{}"}); err == nil {
		t.Error("SaveDeadMansSwitch succeeded without a jobs table")
	}
}

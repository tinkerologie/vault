package db

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

func openFresh801(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// The update journal holds an open update until it is closed (#801).
func TestContainerUpdateJournalRoundTrip(t *testing.T) {
	d := openFresh801(t)
	id, err := d.SaveContainerUpdateJournal(ContainerUpdateJournal{JobID: 1, RunID: 2, ContainerName: "app",
		OriginalID: "orig", RollbackName: "app-vault-rollback-orig", ImageRef: "lscr.io/x/app", Phase: "stopping"})
	if err != nil || id == 0 {
		t.Fatalf("insert = %d, %v", id, err)
	}
	if _, err := d.SaveContainerUpdateJournal(ContainerUpdateJournal{ID: id, ContainerName: "app", NewID: "new", Phase: "starting", Hold: true}); err != nil {
		t.Fatal(err)
	}
	rows, err := d.ListContainerUpdateJournal()
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %v, %v", rows, err)
	}
	if r := rows[0]; r.Phase != "starting" || r.NewID != "new" || r.OriginalID != "orig" || r.RunID != 2 || !r.Hold {
		t.Fatalf("row = %+v", r)
	}
	if age := time.Since(rows[0].UpdatedAt); age < -time.Minute || age > time.Minute {
		t.Fatalf("updated_at = %v", rows[0].UpdatedAt)
	}
	for want := 1; want <= 2; want++ {
		if n, err := d.NoteContainerUpdateRepairFailure(id); err != nil || n != want {
			t.Fatalf("attempt %d = %d, %v", want, n, err)
		}
	}
	if rows, _ := d.ListContainerUpdateJournal(); rows[0].RepairAttempts != 2 {
		t.Fatalf("attempts = %d", rows[0].RepairAttempts)
	}
	if err := d.DeleteContainerUpdateJournal(id); err != nil {
		t.Fatal(err)
	}
	if rows, _ := d.ListContainerUpdateJournal(); len(rows) != 0 {
		t.Fatalf("rows after delete = %v", rows)
	}
}

func TestContainerUpdateStateRoundTrip(t *testing.T) {
	d := openFresh801(t)
	s, err := d.GetContainerUpdateState("app")
	if err != nil || s.FailedDigest != "" || !s.FailedAt.IsZero() || s.ContainerName != "app" {
		t.Fatalf("unknown = %+v, %v", s, err)
	}
	at := time.Date(2026, 12, 13, 1, 2, 3, 0, time.UTC)
	s.FailedDigest, s.FailedError, s.FailedAt, s.PrivateWarnedAt, s.RetainedImageID = "sha256:bad", "unhealthy", at, at, "sha256:old"
	if err := d.SaveContainerUpdateState(s); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetContainerUpdateState("app")
	if err != nil || got.FailedDigest != "sha256:bad" || got.FailedError != "unhealthy" || !got.FailedAt.Equal(at) || !got.PrivateWarnedAt.Equal(at) || got.RetainedImageID != "sha256:old" {
		t.Fatalf("got = %+v, %v", got, err)
	}
	got.FailedDigest, got.FailedAt = "", time.Time{}
	if err := d.SaveContainerUpdateState(got); err != nil {
		t.Fatal(err)
	}
	if again, _ := d.GetContainerUpdateState("app"); again.FailedDigest != "" || !again.FailedAt.IsZero() || again.RetainedImageID != "sha256:old" {
		t.Fatalf("cleared = %+v", again)
	}
}

func TestContainerUpdateRepoErrorsOnAClosedDatabase(t *testing.T) {
	d := openFresh801(t)
	_ = d.Close()
	if _, err := d.SaveContainerUpdateJournal(ContainerUpdateJournal{ContainerName: "a", Phase: "x"}); err == nil {
		t.Error("insert on a closed database")
	}
	if _, err := d.SaveContainerUpdateJournal(ContainerUpdateJournal{ID: 1, ContainerName: "a"}); err == nil {
		t.Error("update on a closed database")
	}
	if err := d.DeleteContainerUpdateJournal(1); err == nil {
		t.Error("delete on a closed database")
	}
	if _, err := d.NoteContainerUpdateRepairFailure(1); err == nil {
		t.Error("count on a closed database")
	}
	if _, err := d.ListContainerUpdateJournal(); err == nil {
		t.Error("list on a closed database")
	}
	if _, err := d.GetContainerUpdateState("a"); err == nil {
		t.Error("get on a closed database")
	}
	if err := d.SaveContainerUpdateState(ContainerUpdateState{ContainerName: "a"}); err == nil {
		t.Error("save on a closed database")
	}
}

// Channels subscribed to backup.failure get container.update_failed once on
// upgrade, like vm.forced_poweroff.
func TestUpgradeSubscribesFailureChannelsToContainerUpdateFailed(t *testing.T) {
	path := legacyDB(t, map[string]string{"discord_webhook_url": fixtureWebhook, "discord_notify_on": "failure"})
	d := openAt(t, path)
	byType := channelsByType(t, d)
	updateEvent := string(notifyevents.ContainerUpdateFailed)
	if u := byType["unraid"][0]; !slices.Contains(u.Events, updateEvent) {
		t.Fatalf("Unraid events = %v", u.Events)
	}
	discord := byType["discord"][0]
	discord.Events = slices.DeleteFunc(discord.Events, func(e string) bool { return e == updateEvent })
	if _, err := d.writer().Exec(`UPDATE notification_channels SET events = ? WHERE id = ?`, eventsJSON(discord.Events), discord.ID); err != nil {
		t.Fatal(err)
	}
	if err := subscribeFailureChannelsOnce(d.writer(), notifyevents.ContainerUpdateFailed, ContainerUpdateFailedEventMigrationKey); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.GetNotificationChannel(discord.ID); slices.Contains(got.Events, updateEvent) {
		t.Fatal("re-subscribed after the operator unsubscribed")
	}
}

// The observation window lands on upgraded Jobs at its default.
func TestAutoUpdateObserveSecondsDefaults(t *testing.T) {
	d := openFresh801(t)
	id, err := d.CreateJob(Job{Name: "a", BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	j, _ := d.GetJob(id)
	if j.AutoUpdateObserveSeconds != DefaultAutoUpdateObserveSeconds {
		t.Fatalf("observe = %d", j.AutoUpdateObserveSeconds)
	}
	j.AutoUpdateObserveSeconds = 120
	if err := d.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	if j, _ = d.GetJob(id); j.AutoUpdateObserveSeconds != 120 {
		t.Fatalf("observe after update = %d", j.AutoUpdateObserveSeconds)
	}
	for in, want := range map[int]int{0: 30, 10: 30, 120: 120, 9000: 300} {
		if got := (Job{AutoUpdateObserveSeconds: in}).EffectiveAutoUpdateObserve(); got != want {
			t.Errorf("EffectiveAutoUpdateObserve(%d) = %d, want %d", in, got, want)
		}
	}
}

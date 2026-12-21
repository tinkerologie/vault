package notify

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestDrillEventsAreRegistered(t *testing.T) {
	failure, ok := LookupEvent(EventDrillFailure)
	if !ok || !failure.Failure || failure.BackupOutcome || failure.OffByDefault || failure.Group != "Restore Drill" || failure.Label == "" {
		t.Fatalf("drill.failure = %+v, %v", failure, ok)
	}
	success, ok := LookupEvent(EventDrillSuccess)
	if !ok || success.Failure || success.BackupOutcome || !success.OffByDefault || success.Group != "Restore Drill" {
		t.Fatalf("drill.success = %+v, %v", success, ok)
	}
}

// A new channel subscribes to every event except the opt-in ones.
func TestDefaultEventKeysLeaveOutOffByDefaultEvents(t *testing.T) {
	keys := DefaultEventKeys()
	if !slices.Contains(keys, string(EventDrillFailure)) || !slices.Contains(keys, string(EventBackupFailure)) {
		t.Fatalf("defaults = %v", keys)
	}
	if slices.Contains(keys, string(EventDrillSuccess)) {
		t.Fatalf("opt-in drill.success is a default: %v", keys)
	}
	if !slices.Contains(EventKeys(), string(EventDrillSuccess)) {
		t.Fatal("drill.success missing from the full registry")
	}
}

func TestDrillMessage(t *testing.T) {
	rp := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		outcome   DrillOutcome
		wantEvent Event
		wantOK    bool
	}{
		{"failed", DrillOutcome{Status: db.DrillStatusFailed, Failed: []string{"postgres: replay failed"}}, EventDrillFailure, true},
		{"partial with a failed item", DrillOutcome{Status: db.DrillStatusPartial, Failed: []string{"x"}}, EventDrillFailure, true},
		{"partial with only skipped items", DrillOutcome{Status: db.DrillStatusPartial}, "", false},
		{"passed", DrillOutcome{Status: db.DrillStatusPassed}, EventDrillSuccess, true},
		{"skipped", DrillOutcome{Status: db.DrillStatusSkipped}, "", false},
		{"cancelled", DrillOutcome{Status: db.DrillStatusCancelled, Failed: []string{"x"}}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.outcome.JobName, tc.outcome.RestorePointAt, tc.outcome.Summary = "Databases", &rp, "1 of 2 passed, 1 failed"
			m, ok := DrillMessage(tc.outcome)
			if ok != tc.wantOK || m.Event != tc.wantEvent {
				t.Fatalf("message = %+v, %v", m, ok)
			}
			if !ok {
				return
			}
			if m.Source != "Databases" || !strings.Contains(m.Subject, `"Databases"`) {
				t.Fatalf("subject = %q", m.Subject)
			}
			fields := map[string]string{}
			for _, f := range m.Fields {
				fields[f.Name] = f.Value
			}
			if fields["Restore Point"] != "2026-12-06 03:00 UTC" || fields["Result"] != "1 of 2 passed, 1 failed" {
				t.Fatalf("fields = %v", fields)
			}
			if tc.wantEvent == EventDrillFailure {
				if m.Severity != SeverityCritical || !strings.Contains(fields["Failed"], tc.outcome.Failed[0]) {
					t.Fatalf("failure message = %+v", m)
				}
			} else if m.Severity != SeveritySuccess {
				t.Fatalf("success severity = %q", m.Severity)
			}
		})
	}
}

// The Failed field is bounded however many items fail.
func TestDrillMessageBoundsFailedItems(t *testing.T) {
	var failed []string
	for range 50 {
		failed = append(failed, strings.Repeat("x", 200))
	}
	m, _ := DrillMessage(DrillOutcome{JobName: "j", Status: db.DrillStatusFailed, Failed: failed})
	for _, f := range m.Fields {
		if f.Name == "Failed" && len([]rune(f.Value)) > 1001 {
			t.Fatalf("Failed field is %d runes", len([]rune(f.Value)))
		}
	}
}

// Drill events follow the Job's channel selection and ignore Notify On.
func TestDrillEventsFollowTheJobsChannels(t *testing.T) {
	store := &fakeStore{
		channels: []db.NotificationChannel{
			channel(1, "ops", EventDrillFailure), channel(2, "chat", EventDrillFailure, EventDrillSuccess), channel(3, "backups", EventBackupFailure),
		},
		allow: map[int64][]int64{7: {2}},
	}
	failure, _ := DrillMessage(DrillOutcome{JobName: "j", Status: db.DrillStatusFailed, Failed: []string{"x"}})
	success, _ := DrillMessage(DrillOutcome{JobName: "j", Status: db.DrillStatusPassed})
	for _, tc := range []struct {
		name  string
		msg   Message
		route Route
		want  []string
	}{
		{"failure to every subscribed channel", failure, Route{JobID: 8, NotifyOn: "never"}, []string{"chat", "ops"}},
		{"failure follows the job selection", failure, Route{JobID: 7}, []string{"chat"}},
		{"success only where opted in", success, Route{JobID: 8}, []string{"chat"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestDispatcher(t, store)
			d.Dispatch(tc.msg, tc.route)
			d.Wait()
			if got := testRecorder.names(); !slices.Equal(got, tc.want) {
				t.Fatalf("delivered to %v, want %v", got, tc.want)
			}
		})
	}
}

// Alerts name a reason category, never the drill's error text (#795).
func TestDrillFailureReason(t *testing.T) {
	for _, tc := range []struct {
		item db.RestoreDrillItem
		want string
	}{
		{db.RestoreDrillItem{OOMKilled: true, ErrorSummary: "Restoring the item failed: x"}, DrillReasonOutOfMemory},
		{db.RestoreDrillItem{ErrorSummary: "Could not hold the Destination for the drill: sftp://nas/x"}, DrillReasonDestination},
		{db.RestoreDrillItem{ErrorSummary: "Could not read the backup's file list: 403"}, DrillReasonDestination},
		{db.RestoreDrillItem{ErrorSummary: "Restoring the item failed: EOF"}, DrillReasonDestination},
		{db.RestoreDrillItem{ErrorSummary: "The backup recorded SQLite databases for this item, but its file list holds none"}, DrillReasonMissingDatabase},
		{db.RestoreDrillItem{ErrorSummary: "integrity_check: malformed"}, DrillReasonCheckFailed},
		{db.RestoreDrillItem{}, DrillReasonCheckFailed},
		// Docker Restore Drills (#794), with their real error texts.
		{db.RestoreDrillItem{OOMKilled: true, ErrorSummary: "Replaying the dump failed: the database server ran out of its 1.0 GiB memory limit and was killed"}, DrillReasonOutOfMemory},
		{db.RestoreDrillItem{ErrorSummary: "The PostgreSQL drill did not finish within 10m0s: Replaying the dump failed: context deadline exceeded"}, DrillReasonTimedOut},
		{db.RestoreDrillItem{ErrorSummary: "The MySQL drill did not finish within 2m0s: Looking up the image timed out: context deadline exceeded"}, DrillReasonTimedOut},
		{db.RestoreDrillItem{Status: db.DrillItemSkipped, ErrorSummary: "Docker is not available to run the drill: Cannot connect to the Docker daemon"}, DrillReasonDocker},
		{db.RestoreDrillItem{ErrorSummary: "Could not create the throwaway PostgreSQL container: conflict"}, DrillReasonDocker},
		{db.RestoreDrillItem{ErrorSummary: "Starting the throwaway Redis server failed: port is busy"}, DrillReasonDocker},
		{db.RestoreDrillItem{Status: db.DrillItemSkippedImageMissing, ErrorSummary: "The image postgres:16 is not on this server, and a Restore Drill never downloads one"}, DrillReasonImageMissing},
		{db.RestoreDrillItem{ErrorSummary: "Replaying the dump failed: command \"psql\" exited 3: psql:<stdin>:12: ERROR: syntax error"}, DrillReasonCheckFailed},
		{db.RestoreDrillItem{ErrorSummary: "The Database Dump is damaged: the dump is empty"}, DrillReasonCheckFailed},
		{db.RestoreDrillItem{ErrorSummary: "The Backup Run could not capture this Database Dump, so there is nothing to replay"}, DrillReasonMissingDatabase},
		{db.RestoreDrillItem{ErrorSummary: "The Restore Point's Database Dump is mysql, not postgres"}, DrillReasonMissingDatabase},
		// Drill Targets (#856).
		{db.RestoreDrillItem{ErrorSummary: "Starting the drill target's PostgreSQL server failed: conflict"}, DrillReasonTarget},
		{db.RestoreDrillItem{ErrorSummary: "Replaying the dump failed: ERROR. Putting the drill target pg back failed (reconnecting network br0: busy)"}, DrillReasonTarget},
		{db.RestoreDrillItem{Status: db.DrillItemSkipped, ErrorSummary: "Not tested: the drill target pg cannot be used: a Job backs it up"}, DrillReasonTarget},
	} {
		if got := DrillFailureReason(tc.item); got != tc.want {
			t.Errorf("DrillFailureReason(%q) = %q, want %q", tc.item.ErrorSummary, got, tc.want)
		}
	}
}

package notify

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBackupMessage(t *testing.T) {
	for _, tc := range []struct {
		status   string
		event    Event
		severity Severity
		title    string
		subject  string
		body     string
	}{
		{"completed", EventBackupSuccess, SeveritySuccess, "✅ Backup Completed", "Backup job 'Nightly' completed", "Backed up 3 items (1 MB)"},
		{"partial", EventBackupPartial, SeverityWarning, "⚠️ Backup Partially Completed", "Backup job 'Nightly' partially completed", "3 items succeeded, 1 failed"},
		{"failed", EventBackupFailure, SeverityCritical, "❌ Backup Failed", "Backup job 'Nightly' failed", "all 4 items failed"},
		{"stalled", EventBackupFailure, SeverityCritical, "❌ Backup Stalled", "Backup job 'Nightly' stalled", "The watchdog stopped a backup that had stopped making progress."},
	} {
		m, ok := BackupMessage(BackupOutcome{JobName: "Nightly", Status: tc.status, Done: 3, Failed: 1, SizeBytes: 1 << 20, Duration: 65 * time.Second, FailedNames: []string{"plex"}})
		if !ok || m.Event != tc.event || m.Severity != tc.severity || m.Title != tc.title || m.Subject != tc.subject || m.Body != tc.body || m.Source != "Nightly" {
			t.Errorf("%s: got %+v", tc.status, m)
		}
		for _, want := range []Field{{Name: "Duration", Value: "1m 5s"}, {Name: "Size", Value: "1 MB"}, {Name: "Items", Value: "3/4 succeeded"}, {Name: "Failed Items", Value: "plex"}} {
			if !slices.Contains(m.Fields, want) {
				t.Errorf("%s: fields %+v missing %+v", tc.status, m.Fields, want)
			}
		}
	}
	if _, ok := BackupMessage(BackupOutcome{Status: "cancelled"}); ok {
		t.Fatal("an operator cancellation produced a message")
	}
	long, _ := BackupMessage(BackupOutcome{Status: "failed", FailedNames: []string{strings.Repeat("x", 500)}})
	if n := len([]rune(long.Fields[len(long.Fields)-1].Value)); n > 200 {
		t.Fatalf("failed item list not capped: %d", n)
	}
}

func TestRestoreMessage(t *testing.T) {
	ok := RestoreMessage("plex", "container", nil)
	if ok.Event != EventRestoreSuccess || ok.Subject != "Restore of 'plex' completed" || ok.Body != "Item was restored successfully" || ok.Severity != SeveritySuccess {
		t.Fatalf("success = %+v", ok)
	}
	bad := RestoreMessage("plex", "", errors.New("disk full"))
	if bad.Event != EventRestoreFailure || bad.Subject != "Restore of 'plex' failed" || bad.Body != "disk full" || bad.Severity != SeverityCritical {
		t.Fatalf("failure = %+v", bad)
	}
}

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		300 * time.Millisecond: "<1s",
		45 * time.Second:       "45s",
		303 * time.Second:      "5m 3s",
		7800 * time.Second:     "2h 10m",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestTestMessageNeverMentions(t *testing.T) {
	m := TestMessage()
	if m.Event != "" || shouldMention("always", m) {
		t.Fatal("a channel test must not mention anyone")
	}
}

func TestItemsMissingMessage(t *testing.T) {
	m := ItemsMissingMessage("Nightly", 2)
	if m.Event != EventItemsMissing || m.Severity != SeverityWarning || m.Subject != `Backup job "Nightly" has 2 missing item(s)` || m.Source != "Nightly" {
		t.Fatalf("message = %+v", m)
	}
	spec, ok := LookupEvent(EventItemsMissing)
	if !ok || spec.BackupOutcome || spec.Group != "Backup Run" {
		t.Fatalf("spec = %+v, registered %v", spec, ok)
	}
}

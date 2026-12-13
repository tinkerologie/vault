package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestVMForcedPoweroffEventIsRegistered(t *testing.T) {
	spec, ok := LookupEvent(EventVMForcedPoweroff)
	if !ok || spec.BackupOutcome || !spec.Failure || spec.Group != "Backup Run" || spec.Label == "" {
		t.Fatalf("spec = %+v, registered %v", spec, ok)
	}
	// The db upgrade writes the same key as data.
	if string(EventVMForcedPoweroff) != db.VMForcedPoweroffEvent {
		t.Fatalf("event key %q differs from the db migration's %q", EventVMForcedPoweroff, db.VMForcedPoweroffEvent)
	}
}

func TestVMForcedPoweroffMessageNamesTheVM(t *testing.T) {
	m := VMForcedPoweroffMessage("Nightly", "win11", 5*time.Minute, "did not shut down within 5m0s")
	if m.Event != EventVMForcedPoweroff || m.Severity != SeverityWarning || m.Source != "Nightly" {
		t.Fatalf("message = %+v", m)
	}
	if m.Subject != `VM "win11" was forced off during backup job "Nightly"` {
		t.Fatalf("subject = %q", m.Subject)
	}
	if !strings.Contains(m.Body, "did not shut down within 5m0s") || !strings.Contains(m.Body, "Graceful shutdown timeout") {
		t.Fatalf("body = %q", m.Body)
	}
	fields := map[string]string{}
	for _, f := range m.Fields {
		fields[f.Name] = f.Value
	}
	if fields["VM"] != "win11" || fields["Graceful shutdown timeout"] != "5m 0s" {
		t.Fatalf("fields = %v", fields)
	}
}

// A Backup Run message carries per-item notes, such as why a cold VM backup
// was aborted, so the failure alert says what happened.
func TestBackupMessageCarriesNotes(t *testing.T) {
	m, ok := BackupMessage(BackupOutcome{JobName: "VMs", Status: "failed", Failed: 1, FailedNames: []string{"win11"},
		Notes: []string{"VM win11 did not shut down within 5m0s; failure policy is abort", "second"}})
	if !ok {
		t.Fatal("no message")
	}
	var notes string
	for _, f := range m.Fields {
		if f.Name == "Notes" {
			notes = f.Value
		}
	}
	if !strings.Contains(notes, "failure policy is abort") || !strings.Contains(notes, "second") {
		t.Fatalf("notes field = %q in %+v", notes, m.Fields)
	}
	if m, _ := BackupMessage(BackupOutcome{JobName: "x", Status: "completed"}); len(m.Fields) != 3 {
		t.Fatalf("a run without notes gained fields: %+v", m.Fields)
	}
}

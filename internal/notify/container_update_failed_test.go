package notify

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestContainerUpdateFailedEventIsRegistered(t *testing.T) {
	spec, ok := LookupEvent(EventContainerUpdateFailed)
	if !ok || spec.BackupOutcome || !spec.Failure || spec.Group != "Backup Run" || spec.Label == "" {
		t.Fatalf("spec = %+v, registered %v", spec, ok)
	}
	if string(EventContainerUpdateFailed) != db.ContainerUpdateFailedEvent {
		t.Fatalf("event key %q differs from the db migration's %q", EventContainerUpdateFailed, db.ContainerUpdateFailedEvent)
	}
}

func TestContainerUpdateFailedMessage(t *testing.T) {
	m := ContainerUpdateFailedMessage("Nightly", "plex", "starting the original again failed: port in use")
	if m.Event != EventContainerUpdateFailed || m.Severity != SeverityCritical || m.Source != "Nightly" {
		t.Fatalf("message = %+v", m)
	}
	if !strings.Contains(m.Subject, `"plex"`) || !strings.Contains(m.Body, "port in use") || !strings.Contains(m.Body, "Restore Point") {
		t.Fatalf("message = %+v", m)
	}
	if m := ContainerUpdateFailedMessage("", "plex", "x"); m.Source != "Vault" {
		t.Fatalf("source = %q", m.Source)
	}
}

func TestContainerUpdateAttentionMessage(t *testing.T) {
	m := ContainerUpdateAttentionMessage("", "plex", "plex is now a container Vault did not create")
	if m.Event != EventContainerUpdateFailed || m.Source != "Vault" || !strings.Contains(m.Title, "Attention") {
		t.Fatalf("message = %+v", m)
	}
	if !strings.Contains(m.Subject, `"plex"`) || !strings.Contains(m.Body, "did not create") || !strings.Contains(m.Body, "Docker tab") {
		t.Fatalf("message = %+v", m)
	}
}

package notify

import (
	"fmt"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/format"
)

// Severity is how urgent a message is. Providers map it to their own colour,
// priority or importance.
type Severity string

const (
	SeveritySuccess  Severity = "success"
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// Field is one labelled value, such as "Duration: 5m 3s".
type Field struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Message is a provider-neutral notification. Every provider renders the same
// Message, so all channels report an event consistently.
type Message struct {
	Event    Event
	Severity Severity
	// Title is a short headline, such as "Backup Completed".
	Title string
	// Subject is a one-line plain-text summary naming the subject, such as
	// "Backup job 'Nightly' completed". The Unraid channel uses it as is.
	Subject string
	// Body is plain-text detail.
	Body string
	// Source is the Job or item the message is about.
	Source string
	Fields []Field
	Time   time.Time
}

// BackupOutcome is a finished Backup Run as the runner reports it.
type BackupOutcome struct {
	JobName string
	// Status is "completed", "partial", "failed" or "stalled" (a watchdog
	// stop). Other statuses, such as an operator cancellation, send nothing.
	Status      string
	Done        int
	Failed      int
	SizeBytes   int64
	Duration    time.Duration
	FailedNames []string
	// Notes are short per-item explanations, such as why a cold VM backup
	// was aborted.
	Notes []string
}

// FieldNotes names the Backup Run message field that carries per-item
// notes, such as why a cold VM backup was aborted.
const FieldNotes = "Notes"

// BackupMessage renders a Backup Run outcome. ok is false for statuses that
// never notify.
func BackupMessage(o BackupOutcome) (Message, bool) {
	m := Message{Source: o.JobName, Time: time.Now().UTC()}
	switch o.Status {
	case "completed":
		m.Event, m.Severity, m.Title = EventBackupSuccess, SeveritySuccess, "✅ Backup Completed"
		m.Subject = fmt.Sprintf("Backup job '%s' completed", o.JobName)
		m.Body = fmt.Sprintf("Backed up %d items (%s)", o.Done, format.Bytes(float64(o.SizeBytes)))
	case "partial":
		m.Event, m.Severity, m.Title = EventBackupPartial, SeverityWarning, "⚠️ Backup Partially Completed"
		m.Subject = fmt.Sprintf("Backup job '%s' partially completed", o.JobName)
		m.Body = fmt.Sprintf("%d items succeeded, %d failed", o.Done, o.Failed)
	case "failed":
		m.Event, m.Severity, m.Title = EventBackupFailure, SeverityCritical, "❌ Backup Failed"
		m.Subject = fmt.Sprintf("Backup job '%s' failed", o.JobName)
		m.Body = fmt.Sprintf("all %d items failed", o.Done+o.Failed)
	case "stalled":
		m.Event, m.Severity, m.Title = EventBackupFailure, SeverityCritical, "❌ Backup Stalled"
		m.Subject = fmt.Sprintf("Backup job '%s' stalled", o.JobName)
		m.Body = "The watchdog stopped a backup that had stopped making progress."
	default:
		return Message{}, false
	}
	m.Fields = []Field{
		{Name: "Duration", Value: Duration(o.Duration)},
		{Name: "Size", Value: format.Bytes(float64(o.SizeBytes))},
	}
	if speed, ok := format.Throughput(o.SizeBytes, o.Duration); ok {
		m.Fields = append(m.Fields, Field{Name: "Speed", Value: speed})
	}
	m.Fields = append(m.Fields, Field{Name: "Items", Value: fmt.Sprintf("%d/%d succeeded", o.Done, o.Done+o.Failed)})
	if len(o.FailedNames) > 0 {
		m.Fields = append(m.Fields, Field{Name: "Failed Items", Value: truncate(strings.Join(o.FailedNames, ", "), 200)})
	}
	if len(o.Notes) > 0 {
		m.Fields = append(m.Fields, Field{Name: FieldNotes, Value: truncate(strings.Join(o.Notes, "\n"), 1000)})
	}
	return m, true
}

// RestoreMessage renders a finished item restore.
func RestoreMessage(itemName, itemType string, restoreErr error) Message {
	m := Message{Source: itemName, Time: time.Now().UTC()}
	if itemType != "" {
		m.Fields = []Field{{Name: "Type", Value: itemType}}
	}
	if restoreErr != nil {
		m.Event, m.Severity, m.Title = EventRestoreFailure, SeverityCritical, "❌ Restore Failed"
		m.Subject = fmt.Sprintf("Restore of '%s' failed", itemName)
		m.Body = restoreErr.Error()
		m.Fields = append(m.Fields, Field{Name: "Error", Value: truncate(restoreErr.Error(), 256)})
		return m
	}
	m.Event, m.Severity, m.Title = EventRestoreSuccess, SeveritySuccess, "✅ Restore Completed"
	m.Subject = fmt.Sprintf("Restore of '%s' completed", itemName)
	m.Body = "Item was restored successfully"
	return m
}

// AnomalyParams carries what an Anomaly notification shows.
type AnomalyParams struct {
	// Severity is "critical", "warning" or "info".
	Severity string
	// ScopeKind is "job" or "destination".
	ScopeKind string
	// ScopeName is the Job or Destination name.
	ScopeName string
	Summary   string
	// Details is the Anomaly's structured JSON context.
	Details string
	// IsUpdate is true when an open Anomaly escalated.
	IsUpdate bool
}

// AnomalyMessage renders a raised or escalated Anomaly.
func AnomalyMessage(p AnomalyParams) Message {
	action := "Raised"
	if p.IsUpdate {
		action = "Escalated"
	}
	m := Message{
		Event:    EventAnomaly,
		Severity: anomalySeverity(p.Severity),
		Title:    fmt.Sprintf("Anomaly %s: %s", action, p.Summary),
		Subject:  fmt.Sprintf("Anomaly detected: %s", p.Summary),
		Body:     renderAnomalyDetails(p.Details),
		Time:     time.Now().UTC(),
	}
	if p.ScopeName != "" {
		m.Fields = append(m.Fields, Field{Name: scopeLabel(p.ScopeKind), Value: p.ScopeName})
	}
	m.Fields = append(m.Fields, Field{Name: "Severity", Value: p.Severity})
	if m.Body != "" {
		m.Fields = append(m.Fields, Field{Name: "Context", Value: truncate(m.Body, 256)})
	}
	return m
}

func anomalySeverity(s string) Severity {
	switch s {
	case "critical":
		return SeverityCritical
	case "warning":
		return SeverityWarning
	default:
		return SeverityInfo
	}
}

// TestMessage is what a channel test sends.
func TestMessage() Message {
	return Message{
		Severity: SeverityInfo,
		Title:    "🔔 Test Notification",
		Subject:  "Vault test notification",
		Body:     "Vault can deliver alerts to this Notification Channel.",
		Fields:   []Field{{Name: "Status", Value: "Connection verified"}},
		Time:     time.Now().UTC(),
	}
}

// Duration renders a run's duration: "<1s" for sub-second work, otherwise
// "45s", "5m 3s" or "2h 10m".
func Duration(d time.Duration) string {
	if d >= 0 && d < time.Second {
		return "<1s"
	}
	seconds := int(d.Round(time.Second).Seconds())
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm %ds", seconds/60, seconds%60)
	default:
		return fmt.Sprintf("%dh %dm", seconds/3600, (seconds%3600)/60)
	}
}

// ItemsMissingMessage reports Job items that no longer exist on this server
// and were skipped by a Backup Run.
func ItemsMissingMessage(jobName string, count int) Message {
	return Message{
		Event:    EventItemsMissing,
		Severity: SeverityWarning,
		Title:    "⚠️ Items Missing",
		Subject:  fmt.Sprintf("Backup job %q has %d missing item(s)", jobName, count),
		Body:     "Some backed-up items no longer exist on this server and were skipped. Open Vault → Jobs to review and remove them.",
		Source:   jobName,
		Time:     time.Now(),
	}
}

// VMForcedPoweroffMessage reports a cold VM backup that powered a guest off
// because its graceful shutdown failed (#836).
func VMForcedPoweroffMessage(jobName, vm string, timeout time.Duration, reason string) Message {
	return Message{
		Event:    EventVMForcedPoweroff,
		Severity: SeverityWarning,
		Title:    "⚠️ VM Forced Off",
		Subject:  fmt.Sprintf("VM %q was forced off during backup job %q", vm, jobName),
		Body: fmt.Sprintf("The VM %s, so the cold backup powered it off and continued. "+
			"The guest may need a disk check. Raise the Job's Graceful shutdown timeout, or choose to abort instead.", reason),
		Source: jobName,
		Fields: []Field{
			{Name: "VM", Value: vm},
			{Name: "Graceful shutdown timeout", Value: Duration(timeout)},
		},
		Time: time.Now().UTC(),
	}
}

// ContainerUpdateFailedMessage reports a post-backup auto-update (#801), or
// the repair of an interrupted one, that left a container not running.
// jobName is empty for a repair at daemon start.
func ContainerUpdateFailedMessage(jobName, container, detail string) Message {
	source := jobName
	if source == "" {
		source = "Vault"
	}
	return Message{
		Event:    EventContainerUpdateFailed,
		Severity: SeverityCritical,
		Title:    "❌ Container Left Stopped",
		Subject:  fmt.Sprintf("Container %q is not running after its auto-update", container),
		Body: fmt.Sprintf("Vault could not bring %s back after updating its image: %s. "+
			"Start it from the Unraid Docker tab; the Backup Run's Restore Point holds its data from before the update.", container, detail),
		Source: source,
		Fields: []Field{{Name: "Container", Value: container}},
		Time:   time.Now().UTC(),
	}
}

// ContainerUpdateAttentionMessage reports the repair of an interrupted
// post-backup auto-update (#801) that Vault stopped short of: it left a
// container it does not own alone, found the original gone, left a stale
// update's container stopped, or Docker refused the repair too often.
func ContainerUpdateAttentionMessage(jobName, container, detail string) Message {
	m := ContainerUpdateFailedMessage(jobName, container, detail)
	m.Title = "⚠️ Container Update Needs Attention"
	m.Subject = fmt.Sprintf("Vault stopped repairing the auto-update of %q", container)
	m.Body = fmt.Sprintf("Vault did not finish repairing an interrupted auto-update of %s: %s. "+
		"Check %s in the Unraid Docker tab; the Backup Run's Restore Point holds its data from before the update.", container, detail, container)
	return m
}

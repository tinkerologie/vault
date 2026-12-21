package notify

import (
	"fmt"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// DrillOutcome is a finished Restore Drill (#795) as the drill alerts report
// it.
type DrillOutcome struct {
	JobName string
	// Status is the drill's rolled-up status (db.DrillStatus*).
	Status string
	// Summary is the drill's own summary, such as "1 of 2 passed, 1 failed".
	Summary        string
	RestorePointAt *time.Time
	// Failed names each failed Database Dump with its reason category
	// (DrillFailureReason), never the drill's raw error text.
	Failed []string
	// TargetsNotPutBack names each Drill Target the drill did not put back
	// (#856), with the item it was for. It is alerted whatever the drill's
	// status, a cancelled one included: the target needs the operator.
	TargetsNotPutBack []string
}

// DrillMessage renders a Restore Drill outcome. drill.failure is sent for a
// failed drill and for a partial one with a failed Database Dump; a partial
// drill whose only gaps were skipped is neither failed nor proven, and sends
// nothing. drill.success is sent for a passed drill. Skipped and cancelled
// drills send nothing.
func DrillMessage(o DrillOutcome) (Message, bool) {
	m := Message{Source: o.JobName, Time: time.Now().UTC()}
	switch {
	case len(o.TargetsNotPutBack) > 0:
		m.Event, m.Severity, m.Title = EventDrillFailure, SeverityCritical, "❌ Restore Drill Left A Drill Target Changed"
		m.Subject = fmt.Sprintf("Restore Drill of job %q did not put a drill target back", o.JobName)
		m.Body = "A drill target was not put back as it was before the Restore Drill: it may be stopped or off its networks. " +
			"Check the Restore Drills card on Disaster Recovery and put it back."
	case o.Status == db.DrillStatusFailed || (o.Status == db.DrillStatusPartial && len(o.Failed) > 0):
		m.Event, m.Severity, m.Title = EventDrillFailure, SeverityCritical, "❌ Restore Drill Failed"
		m.Subject = fmt.Sprintf("Restore Drill of job %q failed", o.JobName)
		m.Body = "A Database Dump in the Restore Point could not be restored and loaded. " +
			"Check the Restore Drills card on Disaster Recovery, then run a backup and drill again."
	case o.Status == db.DrillStatusPassed:
		m.Event, m.Severity, m.Title = EventDrillSuccess, SeveritySuccess, "✅ Restore Drill Passed"
		m.Subject = fmt.Sprintf("Restore Drill of job %q passed", o.JobName)
		m.Body = "Every Database Dump in the Restore Point was restored and loaded."
	default:
		return Message{}, false
	}
	if o.RestorePointAt != nil {
		m.Fields = append(m.Fields, Field{Name: "Restore Point", Value: o.RestorePointAt.UTC().Format("2006-01-02 15:04 UTC")})
	}
	if o.Summary != "" {
		m.Fields = append(m.Fields, Field{Name: "Result", Value: o.Summary})
	}
	if len(o.TargetsNotPutBack) > 0 {
		m.Fields = append(m.Fields, Field{Name: "Drill targets not put back", Value: truncate(strings.Join(o.TargetsNotPutBack, "\n"), 1000)})
	}
	if m.Event == EventDrillFailure && len(o.Failed) > 0 {
		m.Fields = append(m.Fields, Field{Name: "Failed", Value: truncate(strings.Join(o.Failed, "\n"), 1000)})
	}
	return m, true
}

// Drill failure reason categories. Alerts and Anomaly details carry one of
// these instead of the drill's error text, which can name remote paths,
// hosts or buckets; the full text stays on the Restore Drills card.
const (
	DrillReasonOutOfMemory     = "ran out of memory"
	DrillReasonDestination     = "could not read from the Destination"
	DrillReasonMissingDatabase = "a database the backup recorded is missing"
	DrillReasonCheckFailed     = "restore or integrity check failed"
	// Docker Restore Drills (#794).
	DrillReasonTimedOut     = "did not finish in time"
	DrillReasonImageMissing = "the database image is not on this server"
	DrillReasonDocker       = "Docker could not run the drill container"
	// Drill Targets (#856).
	DrillReasonTarget = "the drill target could not be used or put back"
)

// DrillFailureReason classifies a failed Restore Drill result.
func DrillFailureReason(it db.RestoreDrillItem) string {
	e := it.ErrorSummary
	switch {
	case it.OOMKilled:
		return DrillReasonOutOfMemory
	case it.Status == db.DrillItemSkippedImageMissing:
		return DrillReasonImageMissing
	case strings.Contains(e, " drill did not finish within "):
		return DrillReasonTimedOut
	case strings.Contains(e, "drill target"):
		return DrillReasonTarget
	case strings.HasPrefix(e, "Docker is not available"),
		strings.HasPrefix(e, "Could not create the throwaway"),
		strings.HasPrefix(e, "Starting the throwaway"):
		return DrillReasonDocker
	case strings.HasPrefix(e, "Could not hold the Destination"),
		strings.HasPrefix(e, "Could not read the backup's file list"),
		strings.HasPrefix(e, "Restoring the item failed"):
		return DrillReasonDestination
	case strings.HasPrefix(e, "The backup recorded"),
		strings.HasPrefix(e, "The Backup Run could not capture"),
		strings.HasPrefix(e, "The Restore Point's Database Dump is"):
		return DrillReasonMissingDatabase
	default:
		return DrillReasonCheckFailed
	}
}

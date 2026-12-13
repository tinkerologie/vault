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
	// Failed names each failed Database Dump with its reason.
	Failed []string
}

// DrillMessage renders a Restore Drill outcome. drill.failure is sent for a
// failed drill and for a partial one with a failed Database Dump; a partial
// drill whose only gaps were skipped is neither failed nor proven, and sends
// nothing. drill.success is sent for a passed drill. Skipped and cancelled
// drills send nothing.
func DrillMessage(o DrillOutcome) (Message, bool) {
	m := Message{Source: o.JobName, Time: time.Now().UTC()}
	switch {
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
	if m.Event == EventDrillFailure && len(o.Failed) > 0 {
		m.Fields = append(m.Fields, Field{Name: "Failed", Value: truncate(strings.Join(o.Failed, "\n"), 1000)})
	}
	return m, true
}

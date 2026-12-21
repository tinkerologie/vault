package drillops

import (
	"fmt"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/notify"
)

// Dispatcher is the part of notify.Dispatcher the drill alerts use.
type Dispatcher interface {
	Dispatch(msg notify.Message, route notify.Route)
}

// AnomalyObserver applies a finished drill to restore_drill_failed
// Anomalies. *anomaly.Evaluator satisfies it, nil included.
type AnomalyObserver interface {
	ObserveRestoreDrill(run db.RestoreDrillRun)
}

// Alerts returns the drill observer that sends drill.failure and
// drill.success to the Job's Notification Channels and hands the drill to
// Anomaly detection. Manual and scheduled drills alert alike. It never
// touches the Dead Man's Switch: a drill is not a Backup Run, so it neither
// checks in nor counts as a missed check-in. dispatcher and anomalies may be
// nil.
func Alerts(database *db.DB, dispatcher Dispatcher, anomalies AnomalyObserver) drill.Observer {
	return func(run db.RestoreDrillRun) {
		if dispatcher != nil {
			jobName := fmt.Sprintf("job %d", run.JobID)
			if job, err := database.GetJob(run.JobID); err == nil {
				jobName = job.Name
			}
			// Outbound alerts carry a reason category per item, never the
			// drill's error text: it can name remote paths, hosts or
			// buckets. The full text stays on the Restore Drills card.
			var failed, targets []string
			for _, it := range run.Items {
				if it.TargetCleanupFailed {
					targets = append(targets, diagnostics.RedactText(fmt.Sprintf("%s (for %s)", it.DesignatedContainer, it.ItemName)))
				}
				if it.Status != db.DrillItemFailed {
					continue
				}
				failed = append(failed, diagnostics.RedactText(fmt.Sprintf("%s (%s): %s",
					it.ItemName, it.DBEngine, notify.DrillFailureReason(it))))
			}
			if msg, ok := notify.DrillMessage(notify.DrillOutcome{
				JobName: jobName, Status: run.Status, Summary: diagnostics.RedactText(run.Summary),
				RestorePointAt: run.RestorePointCreatedAt, Failed: failed, TargetsNotPutBack: targets,
			}); ok {
				dispatcher.Dispatch(msg, notify.Route{JobID: run.JobID})
			}
		}
		if anomalies != nil {
			anomalies.ObserveRestoreDrill(run)
		}
	}
}

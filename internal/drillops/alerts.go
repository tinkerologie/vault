package drillops

import (
	"fmt"

	"github.com/tinkerologie/vault/internal/db"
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
			var failed []string
			for _, it := range run.Items {
				if it.Status != db.DrillItemFailed {
					continue
				}
				reason := it.ErrorSummary
				if it.OOMKilled {
					reason = "out of memory: " + reason
				}
				failed = append(failed, fmt.Sprintf("%s (%s): %s", it.ItemName, it.DBEngine, reason))
			}
			if msg, ok := notify.DrillMessage(notify.DrillOutcome{
				JobName: jobName, Status: run.Status, Summary: run.Summary,
				RestorePointAt: run.RestorePointCreatedAt, Failed: failed,
			}); ok {
				dispatcher.Dispatch(msg, notify.Route{JobID: run.JobID})
			}
		}
		if anomalies != nil {
			anomalies.ObserveRestoreDrill(run)
		}
	}
}

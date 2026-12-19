package anomaly

import (
	"log"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// anomalyRetentionDays is the default retention window for terminal-state
// (resolved/acknowledged/expected) anomalies when PruneOldAnomalies is called.
// Declared here so the daemon wiring and tests share the same constant.
const anomalyRetentionDays = 90

// EvaluateTrendDetectors runs all KindTrend detectors against every configured
// storage destination. It is called by the daemon's 5-minute ticker goroutine.
//
// For each destination, it:
//  1. Loads the most recent 90 days of capacity samples.
//  2. Builds a minimal EvalContext with the destination and capacity data.
//  3. Runs every detector returned by reg.Trend() through the existing
//     panic-recovering runDetector so a broken trend detector cannot prevent
//     the others from running.
//  4. Resolves the destination's open info/warning Anomalies from the
//     detectors that scored it, except the fingerprints this pass raised
//     (#943). A detector that skipped (ErrNoSignal), errored or panicked
//     vouches for nothing.
//
// Errors loading destinations are logged and abort the entire pass (no
// destinations to evaluate). Per-destination errors are logged and skipped
// so one bad destination doesn't stop the rest.
func (e *Evaluator) EvaluateTrendDetectors() {
	dests, err := e.db.ListStorageDestinations()
	if err != nil {
		log.Printf("WARN anomaly: EvaluateTrendDetectors: ListStorageDestinations: %v", err)
		return
	}

	detectors := e.reg.Trend()
	if len(detectors) == 0 {
		return
	}

	sensitivity := e.globalSensitivity()

	since := e.clock.Now().AddDate(0, 0, -anomalyRetentionDays)

	floorLookup := e.floorLookupFunc()

	for _, dest := range dests {
		samples, err := e.db.ListCapacitySamples(dest.ID, since)
		if err != nil {
			log.Printf("WARN anomaly: EvaluateTrendDetectors: ListCapacitySamples(dest %d): %v", dest.ID, err)
			continue
		}

		ec := EvalContext{
			JobRun:            nil,
			Job:               nil,
			Destination:       &dest,
			RecentRuns:        nil,
			Baseline:          nil,
			CapacitySamples:   samples,
			GlobalSensitivity: sensitivity,
			Clock:             e.clock,
			floorLookup:       floorLookup,
		}

		var evaluated, raised []string
		for _, det := range detectors {
			out, ok := e.runDetector(det, ec)
			if !ok {
				continue
			}
			evaluated = append(evaluated, det.Name())
			for _, a := range out {
				raised = append(raised, a.Fingerprint)
			}
		}
		e.resolveDestinationAnomalies(dest.ID, evaluated, raised)
	}

	log.Printf("INFO anomaly: EvaluateTrendDetectors: evaluated %d destination(s) with %d trend detector(s)",
		len(dests), len(detectors))
}

// PruneOldAnomalies deletes terminal-state anomalies older than retentionDays.
// Logs the count pruned if > 0; errors are logged and not propagated.
// Called by the daemon's trend ticker goroutine on each 5-minute tick.
func (e *Evaluator) PruneOldAnomalies() {
	cutoff := e.clock.Now().AddDate(0, 0, -anomalyRetentionDays)
	n, err := e.db.PruneOldAnomalies(cutoff)
	if err != nil {
		log.Printf("WARN anomaly: PruneOldAnomalies: %v", err)
		return
	}
	if n > 0 {
		log.Printf("INFO anomaly: pruned %d old terminal anomaly(s) older than %s",
			n, cutoff.Format(time.DateOnly))
	}
}

// resolveDestinationAnomalies resolves, after a trend pass over destination
// destID, its open Anomalies that the detectors in evaluated raised on an
// earlier pass and did not raise again on this one (#943). Unlike a Job's
// Anomalies, criticals resolve too: a trend detector scores measured free
// space, so a pass that scored the Destination and no longer fires is proof
// the condition has cleared. A skipped or failed pass resolves nothing.
func (e *Evaluator) resolveDestinationAnomalies(destID int64, evaluated, raised []string) {
	n, err := e.db.ResolveDestinationAnomaliesAfterPass(db.DestinationPassResolve{
		DestID:     destID,
		Detectors:  evaluated,
		Raised:     raised,
		Severities: []string{string(SeverityInfo), string(SeverityWarning), string(SeverityCritical)},
		ResolvedAt: e.clock.Now(),
	})
	if err != nil {
		log.Printf("WARN anomaly: resolveDestinationAnomalies(dest %d): %v", destID, err)
		return
	}
	if n > 0 {
		log.Printf("INFO anomaly: resolved %d anomaly(s) after trend pass of destination %d", n, destID)
		e.broadcastData("anomaly.bulk_resolved", map[string]any{
			"destination_id": destID,
			"count":          n,
		})
	}
}

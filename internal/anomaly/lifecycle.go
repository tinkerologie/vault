package anomaly

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/tinkerologie/vault/internal/db"
)

// persist saves a newly-detected anomaly, handling the insert-or-refresh path
// with optional escalation detection and activity-log/WebSocket side effects.
//
// State machine:
//   - Fresh fingerprint: INSERT → broadcast "anomaly.raised" + logActivity + maybeNotify.
//   - Already open, same or lower severity: UPDATE (refresh observed/deviation/lastSeen)
//     → broadcast "anomaly.updated" + logActivity.
//   - Already open, escalated to critical: same UPDATE path + maybeNotify if not yet notified.
func (e *Evaluator) persist(a Anomaly) {
	now := e.clock.Now()

	a.State = StateOpen
	if a.FirstSeenAt.IsZero() {
		a.FirstSeenAt = now
	}
	a.LastSeenAt = now

	inserted, err := e.db.InsertOpenAnomaly(ToDB(a))
	if err != nil {
		log.Printf("WARN anomaly: persist %q: insert failed: %v", a.Fingerprint, err)
		return
	}

	if inserted {
		// Fetch back to obtain the auto-assigned primary key ID.
		row, fetchErr := e.db.GetOpenAnomalyByFingerprint(a.Fingerprint)
		if fetchErr != nil {
			// Non-fatal: broadcast with data we have (ID will be 0).
			log.Printf("WARN anomaly: persist fetch after insert %q: %v", a.Fingerprint, fetchErr)
			e.broadcastAnomaly("anomaly.raised", a)
			e.logActivity(a, "raised")
			e.maybeNotify(a, false)
			return
		}
		raised := FromDB(row)
		e.broadcastAnomaly("anomaly.raised", raised)
		e.logActivity(raised, "raised")
		e.maybeNotify(raised, false)
		return
	}

	// Already open — refresh and possibly escalate.
	existing, err := e.db.GetOpenAnomalyByFingerprint(a.Fingerprint)
	if errors.Is(err, db.ErrNotFound) {
		return // its Job or Destination was deleted during this evaluation (#989)
	}
	if err != nil {
		log.Printf("WARN anomaly: persist fetch existing %q: %v", a.Fingerprint, err)
		return
	}

	escalated := a.Severity == SeverityCritical && Severity(existing.Severity) != SeverityCritical

	// Never downgrade an already-open anomaly's severity. Compute the effective
	// severity as the MAX of the existing row's severity and the new observation.
	// Every other field comes from this run, so the summary, numbers and
	// details agree (#921); a held severity keeps the reading that set it as
	// peak_* in details.
	effectiveSeverity := a.Severity
	details := a.Details
	if severityRank(Severity(existing.Severity)) > severityRank(a.Severity) {
		effectiveSeverity = Severity(existing.Severity)
		details = withPeak(a.Details, existing.Details)
	}

	if err := e.db.RefreshOpenAnomaly(existing.ID, db.AnomalyRefresh{
		Observed:   a.Observed,
		Expected:   a.Expected,
		Deviation:  a.Deviation,
		JobRunID:   a.JobRunID,
		Summary:    a.Summary,
		Details:    details,
		LastSeenAt: a.LastSeenAt,
		Severity:   string(effectiveSeverity),
	}); err != nil {
		log.Printf("WARN anomaly: persist refresh %d (%q): %v", existing.ID, a.Fingerprint, err)
		return
	}

	// Construct the updated view for event payloads.
	updated := FromDB(existing)
	updated.Observed = a.Observed
	updated.Expected = a.Expected
	updated.Deviation = a.Deviation
	updated.JobRunID = a.JobRunID
	updated.Summary = a.Summary
	updated.Details = details
	updated.LastSeenAt = a.LastSeenAt
	updated.Severity = effectiveSeverity

	e.broadcastAnomaly("anomaly.updated", updated)
	e.logActivity(updated, "refreshed")

	if escalated && existing.NotifiedAt == nil {
		e.maybeNotify(updated, true)
	}
}

// withPeak adds the reading that set a held severity to the latest run's
// details as peak_z, peak_rule and peak_k. The peak comes from the existing
// row's own peak_* when it already holds one, else from its z_score, rule
// and k. Details that aren't JSON objects are returned unchanged.
func withPeak(latest, existing string) string {
	var prev, next map[string]any
	if json.Unmarshal([]byte(existing), &prev) != nil || json.Unmarshal([]byte(latest), &next) != nil {
		return latest
	}
	src := map[string]string{"peak_z": "z_score", "peak_rule": "rule", "peak_k": "k"}
	if _, held := prev["peak_z"]; held {
		src = map[string]string{"peak_z": "peak_z", "peak_rule": "peak_rule", "peak_k": "peak_k"}
	}
	added := false
	for peakKey, from := range src {
		if v, ok := prev[from]; ok {
			next[peakKey] = v
			added = true
		}
	}
	if !added {
		return latest
	}
	// Values decoded from JSON always re-encode.
	b, _ := json.Marshal(next)
	return string(b)
}

// resolveSoftAnomalies resolves, after a clean pass over run ec.JobRun, the
// open info/warning Anomalies of the same Job that the detectors in
// evaluated raised on earlier runs (#942). The clean run raised nothing, so
// matching on its own id would never find them.
//
// Critical Anomalies are never auto-resolved; they require explicit
// acknowledgement. Only job-scoped rows match: destination-scoped Anomalies
// (capacity_trajectory) come from the trend pass and say nothing about this
// run, and restore_drill_failed rows are resolved by a passing drill, not by
// a backup run, so neither is in evaluated.
func (e *Evaluator) resolveSoftAnomalies(ec EvalContext, evaluated []string) {
	if ec.Job == nil || ec.JobRun == nil {
		return
	}
	runID := ec.JobRun.ID
	n, err := e.db.ResolveAnomaliesAfterCleanRun(db.CleanRunResolve{
		JobID:      ec.Job.ID,
		RunID:      runID,
		Detectors:  evaluated,
		Severities: []string{string(SeverityInfo), string(SeverityWarning)},
		ResolvedAt: e.clock.Now(),
	})
	if err != nil {
		log.Printf("WARN anomaly: resolveSoftAnomalies(run %d): %v", runID, err)
		return
	}
	if n > 0 {
		log.Printf("INFO anomaly: resolved %d soft anomaly(s) after clean run %d of job %d", n, runID, ec.Job.ID)
		e.broadcastData("anomaly.bulk_resolved", map[string]any{
			"run_id": runID,
			"job_id": ec.Job.ID,
			"count":  n,
		})
	}
}

// resolveNonSampleAnomalies resolves the open Anomalies of ec.Job that the
// detectors in measuring raised on a run that is not an Anomaly Sample Run,
// such as a cancelled run that delivered nothing (#979). Such a run measured
// nothing, so even a critical it raised has no evidence behind it.
// buildContext always sets ec.Job and ec.JobRun.
func (e *Evaluator) resolveNonSampleAnomalies(ec EvalContext, measuring []string) {
	n, err := e.db.ResolveAnomaliesFromNonSampleRuns(ec.Job.ID, measuring, e.clock.Now())
	if err != nil {
		log.Printf("WARN anomaly: resolveNonSampleAnomalies(job %d): %v", ec.Job.ID, err)
		return
	}
	if n > 0 {
		log.Printf("INFO anomaly: resolved %d anomaly(s) of job %d raised by runs that measured nothing", n, ec.Job.ID)
		e.broadcastData("anomaly.bulk_resolved", map[string]any{
			"run_id": ec.JobRun.ID,
			"job_id": ec.Job.ID,
			"count":  n,
		})
	}
}

// Ack acknowledges a single open anomaly by ID. The action determines the
// resulting state: "mark_expected" → state='expected'; anything else (e.g.
// "dismiss") → state='acknowledged'.
//
// Returns (true, nil) when the row was successfully transitioned; (false, nil)
// when the row was already in a terminal state (idempotent, not an error).
func (e *Evaluator) Ack(id int64, action AckAction, by, reason string) (bool, error) {
	acked, err := e.db.AckAnomaly(id, string(action), by, reason, e.clock.Now())
	if err != nil {
		return false, fmt.Errorf("anomaly.Ack %d: %w", id, err)
	}
	if !acked {
		return false, nil
	}

	// Fetch the updated row to build accurate event payload.
	row, fetchErr := e.db.GetAnomaly(id)
	if fetchErr != nil {
		// Non-fatal: we still report acked=true.
		log.Printf("WARN anomaly: Ack fetch %d: %v", id, fetchErr)
		return true, nil
	}
	updated := FromDB(row)
	e.broadcastAnomaly("anomaly.updated", updated)
	e.logActivity(updated, "acked")
	return true, nil
}

// BulkAck acknowledges multiple open anomalies in a single call. Each ID is
// processed independently — there is no all-or-nothing transaction.
//
// Returns the count of rows that were transitioned (acknowledged) and the
// count that were already in a terminal state (skipped). A granular per-row
// broadcast is intentionally omitted; callers should trigger a list refresh.
func (e *Evaluator) BulkAck(ids []int64, action AckAction, by, reason string) (acknowledged, skipped int, err error) {
	acknowledged, skipped, err = e.db.BulkAckAnomalies(ids, string(action), by, reason, e.clock.Now())
	if err != nil {
		return acknowledged, skipped, fmt.Errorf("anomaly.BulkAck: %w", err)
	}
	// Broadcast a lightweight summary event so the UI can refresh the list,
	// without emitting one message per row. Also write a single audit row so
	// bulk transitions are reflected in the activity log.
	if acknowledged > 0 {
		e.broadcastData("anomaly.bulk_acked", map[string]any{
			"acknowledged": acknowledged,
			"skipped":      skipped,
			"ids":          ids,
		})
		e.db.LogActivity("warn", "health",
			fmt.Sprintf("%d anomaly(s) acknowledged via bulk action by %s", acknowledged, by), "")
	}
	return acknowledged, skipped, nil
}

// logActivity writes a single activity_log row for an anomaly lifecycle
// transition. Anomaly detection is the run/storage health-monitoring
// subsystem, so rows are filed under the canonical "health" category (there
// is no "anomaly" category — #328 r3) and always at WARN (an anomaly report
// is never routine INFO noise — #328 r3).
func (e *Evaluator) logActivity(a Anomaly, transition string) {
	msg := fmt.Sprintf("Anomaly %s: [%s/%s] %s (id=%d)", transition, a.Severity, a.ScopeKind, a.Summary, a.ID)
	e.db.LogActivity("warn", "health", msg, a.Details)
}

// maybeNotify is implemented in notify.go (Task 16).
// The stub below is intentionally removed; the real implementation lives in
// (*Evaluator).maybeNotify defined in notify.go and handles severity gating,
// dedup via notified_at, per-job overrides, and Unraid + Discord dispatch.

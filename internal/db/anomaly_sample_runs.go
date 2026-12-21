package db

import (
	"fmt"
	"time"
)

// anomalySampleRunSQL is the single definition of an Anomaly Sample Run: a
// finished Backup Run whose size and duration describe the Job (#979). The
// job_runs row must be aliased r. A run is a sample when:
//
//   - it is a backup, not a restore;
//   - it finished as completed (legacy "success") or partial, so it was not
//     cancelled and did not fail;
//   - no item failed, so its size and duration cover every item; a partial
//     run qualifies only when it delivered every item (a secondary
//     Destination failed, or files were skipped);
//   - it recorded a Restore Point. Runs predating per-Destination outcome
//     rows rely on their status; retention may have pruned their points.
const anomalySampleRunSQL = `COALESCE(NULLIF(r.run_type, ''), 'backup') = 'backup'
	AND r.status IN ('completed', 'success', 'partial')
	AND r.completed_at IS NOT NULL
	AND r.items_failed = 0
	AND (NOT EXISTS (SELECT 1 FROM job_run_destinations jrd WHERE jrd.job_run_id = r.id)
	     OR EXISTS (SELECT 1 FROM job_run_destinations jrd WHERE jrd.job_run_id = r.id AND jrd.restore_point_id > 0))`

// recordedByNonSampleRunSQL is true when runIDColumn names a job_runs row
// that is not an Anomaly Sample Run. A run purged from the history is not
// known to be one or the other, so it does not match.
func recordedByNonSampleRunSQL(runIDColumn string) string {
	return `EXISTS (SELECT 1 FROM job_runs r WHERE r.id = ` + runIDColumn + ` AND NOT (` + anomalySampleRunSQL + `))`
}

// ListAnomalySampleRuns returns jobID's newest Anomaly Sample Runs (see
// anomalySampleRunSQL), newest first, with the fields anomaly baselines use.
func (d *DB) ListAnomalySampleRuns(jobID int64, limit int) ([]JobRun, error) {
	return d.queryAnomalySampleRuns(`r.job_id = ?`, []any{jobID}, limit)
}

// ListAnomalySampleRunsBefore returns up to limit Anomaly Sample Runs of
// runID's Job that started before runID, newest first: the history runID is
// scored against, even when later runs have already finished.
func (d *DB) ListAnomalySampleRunsBefore(runID int64, limit int) ([]JobRun, error) {
	return d.queryAnomalySampleRuns(
		`r.job_id = (SELECT job_id FROM job_runs WHERE id = ?)
		 AND (r.started_at, r.id) < (SELECT started_at, id FROM job_runs WHERE id = ?)`,
		[]any{runID, runID}, limit)
}

func (d *DB) queryAnomalySampleRuns(scope string, scopeArgs []any, limit int) ([]JobRun, error) {
	rows, err := d.Query(
		`SELECT r.id, r.job_id, r.status, r.started_at, r.completed_at,
		        r.items_done, r.items_failed, r.size_bytes,
		        CAST((julianday(r.completed_at) - julianday(r.started_at)) * 86400 AS INTEGER)
		 FROM job_runs r
		 WHERE `+scope+` AND `+anomalySampleRunSQL+`
		 ORDER BY r.started_at DESC, r.id DESC LIMIT ?`, append(scopeArgs, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list anomaly sample runs: %w", err)
	}
	defer rows.Close()
	var runs []JobRun
	for rows.Next() {
		var run JobRun
		if err := rows.Scan(&run.ID, &run.JobID, &run.Status, &run.StartedAt, &run.CompletedAt,
			&run.ItemsDone, &run.ItemsFailed, &run.SizeBytes, &run.DurationSeconds); err != nil {
			return nil, fmt.Errorf("scan anomaly sample run: %w", err)
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// IsAnomalySampleRun reports whether runID is an Anomaly Sample Run (see
// anomalySampleRunSQL). A missing run is not one.
func (d *DB) IsAnomalySampleRun(runID int64) (bool, error) {
	var sample bool
	if err := d.QueryRow(`SELECT EXISTS (SELECT 1 FROM job_runs r WHERE r.id = ? AND `+anomalySampleRunSQL+`)`, runID).Scan(&sample); err != nil {
		return false, fmt.Errorf("check anomaly sample run %d: %w", runID, err)
	}
	return sample, nil
}

// ListDBDumpSampleHistory returns up to limit Database Dump samples for
// (jobID, itemName) recorded by runs older than beforeRunID, newest first,
// leaving out samples recorded by a run that is not an Anomaly Sample Run,
// such as a cancelled one: its dump is not part of the item's history for
// anomaly detection (#979). A purged run's samples keep that verdict in
// non_sample_run. ListDBDumpSamplesBefore keeps every sample.
func (d *DB) ListDBDumpSampleHistory(jobID int64, itemName string, beforeRunID int64, limit int) ([]DBDumpSample, error) {
	return d.queryDBDumpSamples(
		`SELECT job_id, run_id, item_name, kind, uncompressed_bytes, recorded_at
		 FROM db_dump_samples s WHERE job_id = ? AND item_name = ? AND run_id < ?
		   AND s.non_sample_run = 0 AND NOT `+recordedByNonSampleRunSQL("s.run_id")+`
		 ORDER BY run_id DESC LIMIT ?`, jobID, itemName, beforeRunID, limit)
}

// ResolveAnomaliesFromNonSampleRuns flips to state='resolved' the open
// Anomalies scoped to jobID that one of detectors raised, whatever their
// severity, whose evidence is a run that is not an Anomaly Sample Run (#979):
// a cancelled, failed or restore run measured nothing, so it cannot vouch
// for an anomaly. Returns the count of rows updated; empty detectors match
// nothing.
func (d *DB) ResolveAnomaliesFromNonSampleRuns(jobID int64, detectors []string, resolvedAt time.Time) (int64, error) {
	if len(detectors) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(detectors)+2)
	args = append(args, resolvedAt.UTC(), jobID)
	for _, det := range detectors {
		args = append(args, det)
	}
	res, err := d.Exec(
		`UPDATE anomalies
		 SET state='resolved', resolved_at=?
		 WHERE state='open'
		   AND scope_kind='job' AND scope_id=?
		   AND detector IN (`+sqlPlaceholders(len(detectors))+`)
		   AND `+recordedByNonSampleRunSQL("anomalies.job_run_id"),
		args...,
	)
	if err != nil {
		return 0, fmt.Errorf("resolve anomalies from non-sample runs of job %d: %w", jobID, err)
	}
	return res.RowsAffected()
}

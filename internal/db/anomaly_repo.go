package db

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// anomalyColumns is the ordered column list used in every anomaly SELECT.
// Keeping it in one place prevents scan-order bugs when columns are added.
const anomalyColumns = `id, fingerprint, detector, severity, scope_kind, scope_id,
	metric, observed, expected, deviation, job_run_id,
	summary, details, state, first_seen_at, last_seen_at,
	resolved_at, acknowledged_at,
	COALESCE(ack_action,''), COALESCE(ack_by,''), COALESCE(ack_reason,''),
	notified_at`

// scanAnomaly scans a row (or rows.Scan) into an Anomaly value.
// Nullable pointer fields use sql.Null* intermediates for clean NULL handling.
func scanAnomaly(scan func(...any) error) (Anomaly, error) {
	var a Anomaly
	var expected sql.NullFloat64
	var deviation sql.NullFloat64
	var jobRunID sql.NullInt64
	var resolvedAt sql.NullTime
	var acknowledgedAt sql.NullTime
	var notifiedAt sql.NullTime

	err := scan(
		&a.ID, &a.Fingerprint, &a.Detector, &a.Severity, &a.ScopeKind, &a.ScopeID,
		&a.Metric, &a.Observed, &expected, &deviation, &jobRunID,
		&a.Summary, &a.Details, &a.State, &a.FirstSeenAt, &a.LastSeenAt,
		&resolvedAt, &acknowledgedAt,
		&a.AckAction, &a.AckBy, &a.AckReason,
		&notifiedAt,
	)
	if err != nil {
		return a, err
	}
	if expected.Valid {
		v := expected.Float64
		a.Expected = &v
	}
	if deviation.Valid {
		v := deviation.Float64
		a.Deviation = &v
	}
	if jobRunID.Valid {
		v := jobRunID.Int64
		a.JobRunID = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.Time
		a.ResolvedAt = &v
	}
	if acknowledgedAt.Valid {
		v := acknowledgedAt.Time
		a.AcknowledgedAt = &v
	}
	if notifiedAt.Valid {
		v := notifiedAt.Time
		a.NotifiedAt = &v
	}
	return a, nil
}

// InsertOpenAnomaly inserts a new open anomaly row.
// The partial unique index (fingerprint WHERE state='open') prevents
// duplicate open rows for the same fingerprint — a conflict returns
// inserted=false with no error. So does a scope whose Job or Destination no
// longer exists: an evaluation that began before the delete must not leave an
// open anomaly behind after it (#989).
func (d *DB) InsertOpenAnomaly(a Anomaly) (inserted bool, err error) {
	res, err := d.Exec(
		`INSERT INTO anomalies
			(fingerprint, detector, severity, scope_kind, scope_id, metric,
			 observed, expected, deviation, job_run_id,
			 summary, details, state, first_seen_at, last_seen_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE CASE ? WHEN 'job' THEN EXISTS (SELECT 1 FROM jobs WHERE id=?)
		              WHEN 'destination' THEN EXISTS (SELECT 1 FROM storage_destinations WHERE id=?)
		              ELSE 1 END
		 ON CONFLICT(fingerprint) WHERE state='open' DO NOTHING`,
		a.Fingerprint, a.Detector, a.Severity, a.ScopeKind, a.ScopeID, a.Metric,
		a.Observed, a.Expected, a.Deviation, a.JobRunID,
		a.Summary, a.Details, a.State, a.FirstSeenAt.UTC(), a.LastSeenAt.UTC(),
		a.ScopeKind, a.ScopeID, a.ScopeID,
	)
	if err != nil {
		return false, fmt.Errorf("insert open anomaly: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert open anomaly rows affected: %w", err)
	}
	return n == 1, nil
}

// AnomalyRefresh is the latest run's reading of an open anomaly.
type AnomalyRefresh struct {
	Observed   float64
	Expected   *float64
	Deviation  *float64
	JobRunID   *int64
	Summary    string
	Details    string
	LastSeenAt time.Time
	Severity   string
}

// RefreshOpenAnomaly replaces an open anomaly's per-run fields with the
// latest run's reading, so its summary, expected, observed, deviation and
// details all describe the same run (#921). Used when the detector fires on
// the same fingerprint again before the open row has been resolved. The
// caller decides the severity (it never goes down).
func (d *DB) RefreshOpenAnomaly(id int64, r AnomalyRefresh) error {
	_, err := d.Exec(
		`UPDATE anomalies
		 SET observed=?, expected=?, deviation=?, job_run_id=?,
		     summary=?, details=?, last_seen_at=?, severity=?
		 WHERE id=? AND state='open'`,
		r.Observed, r.Expected, r.Deviation, r.JobRunID,
		r.Summary, r.Details, r.LastSeenAt.UTC(), r.Severity, id,
	)
	if err != nil {
		return fmt.Errorf("refresh open anomaly %d: %w", id, err)
	}
	return nil
}

// GetOpenAnomalyByFingerprint fetches the single open row for a fingerprint.
// Returns ErrNotFound if no open anomaly exists for that fingerprint.
func (d *DB) GetOpenAnomalyByFingerprint(fingerprint string) (Anomaly, error) {
	row := d.QueryRow(
		`SELECT `+anomalyColumns+`
		 FROM anomalies
		 WHERE fingerprint=? AND state='open'`, fingerprint,
	)
	a, err := scanAnomaly(row.Scan)
	if err == sql.ErrNoRows {
		return a, ErrNotFound
	}
	if err != nil {
		return a, fmt.Errorf("get open anomaly by fingerprint: %w", err)
	}
	return a, nil
}

// CleanRunResolve names the open Anomalies a clean run of a Job clears.
type CleanRunResolve struct {
	JobID      int64    // the Job the clean run belongs to
	RunID      int64    // the clean run; only rows raised on earlier runs match
	Detectors  []string // detectors that evaluated the clean run without error
	Severities []string // severities that auto-resolve (never critical)
	ResolvedAt time.Time
}

// ResolveAnomaliesAfterCleanRun flips to state='resolved' the open Anomalies
// scoped to r.JobID (scope_kind='job') that one of r.Detectors raised on a
// run older than r.RunID, with a severity in r.Severities. A clean run raised
// nothing, so its stale rows carry an earlier run's id, never its own (#942).
// Returns the count of rows updated; empty Detectors or Severities match
// nothing.
func (d *DB) ResolveAnomaliesAfterCleanRun(r CleanRunResolve) (int64, error) {
	if len(r.Detectors) == 0 || len(r.Severities) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(r.Detectors)+len(r.Severities)+3)
	args = append(args, r.ResolvedAt.UTC(), r.JobID, r.RunID)
	for _, det := range r.Detectors {
		args = append(args, det)
	}
	for _, sev := range r.Severities {
		args = append(args, sev)
	}

	res, err := d.Exec(
		`UPDATE anomalies
		 SET state='resolved', resolved_at=?
		 WHERE state='open'
		   AND scope_kind='job' AND scope_id=?
		   AND job_run_id < ?
		   AND detector IN (`+sqlPlaceholders(len(r.Detectors))+`)
		   AND severity IN (`+sqlPlaceholders(len(r.Severities))+`)`,
		args...,
	)
	if err != nil {
		return 0, fmt.Errorf("resolve anomalies after clean run %d of job %d: %w", r.RunID, r.JobID, err)
	}
	return res.RowsAffected()
}

// DestinationPassResolve selects the open Anomalies of one Destination that a
// clean trend pass resolves (#943).
type DestinationPassResolve struct {
	DestID     int64    // the Destination the trend pass scored
	Detectors  []string // trend detectors that scored it without error or ErrNoSignal
	Raised     []string // fingerprints the pass raised or refreshed; never resolved
	Severities []string // severities that auto-resolve
	ResolvedAt time.Time
}

// ResolveDestinationAnomaliesAfterPass flips to state='resolved' the open
// Anomalies scoped to r.DestID (scope_kind='destination') that one of
// r.Detectors raised, with a severity in r.Severities and a fingerprint not
// in r.Raised. Returns the count of rows updated; empty Detectors or
// Severities match nothing.
func (d *DB) ResolveDestinationAnomaliesAfterPass(r DestinationPassResolve) (int64, error) {
	if len(r.Detectors) == 0 || len(r.Severities) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(r.Detectors)+len(r.Severities)+len(r.Raised)+2)
	args = append(args, r.ResolvedAt.UTC(), r.DestID)
	for _, det := range r.Detectors {
		args = append(args, det)
	}
	for _, sev := range r.Severities {
		args = append(args, sev)
	}
	query := `UPDATE anomalies
		 SET state='resolved', resolved_at=?
		 WHERE state='open'
		   AND scope_kind='destination' AND scope_id=?
		   AND detector IN (` + sqlPlaceholders(len(r.Detectors)) + `)
		   AND severity IN (` + sqlPlaceholders(len(r.Severities)) + `)`
	if len(r.Raised) > 0 {
		query += `
		   AND fingerprint NOT IN (` + sqlPlaceholders(len(r.Raised)) + `)`
		for _, fp := range r.Raised {
			args = append(args, fp)
		}
	}

	res, err := d.Exec(query, args...)
	if err != nil {
		return 0, fmt.Errorf("resolve anomalies after trend pass of destination %d: %w", r.DestID, err)
	}
	return res.RowsAffected()
}

// resolveOrphanAnomaliesSQL resolves the open Anomalies whose Job or
// Destination no longer exists. Nothing will ever score that Job or
// Destination again, so they could not clear themselves (#989).
const resolveOrphanAnomaliesSQL = `UPDATE anomalies
	SET state='resolved', resolved_at=CURRENT_TIMESTAMP,
	    ack_reason=CASE scope_kind WHEN 'job' THEN 'Job deleted' ELSE 'Destination deleted' END
	WHERE state='open' AND (
	      (scope_kind='job' AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.id=anomalies.scope_id))
	   OR (scope_kind='destination' AND NOT EXISTS (SELECT 1 FROM storage_destinations WHERE storage_destinations.id=anomalies.scope_id)))`

// resolveOrphanAnomalies runs resolveOrphanAnomaliesSQL. Every delete of a Job
// or Destination calls it in its own transaction.
func resolveOrphanAnomalies(ctx context.Context, q jobSQL) error {
	if _, err := q.ExecContext(ctx, resolveOrphanAnomaliesSQL); err != nil {
		return fmt.Errorf("resolve anomalies of deleted jobs and destinations: %w", err)
	}
	return nil
}

// deleteAndResolveAnomalies runs del and resolves the open Anomalies of the
// Jobs it deleted, in one transaction.
func (d *DB) deleteAndResolveAnomalies(del func(tx *sql.Tx) error) error {
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op

	if err := del(tx); err != nil {
		return err
	}
	if err := resolveOrphanAnomalies(context.Background(), tx); err != nil {
		return err
	}
	return tx.Commit()
}

// AckAnomaly acknowledges an open anomaly row. The state transition depends
// on the action:
//   - "mark_expected" → state='expected'
//   - anything else (e.g. "dismiss") → state='acknowledged'
//
// Returns acked=false (with no error) when the row is not in state='open',
// so callers can distinguish "already terminal" from a real error.
func (d *DB) AckAnomaly(id int64, action, by, reason string, ackedAt time.Time) (bool, error) {
	newState := "acknowledged"
	if action == "mark_expected" {
		newState = "expected"
	}
	res, err := d.Exec(
		`UPDATE anomalies
		 SET acknowledged_at=?, ack_action=?, ack_by=?, ack_reason=?, state=?
		 WHERE id=? AND state='open'`,
		ackedAt.UTC(), action, by, reason, newState, id,
	)
	if err != nil {
		return false, fmt.Errorf("ack anomaly %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("ack anomaly %d rows affected: %w", id, err)
	}
	return n == 1, nil
}

// BulkAckAnomalies calls AckAnomaly for each ID in the slice and tallies
// acknowledged vs skipped (rows already in a terminal state). Each ID is
// acted on independently — there is no all-or-nothing transaction.
func (d *DB) BulkAckAnomalies(ids []int64, action, by, reason string, ackedAt time.Time) (acknowledged, skipped int, err error) {
	for _, id := range ids {
		acked, aerr := d.AckAnomaly(id, action, by, reason, ackedAt)
		if aerr != nil {
			return acknowledged, skipped, aerr
		}
		if acked {
			acknowledged++
		} else {
			skipped++
		}
	}
	return acknowledged, skipped, nil
}

// AnomalyFilter controls which rows ListAnomalies returns. Zero values are
// ignored (no filtering on that dimension). Limit defaults to 50 when <= 0.
// Cursor is an opaque token from EncodeAnomalyCursor / a previous page.
type AnomalyFilter struct {
	States     []string
	Severities []string
	ScopeKind  string
	ScopeID    *int64
	Since      *time.Time
	Limit      int
	Cursor     string // opaque; see EncodeAnomalyCursor
	// PageByID orders by id for keyset paging. A Cursor implies it. Without
	// either, rows come most recently seen first, for one-page snapshots.
	PageByID bool
}

// anomalyCursorPrefix marks cursors that page on the row id.
const anomalyCursorPrefix = "v2:"

// EncodeAnomalyCursor encodes the pagination cursor from the id of the last
// row of a page. Rows are paged on id, which is unique and never changes, so
// no row is skipped or repeated at a page boundary.
func EncodeAnomalyCursor(id int64) string {
	return anomalyCursorPrefix + strconv.FormatInt(id, 10)
}

// DecodeAnomalyCursor decodes a cursor produced by EncodeAnomalyCursor.
// legacy is true for a "<unix seconds>:<id>" cursor issued before paging
// moved to id; such a cursor carries no usable position. Returns an error if
// the cursor is malformed.
func DecodeAnomalyCursor(cursor string) (id int64, legacy bool, err error) {
	if rest, ok := strings.CutPrefix(cursor, anomalyCursorPrefix); ok {
		id, err = strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("malformed anomaly cursor id: %w", err)
		}
		return id, false, nil
	}
	ts, rest, ok := strings.Cut(cursor, ":")
	if !ok {
		return 0, false, fmt.Errorf("malformed anomaly cursor %q", cursor)
	}
	if _, err := strconv.ParseInt(ts, 10, 64); err != nil {
		return 0, false, fmt.Errorf("malformed anomaly cursor timestamp: %w", err)
	}
	if _, err := strconv.ParseInt(rest, 10, 64); err != nil {
		return 0, false, fmt.Errorf("malformed anomaly cursor id: %w", err)
	}
	return 0, true, nil
}

// ListAnomalies returns anomaly rows matching filter. With PageByID or a
// Cursor they come newest first by id, the order they were first detected:
// the id never changes, so keyset paging never skips or repeats a row.
// Otherwise they come most recently seen first, so a one-page snapshot keeps
// an old anomaly that was seen again.
func (d *DB) ListAnomalies(filter AnomalyFilter) ([]Anomaly, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}

	var conditions []string
	var args []any

	// Cursor-based pagination: rows strictly before the cursor's id.
	if filter.Cursor != "" {
		cursorID, legacy, err := DecodeAnomalyCursor(filter.Cursor)
		if err != nil {
			return nil, fmt.Errorf("list anomalies: %w", err)
		}
		if legacy {
			// The tab holding this cursor paged in the old last_seen_at
			// order, so any rows returned now could repeat ones it already
			// shows. End its list instead; a reload starts a fresh one.
			return []Anomaly{}, nil
		}
		conditions = append(conditions, "id < ?")
		args = append(args, cursorID)
	}

	if len(filter.States) > 0 {
		ph := make([]string, len(filter.States))
		for i, s := range filter.States {
			ph[i] = "?"
			args = append(args, s)
		}
		conditions = append(conditions, "state IN ("+strings.Join(ph, ",")+")")
	}

	if len(filter.Severities) > 0 {
		ph := make([]string, len(filter.Severities))
		for i, s := range filter.Severities {
			ph[i] = "?"
			args = append(args, s)
		}
		conditions = append(conditions, "severity IN ("+strings.Join(ph, ",")+")")
	}

	if filter.ScopeKind != "" {
		conditions = append(conditions, "scope_kind=?")
		args = append(args, filter.ScopeKind)
	}

	if filter.ScopeID != nil {
		conditions = append(conditions, "scope_id=?")
		args = append(args, *filter.ScopeID)
	}

	if filter.Since != nil {
		conditions = append(conditions, "last_seen_at >= ?")
		args = append(args, filter.Since.UTC())
	}

	query := `SELECT ` + anomalyColumns + ` FROM anomalies`
	if len(conditions) > 0 {
		// aikido-ignore-next-line AIK_go_G202 -- conditions are constant column predicates (e.g. "scope_id=?"); every filter value is bound via args and is never interpolated into the SQL string.
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	if filter.PageByID || filter.Cursor != "" {
		query += " ORDER BY id DESC LIMIT ?"
	} else {
		query += " ORDER BY last_seen_at DESC, id DESC LIMIT ?"
	}
	args = append(args, limit)

	rows, err := d.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list anomalies: %w", err)
	}
	defer rows.Close()

	var anomalies []Anomaly
	for rows.Next() {
		a, err := scanAnomaly(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list anomalies scan: %w", err)
		}
		anomalies = append(anomalies, a)
	}
	return anomalies, rows.Err()
}

// GetAnomaly returns a single anomaly row by primary key.
// Returns ErrNotFound when no row matches.
func (d *DB) GetAnomaly(id int64) (Anomaly, error) {
	row := d.QueryRow(
		`SELECT `+anomalyColumns+` FROM anomalies WHERE id=?`, id,
	)
	a, err := scanAnomaly(row.Scan)
	if err == sql.ErrNoRows {
		return a, ErrNotFound
	}
	if err != nil {
		return a, fmt.Errorf("get anomaly %d: %w", id, err)
	}
	return a, nil
}

// ExpectedFloor returns MAX(observed) across all rows for fingerprint that
// are in state='expected'. Returns 0 when no such rows exist (COALESCE).
// The detector uses this to set a minimum threshold below which re-occurrence
// of an acknowledged anomaly is not re-raised.
func (d *DB) ExpectedFloor(fingerprint string) (float64, error) {
	var v float64
	err := d.QueryRow(
		`SELECT COALESCE(MAX(observed), 0) FROM anomalies WHERE fingerprint=? AND state='expected'`,
		fingerprint,
	).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("expected floor for %q: %w", fingerprint, err)
	}
	return v, nil
}

// MarkAnomalyNotified stamps notified_at on a row. Called after the
// notification subsystem successfully dispatches an alert.
func (d *DB) MarkAnomalyNotified(id int64, ts time.Time) error {
	_, err := d.Exec(
		`UPDATE anomalies SET notified_at=? WHERE id=?`,
		ts.UTC(), id,
	)
	if err != nil {
		return fmt.Errorf("mark anomaly %d notified: %w", id, err)
	}
	return nil
}

// UpsertJobBaseline inserts or replaces the baseline statistics for a job.
// On conflict (job already has a baseline row) all fields are updated.
func (d *DB) UpsertJobBaseline(b JobBaseline) error {
	_, err := d.Exec(
		`INSERT INTO job_baselines
			(job_id, sample_count, bytes_median, bytes_mad, duration_median, duration_mad, failure_rate, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(job_id) DO UPDATE SET
		 	sample_count=excluded.sample_count,
		 	bytes_median=excluded.bytes_median,
		 	bytes_mad=excluded.bytes_mad,
		 	duration_median=excluded.duration_median,
		 	duration_mad=excluded.duration_mad,
		 	failure_rate=excluded.failure_rate,
		 	updated_at=excluded.updated_at`,
		b.JobID, b.SampleCount, b.BytesMedian, b.BytesMAD,
		b.DurationMedian, b.DurationMAD, b.FailureRate, b.UpdatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("upsert job baseline for job %d: %w", b.JobID, err)
	}
	return nil
}

// DeleteJobBaseline removes jobID's baseline row; a missing row is not an
// error.
func (d *DB) DeleteJobBaseline(jobID int64) error {
	if _, err := d.Exec(`DELETE FROM job_baselines WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("delete job baseline %d: %w", jobID, err)
	}
	return nil
}

// GetJobBaseline returns the baseline row for a job.
// Returns ErrNotFound if no baseline has been computed yet for this job.
func (d *DB) GetJobBaseline(jobID int64) (JobBaseline, error) {
	var b JobBaseline
	err := d.QueryRow(
		`SELECT job_id, sample_count, bytes_median, bytes_mad,
		        duration_median, duration_mad, failure_rate, updated_at
		 FROM job_baselines WHERE job_id=?`, jobID,
	).Scan(&b.JobID, &b.SampleCount, &b.BytesMedian, &b.BytesMAD,
		&b.DurationMedian, &b.DurationMAD, &b.FailureRate, &b.UpdatedAt)
	if err == sql.ErrNoRows {
		return b, ErrNotFound
	}
	if err != nil {
		return b, fmt.Errorf("get job baseline %d: %w", jobID, err)
	}
	return b, nil
}

// ListJobBaselines returns all computed baselines for bulk job-list hydration.
func (d *DB) ListJobBaselines(ctx context.Context) ([]JobBaseline, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT job_id, sample_count, bytes_median, bytes_mad,
		        duration_median, duration_mad, failure_rate, updated_at
		 FROM job_baselines ORDER BY job_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list job baselines: %w", err)
	}
	defer rows.Close()
	var baselines []JobBaseline
	for rows.Next() {
		var baseline JobBaseline
		if err := rows.Scan(&baseline.JobID, &baseline.SampleCount, &baseline.BytesMedian, &baseline.BytesMAD,
			&baseline.DurationMedian, &baseline.DurationMAD, &baseline.FailureRate, &baseline.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan job baseline: %w", err)
		}
		baselines = append(baselines, baseline)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job baselines: %w", err)
	}
	return baselines, nil
}

// InsertCapacitySample appends a single capacity measurement for a destination.
func (d *DB) InsertCapacitySample(s CapacitySample) error {
	_, err := d.Exec(
		`INSERT INTO destination_capacity_samples (dest_id, sampled_at, free_bytes, total_bytes)
		 VALUES (?, ?, ?, ?)`,
		s.DestID, s.SampledAt.UTC(), s.FreeBytes, s.TotalBytes,
	)
	if err != nil {
		return fmt.Errorf("insert capacity sample for dest %d: %w", s.DestID, err)
	}
	return nil
}

// ListCapacitySamples returns all capacity samples for a destination taken
// at or after since, ordered by sampled_at ASC (oldest first) so the caller
// can feed them directly into a linear regression.
func (d *DB) ListCapacitySamples(destID int64, since time.Time) ([]CapacitySample, error) {
	rows, err := d.Query(
		`SELECT id, dest_id, sampled_at, free_bytes, total_bytes
		 FROM destination_capacity_samples
		 WHERE dest_id=? AND sampled_at >= ?
		 ORDER BY sampled_at ASC`,
		destID, since.UTC(),
	)
	if err != nil {
		return nil, fmt.Errorf("list capacity samples for dest %d: %w", destID, err)
	}
	defer rows.Close()

	var samples []CapacitySample
	for rows.Next() {
		var s CapacitySample
		if err := rows.Scan(&s.ID, &s.DestID, &s.SampledAt, &s.FreeBytes, &s.TotalBytes); err != nil {
			return nil, fmt.Errorf("list capacity samples scan: %w", err)
		}
		samples = append(samples, s)
	}
	return samples, rows.Err()
}

// PruneOldAnomalies deletes terminal-state (resolved/acknowledged/expected)
// anomaly rows whose last_seen_at is before the cutoff. Open anomaly rows
// are never deleted. Returns the count of rows removed.
func (d *DB) PruneOldAnomalies(before time.Time) (int64, error) {
	res, err := d.Exec(
		`DELETE FROM anomalies
		 WHERE state IN ('resolved','acknowledged','expected')
		   AND last_seen_at < ?`,
		before.UTC(),
	)
	if err != nil {
		return 0, fmt.Errorf("prune old anomalies: %w", err)
	}
	return res.RowsAffected()
}

// sqlPlaceholders returns n comma-separated "?" bind markers for an IN list.
func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

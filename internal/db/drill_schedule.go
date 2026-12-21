package db

import (
	"context"
	"fmt"
	"time"
)

// CountActiveRunsOnDestination returns how many Backup Runs and Restore Runs
// are running on the Destination. A scheduled Restore Drill defers while any
// is (#795): it would compete for the same disk and network, and a Restore
// Run may be replacing what the drill reads.
//
// A run counts when its Job targets the Destination as Primary or Secondary.
// After a Job leaves a Destination (#857), a Backup Run also counts on each
// Destination it records an outcome for, and a Restore Run on each
// Destination still holding the Job's Restore Points: the run does not record
// which point it restores, so every Destination it may read counts.
func (d *DB) CountActiveRunsOnDestination(ctx context.Context, storageDestID int64) (int, error) {
	var count int
	err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM job_runs r
		 JOIN jobs j ON j.id = r.job_id
		 WHERE r.status = 'running'
		   AND COALESCE(r.run_type, 'backup') IN ('backup', 'restore')
		   AND (j.storage_dest_id = ?
		        OR EXISTS (SELECT 1 FROM job_destinations jd WHERE jd.job_id = j.id AND jd.storage_dest_id = ?)
		        OR (COALESCE(r.run_type, 'backup') = 'backup'
		            AND EXISTS (SELECT 1 FROM job_run_destinations jrd WHERE jrd.job_run_id = r.id AND jrd.storage_dest_id = ?))
		        OR (r.run_type = 'restore'
		            AND EXISTS (SELECT 1 FROM restore_points rp WHERE rp.job_id = j.id AND rp.storage_dest_id = ?)))`,
		storageDestID, storageDestID, storageDestID, storageDestID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting active runs on destination %d: %w", storageDestID, err)
	}
	return count, nil
}

// ResolveOpenAnomalyByFingerprint resolves the open Anomaly with this
// fingerprint, if there is one. It reports whether a row was resolved.
// Acknowledged and expected Anomalies are left as they are.
func (d *DB) ResolveOpenAnomalyByFingerprint(fingerprint string, resolvedAt time.Time) (bool, error) {
	res, err := d.Exec(`UPDATE anomalies SET state='resolved', resolved_at=?
		WHERE state='open' AND fingerprint=?`, resolvedAt.UTC(), fingerprint)
	if err != nil {
		return false, fmt.Errorf("resolve open anomaly: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("resolve open anomaly: %w", err)
	}
	return n > 0, nil
}

// OrphanedDrillAnomaly is an open Restore Drill Anomaly whose Backup Item is
// no longer in its Job.
type OrphanedDrillAnomaly struct {
	Fingerprint string
	ItemName    string
}

// ListOrphanedDrillAnomalies lists the open Anomalies of a Restore Drill
// detector whose Job was deleted or no longer holds the item named in the
// Anomaly's details (#795).
func (d *DB) ListOrphanedDrillAnomalies(detector string) ([]OrphanedDrillAnomaly, error) {
	rows, err := d.Query(`SELECT a.fingerprint, COALESCE(json_extract(a.details, '$.item_name'), '')
		FROM anomalies a
		WHERE a.state = 'open' AND a.detector = ? AND a.scope_kind = 'job'
		  AND json_valid(a.details)
		  AND NOT EXISTS (SELECT 1 FROM job_items i
		      WHERE i.job_id = a.scope_id AND i.item_name = json_extract(a.details, '$.item_name'))`, detector)
	if err != nil {
		return nil, fmt.Errorf("list orphaned drill anomalies: %w", err)
	}
	defer rows.Close()
	var out []OrphanedDrillAnomaly
	for rows.Next() {
		var o OrphanedDrillAnomaly
		if err := rows.Scan(&o.Fingerprint, &o.ItemName); err != nil {
			return nil, fmt.Errorf("scan orphaned drill anomaly: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

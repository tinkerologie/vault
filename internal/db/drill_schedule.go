package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// DrillFailureEvent is the Notification Channel event for a Restore Drill
// with a failed Database Dump (#795). The notify registry owns the key; it is
// repeated here because the db package cannot import notify.
const DrillFailureEvent = "drill.failure"

// DrillFailureEventMigrationKey records the one-time #795 subscription.
const DrillFailureEventMigrationKey = "drill_failure_event_migrated"

// migrateDrillFailureEvent subscribes every channel that receives
// backup.failure to drill.failure, once. It runs after
// migrateNotificationChannels so seeded and migrated channels are included,
// which also covers a fresh install's built-in Unraid channel. The marker
// keeps a later unsubscribe from being undone. A row whose events cannot be
// read is left as it is. drill.success is opt-in and never added.
func migrateDrillFailureEvent(database *sql.DB) error {
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	marker, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO NOTHING`, DrillFailureEventMigrationKey)
	if err != nil {
		return fmt.Errorf("recording migration: %w", err)
	}
	if inserted, err := marker.RowsAffected(); err != nil {
		return fmt.Errorf("checking migration marker: %w", err)
	} else if inserted == 0 {
		return nil
	}

	rows, err := tx.Query(`SELECT id, events FROM notification_channels`)
	if err != nil {
		return fmt.Errorf("reading notification channels: %w", err)
	}
	updates := map[int64]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("reading notification channel: %w", err)
		}
		var events []string
		if json.Unmarshal([]byte(raw), &events) != nil {
			continue
		}
		if slices.Contains(events, "backup.failure") && !slices.Contains(events, DrillFailureEvent) {
			updates[id] = eventsJSON(append(events, DrillFailureEvent))
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("reading notification channels: %w", err)
	}
	for id, events := range updates {
		if _, err := tx.Exec(`UPDATE notification_channels SET events = ? WHERE id = ?`, events, id); err != nil {
			return fmt.Errorf("subscribing channel %d to %s: %w", id, DrillFailureEvent, err)
		}
	}
	return tx.Commit()
}

// CountActiveRunsOnDestination returns how many Backup Runs and Restore Runs
// are running for Jobs that target the Destination. A scheduled Restore Drill
// defers while any is (#795): it would compete for the same disk and network,
// and a Restore Run may be replacing what the drill reads.
func (d *DB) CountActiveRunsOnDestination(ctx context.Context, storageDestID int64) (int, error) {
	var count int
	err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM job_runs r
		 JOIN jobs j ON j.id = r.job_id
		 WHERE r.status = 'running'
		   AND COALESCE(r.run_type, 'backup') IN ('backup', 'restore')
		   AND j.storage_dest_id = ?`,
		storageDestID,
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

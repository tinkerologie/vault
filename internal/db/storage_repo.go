package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

func (d *DB) CreateStorageDestination(dest StorageDestination) (int64, error) {
	config, err := d.sealConfig(dest.Config)
	if err != nil {
		return 0, err
	}
	res, err := d.Exec(
		`INSERT INTO storage_destinations (name, type, config, dedup_enabled, anomaly_sensitivity, stage_beside_destination, read_only, migration_source, counts_as_offsite, health_check_on_demand)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		dest.Name, dest.Type, config, dest.DedupEnabled, dest.AnomalySensitivity, dest.StageBesideDestination, dest.ReadOnly, dest.MigrationSource, dest.CountsAsOffsite, dest.HealthCheckOnDemand,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) GetStorageDestination(id int64) (StorageDestination, error) {
	return d.GetStorageDestinationContext(context.Background(), id)
}

func (d *DB) GetStorageDestinationContext(ctx context.Context, id int64) (StorageDestination, error) {
	return d.getStorageDestination(ctx, d, id)
}

// getStorageDestination uses q for the row read and only the in-memory key to
// open its configuration. It can run on a transaction without using the pool.
func (d *DB) getStorageDestination(ctx context.Context, q jobSQL, id int64) (StorageDestination, error) {
	var dest StorageDestination
	err := q.QueryRowContext(ctx,
		`SELECT id, name, type, config, COALESCE(dedup_enabled, 0),
		last_health_check_at, COALESCE(last_health_check_status, ''), COALESCE(last_health_check_error, ''),
		COALESCE(consecutive_failures, 0),
		COALESCE(breaker_state, 'closed'),
		breaker_opened_at,
		COALESCE(backup_database_enabled, 0),
		capacity_total_bytes, capacity_used_bytes, capacity_free_bytes, capacity_probed_at,
		COALESCE(capacity_source, ''), COALESCE(capacity_error, ''),
		COALESCE(anomaly_sensitivity, ''),
		COALESCE(stage_beside_destination, 0),
		COALESCE(read_only, 0),
		COALESCE(migration_source, ''),
		counts_as_offsite,
		COALESCE(health_check_on_demand, 0),
		created_at, updated_at
		FROM storage_destinations WHERE id = ?`, id,
	).Scan(&dest.ID, &dest.Name, &dest.Type, &dest.Config, &dest.DedupEnabled,
		&dest.LastHealthCheckAt, &dest.LastHealthCheckStatus, &dest.LastHealthCheckError,
		&dest.ConsecutiveFailures, &dest.BreakerState, &dest.BreakerOpenedAt,
		&dest.BackupDatabaseEnabled,
		&dest.CapacityTotalBytes, &dest.CapacityUsedBytes, &dest.CapacityFreeBytes, &dest.CapacityProbedAt,
		&dest.CapacitySource, &dest.CapacityError,
		&dest.AnomalySensitivity,
		&dest.StageBesideDestination,
		&dest.ReadOnly,
		&dest.MigrationSource,
		&dest.CountsAsOffsite,
		&dest.HealthCheckOnDemand,
		&dest.CreatedAt, &dest.UpdatedAt)
	if err == sql.ErrNoRows {
		return dest, ErrNotFound
	}
	dest.Config = d.openConfig(dest.Config)
	return dest, err
}

// GetStorageDestinationByName looks up a storage destination by its unique name.
// Returns ErrNotFound if no matching destination exists.
func (d *DB) GetStorageDestinationByName(ctx context.Context, name string) (StorageDestination, error) {
	var dest StorageDestination
	err := d.QueryRowContext(ctx,
		`SELECT id, name, type, config, COALESCE(dedup_enabled, 0),
		last_health_check_at, COALESCE(last_health_check_status, ''), COALESCE(last_health_check_error, ''),
		COALESCE(consecutive_failures, 0),
		COALESCE(breaker_state, 'closed'),
		breaker_opened_at,
		COALESCE(backup_database_enabled, 0),
		capacity_total_bytes, capacity_used_bytes, capacity_free_bytes, capacity_probed_at,
		COALESCE(capacity_source, ''), COALESCE(capacity_error, ''),
		COALESCE(anomaly_sensitivity, ''),
		COALESCE(stage_beside_destination, 0),
		COALESCE(read_only, 0),
		COALESCE(migration_source, ''),
		counts_as_offsite,
		COALESCE(health_check_on_demand, 0),
		created_at, updated_at
		FROM storage_destinations WHERE name = ?`, name,
	).Scan(&dest.ID, &dest.Name, &dest.Type, &dest.Config, &dest.DedupEnabled,
		&dest.LastHealthCheckAt, &dest.LastHealthCheckStatus, &dest.LastHealthCheckError,
		&dest.ConsecutiveFailures, &dest.BreakerState, &dest.BreakerOpenedAt,
		&dest.BackupDatabaseEnabled,
		&dest.CapacityTotalBytes, &dest.CapacityUsedBytes, &dest.CapacityFreeBytes, &dest.CapacityProbedAt,
		&dest.CapacitySource, &dest.CapacityError,
		&dest.AnomalySensitivity,
		&dest.StageBesideDestination,
		&dest.ReadOnly,
		&dest.MigrationSource,
		&dest.CountsAsOffsite,
		&dest.HealthCheckOnDemand,
		&dest.CreatedAt, &dest.UpdatedAt)
	if err == sql.ErrNoRows {
		return dest, ErrNotFound
	}
	dest.Config = d.openConfig(dest.Config)
	return dest, err
}

func (d *DB) ListStorageDestinations() ([]StorageDestination, error) {
	rows, err := d.Query(
		`SELECT id, name, type, config, COALESCE(dedup_enabled, 0),
		last_health_check_at, COALESCE(last_health_check_status, ''), COALESCE(last_health_check_error, ''),
		COALESCE(consecutive_failures, 0),
		COALESCE(breaker_state, 'closed'),
		breaker_opened_at,
		COALESCE(backup_database_enabled, 0),
		capacity_total_bytes, capacity_used_bytes, capacity_free_bytes, capacity_probed_at,
		COALESCE(capacity_source, ''), COALESCE(capacity_error, ''),
		COALESCE(anomaly_sensitivity, ''),
		COALESCE(stage_beside_destination, 0),
		COALESCE(read_only, 0),
		COALESCE(migration_source, ''),
		counts_as_offsite,
		COALESCE(health_check_on_demand, 0),
		created_at, updated_at
		FROM storage_destinations ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dests []StorageDestination
	for rows.Next() {
		var dest StorageDestination
		if err := rows.Scan(&dest.ID, &dest.Name, &dest.Type, &dest.Config, &dest.DedupEnabled,
			&dest.LastHealthCheckAt, &dest.LastHealthCheckStatus, &dest.LastHealthCheckError,
			&dest.ConsecutiveFailures, &dest.BreakerState, &dest.BreakerOpenedAt,
			&dest.BackupDatabaseEnabled,
			&dest.CapacityTotalBytes, &dest.CapacityUsedBytes, &dest.CapacityFreeBytes, &dest.CapacityProbedAt,
			&dest.CapacitySource, &dest.CapacityError,
			&dest.AnomalySensitivity,
			&dest.StageBesideDestination,
			&dest.ReadOnly,
			&dest.MigrationSource,
			&dest.CountsAsOffsite,
			&dest.HealthCheckOnDemand,
			&dest.CreatedAt, &dest.UpdatedAt); err != nil {
			return nil, err
		}
		dest.Config = d.openConfig(dest.Config)
		dests = append(dests, dest)
	}
	return dests, rows.Err()
}

// UpdateStorageDestinationHealth records the outcome of a TestConnection
// against a storage destination. status is "ok" or "failed"; errMsg holds
// the error string when status == "failed". The timestamp is set to the
// current UTC time.
func (d *DB) UpdateStorageDestinationHealth(id int64, status, errMsg string) error {
	_, err := d.Exec(
		`UPDATE storage_destinations SET
		last_health_check_at = CURRENT_TIMESTAMP,
		last_health_check_status = ?,
		last_health_check_error = ?
		WHERE id = ?`,
		status, errMsg, id,
	)
	return err
}

// ClearStorageDestinationHealth resets persisted health-check and circuit-breaker
// failure state on a destination (used for read-only legacy destinations that
// are exempt from write-probe health checks).
func (d *DB) ClearStorageDestinationHealth(id int64) error {
	_, err := d.Exec(
		`UPDATE storage_destinations SET
		last_health_check_at = NULL,
		last_health_check_status = '',
		last_health_check_error = '',
		consecutive_failures = 0,
		breaker_state = 'closed',
		breaker_opened_at = NULL
		WHERE id = ?`,
		id,
	)
	return err
}

// MarkHealthRecoveredByBackup promotes a destination from "failed" to "ok"
// after a qualifying backup run writes data to it, provided no newer health
// check ran after runStartedAt. Returns true only when the row transitioned
// from "failed" to "ok" so callers know whether to broadcast storage_health.
func (d *DB) MarkHealthRecoveredByBackup(id int64, runStartedAt time.Time) (bool, error) {
	cutoff := runStartedAt.UTC().Format("2006-01-02 15:04:05")
	res, err := d.Exec(
		`UPDATE storage_destinations
		 SET last_health_check_status = 'ok',
		     last_health_check_error = '',
		     last_health_check_at = CURRENT_TIMESTAMP
		 WHERE id = ?
		   AND last_health_check_status = 'failed'
		   AND (last_health_check_at IS NULL OR datetime(last_health_check_at) < datetime(?))`,
		id, cutoff,
	)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// CapacityRecord is the flat data type passed to UpdateStorageDestinationCapacity.
// It mirrors storage.Capacity but lives in the db package so internal/db does
// not import internal/storage (which has adapter implementations that are
// intentionally incomplete until Tasks 2–7 land). Callers in the runner and
// API layers map storage.Capacity → CapacityRecord when persisting.
type CapacityRecord struct {
	TotalBytes int64
	UsedBytes  int64
	FreeBytes  int64
	ProbedAt   time.Time
	Source     string
}

// IsZero mirrors storage.Capacity.IsZero so the update logic can decide
// whether to persist only probed_at vs. all six columns.
func (c CapacityRecord) IsZero() bool {
	return c.TotalBytes == 0 && c.UsedBytes == 0 && c.FreeBytes == 0 && c.Source == "" && c.ProbedAt.IsZero()
}

// UpdateStorageDestinationCapacity persists the most recent capacity
// probe outcome on a destination row. rec is the new accounting; errMsg
// is the most recent probe failure (empty on success). When rec.IsZero
// AND errMsg is empty (e.g. a partial result from a cancelled context),
// we keep the previous numbers and only update probed_at.
//
// The parameter is named `rec` rather than the more natural `cap` to
// avoid shadowing the Go built-in `cap()` — golangci-lint's `predeclared`
// linter flags the latter.
func (d *DB) UpdateStorageDestinationCapacity(id int64, rec CapacityRecord, errMsg string) error {
	if rec.IsZero() && errMsg == "" {
		_, err := d.Exec(
			`UPDATE storage_destinations SET capacity_probed_at = ? WHERE id = ?`,
			rec.ProbedAt, id,
		)
		return err
	}
	_, err := d.Exec(
		`UPDATE storage_destinations SET
		   capacity_total_bytes = ?,
		   capacity_used_bytes  = ?,
		   capacity_free_bytes  = ?,
		   capacity_probed_at   = ?,
		   capacity_source      = ?,
		   capacity_error       = ?
		 WHERE id = ?`,
		nullableInt64(rec.TotalBytes),
		nullableInt64(rec.UsedBytes),
		nullableInt64(rec.FreeBytes),
		rec.ProbedAt,
		rec.Source,
		errMsg,
		id,
	)
	return err
}

// nullableInt64 returns nil so a zero value (== "unknown") round-trips as
// SQL NULL rather than 0 (which the UI would render as "0 bytes total").
func nullableInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// UpdateStorageDestination saves dest. Switching HealthCheckOnDemand on
// also clears, in the same statement, the failed health check and circuit
// breaker the periodic check left (#961): that check no longer runs, so they
// would never clear on their own. It waits for WithStorageHealthLock, so a
// periodic result in flight is written before the switch, never after.
func (d *DB) UpdateStorageDestination(dest StorageDestination) error {
	return d.UpdateStorageDestinationIf(dest, nil)
}

// KeyfileUse is what depends on the PBS keyfile of a Destination.
type KeyfileUse struct {
	// EncryptedJobs are the names of the encrypted Jobs that store on it.
	EncryptedJobs []string
	// RestorePoints counts the encrypted Restore Points on it, by the
	// fingerprint of the keyfile that they need.
	RestorePoints map[string]int
}

// UpdateStorageDestinationIf is UpdateStorageDestination that asks check first,
// in the same write transaction. A Job that is saved at the same time is
// therefore either in what check sees, or sees the changed Destination itself.
// check must not use the database.
func (d *DB) UpdateStorageDestinationIf(dest StorageDestination, check func(KeyfileUse) error) error {
	config, err := d.sealForUpdate(dest.Config, selectStorageConfig, dest.ID)
	if err != nil {
		return err
	}
	d.storageHealthMu.Lock()
	defer d.storageHealthMu.Unlock()
	// SET expressions see the row as it was, so switchOn is true only when
	// this update turns on-demand checks on.
	const switchOn = `(? = 1 AND COALESCE(health_check_on_demand, 0) = 0)`
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("update storage destination: begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op
	if check != nil {
		use, err := keyfileUse(tx, dest.ID)
		if err != nil {
			return err
		}
		if err := check(use); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(
		`UPDATE storage_destinations
		 SET name=?, type=?, config=?, dedup_enabled=?, backup_database_enabled=?,
		     anomaly_sensitivity=?, stage_beside_destination=?, read_only=?, migration_source=?, counts_as_offsite=?,
		     last_health_check_at = CASE WHEN `+switchOn+` THEN NULL ELSE last_health_check_at END,
		     last_health_check_status = CASE WHEN `+switchOn+` THEN '' ELSE last_health_check_status END,
		     last_health_check_error = CASE WHEN `+switchOn+` THEN '' ELSE last_health_check_error END,
		     consecutive_failures = CASE WHEN `+switchOn+` THEN 0 ELSE consecutive_failures END,
		     breaker_state = CASE WHEN `+switchOn+` THEN 'closed' ELSE breaker_state END,
		     breaker_opened_at = CASE WHEN `+switchOn+` THEN NULL ELSE breaker_opened_at END,
		     health_check_on_demand=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=?`,
		dest.Name, dest.Type, config, dest.DedupEnabled, dest.BackupDatabaseEnabled,
		dest.AnomalySensitivity, dest.StageBesideDestination, dest.ReadOnly, dest.MigrationSource, dest.CountsAsOffsite,
		dest.HealthCheckOnDemand, dest.HealthCheckOnDemand, dest.HealthCheckOnDemand,
		dest.HealthCheckOnDemand, dest.HealthCheckOnDemand, dest.HealthCheckOnDemand,
		dest.HealthCheckOnDemand, dest.ID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func keyfileUse(tx *sql.Tx, destID int64) (KeyfileUse, error) {
	use := KeyfileUse{RestorePoints: map[string]int{}}
	each := func(query string, scan func(*sql.Rows) error, args ...any) error {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return fmt.Errorf("find what needs the keyfile of storage destination %d: %w", destID, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return fmt.Errorf("find what needs the keyfile of storage destination %d: %w", destID, err)
			}
		}
		return rows.Err()
	}
	err := each(`SELECT name FROM jobs
		 WHERE encryption = 'age'
		   AND (storage_dest_id = ? OR id IN (SELECT job_id FROM job_destinations WHERE storage_dest_id = ?))
		 ORDER BY name`,
		func(rows *sql.Rows) error {
			var name string
			err := rows.Scan(&name)
			use.EncryptedJobs = append(use.EncryptedJobs, name)
			return err
		}, destID, destID)
	if err != nil {
		return use, err
	}
	// Not every old point has valid JSON.
	return use, each(`SELECT key, COUNT(*) FROM (
			SELECT CASE WHEN json_valid(rp.metadata) THEN json_extract(rp.metadata, '$.pbs.key_fingerprint') END AS key
			  FROM restore_points rp LEFT JOIN jobs j ON j.id = rp.job_id
			 WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) = ?)
		 WHERE key IS NOT NULL AND key <> '' GROUP BY key`,
		func(rows *sql.Rows) error {
			var key string
			var count int
			err := rows.Scan(&key, &count)
			use.RestorePoints[key] = count
			return err
		}, destID)
}

// WithStorageHealthLock runs fn while no Destination can switch to on-demand
// health checks. The periodic health check reads the setting and writes its
// result, breaker outcome included, inside fn, so a switch made meanwhile
// waits and then clears that result (#961). fn must not call
// UpdateStorageDestination.
func (d *DB) WithStorageHealthLock(fn func()) {
	d.storageHealthMu.Lock()
	defer d.storageHealthMu.Unlock()
	fn()
}

// RecordDestinationFailure increments consecutive_failures and clears
// success-related fields. Used by the circuit breaker on each failed
// run, health check, or preflight.
func (d *DB) RecordDestinationFailure(destID int64, newCount int) error {
	_, err := d.Exec(
		`UPDATE storage_destinations SET consecutive_failures=? WHERE id=?`,
		newCount, destID,
	)
	return err
}

// RecordDestinationSuccess resets consecutive_failures to 0. Does NOT
// touch breaker_state — that's CloseBreaker's job.
func (d *DB) RecordDestinationSuccess(destID int64) error {
	_, err := d.Exec(
		`UPDATE storage_destinations SET consecutive_failures=0 WHERE id=?`,
		destID,
	)
	return err
}

// OpenBreaker transitions the breaker to "open" with the given final
// failure count. Stamps breaker_opened_at.
func (d *DB) OpenBreaker(destID int64, finalFailureCount int) error {
	_, err := d.Exec(
		`UPDATE storage_destinations
		 SET breaker_state='open',
		     consecutive_failures=?,
		     breaker_opened_at=CURRENT_TIMESTAMP
		 WHERE id=?`,
		finalFailureCount, destID,
	)
	return err
}

// CloseBreaker transitions the breaker to "closed" and resets counters.
func (d *DB) CloseBreaker(destID int64) error {
	_, err := d.Exec(
		`UPDATE storage_destinations
		 SET breaker_state='closed',
		     consecutive_failures=0,
		     breaker_opened_at=NULL
		 WHERE id=?`,
		destID,
	)
	return err
}

// DeleteStorageDestination removes a storage destination. Dependent rows that
// reference it through a FK without an ON DELETE rule (jobs.storage_dest_id and
// replication_sources.storage_dest_id) would otherwise make the DELETE fail
// with a FOREIGN KEY constraint violation (issue #113). We orphan those rows
// instead — setting the reference to NULL so the records survive but lose their
// destination — then delete the row, all in one transaction. Tables that
// reference the destination with ON DELETE CASCADE (dedup_*, capacity samples)
// are cleaned up automatically.
//
// It also disables the Jobs that had it as their Primary, and returns how many
// there were: left enabled, they would keep starting runs that have nowhere to
// write. The operator picks a live Destination and enables them again.
func (d *DB) DeleteStorageDestination(id int64) (disabledJobs int, err error) {
	return d.deleteStorageDestination(id, false)
}

// StorageDestinationUse counts what depends on a Destination.
type StorageDestinationUse struct {
	PrimaryJobs   int
	SecondaryJobs int
	RestorePoints int
}

// CountStorageDestinationUse counts what depends on a Destination. It reads in a
// write transaction, so it waits for a Job save that is under way and counts it.
func (d *DB) CountStorageDestinationUse(id int64) (StorageDestinationUse, error) {
	var use StorageDestinationUse
	tx, err := d.Begin()
	if err != nil {
		return use, fmt.Errorf("count what uses storage destination %d: %w", id, err)
	}
	defer tx.Rollback() //nolint:errcheck // nothing was written
	for _, c := range []struct {
		query string
		into  *int
	}{
		{countPrimaryJobsByStorageDestSQL, &use.PrimaryJobs},
		{countSecondaryJobsByStorageDestSQL, &use.SecondaryJobs},
		{countRestorePointsByStorageDestSQL, &use.RestorePoints},
	} {
		if err := tx.QueryRow(c.query, id).Scan(c.into); err != nil {
			return use, fmt.Errorf("count what uses storage destination %d: %w", id, err)
		}
	}
	return use, nil
}

// StorageDestinationInUseError reports why DeleteStorageDestinationUnlessInUse
// refused: Primary Jobs still use the Destination, or Restore Points are still
// stored on it (#857).
type StorageDestinationInUseError struct {
	PrimaryJobs   int
	RestorePoints int
}

func (e *StorageDestinationInUseError) Error() string {
	return fmt.Sprintf("storage destination in use: %d primary jobs, %d restore points", e.PrimaryJobs, e.RestorePoints)
}

// DeleteStorageDestinationUnlessInUse deletes the destination only when no Job
// uses it as Primary and it holds no Restore Points. The check runs inside the
// delete's write transaction (the writer DSN uses _txlock=immediate), so a
// Restore Point committed before the delete is always counted. Callers also
// hold maintlock.TryExclusiveDestination, so no Backup Run, import or sync
// holding the Destination can record one while it is deleted.
// Returns *StorageDestinationInUseError when refused.
func (d *DB) DeleteStorageDestinationUnlessInUse(id int64) error {
	_, err := d.deleteStorageDestination(id, true)
	return err
}

func (d *DB) deleteStorageDestination(id int64, refuseInUse bool) (disabledJobs int, err error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, fmt.Errorf("delete storage destination: begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op

	if refuseInUse {
		var inUse StorageDestinationInUseError
		if err := tx.QueryRow(countPrimaryJobsByStorageDestSQL, id).Scan(&inUse.PrimaryJobs); err != nil {
			return 0, fmt.Errorf("delete storage destination: count primary jobs: %w", err)
		}
		if err := tx.QueryRow(countRestorePointsByStorageDestSQL, id).Scan(&inUse.RestorePoints); err != nil {
			return 0, fmt.Errorf("delete storage destination: count restore points: %w", err)
		}
		if inUse.PrimaryJobs > 0 || inUse.RestorePoints > 0 {
			return 0, &inUse
		}
	}

	if _, err := tx.Exec("DELETE FROM job_destinations WHERE storage_dest_id = ?", id); err != nil {
		return 0, fmt.Errorf("delete storage destination: detach secondary job destinations: %w", err)
	}
	// NULL, not 0, because the column is a foreign key. Go scans it back as 0.
	orphaned, err := tx.Exec("UPDATE jobs SET enabled = 0, storage_dest_id = NULL WHERE storage_dest_id = ?", id)
	if err != nil {
		return 0, fmt.Errorf("delete storage destination: orphan jobs: %w", err)
	}
	disabled, err := orphaned.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete storage destination: count orphaned jobs: %w", err)
	}
	if _, err := tx.Exec("UPDATE replication_sources SET storage_dest_id = NULL WHERE storage_dest_id = ?", id); err != nil {
		return 0, fmt.Errorf("delete storage destination: orphan replication sources: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM storage_destinations WHERE id = ?", id); err != nil {
		return 0, fmt.Errorf("delete storage destination: delete row: %w", err)
	}
	if err := resolveOrphanAnomalies(context.Background(), tx); err != nil {
		return 0, fmt.Errorf("delete storage destination: %w", err)
	}
	if err := d.deleteDedupIndexForStorage(id); err != nil {
		return 0, fmt.Errorf("delete storage destination: purge dedup index: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("delete storage destination: commit: %w", err)
	}
	return int(disabled), nil
}

// ListDBBackupDestinations returns all destinations with
// backup_database_enabled=1. Used by the runner to fan out the DB
// backup after each successful job.
func (d *DB) ListDBBackupDestinations() ([]StorageDestination, error) {
	all, err := d.ListStorageDestinations()
	if err != nil {
		return nil, err
	}
	out := make([]StorageDestination, 0)
	for _, dest := range all {
		if dest.BackupDatabaseEnabled {
			out = append(out, dest)
		}
	}
	return out, nil
}

const countPrimaryJobsByStorageDestSQL = "SELECT COUNT(*) FROM jobs WHERE storage_dest_id = ?"

// DeleteDedupState removes all deduplication index rows (packs, chunks, GC
// runs) for a storage destination. Called when the last dedup job on a
// destination is deleted and its shared _vault repo is removed from storage, so
// a future backup re-initialises the repo from a clean slate rather than
// inheriting stale pack/chunk references. The destination row itself is left
// intact. (issue #143)
func (d *DB) DeleteDedupState(storageDestID int64) error {
	if err := d.WithDedupTx(context.Background(), func(tx *sql.Tx) error {
		// Delete chunks before packs so the operation succeeds whether or not
		// SQLite foreign-key cascades are enabled in this connection.
		if _, err := tx.Exec("DELETE FROM dedup_chunks WHERE storage_id = ?", storageDestID); err != nil {
			return fmt.Errorf("delete dedup state: delete chunks: %w", err)
		}
		if _, err := tx.Exec("DELETE FROM dedup_packs WHERE storage_id = ?", storageDestID); err != nil {
			return fmt.Errorf("delete dedup state: delete packs: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("delete dedup state: begin primary transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful Commit
	if _, err := tx.Exec("DELETE FROM dedup_gc_runs WHERE storage_id = ?", storageDestID); err != nil {
		return fmt.Errorf("delete dedup state: delete gc runs: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete dedup state: commit: %w", err)
	}
	return nil
}

// ListJobsByStorageDestID returns id/name pairs of every job that references
// the given storage destination. Used by the dependent-jobs API surface so the
// UI can render which jobs would be orphaned by a delete.
func (d *DB) ListJobsByStorageDestID(storageDestID int64) ([]JobRef, error) {
	rows, err := d.Query("SELECT id, name FROM jobs WHERE storage_dest_id = ? ORDER BY name", storageDestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	jobs := make([]JobRef, 0)
	for rows.Next() {
		var j JobRef
		if err := rows.Scan(&j.ID, &j.Name); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// JobRef is a slim id/name view of a job for endpoints that don't need the
// full Job model.
type JobRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// DedupPack is one row in the dedup_packs table: a single pack blob written
// to a storage destination plus its metadata.
type DedupPack struct {
	ID         string
	StorageID  int64
	Path       string
	SizeBytes  int64
	ChunkCount int
	// DeleteState tracks how far GC has got through retiring this pack:
	// PackLive, PackMarked, or PackTombstoned. Anything other than PackLive
	// excludes its chunks from HasDedupChunk.
	DeleteState int
}

// DedupChunk is one row in the dedup_chunks table: a chunk's location within
// a pack. (storage_id, chunk_id) is the primary key.
type DedupChunk struct {
	ChunkID   []byte
	StorageID int64
	PackID    string
	Offset    int64
	Length    int64
}

// UpsertDedupPack inserts a pack row; idempotent — duplicate IDs are ignored.
func (d *DB) UpsertDedupPack(p DedupPack) error {
	return d.withDedupWriter(func(w *sql.DB) error {
		_, err := w.Exec(`
        INSERT OR IGNORE INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at)
        VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
			p.ID, p.StorageID, p.Path, p.SizeBytes, p.ChunkCount)
		return err
	})
}

// UpsertDedupChunk inserts a chunk-to-pack mapping; idempotent.
func (d *DB) UpsertDedupChunk(c DedupChunk) error {
	// Ignore-on-conflict for a live owner (crash-retry idempotency), but
	// REPOINT when the existing row still names a pack GC has marked for
	// deletion. HasDedupChunk hides such chunks, so the packer rewrites the
	// content into a fresh pack — without this the mapping would stay on the
	// doomed pack, and deleting it would cascade the row away and strand the
	// backup that just wrote the replacement.
	return d.withDedupWriter(func(w *sql.DB) error {
		_, err := w.Exec(`
        INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length)
        VALUES (?, ?, ?, ?, ?)
        ON CONFLICT(storage_id, chunk_id) DO UPDATE SET
            pack_id = excluded.pack_id,
            offset  = excluded.offset,
            length  = excluded.length
        WHERE EXISTS (
            SELECT 1 FROM dedup_packs p
             WHERE p.storage_id     = dedup_chunks.storage_id
               AND p.id             = dedup_chunks.pack_id
               AND p.pending_delete <> 0)`,
			c.ChunkID, c.StorageID, c.PackID, c.Offset, c.Length)
		return err
	})
}

// ReplaceDedupPack upserts a pack row using REPLACE semantics — used only by
// the rebuild path so a later add-line wins over an earlier one (which lets
// compaction move a chunk to a new pack and have rebuild end with the new
// location). The live-write path uses UpsertDedupPack (INSERT OR IGNORE),
// because crash-retry writes identical bytes and identity is correct.
func (d *DB) ReplaceDedupPack(p DedupPack) error {
	return d.withDedupWriter(func(w *sql.DB) error {
		_, err := w.Exec(`
        INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at)
        VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
        ON CONFLICT(id) DO UPDATE SET
            path        = excluded.path,
            size_bytes  = excluded.size_bytes,
            chunk_count = excluded.chunk_count`,
			p.ID, p.StorageID, p.Path, p.SizeBytes, p.ChunkCount)
		return err
	})
}

// ReplaceDedupChunk upserts a chunk row using REPLACE semantics (see
// ReplaceDedupPack). Used only by the rebuild path.
func (d *DB) ReplaceDedupChunk(c DedupChunk) error {
	return d.withDedupWriter(func(w *sql.DB) error {
		_, err := w.Exec(`
        INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length)
        VALUES (?, ?, ?, ?, ?)
        ON CONFLICT(storage_id, chunk_id) DO UPDATE SET
            pack_id = excluded.pack_id,
            offset  = excluded.offset,
            length  = excluded.length`,
			c.ChunkID, c.StorageID, c.PackID, c.Offset, c.Length)
		return err
	})
}

// HasDedupChunk returns true if the destination already stores this chunk.
func (d *DB) HasDedupChunk(storageID int64, chunkID []byte) (bool, error) {
	var one int
	// Chunks belonging to a pack GC has tombstoned are NOT present, even while
	// the row survives a failed delete. Advertising them would let a later
	// backup reference a pack whose tombstone is already durable on storage,
	// so a RebuildFromStorage would drop those chunks and leave that backup
	// unrestorable. NOT EXISTS rather than a join so a chunk with no pack row
	// still reports present, as before.
	err := d.withDedupReader(func(r *sql.DB) error {
		return r.QueryRow(`
		SELECT 1 FROM dedup_chunks c
		 WHERE c.storage_id=? AND c.chunk_id=?
		   AND NOT EXISTS (
		         SELECT 1 FROM dedup_packs p
		          WHERE p.storage_id = c.storage_id
		            AND p.id = c.pack_id
		            AND p.pending_delete <> 0)`,
			storageID, chunkID).Scan(&one)
	})
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// LocateDedupChunk returns the pack path + chunk offset + length to range-read.
func (d *DB) LocateDedupChunk(storageID int64, chunkID []byte) (packPath string, offset, length int64, err error) {
	return d.LocateDedupChunkContext(context.Background(), storageID, chunkID)
}

func (d *DB) LocateDedupChunkContext(ctx context.Context, storageID int64, chunkID []byte) (packPath string, offset, length int64, err error) {
	err = d.withDedupReader(func(r *sql.DB) error {
		return r.QueryRowContext(ctx, `
        SELECT p.path, c.offset, c.length
          FROM dedup_chunks c JOIN dedup_packs p ON c.pack_id = p.id
         WHERE c.storage_id=? AND c.chunk_id=?`,
			storageID, chunkID).Scan(&packPath, &offset, &length)
	})
	return
}

// DedupChunkLocation identifies the pack path and byte slice for a located dedup chunk.
type DedupChunkLocation struct {
	ChunkID  []byte
	PackPath string
	Offset   int64
	Length   int64
}

// LocateDedupChunksContext resolves pack locations for a batch of chunk IDs
// in bounded SQLite IN-clause batches so verification does not issue N serial
// point queries on the single-connection DB pool. Missing chunks are omitted
// from the returned slice.
func (d *DB) LocateDedupChunksContext(ctx context.Context, storageID int64, chunkIDs [][]byte) ([]DedupChunkLocation, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	const batchSize = 500
	out := make([]DedupChunkLocation, 0, len(chunkIDs))
	if err := d.withDedupReader(func(r *sql.DB) error {
		for start := 0; start < len(chunkIDs); start += batchSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := start + batchSize
			if end > len(chunkIDs) {
				end = len(chunkIDs)
			}
			batch := chunkIDs[start:end]
			placeholders := "?" + strings.Repeat(",?", len(batch)-1)
			args := []any{storageID}
			for _, cid := range batch {
				args = append(args, cid)
			}
			query := `
        SELECT c.chunk_id, p.path, c.offset, c.length
          FROM dedup_chunks c JOIN dedup_packs p ON c.pack_id = p.id
         WHERE c.storage_id=? AND c.chunk_id IN (` + placeholders + `)` // #nosec G202 -- only placeholders are concatenated
			if err := locateDedupChunkBatch(ctx, r, query, args, &out); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func locateDedupChunkBatch(ctx context.Context, r *sql.DB, query string, args []any, out *[]DedupChunkLocation) error {
	rows, err := r.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var loc DedupChunkLocation
		var rawID []byte
		if err := rows.Scan(&rawID, &loc.PackPath, &loc.Offset, &loc.Length); err != nil {
			return err
		}
		loc.ChunkID = append([]byte(nil), rawID...)
		*out = append(*out, loc)
	}
	return rows.Err()
}

// DedupAggregates is the source-of-truth stats snapshot for one destination,
// computed from SQL aggregates rather than from in-memory counters. Used by
// the Storage page's dedup stats card (polled every 30s) so a fresh daemon
// process or a different goroutine still sees the correct totals.
type DedupAggregates struct {
	TotalChunks   int64 // COUNT(*) dedup_chunks
	TotalPacks    int64 // COUNT(*) dedup_packs
	PhysicalBytes int64 // SUM(size_bytes) dedup_packs
	LogicalBytes  int64 // SUM(size_bytes) of live dedup restore_points for jobs on this destination
}

// DedupAggregates returns SQL-derived totals for the destination. Caller must
// already have verified the destination is dedup-enabled.
func (d *DB) DedupAggregates(storageID int64) (DedupAggregates, error) {
	var agg DedupAggregates
	if err := d.withDedupReader(func(r *sql.DB) error {
		var phys sql.NullInt64
		if err := r.QueryRow(`
        SELECT COUNT(*), COALESCE(SUM(size_bytes), 0)
          FROM dedup_packs WHERE storage_id=?`, storageID).Scan(&agg.TotalPacks, &phys); err != nil {
			return fmt.Errorf("aggregate packs: %w", err)
		}
		agg.PhysicalBytes = phys.Int64
		if err := r.QueryRow(`
        SELECT COUNT(*) FROM dedup_chunks WHERE storage_id=?`, storageID).Scan(&agg.TotalChunks); err != nil {
			return fmt.Errorf("aggregate chunks: %w", err)
		}
		return nil
	}); err != nil {
		return agg, err
	}
	// Logical = sum of per-restore-point byte counts for dedup runs. The
	// runner persists this on restore_points.size_bytes at backup time, so
	// it reflects the user's "would-have-cost-without-dedup" total across
	// every snapshot still present on this destination.
	//
	// We must NOT filter on `manifest_id IS NOT NULL`: that column is only set
	// for single-item dedup jobs; multi-item jobs (e.g. a containers backup)
	// leave it NULL and record per-item IDs in metadata.item_manifests, so the
	// old filter zeroed out logical bytes — and the dedup ratio — for every
	// multi-item dedup destination. The caller has already verified this
	// destination is dedup-enabled, and dedup mode is immutable per
	// destination, so every restore point for its jobs is a dedup restore
	// point. Restore points are hard-deleted, so no soft-delete filter needed.
	var logical sql.NullInt64
	if err := d.QueryRow(`
        SELECT COALESCE(SUM(rp.size_bytes), 0)
          FROM restore_points rp
          LEFT JOIN jobs j ON j.id = rp.job_id
         WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) = ?`, storageID).Scan(&logical); err != nil {
		return agg, fmt.Errorf("aggregate logical bytes: %w", err)
	}
	agg.LogicalBytes = logical.Int64
	return agg, nil
}

// DropDedupState wipes all SQLite dedup rows for one destination.
// Used by `vault dedup repair` and tests.
// Does NOT touch the on-storage pack/index blobs.
func (d *DB) DropDedupState(storageID int64) error {
	if err := d.deleteDedupIndexForStorage(storageID); err != nil {
		return err
	}
	if _, err := d.Exec(`DELETE FROM dedup_gc_runs WHERE storage_id=?`, storageID); err != nil {
		return err
	}
	return nil
}

// RebuildDedupDestinationIndex atomically replaces dedup_packs and
// dedup_chunks for storageID inside a single dedup.db transaction, preserving
// dedup_gc_runs in vault.db. If fn returns an error, the transaction rolls back
// so an interrupted replay never leaves a partial index.
func (d *DB) RebuildDedupDestinationIndex(
	ctx context.Context,
	storageID int64,
	fn func(replacePack func(DedupPack) error, replaceChunk func(DedupChunk) error) error,
) error {
	return d.rebuildDedupDestinationIndex(ctx, storageID, false, fn)
}

// RebuildDedupDestinationIndexIfEmpty behaves like RebuildDedupDestinationIndex
// except that it re-checks inside the writer transaction whether any pack row
// already exists for storageID. If a concurrent writer registered a pack while
// storage index blobs were being read, the replay is skipped rather than
// wiping the newly registered pack.
func (d *DB) RebuildDedupDestinationIndexIfEmpty(
	ctx context.Context,
	storageID int64,
	fn func(replacePack func(DedupPack) error, replaceChunk func(DedupChunk) error) error,
) error {
	return d.rebuildDedupDestinationIndex(ctx, storageID, true, fn)
}

func (d *DB) rebuildDedupDestinationIndex(
	ctx context.Context,
	storageID int64,
	onlyIfEmpty bool,
	fn func(replacePack func(DedupPack) error, replaceChunk func(DedupChunk) error) error,
) error {
	return d.WithDedupTx(ctx, func(tx *sql.Tx) error {
		if onlyIfEmpty {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dedup_packs WHERE storage_id = ?)`, storageID).Scan(&exists); err != nil {
				return fmt.Errorf("check existing dedup packs: %w", err)
			}
			if exists != 0 {
				return nil
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM dedup_chunks WHERE storage_id=?`, storageID); err != nil {
			return fmt.Errorf("clear dedup chunks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM dedup_packs WHERE storage_id=?`, storageID); err != nil {
			return fmt.Errorf("clear dedup packs: %w", err)
		}
		packStmt, err := tx.PrepareContext(ctx, `
        INSERT INTO dedup_packs (id, storage_id, path, size_bytes, chunk_count, created_at)
        VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
        ON CONFLICT(id) DO UPDATE SET
            path        = excluded.path,
            size_bytes  = excluded.size_bytes,
            chunk_count = excluded.chunk_count`)
		if err != nil {
			return fmt.Errorf("prepare replace pack: %w", err)
		}
		defer packStmt.Close()

		chunkStmt, err := tx.PrepareContext(ctx, `
        INSERT INTO dedup_chunks (chunk_id, storage_id, pack_id, offset, length)
        VALUES (?, ?, ?, ?, ?)
        ON CONFLICT(storage_id, chunk_id) DO UPDATE SET
            pack_id = excluded.pack_id,
            offset  = excluded.offset,
            length  = excluded.length`)
		if err != nil {
			return fmt.Errorf("prepare replace chunk: %w", err)
		}
		defer chunkStmt.Close()

		replacePack := func(p DedupPack) error {
			if _, err := packStmt.ExecContext(ctx, p.ID, p.StorageID, p.Path, p.SizeBytes, p.ChunkCount); err != nil {
				return fmt.Errorf("dedup: replace pack: %w", err)
			}
			return nil
		}
		replaceChunk := func(c DedupChunk) error {
			if _, err := chunkStmt.ExecContext(ctx, c.ChunkID, c.StorageID, c.PackID, c.Offset, c.Length); err != nil {
				return fmt.Errorf("dedup: replace chunk: %w", err)
			}
			return nil
		}
		return fn(replacePack, replaceChunk)
	})
}

// ListDedupPacks returns every pack registered for a destination.
func (d *DB) ListDedupPacks(storageID int64) ([]DedupPack, error) {
	var out []DedupPack
	err := d.withDedupReader(func(r *sql.DB) error {
		rows, err := r.Query(`SELECT id, storage_id, path, size_bytes, chunk_count, COALESCE(pending_delete, 0) FROM dedup_packs WHERE storage_id=?`, storageID)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = []DedupPack{}
		for rows.Next() {
			var p DedupPack
			if err := rows.Scan(&p.ID, &p.StorageID, &p.Path, &p.SizeBytes, &p.ChunkCount, &p.DeleteState); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteDedupPack removes a pack row and (via FK ON DELETE CASCADE) all its
// chunk rows. Live callers (GC, compaction) should append a tombstone via
// Index.AppendTombstone and delete the on-storage blob BEFORE calling this,
// so a crash mid-delete is recoverable via Index.RebuildFromStorage.
//
// The rebuild path deliberately does NOT call this. Because chunk rows are
// one-per-(storage_id, chunk_id), the cascade here would remove a chunk that a
// surviving pack still holds if a dead pack's add line happened to be replayed
// last. RebuildFromStorage collects tombstoned pack IDs up front and skips
// their adds instead — see the comment there.
func (d *DB) DeleteDedupPack(storageID int64, packID string) error {
	return d.withDedupWriter(func(w *sql.DB) error {
		_, err := w.Exec(`DELETE FROM dedup_packs WHERE storage_id=? AND id=?`, storageID, packID)
		return err
	})
}

// Pack retirement states, stored in dedup_packs.pending_delete. GC advances a
// pack through them in order; anything past PackLive hides the pack's chunks
// from HasDedupChunk so nothing new can dedupe against a pack on its way out.
//
// PackMarked is set BEFORE the tombstone is written, not after. The tombstone
// is durable on storage the moment it lands, so if the process died between
// writing it and marking the row, SQLite would still advertise the pack as
// live and a backup could reuse chunks that a later RebuildFromStorage
// suppresses. Marking first makes that window harmless.
//
// PackTombstoned records that the tombstone write succeeded, so a retry can
// skip re-writing it — otherwise a pack whose delete keeps failing would
// accumulate one index blob per GC run.
const (
	PackLive = iota
	PackMarked
	PackTombstoned
)

// SetDedupPackDeleteState advances a pack's retirement state. Monotonic: a
// lower state is never written over a higher one, so GC re-applying PackMarked
// on a retry cannot regress a row that already reached PackTombstoned and make
// the next sweep write a second tombstone. Idempotent for the same state.
func (d *DB) SetDedupPackDeleteState(storageID int64, packID string, state int) error {
	return d.withDedupWriter(func(w *sql.DB) error {
		_, err := w.Exec(
			`UPDATE dedup_packs SET pending_delete=?
		  WHERE storage_id=? AND id=? AND COALESCE(pending_delete, 0) < ?`,
			state, storageID, packID, state)
		return err
	})
}

// ListDedupChunksByPack returns every chunk row inside one pack.
func (d *DB) ListDedupChunksByPack(storageID int64, packID string) ([]DedupChunk, error) {
	var out []DedupChunk
	err := d.withDedupReader(func(r *sql.DB) error {
		rows, err := r.Query(`SELECT chunk_id, storage_id, pack_id, offset, length FROM dedup_chunks WHERE storage_id=? AND pack_id=?`, storageID, packID)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = []DedupChunk{}
		for rows.Next() {
			var c DedupChunk
			if err := rows.Scan(&c.ChunkID, &c.StorageID, &c.PackID, &c.Offset, &c.Length); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RepointDedupChunks updates pack_id / offset / length for a batch of
// chunks in a single transaction. Used by the compaction path after a new
// pack is flushed: the surviving chunks are atomically re-pointed from the
// old pack to the new one before the old pack is deleted. If any row fails
// the whole batch rolls back so we never partially re-point. No-op on an
// empty slice.
func (d *DB) RepointDedupChunks(storageID int64, updates []DedupChunk) error {
	if len(updates) == 0 {
		return nil
	}
	return d.WithDedupTx(context.Background(), func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`UPDATE dedup_chunks SET pack_id=?, offset=?, length=? WHERE storage_id=? AND chunk_id=?`)
		if err != nil {
			return fmt.Errorf("repoint chunks prepare: %w", err)
		}
		defer stmt.Close()
		for _, c := range updates {
			res, err := stmt.Exec(c.PackID, c.Offset, c.Length, storageID, c.ChunkID)
			if err != nil {
				return fmt.Errorf("repoint chunk %x: %w", c.ChunkID, err)
			}
			// A zero-row UPDATE means the chunk row doesn't exist (stale or
			// wrong chunkID). The caller will then delete the old pack and
			// lose the chunk forever, so surface this as a hard error and
			// roll back the whole batch rather than silently succeeding.
			n, _ := res.RowsAffected()
			if n == 0 {
				return fmt.Errorf("repoint chunk %x: no matching row (storage %d)", c.ChunkID, storageID)
			}
		}
		return nil
	})
}

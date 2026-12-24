package db

import (
	"context"
	"fmt"
	"strings"
)

// ListJobDestinations returns a Job's attached Secondary Destinations ordered
// by sort_order ASC, id ASC.
func (d *DB) ListJobDestinations(jobID int64) ([]JobDestination, error) {
	return d.ListJobDestinationsContext(context.Background(), jobID)
}

func (d *DB) ListJobDestinationsContext(ctx context.Context, jobID int64) ([]JobDestination, error) {
	return listJobDestinations(ctx, d, jobID)
}

func listJobDestinations(ctx context.Context, q jobSQL, jobID int64) ([]JobDestination, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, job_id, storage_dest_id,
		       inherit_retention, retention_count, retention_days,
		       keep_latest, keep_daily, keep_weekly, keep_monthly, keep_yearly,
		       sort_order, created_at
		  FROM job_destinations
		 WHERE job_id = ?
		 ORDER BY sort_order ASC, id ASC`, jobID)
	if err != nil {
		return nil, fmt.Errorf("list job destinations for job %d: %w", jobID, err)
	}
	defer rows.Close()
	var out []JobDestination
	for rows.Next() {
		var jd JobDestination
		if err := rows.Scan(
			&jd.ID, &jd.JobID, &jd.StorageDestID,
			&jd.InheritRetention, &jd.RetentionCount, &jd.RetentionDays,
			&jd.KeepLatest, &jd.KeepDaily, &jd.KeepWeekly, &jd.KeepMonthly, &jd.KeepYearly,
			&jd.SortOrder, &jd.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan job destination: %w", err)
		}
		out = append(out, jd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job destinations: %w", err)
	}
	// Close rows before issuing the follow-up name query so single-connection
	// SQLite pools (SetMaxOpenConns(1)) never deadlock.
	_ = rows.Close()
	if len(out) > 0 {
		names, err := loadStorageDestinationNames(ctx, q)
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i].StorageDestName = names[out[i].StorageDestID]
		}
	}
	return out, nil
}

func (d *DB) allJobDestinations(ctx context.Context) (map[int64][]JobDestination, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT id, job_id, storage_dest_id,
		       inherit_retention, retention_count, retention_days,
		       keep_latest, keep_daily, keep_weekly, keep_monthly, keep_yearly,
		       sort_order, created_at
		  FROM job_destinations
		 ORDER BY job_id ASC, sort_order ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list all job destinations: %w", err)
	}
	defer rows.Close()
	byJob := make(map[int64][]JobDestination)
	for rows.Next() {
		var jd JobDestination
		if err := rows.Scan(
			&jd.ID, &jd.JobID, &jd.StorageDestID,
			&jd.InheritRetention, &jd.RetentionCount, &jd.RetentionDays,
			&jd.KeepLatest, &jd.KeepDaily, &jd.KeepWeekly, &jd.KeepMonthly, &jd.KeepYearly,
			&jd.SortOrder, &jd.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan job destination: %w", err)
		}
		byJob[jd.JobID] = append(byJob[jd.JobID], jd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job destinations: %w", err)
	}
	// Close rows before issuing the follow-up name query so single-connection
	// SQLite pools (SetMaxOpenConns(1)) never deadlock.
	_ = rows.Close()
	if len(byJob) > 0 {
		names, err := loadStorageDestinationNames(ctx, d)
		if err != nil {
			return nil, err
		}
		for jobID, slice := range byJob {
			for i := range slice {
				slice[i].StorageDestName = names[slice[i].StorageDestID]
			}
			byJob[jobID] = slice
		}
	}
	return byJob, nil
}

func loadStorageDestinationNames(ctx context.Context, q jobSQL) (map[int64]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name FROM storage_destinations`)
	if err != nil {
		return nil, fmt.Errorf("list storage destination names: %w", err)
	}
	defer rows.Close()
	names := make(map[int64]string)
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("scan storage destination name: %w", err)
		}
		names[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate storage destination names: %w", err)
	}
	return names, nil
}

func replaceJobDestinations(ctx context.Context, q jobSQL, jobID int64, dests []JobDestination) error {
	if _, err := q.ExecContext(ctx, `DELETE FROM job_destinations WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("clear job destinations for job %d: %w", jobID, err)
	}
	for idx, jd := range dests {
		retCount, retDays := jd.RetentionCount, jd.RetentionDays
		kl, kd, kw, km, ky := jd.KeepLatest, jd.KeepDaily, jd.KeepWeekly, jd.KeepMonthly, jd.KeepYearly
		if jd.InheritRetention {
			retCount, retDays, kl, kd, kw, km, ky = 0, 0, 0, 0, 0, 0, 0
		}
		if _, err := q.ExecContext(ctx, `
			INSERT INTO job_destinations (
				job_id, storage_dest_id, inherit_retention,
				retention_count, retention_days,
				keep_latest, keep_daily, keep_weekly, keep_monthly, keep_yearly,
				sort_order
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			jobID, jd.StorageDestID, jd.InheritRetention,
			retCount, retDays,
			kl, kd, kw, km, ky,
			idx,
		); err != nil {
			return fmt.Errorf("insert job destination %d for job %d: %w", jd.StorageDestID, jobID, err)
		}
	}
	return nil
}

// SetJobDestinations replaces the Secondary Destinations attached to a Job.
// Production callers should prefer Job Intake's atomic transaction; this helper
// supports setup and direct DB tests.
func (d *DB) SetJobDestinations(ctx context.Context, jobID int64, dests []JobDestination) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set job destinations: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := replaceJobDestinations(ctx, tx, jobID, dests); err != nil {
		return err
	}
	return tx.Commit()
}

// UpsertJobRunDestination inserts or updates a per-Destination outcome row for
// a Backup Run.
func (d *DB) UpsertJobRunDestination(rec JobRunDestination) (int64, error) {
	return d.UpsertJobRunDestinationContext(context.Background(), rec)
}

func (d *DB) UpsertJobRunDestinationContext(ctx context.Context, rec JobRunDestination) (int64, error) {
	res, err := d.ExecContext(ctx, `
		INSERT INTO job_run_destinations (
			job_run_id, storage_dest_id, storage_dest_name, role, status,
			error, restore_point_id, size_bytes, started_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_run_id, storage_dest_id) DO UPDATE SET
			storage_dest_name = CASE WHEN excluded.storage_dest_name <> '' THEN excluded.storage_dest_name ELSE job_run_destinations.storage_dest_name END,
			role              = excluded.role,
			status            = excluded.status,
			error             = excluded.error,
			restore_point_id  = CASE WHEN excluded.restore_point_id > 0 THEN excluded.restore_point_id ELSE job_run_destinations.restore_point_id END,
			size_bytes        = excluded.size_bytes,
			started_at        = COALESCE(job_run_destinations.started_at, excluded.started_at),
			completed_at      = COALESCE(excluded.completed_at, job_run_destinations.completed_at)`,
		rec.JobRunID, rec.StorageDestID, rec.StorageDestName, rec.Role, rec.Status,
		rec.Error, rec.RestorePointID, rec.SizeBytes, rec.StartedAt, rec.CompletedAt,
	)
	if err != nil {
		return 0, fmt.Errorf("upsert job run destination (run %d, dest %d): %w", rec.JobRunID, rec.StorageDestID, err)
	}
	return res.LastInsertId()
}

// ListJobRunDestinations returns the per-Destination rows for one Backup Run,
// Primary first then Secondaries in insertion order.
func (d *DB) ListJobRunDestinations(runID int64) ([]JobRunDestination, error) {
	return d.ListJobRunDestinationsContext(context.Background(), runID)
}

func (d *DB) ListJobRunDestinationsContext(ctx context.Context, runID int64) ([]JobRunDestination, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT rd.id, rd.job_run_id, rd.storage_dest_id, COALESCE(rd.storage_dest_name, ''),
		       rd.role, rd.status, rd.error, rd.restore_point_id, rd.size_bytes,
		       rd.started_at, rd.completed_at
		  FROM job_run_destinations rd
		 WHERE rd.job_run_id = ?
		 ORDER BY CASE WHEN rd.role = 'primary' THEN 0 ELSE 1 END, rd.id ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("list job run destinations for run %d: %w", runID, err)
	}
	defer rows.Close()
	var out []JobRunDestination
	for rows.Next() {
		var rd JobRunDestination
		if err := rows.Scan(
			&rd.ID, &rd.JobRunID, &rd.StorageDestID, &rd.StorageDestName,
			&rd.Role, &rd.Status, &rd.Error, &rd.RestorePointID, &rd.SizeBytes,
			&rd.StartedAt, &rd.CompletedAt,
		); err != nil {
			return nil, fmt.Errorf("scan job run destination: %w", err)
		}
		out = append(out, rd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job run destinations: %w", err)
	}
	return out, nil
}

// attachRunDestinations hydrates Destinations on a slice of JobRuns in batched
// queries so list endpoints do not issue one query per run.
func (d *DB) attachRunDestinations(ctx context.Context, runs []JobRun) error {
	if len(runs) == 0 {
		return nil
	}
	const batchSize = 500
	byRun := make(map[int64][]JobRunDestination, len(runs))
	for start := 0; start < len(runs); start += batchSize {
		end := min(start+batchSize, len(runs))
		batch := runs[start:end]
		placeholders := "?" + strings.Repeat(",?", len(batch)-1)
		args := make([]any, len(batch))
		for i, r := range batch {
			args[i] = r.ID
		}
		// aikido-ignore-next-line AIK_go_G202 -- placeholders are constant "?" tokens; run IDs are bound via args.
		query := `
			SELECT rd.id, rd.job_run_id, rd.storage_dest_id, COALESCE(rd.storage_dest_name, ''),
			       rd.role, rd.status, rd.error, rd.restore_point_id, rd.size_bytes,
			       rd.started_at, rd.completed_at
			  FROM job_run_destinations rd
			 WHERE rd.job_run_id IN (` + placeholders + `)
			 ORDER BY rd.job_run_id ASC, CASE WHEN rd.role = 'primary' THEN 0 ELSE 1 END, rd.id ASC`
		if err := d.scanRunDestinationBatch(ctx, query, args, byRun); err != nil {
			return err
		}
	}
	for i := range runs {
		if dests := byRun[runs[i].ID]; len(dests) > 0 {
			runs[i].Destinations = dests
		}
	}
	return nil
}

func (d *DB) scanRunDestinationBatch(ctx context.Context, query string, args []any, byRun map[int64][]JobRunDestination) error {
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("batch list job run destinations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rd JobRunDestination
		if err := rows.Scan(
			&rd.ID, &rd.JobRunID, &rd.StorageDestID, &rd.StorageDestName,
			&rd.Role, &rd.Status, &rd.Error, &rd.RestorePointID, &rd.SizeBytes,
			&rd.StartedAt, &rd.CompletedAt,
		); err != nil {
			return fmt.Errorf("scan job run destination: %w", err)
		}
		byRun[rd.JobRunID] = append(byRun[rd.JobRunID], rd)
	}
	return rows.Err()
}

// CountSecondaryJobsByStorageDestID returns the number of Jobs that attach
// storageDestID as a Secondary Destination.
func (d *DB) CountSecondaryJobsByStorageDestID(storageDestID int64) (int, error) {
	var count int
	err := d.QueryRow(`SELECT COUNT(*) FROM job_destinations WHERE storage_dest_id = ?`, storageDestID).Scan(&count)
	return count, err
}

// ListSecondaryJobsByStorageDestID returns id/name pairs of every Job that
// attaches storageDestID as a Secondary Destination, ordered by name.
func (d *DB) ListSecondaryJobsByStorageDestID(storageDestID int64) ([]JobRef, error) {
	rows, err := d.Query(`
		SELECT j.id, j.name
		  FROM job_destinations jd
		  JOIN jobs j ON j.id = jd.job_id
		 WHERE jd.storage_dest_id = ?
		 ORDER BY j.name`, storageDestID)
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

// CountAllJobsByStorageDestID returns the number of distinct Jobs referencing
// storageDestID as either Primary or Secondary Destination.
func (d *DB) CountAllJobsByStorageDestID(storageDestID int64) (int, error) {
	var count int
	err := d.QueryRow(`
		SELECT COUNT(DISTINCT id) FROM (
			SELECT id FROM jobs WHERE storage_dest_id = ?
			UNION
			SELECT job_id AS id FROM job_destinations WHERE storage_dest_id = ?
		)`, storageDestID, storageDestID).Scan(&count)
	return count, err
}

// CountRestorePointsByStorageDestID returns the number of Restore Points stored
// on storageDestID (across both Primary and Secondary copies, including
// detached Secondary Restore Points).
func (d *DB) CountRestorePointsByStorageDestID(storageDestID int64) (int, error) {
	var count int
	err := d.QueryRow(countRestorePointsByStorageDestSQL, storageDestID).Scan(&count)
	return count, err
}

// countRestorePointsByStorageDestSQL counts the Restore Points whose effective
// Destination (their own, or their Job's for unbackfilled rows) is the bound id.
const countRestorePointsByStorageDestSQL = `
		SELECT COUNT(*)
		  FROM restore_points rp
		  LEFT JOIN jobs j ON j.id = rp.job_id
		 WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) = ?`

// ListRestorePointDestIDsForJob returns, in ascending order, the distinct
// Destinations that hold the Job's Restore Points, resolved the way
// ListRestorePointsForDest resolves them (a point's own Destination, else
// its Job's Primary). Retention uses it to find points left on a former
// Primary or a detached Secondary (#857).
func (d *DB) ListRestorePointDestIDsForJob(ctx context.Context, jobID int64) ([]int64, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT DISTINCT COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) AS dest_id
		  FROM restore_points rp
		  LEFT JOIN jobs j ON j.id = rp.job_id
		 WHERE rp.job_id = ?
		   AND COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) > 0
		 ORDER BY dest_id`, jobID)
	if err != nil {
		return nil, fmt.Errorf("list restore point destinations for job %d: %w", jobID, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list restore point destinations for job %d: scan: %w", jobID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list restore point destinations for job %d: %w", jobID, err)
	}
	return ids, nil
}

// ListRestorePointsForDest returns all Restore Points for a (Job, Destination)
// pair, newest first.
func (d *DB) ListRestorePointsForDest(ctx context.Context, jobID, destID int64) ([]RestorePoint, error) {
	rows, err := d.QueryContext(ctx,
		selectRestorePoint+`
		 WHERE rp.job_id = ?
		   AND COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) = ?
		 ORDER BY rp.created_at DESC, rp.id DESC`, jobID, destID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rps []RestorePoint
	for rows.Next() {
		rp, err := scanRestorePoint(rows)
		if err != nil {
			return nil, err
		}
		rps = append(rps, rp)
	}
	return rps, rows.Err()
}

// ListRestorePointPathsForDest returns the storage path of every Restore Point
// on a Destination, whatever its Job.
func (d *DB) ListRestorePointPathsForDest(destID int64) ([]string, error) {
	rows, err := d.Query(`SELECT rp.storage_path FROM restore_points rp
		 LEFT JOIN jobs j ON j.id = rp.job_id
		 WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) = ?`, destID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// GetLastRestorePointForDest returns the most recent Restore Point for a
// (Job, Destination) pair, regardless of backup type. Returns sql.ErrNoRows if
// none exist.
func (d *DB) GetLastRestorePointForDest(jobID, destID int64) (RestorePoint, error) {
	return scanRestorePoint(d.QueryRow(
		selectRestorePoint+`
		 WHERE rp.job_id = ?
		   AND COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) = ?
		 ORDER BY rp.created_at DESC, rp.id DESC LIMIT 1`, jobID, destID,
	))
}

// GetLastRestorePointByTypeForDest returns the most recent Restore Point of the
// given backup type for a (Job, Destination) pair. Returns sql.ErrNoRows if
// none exist.
func (d *DB) GetLastRestorePointByTypeForDest(jobID, destID int64, backupType string) (RestorePoint, error) {
	return scanRestorePoint(d.QueryRow(
		selectRestorePoint+`
		 WHERE rp.job_id = ?
		   AND COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) = ?
		   AND rp.backup_type = ?
		 ORDER BY rp.created_at DESC, rp.id DESC LIMIT 1`, jobID, destID, backupType,
	))
}

// GetLastRestorePointPreferPrimary returns the newest Backup Run's Restore
// Point for a Job, preferring the Job's Primary Destination within that run
// whatever the timestamps (e.g. default target for Restore Drills or quick
// restore). It falls back to a Secondary point when the run has no Primary one.
func (d *DB) GetLastRestorePointPreferPrimary(jobID int64) (RestorePoint, error) {
	return scanRestorePoint(d.QueryRow(
		selectRestorePoint+` WHERE rp.job_id = ?`+restorePointRunOrder+` LIMIT 1`, jobID,
	))
}

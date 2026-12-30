package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// nullableID maps the sentinel 0 ("no storage destination") to a SQL NULL so
// writes satisfy the storage_dest_id foreign key. Orphaned jobs (whose
// destination was deleted — issue #113) carry a 0 here and must round-trip
// without re-introducing a FK violation. Reads map NULL back to 0 via COALESCE.
func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func (d *DB) CreateJob(job Job) (int64, error) {
	return insertJob(context.Background(), d, job)
}

// MarkJobUnsaved notes that a program created a Job and nobody has saved it.
// The note is an update time just before the creation time: every save sets the
// update time to the current time, so it always clears the note. Comparing for
// equality would miss a save within the same second.
func (d *DB) MarkJobUnsaved(id int64) error {
	return markJobUnsaved(context.Background(), d, id)
}

func markJobUnsaved(ctx context.Context, q jobSQL, id int64) error {
	_, err := q.ExecContext(ctx, `UPDATE jobs SET updated_at = datetime(created_at, '-1 second') WHERE id = ?`, id)
	return err
}

// Unsaved reports whether nobody has saved the Job since MarkJobUnsaved.
func (j Job) Unsaved() bool { return j.UpdatedAt.Equal(j.CreatedAt.Add(-time.Second)) }

func normalizeJobKind(kind string) string {
	if strings.TrimSpace(kind) == "" {
		return JobKindStandard
	}
	return kind
}

// normalizeContainerOrder stores anything but "unraid" as "custom", so a
// caller that omits the field keeps the pre-#798 sort_order behaviour.
func normalizeContainerOrder(order string) string {
	if order == ContainerOrderUnraid {
		return ContainerOrderUnraid
	}
	return ContainerOrderCustom
}

func insertJob(ctx context.Context, q jobSQL, job Job) (int64, error) {
	res, err := q.ExecContext(ctx,
		`INSERT INTO jobs (name, description, enabled, schedule, backup_type_chain,
		retention_count, retention_days, compression, compression_level, encryption, container_mode, vm_mode, pre_script,
		post_script, notify_on, verify_backup, storage_dest_id, defer_remote_upload,
		keep_latest, keep_daily, keep_weekly, keep_monthly, keep_yearly,
		verify_schedule, verify_mode, full_backup_schedule,
		retry_max_override, retry_delays_override, anomaly_sensitivity,
		max_parallel_uploads, adaptive_enabled, auto_include_containers, container_image_digest_only,
		job_kind, migration_session_id, schedule_locked,
		container_order, respect_autostart_delays, default_stop_timeout_seconds, snapshot_resume,
		vm_shutdown_timeout_seconds, vm_shutdown_failure_policy, auto_update_containers, auto_update_observe_seconds,
		drill_schedule)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.Name, job.Description, job.Enabled, job.Schedule, job.BackupTypeChain,
		job.RetentionCount, job.RetentionDays, job.Compression, job.CompressionLevel, job.Encryption, job.ContainerMode,
		job.VMMode, job.PreScript, job.PostScript, job.NotifyOn, job.VerifyBackup, nullableID(job.StorageDestID),
		job.DeferRemoteUpload,
		job.KeepLatest, job.KeepDaily, job.KeepWeekly, job.KeepMonthly, job.KeepYearly,
		job.VerifySchedule, job.VerifyMode, job.FullBackupSchedule,
		job.RetryMaxOverride, job.RetryDelaysOverride, job.AnomalySensitivity,
		job.MaxParallelUploads, job.AdaptiveEnabled, job.AutoIncludeContainers, job.ContainerImageDigestOnly,
		normalizeJobKind(job.JobKind), job.MigrationSessionID, job.ScheduleLocked,
		normalizeContainerOrder(job.ContainerOrder), job.AutostartDelaysEnabled(), job.DefaultStopTimeout(),
		job.SnapshotResumeEnabled(),
		job.EffectiveVMShutdownTimeout(), job.EffectiveVMShutdownPolicy(), job.AutoUpdateContainersEnabled(),
		job.EffectiveAutoUpdateObserve(),
		job.DrillSchedule,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) GetJob(id int64) (Job, error) {
	return d.GetJobContext(context.Background(), id)
}

func (d *DB) GetJobContext(ctx context.Context, id int64) (Job, error) {
	return getJob(ctx, d, id)
}

const selectJob = `SELECT id, name, description, enabled, schedule, backup_type_chain,
		retention_count, retention_days, compression, compression_level, encryption, container_mode, vm_mode, pre_script,
		post_script, notify_on, verify_backup, COALESCE(storage_dest_id, 0), COALESCE(source_id, 0),
		COALESCE(defer_remote_upload, 0),
		COALESCE(keep_latest, 0), COALESCE(keep_daily, 0), COALESCE(keep_weekly, 0),
		COALESCE(keep_monthly, 0), COALESCE(keep_yearly, 0),
		COALESCE(verify_schedule, ''), COALESCE(verify_mode, 'quick'),
		COALESCE(full_backup_schedule, ''),
		retry_max_override, retry_delays_override,
		COALESCE(anomaly_sensitivity, ''),
		COALESCE(max_parallel_uploads, 1),
		COALESCE(adaptive_enabled, 0),
		COALESCE(auto_include_containers, 0),
		COALESCE(container_image_digest_only, 0),
		COALESCE(job_kind, 'standard'),
		COALESCE(migration_session_id, 0),
		COALESCE(schedule_locked, 0),
		COALESCE(container_order, 'custom'),
		COALESCE(respect_autostart_delays, 0),
		COALESCE(default_stop_timeout_seconds, 0),
		COALESCE(snapshot_resume, 0),
		COALESCE(vm_shutdown_timeout_seconds, 300),
		COALESCE(vm_shutdown_failure_policy, 'force'),
		COALESCE(auto_update_containers, 0),
		COALESCE(auto_update_observe_seconds, 30),
		COALESCE(drill_schedule, ''),
		created_at, updated_at
		FROM jobs`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var job Job
	var respectDelays bool
	var stopTimeout int
	var snapshotResume bool
	var autoUpdate bool
	err := row.Scan(&job.ID, &job.Name, &job.Description, &job.Enabled, &job.Schedule,
		&job.BackupTypeChain, &job.RetentionCount, &job.RetentionDays, &job.Compression, &job.CompressionLevel,
		&job.Encryption, &job.ContainerMode, &job.VMMode, &job.PreScript, &job.PostScript, &job.NotifyOn,
		&job.VerifyBackup, &job.StorageDestID, &job.SourceID, &job.DeferRemoteUpload,
		&job.KeepLatest, &job.KeepDaily, &job.KeepWeekly, &job.KeepMonthly, &job.KeepYearly,
		&job.VerifySchedule, &job.VerifyMode, &job.FullBackupSchedule,
		&job.RetryMaxOverride, &job.RetryDelaysOverride,
		&job.AnomalySensitivity,
		&job.MaxParallelUploads, &job.AdaptiveEnabled, &job.AutoIncludeContainers, &job.ContainerImageDigestOnly,
		&job.JobKind, &job.MigrationSessionID, &job.ScheduleLocked,
		&job.ContainerOrder, &respectDelays, &stopTimeout, &snapshotResume,
		&job.VMShutdownTimeoutSeconds, &job.VMShutdownFailurePolicy, &autoUpdate,
		&job.AutoUpdateObserveSeconds,
		&job.DrillSchedule,
		&job.CreatedAt, &job.UpdatedAt)
	job.RespectAutostartDelays = &respectDelays
	job.DefaultStopTimeoutSeconds = &stopTimeout
	job.SnapshotResume = &snapshotResume
	job.AutoUpdateContainers = &autoUpdate
	if err == sql.ErrNoRows {
		return job, ErrNotFound
	}
	return job, err
}

func getJob(ctx context.Context, q jobSQL, id int64) (Job, error) {
	job, err := scanJob(q.QueryRowContext(ctx, selectJob+" WHERE id = ?", id))
	if err != nil {
		return job, err
	}
	ids, err := jobChannelIDs(ctx, q, id)
	if err != nil {
		return job, err
	}
	job.NotificationChannelIDs = &ids
	secDests, err := listJobDestinations(ctx, q, id)
	if err != nil {
		return job, err
	}
	if len(secDests) > 0 {
		job.SecondaryDestinations = secDests
	}
	return job, nil
}

func (d *DB) ListJobs() ([]Job, error) {
	return d.ListJobsContext(context.Background())
}

func (d *DB) ListJobsContext(ctx context.Context) ([]Job, error) {
	rows, err := d.QueryContext(ctx, selectJob+" ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	channels, err := d.allJobChannelIDs(ctx)
	if err != nil {
		return nil, err
	}
	secDests, err := d.allJobDestinations(ctx)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		ids := channels[jobs[i].ID]
		if ids == nil {
			ids = []int64{}
		}
		jobs[i].NotificationChannelIDs = &ids
		if sds := secDests[jobs[i].ID]; len(sds) > 0 {
			jobs[i].SecondaryDestinations = sds
		}
	}
	return jobs, nil
}

func (d *DB) UpdateJob(job Job) error {
	_, err := updateJob(context.Background(), d, job)
	return err
}

// nextJobVersion is the updated_at of a saved Job. The editor compares it to see
// whether the Job changed since it was read (#1046), so two saves within one
// second must not share it.
const nextJobVersion = `COALESCE(MAX(datetime('now'), datetime(updated_at, '+1 second')), CURRENT_TIMESTAMP)`

// UpdateJobDrillSchedule sets only a Job's drill_schedule (#855), for the
// Disaster Recovery page. The caller validates the expression.
func (d *DB) UpdateJobDrillSchedule(ctx context.Context, jobID int64, schedule string) error {
	res, err := d.ExecContext(ctx, `UPDATE jobs SET drill_schedule = ?, updated_at = `+nextJobVersion+` WHERE id = ?`, schedule, jobID)
	if err != nil {
		return fmt.Errorf("update drill schedule of job %d: %w", jobID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// PatchJob sets only the given fields of a Job, so that a caller holding an
// older copy cannot undo a setting saved since (#1046). check runs under the
// write lock with the saved Job and must not access the database pool.
func (d *DB) PatchJob(ctx context.Context, id int64, name *string, enabled *bool, check func(Job) error) (Job, []JobItem, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, nil, fmt.Errorf("begin job patch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	current, err := getJob(ctx, tx, id)
	if err != nil {
		return Job{}, nil, fmt.Errorf("read current job: %w", err)
	}
	if err := check(current); err != nil {
		return Job{}, nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET name = COALESCE(?, name), enabled = COALESCE(?, enabled), updated_at = `+nextJobVersion+` WHERE id = ?`,
		name, enabled, id); err != nil {
		return Job{}, nil, fmt.Errorf("patch job: %w", err)
	}
	saved, err := getJob(ctx, tx, id)
	if err != nil {
		return Job{}, nil, fmt.Errorf("read saved job: %w", err)
	}
	items, err := getJobItems(ctx, tx, id)
	if err != nil {
		return Job{}, nil, fmt.Errorf("read job items: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Job{}, nil, fmt.Errorf("commit job patch: %w", err)
	}
	return saved, items, nil
}

// UnlockJobSchedule clears schedule_locked on a migrated Production Job and
// optionally enables its schedule without bumping updated_at (so validated
// fresh Backup Runs remain fresh after unlock).
func (d *DB) UnlockJobSchedule(ctx context.Context, id int64, enable bool) error {
	res, err := d.ExecContext(ctx,
		`UPDATE jobs SET schedule_locked = 0, enabled = CASE WHEN ? THEN 1 ELSE enabled END WHERE id = ?`,
		enable, id,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// updateJob never writes defer_remote_upload: the retired Deferred Upload
// column keeps its stored value for downgrades (#951).
func updateJob(ctx context.Context, q jobSQL, job Job) (sql.Result, error) {
	return q.ExecContext(ctx,
		`UPDATE jobs SET name=?, description=?, enabled=?, schedule=?, backup_type_chain=?,
		retention_count=?, retention_days=?, compression=?, compression_level=?, encryption=?, container_mode=?, vm_mode=?, pre_script=?,
		post_script=?, notify_on=?, verify_backup=?, storage_dest_id=?,
		keep_latest=?, keep_daily=?, keep_weekly=?, keep_monthly=?, keep_yearly=?,
		verify_schedule=?, verify_mode=?, full_backup_schedule=?,
		retry_max_override=?, retry_delays_override=?,
		anomaly_sensitivity=?,
		max_parallel_uploads=?, adaptive_enabled=?, auto_include_containers=?, container_image_digest_only=?,
		job_kind=?, migration_session_id=?, schedule_locked=?,
		container_order=?, respect_autostart_delays=?, default_stop_timeout_seconds=?, snapshot_resume=?,
		vm_shutdown_timeout_seconds=?, vm_shutdown_failure_policy=?, auto_update_containers=?,
		auto_update_observe_seconds=?,
		drill_schedule=?,
		updated_at=`+nextJobVersion+` WHERE id=?`,
		job.Name, job.Description, job.Enabled, job.Schedule, job.BackupTypeChain,
		job.RetentionCount, job.RetentionDays, job.Compression, job.CompressionLevel, job.Encryption, job.ContainerMode,
		job.VMMode, job.PreScript, job.PostScript, job.NotifyOn, job.VerifyBackup, nullableID(job.StorageDestID),
		job.KeepLatest, job.KeepDaily, job.KeepWeekly, job.KeepMonthly, job.KeepYearly,
		job.VerifySchedule, job.VerifyMode, job.FullBackupSchedule,
		job.RetryMaxOverride, job.RetryDelaysOverride,
		job.AnomalySensitivity,
		job.MaxParallelUploads, job.AdaptiveEnabled, job.AutoIncludeContainers, job.ContainerImageDigestOnly,
		normalizeJobKind(job.JobKind), job.MigrationSessionID, job.ScheduleLocked,
		normalizeContainerOrder(job.ContainerOrder), job.AutostartDelaysEnabled(), job.DefaultStopTimeout(),
		job.SnapshotResumeEnabled(),
		job.EffectiveVMShutdownTimeout(), job.EffectiveVMShutdownPolicy(), job.AutoUpdateContainersEnabled(),
		job.EffectiveAutoUpdateObserve(),
		job.DrillSchedule,
		job.ID,
	)
}

// ErrApprovedRestoreRunning protects the atomic approval-to-run handoff
// even when the Runner has not yet published live status.
var ErrApprovedRestoreRunning = errors.New("an approved Restore Run is in progress")

// DeleteJob deletes the Job and resolves its open Anomalies in one
// transaction. A Job that is already gone is not an error.
func (d *DB) DeleteJob(id int64) error {
	_, err := d.DeleteJobWithPBSPoints(id, nil)
	return err
}

// DeleteJobWithPBSPoints is DeleteJob. It returns the Restore Points without a
// storage path that went with the Job, also one that a run recorded just before.
// All points on Proxmox Backup Server are among them. It calls removing, if it
// is not nil, before anybody can see that this call deleted the Job, and not at
// all when the Job was already gone. removing must not use the database.
func (d *DB) DeleteJobWithPBSPoints(id int64, removing func()) (points []RestorePoint, err error) {
	err = d.deleteAndResolveAnomalies(func(tx *sql.Tx) (err error) {
		if points, err = queryPointsWithoutPath(context.Background(), tx, `rp.job_id = ?`, id); err != nil {
			return err
		}
		res, err := tx.Exec(`DELETE FROM jobs WHERE id = ? AND NOT EXISTS (
			SELECT 1 FROM job_runs r JOIN restore_request_approvals a ON a.run_id = r.id
			WHERE r.job_id = jobs.id AND r.status = 'running')`, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 && removing != nil {
			removing()
		}
		var refused bool
		err = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM jobs WHERE id = ?)`, id).Scan(&refused)
		if err == nil && refused {
			err = ErrApprovedRestoreRunning
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("delete job %d: %w", id, err)
	}
	return points, nil
}

// GetJobByName looks up a job by its unique name. Returns ErrNotFound if
// no matching job exists.
func (d *DB) GetJobByName(name string) (Job, error) {
	job, err := scanJob(d.QueryRow(selectJob+" WHERE name = ?", name))
	if err != nil {
		return job, err
	}
	secDests, err := listJobDestinations(context.Background(), d, job.ID)
	if err != nil {
		return job, err
	}
	if len(secDests) > 0 {
		job.SecondaryDestinations = secDests
	}
	return job, nil
}

// normalizeItemSettings turns a blank settings blob into "{}" so the stored
// value is always parseable JSON. The column declares DEFAULT '{}', but that
// only applies when the column is omitted — passing "" explicitly, as a caller
// that simply left settings unset does, stores an empty string and makes every
// later read log a malformed-JSON warning. Normalising here covers every
// writer rather than each caller having to remember.
// Literal JSON "null" is canonicalised too: it unmarshals successfully into a
// NIL map, and callers that then add a key to it panic (restoreStagedItem
// setting restore_destination is one). "{}" yields an empty but usable map.
func normalizeItemSettings(settings string) string {
	trimmed := strings.TrimSpace(settings)
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	return settings
}

func (d *DB) AddJobItem(item JobItem) (int64, error) {
	return insertJobItem(context.Background(), d, item)
}

func insertJobItem(ctx context.Context, q jobSQL, item JobItem) (int64, error) {
	res, err := q.ExecContext(ctx,
		"INSERT INTO job_items (job_id, item_type, item_name, item_id, settings, sort_order, missing_since) VALUES (?, ?, ?, ?, ?, ?, ?)",
		item.JobID, item.ItemType, item.ItemName, item.ItemID, normalizeItemSettings(item.Settings), item.SortOrder, item.MissingSince,
	)
	if err != nil {
		if strings.Contains(err.Error(), drillTargetClaimedMarker) {
			return 0, fmt.Errorf("%s: %w", item.ItemName, ErrContainerIsDrillTarget)
		}
		return 0, err
	}
	return res.LastInsertId()
}

// AppendJobItems atomically reads the current Job, its destination, and its
// existing items inside a single write transaction, invokes prepare to validate
// the target and return only the new items to append, and inserts those new
// items without modifying the jobs row or touching/deleting existing job_items
// rows. MissingSince on any newly inserted item is persisted atomically.
// prepare runs under the write lock and must not access the database pool.
func (d *DB) AppendJobItems(
	ctx context.Context,
	jobID int64,
	prepare func(state JobMutationState) ([]JobItem, error),
) (Job, int, int, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, 0, 0, fmt.Errorf("begin append job items: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := getJob(ctx, tx, jobID)
	if err != nil {
		return Job{}, 0, 0, fmt.Errorf("read current job: %w", err)
	}
	existing, err := getJobItems(ctx, tx, jobID)
	if err != nil {
		return Job{}, 0, 0, fmt.Errorf("read current job items: %w", err)
	}

	state := JobMutationState{
		Current: &current,
		Items:   existing,
	}
	if current.StorageDestID != 0 {
		dest, destErr := d.getStorageDestination(ctx, tx, current.StorageDestID)
		if destErr != nil && !errors.Is(destErr, ErrNotFound) {
			return Job{}, 0, 0, fmt.Errorf("read job destination: %w", destErr)
		}
		state.Destination, state.DestinationFound = dest, destErr == nil
	}

	var newItems []JobItem
	if prepare != nil {
		newItems, err = prepare(state)
		if err != nil {
			return Job{}, 0, 0, err
		}
	}

	for _, item := range newItems {
		item.JobID = jobID
		if _, err := insertJobItem(ctx, tx, item); err != nil {
			return Job{}, 0, 0, fmt.Errorf("insert appended job item: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Job{}, 0, 0, fmt.Errorf("commit append job items: %w", err)
	}
	return current, len(existing) + len(newItems), len(newItems), nil
}

func (d *DB) GetJobItems(jobID int64) ([]JobItem, error) {
	return d.GetJobItemsContext(context.Background(), jobID)
}

func (d *DB) GetJobItemsContext(ctx context.Context, jobID int64) ([]JobItem, error) {
	return getJobItems(ctx, d, jobID)
}

func getJobItems(ctx context.Context, q jobSQL, jobID int64) ([]JobItem, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, job_id, item_type, item_name, item_id, settings, sort_order, missing_since FROM job_items WHERE job_id = ? ORDER BY sort_order ASC", jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []JobItem
	for rows.Next() {
		var item JobItem
		if err := rows.Scan(&item.ID, &item.JobID, &item.ItemType, &item.ItemName, &item.ItemID, &item.Settings, &item.SortOrder, &item.MissingSince); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ListJobItems returns every persisted item in job/sort order for bulk UI
// hydration without one query per job.
func (d *DB) ListJobItems(ctx context.Context) ([]JobItem, error) {
	rows, err := d.QueryContext(ctx, "SELECT id, job_id, item_type, item_name, item_id, settings, sort_order, missing_since FROM job_items ORDER BY job_id, sort_order")
	if err != nil {
		return nil, fmt.Errorf("list job items: %w", err)
	}
	defer rows.Close()
	var items []JobItem
	for rows.Next() {
		var item JobItem
		if err := rows.Scan(&item.ID, &item.JobID, &item.ItemType, &item.ItemName, &item.ItemID, &item.Settings, &item.SortOrder, &item.MissingSince); err != nil {
			return nil, fmt.Errorf("scan job item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job items: %w", err)
	}
	return items, nil
}

// UpdateJobItemSettings replaces the settings JSON of one job item. Used by
// the DR path-remap endpoint; there is deliberately no full UpdateJobItem.
func (d *DB) UpdateJobItemSettings(id int64, settings string) error {
	res, err := d.Exec(`UPDATE job_items SET settings = ? WHERE id = ?`, normalizeItemSettings(settings), id)
	if err != nil {
		return fmt.Errorf("updating job item settings: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) DeleteJobItems(jobID int64) error {
	return deleteJobItems(context.Background(), d, jobID)
}

func deleteJobItems(ctx context.Context, q jobSQL, jobID int64) error {
	_, err := q.ExecContext(ctx, "DELETE FROM job_items WHERE job_id = ?", jobID)
	return err
}

// DeleteJobItem removes a single job item by its primary key. Used by the
// stale-item remediation endpoint; does not touch restore points (those
// reference the job, not the item, so existing backups stay restorable).
func (d *DB) DeleteJobItem(id int64) error {
	if _, err := d.Exec("DELETE FROM job_items WHERE id = ?", id); err != nil {
		return err
	}
	return pruneOrphanDBDumpSamples(context.Background(), d)
}

// DeleteJobItemsByIDs removes several job items by primary key in one
// statement. No-op for an empty slice.
func (d *DB) DeleteJobItemsByIDs(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	// aikido-ignore-next-line AIK_go_G202 -- placeholders are constant "?" tokens; the id values are bound via args and are never interpolated into the SQL string.
	q := "DELETE FROM job_items WHERE id IN (" + strings.Join(placeholders, ",") + ")"
	if _, err := d.Exec(q, args...); err != nil {
		return err
	}
	return pruneOrphanDBDumpSamples(context.Background(), d)
}

// MarkJobItemsMissing stamps missing_since=ts on the given items (only those
// not already marked, so the original detection time is preserved). No-op for
// an empty slice.
func (d *DB) MarkJobItemsMissing(ids []int64, ts string) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, ts)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	// aikido-ignore-next-line AIK_go_G202 -- placeholders are constant "?" tokens; ts and the id values are bound via args and are never interpolated into the SQL string.
	q := "UPDATE job_items SET missing_since = ? WHERE missing_since IS NULL AND id IN (" + strings.Join(placeholders, ",") + ")"
	_, err := d.Exec(q, args...)
	return err
}

// ClearJobItemsMissing resets missing_since to NULL on the given items (used
// when a previously-missing item reappears). No-op for an empty slice.
func (d *DB) ClearJobItemsMissing(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	// aikido-ignore-next-line AIK_go_G202 -- placeholders are constant "?" tokens; the id values are bound via args and are never interpolated into the SQL string.
	q := "UPDATE job_items SET missing_since = NULL WHERE id IN (" + strings.Join(placeholders, ",") + ")"
	_, err := d.Exec(q, args...)
	return err
}

// Job Runs

func (d *DB) CreateJobRun(run JobRun) (int64, error) {
	runType := run.RunType
	if runType == "" {
		runType = "backup"
	}
	res, err := d.Exec(
		`INSERT INTO job_runs (job_id, status, backup_type, run_type, items_total,
			retry_of_run_id, retry_attempt)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
		run.JobID, run.Status, run.BackupType, runType, run.ItemsTotal,
		run.RetryOfRunID, run.RetryAttempt,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// JobRunStatusImported is the status of a run that records a backup imported
// from storage. Every version of the importer has written it.
const JobRunStatusImported = "imported"

// CreateImportedJobRun creates a synthetic JobRun for a backup imported
// from storage, preserving the original backup timestamp on both
// started_at and completed_at so the History page reflects when the
// backup actually ran (not when it was imported). All counters
// (items_total/done/failed and size_bytes) are populated from the
// manifest in a single statement so the run never appears in-progress.
func (d *DB) CreateImportedJobRun(run JobRun, ts time.Time) (int64, error) {
	return insertImportedJobRun(context.Background(), d, run, ts)
}

func insertImportedJobRun(ctx context.Context, q jobSQL, run JobRun, ts time.Time) (int64, error) {
	runType := run.RunType
	if runType == "" {
		runType = "backup"
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	res, err := q.ExecContext(ctx,
		`INSERT INTO job_runs (job_id, status, backup_type, run_type, items_total,
			items_done, items_failed, size_bytes, started_at, completed_at,
			retry_of_run_id, retry_attempt)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.JobID, run.Status, run.BackupType, runType, run.ItemsTotal,
		run.ItemsDone, run.ItemsFailed, run.SizeBytes, ts.UTC(), ts.UTC(),
		run.RetryOfRunID, run.RetryAttempt,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CreateReplicatedRestorePoint records a restore point copied from a
// replication peer together with the finished run it belongs to, in one
// transaction: if either insert fails, neither row is kept, so a failed
// insert never leaves a run that looks like a completed backup. ts is when
// the peer took the backup; it becomes the run's start and end time and the
// restore point's creation time. A zero ts means now. rp.JobRunID is ignored,
// and the restore point takes its job from the run: a non-zero rp.JobID that
// names another job is an error. A non-zero destID is the storage destination
// the files were copied to: if the job no longer uses it, nothing is recorded
// and the error is ErrReplicatedJobMoved, since restore would look elsewhere.
func (d *DB) CreateReplicatedRestorePoint(run JobRun, rp RestorePoint, ts time.Time, destID int64) (runID, rpID int64, err error) {
	runType := run.RunType
	if runType == "" {
		runType = "backup"
	}
	if rp.JobID != 0 && rp.JobID != run.JobID {
		return 0, 0, fmt.Errorf("create replicated restore point: restore point job %d does not match run job %d", rp.JobID, run.JobID)
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	// The CURRENT_TIMESTAMP format, which SQLite's datetime() and julianday()
	// read, so durations, retention and "since" queries see these rows.
	at := ts.UTC().Format("2006-01-02 15:04:05")

	tx, err := d.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, 0, fmt.Errorf("create replicated restore point: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op

	if destID != 0 {
		var jobDest int64
		if err := tx.QueryRow(`SELECT COALESCE(storage_dest_id, 0) FROM jobs WHERE id = ?`, run.JobID).Scan(&jobDest); err != nil {
			return 0, 0, fmt.Errorf("create replicated restore point: read job %d destination: %w", run.JobID, err)
		}
		if jobDest != destID {
			return 0, 0, fmt.Errorf("%w: job %d now uses storage destination %d, but this backup was copied to %d", ErrReplicatedJobMoved, run.JobID, jobDest, destID)
		}
	}

	res, err := tx.Exec(
		`INSERT INTO job_runs (job_id, status, backup_type, run_type, log, items_total,
			items_done, items_failed, size_bytes, started_at, completed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.JobID, run.Status, run.BackupType, runType, run.Log, run.ItemsTotal,
		run.ItemsDone, run.ItemsFailed, run.SizeBytes, at, at,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("create replicated job run: %w", err)
	}
	if runID, err = res.LastInsertId(); err != nil {
		return 0, 0, fmt.Errorf("create replicated job run: last insert id: %w", err)
	}

	// job_id is read from the run just inserted, so the two rows always agree.
	rpDestID := rp.StorageDestID
	if rpDestID == 0 {
		rpDestID = destID
	}
	res, err = tx.Exec(
		`INSERT INTO restore_points (job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata,
			size_bytes, parent_restore_point_id, source_id, manifest_id, created_at)
			SELECT id, job_id, CASE WHEN ? > 0 THEN ? ELSE COALESCE((SELECT storage_dest_id FROM jobs WHERE id = job_runs.job_id), 0) END,
			       ?, ?, ?, ?, ?, ?, ?, ? FROM job_runs WHERE id = ?`,
		rpDestID, rpDestID,
		rp.BackupType, rp.StoragePath, rp.Metadata,
		rp.SizeBytes, rp.ParentRestorePointID, rp.SourceID, rp.ManifestID, at, runID,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("create replicated restore point: %w", err)
	}
	if rpID, err = res.LastInsertId(); err != nil {
		return 0, 0, fmt.Errorf("create replicated restore point: last insert id: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("create replicated restore point: commit: %w", err)
	}
	return runID, rpID, nil
}

// ErrReplicatedJobMoved refuses recording a replicated restore point on a job
// whose storage destination changed while its files were being copied.
var ErrReplicatedJobMoved = errors.New("the replicated job moved to another storage destination during the copy, so this backup was not recorded")

func (d *DB) UpdateJobRun(run JobRun) error {
	_, err := d.Exec(
		`UPDATE job_runs SET status=?, completed_at=CURRENT_TIMESTAMP, log=?,
		items_done=?, items_failed=?, size_bytes=?, retry_next_at=? WHERE id=?`,
		run.Status, run.Log, run.ItemsDone, run.ItemsFailed, run.SizeBytes,
		run.RetryNextAt, run.ID,
	)
	return err
}

// UpdateJobRunProgress updates in-flight progress counters without
// setting completed_at. This is called after each item finishes so the
// UI can show real-time progress.
func (d *DB) UpdateJobRunProgress(runID int64, done, failed int, sizeBytes int64) error {
	_, err := d.Exec(
		`UPDATE job_runs SET items_done=?, items_failed=?, size_bytes=? WHERE id=?`,
		done, failed, sizeBytes, runID,
	)
	return err
}

// CleanupStaleRuns marks any "running" job runs as "failed". This handles
// runs that were interrupted by a daemon restart or crash.
func (d *DB) CleanupStaleRuns() (int64, error) {
	return d.cleanupStaleRuns(context.Background())
}

// CountRunningBackupsOnDestination returns how many backup runs are currently
// active (status 'running', run_type 'backup') for jobs that target the given
// storage destination. Restores and other non-backup run types are excluded so
// the count reflects genuine backup write load. Used to avoid starting a heavy
// deep verify against a destination a backup is already saturating (#290): the
// two share the same disk/network and running them together turns a slow backup
// into an apparent freeze.
func (d *DB) CountRunningBackupsOnDestination(storageDestID int64) (int, error) {
	var count int
	err := d.QueryRow(
		`SELECT COUNT(*) FROM job_runs r
		 JOIN jobs j ON j.id = r.job_id
		 WHERE r.status = 'running'
		   AND COALESCE(r.run_type, 'backup') = 'backup'
		   AND (j.storage_dest_id = ?
		        OR EXISTS (SELECT 1 FROM job_destinations jd WHERE jd.job_id = j.id AND jd.storage_dest_id = ?))`,
		storageDestID, storageDestID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting running backups on destination %d: %w", storageDestID, err)
	}
	return count, nil
}

// DeleteOldFailedRuns removes failed/error job runs older than keepDays.
func (d *DB) DeleteOldFailedRuns(keepDays int) (int64, error) {
	res, err := d.Exec(
		`DELETE FROM job_runs WHERE status IN ('failed', 'error')
		AND completed_at IS NOT NULL
		AND completed_at < datetime('now', '-' || ? || ' days')
		AND id NOT IN (SELECT run_id FROM restore_request_approvals)`,
		keepDays,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PurgeEligibleRuns removes finished job runs older than keepDays that no
// longer have any restore point — i.e. run history whose backups were already
// trimmed by the job's own retention. Runs that still back a restore point
// (recoverable backups) are never touched here. keepDays <= 0 is a no-op.
func (d *DB) PurgeEligibleRuns(keepDays int) (int64, error) {
	if keepDays <= 0 {
		return 0, nil
	}
	res, err := d.Exec(
		`DELETE FROM job_runs
		 WHERE status != 'running'
		   AND completed_at IS NOT NULL
		   AND completed_at < datetime('now', '-' || ? || ' days')
		   AND id NOT IN (SELECT DISTINCT job_run_id FROM restore_points)
		   AND id NOT IN (SELECT run_id FROM restore_request_approvals)`,
		keepDays,
	)
	if err != nil {
		return 0, fmt.Errorf("purging eligible runs: %w", err)
	}
	return res.RowsAffected()
}

// ListRecentRuns returns the most recent job runs across all jobs, newest first.
func (d *DB) ListRecentRuns(limit int) ([]JobRun, error) {
	rows, err := d.Query(
		`SELECT id, job_id, status, backup_type, COALESCE(run_type, 'backup'), started_at, completed_at, log,
		items_total, items_done, items_failed, size_bytes,
		CASE WHEN completed_at IS NOT NULL THEN CAST((julianday(completed_at) - julianday(started_at)) * 86400 AS INTEGER) ELSE NULL END,
		retry_of_run_id, COALESCE(retry_attempt, 0), retry_next_at, stalled_at, COALESCE(stall_reason, ''),
		acknowledged_at, acknowledged_by, acknowledge_reason, stop_requested_at, stopped_by
		FROM job_runs ORDER BY started_at DESC, id DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []JobRun
	for rows.Next() {
		var run JobRun
		if err := rows.Scan(&run.ID, &run.JobID, &run.Status, &run.BackupType,
			&run.RunType, &run.StartedAt, &run.CompletedAt, &run.Log, &run.ItemsTotal,
			&run.ItemsDone, &run.ItemsFailed, &run.SizeBytes, &run.DurationSeconds,
			&run.RetryOfRunID, &run.RetryAttempt, &run.RetryNextAt,
			&run.StalledAt, &run.StallReason,
			&run.AcknowledgedAt, &run.AcknowledgedBy, &run.AcknowledgeReason, &run.StopRequestedAt, &run.StoppedBy); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if err := d.attachRunDestinations(context.Background(), runs); err != nil {
		return nil, err
	}
	return runs, nil
}

// ListJobRuns returns the newest runs for every job in one globally sorted
// result. The per-job bound preserves the History page's existing retention
// window without issuing one query per job.
func (d *DB) ListJobRuns(ctx context.Context, limitPerJob int) ([]JobRun, error) {
	rows, err := d.QueryContext(ctx,
		`WITH ranked AS (
			SELECT id, job_id, status, backup_type, COALESCE(run_type, 'backup') AS run_type,
				started_at, completed_at, log, items_total, items_done, items_failed, size_bytes,
				CASE WHEN completed_at IS NOT NULL THEN CAST((julianday(completed_at) - julianday(started_at)) * 86400 AS INTEGER) ELSE NULL END AS duration_seconds,
				retry_of_run_id, COALESCE(retry_attempt, 0) AS retry_attempt, retry_next_at,
				stalled_at, COALESCE(stall_reason, '') AS stall_reason,
				acknowledged_at, acknowledged_by, acknowledge_reason, stop_requested_at, stopped_by,
				ROW_NUMBER() OVER (PARTITION BY job_id ORDER BY started_at DESC, id DESC) AS row_num
			FROM job_runs
		)
		SELECT id, job_id, status, backup_type, run_type, started_at, completed_at, log,
			items_total, items_done, items_failed, size_bytes, duration_seconds,
			retry_of_run_id, retry_attempt, retry_next_at, stalled_at, stall_reason,
			acknowledged_at, acknowledged_by, acknowledge_reason, stop_requested_at, stopped_by
		FROM ranked WHERE row_num <= ? ORDER BY started_at DESC, id DESC`, limitPerJob,
	)
	if err != nil {
		return nil, fmt.Errorf("list job runs: %w", err)
	}
	defer rows.Close()
	var runs []JobRun
	for rows.Next() {
		var run JobRun
		if err := rows.Scan(&run.ID, &run.JobID, &run.Status, &run.BackupType,
			&run.RunType, &run.StartedAt, &run.CompletedAt, &run.Log, &run.ItemsTotal,
			&run.ItemsDone, &run.ItemsFailed, &run.SizeBytes, &run.DurationSeconds,
			&run.RetryOfRunID, &run.RetryAttempt, &run.RetryNextAt,
			&run.StalledAt, &run.StallReason,
			&run.AcknowledgedAt, &run.AcknowledgedBy, &run.AcknowledgeReason, &run.StopRequestedAt, &run.StoppedBy); err != nil {
			return nil, fmt.Errorf("scan job run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job runs: %w", err)
	}
	_ = rows.Close()
	if err := d.attachRunDestinations(ctx, runs); err != nil {
		return nil, err
	}
	return runs, nil
}

// GetJobRun returns a single job run row by primary key.
// Returns ErrNotFound when no row matches.
func (d *DB) GetJobRun(id int64) (JobRun, error) {
	var run JobRun
	err := d.QueryRow(
		`SELECT id, job_id, status, backup_type, COALESCE(run_type, 'backup'), started_at, completed_at, log,
		items_total, items_done, items_failed, size_bytes,
		CASE WHEN completed_at IS NOT NULL THEN CAST((julianday(completed_at) - julianday(started_at)) * 86400 AS INTEGER) ELSE NULL END,
		retry_of_run_id, COALESCE(retry_attempt, 0), retry_next_at, stalled_at, COALESCE(stall_reason, ''),
		acknowledged_at, acknowledged_by, acknowledge_reason, stop_requested_at, stopped_by
		FROM job_runs WHERE id = ?`, id,
	).Scan(&run.ID, &run.JobID, &run.Status, &run.BackupType,
		&run.RunType, &run.StartedAt, &run.CompletedAt, &run.Log, &run.ItemsTotal,
		&run.ItemsDone, &run.ItemsFailed, &run.SizeBytes, &run.DurationSeconds,
		&run.RetryOfRunID, &run.RetryAttempt, &run.RetryNextAt,
		&run.StalledAt, &run.StallReason,
		&run.AcknowledgedAt, &run.AcknowledgedBy, &run.AcknowledgeReason, &run.StopRequestedAt, &run.StoppedBy)
	if err == sql.ErrNoRows {
		return run, ErrNotFound
	}
	if err != nil {
		return run, err
	}
	dests, dErr := d.ListJobRunDestinations(run.ID)
	if dErr != nil {
		return run, dErr
	}
	if len(dests) > 0 {
		run.Destinations = dests
	}
	return run, nil
}

// AcknowledgeJobRuns records review metadata for terminal problem runs.
func (d *DB) AcknowledgeJobRuns(ctx context.Context, ids []int64, actor, reason string) (acknowledged, skipped int, err error) {
	if len(ids) == 0 {
		return 0, 0, nil
	}
	seen := make(map[int64]struct{}, len(ids))
	args := make([]any, 0, len(ids)+3)
	args = append(args, time.Now().UTC(), actor, reason)
	for _, id := range ids {
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		args = append(args, id)
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin run acknowledgement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Only placeholders are generated. All request values are bound.
	placeholders := strings.Repeat("?,", len(seen)-1) + "?"
	result, err := tx.ExecContext(ctx, `UPDATE job_runs
		SET acknowledged_at = ?, acknowledged_by = ?, acknowledge_reason = ?
		WHERE acknowledged_at IS NULL AND status IN ('failed', 'error', 'cancelled', 'skipped', 'partial')
		AND id IN (`+placeholders+`)`, args...) // #nosec G202 -- only placeholders are concatenated
	if err != nil {
		return 0, 0, fmt.Errorf("acknowledge job runs: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("count acknowledged job runs: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit run acknowledgement: %w", err)
	}
	return int(count), len(seen) - int(count), nil
}

// PurgeJobRuns deletes run history except the runs linked to Restore Requests.
func (d *DB) PurgeJobRuns() (int64, error) {
	res, err := d.Exec("DELETE FROM job_runs WHERE id NOT IN (SELECT run_id FROM restore_request_approvals)")
	if err != nil {
		return 0, fmt.Errorf("purging job runs: %w", err)
	}
	return res.RowsAffected()
}

func (d *DB) GetJobRuns(jobID int64, limit int) ([]JobRun, error) {
	rows, err := d.Query(
		`SELECT id, job_id, status, backup_type, COALESCE(run_type, 'backup'), started_at, completed_at, log,
		items_total, items_done, items_failed, size_bytes,
		CASE WHEN completed_at IS NOT NULL THEN CAST((julianday(completed_at) - julianday(started_at)) * 86400 AS INTEGER) ELSE NULL END,
		retry_of_run_id, COALESCE(retry_attempt, 0), retry_next_at, stalled_at, COALESCE(stall_reason, ''),
		acknowledged_at, acknowledged_by, acknowledge_reason, stop_requested_at, stopped_by
		FROM job_runs WHERE job_id = ? ORDER BY started_at DESC, id DESC LIMIT ?`, jobID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []JobRun
	for rows.Next() {
		var run JobRun
		if err := rows.Scan(&run.ID, &run.JobID, &run.Status, &run.BackupType,
			&run.RunType, &run.StartedAt, &run.CompletedAt, &run.Log, &run.ItemsTotal,
			&run.ItemsDone, &run.ItemsFailed, &run.SizeBytes, &run.DurationSeconds,
			&run.RetryOfRunID, &run.RetryAttempt, &run.RetryNextAt,
			&run.StalledAt, &run.StallReason,
			&run.AcknowledgedAt, &run.AcknowledgedBy, &run.AcknowledgeReason, &run.StopRequestedAt, &run.StoppedBy); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if err := d.attachRunDestinations(context.Background(), runs); err != nil {
		return nil, err
	}
	return runs, nil
}

// GetJobRunsSince returns a job's runs started at or after `since`, with only
// the lightweight fields callers like the history trend need (id, status,
// run_type, started_at, completed_at, size_bytes) — notably NOT the inline log payload.
// The time filter is applied in SQL via datetime() normalisation so it is
// correct regardless of how each row's timestamp was stored, and bounding by
// `since` avoids loading the full run history into memory.
func (d *DB) GetJobRunsSince(jobID int64, since time.Time) ([]JobRun, error) {
	rows, err := d.Query(
		`SELECT id, job_id, status, COALESCE(NULLIF(run_type, ''), 'backup'), started_at, completed_at, size_bytes
		FROM job_runs
		WHERE job_id = ? AND datetime(started_at) >= datetime(?)
		ORDER BY started_at DESC`,
		jobID, since.UTC().Format("2006-01-02 15:04:05"),
	)
	if err != nil {
		return nil, fmt.Errorf("querying job runs since %s: %w", since.UTC().Format("2006-01-02"), err)
	}
	defer rows.Close()
	var runs []JobRun
	for rows.Next() {
		var run JobRun
		if err := rows.Scan(&run.ID, &run.JobID, &run.Status, &run.RunType, &run.StartedAt, &run.CompletedAt, &run.SizeBytes); err != nil {
			return nil, fmt.Errorf("scanning job run for job %d: %w", jobID, err)
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// GetLastSuccessfulBackupAt returns when the job's newest successful backup
// finished, or nil if it has none. It reads the whole history, so a long run of
// skipped or failed runs can't hide the answer.
func (d *DB) GetLastSuccessfulBackupAt(jobID int64) (*time.Time, error) {
	var completedAt *time.Time
	err := d.QueryRow(
		`SELECT completed_at FROM job_runs
		WHERE job_id = ? AND status IN ('success', 'completed') AND COALESCE(NULLIF(run_type, ''), 'backup') = 'backup'
			AND completed_at IS NOT NULL
		ORDER BY julianday(completed_at) DESC LIMIT 1`, jobID,
	).Scan(&completedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("querying last successful backup for job %d: %w", jobID, err)
	}
	return completedAt, nil
}

// Restore Points

const selectRestorePoint = selectRestorePointID + `rp.metadata` + selectRestorePointRest

const selectRestorePointID = `SELECT rp.id, rp.job_run_id, rp.job_id, rp.backup_type, rp.storage_path, `

const selectRestorePointRest = `, rp.size_bytes,
			COALESCE(rp.parent_restore_point_id, 0), COALESCE(rp.source_id, 0), rp.manifest_id,
			COALESCE(rp.legacy_source, ''), COALESCE(rp.legacy_set_id, 0), COALESCE(rp.legacy_available, 1),
			rp.unavailable_reason, rp.pbs_seen_on,
			COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0),
			COALESCE(sd.name, ''),
			rp.created_at
		FROM restore_points rp
		LEFT JOIN jobs j ON j.id = rp.job_id
		LEFT JOIN storage_destinations sd ON sd.id = COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id)`

func scanRestorePoint(row interface{ Scan(...any) error }) (RestorePoint, error) {
	var rp RestorePoint
	err := row.Scan(&rp.ID, &rp.JobRunID, &rp.JobID, &rp.BackupType,
		&rp.StoragePath, &rp.Metadata, &rp.SizeBytes,
		&rp.ParentRestorePointID, &rp.SourceID, &rp.ManifestID,
		&rp.LegacySource, &rp.LegacySetID, &rp.LegacyAvailable,
		&rp.UnavailableReason, &rp.PBSSeenOn,
		&rp.StorageDestID, &rp.StorageDestName,
		&rp.CreatedAt)
	return rp, err
}

func (d *DB) CreateRestorePoint(rp RestorePoint) (int64, error) {
	return insertRestorePoint(context.Background(), d, rp)
}

func insertRestorePoint(ctx context.Context, q jobSQL, rp RestorePoint) (int64, error) {
	legacyAvailable := true
	if rp.LegacySource != "" || rp.LegacySetID != 0 {
		legacyAvailable = rp.LegacyAvailable
	}
	res, err := q.ExecContext(ctx,
		`INSERT INTO restore_points (job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata, size_bytes, parent_restore_point_id, source_id, legacy_source, legacy_set_id, legacy_available)
		VALUES (?, ?, CASE WHEN ? > 0 THEN ? ELSE COALESCE((SELECT storage_dest_id FROM jobs WHERE id = ?), 0) END, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rp.JobRunID, rp.JobID, rp.StorageDestID, rp.StorageDestID, rp.JobID, rp.BackupType, rp.StoragePath, rp.Metadata, rp.SizeBytes, rp.ParentRestorePointID, rp.SourceID, rp.LegacySource, rp.LegacySetID, legacyAvailable,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) ListRestorePoints(jobID int64) ([]RestorePoint, error) {
	return d.ListRestorePointsContext(context.Background(), jobID)
}

func (d *DB) ListRestorePointsContext(ctx context.Context, jobID int64) ([]RestorePoint, error) {
	return d.ListRestorePointsPage(ctx, jobID, 0)
}

// restorePointRunOrder lists a Job's Restore Points one Backup Run at a time,
// newest run first, keyed by the run's newest point (#909). A fan-out run
// stamps each Destination's point at a slightly different time, so within a
// run the Primary Destination's point leads, then Secondary points newest
// first. A run with one point keys on that point's own created_at, so
// single-destination, Imported History and Replicated Jobs keep plain
// newest-first order.
const restorePointRunOrder = ` ORDER BY MAX(rp.created_at) OVER (PARTITION BY rp.job_run_id) DESC,
	rp.job_run_id DESC,
	CASE WHEN COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) = COALESCE(j.storage_dest_id, 0) THEN 0 ELSE 1 END ASC,
	rp.created_at DESC,
	rp.id DESC`

// ListRestorePointsPage returns the newest Restore Points for a Job, grouped by
// Backup Run with the Job's Primary Destination leading each run.
func (d *DB) ListRestorePointsPage(ctx context.Context, jobID int64, limit int) ([]RestorePoint, error) {
	query := selectRestorePoint + ` WHERE rp.job_id = ?` + restorePointRunOrder
	args := []any{jobID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := d.QueryContext(ctx, query, args...)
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

// ListRestorePointsForRetention returns what retention evaluation needs of a
// Job's Restore Points, in no particular order: identity, time, parent,
// Destination, import fields and availability. The other fields are empty. Metadata
// can be large, and a sweep usually deletes nothing. So only a point without files,
// which is on a PBS Destination, has it: ImportedFromPBS needs it.
func (d *DB) ListRestorePointsForRetention(ctx context.Context, jobID int64) ([]RestorePoint, error) {
	rows, err := d.QueryContext(ctx, `SELECT rp.id, rp.job_id, COALESCE(rp.parent_restore_point_id, 0),
			COALESCE(rp.legacy_source, ''), COALESCE(rp.legacy_set_id, 0), rp.unavailable_reason,
			COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0), rp.created_at,
			CASE WHEN rp.storage_path = '' THEN `+pbsFacts+` ELSE '' END
		FROM restore_points rp
		LEFT JOIN jobs j ON j.id = rp.job_id
		WHERE rp.job_id = ?`, jobID)
	if err != nil {
		return nil, fmt.Errorf("list restore points of job %d for retention: %w", jobID, err)
	}
	defer rows.Close()
	var rps []RestorePoint
	for rows.Next() {
		var rp RestorePoint
		if err := rows.Scan(&rp.ID, &rp.JobID, &rp.ParentRestorePointID, &rp.LegacySource, &rp.LegacySetID, &rp.UnavailableReason, &rp.StorageDestID, &rp.CreatedAt, &rp.Metadata); err != nil {
			return nil, fmt.Errorf("list restore points of job %d for retention: %w", jobID, err)
		}
		rps = append(rps, rp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list restore points of job %d for retention: %w", jobID, err)
	}
	return rps, nil
}

func (d *DB) DeleteRestorePoint(id int64) error {
	_, err := d.Exec("DELETE FROM restore_points WHERE id = ?", id)
	return err
}

// SetRestorePointParent updates the parent_restore_point_id column for an
// existing restore point (used when reconnecting out-of-order imported chains).
func (d *DB) SetRestorePointParent(id, parentID int64) error {
	_, err := d.Exec("UPDATE restore_points SET parent_restore_point_id = ? WHERE id = ?", parentID, id)
	return err
}

func (d *DB) DeleteOldRestorePoints(jobID int64, keepCount int) error {
	_, err := d.Exec(
		`DELETE FROM restore_points WHERE job_id = ? AND id NOT IN
		(SELECT id FROM restore_points WHERE job_id = ? ORDER BY created_at DESC LIMIT ?)`,
		jobID, jobID, keepCount,
	)
	return err
}

// GetOldRestorePoints returns restore points that exceed the keep count
// (i.e., the ones that would be deleted by retention). Returns them
// sorted oldest first.
func (d *DB) GetOldRestorePoints(jobID int64, keepCount int) ([]RestorePoint, error) {
	rows, err := d.Query(
		selectRestorePoint+` WHERE rp.job_id = ? AND rp.id NOT IN
		(SELECT id FROM restore_points WHERE job_id = ? ORDER BY created_at DESC LIMIT ?)
		ORDER BY rp.created_at ASC`,
		jobID, jobID, keepCount,
	)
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

// GetExpiredRestorePoints returns restore points older than the specified
// number of days, sorted oldest first.
func (d *DB) GetExpiredRestorePoints(jobID int64, olderThanDays int) ([]RestorePoint, error) {
	rows, err := d.Query(
		selectRestorePoint+` WHERE rp.job_id = ? AND rp.created_at < datetime('now', '-' || ? || ' days')
		ORDER BY rp.created_at ASC`,
		jobID, olderThanDays,
	)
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

// DeleteExpiredRestorePoints removes restore points older than the specified
// number of days.
func (d *DB) DeleteExpiredRestorePoints(jobID int64, olderThanDays int) error {
	_, err := d.Exec(
		"DELETE FROM restore_points WHERE job_id = ? AND created_at < datetime('now', '-' || ? || ' days')",
		jobID, olderThanDays,
	)
	return err
}

// GetRestorePoint returns a single restore point by ID.
func (d *DB) GetRestorePoint(id int64) (RestorePoint, error) {
	return d.GetRestorePointContext(context.Background(), id)
}

func (d *DB) GetRestorePointContext(ctx context.Context, id int64) (RestorePoint, error) {
	rp, err := scanRestorePoint(d.QueryRowContext(ctx, selectRestorePoint+` WHERE rp.id = ?`, id))
	if err == sql.ErrNoRows {
		return rp, ErrNotFound
	}
	return rp, err
}

// GetLastRestorePointByType returns the most recent restore point of the given
// backup type for a job: the newest run's Primary point when that run has one
// of this type. Returns sql.ErrNoRows if none exist.
func (d *DB) GetLastRestorePointByType(jobID int64, backupType string) (RestorePoint, error) {
	return scanRestorePoint(d.QueryRow(
		selectRestorePoint+` WHERE rp.job_id = ? AND rp.backup_type = ?`+restorePointRunOrder+` LIMIT 1`, jobID, backupType,
	))
}

// GetLastRestorePoint returns the most recent restore point for a job,
// regardless of type: the newest Backup Run's Primary point, even when a
// Secondary point of that run was stamped later. Returns sql.ErrNoRows if none
// exist.
func (d *DB) GetLastRestorePoint(jobID int64) (RestorePoint, error) {
	return scanRestorePoint(d.QueryRow(
		selectRestorePoint+` WHERE rp.job_id = ?`+restorePointRunOrder+` LIMIT 1`, jobID,
	))
}

// GetLastAvailableRestorePoint is GetLastRestorePoint without the points whose
// backup was not found.
func (d *DB) GetLastAvailableRestorePoint(ctx context.Context, jobID int64) (RestorePoint, error) {
	return scanRestorePoint(d.QueryRowContext(ctx,
		selectRestorePoint+` WHERE rp.job_id = ? AND rp.unavailable_reason = ''`+restorePointRunOrder+` LIMIT 1`, jobID,
	))
}

// SetRestorePointManifestID stores the manifest blob ID for a restore
// point. Used by the dedup engine to associate a restore point with its
// manifest (which lists the chunks comprising the backup).
func (d *DB) SetRestorePointManifestID(restorePointID int64, manifestID []byte) error {
	_, err := d.Exec(`UPDATE restore_points SET manifest_id = ? WHERE id = ?`, manifestID, restorePointID)
	return err
}

// DueRetry describes a job_run row that is eligible to be retried.
type DueRetry struct {
	OriginalRunID int64
	JobID         int64
	AttemptSoFar  int // the retry_attempt value of the original run
}

// ClaimDueRetries atomically grabs all job_runs whose retry_next_at has
// expired, clearing their retry_next_at so they cannot be claimed twice.
// Returns descriptors the scheduler can dispatch.
//
// The status list mirrors every outcome for which the runner schedules a
// retry (scheduleRetryIfDue call sites): 'failed' (end-of-pipeline
// failures and panics), 'skipped' (pre-flight check failures — transient
// DNS/mount blips), and 'cancelled' (stall-watchdog cancellations; user
// cancels never get a retry_next_at). Matching only 'failed' left skipped
// and cancelled rows with a due retry_next_at unclaimed forever (#167).
//
// Implementation: SELECT candidates, then UPDATE each one with a WHERE
// clause that requires retry_next_at to still be non-null. Only the
// caller that wins the race gets RowsAffected = 1.
func (d *DB) ClaimDueRetries() ([]DueRetry, error) {
	rows, err := d.Query(`
		SELECT id, job_id, COALESCE(retry_attempt, 0)
		  FROM job_runs
		 WHERE status IN ('failed', 'skipped', 'cancelled')
		   AND retry_next_at IS NOT NULL
		   AND retry_next_at <= CURRENT_TIMESTAMP
	`)
	if err != nil {
		return nil, fmt.Errorf("listing due retries: %w", err)
	}
	var candidates []DueRetry
	for rows.Next() {
		var dr DueRetry
		if err := rows.Scan(&dr.OriginalRunID, &dr.JobID, &dr.AttemptSoFar); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, dr)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	claimed := make([]DueRetry, 0, len(candidates))
	for _, c := range candidates {
		res, err := d.Exec(
			`UPDATE job_runs SET retry_next_at = NULL
			  WHERE id = ? AND retry_next_at IS NOT NULL`,
			c.OriginalRunID,
		)
		if err != nil {
			log.Printf("retry watcher: claim run %d: %v", c.OriginalRunID, err)
			continue
		}
		n, _ := res.RowsAffected()
		if n == 1 {
			claimed = append(claimed, c)
		}
	}
	return claimed, nil
}

// MarkJobRunStalled records that a run has stopped making progress. It
// deliberately does NOT change status: the run has not finished, and when the
// handler is wedged in a call that ignores cancellation it may never finish.
// Status alone therefore cannot distinguish a healthy long backup from a stuck
// one — that is exactly the ambiguity reported in #265 — so the stall is
// recorded alongside it instead. Only the first stall on a run is recorded, so
// the timestamp marks when progress actually stopped rather than the latest
// time anyone noticed.
func (d *DB) MarkJobRunStalled(runID int64, reason string) error {
	_, err := d.Exec(
		`UPDATE job_runs SET stalled_at = ?, stall_reason = ?
		  WHERE id = ? AND stalled_at IS NULL`,
		time.Now().UTC(), reason, runID,
	)
	if err != nil {
		return fmt.Errorf("marking run %d stalled: %w", runID, err)
	}
	return nil
}

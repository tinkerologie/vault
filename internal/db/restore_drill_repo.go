package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/tinkerologie/vault/internal/format"
)

// Restore Drill run statuses (#793, ADR 0016). A run is "running" until the
// drill service finishes it; every other value is terminal.
const (
	DrillStatusRunning   = "running"
	DrillStatusPassed    = "passed"
	DrillStatusPartial   = "partial"
	DrillStatusFailed    = "failed"
	DrillStatusSkipped   = "skipped"
	DrillStatusCancelled = "cancelled"
)

// Restore Drill item statuses. DrillItemSkippedImageMissing is reserved for
// the Docker drill kinds (#794): the pinned image and its tag are both absent,
// which is a warning, never a failed backup.
const (
	DrillItemPassed              = "passed"
	DrillItemFailed              = "failed"
	DrillItemSkipped             = "skipped"
	DrillItemSkippedImageMissing = "skipped_image_missing"
	DrillItemCancelled           = "cancelled"
	// DrillItemIncomplete: the databases checked passed, but not every
	// database the backup recorded could be checked (a per-item bound). It
	// is never a pass.
	DrillItemIncomplete = "incomplete"
)

// Restore Drill triggers.
const (
	DrillTriggerManual    = "manual"
	DrillTriggerScheduled = "scheduled"
)

// RestoreDrillRetention is how long drill history is kept. The latest passed
// and the latest failed record of each Backup Item are kept past it.
const RestoreDrillRetention = 90 * 24 * time.Hour

// Bounds on stored text, so a noisy probe cannot grow the database.
const (
	maxDrillSummaryBytes = 4096
	maxDrillDetailBytes  = 4096
)

// RestoreDrillRun is one Restore Drill of one Restore Point.
type RestoreDrillRun struct {
	ID    int64 `json:"id"`
	JobID int64 `json:"job_id"`
	// RestorePointID is nil once backup retention removed the point; its
	// timestamp stays in RestorePointCreatedAt.
	RestorePointID        *int64             `json:"restore_point_id"`
	RestorePointCreatedAt *time.Time         `json:"restore_point_created_at"`
	Trigger               string             `json:"trigger"`
	Status                string             `json:"status"`
	StartedAt             time.Time          `json:"started_at"`
	CompletedAt           *time.Time         `json:"completed_at"`
	DurationMS            int64              `json:"duration_ms"`
	Summary               string             `json:"summary"`
	ItemsTotal            int                `json:"items_total"`
	ItemsPassed           int                `json:"items_passed"`
	ItemsFailed           int                `json:"items_failed"`
	ItemsSkipped          int                `json:"items_skipped"`
	Items                 []RestoreDrillItem `json:"items,omitempty"`
}

// RestoreDrillItem is the outcome of one drill kind on one Backup Item.
type RestoreDrillItem struct {
	ID              int64  `json:"id"`
	DrillRunID      int64  `json:"drill_run_id"`
	ItemName        string `json:"item_name"`
	DBEngine        string `json:"db_engine"`
	Status          string `json:"status"`
	ImageRef        string `json:"image_ref"`
	UsedTagFallback bool   `json:"used_tag_fallback"`
	// CustomImage: the drill ran the operator's drill image for the item
	// (#855) instead of the one the backup recorded.
	CustomImage  bool   `json:"custom_image"`
	OOMKilled    bool   `json:"oom_killed"`
	DurationMS   int64  `json:"duration_ms"`
	ProbeDetail  string `json:"probe_detail"`
	ErrorSummary string `json:"error_summary"`
	// DesignatedContainer names the Drill Target the dump was replayed into
	// (#856); empty for a throwaway Drill Container.
	DesignatedContainer string `json:"designated_container"`
	// TargetChanged: the drill emptied the Drill Target's data.
	TargetChanged bool `json:"target_changed"`
	// TargetCleanupFailed: the drill did not put the Drill Target back (its
	// networks or run state). The item is failed and says so; this keeps the
	// alert when the whole drill was cancelled or timed out.
	TargetCleanupFailed bool `json:"-"`
}

// RestoreDrillCounts are a finished run's rolled-up item counts.
type RestoreDrillCounts struct {
	Total, Passed, Failed, Skipped int
}

// CreateRestoreDrillRun inserts a running drill and returns its ID.
func (d *DB) CreateRestoreDrillRun(ctx context.Context, run RestoreDrillRun) (int64, error) {
	if run.JobID <= 0 {
		return 0, errors.New("create restore drill run: job id is required")
	}
	trigger := run.Trigger
	if trigger == "" {
		trigger = DrillTriggerManual
	}
	started := run.StartedAt
	if started.IsZero() {
		started = time.Now()
	}
	var rpCreated any
	if run.RestorePointCreatedAt != nil {
		rpCreated = run.RestorePointCreatedAt.UTC()
	}
	res, err := d.ExecContext(ctx,
		`INSERT INTO restore_drill_runs (job_id, restore_point_id, restore_point_created_at, trigger, status, started_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		run.JobID, run.RestorePointID, rpCreated, trigger, DrillStatusRunning, started.UTC())
	if err != nil {
		return 0, fmt.Errorf("create restore drill run for job %d: %w", run.JobID, err)
	}
	return res.LastInsertId()
}

// AddRestoreDrillItem records one item outcome of a drill.
func (d *DB) AddRestoreDrillItem(ctx context.Context, item RestoreDrillItem) (int64, error) {
	if item.DrillRunID <= 0 || item.ItemName == "" || item.Status == "" {
		return 0, errors.New("add restore drill item: run id, item name and status are required")
	}
	res, err := d.ExecContext(ctx,
		`INSERT INTO restore_drill_items (drill_run_id, item_name, db_engine, status, image_ref, used_tag_fallback,
		 custom_image, designated_container, target_changed, target_cleanup_failed, oom_killed, duration_ms, probe_detail, error_summary) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.DrillRunID, item.ItemName, item.DBEngine, item.Status, item.ImageRef, item.UsedTagFallback, item.CustomImage, item.DesignatedContainer, item.TargetChanged, item.TargetCleanupFailed,
		item.OOMKilled, item.DurationMS, format.Truncate(item.ProbeDetail, maxDrillDetailBytes, ""),
		format.Truncate(item.ErrorSummary, maxDrillDetailBytes, ""))
	if err != nil {
		return 0, fmt.Errorf("add restore drill item %q to run %d: %w", item.ItemName, item.DrillRunID, err)
	}
	return res.LastInsertId()
}

// FinishRestoreDrillRun records a drill's terminal status. Only a running
// drill is finished, so a drill marked cancelled by a restart is never
// overwritten by a late writer.
func (d *DB) FinishRestoreDrillRun(ctx context.Context, id int64, status, summary string, counts RestoreDrillCounts, completed time.Time, duration time.Duration) error {
	if status == DrillStatusRunning || status == "" {
		return fmt.Errorf("finish restore drill run %d: %q is not a terminal status", id, status)
	}
	_, err := d.ExecContext(ctx,
		`UPDATE restore_drill_runs SET status=?, summary=?, items_total=?, items_passed=?, items_failed=?, items_skipped=?,
		 completed_at=?, duration_ms=? WHERE id=? AND status=?`,
		status, format.Truncate(summary, maxDrillSummaryBytes, ""), counts.Total, counts.Passed, counts.Failed, counts.Skipped,
		completed.UTC(), duration.Milliseconds(), id, DrillStatusRunning)
	if err != nil {
		return fmt.Errorf("finish restore drill run %d: %w", id, err)
	}
	return nil
}

const drillRunColumns = `id, job_id, restore_point_id, restore_point_created_at, trigger, status, started_at, completed_at,
	duration_ms, summary, items_total, items_passed, items_failed, items_skipped`

func scanDrillRun(s interface{ Scan(...any) error }) (RestoreDrillRun, error) {
	var (
		r         RestoreDrillRun
		rpID      sql.NullInt64
		rpCreated sql.NullTime
		completed sql.NullTime
	)
	if err := s.Scan(&r.ID, &r.JobID, &rpID, &rpCreated, &r.Trigger, &r.Status, &r.StartedAt, &completed,
		&r.DurationMS, &r.Summary, &r.ItemsTotal, &r.ItemsPassed, &r.ItemsFailed, &r.ItemsSkipped); err != nil {
		return r, err
	}
	if rpID.Valid {
		id := rpID.Int64
		r.RestorePointID = &id
	}
	if rpCreated.Valid {
		t := rpCreated.Time
		r.RestorePointCreatedAt = &t
	}
	if completed.Valid {
		t := completed.Time
		r.CompletedAt = &t
	}
	return r, nil
}

// GetRestoreDrillRun returns one drill with its items.
func (d *DB) GetRestoreDrillRun(ctx context.Context, id int64) (RestoreDrillRun, error) {
	run, err := scanDrillRun(d.QueryRowContext(ctx, `SELECT `+drillRunColumns+` FROM restore_drill_runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return run, ErrNotFound
	}
	if err != nil {
		return run, fmt.Errorf("get restore drill run %d: %w", id, err)
	}
	rows, err := d.QueryContext(ctx,
		`SELECT id, drill_run_id, item_name, db_engine, status, image_ref, used_tag_fallback, custom_image, designated_container, target_changed, target_cleanup_failed, oom_killed,
		 duration_ms, probe_detail, error_summary FROM restore_drill_items WHERE drill_run_id = ? ORDER BY id`, id)
	if err != nil {
		return run, fmt.Errorf("list restore drill items of run %d: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var it RestoreDrillItem
		if err := rows.Scan(&it.ID, &it.DrillRunID, &it.ItemName, &it.DBEngine, &it.Status, &it.ImageRef,
			&it.UsedTagFallback, &it.CustomImage, &it.DesignatedContainer, &it.TargetChanged, &it.TargetCleanupFailed, &it.OOMKilled, &it.DurationMS, &it.ProbeDetail, &it.ErrorSummary); err != nil {
			return run, fmt.Errorf("scan restore drill item: %w", err)
		}
		run.Items = append(run.Items, it)
	}
	return run, rows.Err()
}

// ListRestoreDrillRunsForJob returns a Job's drills, newest first, without
// items. limit is clamped to 1..200.
func (d *DB) ListRestoreDrillRunsForJob(ctx context.Context, jobID int64, limit int) ([]RestoreDrillRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := d.QueryContext(ctx,
		`SELECT `+drillRunColumns+` FROM restore_drill_runs WHERE job_id = ? ORDER BY id DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, fmt.Errorf("list restore drill runs of job %d: %w", jobID, err)
	}
	defer rows.Close()
	out := []RestoreDrillRun{}
	for rows.Next() {
		run, err := scanDrillRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan restore drill run: %w", err)
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// DrillItemStatus is the drill status of one DB-backed Backup Item: its latest
// finished outcome, and the latest passed one that proves it restorable.
type DrillItemStatus struct {
	JobID    int64  `json:"job_id"`
	JobName  string `json:"job_name"`
	ItemName string `json:"item_name"`
	// DumpKind is the kind of the item's latest captured Database Dump, empty
	// when the item has drill history but no recorded dump sample.
	DumpKind   string                  `json:"dump_kind"`
	Latest     *DrillItemOutcome       `json:"latest"`
	LastPassed *DrillItemOutcome       `json:"last_passed"`
	Engines    []DrillItemEngineStatus `json:"engines,omitempty"`
}

// DrillItemOutcome is one recorded item outcome with its run's context.
type DrillItemOutcome struct {
	DrillRunID            int64      `json:"drill_run_id"`
	RestorePointID        *int64     `json:"restore_point_id"`
	RestorePointCreatedAt *time.Time `json:"restore_point_created_at"`
	DrilledAt             time.Time  `json:"drilled_at"`
	Status                string     `json:"status"`
	DBEngine              string     `json:"db_engine"`
	ProbeDetail           string     `json:"probe_detail"`
	ErrorSummary          string     `json:"error_summary"`
	// ImageRef, UsedTagFallback and OOMKilled describe a Docker drill's
	// throwaway container (#794): the image it ran, whether the recorded
	// image ID was gone and the local tag stood in, and whether the
	// container ran out of memory.
	ImageRef        string `json:"image_ref,omitempty"`
	UsedTagFallback bool   `json:"used_tag_fallback,omitempty"`
	OOMKilled       bool   `json:"oom_killed,omitempty"`
	// CustomImage: the image was the operator's drill image (#855).
	CustomImage bool `json:"custom_image,omitempty"`
	// DesignatedContainer names the Drill Target the drill ran in (#856).
	DesignatedContainer string `json:"designated_container,omitempty"`
	// TargetChanged: the drill emptied that Drill Target's data.
	TargetChanged bool `json:"target_changed,omitempty"`
}

// DrillItemEngineStatus is the latest outcome of one drill kind on the item,
// for an item drilled by more than one kind.
type DrillItemEngineStatus struct {
	DBEngine string `json:"db_engine"`
	Status   string `json:"status"`
}

// ListDrillItemStatuses returns every DB-backed Backup Item of an existing Job:
// each item with a recorded Database Dump or with drill history, its latest
// finished drill outcome and its latest passed one. Items with no drill yet
// have nil outcomes.
func (d *DB) ListDrillItemStatuses(ctx context.Context) ([]DrillItemStatus, error) {
	type key struct {
		job  int64
		item string
	}
	byKey := map[key]*DrillItemStatus{}
	var order []key
	get := func(jobID int64, jobName, item string) *DrillItemStatus {
		k := key{jobID, item}
		s, ok := byKey[k]
		if !ok {
			s = &DrillItemStatus{JobID: jobID, JobName: jobName, ItemName: item}
			byKey[k] = s
			order = append(order, k)
		}
		return s
	}

	// Items with a dump recorded by a backup that still exist in their Job.
	rows, err := d.QueryContext(ctx,
		`SELECT s.job_id, j.name, s.item_name, s.kind FROM db_dump_samples s JOIN jobs j ON j.id = s.job_id
		 WHERE s.id = (SELECT MAX(x.id) FROM db_dump_samples x WHERE x.job_id = s.job_id AND x.item_name = s.item_name)
		 ORDER BY j.name, s.item_name`)
	if err != nil {
		return nil, fmt.Errorf("list database dump items: %w", err)
	}
	for rows.Next() {
		var (
			jobID         int64
			jobName, item string
			kind          string
		)
		if err := rows.Scan(&jobID, &jobName, &item, &kind); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan database dump item: %w", err)
		}
		get(jobID, jobName, item).DumpKind = kind
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// Finished outcomes, newest first, so the first seen per item is latest.
	rows, err = d.QueryContext(ctx,
		`SELECT r.job_id, j.name, i.item_name, i.db_engine, i.status, i.probe_detail, i.error_summary,
		        i.image_ref, i.used_tag_fallback, i.oom_killed, i.custom_image, i.designated_container, i.target_changed, r.id, r.restore_point_id, r.restore_point_created_at, r.completed_at, r.started_at
		 FROM restore_drill_items i
		 JOIN restore_drill_runs r ON r.id = i.drill_run_id
		 JOIN jobs j ON j.id = r.job_id
		 WHERE r.status <> ?
		 ORDER BY i.id DESC`, DrillStatusRunning)
	if err != nil {
		return nil, fmt.Errorf("list restore drill outcomes: %w", err)
	}
	defer rows.Close()
	// One drill's rows for one item, newest drill first. An item passed a
	// drill only when every one of its rows in that drill passed.
	type runOutcome struct {
		first, worst DrillItemOutcome
		allPassed    bool
	}
	runsOf := map[key][]*runOutcome{}
	runIndex := map[key]map[int64]*runOutcome{}
	seenEngine := map[key]map[string]bool{}
	for rows.Next() {
		var (
			jobID         int64
			jobName, item string
			o             DrillItemOutcome
			rpID          sql.NullInt64
			rpCreated     sql.NullTime
			completed     sql.NullTime
		)
		if err := rows.Scan(&jobID, &jobName, &item, &o.DBEngine, &o.Status, &o.ProbeDetail, &o.ErrorSummary,
			&o.ImageRef, &o.UsedTagFallback, &o.OOMKilled, &o.CustomImage, &o.DesignatedContainer, &o.TargetChanged, &o.DrillRunID, &rpID, &rpCreated, &completed, &o.DrilledAt); err != nil {
			return nil, fmt.Errorf("scan restore drill outcome: %w", err)
		}
		if completed.Valid {
			o.DrilledAt = completed.Time
		}
		if rpID.Valid {
			id := rpID.Int64
			o.RestorePointID = &id
		}
		if rpCreated.Valid {
			t := rpCreated.Time
			o.RestorePointCreatedAt = &t
		}
		s := get(jobID, jobName, item)
		k := key{jobID, item}
		if seenEngine[k] == nil {
			seenEngine[k] = map[string]bool{}
			runIndex[k] = map[int64]*runOutcome{}
		}
		if !seenEngine[k][o.DBEngine] {
			seenEngine[k][o.DBEngine] = true
			s.Engines = append(s.Engines, DrillItemEngineStatus{DBEngine: o.DBEngine, Status: o.Status})
		}
		r := runIndex[k][o.DrillRunID]
		if r == nil {
			r = &runOutcome{first: o, worst: o, allPassed: true}
			runIndex[k][o.DrillRunID] = r
			runsOf[k] = append(runsOf[k], r)
		}
		if o.Status != DrillItemPassed {
			if r.allPassed || drillItemSeverity(o.Status) > drillItemSeverity(r.worst.Status) {
				r.worst = o
			}
			r.allPassed = false
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for k, runs := range runsOf {
		s := byKey[k]
		latest := runs[0].worst
		s.Latest = &latest
		for _, r := range runs {
			if r.allPassed {
				passed := r.first
				s.LastPassed = &passed
				break
			}
		}
	}
	out := make([]DrillItemStatus, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out, nil
}

// drillItemSeverity ranks item statuses so an item's latest result is its
// drill's worst row: a failure outranks an incomplete check, which outranks
// a skip.
func drillItemSeverity(status string) int {
	switch status {
	case DrillItemFailed:
		return 5
	case DrillItemIncomplete:
		return 4
	case DrillItemSkippedImageMissing:
		return 3
	case DrillItemSkipped:
		return 2
	case DrillItemCancelled:
		return 1
	}
	return 0
}

// CleanupStaleRestoreDrillRuns marks drills left running by a previous daemon
// as cancelled. Call it at startup, before any drill can start.
func (d *DB) CleanupStaleRestoreDrillRuns(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	res, err := d.ExecContext(ctx,
		`UPDATE restore_drill_runs SET status=?, completed_at=?, summary=? WHERE status=?`,
		DrillStatusCancelled, now, "Interrupted: the Vault daemon stopped during this Restore Drill", DrillStatusRunning)
	if err != nil {
		return 0, fmt.Errorf("cleanup stale restore drill runs: %w", err)
	}
	return res.RowsAffected()
}

// PruneRestoreDrillHistory deletes finished drill history that started before
// now-maxAge, always keeping, per (Job, Backup Item, drill engine), the latest
// passed and the latest failed record and the runs that hold them. It returns
// the number of runs deleted. It also keeps the latest drill in which every
// row of an item passed, which is that item's "Proven Restorable" point. An
// item's rows of one drill are kept or deleted together, so a kept partial
// drill never loses the row that kept it from passing.
func (d *DB) PruneRestoreDrillHistory(ctx context.Context, now time.Time, maxAge time.Duration) (int64, error) {
	cutoff := now.Add(-maxAge).UTC()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("prune restore drill history: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM restore_drill_items WHERE id IN (
			SELECT i.id FROM restore_drill_items i JOIN restore_drill_runs r ON r.id = i.drill_run_id
			WHERE r.started_at < ? AND r.status <> ?
			  -- An item's rows of one drill go together or not at all: keep
			  -- the whole group when any row in it is the newest passed or
			  -- failed result for its engine.
			  AND NOT EXISTS (
				SELECT 1 FROM restore_drill_items k
				WHERE k.drill_run_id = i.drill_run_id AND k.item_name = i.item_name
				  AND k.id IN (
					SELECT MAX(i2.id) FROM restore_drill_items i2 JOIN restore_drill_runs r2 ON r2.id = i2.drill_run_id
					WHERE i2.status IN (?, ?) AND r2.status <> ?
					GROUP BY r2.job_id, i2.item_name, i2.db_engine, i2.status))
			  AND r.id IS NOT (
				SELECT MAX(r3.id) FROM restore_drill_runs r3 JOIN restore_drill_items i3 ON i3.drill_run_id = r3.id
				WHERE r3.job_id = r.job_id AND i3.item_name = i.item_name AND r3.status <> ?
				  AND NOT EXISTS (SELECT 1 FROM restore_drill_items i4
					WHERE i4.drill_run_id = r3.id AND i4.item_name = i3.item_name AND i4.status <> ?)))`,
		cutoff, DrillStatusRunning, DrillItemPassed, DrillItemFailed, DrillStatusRunning, DrillStatusRunning, DrillItemPassed); err != nil {
		return 0, fmt.Errorf("prune restore drill items: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM restore_drill_runs WHERE started_at < ? AND status <> ?
		 AND NOT EXISTS (SELECT 1 FROM restore_drill_items i WHERE i.drill_run_id = restore_drill_runs.id)`,
		cutoff, DrillStatusRunning)
	if err != nil {
		return 0, fmt.Errorf("prune restore drill runs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("prune restore drill history: %w", err)
	}
	return n, nil
}

// GetJobRunLogContext returns a Backup Run's log column: for a backup, the
// JSON item results a drill reads its candidates from. ErrNotFound when the
// run is gone.
func (d *DB) GetJobRunLogContext(ctx context.Context, id int64) (string, error) {
	var log sql.NullString
	err := d.QueryRowContext(ctx, `SELECT log FROM job_runs WHERE id = ?`, id).Scan(&log)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read log of run %d: %w", id, err)
	}
	return log.String, nil
}

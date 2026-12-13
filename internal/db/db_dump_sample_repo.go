package db

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// dbDumpSamplesKept bounds the Database Dump size history kept per
// (job_id, item_name); the db_dump_samples_bound trigger enforces it. The
// db_dump_size_drop detector reads at most the last ten prior samples.
const dbDumpSamplesKept = 30

// pruneOrphanDBDumpSamplesSQL deletes the size history of Job Items that no
// longer exist. Run after any Job Item removal and on every open.
const pruneOrphanDBDumpSamplesSQL = `DELETE FROM db_dump_samples WHERE NOT EXISTS (
	SELECT 1 FROM job_items ji WHERE ji.job_id = db_dump_samples.job_id AND ji.item_name = db_dump_samples.item_name)`

// DBDumpSample is one Backup Run's total uncompressed Database Dump bytes for
// one Job Item (#790). Only captured dumps are recorded: a failed dump is a
// Partial Backup, not a size of zero.
type DBDumpSample struct {
	JobID    int64  `json:"job_id"`
	RunID    int64  `json:"run_id"`
	ItemName string `json:"item_name"`
	// Kind is the database engine. A sample of a different kind resets the
	// item's history: it is a different database under the same name.
	Kind              string    `json:"kind"`
	UncompressedBytes int64     `json:"uncompressed_bytes"`
	RecordedAt        time.Time `json:"recorded_at"`
}

// RecordDBDumpSample stores s, replacing any sample already recorded for the
// same run and item. History bounds are applied by a trigger.
func (d *DB) RecordDBDumpSample(s DBDumpSample) error {
	switch {
	case s.JobID <= 0 || s.RunID <= 0:
		return errors.New("record database dump sample: job and run ids are required")
	case s.ItemName == "":
		return errors.New("record database dump sample: item name is required")
	case s.UncompressedBytes < 0:
		return fmt.Errorf("record database dump sample: negative size %d", s.UncompressedBytes)
	}
	at := s.RecordedAt
	if at.IsZero() {
		at = time.Now()
	}
	if _, err := d.Exec(
		`INSERT INTO db_dump_samples (job_id, run_id, item_name, kind, uncompressed_bytes, recorded_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id, item_name) DO UPDATE SET
		 	job_id=excluded.job_id,
		 	kind=excluded.kind,
		 	uncompressed_bytes=excluded.uncompressed_bytes,
		 	recorded_at=excluded.recorded_at`,
		s.JobID, s.RunID, s.ItemName, s.Kind, s.UncompressedBytes, at.UTC(),
	); err != nil {
		return fmt.Errorf("record database dump sample for job %d item %q: %w", s.JobID, s.ItemName, err)
	}
	return nil
}

// ListDBDumpSamplesForRun returns every sample recorded by one Backup Run.
func (d *DB) ListDBDumpSamplesForRun(runID int64) ([]DBDumpSample, error) {
	return d.queryDBDumpSamples(
		`SELECT job_id, run_id, item_name, kind, uncompressed_bytes, recorded_at
		 FROM db_dump_samples WHERE run_id = ? ORDER BY item_name`, runID)
}

// ListDBDumpSamplesBefore returns up to limit samples for (jobID, itemName)
// recorded by runs older than beforeRunID, newest first.
func (d *DB) ListDBDumpSamplesBefore(jobID int64, itemName string, beforeRunID int64, limit int) ([]DBDumpSample, error) {
	return d.queryDBDumpSamples(
		`SELECT job_id, run_id, item_name, kind, uncompressed_bytes, recorded_at
		 FROM db_dump_samples WHERE job_id = ? AND item_name = ? AND run_id < ?
		 ORDER BY run_id DESC LIMIT ?`, jobID, itemName, beforeRunID, limit)
}

func (d *DB) queryDBDumpSamples(query string, args ...any) ([]DBDumpSample, error) {
	rows, err := d.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list database dump samples: %w", err)
	}
	defer rows.Close()
	var out []DBDumpSample
	for rows.Next() {
		var s DBDumpSample
		if err := rows.Scan(&s.JobID, &s.RunID, &s.ItemName, &s.Kind, &s.UncompressedBytes, &s.RecordedAt); err != nil {
			return nil, fmt.Errorf("scan database dump sample: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// pruneOrphanDBDumpSamples drops the history of removed Job Items.
func pruneOrphanDBDumpSamples(ctx context.Context, q jobSQL) error {
	if _, err := q.ExecContext(ctx, pruneOrphanDBDumpSamplesSQL); err != nil {
		return fmt.Errorf("prune database dump samples of removed items: %w", err)
	}
	return nil
}

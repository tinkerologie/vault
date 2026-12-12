package db

import (
	"errors"
	"fmt"
	"time"
)

// dbDumpSamplesKept bounds the Database Dump size history kept per
// (job_id, item_name). The db_dump_size_drop detector reads at most the last
// ten prior samples, so this leaves ample headroom while keeping the table
// small on a long-lived server.
const dbDumpSamplesKept = 30

// DBDumpSample is one Backup Run's total uncompressed Database Dump bytes for
// one Job Item (#790). Only captured dumps are recorded: a failed dump is a
// Partial Backup, not a size of zero.
type DBDumpSample struct {
	JobID             int64     `json:"job_id"`
	RunID             int64     `json:"run_id"`
	ItemName          string    `json:"item_name"`
	UncompressedBytes int64     `json:"uncompressed_bytes"`
	RecordedAt        time.Time `json:"recorded_at"`
}

// RecordDBDumpSample stores s, replacing any sample already recorded for the
// same run and item, and prunes the item's history to dbDumpSamplesKept rows.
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
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("record database dump sample: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(
		`INSERT INTO db_dump_samples (job_id, run_id, item_name, uncompressed_bytes, recorded_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(run_id, item_name) DO UPDATE SET
		 	job_id=excluded.job_id,
		 	uncompressed_bytes=excluded.uncompressed_bytes,
		 	recorded_at=excluded.recorded_at`,
		s.JobID, s.RunID, s.ItemName, s.UncompressedBytes, at.UTC(),
	); err != nil {
		return fmt.Errorf("record database dump sample for job %d item %q: %w", s.JobID, s.ItemName, err)
	}
	if _, err := tx.Exec(
		`DELETE FROM db_dump_samples
		 WHERE job_id = ? AND item_name = ? AND id NOT IN (
		 	SELECT id FROM db_dump_samples WHERE job_id = ? AND item_name = ?
		 	ORDER BY run_id DESC LIMIT ?)`,
		s.JobID, s.ItemName, s.JobID, s.ItemName, dbDumpSamplesKept,
	); err != nil {
		return fmt.Errorf("prune database dump samples for job %d item %q: %w", s.JobID, s.ItemName, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record database dump sample: %w", err)
	}
	return nil
}

// ListDBDumpSamplesForRun returns every sample recorded by one Backup Run.
func (d *DB) ListDBDumpSamplesForRun(runID int64) ([]DBDumpSample, error) {
	return d.queryDBDumpSamples(
		`SELECT job_id, run_id, item_name, uncompressed_bytes, recorded_at
		 FROM db_dump_samples WHERE run_id = ? ORDER BY item_name`, runID)
}

// ListDBDumpSamplesBefore returns up to limit samples for (jobID, itemName)
// recorded by runs older than beforeRunID, newest first.
func (d *DB) ListDBDumpSamplesBefore(jobID int64, itemName string, beforeRunID int64, limit int) ([]DBDumpSample, error) {
	return d.queryDBDumpSamples(
		`SELECT job_id, run_id, item_name, uncompressed_bytes, recorded_at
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
		if err := rows.Scan(&s.JobID, &s.RunID, &s.ItemName, &s.UncompressedBytes, &s.RecordedAt); err != nil {
			return nil, fmt.Errorf("scan database dump sample: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate database dump samples: %w", err)
	}
	return out, nil
}

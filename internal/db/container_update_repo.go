package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ContainerUpdateJournal is one container's in-flight post-backup update
// (#801), written before each step so an interrupted update can be repaired
// at the next start. A row exists only while the update is open.
type ContainerUpdateJournal struct {
	ID            int64
	JobID         int64
	RunID         int64
	ContainerName string
	OriginalID    string
	RollbackName  string
	NewID         string
	ImageRef      string
	OldImageID    string
	NewImageID    string
	OldDigest     string
	NewDigest     string
	// Hold marks a Container Group member stopped only while another member
	// was replaced.
	Hold  bool
	Phase string
	// RepairAttempts counts repairs Docker refused (R2-3).
	RepairAttempts int
	// UpdatedAt is when the row last changed (UTC).
	UpdatedAt time.Time
}

// SaveContainerUpdateJournal inserts the row (ID 0) or updates it, and
// returns its ID.
func (d *DB) SaveContainerUpdateJournal(j ContainerUpdateJournal) (int64, error) {
	if j.ID == 0 {
		res, err := d.writer().Exec(`INSERT INTO container_update_journal
			(job_id, run_id, container_name, original_id, rollback_name, new_id, image_ref,
			 old_image_id, new_image_id, old_digest, new_digest, hold, phase)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			j.JobID, j.RunID, j.ContainerName, j.OriginalID, j.RollbackName, j.NewID, j.ImageRef,
			j.OldImageID, j.NewImageID, j.OldDigest, j.NewDigest, j.Hold, j.Phase)
		if err != nil {
			return 0, fmt.Errorf("recording the update of %s: %w", j.ContainerName, err)
		}
		return res.LastInsertId()
	}
	_, err := d.writer().Exec(`UPDATE container_update_journal SET
		rollback_name=?, new_id=?, image_ref=?, old_image_id=?, new_image_id=?, old_digest=?, new_digest=?,
		hold=?, phase=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		j.RollbackName, j.NewID, j.ImageRef, j.OldImageID, j.NewImageID, j.OldDigest, j.NewDigest,
		j.Hold, j.Phase, j.ID)
	if err != nil {
		return j.ID, fmt.Errorf("recording the update of %s: %w", j.ContainerName, err)
	}
	return j.ID, nil
}

// DeleteContainerUpdateJournal closes an update.
func (d *DB) DeleteContainerUpdateJournal(id int64) error {
	if _, err := d.writer().Exec(`DELETE FROM container_update_journal WHERE id = ?`, id); err != nil {
		return fmt.Errorf("closing update journal %d: %w", id, err)
	}
	return nil
}

// NoteContainerUpdateRepairFailure counts a repair Docker refused and
// returns the attempts so far.
func (d *DB) NoteContainerUpdateRepairFailure(id int64) (int, error) {
	var n int
	err := d.writer().QueryRow(`UPDATE container_update_journal SET repair_attempts = repair_attempts + 1
		WHERE id = ? RETURNING repair_attempts`, id).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting the repair of update journal %d: %w", id, err)
	}
	return n, nil
}

// ListContainerUpdateJournal returns the open updates, oldest first.
func (d *DB) ListContainerUpdateJournal() ([]ContainerUpdateJournal, error) {
	rows, err := d.Query(`SELECT id, job_id, run_id, container_name, original_id, rollback_name, new_id,
		image_ref, old_image_id, new_image_id, old_digest, new_digest, hold, phase, repair_attempts, updated_at
		FROM container_update_journal ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("reading the update journal: %w", err)
	}
	defer rows.Close()
	var out []ContainerUpdateJournal
	for rows.Next() {
		var j ContainerUpdateJournal
		var updated sql.NullTime
		if err := rows.Scan(&j.ID, &j.JobID, &j.RunID, &j.ContainerName, &j.OriginalID, &j.RollbackName, &j.NewID,
			&j.ImageRef, &j.OldImageID, &j.NewImageID, &j.OldDigest, &j.NewDigest, &j.Hold, &j.Phase,
			&j.RepairAttempts, &updated); err != nil {
			return nil, fmt.Errorf("reading the update journal: %w", err)
		}
		j.UpdatedAt = updated.Time.UTC()
		out = append(out, j)
	}
	return out, rows.Err()
}

// ContainerUpdateState is what Vault remembers about one container's
// auto-updates (#801), keyed by container name.
type ContainerUpdateState struct {
	ContainerName string
	// FailedDigest is a manifest digest whose update was rolled back; it is
	// not tried again.
	FailedDigest string
	FailedError  string
	FailedAt     time.Time
	// PrivateWarnedAt is when Vault last warned that the image is private.
	PrivateWarnedAt time.Time
	// RetainedImageID is the image replaced by the last successful update,
	// kept so that run's Restore Point restores without the registry.
	RetainedImageID string
}

// GetContainerUpdateState returns the state for name; a container never
// seen has the zero state.
func (d *DB) GetContainerUpdateState(name string) (ContainerUpdateState, error) {
	s := ContainerUpdateState{ContainerName: name}
	var failedAt, warnedAt sql.NullTime
	err := d.QueryRow(`SELECT failed_digest, failed_error, failed_at, private_warned_at, retained_image_id
		FROM container_update_state WHERE container_name = ?`, name).
		Scan(&s.FailedDigest, &s.FailedError, &failedAt, &warnedAt, &s.RetainedImageID)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("reading the update state of %s: %w", name, err)
	}
	s.FailedAt, s.PrivateWarnedAt = failedAt.Time, warnedAt.Time
	return s, nil
}

// SaveContainerUpdateState stores s.
func (d *DB) SaveContainerUpdateState(s ContainerUpdateState) error {
	nullTime := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UTC()
	}
	_, err := d.writer().Exec(`INSERT INTO container_update_state
		(container_name, failed_digest, failed_error, failed_at, private_warned_at, retained_image_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(container_name) DO UPDATE SET failed_digest=excluded.failed_digest,
		failed_error=excluded.failed_error, failed_at=excluded.failed_at,
		private_warned_at=excluded.private_warned_at, retained_image_id=excluded.retained_image_id,
		updated_at=CURRENT_TIMESTAMP`,
		s.ContainerName, s.FailedDigest, s.FailedError, nullTime(s.FailedAt), nullTime(s.PrivateWarnedAt), s.RetainedImageID)
	if err != nil {
		return fmt.Errorf("saving the update state of %s: %w", s.ContainerName, err)
	}
	return nil
}

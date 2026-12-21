package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DrillTarget is a container the operator designated, with an explicit
// confirmation, to have its data replaced by Restore Drills of one database
// kind (#856, ADR 0016). It is identified by name and by the container ID it
// had when designated: a container recreated since is not drilled into.
type DrillTarget struct {
	ID            int64     `json:"id"`
	ContainerName string    `json:"container_name"`
	ContainerID   string    `json:"container_id"`
	DBKind        string    `json:"db_kind"`
	ConfirmedAt   time.Time `json:"confirmed_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// ErrDrillTargetExists is returned when the container is already a Drill
// Target.
var ErrDrillTargetExists = errors.New("this container is already a drill target")

// AddDrillTarget records a Drill Target. A target without a confirmation
// time is refused.
func (d *DB) AddDrillTarget(ctx context.Context, t DrillTarget) (int64, error) {
	if t.ContainerName == "" || t.ContainerID == "" || t.DBKind == "" || t.ConfirmedAt.IsZero() {
		return 0, errors.New("add drill target: container name, ID, database kind and confirmation are required")
	}
	res, err := d.ExecContext(ctx,
		`INSERT INTO drill_targets (container_name, container_id, db_kind, confirmed_at) VALUES (?, ?, ?, ?)`,
		t.ContainerName, t.ContainerID, t.DBKind, t.ConfirmedAt.UTC())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return 0, ErrDrillTargetExists
		}
		return 0, fmt.Errorf("add drill target %q: %w", t.ContainerName, err)
	}
	return res.LastInsertId()
}

const drillTargetColumns = `id, container_name, container_id, db_kind, confirmed_at, created_at`

func scanDrillTarget(s interface{ Scan(...any) error }) (DrillTarget, error) {
	var (
		t       DrillTarget
		created sql.NullTime
	)
	if err := s.Scan(&t.ID, &t.ContainerName, &t.ContainerID, &t.DBKind, &t.ConfirmedAt, &created); err != nil {
		return t, err
	}
	if created.Valid {
		t.CreatedAt = created.Time
	}
	return t, nil
}

// ListDrillTargets returns every Drill Target by name.
func (d *DB) ListDrillTargets(ctx context.Context) ([]DrillTarget, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+drillTargetColumns+` FROM drill_targets ORDER BY container_name`)
	if err != nil {
		return nil, fmt.Errorf("list drill targets: %w", err)
	}
	defer rows.Close()
	out := []DrillTarget{}
	for rows.Next() {
		t, err := scanDrillTarget(rows)
		if err != nil {
			return nil, fmt.Errorf("scan drill target: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetDrillTargetByName returns the Drill Target for a container name, or
// ErrNotFound.
func (d *DB) GetDrillTargetByName(ctx context.Context, name string) (DrillTarget, error) {
	t, err := scanDrillTarget(d.QueryRowContext(ctx, `SELECT `+drillTargetColumns+` FROM drill_targets WHERE container_name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, fmt.Errorf("get drill target %q: %w", name, err)
	}
	return t, nil
}

// DeleteDrillTarget removes a Drill Target, or returns ErrNotFound.
func (d *DB) DeleteDrillTarget(ctx context.Context, id int64) error {
	res, err := d.ExecContext(ctx, `DELETE FROM drill_targets WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete drill target %d: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetDrillTarget returns the Drill Target with id, or ErrNotFound.
func (d *DB) GetDrillTarget(ctx context.Context, id int64) (DrillTarget, error) {
	t, err := scanDrillTarget(d.QueryRowContext(ctx, `SELECT `+drillTargetColumns+` FROM drill_targets WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, fmt.Errorf("get drill target %d: %w", id, err)
	}
	return t, nil
}

// DrillTargetRecoveryRecord is how to put a Drill Target back after a drill
// (#856): its networks' endpoint settings as JSON, and whether it was
// running. It is kept from before the drill changes the target until the
// target is back; start-up finishes any left by a crash.
type DrillTargetRecoveryRecord struct {
	ContainerID   string
	ContainerName string
	Networks      string
	WasRunning    bool
}

// ErrDrillTargetRecoveryPending is returned when a recovery record for the
// container is already kept: an earlier drill did not finish putting it
// back.
var ErrDrillTargetRecoveryPending = errors.New("an earlier Restore Drill did not finish putting this container back; Vault tries again when it starts")

// BeginDrillTargetRecovery keeps rec, refusing a second record for the
// container.
func (d *DB) BeginDrillTargetRecovery(ctx context.Context, rec DrillTargetRecoveryRecord) error {
	_, err := d.ExecContext(ctx,
		`INSERT INTO drill_target_recoveries (container_id, container_name, networks, was_running) VALUES (?, ?, ?, ?)`,
		rec.ContainerID, rec.ContainerName, rec.Networks, rec.WasRunning)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ErrDrillTargetRecoveryPending
		}
		return fmt.Errorf("record drill target recovery for %q: %w", rec.ContainerName, err)
	}
	return nil
}

// UpdateDrillTargetRecovery replaces the kept record, or returns ErrNotFound.
func (d *DB) UpdateDrillTargetRecovery(ctx context.Context, rec DrillTargetRecoveryRecord) error {
	res, err := d.ExecContext(ctx,
		`UPDATE drill_target_recoveries SET container_name = ?, networks = ?, was_running = ? WHERE container_id = ?`,
		rec.ContainerName, rec.Networks, rec.WasRunning, rec.ContainerID)
	if err != nil {
		return fmt.Errorf("update drill target recovery for %q: %w", rec.ContainerName, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// EndDrillTargetRecovery drops the record for a container that is back.
func (d *DB) EndDrillTargetRecovery(ctx context.Context, containerID string) error {
	if _, err := d.ExecContext(ctx, `DELETE FROM drill_target_recoveries WHERE container_id = ?`, containerID); err != nil {
		return fmt.Errorf("clear drill target recovery: %w", err)
	}
	return nil
}

// ListDrillTargetRecoveries returns every kept record, oldest first.
func (d *DB) ListDrillTargetRecoveries(ctx context.Context) ([]DrillTargetRecoveryRecord, error) {
	rows, err := d.QueryContext(ctx, `SELECT container_id, container_name, networks, was_running FROM drill_target_recoveries ORDER BY created_at, container_id`)
	if err != nil {
		return nil, fmt.Errorf("list drill target recoveries: %w", err)
	}
	defer rows.Close()
	var out []DrillTargetRecoveryRecord
	for rows.Next() {
		var r DrillTargetRecoveryRecord
		if err := rows.Scan(&r.ContainerID, &r.ContainerName, &r.Networks, &r.WasRunning); err != nil {
			return nil, fmt.Errorf("scan drill target recovery: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

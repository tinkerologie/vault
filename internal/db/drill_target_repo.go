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

// ErrDrillTargetBackedUp is returned when a Job backs the container up: a
// drill would replace the data it backs up.
var ErrDrillTargetBackedUp = errors.New("a Job backs this container up, and a drill would replace its data")

// ErrContainerIsDrillTarget is returned when a Job item names a container
// that is a Drill Target.
var ErrContainerIsDrillTarget = errors.New("this container is a drill target: Restore Drills replace its data, so a Job cannot back it up")

// Messages the exclusivity triggers raise (migrations.go).
const (
	drillTargetClaimedMarker  = "vault: container is a drill target"
	drillTargetBackedUpMarker = "vault: container is backed up by a job"
)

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
		if strings.Contains(err.Error(), drillTargetBackedUpMarker) {
			return 0, fmt.Errorf("add drill target %q: %w", t.ContainerName, ErrDrillTargetBackedUp)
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

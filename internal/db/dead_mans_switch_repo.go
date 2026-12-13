package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Dead Man's Switch check-in outcomes, as Settings shows them (#788).
const (
	// DeadMansSwitchOK: the last check-in reported healthy.
	DeadMansSwitchOK = "ok"
	// DeadMansSwitchUnhealthy: the last check-in reported (or withheld) a failure.
	DeadMansSwitchUnhealthy = "unhealthy"
	// DeadMansSwitchDeliveryError: the last check-in could not be delivered.
	DeadMansSwitchDeliveryError = "delivery_error"
)

// DeadMansSwitch is one external push check-in (#788). JobID 0 is the Global
// Dead Man's Switch; any other value is that Job's per-Job switch. Config is
// a JSON object holding push_url, sealed at rest and opened on read like a
// Notification Channel's config.
type DeadMansSwitch struct {
	ID      int64  `json:"id"`
	JobID   int64  `json:"job_id"`
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	Config  string `json:"-"`
	// Interval is the Global check-in cadence preset ("15m" by default).
	Interval string `json:"interval"`
	// TreatPartialUnhealthy (Global) counts an unacknowledged Partial Backup
	// as unhealthy.
	TreatPartialUnhealthy bool `json:"treat_partial_unhealthy"`
	// WithholdUnhealthy (Global) skips the check-in instead of sending an
	// explicit fail, leaving the monitor's grace period to alert.
	WithholdUnhealthy bool `json:"withhold_unhealthy"`
	// PartialHealthy (per-Job) reports a Partial Backup as healthy.
	PartialHealthy bool       `json:"partial_healthy"`
	LastPingAt     *time.Time `json:"last_ping_at"`
	LastStatus     string     `json:"last_status"`
	LastError      string     `json:"last_error"`
	LastErrorAt    *time.Time `json:"last_error_at"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// PushURL returns the push URL from Config, or "" when unset. A locked
// config returns the sealed value, which must never be sent.
func (s DeadMansSwitch) PushURL() string {
	var cfg struct {
		PushURL string `json:"push_url"`
	}
	_ = json.Unmarshal([]byte(s.Config), &cfg)
	return cfg.PushURL
}

// DefaultDeadMansSwitchInterval is the Global check-in cadence until changed.
const DefaultDeadMansSwitchInterval = "15m"

const selectDeadMansSwitch = `SELECT id, job_id, enabled, mode, config, interval,
	treat_partial_unhealthy, withhold_unhealthy, partial_healthy,
	last_ping_at, last_status, last_error, last_error_at, created_at, updated_at
	FROM dead_mans_switches`

func (d *DB) scanDeadMansSwitch(row interface{ Scan(...any) error }) (DeadMansSwitch, error) {
	var s DeadMansSwitch
	var config string
	var pingAt, errAt sql.NullTime
	err := row.Scan(&s.ID, &s.JobID, &s.Enabled, &s.Mode, &config, &s.Interval,
		&s.TreatPartialUnhealthy, &s.WithholdUnhealthy, &s.PartialHealthy,
		&pingAt, &s.LastStatus, &s.LastError, &errAt, &s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	if err != nil {
		return s, fmt.Errorf("read dead man's switch: %w", err)
	}
	s.Config = d.openConfig(config)
	if pingAt.Valid {
		t := pingAt.Time.UTC()
		s.LastPingAt = &t
	}
	if errAt.Valid {
		t := errAt.Time.UTC()
		s.LastErrorAt = &t
	}
	return s, nil
}

// GetGlobalDeadMansSwitch returns the Global switch, or its defaults (ID 0,
// disabled) when it was never saved.
func (d *DB) GetGlobalDeadMansSwitch() (DeadMansSwitch, error) {
	s, err := d.scanDeadMansSwitch(d.QueryRow(selectDeadMansSwitch + ` WHERE job_id = 0`))
	if errors.Is(err, ErrNotFound) {
		return DeadMansSwitch{Mode: "healthchecks", Interval: DefaultDeadMansSwitchInterval, Config: "{}"}, nil
	}
	return s, err
}

// GetJobDeadMansSwitch returns a Job's switch or ErrNotFound.
func (d *DB) GetJobDeadMansSwitch(jobID int64) (DeadMansSwitch, error) {
	if jobID <= 0 {
		return DeadMansSwitch{}, ErrNotFound
	}
	return d.scanDeadMansSwitch(d.QueryRow(selectDeadMansSwitch+` WHERE job_id = ?`, jobID))
}

// SaveDeadMansSwitch creates or replaces the switch for s.JobID (0 = Global).
// The push URL is sealed; a redaction marker keeps the stored URL. A JobID
// naming no Job returns ErrNotFound.
func (d *DB) SaveDeadMansSwitch(s DeadMansSwitch) (DeadMansSwitch, error) {
	if s.JobID < 0 {
		return DeadMansSwitch{}, ErrNotFound
	}
	if s.JobID > 0 {
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id = ?`, s.JobID).Scan(&n); err != nil {
			return DeadMansSwitch{}, fmt.Errorf("check job: %w", err)
		}
		if n == 0 {
			return DeadMansSwitch{}, ErrNotFound
		}
	}
	if s.Interval == "" {
		s.Interval = DefaultDeadMansSwitchInterval
	}
	if s.Config == "" {
		s.Config = "{}"
	}
	var storedID int64
	err := d.QueryRow(`SELECT id FROM dead_mans_switches WHERE job_id = ?`, s.JobID).Scan(&storedID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DeadMansSwitch{}, fmt.Errorf("read dead man's switch: %w", err)
	}
	config, err := d.sealForUpdate(s.Config, `SELECT config FROM dead_mans_switches WHERE id = ?`, storedID)
	if err != nil {
		return DeadMansSwitch{}, fmt.Errorf("seal dead man's switch config: %w", err)
	}
	_, err = d.Exec(`INSERT INTO dead_mans_switches (job_id, enabled, mode, config, interval,
			treat_partial_unhealthy, withhold_unhealthy, partial_healthy)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET enabled = excluded.enabled, mode = excluded.mode,
			config = excluded.config, interval = excluded.interval,
			treat_partial_unhealthy = excluded.treat_partial_unhealthy,
			withhold_unhealthy = excluded.withhold_unhealthy,
			partial_healthy = excluded.partial_healthy, updated_at = CURRENT_TIMESTAMP`,
		s.JobID, s.Enabled, s.Mode, config, s.Interval, s.TreatPartialUnhealthy, s.WithholdUnhealthy, s.PartialHealthy)
	if err != nil {
		return DeadMansSwitch{}, fmt.Errorf("save dead man's switch: %w", err)
	}
	return d.scanDeadMansSwitch(d.QueryRow(selectDeadMansSwitch+` WHERE job_id = ?`, s.JobID))
}

// DeleteJobDeadMansSwitch removes a Job's switch or returns ErrNotFound.
func (d *DB) DeleteJobDeadMansSwitch(jobID int64) error {
	res, err := d.Exec(`DELETE FROM dead_mans_switches WHERE job_id = ? AND job_id > 0`, jobID)
	if err != nil {
		return fmt.Errorf("delete dead man's switch: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordDeadMansSwitchPing stores a check-in outcome. A delivery error keeps
// the last ping time and records the (already redacted) error; any other
// outcome clears the error. sent is false for a withheld check-in, which
// leaves the last ping time unchanged.
func (d *DB) RecordDeadMansSwitchPing(id int64, at time.Time, status string, sent bool, errMsg string) error {
	var err error
	if status == DeadMansSwitchDeliveryError {
		if r := []rune(errMsg); len(r) > MaxNotificationErrorRunes {
			errMsg = string(r[:MaxNotificationErrorRunes-1]) + "…"
		}
		_, err = d.Exec(`UPDATE dead_mans_switches SET last_status = ?, last_error = ?, last_error_at = ? WHERE id = ?`,
			status, errMsg, at.UTC(), id)
	} else {
		_, err = d.Exec(`UPDATE dead_mans_switches SET last_status = ?, last_error = '', last_error_at = NULL,
			last_ping_at = CASE WHEN ? THEN ? ELSE last_ping_at END WHERE id = ?`, status, sent, at.UTC(), id)
	}
	if err != nil {
		return fmt.Errorf("record dead man's switch ping: %w", err)
	}
	return nil
}

// RecordGlobalDeadMansSwitchError marks an enabled Global switch with a
// delivery error that is not about one ping, such as its own settings
// failing to load. It keeps the last ping time.
func (d *DB) RecordGlobalDeadMansSwitchError(at time.Time, msg string) error {
	if _, err := d.Exec(`UPDATE dead_mans_switches SET last_status = ?, last_error = ?, last_error_at = ?,
		updated_at = CURRENT_TIMESTAMP WHERE job_id = 0 AND enabled = 1`,
		DeadMansSwitchDeliveryError, msg, at.UTC()); err != nil {
		return fmt.Errorf("record global dead man's switch error: %w", err)
	}
	return nil
}

// ClaimDeadMansSwitchWarning reports whether a delivery-error Activity Log
// warning may be written now, at most once per every for each switch. The
// claim is atomic and survives restarts.
func (d *DB) ClaimDeadMansSwitchWarning(id int64, now time.Time, every time.Duration) (bool, error) {
	res, err := d.Exec(`UPDATE dead_mans_switches SET last_warned_at = ?
		WHERE id = ? AND (last_warned_at IS NULL OR last_warned_at <= ?)`, now.UTC(), id, now.Add(-every).UTC())
	if err != nil {
		return false, fmt.Errorf("claim dead man's switch warning: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeadMansSwitchOverview summarises every switch for the health summary and
// the Setup Readiness Checklist (#789).
type DeadMansSwitchOverview struct {
	// GlobalEnabled is true when the Global switch is on.
	GlobalEnabled bool `json:"global_enabled"`
	// GlobalStatus is the Global switch's last outcome ("" before the first).
	GlobalStatus string `json:"global_status"`
	// EnabledJobs counts enabled per-Job switches.
	EnabledJobs int `json:"enabled_jobs"`
	// DeliveryErrors counts enabled switches whose last check-in failed to
	// deliver.
	DeliveryErrors int `json:"delivery_errors"`
}

// AnyEnabled reports whether any Dead Man's Switch is enabled. It is the
// Dead Man's Switch half of the "Alerts configured" checklist step.
func (o DeadMansSwitchOverview) AnyEnabled() bool { return o.GlobalEnabled || o.EnabledJobs > 0 }

// DeadMansSwitchOverview reads the overview in one query.
func (d *DB) DeadMansSwitchOverview(ctx context.Context) (DeadMansSwitchOverview, error) {
	var o DeadMansSwitchOverview
	var globalEnabled, enabledJobs, deliveryErrors sql.NullInt64
	var globalStatus sql.NullString
	err := d.QueryRowContext(ctx, `SELECT
			MAX(CASE WHEN job_id = 0 THEN enabled END),
			MAX(CASE WHEN job_id = 0 THEN last_status END),
			SUM(CASE WHEN job_id > 0 AND enabled = 1 THEN 1 ELSE 0 END),
			SUM(CASE WHEN enabled = 1 AND last_status = ? THEN 1 ELSE 0 END)
		FROM dead_mans_switches`, DeadMansSwitchDeliveryError).Scan(&globalEnabled, &globalStatus, &enabledJobs, &deliveryErrors)
	if err != nil {
		return o, fmt.Errorf("read dead man's switch overview: %w", err)
	}
	o.GlobalEnabled = globalEnabled.Int64 == 1
	o.GlobalStatus = globalStatus.String
	o.EnabledJobs = int(enabledJobs.Int64)
	o.DeliveryErrors = int(deliveryErrors.Int64)
	return o, nil
}

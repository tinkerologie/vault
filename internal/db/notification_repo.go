package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// NotificationChannel is a named outbound alert destination (ADR 0015). Config
// holds the provider settings as JSON; its secrets are sealed at rest and
// opened on read, like a Destination's config.
type NotificationChannel struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Enabled bool   `json:"enabled"`
	// Builtin marks the Unraid singleton, which cannot be deleted or renamed.
	Builtin bool `json:"builtin"`
	// Events lists the canonical event keys the channel subscribes to.
	Events []string `json:"events"`
	// MinAnomalySeverity optionally raises the severity an Anomaly needs to
	// reach this channel. Empty applies only the global and per-Job rules.
	MinAnomalySeverity string     `json:"min_anomaly_severity"`
	Config             string     `json:"-"`
	LastSentAt         *time.Time `json:"last_sent_at"`
	LastError          string     `json:"last_error"`
	LastErrorAt        *time.Time `json:"last_error_at"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// UnraidChannelType is the provider type of the built-in Unraid channel.
const UnraidChannelType = "unraid"

// MaxNotificationErrorRunes caps a stored delivery error.
const MaxNotificationErrorRunes = 500

// MaxJobNotificationChannels caps one Job's explicit channel selection.
const MaxJobNotificationChannels = 32

var (
	// ErrNotificationChannelName reports a name another channel already uses.
	ErrNotificationChannelName = errors.New("a notification channel with this name already exists")
	// ErrBuiltinNotificationChannel reports an attempt to delete the Unraid channel.
	ErrBuiltinNotificationChannel = errors.New("the built-in Unraid notification channel cannot be deleted")
	// ErrUnknownNotificationChannel reports a Job selection naming a missing channel.
	ErrUnknownNotificationChannel = errors.New("notification channel selection names a channel that does not exist")
	// ErrTooManyNotificationChannels reports a Job selection over the limit.
	ErrTooManyNotificationChannels = fmt.Errorf("a Job can select at most %d notification channels", MaxJobNotificationChannels)
)

const selectNotificationChannel = `SELECT id, name, type, enabled, builtin, events,
	min_anomaly_severity, config, last_sent_at, last_error, last_error_at, created_at, updated_at
	FROM notification_channels`

func (d *DB) scanNotificationChannel(row interface{ Scan(...any) error }) (NotificationChannel, error) {
	var ch NotificationChannel
	var events, config string
	var sentAt, errorAt sql.NullTime
	err := row.Scan(&ch.ID, &ch.Name, &ch.Type, &ch.Enabled, &ch.Builtin, &events,
		&ch.MinAnomalySeverity, &config, &sentAt, &ch.LastError, &errorAt, &ch.CreatedAt, &ch.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ch, ErrNotFound
	}
	if err != nil {
		return ch, err
	}
	if json.Unmarshal([]byte(events), &ch.Events) != nil || ch.Events == nil {
		ch.Events = []string{}
	}
	ch.Config = d.openConfig(config)
	if sentAt.Valid {
		t := sentAt.Time.UTC()
		ch.LastSentAt = &t
	}
	if errorAt.Valid {
		t := errorAt.Time.UTC()
		ch.LastErrorAt = &t
	}
	return ch, nil
}

// ListNotificationChannels returns every channel, the built-in one first.
func (d *DB) ListNotificationChannels() ([]NotificationChannel, error) {
	rows, err := d.Query(selectNotificationChannel + ` ORDER BY builtin DESC, name COLLATE NOCASE`)
	if err != nil {
		return nil, fmt.Errorf("list notification channels: %w", err)
	}
	defer rows.Close()
	out := []NotificationChannel{}
	for rows.Next() {
		ch, err := d.scanNotificationChannel(rows)
		if err != nil {
			return nil, fmt.Errorf("scan notification channel: %w", err)
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

// GetNotificationChannel returns one channel or ErrNotFound.
func (d *DB) GetNotificationChannel(id int64) (NotificationChannel, error) {
	return d.scanNotificationChannel(d.QueryRow(selectNotificationChannel+` WHERE id = ?`, id))
}

func eventsJSON(events []string) string {
	if events == nil {
		events = []string{}
	}
	raw, _ := json.Marshal(events)
	return string(raw)
}

// CreateNotificationChannel stores a new channel with its secrets sealed.
func (d *DB) CreateNotificationChannel(ch NotificationChannel) (NotificationChannel, error) {
	config, err := d.sealConfig(ch.Config)
	if err != nil {
		return NotificationChannel{}, fmt.Errorf("seal notification channel config: %w", err)
	}
	res, err := d.Exec(`INSERT INTO notification_channels (name, type, enabled, builtin, events, min_anomaly_severity, config)
		VALUES (?, ?, ?, 0, ?, ?, ?)`, ch.Name, ch.Type, ch.Enabled, eventsJSON(ch.Events), ch.MinAnomalySeverity, config)
	if IsUniqueViolation(err) {
		return NotificationChannel{}, ErrNotificationChannelName
	}
	if err != nil {
		return NotificationChannel{}, fmt.Errorf("create notification channel: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return NotificationChannel{}, fmt.Errorf("create notification channel: %w", err)
	}
	return d.GetNotificationChannel(id)
}

// UpdateNotificationChannel replaces a channel's editable fields. A redaction
// marker left in Config keeps the stored secret. Type and Builtin never change.
func (d *DB) UpdateNotificationChannel(ch NotificationChannel) error {
	config, err := d.sealForUpdate(ch.Config, `SELECT config FROM notification_channels WHERE id = ?`, ch.ID)
	if err != nil {
		return fmt.Errorf("seal notification channel config: %w", err)
	}
	res, err := d.Exec(`UPDATE notification_channels SET name = ?, enabled = ?, events = ?, min_anomaly_severity = ?,
		config = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		ch.Name, ch.Enabled, eventsJSON(ch.Events), ch.MinAnomalySeverity, config, ch.ID)
	if IsUniqueViolation(err) {
		return ErrNotificationChannelName
	}
	if err != nil {
		return fmt.Errorf("update notification channel: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteNotificationChannel removes a channel and its Job selections. It
// returns how many Jobs lost their last explicit channel and so revert to
// every enabled channel.
func (d *DB) DeleteNotificationChannel(id int64) (int, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin channel delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var builtin bool
	if err := tx.QueryRow(`SELECT builtin FROM notification_channels WHERE id = ?`, id).Scan(&builtin); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	} else if err != nil {
		return 0, fmt.Errorf("read channel: %w", err)
	}
	if builtin {
		return 0, ErrBuiltinNotificationChannel
	}
	var reverted int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM job_notification_channels j WHERE j.channel_id = ?
		AND NOT EXISTS (SELECT 1 FROM job_notification_channels o WHERE o.job_id = j.job_id AND o.channel_id <> ?)`,
		id, id).Scan(&reverted); err != nil {
		return 0, fmt.Errorf("count reverted jobs: %w", err)
	}
	// The foreign key cascades too; deleting explicitly keeps the result
	// independent of the connection's foreign_keys pragma.
	if _, err := tx.Exec(`DELETE FROM job_notification_channels WHERE channel_id = ?`, id); err != nil {
		return 0, fmt.Errorf("delete job selections: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM notification_channels WHERE id = ?`, id); err != nil {
		return 0, fmt.Errorf("delete notification channel: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit channel delete: %w", err)
	}
	return reverted, nil
}

// RecordNotificationDelivery stores the outcome of a send. An empty errMsg
// records a success and clears the last error.
func (d *DB) RecordNotificationDelivery(id int64, at time.Time, errMsg string) error {
	var err error
	if errMsg == "" {
		_, err = d.Exec(`UPDATE notification_channels SET last_sent_at = ?, last_error = '', last_error_at = NULL WHERE id = ?`, at.UTC(), id)
	} else {
		if r := []rune(errMsg); len(r) > MaxNotificationErrorRunes {
			errMsg = string(r[:MaxNotificationErrorRunes-1]) + "…"
		}
		_, err = d.Exec(`UPDATE notification_channels SET last_error = ?, last_error_at = ? WHERE id = ?`, errMsg, at.UTC(), id)
	}
	if err != nil {
		return fmt.Errorf("record notification delivery: %w", err)
	}
	return nil
}

// JobNotificationChannelIDs returns a Job's explicit channel selection in id
// order. Empty means every enabled channel.
func (d *DB) JobNotificationChannelIDs(jobID int64) ([]int64, error) {
	return jobChannelIDs(context.Background(), d, jobID)
}

func jobChannelIDs(ctx context.Context, q jobSQL, jobID int64) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT channel_id FROM job_notification_channels WHERE job_id = ? ORDER BY channel_id`, jobID)
	if err != nil {
		return nil, fmt.Errorf("read job notification channels: %w", err)
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// allJobChannelIDs maps every Job with an explicit selection to its channels.
func (d *DB) allJobChannelIDs(ctx context.Context) (map[int64][]int64, error) {
	rows, err := d.QueryContext(ctx, `SELECT job_id, channel_id FROM job_notification_channels ORDER BY job_id, channel_id`)
	if err != nil {
		return nil, fmt.Errorf("read job notification channels: %w", err)
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var job, ch int64
		if err := rows.Scan(&job, &ch); err != nil {
			return nil, err
		}
		out[job] = append(out[job], ch)
	}
	return out, rows.Err()
}

// setJobChannelIDs replaces a Job's selection inside the aggregate
// transaction. Every id must name an existing channel.
func setJobChannelIDs(ctx context.Context, q jobSQL, jobID int64, ids []int64) error {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > MaxJobNotificationChannels {
		return ErrTooManyNotificationChannels
	}
	for _, id := range ids {
		var exists int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_channels WHERE id = ?`, id).Scan(&exists); err != nil {
			return fmt.Errorf("check notification channel: %w", err)
		}
		if exists == 0 {
			return ErrUnknownNotificationChannel
		}
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM job_notification_channels WHERE job_id = ?`, jobID); err != nil {
		return fmt.Errorf("clear job notification channels: %w", err)
	}
	for _, id := range ids {
		if _, err := q.ExecContext(ctx, `INSERT INTO job_notification_channels (job_id, channel_id) VALUES (?, ?)`, jobID, id); err != nil {
			return fmt.Errorf("save job notification channel: %w", err)
		}
	}
	return nil
}

// NotificationChannelJobs lists the Jobs that explicitly select a channel.
func (d *DB) NotificationChannelJobs(channelID int64) ([]JobRef, error) {
	rows, err := d.Query(`SELECT j.id, j.name FROM jobs j JOIN job_notification_channels c ON c.job_id = j.id
		WHERE c.channel_id = ? ORDER BY j.name`, channelID)
	if err != nil {
		return nil, fmt.Errorf("list channel jobs: %w", err)
	}
	defer rows.Close()
	out := []JobRef{}
	for rows.Next() {
		var ref JobRef
		if err := rows.Scan(&ref.ID, &ref.Name); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// NotificationChannelJobCounts maps each channel to how many Jobs select it.
func (d *DB) NotificationChannelJobCounts() (map[int64]int, error) {
	rows, err := d.Query(`SELECT channel_id, COUNT(*) FROM job_notification_channels GROUP BY channel_id`)
	if err != nil {
		return nil, fmt.Errorf("count channel jobs: %w", err)
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// CountEnabledAddedNotificationChannels counts the enabled channels the
// operator added. The built-in Unraid channel is left out: every install has
// it enabled from the start, so it says nothing about configured alerts. It
// is the channel half of the "Alerts configured" checklist step (#789).
func (d *DB) CountEnabledAddedNotificationChannels(ctx context.Context) (int, error) {
	var n int
	err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_channels WHERE enabled = 1 AND builtin = 0`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count enabled notification channels: %w", err)
	}
	return n, nil
}

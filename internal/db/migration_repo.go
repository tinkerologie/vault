package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MigrationSession represents a persisted AppData Backup guided migration workflow.
type MigrationSession struct {
	ID                    int64      `json:"id"`
	SourceIdentity        string     `json:"source_identity"`
	SourceKind            string     `json:"source_kind"`
	ConfigPath            string     `json:"config_path"`
	Status                string     `json:"status"`
	NeedsAttention        bool       `json:"needs_attention"`
	WarningsJSON          string     `json:"warnings_json"`
	SummaryJSON           string     `json:"summary_json"`
	DetectedSchedulesJSON string     `json:"detected_schedules_json"`
	CutoverConfirmedAt    *time.Time `json:"cutover_confirmed_at,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// MigrationSchedule represents one AppData Backup schedule (main or extra)
// discovered in a MigrationSession.
type MigrationSchedule struct {
	ID                        int64     `json:"id"`
	SessionID                 int64     `json:"session_id"`
	ScheduleKey               string    `json:"schedule_key"`
	SourceRoot                string    `json:"source_root"`
	Label                     string    `json:"label"`
	LegacyJobID               int64     `json:"legacy_job_id"`
	ProductionJobID           int64     `json:"production_job_id"`
	ProductionDestID          int64     `json:"production_dest_id"`
	ProposedLegacyJobName     string    `json:"proposed_legacy_job_name"`
	ProposedProductionJobName string    `json:"proposed_production_job_name"`
	ProposedDestName          string    `json:"proposed_dest_name"`
	SettingsSummaryJSON       string    `json:"settings_summary_json"`
	ReviewStatus              string    `json:"review_status"`
	ValidationStatus          string    `json:"validation_status"`
	ReadinessStatus           string    `json:"readiness_status"`
	CreatedAt                 time.Time `json:"created_at"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

// MigrationSet represents a single ab_YYYYMMDD_HHMMSS[-failed] backup set directory.
type MigrationSet struct {
	ID                     int64      `json:"id"`
	SessionID              int64      `json:"session_id"`
	ScheduleKey            string     `json:"schedule_key"`
	SetName                string     `json:"set_name"`
	SetPath                string     `json:"set_path"`
	OriginalTimestamp      *time.Time `json:"original_timestamp,omitempty"`
	SetState               string     `json:"set_state"`
	FlashOnly              bool       `json:"flash_only"`
	SizeBytes              int64      `json:"size_bytes"`
	Available              bool       `json:"available"`
	ImportedRestorePointID int64      `json:"imported_restore_point_id"`
	WarningsJSON           string     `json:"warnings_json"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

// MigrationArtifact represents a single file discovered inside a MigrationSet.
type MigrationArtifact struct {
	ID              int64      `json:"id"`
	SetID           int64      `json:"set_id"`
	SessionID       int64      `json:"session_id"`
	ArtifactName    string     `json:"artifact_name"`
	ArtifactType    string     `json:"artifact_type"`
	ContainerName   string     `json:"container_name"`
	Compression     string     `json:"compression"`
	SizeBytes       int64      `json:"size_bytes"`
	SHA256Expected  string     `json:"sha256_expected"`
	IntegrityStatus string     `json:"integrity_status"`
	IntegrityError  string     `json:"integrity_error"`
	Available       bool       `json:"available"`
	Supported       bool       `json:"supported"`
	WarningsJSON    string     `json:"warnings_json"`
	VerifiedAt      *time.Time `json:"verified_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// MigrationReview records a manual settings review item for a schedule.
type MigrationReview struct {
	ID          int64      `json:"id"`
	SessionID   int64      `json:"session_id"`
	ScheduleKey string     `json:"schedule_key"`
	ReviewKey   string     `json:"review_key"`
	Category    string     `json:"category"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Resolution  string     `json:"resolution"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// MigrationValidation tracks production backup + restore validation for a schedule.
type MigrationValidation struct {
	ID                     int64      `json:"id"`
	SessionID              int64      `json:"session_id"`
	ScheduleKey            string     `json:"schedule_key"`
	ProductionJobID        int64      `json:"production_job_id"`
	BackupRunID            int64      `json:"backup_run_id"`
	RestoreRunID           int64      `json:"restore_run_id"`
	AutomatedChecksJSON    string     `json:"automated_checks_json"`
	AppHealthChecklistJSON string     `json:"app_health_checklist_json"`
	AppHealthConfirmedAt   *time.Time `json:"app_health_confirmed_at,omitempty"`
	Status                 string     `json:"status"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

// MigrationInPlaceApproval records an explicit approval for an in-place legacy restore.
type MigrationInPlaceApproval struct {
	ID         int64      `json:"id"`
	SessionID  int64      `json:"session_id"`
	ArtifactID int64      `json:"artifact_id"`
	PlanHash   string     `json:"plan_hash"`
	PlanJSON   string     `json:"plan_json"`
	ApprovedBy string     `json:"approved_by"`
	ApprovedAt *time.Time `json:"approved_at,omitempty"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

func defaultJSON(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

const selectMigrationSession = `SELECT id, source_identity, source_kind, config_path, status,
	needs_attention, warnings_json, summary_json, detected_schedules_json,
	cutover_confirmed_at, created_at, updated_at
	FROM migration_sessions`

func scanMigrationSession(row interface{ Scan(...any) error }) (MigrationSession, error) {
	var s MigrationSession
	err := row.Scan(
		&s.ID, &s.SourceIdentity, &s.SourceKind, &s.ConfigPath, &s.Status,
		&s.NeedsAttention, &s.WarningsJSON, &s.SummaryJSON, &s.DetectedSchedulesJSON,
		&s.CutoverConfirmedAt, &s.CreatedAt, &s.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return s, ErrNotFound
	}
	return s, err
}

// UpsertMigrationSession creates or updates a migration session keyed by source_identity.
func (d *DB) UpsertMigrationSession(ctx context.Context, s MigrationSession) (MigrationSession, error) {
	if strings.TrimSpace(s.SourceKind) == "" {
		s.SourceKind = "appdata.backup"
	}
	if strings.TrimSpace(s.Status) == "" {
		s.Status = "discovered"
	}
	s.WarningsJSON = defaultJSON(s.WarningsJSON, "[]")
	s.SummaryJSON = defaultJSON(s.SummaryJSON, "{}")
	s.DetectedSchedulesJSON = defaultJSON(s.DetectedSchedulesJSON, "[]")

	_, err := d.ExecContext(ctx,
		`INSERT INTO migration_sessions (
			source_identity, source_kind, config_path, status, needs_attention,
			warnings_json, summary_json, detected_schedules_json, cutover_confirmed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_identity) DO UPDATE SET
			source_kind = excluded.source_kind,
			config_path = excluded.config_path,
			status = CASE
				WHEN migration_sessions.status = 'completed' AND migration_sessions.cutover_confirmed_at IS NOT NULL THEN migration_sessions.status
				ELSE excluded.status
			END,
			needs_attention = excluded.needs_attention,
			warnings_json = excluded.warnings_json,
			summary_json = excluded.summary_json,
			detected_schedules_json = excluded.detected_schedules_json,
			cutover_confirmed_at = COALESCE(excluded.cutover_confirmed_at, migration_sessions.cutover_confirmed_at),
			updated_at = CURRENT_TIMESTAMP`,
		s.SourceIdentity, s.SourceKind, s.ConfigPath, s.Status, s.NeedsAttention,
		s.WarningsJSON, s.SummaryJSON, s.DetectedSchedulesJSON, s.CutoverConfirmedAt,
	)
	if err != nil {
		return MigrationSession{}, fmt.Errorf("upsert migration session: %w", err)
	}
	return d.GetMigrationSessionByIdentity(ctx, s.SourceIdentity)
}

func (d *DB) GetMigrationSession(ctx context.Context, id int64) (MigrationSession, error) {
	return scanMigrationSession(d.QueryRowContext(ctx, selectMigrationSession+` WHERE id = ?`, id))
}

func (d *DB) GetMigrationSessionByIdentity(ctx context.Context, sourceIdentity string) (MigrationSession, error) {
	return scanMigrationSession(d.QueryRowContext(ctx, selectMigrationSession+` WHERE source_identity = ?`, sourceIdentity))
}

func (d *DB) ListMigrationSessions(ctx context.Context) ([]MigrationSession, error) {
	rows, err := d.QueryContext(ctx, selectMigrationSession+` ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list migration sessions: %w", err)
	}
	defer rows.Close()
	var out []MigrationSession
	for rows.Next() {
		s, err := scanMigrationSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) UpdateMigrationSession(ctx context.Context, s MigrationSession) error {
	s.WarningsJSON = defaultJSON(s.WarningsJSON, "[]")
	s.SummaryJSON = defaultJSON(s.SummaryJSON, "{}")
	s.DetectedSchedulesJSON = defaultJSON(s.DetectedSchedulesJSON, "[]")
	_, err := d.ExecContext(ctx,
		`UPDATE migration_sessions
		 SET source_kind=?, config_path=?, status=?, needs_attention=?,
		     warnings_json=?, summary_json=?, detected_schedules_json=?,
		     cutover_confirmed_at=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=?`,
		s.SourceKind, s.ConfigPath, s.Status, s.NeedsAttention,
		s.WarningsJSON, s.SummaryJSON, s.DetectedSchedulesJSON,
		s.CutoverConfirmedAt, s.ID,
	)
	if err != nil {
		return fmt.Errorf("update migration session: %w", err)
	}
	return nil
}

const selectMigrationSchedule = `SELECT id, session_id, schedule_key, source_root, label,
	legacy_job_id, production_job_id, production_dest_id,
	proposed_legacy_job_name, proposed_production_job_name, proposed_dest_name,
	settings_summary_json, review_status, validation_status, readiness_status,
	created_at, updated_at
	FROM migration_schedules`

func scanMigrationSchedule(row interface{ Scan(...any) error }) (MigrationSchedule, error) {
	var sc MigrationSchedule
	err := row.Scan(
		&sc.ID, &sc.SessionID, &sc.ScheduleKey, &sc.SourceRoot, &sc.Label,
		&sc.LegacyJobID, &sc.ProductionJobID, &sc.ProductionDestID,
		&sc.ProposedLegacyJobName, &sc.ProposedProductionJobName, &sc.ProposedDestName,
		&sc.SettingsSummaryJSON, &sc.ReviewStatus, &sc.ValidationStatus, &sc.ReadinessStatus,
		&sc.CreatedAt, &sc.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return sc, ErrNotFound
	}
	return sc, err
}

func (d *DB) UpsertMigrationSchedule(ctx context.Context, sc MigrationSchedule) (MigrationSchedule, error) {
	sc.SettingsSummaryJSON = defaultJSON(sc.SettingsSummaryJSON, "{}")
	inReview := strings.TrimSpace(sc.ReviewStatus)
	inValidation := strings.TrimSpace(sc.ValidationStatus)
	inReadiness := strings.TrimSpace(sc.ReadinessStatus)
	insertReview := inReview
	if insertReview == "" {
		insertReview = "pending"
	}
	insertValidation := inValidation
	if insertValidation == "" {
		insertValidation = "pending"
	}
	insertReadiness := inReadiness
	if insertReadiness == "" {
		insertReadiness = "not_ready"
	}

	_, err := d.ExecContext(ctx,
		`INSERT INTO migration_schedules (
			session_id, schedule_key, source_root, label,
			legacy_job_id, production_job_id, production_dest_id,
			proposed_legacy_job_name, proposed_production_job_name, proposed_dest_name,
			settings_summary_json, review_status, validation_status, readiness_status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, schedule_key) DO UPDATE SET
			source_root = excluded.source_root,
			label = excluded.label,
			legacy_job_id = CASE WHEN excluded.legacy_job_id != 0 THEN excluded.legacy_job_id ELSE migration_schedules.legacy_job_id END,
			production_job_id = CASE WHEN excluded.production_job_id != 0 THEN excluded.production_job_id ELSE migration_schedules.production_job_id END,
			production_dest_id = CASE WHEN excluded.production_dest_id != 0 THEN excluded.production_dest_id ELSE migration_schedules.production_dest_id END,
			proposed_legacy_job_name = CASE WHEN excluded.proposed_legacy_job_name != '' THEN excluded.proposed_legacy_job_name ELSE migration_schedules.proposed_legacy_job_name END,
			proposed_production_job_name = CASE WHEN excluded.proposed_production_job_name != '' THEN excluded.proposed_production_job_name ELSE migration_schedules.proposed_production_job_name END,
			proposed_dest_name = CASE WHEN excluded.proposed_dest_name != '' THEN excluded.proposed_dest_name ELSE migration_schedules.proposed_dest_name END,
			settings_summary_json = excluded.settings_summary_json,
			review_status = CASE WHEN ? != '' THEN excluded.review_status ELSE migration_schedules.review_status END,
			validation_status = CASE WHEN ? != '' THEN excluded.validation_status ELSE migration_schedules.validation_status END,
			readiness_status = CASE WHEN ? != '' THEN excluded.readiness_status ELSE migration_schedules.readiness_status END,
			updated_at = CURRENT_TIMESTAMP`,
		sc.SessionID, sc.ScheduleKey, sc.SourceRoot, sc.Label,
		sc.LegacyJobID, sc.ProductionJobID, sc.ProductionDestID,
		sc.ProposedLegacyJobName, sc.ProposedProductionJobName, sc.ProposedDestName,
		sc.SettingsSummaryJSON, insertReview, insertValidation, insertReadiness,
		inReview, inValidation, inReadiness,
	)
	if err != nil {
		return MigrationSchedule{}, fmt.Errorf("upsert migration schedule: %w", err)
	}
	return d.GetMigrationSchedule(ctx, sc.SessionID, sc.ScheduleKey)
}

func (d *DB) GetMigrationSchedule(ctx context.Context, sessionID int64, scheduleKey string) (MigrationSchedule, error) {
	return scanMigrationSchedule(d.QueryRowContext(ctx, selectMigrationSchedule+` WHERE session_id = ? AND schedule_key = ?`, sessionID, scheduleKey))
}

func (d *DB) ListMigrationSchedules(ctx context.Context, sessionID int64) ([]MigrationSchedule, error) {
	rows, err := d.QueryContext(ctx, selectMigrationSchedule+` WHERE session_id = ? ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list migration schedules: %w", err)
	}
	defer rows.Close()
	var out []MigrationSchedule
	for rows.Next() {
		sc, err := scanMigrationSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

const selectMigrationSet = `SELECT id, session_id, schedule_key, set_name, set_path,
	original_timestamp, set_state, flash_only, size_bytes, available,
	imported_restore_point_id, warnings_json, created_at, updated_at
	FROM migration_sets`

func scanMigrationSet(row interface{ Scan(...any) error }) (MigrationSet, error) {
	var ms MigrationSet
	err := row.Scan(
		&ms.ID, &ms.SessionID, &ms.ScheduleKey, &ms.SetName, &ms.SetPath,
		&ms.OriginalTimestamp, &ms.SetState, &ms.FlashOnly, &ms.SizeBytes, &ms.Available,
		&ms.ImportedRestorePointID, &ms.WarningsJSON, &ms.CreatedAt, &ms.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return ms, ErrNotFound
	}
	return ms, err
}

func (d *DB) UpsertMigrationSet(ctx context.Context, ms MigrationSet) (MigrationSet, error) {
	if strings.TrimSpace(ms.SetState) == "" {
		ms.SetState = "unknown"
	}
	ms.WarningsJSON = defaultJSON(ms.WarningsJSON, "[]")

	_, err := d.ExecContext(ctx,
		`INSERT INTO migration_sets (
			session_id, schedule_key, set_name, set_path, original_timestamp,
			set_state, flash_only, size_bytes, available, imported_restore_point_id, warnings_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, schedule_key, set_name) DO UPDATE SET
			set_path = excluded.set_path,
			original_timestamp = COALESCE(excluded.original_timestamp, migration_sets.original_timestamp),
			set_state = excluded.set_state,
			flash_only = excluded.flash_only,
			size_bytes = excluded.size_bytes,
			available = excluded.available,
			imported_restore_point_id = CASE WHEN excluded.imported_restore_point_id != 0 THEN excluded.imported_restore_point_id ELSE migration_sets.imported_restore_point_id END,
			warnings_json = excluded.warnings_json,
			updated_at = CURRENT_TIMESTAMP`,
		ms.SessionID, ms.ScheduleKey, ms.SetName, ms.SetPath, ms.OriginalTimestamp,
		ms.SetState, ms.FlashOnly, ms.SizeBytes, ms.Available, ms.ImportedRestorePointID, ms.WarningsJSON,
	)
	if err != nil {
		return MigrationSet{}, fmt.Errorf("upsert migration set: %w", err)
	}
	return scanMigrationSet(d.QueryRowContext(ctx,
		selectMigrationSet+` WHERE session_id = ? AND schedule_key = ? AND set_name = ?`,
		ms.SessionID, ms.ScheduleKey, ms.SetName,
	))
}

func (d *DB) GetMigrationSet(ctx context.Context, id int64) (MigrationSet, error) {
	return scanMigrationSet(d.QueryRowContext(ctx, selectMigrationSet+` WHERE id = ?`, id))
}

func (d *DB) ListMigrationSets(ctx context.Context, sessionID int64) ([]MigrationSet, error) {
	rows, err := d.QueryContext(ctx, selectMigrationSet+` WHERE session_id = ? ORDER BY original_timestamp DESC, set_name DESC, id DESC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list migration sets: %w", err)
	}
	defer rows.Close()
	var out []MigrationSet
	for rows.Next() {
		ms, err := scanMigrationSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ms)
	}
	return out, rows.Err()
}

// MarkMigrationSetsUnavailable marks sets for a session schedule that were not
// observed in the latest scan as unavailable without deleting their history.
func (d *DB) MarkMigrationSetsUnavailable(ctx context.Context, sessionID int64, scheduleKey string, keepSetIDs []int64) error {
	if len(keepSetIDs) == 0 {
		_, err := d.ExecContext(ctx,
			`UPDATE migration_sets SET available = 0, updated_at = CURRENT_TIMESTAMP
			 WHERE session_id = ? AND schedule_key = ?`,
			sessionID, scheduleKey,
		)
		return err
	}
	placeholders := strings.Repeat("?,", len(keepSetIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, 2+len(keepSetIDs))
	args = append(args, sessionID, scheduleKey)
	for _, id := range keepSetIDs {
		args = append(args, id)
	}
	_, err := d.ExecContext(ctx,
		`UPDATE migration_sets SET available = 0, updated_at = CURRENT_TIMESTAMP
		 WHERE session_id = ? AND schedule_key = ? AND id NOT IN (`+placeholders+`)`,
		args...,
	)
	return err
}

const selectMigrationArtifact = `SELECT id, set_id, session_id, artifact_name, artifact_type,
	container_name, compression, size_bytes, sha256_expected,
	integrity_status, integrity_error, available, supported, warnings_json,
	verified_at, created_at, updated_at
	FROM migration_artifacts`

func scanMigrationArtifact(row interface{ Scan(...any) error }) (MigrationArtifact, error) {
	var a MigrationArtifact
	err := row.Scan(
		&a.ID, &a.SetID, &a.SessionID, &a.ArtifactName, &a.ArtifactType,
		&a.ContainerName, &a.Compression, &a.SizeBytes, &a.SHA256Expected,
		&a.IntegrityStatus, &a.IntegrityError, &a.Available, &a.Supported, &a.WarningsJSON,
		&a.VerifiedAt, &a.CreatedAt, &a.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return a, ErrNotFound
	}
	return a, err
}

func (d *DB) UpsertMigrationArtifact(ctx context.Context, a MigrationArtifact) (MigrationArtifact, error) {
	if strings.TrimSpace(a.ArtifactType) == "" {
		a.ArtifactType = "unknown"
	}
	incomingStatus := strings.TrimSpace(a.IntegrityStatus)
	insertStatus := incomingStatus
	if insertStatus == "" {
		insertStatus = "unchecked"
	}
	a.WarningsJSON = defaultJSON(a.WarningsJSON, "[]")

	_, err := d.ExecContext(ctx,
		`INSERT INTO migration_artifacts (
			set_id, session_id, artifact_name, artifact_type, container_name,
			compression, size_bytes, sha256_expected, integrity_status, integrity_error,
			available, supported, warnings_json, verified_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(set_id, artifact_name) DO UPDATE SET
			artifact_type = excluded.artifact_type,
			container_name = excluded.container_name,
			compression = excluded.compression,
			size_bytes = excluded.size_bytes,
			sha256_expected = excluded.sha256_expected,
			integrity_status = CASE
				WHEN ? != '' THEN excluded.integrity_status
				WHEN migration_artifacts.size_bytes != excluded.size_bytes OR migration_artifacts.sha256_expected != excluded.sha256_expected THEN 'unchecked'
				ELSE migration_artifacts.integrity_status
			END,
			integrity_error = CASE
				WHEN ? != '' THEN excluded.integrity_error
				WHEN migration_artifacts.size_bytes != excluded.size_bytes OR migration_artifacts.sha256_expected != excluded.sha256_expected THEN ''
				ELSE migration_artifacts.integrity_error
			END,
			available = excluded.available,
			supported = excluded.supported,
			warnings_json = excluded.warnings_json,
			verified_at = CASE
				WHEN ? != '' THEN COALESCE(excluded.verified_at, migration_artifacts.verified_at)
				WHEN migration_artifacts.size_bytes != excluded.size_bytes OR migration_artifacts.sha256_expected != excluded.sha256_expected THEN NULL
				ELSE COALESCE(excluded.verified_at, migration_artifacts.verified_at)
			END,
			updated_at = CURRENT_TIMESTAMP`,
		a.SetID, a.SessionID, a.ArtifactName, a.ArtifactType, a.ContainerName,
		a.Compression, a.SizeBytes, a.SHA256Expected, insertStatus, a.IntegrityError,
		a.Available, a.Supported, a.WarningsJSON, a.VerifiedAt,
		incomingStatus, incomingStatus, incomingStatus,
	)
	if err != nil {
		return MigrationArtifact{}, fmt.Errorf("upsert migration artifact: %w", err)
	}
	return scanMigrationArtifact(d.QueryRowContext(ctx,
		selectMigrationArtifact+` WHERE set_id = ? AND artifact_name = ?`,
		a.SetID, a.ArtifactName,
	))
}

func (d *DB) GetMigrationArtifact(ctx context.Context, id int64) (MigrationArtifact, error) {
	return scanMigrationArtifact(d.QueryRowContext(ctx, selectMigrationArtifact+` WHERE id = ?`, id))
}

func (d *DB) ListMigrationArtifactsBySession(ctx context.Context, sessionID int64) ([]MigrationArtifact, error) {
	rows, err := d.QueryContext(ctx, selectMigrationArtifact+` WHERE session_id = ? ORDER BY set_id ASC, artifact_name ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list migration artifacts by session: %w", err)
	}
	defer rows.Close()
	var out []MigrationArtifact
	for rows.Next() {
		a, err := scanMigrationArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (d *DB) ListMigrationArtifactsBySet(ctx context.Context, setID int64) ([]MigrationArtifact, error) {
	rows, err := d.QueryContext(ctx, selectMigrationArtifact+` WHERE set_id = ? ORDER BY artifact_name ASC`, setID)
	if err != nil {
		return nil, fmt.Errorf("list migration artifacts by set: %w", err)
	}
	defer rows.Close()
	var out []MigrationArtifact
	for rows.Next() {
		a, err := scanMigrationArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkMigrationArtifactsUnavailable marks artifacts in a set that were not
// observed in the latest scan as unavailable without removing them.
func (d *DB) MarkMigrationArtifactsUnavailable(ctx context.Context, setID int64, keepArtifactIDs []int64) error {
	if len(keepArtifactIDs) == 0 {
		_, err := d.ExecContext(ctx,
			`UPDATE migration_artifacts SET available = 0, integrity_status = 'unavailable', updated_at = CURRENT_TIMESTAMP WHERE set_id = ?`,
			setID,
		)
		return err
	}
	placeholders := strings.Repeat("?,", len(keepArtifactIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, 1+len(keepArtifactIDs))
	args = append(args, setID)
	for _, id := range keepArtifactIDs {
		args = append(args, id)
	}
	_, err := d.ExecContext(ctx,
		`UPDATE migration_artifacts SET available = 0, integrity_status = 'unavailable', updated_at = CURRENT_TIMESTAMP
		 WHERE set_id = ? AND id NOT IN (`+placeholders+`)`,
		args...,
	)
	return err
}

// UpdateMigrationArtifactIntegrity persists verification state transitions for a single artifact.
func (d *DB) UpdateMigrationArtifactIntegrity(
	ctx context.Context,
	id int64,
	status string,
	integrityErr string,
	available bool,
	verifiedAt *time.Time,
	warningsJSON string,
) error {
	if strings.TrimSpace(warningsJSON) != "" {
		_, err := d.ExecContext(ctx,
			`UPDATE migration_artifacts
			 SET integrity_status = ?, integrity_error = ?, available = ?, verified_at = ?, warnings_json = ?, updated_at = CURRENT_TIMESTAMP
			 WHERE id = ?`,
			status, integrityErr, available, verifiedAt, warningsJSON, id,
		)
		if err != nil {
			return fmt.Errorf("update migration artifact integrity: %w", err)
		}
		return nil
	}
	_, err := d.ExecContext(ctx,
		`UPDATE migration_artifacts
		 SET integrity_status = ?, integrity_error = ?, available = ?, verified_at = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		status, integrityErr, available, verifiedAt, id,
	)
	if err != nil {
		return fmt.Errorf("update migration artifact integrity: %w", err)
	}
	return nil
}

// Reviews (used by #761).

const selectMigrationReview = `SELECT id, session_id, schedule_key, review_key, category,
	title, description, resolution, resolved_at, created_at, updated_at
	FROM migration_reviews`

func scanMigrationReview(row interface{ Scan(...any) error }) (MigrationReview, error) {
	var r MigrationReview
	err := row.Scan(
		&r.ID, &r.SessionID, &r.ScheduleKey, &r.ReviewKey, &r.Category,
		&r.Title, &r.Description, &r.Resolution, &r.ResolvedAt, &r.CreatedAt, &r.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return r, ErrNotFound
	}
	return r, err
}

func (d *DB) UpsertMigrationReview(ctx context.Context, r MigrationReview) (MigrationReview, error) {
	if strings.TrimSpace(r.Resolution) == "" {
		r.Resolution = "pending"
	}
	_, err := d.ExecContext(ctx,
		`INSERT INTO migration_reviews (
			session_id, schedule_key, review_key, category, title, description, resolution, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, schedule_key, review_key) DO UPDATE SET
			category = excluded.category,
			title = excluded.title,
			description = excluded.description,
			updated_at = CURRENT_TIMESTAMP`,
		r.SessionID, r.ScheduleKey, r.ReviewKey, r.Category, r.Title, r.Description, r.Resolution, r.ResolvedAt,
	)
	if err != nil {
		return MigrationReview{}, fmt.Errorf("upsert migration review: %w", err)
	}
	return scanMigrationReview(d.QueryRowContext(ctx,
		selectMigrationReview+` WHERE session_id = ? AND schedule_key = ? AND review_key = ?`,
		r.SessionID, r.ScheduleKey, r.ReviewKey,
	))
}

func (d *DB) ListMigrationReviews(ctx context.Context, sessionID int64) ([]MigrationReview, error) {
	rows, err := d.QueryContext(ctx, selectMigrationReview+` WHERE session_id = ? ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list migration reviews: %w", err)
	}
	defer rows.Close()
	var out []MigrationReview
	for rows.Next() {
		r, err := scanMigrationReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) UpdateMigrationReviewResolution(ctx context.Context, id int64, resolution string, resolvedAt *time.Time) error {
	_, err := d.ExecContext(ctx,
		`UPDATE migration_reviews SET resolution = ?, resolved_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		resolution, resolvedAt, id,
	)
	return err
}

// Validations (used by #763).

const selectMigrationValidation = `SELECT id, session_id, schedule_key, production_job_id,
	backup_run_id, restore_run_id, automated_checks_json, app_health_checklist_json,
	app_health_confirmed_at, status, created_at, updated_at
	FROM migration_validations`

func scanMigrationValidation(row interface{ Scan(...any) error }) (MigrationValidation, error) {
	var v MigrationValidation
	err := row.Scan(
		&v.ID, &v.SessionID, &v.ScheduleKey, &v.ProductionJobID,
		&v.BackupRunID, &v.RestoreRunID, &v.AutomatedChecksJSON, &v.AppHealthChecklistJSON,
		&v.AppHealthConfirmedAt, &v.Status, &v.CreatedAt, &v.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return v, ErrNotFound
	}
	return v, err
}

func (d *DB) CreateMigrationValidation(ctx context.Context, v MigrationValidation) (MigrationValidation, error) {
	v.AutomatedChecksJSON = defaultJSON(v.AutomatedChecksJSON, "{}")
	v.AppHealthChecklistJSON = defaultJSON(v.AppHealthChecklistJSON, "[]")
	if strings.TrimSpace(v.Status) == "" {
		v.Status = "pending"
	}
	res, err := d.ExecContext(ctx,
		`INSERT INTO migration_validations (
			session_id, schedule_key, production_job_id, backup_run_id, restore_run_id,
			automated_checks_json, app_health_checklist_json, app_health_confirmed_at, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.SessionID, v.ScheduleKey, v.ProductionJobID, v.BackupRunID, v.RestoreRunID,
		v.AutomatedChecksJSON, v.AppHealthChecklistJSON, v.AppHealthConfirmedAt, v.Status,
	)
	if err != nil {
		return MigrationValidation{}, fmt.Errorf("create migration validation: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return MigrationValidation{}, err
	}
	return scanMigrationValidation(d.QueryRowContext(ctx, selectMigrationValidation+` WHERE id = ?`, id))
}

func (d *DB) ListMigrationValidations(ctx context.Context, sessionID int64) ([]MigrationValidation, error) {
	rows, err := d.QueryContext(ctx, selectMigrationValidation+` WHERE session_id = ? ORDER BY id DESC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list migration validations: %w", err)
	}
	defer rows.Close()
	var out []MigrationValidation
	for rows.Next() {
		v, err := scanMigrationValidation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (d *DB) UpdateMigrationValidation(ctx context.Context, v MigrationValidation) error {
	v.AutomatedChecksJSON = defaultJSON(v.AutomatedChecksJSON, "{}")
	v.AppHealthChecklistJSON = defaultJSON(v.AppHealthChecklistJSON, "[]")
	_, err := d.ExecContext(ctx,
		`UPDATE migration_validations
		 SET production_job_id=?, backup_run_id=?, restore_run_id=?,
		     automated_checks_json=?, app_health_checklist_json=?,
		     app_health_confirmed_at=?, status=?, updated_at=CURRENT_TIMESTAMP
		 WHERE id=?`,
		v.ProductionJobID, v.BackupRunID, v.RestoreRunID,
		v.AutomatedChecksJSON, v.AppHealthChecklistJSON,
		v.AppHealthConfirmedAt, v.Status, v.ID,
	)
	return err
}

// In-place approvals (used by #764).

const selectMigrationInPlaceApproval = `SELECT id, session_id, artifact_id, plan_hash, plan_json,
	approved_by, approved_at, consumed_at, expires_at, created_at
	FROM migration_inplace_approvals`

func scanMigrationInPlaceApproval(row interface{ Scan(...any) error }) (MigrationInPlaceApproval, error) {
	var a MigrationInPlaceApproval
	err := row.Scan(
		&a.ID, &a.SessionID, &a.ArtifactID, &a.PlanHash, &a.PlanJSON,
		&a.ApprovedBy, &a.ApprovedAt, &a.ConsumedAt, &a.ExpiresAt, &a.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return a, ErrNotFound
	}
	return a, err
}

func (d *DB) CreateMigrationInPlaceApproval(ctx context.Context, a MigrationInPlaceApproval) (MigrationInPlaceApproval, error) {
	a.PlanJSON = defaultJSON(a.PlanJSON, "{}")
	res, err := d.ExecContext(ctx,
		`INSERT INTO migration_inplace_approvals (
			session_id, artifact_id, plan_hash, plan_json, approved_by, approved_at, consumed_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.SessionID, a.ArtifactID, a.PlanHash, a.PlanJSON, a.ApprovedBy, a.ApprovedAt, a.ConsumedAt, a.ExpiresAt,
	)
	if err != nil {
		return MigrationInPlaceApproval{}, fmt.Errorf("create migration inplace approval: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return MigrationInPlaceApproval{}, err
	}
	return d.GetMigrationInPlaceApproval(ctx, id)
}

func (d *DB) GetMigrationInPlaceApproval(ctx context.Context, id int64) (MigrationInPlaceApproval, error) {
	return scanMigrationInPlaceApproval(d.QueryRowContext(ctx, selectMigrationInPlaceApproval+` WHERE id = ?`, id))
}

func (d *DB) ListMigrationInPlaceApprovals(ctx context.Context, sessionID int64) ([]MigrationInPlaceApproval, error) {
	rows, err := d.QueryContext(ctx, selectMigrationInPlaceApproval+` WHERE session_id = ? ORDER BY id DESC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list migration inplace approvals: %w", err)
	}
	defer rows.Close()
	var out []MigrationInPlaceApproval
	for rows.Next() {
		a, err := scanMigrationInPlaceApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (d *DB) ConsumeMigrationInPlaceApproval(ctx context.Context, id int64, consumedAt time.Time) error {
	res, err := d.ExecContext(ctx,
		`UPDATE migration_inplace_approvals SET consumed_at = ? WHERE id = ? AND consumed_at IS NULL`,
		consumedAt, id,
	)
	if err != nil {
		return fmt.Errorf("consume migration inplace approval: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("consume migration inplace approval rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateMigrationScheduleLegacyJob links a migration schedule to its durable
// Legacy History Job and records the resolved name.
func (d *DB) UpdateMigrationScheduleLegacyJob(ctx context.Context, sessionID int64, scheduleKey string, legacyJobID int64, proposedLegacyName string) error {
	_, err := d.ExecContext(ctx,
		`UPDATE migration_schedules
		 SET legacy_job_id = ?,
		     proposed_legacy_job_name = CASE WHEN ? != '' THEN ? ELSE proposed_legacy_job_name END,
		     updated_at = CURRENT_TIMESTAMP
		 WHERE session_id = ? AND schedule_key = ?`,
		legacyJobID, proposedLegacyName, proposedLegacyName, sessionID, scheduleKey,
	)
	if err != nil {
		return fmt.Errorf("update migration schedule legacy job: %w", err)
	}
	return nil
}

// UpdateMigrationSetImportedRestorePoint links a migration set to its imported
// legacy Restore Point.
func (d *DB) UpdateMigrationSetImportedRestorePoint(ctx context.Context, setID, rpID int64) error {
	_, err := d.ExecContext(ctx,
		`UPDATE migration_sets
		 SET imported_restore_point_id = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		rpID, setID,
	)
	if err != nil {
		return fmt.Errorf("update migration set imported restore point: %w", err)
	}
	return nil
}

// CreateLegacyRestorePoint transactionally records an imported JobRun and its
// explicitly sourced legacy RestorePoint with the original backup timestamp.
func (d *DB) CreateLegacyRestorePoint(ctx context.Context, run JobRun, rp RestorePoint, ts time.Time) (runID, rpID int64, err error) {
	runType := run.RunType
	if runType == "" {
		runType = "backup"
	}
	if run.Status == "" {
		run.Status = JobRunStatusImported
	}
	if run.BackupType == "" {
		run.BackupType = "full"
	}
	if rp.BackupType == "" {
		rp.BackupType = "full"
	}
	if rp.JobID == 0 {
		rp.JobID = run.JobID
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	at := ts.UTC().Format("2006-01-02 15:04:05")

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("create legacy restore point: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	runRes, err := tx.ExecContext(ctx,
		`INSERT INTO job_runs (job_id, status, backup_type, run_type, items_total,
			items_done, items_failed, size_bytes, started_at, completed_at,
			retry_of_run_id, retry_attempt)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.JobID, run.Status, run.BackupType, runType, run.ItemsTotal,
		run.ItemsDone, run.ItemsFailed, run.SizeBytes, at, at,
		run.RetryOfRunID, run.RetryAttempt,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("create legacy restore point: insert job_run: %w", err)
	}
	runID, err = runRes.LastInsertId()
	if err != nil {
		return 0, 0, fmt.Errorf("create legacy restore point: job_run id: %w", err)
	}

	rpRes, err := tx.ExecContext(ctx,
		`INSERT INTO restore_points (
			job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata, size_bytes,
			parent_restore_point_id, source_id, legacy_source, legacy_set_id,
			legacy_available, created_at
		) VALUES (?, ?, COALESCE((SELECT storage_dest_id FROM jobs WHERE id = ?), 0), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, rp.JobID, rp.JobID, rp.BackupType, rp.StoragePath, rp.Metadata, rp.SizeBytes,
		rp.ParentRestorePointID, rp.SourceID, rp.LegacySource, rp.LegacySetID,
		rp.LegacyAvailable, at,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("create legacy restore point: insert restore_point: %w", err)
	}
	rpID, err = rpRes.LastInsertId()
	if err != nil {
		return 0, 0, fmt.Errorf("create legacy restore point: restore_point id: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("create legacy restore point: commit: %w", err)
	}
	return runID, rpID, nil
}

// ImportLegacySetAtomic atomically creates (or reuses) the imported JobRun and
// legacy RestorePoint for a migration_sets row and links imported_restore_point_id
// in a single transaction so crashes, cancellations, or concurrent imports never
// duplicate legacy Restore Points.
func (d *DB) ImportLegacySetAtomic(ctx context.Context, setID int64, run JobRun, rp RestorePoint, ts time.Time) (runID, rpID int64, reused bool, err error) {
	runType := run.RunType
	if runType == "" {
		runType = "backup"
	}
	if run.Status == "" {
		run.Status = JobRunStatusImported
	}
	if run.BackupType == "" {
		run.BackupType = "full"
	}
	if rp.BackupType == "" {
		rp.BackupType = "full"
	}
	if rp.JobID == 0 {
		rp.JobID = run.JobID
	}
	if rp.LegacySetID == 0 {
		rp.LegacySetID = setID
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	at := ts.UTC().Format("2006-01-02 15:04:05")

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, false, fmt.Errorf("import legacy set: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	if setID > 0 {
		var existingRPID, existingRunID int64
		scanErr := tx.QueryRowContext(ctx,
			`SELECT id, job_run_id FROM restore_points WHERE legacy_set_id = ? LIMIT 1`,
			setID,
		).Scan(&existingRPID, &existingRunID)
		if scanErr == nil {
			if _, err := tx.ExecContext(ctx,
				`UPDATE restore_points
				 SET metadata = ?, size_bytes = ?, legacy_available = ?
				 WHERE id = ?`,
				rp.Metadata, rp.SizeBytes, rp.LegacyAvailable, existingRPID,
			); err != nil {
				return 0, 0, false, fmt.Errorf("import legacy set: update existing restore point: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE migration_sets SET imported_restore_point_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
				existingRPID, setID,
			); err != nil {
				return 0, 0, false, fmt.Errorf("import legacy set: link existing restore point: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return 0, 0, false, fmt.Errorf("import legacy set: commit reuse: %w", err)
			}
			return existingRunID, existingRPID, true, nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return 0, 0, false, fmt.Errorf("import legacy set: check existing restore point: %w", scanErr)
		}
	}

	runRes, err := tx.ExecContext(ctx,
		`INSERT INTO job_runs (job_id, status, backup_type, run_type, items_total,
			items_done, items_failed, size_bytes, started_at, completed_at,
			retry_of_run_id, retry_attempt)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.JobID, run.Status, run.BackupType, runType, run.ItemsTotal,
		run.ItemsDone, run.ItemsFailed, run.SizeBytes, at, at,
		run.RetryOfRunID, run.RetryAttempt,
	)
	if err != nil {
		return 0, 0, false, fmt.Errorf("import legacy set: insert job_run: %w", err)
	}
	runID, err = runRes.LastInsertId()
	if err != nil {
		return 0, 0, false, fmt.Errorf("import legacy set: job_run id: %w", err)
	}

	rpRes, err := tx.ExecContext(ctx,
		`INSERT INTO restore_points (
			job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata, size_bytes,
			parent_restore_point_id, source_id, legacy_source, legacy_set_id,
			legacy_available, created_at
		) VALUES (?, ?, COALESCE((SELECT storage_dest_id FROM jobs WHERE id = ?), 0), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, rp.JobID, rp.JobID, rp.BackupType, rp.StoragePath, rp.Metadata, rp.SizeBytes,
		rp.ParentRestorePointID, rp.SourceID, rp.LegacySource, rp.LegacySetID,
		rp.LegacyAvailable, at,
	)
	if err != nil {
		return 0, 0, false, fmt.Errorf("import legacy set: insert restore_point: %w", err)
	}
	rpID, err = rpRes.LastInsertId()
	if err != nil {
		return 0, 0, false, fmt.Errorf("import legacy set: restore_point id: %w", err)
	}

	if setID > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE migration_sets SET imported_restore_point_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			rpID, setID,
		); err != nil {
			return 0, 0, false, fmt.Errorf("import legacy set: update migration_sets: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, false, fmt.Errorf("import legacy set: commit: %w", err)
	}
	return runID, rpID, false, nil
}

// UpdateRestorePointLegacyMetadata updates the metadata, size, and availability
// of an existing imported legacy Restore Point without duplicating it.
func (d *DB) UpdateRestorePointLegacyMetadata(ctx context.Context, rpID int64, metadata string, sizeBytes int64, available bool) error {
	_, err := d.ExecContext(ctx,
		`UPDATE restore_points
		 SET metadata = ?, size_bytes = ?, legacy_available = ?
		 WHERE id = ?`,
		metadata, sizeBytes, available, rpID,
	)
	if err != nil {
		return fmt.Errorf("update legacy restore point metadata: %w", err)
	}
	return nil
}

// SyncLegacyRestorePointsAvailability synchronizes restore_points.legacy_available
// with migration_sets.available for all imported sets in a session. Source loss
// marks legacy restore points unavailable without deleting records; reconnection
// restores availability.
func (d *DB) SyncLegacyRestorePointsAvailability(ctx context.Context, sessionID int64) error {
	_, err := d.ExecContext(ctx,
		`UPDATE restore_points
		 SET legacy_available = (
			SELECT ms.available FROM migration_sets ms
			WHERE ms.id = restore_points.legacy_set_id AND ms.session_id = ?
		 )
		 WHERE legacy_set_id IN (
			SELECT id FROM migration_sets WHERE session_id = ? AND imported_restore_point_id != 0
		 )`,
		sessionID, sessionID,
	)
	if err != nil {
		return fmt.Errorf("sync legacy restore points availability: %w", err)
	}
	return nil
}

// RepairSetTxParams specifies the atomic database mutations for upgrading
// old-importer RestorePoint rows belonging to a single ab_* set into the
// ADR 0011 Legacy History Job + MigrationSet model.
type RepairSetTxParams struct {
	SessionID             int64
	SetID                 int64
	SetName               string
	LegacyJobID           int64
	ExistingCanonicalRPID int64
	OldRestorePointIDs    []int64
	TouchedOldJobIDs      []int64
	Metadata              string
	SizeBytes             int64
	Available             bool
	ItemsTotal            int
	ItemsDone             int
	ItemsFailed           int
	Timestamp             time.Time
}

// RepairSetTxResult reports the outcome of RepairLegacyRestorePointSetTx.
type RepairSetTxResult struct {
	CanonicalRestorePointID int64
	ReusedCanonical         bool
	ConsolidatedCount       int
	RetiredOldJobIDs        []int64
}

// RepairLegacyRestorePointSetTx atomically upgrades eligible old-importer
// RestorePoint rows for a single ab_* set into one canonical set-level Legacy
// Restore Point linked to its MigrationSet and Legacy History Job. Any failure
// rolls back the entire set transaction without partial mutations.
func (d *DB) RepairLegacyRestorePointSetTx(ctx context.Context, params RepairSetTxParams) (RepairSetTxResult, error) {
	if len(params.OldRestorePointIDs) == 0 {
		return RepairSetTxResult{}, fmt.Errorf("repair legacy set: at least one restore point ID is required")
	}
	if params.LegacyJobID == 0 || params.SetID == 0 {
		return RepairSetTxResult{}, fmt.Errorf("repair legacy set: legacy job ID and set ID are required")
	}
	ts := params.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	at := ts.UTC().Format("2006-01-02 15:04:05")

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return RepairSetTxResult{}, fmt.Errorf("repair legacy set: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	var res RepairSetTxResult
	var redundantIDs []int64

	if params.ExistingCanonicalRPID != 0 {
		var existingJobID int64
		if err := tx.QueryRowContext(ctx, `SELECT job_id FROM restore_points WHERE id = ?`, params.ExistingCanonicalRPID).Scan(&existingJobID); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: lookup canonical restore point %d: %w", params.ExistingCanonicalRPID, err)
		}
		if existingJobID != params.LegacyJobID {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: canonical restore point %d belongs to job %d, expected %d", params.ExistingCanonicalRPID, existingJobID, params.LegacyJobID)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE restore_points SET metadata = ?, size_bytes = ?, legacy_available = ? WHERE id = ?`,
			params.Metadata, params.SizeBytes, params.Available, params.ExistingCanonicalRPID,
		); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: update canonical restore point: %w", err)
		}
		res.CanonicalRestorePointID = params.ExistingCanonicalRPID
		res.ReusedCanonical = true
		for _, id := range params.OldRestorePointIDs {
			if id != params.ExistingCanonicalRPID {
				redundantIDs = append(redundantIDs, id)
			}
		}
	} else {
		canonicalID := params.OldRestorePointIDs[0]
		redundantIDs = params.OldRestorePointIDs[1:]

		var runID int64
		if err := tx.QueryRowContext(ctx, `SELECT job_run_id FROM restore_points WHERE id = ?`, canonicalID).Scan(&runID); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: lookup restore point %d: %w", canonicalID, err)
		}
		if runID > 0 {
			if _, err := tx.ExecContext(ctx,
				`UPDATE job_runs
				 SET job_id = ?, status = ?, backup_type = 'full', run_type = 'backup',
				     items_total = ?, items_done = ?, items_failed = ?, size_bytes = ?,
				     started_at = ?, completed_at = ?
				 WHERE id = ?`,
				params.LegacyJobID, JobRunStatusImported,
				params.ItemsTotal, params.ItemsDone, params.ItemsFailed, params.SizeBytes,
				at, at, runID,
			); err != nil {
				return RepairSetTxResult{}, fmt.Errorf("repair legacy set: update job_run %d: %w", runID, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE restore_points
			 SET job_id = ?, backup_type = 'full', storage_path = ?, metadata = ?,
			     size_bytes = ?, legacy_source = 'appdata.backup', legacy_set_id = ?,
			     legacy_available = ?, created_at = ?
			 WHERE id = ?`,
			params.LegacyJobID, params.SetName, params.Metadata,
			params.SizeBytes, params.SetID, params.Available, at, canonicalID,
		); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: update restore_point %d: %w", canonicalID, err)
		}
		res.CanonicalRestorePointID = canonicalID
	}

	for _, rid := range redundantIDs {
		var runID int64
		if err := tx.QueryRowContext(ctx, `SELECT job_run_id FROM restore_points WHERE id = ?`, rid).Scan(&runID); err != nil {
			if err == sql.ErrNoRows {
				continue
			}
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: lookup sibling restore point %d: %w", rid, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM restore_points WHERE id = ?`, rid); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: consolidate sibling restore point %d: %w", rid, err)
		}
		if runID > 0 {
			var refs int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_points WHERE job_run_id = ?`, runID).Scan(&refs); err != nil {
				return RepairSetTxResult{}, fmt.Errorf("repair legacy set: count run refs %d: %w", runID, err)
			}
			if refs == 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM job_runs WHERE id = ? AND status = ?`, runID, JobRunStatusImported); err != nil {
					return RepairSetTxResult{}, fmt.Errorf("repair legacy set: cleanup synthetic run %d: %w", runID, err)
				}
			}
		}
		res.ConsolidatedCount++
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE migration_sets SET imported_restore_point_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		res.CanonicalRestorePointID, params.SetID,
	); err != nil {
		return RepairSetTxResult{}, fmt.Errorf("repair legacy set: link migration_set %d: %w", params.SetID, err)
	}

	retiredNote := fmt.Sprintf("Retired previous AppData Backup import job — history repaired into Migration Session #%d", params.SessionID)
	seenOld := make(map[int64]struct{}, len(params.TouchedOldJobIDs))
	for _, oldJobID := range params.TouchedOldJobIDs {
		if oldJobID == 0 || oldJobID == params.LegacyJobID {
			continue
		}
		if _, dup := seenOld[oldJobID]; dup {
			continue
		}
		seenOld[oldJobID] = struct{}{}

		var remainingRPs, nonImportedRuns int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM restore_points WHERE job_id = ?`, oldJobID).Scan(&remainingRPs); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: count remaining RPs for job %d: %w", oldJobID, err)
		}
		if remainingRPs > 0 {
			continue
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_runs WHERE job_id = ? AND status != ?`, oldJobID, JobRunStatusImported).Scan(&nonImportedRuns); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: count runs for job %d: %w", oldJobID, err)
		}
		if nonImportedRuns > 0 {
			continue
		}
		var enabled bool
		var sched, verifySched, fullSched, jobKind, desc string
		if err := tx.QueryRowContext(ctx,
			`SELECT enabled, schedule, verify_schedule, full_backup_schedule, job_kind, description FROM jobs WHERE id = ?`,
			oldJobID,
		).Scan(&enabled, &sched, &verifySched, &fullSched, &jobKind, &desc); err != nil {
			if err == sql.ErrNoRows {
				continue
			}
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: inspect old job %d: %w", oldJobID, err)
		}
		if enabled || sched != "" || verifySched != "" || fullSched != "" || jobKind == JobKindLegacyHistory {
			continue
		}
		newDesc := desc
		if !strings.Contains(newDesc, retiredNote) {
			if strings.TrimSpace(newDesc) == "" {
				newDesc = retiredNote
			} else {
				newDesc = strings.TrimSpace(newDesc) + " (" + retiredNote + ")"
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET description = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, newDesc, oldJobID); err != nil {
			return RepairSetTxResult{}, fmt.Errorf("repair legacy set: mark retired job %d: %w", oldJobID, err)
		}
		res.RetiredOldJobIDs = append(res.RetiredOldJobIDs, oldJobID)
	}

	if err := tx.Commit(); err != nil {
		return RepairSetTxResult{}, fmt.Errorf("repair legacy set: commit: %w", err)
	}
	return res, nil
}

// ErrNotImportedHistory is returned when RemoveImportedHistory is invoked for a
// Job whose job_kind is not legacy_history.
var ErrNotImportedHistory = errors.New("job is not an imported history job")

// RemoveImportedHistoryResult summarizes the database records removed by
// RemoveImportedHistory. No files on disk are ever touched.
type RemoveImportedHistoryResult struct {
	JobID                  int64  `json:"job_id"`
	JobName                string `json:"job_name"`
	RemovedRestorePoints   int64  `json:"removed_restore_points"`
	RemovedDestinationID   int64  `json:"removed_destination_id,omitempty"`
	RemovedDestinationName string `json:"removed_destination_name,omitempty"`
	ClearedSchedules       int64  `json:"cleared_schedules"`
	ClearedSets            int64  `json:"cleared_sets"`
}

// RemoveImportedHistory atomically removes a read-only Imported History Job
// (job_kind = 'legacy_history'), its imported Restore Point rows (and cascaded
// synthetic runs), clears migration_schedules.legacy_job_id and
// migration_sets.imported_restore_point_id links, and removes the associated
// read-only legacy StorageDestination when no other job, mount session, or
// replication source references it. Strictly DB-only; never touches disk.
func (d *DB) RemoveImportedHistory(ctx context.Context, jobID int64) (RemoveImportedHistoryResult, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		jobName       string
		jobKind       string
		storageDestID sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT name, COALESCE(job_kind, ''), storage_dest_id FROM jobs WHERE id = ?`,
		jobID,
	).Scan(&jobName, &jobKind, &storageDestID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RemoveImportedHistoryResult{}, ErrNotFound
		}
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: lookup job %d: %w", jobID, err)
	}
	if jobKind != JobKindLegacyHistory {
		return RemoveImportedHistoryResult{}, ErrNotImportedHistory
	}

	res := RemoveImportedHistoryResult{
		JobID:   jobID,
		JobName: jobName,
	}

	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM restore_points WHERE job_id = ?`,
		jobID,
	).Scan(&res.RemovedRestorePoints); err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: count restore points for job %d: %w", jobID, err)
	}

	clearedSetsRes, err := tx.ExecContext(ctx,
		`UPDATE migration_sets
		 SET imported_restore_point_id = 0, updated_at = CURRENT_TIMESTAMP
		 WHERE imported_restore_point_id IN (SELECT id FROM restore_points WHERE job_id = ?)`,
		jobID,
	)
	if err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: clear migration sets for job %d: %w", jobID, err)
	}
	res.ClearedSets, _ = clearedSetsRes.RowsAffected()

	clearedSchedsRes, err := tx.ExecContext(ctx,
		`UPDATE migration_schedules
		 SET legacy_job_id = 0, updated_at = CURRENT_TIMESTAMP
		 WHERE legacy_job_id = ?`,
		jobID,
	)
	if err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: clear migration schedules for job %d: %w", jobID, err)
	}
	res.ClearedSchedules, _ = clearedSchedsRes.RowsAffected()

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM jobs WHERE id = ? AND job_kind = ?`,
		jobID, JobKindLegacyHistory,
	); err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: delete job %d: %w", jobID, err)
	}

	if storageDestID.Valid && storageDestID.Int64 > 0 {
		destID := storageDestID.Int64
		var (
			destName        string
			readOnly        int
			migrationSource string
		)
		err := tx.QueryRowContext(ctx,
			`SELECT name, COALESCE(read_only, 0), COALESCE(migration_source, '') FROM storage_destinations WHERE id = ?`,
			destID,
		).Scan(&destName, &readOnly, &migrationSource)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: lookup destination %d: %w", destID, err)
		}
		if err == nil && (readOnly != 0 || migrationSource != "") {
			var remainingRefs int64
			if err := tx.QueryRowContext(ctx,
				`SELECT
					(SELECT COUNT(*) FROM jobs WHERE storage_dest_id = ?) +
					(SELECT COUNT(*) FROM job_destinations WHERE storage_dest_id = ?) +
					(SELECT COUNT(*) FROM replication_sources WHERE storage_dest_id = ?) +
					(SELECT COUNT(*) FROM mount_sessions WHERE storage_dest_id = ?)`,
				destID, destID, destID, destID,
			).Scan(&remainingRefs); err != nil {
				return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: count destination %d refs: %w", destID, err)
			}
			if remainingRefs == 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM storage_destinations WHERE id = ?`, destID); err != nil {
					return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: delete destination %d: %w", destID, err)
				}
				res.RemovedDestinationID = destID
				res.RemovedDestinationName = destName
			}
		}
	}

	if err := resolveOrphanAnomalies(ctx, tx); err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return RemoveImportedHistoryResult{}, fmt.Errorf("remove imported history: commit: %w", err)
	}
	return res, nil
}

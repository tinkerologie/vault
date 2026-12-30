package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/notifyevents"
)

const schema = `
CREATE TABLE IF NOT EXISTS storage_destinations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE,
	type TEXT NOT NULL,
	config TEXT NOT NULL DEFAULT '{}',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE,
	description TEXT DEFAULT '',
	enabled INTEGER DEFAULT 1,
	schedule TEXT DEFAULT '',
	backup_type_chain TEXT DEFAULT 'full',
	retention_count INTEGER DEFAULT 7,
	retention_days INTEGER DEFAULT 30,
	compression TEXT DEFAULT 'zstd',
	compression_level TEXT DEFAULT '',
	container_mode TEXT DEFAULT 'one_by_one',
	vm_mode TEXT DEFAULT 'snapshot',
	pre_script TEXT DEFAULT '',
	post_script TEXT DEFAULT '',
	notify_on TEXT DEFAULT 'failure',
	verify_backup INTEGER DEFAULT 1,
	storage_dest_id INTEGER REFERENCES storage_destinations(id),
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS job_items (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	item_type TEXT NOT NULL,
	item_name TEXT NOT NULL,
	item_id TEXT NOT NULL,
	settings TEXT DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS job_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	status TEXT NOT NULL DEFAULT 'running',
	backup_type TEXT NOT NULL,
	started_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	completed_at DATETIME,
	log TEXT DEFAULT '',
	items_total INTEGER DEFAULT 0,
	items_done INTEGER DEFAULT 0,
	items_failed INTEGER DEFAULT 0,
	size_bytes INTEGER DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_job_runs_job_started ON job_runs(job_id, started_at DESC);

CREATE TABLE IF NOT EXISTS restore_points (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	job_run_id INTEGER NOT NULL REFERENCES job_runs(id) ON DELETE CASCADE,
	job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	backup_type TEXT NOT NULL,
	storage_path TEXT NOT NULL,
	metadata TEXT DEFAULT '{}',
	size_bytes INTEGER DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_restore_points_job_created ON restore_points(job_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS assistant_keys (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    key_digest TEXT NOT NULL UNIQUE,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Requests survive deletion of the key, Job, and Restore Point they refer to.
CREATE TABLE IF NOT EXISTS restore_requests (
    id TEXT PRIMARY KEY,
    owner_digest TEXT NOT NULL,
    requester_name TEXT NOT NULL,
    operation TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    terminal_at INTEGER,
    terminal_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_restore_requests_owner ON restore_requests(owner_digest, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_restore_requests_owner_pending ON restore_requests(owner_digest, expires_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_restore_requests_due ON restore_requests(status, expires_at);
CREATE INDEX IF NOT EXISTS idx_restore_requests_history ON restore_requests(status, created_at DESC, id DESC);

-- Keep the approval and historical run ID when a Job is explicitly deleted.
CREATE TABLE IF NOT EXISTS restore_request_approvals (
    request_id TEXT PRIMARY KEY REFERENCES restore_requests(id) ON DELETE CASCADE,
    run_id INTEGER NOT NULL UNIQUE,
    approved_at INTEGER NOT NULL,
    operator_name TEXT NOT NULL,
    review_digest TEXT NOT NULL
);


CREATE TABLE IF NOT EXISTS activity_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	level TEXT NOT NULL DEFAULT 'info',
	category TEXT NOT NULL DEFAULT 'system',
	message TEXT NOT NULL,
	details TEXT DEFAULT '',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_activity_log_ts ON activity_log(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_activity_log_cat ON activity_log(category);

CREATE TABLE IF NOT EXISTS run_log_entries (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id INTEGER NOT NULL REFERENCES job_runs(id) ON DELETE CASCADE,
	ts DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	level TEXT NOT NULL DEFAULT 'info',
	message TEXT NOT NULL,
	data TEXT DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_run_log_entries_run ON run_log_entries(run_id, id);

CREATE TABLE IF NOT EXISTS verify_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	restore_point_id INTEGER NOT NULL REFERENCES restore_points(id) ON DELETE CASCADE,
	mode TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'running',
	files_checked INTEGER NOT NULL DEFAULT 0,
	files_failed INTEGER NOT NULL DEFAULT 0,
	bytes_read INTEGER NOT NULL DEFAULT 0,
	started_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	completed_at DATETIME,
	error_summary TEXT DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_verify_runs_point_started ON verify_runs(restore_point_id, started_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS replication_sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE,
	url TEXT NOT NULL,
	storage_dest_id INTEGER REFERENCES storage_destinations(id),
	schedule TEXT DEFAULT '',
	enabled INTEGER DEFAULT 1,
	last_sync_at DATETIME,
	last_sync_status TEXT DEFAULT '',
	last_sync_error TEXT DEFAULT '',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS dedup_gc_runs (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	storage_id       INTEGER NOT NULL,
	started_at       DATETIME NOT NULL,
	completed_at     DATETIME NOT NULL,
	reachable        INTEGER NOT NULL DEFAULT 0,
	freed_packs      INTEGER NOT NULL DEFAULT 0,
	freed_bytes      INTEGER NOT NULL DEFAULT 0,
	rewritable_bytes INTEGER NOT NULL DEFAULT 0,
	error_count      INTEGER NOT NULL DEFAULT 0,
	compacted_packs  INTEGER NOT NULL DEFAULT 0,
	reclaimed_bytes  INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY (storage_id) REFERENCES storage_destinations(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_dedup_gc_runs_storage ON dedup_gc_runs(storage_id, completed_at DESC);

CREATE TABLE IF NOT EXISTS mount_sessions (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id           INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	restore_point_id INTEGER REFERENCES restore_points(id) ON DELETE CASCADE,
	storage_dest_id  INTEGER NOT NULL REFERENCES storage_destinations(id),
	mount_path       TEXT NOT NULL,
	status           TEXT NOT NULL DEFAULT 'active',
	started_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
	stopped_at       DATETIME,
	last_activity_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	error            TEXT DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_mount_sessions_status ON mount_sessions(status);

CREATE TABLE IF NOT EXISTS anomalies (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	fingerprint     TEXT NOT NULL,
	detector        TEXT NOT NULL,
	severity        TEXT NOT NULL,
	scope_kind      TEXT NOT NULL,
	scope_id        INTEGER NOT NULL,
	metric          TEXT NOT NULL,
	observed        REAL NOT NULL,
	expected        REAL,
	deviation       REAL,
	job_run_id      INTEGER,
	summary         TEXT NOT NULL,
	details         TEXT NOT NULL DEFAULT '',
	state           TEXT NOT NULL,
	first_seen_at   DATETIME NOT NULL,
	last_seen_at    DATETIME NOT NULL,
	resolved_at     DATETIME,
	acknowledged_at DATETIME,
	ack_action      TEXT,
	ack_by          TEXT,
	ack_reason      TEXT,
	notified_at     DATETIME
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_anomalies_open_fingerprint ON anomalies(fingerprint) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS idx_anomalies_state_severity ON anomalies(state, severity, last_seen_at DESC);
CREATE INDEX IF NOT EXISTS idx_anomalies_scope ON anomalies(scope_kind, scope_id, last_seen_at DESC);
CREATE INDEX IF NOT EXISTS idx_anomalies_job_run ON anomalies(job_run_id) WHERE job_run_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS job_baselines (
	job_id          INTEGER PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
	sample_count    INTEGER NOT NULL,
	bytes_median    REAL NOT NULL,
	bytes_mad       REAL NOT NULL,
	duration_median REAL NOT NULL,
	duration_mad    REAL NOT NULL,
	failure_rate    REAL NOT NULL,
	updated_at      DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS destination_capacity_samples (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	dest_id     INTEGER NOT NULL REFERENCES storage_destinations(id) ON DELETE CASCADE,
	sampled_at  DATETIME NOT NULL,
	free_bytes  INTEGER NOT NULL,
	total_bytes INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_capacity_samples_dest_time ON destination_capacity_samples(dest_id, sampled_at DESC);

CREATE TABLE IF NOT EXISTS migration_sessions (
	id                      INTEGER PRIMARY KEY AUTOINCREMENT,
	source_identity         TEXT NOT NULL UNIQUE,
	source_kind             TEXT NOT NULL DEFAULT 'appdata.backup',
	config_path             TEXT NOT NULL DEFAULT '',
	status                  TEXT NOT NULL DEFAULT 'discovered',
	needs_attention         INTEGER NOT NULL DEFAULT 0,
	warnings_json           TEXT NOT NULL DEFAULT '[]',
	summary_json            TEXT NOT NULL DEFAULT '{}',
	detected_schedules_json TEXT NOT NULL DEFAULT '[]',
	cutover_confirmed_at    DATETIME,
	created_at              DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at              DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS migration_schedules (
	id                           INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id                   INTEGER NOT NULL REFERENCES migration_sessions(id) ON DELETE CASCADE,
	schedule_key                 TEXT NOT NULL,
	source_root                  TEXT NOT NULL DEFAULT '',
	label                        TEXT NOT NULL DEFAULT '',
	legacy_job_id                INTEGER NOT NULL DEFAULT 0,
	production_job_id            INTEGER NOT NULL DEFAULT 0,
	production_dest_id           INTEGER NOT NULL DEFAULT 0,
	proposed_legacy_job_name     TEXT NOT NULL DEFAULT '',
	proposed_production_job_name TEXT NOT NULL DEFAULT '',
	proposed_dest_name           TEXT NOT NULL DEFAULT '',
	settings_summary_json        TEXT NOT NULL DEFAULT '{}',
	review_status                TEXT NOT NULL DEFAULT 'pending',
	validation_status            TEXT NOT NULL DEFAULT 'pending',
	readiness_status             TEXT NOT NULL DEFAULT 'not_ready',
	created_at                   DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at                   DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(session_id, schedule_key)
);

CREATE INDEX IF NOT EXISTS idx_migration_schedules_session ON migration_schedules(session_id);

CREATE TABLE IF NOT EXISTS migration_sets (
	id                        INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id                INTEGER NOT NULL REFERENCES migration_sessions(id) ON DELETE CASCADE,
	schedule_key              TEXT NOT NULL,
	set_name                  TEXT NOT NULL,
	set_path                  TEXT NOT NULL,
	original_timestamp        DATETIME,
	set_state                 TEXT NOT NULL DEFAULT 'unknown',
	flash_only                INTEGER NOT NULL DEFAULT 0,
	size_bytes                INTEGER NOT NULL DEFAULT 0,
	available                 INTEGER NOT NULL DEFAULT 1,
	imported_restore_point_id INTEGER NOT NULL DEFAULT 0,
	warnings_json             TEXT NOT NULL DEFAULT '[]',
	created_at                DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at                DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(session_id, schedule_key, set_name)
);

CREATE INDEX IF NOT EXISTS idx_migration_sets_session ON migration_sets(session_id, schedule_key);

CREATE TABLE IF NOT EXISTS migration_artifacts (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	set_id           INTEGER NOT NULL REFERENCES migration_sets(id) ON DELETE CASCADE,
	session_id       INTEGER NOT NULL REFERENCES migration_sessions(id) ON DELETE CASCADE,
	artifact_name    TEXT NOT NULL,
	artifact_type    TEXT NOT NULL DEFAULT 'unknown',
	container_name   TEXT NOT NULL DEFAULT '',
	compression      TEXT NOT NULL DEFAULT '',
	size_bytes       INTEGER NOT NULL DEFAULT 0,
	sha256_expected  TEXT NOT NULL DEFAULT '',
	integrity_status TEXT NOT NULL DEFAULT 'unchecked',
	integrity_error  TEXT NOT NULL DEFAULT '',
	available        INTEGER NOT NULL DEFAULT 1,
	supported        INTEGER NOT NULL DEFAULT 1,
	warnings_json    TEXT NOT NULL DEFAULT '[]',
	verified_at      DATETIME,
	created_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(set_id, artifact_name)
);

CREATE INDEX IF NOT EXISTS idx_migration_artifacts_session ON migration_artifacts(session_id, set_id);

CREATE TABLE IF NOT EXISTS migration_reviews (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id   INTEGER NOT NULL REFERENCES migration_sessions(id) ON DELETE CASCADE,
	schedule_key TEXT NOT NULL,
	review_key   TEXT NOT NULL,
	category     TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	description  TEXT NOT NULL DEFAULT '',
	resolution   TEXT NOT NULL DEFAULT 'pending',
	resolved_at  DATETIME,
	created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(session_id, schedule_key, review_key)
);

CREATE INDEX IF NOT EXISTS idx_migration_reviews_session ON migration_reviews(session_id, schedule_key);

CREATE TABLE IF NOT EXISTS migration_validations (
	id                        INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id                INTEGER NOT NULL REFERENCES migration_sessions(id) ON DELETE CASCADE,
	schedule_key              TEXT NOT NULL,
	production_job_id         INTEGER NOT NULL DEFAULT 0,
	backup_run_id             INTEGER NOT NULL DEFAULT 0,
	restore_run_id            INTEGER NOT NULL DEFAULT 0,
	automated_checks_json     TEXT NOT NULL DEFAULT '{}',
	app_health_checklist_json TEXT NOT NULL DEFAULT '[]',
	app_health_confirmed_at   DATETIME,
	status                    TEXT NOT NULL DEFAULT 'pending',
	created_at                DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at                DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_migration_validations_session ON migration_validations(session_id, schedule_key);

CREATE TABLE IF NOT EXISTS migration_inplace_approvals (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id  INTEGER NOT NULL REFERENCES migration_sessions(id) ON DELETE CASCADE,
	artifact_id INTEGER NOT NULL REFERENCES migration_artifacts(id) ON DELETE CASCADE,
	plan_hash   TEXT NOT NULL,
	plan_json   TEXT NOT NULL DEFAULT '{}',
	approved_by TEXT NOT NULL DEFAULT '',
	approved_at DATETIME,
	consumed_at DATETIME,
	expires_at  DATETIME,
	created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_migration_inplace_approvals_session ON migration_inplace_approvals(session_id, artifact_id);

CREATE TABLE IF NOT EXISTS ignored_items (
	item_type TEXT NOT NULL,
	item_name TEXT NOT NULL,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (item_type, item_name)
);

-- The first job or storage destination clears the auto_created_empty mark
-- (settingAutoCreatedEmpty), so a database the operator configures and then
-- empties is never mistaken for one the daemon started empty (#751).
CREATE TRIGGER IF NOT EXISTS clear_auto_created_empty_on_job AFTER INSERT ON jobs
BEGIN DELETE FROM settings WHERE key = 'auto_created_empty'; END;
CREATE TRIGGER IF NOT EXISTS clear_auto_created_empty_on_storage AFTER INSERT ON storage_destinations
BEGIN DELETE FROM settings WHERE key = 'auto_created_empty'; END;

-- Add verify_backup column if it does not exist.
-- SQLite does not support IF NOT EXISTS for ALTER TABLE, so we
-- attempt the ALTER in Go and silently ignore "duplicate column" errors.
`

// alterMigrations are idempotent ALTER TABLE statements for columns added
// after the initial schema. Errors (e.g. duplicate column) are expected.
var alterMigrations = []string{
	"ALTER TABLE restore_requests ADD COLUMN withdrawal_flush_after INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE assistant_keys ADD COLUMN restore_request_grant TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE jobs ADD COLUMN verify_backup INTEGER DEFAULT 1",
	"ALTER TABLE job_items ADD COLUMN sort_order INTEGER DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN encryption TEXT DEFAULT 'none'",
	"ALTER TABLE restore_points ADD COLUMN parent_restore_point_id INTEGER DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN vm_mode TEXT DEFAULT 'snapshot'",
	"ALTER TABLE jobs ADD COLUMN source_id INTEGER DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN compression_level TEXT DEFAULT ''",
	"ALTER TABLE restore_points ADD COLUMN source_id INTEGER DEFAULT 0",
	"ALTER TABLE job_runs ADD COLUMN run_type TEXT DEFAULT 'backup'",
	"ALTER TABLE job_runs ADD COLUMN stop_requested_at DATETIME",
	"ALTER TABLE job_runs ADD COLUMN stopped_by TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE replication_sources ADD COLUMN type TEXT DEFAULT 'remote_vault'",
	"ALTER TABLE replication_sources ADD COLUMN config TEXT DEFAULT '{}'",
	"ALTER TABLE jobs ADD COLUMN defer_remote_upload INTEGER DEFAULT 0",
	// Long-Term Retention (LTR) buckets. Each defaults to 0 meaning
	// "ignore this bucket". If any of the five is > 0 the runner uses the
	// LTR algorithm and ignores retention_count / retention_days.
	"ALTER TABLE jobs ADD COLUMN keep_latest INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN keep_daily INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN keep_weekly INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN keep_monthly INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN keep_yearly INTEGER NOT NULL DEFAULT 0",
	// Storage destination health tracking (Feature F). Refreshed by the
	// daily HealthChecker; surfaced in the UI as a per-destination badge.
	"ALTER TABLE storage_destinations ADD COLUMN last_health_check_at DATETIME",
	"ALTER TABLE storage_destinations ADD COLUMN last_health_check_status TEXT DEFAULT ''",
	"ALTER TABLE storage_destinations ADD COLUMN last_health_check_error TEXT DEFAULT ''",
	// Scheduled verification (Feature A). verify_schedule is a cron
	// expression; verify_mode is "quick" or "deep". Both empty means no
	// scheduled verification for that job.
	"ALTER TABLE jobs ADD COLUMN verify_schedule TEXT DEFAULT ''",
	"ALTER TABLE jobs ADD COLUMN verify_mode TEXT DEFAULT 'quick'",
	// Deduplication (Feature D). dedup_enabled toggles content-defined
	// chunking + pack-based storage on a destination. manifest_id holds
	// the SHA-256 (or similar) of the per-restore-point manifest blob;
	// NULL means the restore point is not dedup-backed.
	"ALTER TABLE storage_destinations ADD COLUMN dedup_enabled INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE restore_points       ADD COLUMN manifest_id   BLOB    DEFAULT NULL",
	// Resilience hardening (spec 2026-05-22) — additive schema.
	"ALTER TABLE jobs ADD COLUMN retry_max_override INTEGER DEFAULT NULL",
	"ALTER TABLE jobs ADD COLUMN retry_delays_override TEXT DEFAULT NULL",
	"ALTER TABLE job_runs ADD COLUMN retry_of_run_id INTEGER DEFAULT NULL",
	"ALTER TABLE job_runs ADD COLUMN retry_attempt INTEGER DEFAULT 0",
	"ALTER TABLE job_runs ADD COLUMN retry_next_at TIMESTAMP DEFAULT NULL",
	"ALTER TABLE storage_destinations ADD COLUMN consecutive_failures INTEGER DEFAULT 0",
	"ALTER TABLE storage_destinations ADD COLUMN breaker_state TEXT DEFAULT 'closed'",
	"ALTER TABLE storage_destinations ADD COLUMN breaker_opened_at TIMESTAMP DEFAULT NULL",
	"ALTER TABLE storage_destinations ADD COLUMN backup_database_enabled INTEGER DEFAULT 0",
	// Capacity probe (spec 2026-05-26): per-destination space accounting
	// refreshed daily alongside the health check. capacity_total_bytes == 0
	// means "quota unknown" (S3, generic WebDAV). capacity_source identifies
	// the probe method that produced the numbers (statfs, webdav-quota,
	// sftp-statvfs, smb-fsctl, s3-list-sum). capacity_error carries the most
	// recent probe failure for support reports; empty on success.
	"ALTER TABLE storage_destinations ADD COLUMN capacity_total_bytes INTEGER",
	"ALTER TABLE storage_destinations ADD COLUMN capacity_used_bytes  INTEGER",
	"ALTER TABLE storage_destinations ADD COLUMN capacity_free_bytes  INTEGER",
	"ALTER TABLE storage_destinations ADD COLUMN capacity_probed_at   TIMESTAMP",
	"ALTER TABLE storage_destinations ADD COLUMN capacity_source      TEXT DEFAULT ''",
	"ALTER TABLE storage_destinations ADD COLUMN capacity_error       TEXT DEFAULT ''",
	// Dedup GC compaction counters (Task 5). Added after initial dedup_gc_runs
	// table creation so existing on-disk DBs gain both columns automatically.
	"ALTER TABLE dedup_gc_runs ADD COLUMN compacted_packs INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE dedup_gc_runs ADD COLUMN reclaimed_bytes INTEGER NOT NULL DEFAULT 0",
	// Anomaly detection (2026-05-30): per-job and per-destination sensitivity
	// override. Empty string means "use the global anomaly_sensitivity_default".
	"ALTER TABLE jobs ADD COLUMN anomaly_sensitivity TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE storage_destinations ADD COLUMN anomaly_sensitivity TEXT NOT NULL DEFAULT ''",
	// Per-job upload concurrency (storage resilience). DEFAULT 1 means serial for
	// existing rows; new jobs that don't set the field explicitly get the default
	// of 3 from EffectiveUploadConcurrency (0 sentinel → 3).
	"ALTER TABLE jobs ADD COLUMN max_parallel_uploads INTEGER DEFAULT 1",
	"ALTER TABLE jobs ADD COLUMN adaptive_enabled INTEGER NOT NULL DEFAULT 0",
	// Stale-item remediation (#119). missing_since is set (RFC3339) when a
	// backup run detects the item no longer exists on the system; NULL means
	// present/healthy. Never auto-removed — the user clears it by removing
	// the item via the remediation endpoint.
	"ALTER TABLE job_items ADD COLUMN missing_since TEXT",
	// Stall visibility (#265). stalled_at is set when the runner's watchdog
	// decides a run has stopped making progress, and stall_reason carries the
	// operator-facing explanation. Both stay NULL/'' for healthy runs. They
	// are advisory: the row's status remains 'running' because the run has not
	// actually finished, but the API can now tell a working backup apart from
	// a wedged one instead of both reading as "running". TIMESTAMP, matching
	// retry_next_at, so the driver hands back a time.Time.
	"ALTER TABLE job_runs ADD COLUMN stalled_at TIMESTAMP DEFAULT NULL",
	"ALTER TABLE job_runs ADD COLUMN stall_reason TEXT DEFAULT ''",
	"ALTER TABLE job_runs ADD COLUMN acknowledged_at DATETIME",
	"ALTER TABLE job_runs ADD COLUMN acknowledged_by TEXT",
	"ALTER TABLE job_runs ADD COLUMN acknowledge_reason TEXT",
	// Replication sync summary (#287). The per-sync counters were only ever
	// broadcast on the completion WebSocket event, so a page load (or the 10s
	// poll) could not tell "connected but nothing new to replicate" apart from
	// a sync that actually transferred data. Persist the last run's counters
	// plus the last time a sync fully succeeded so the UI can show an explicit
	// up-to-date / synced / failed state with per-item numbers.
	"ALTER TABLE replication_sources ADD COLUMN last_sync_jobs_synced INTEGER DEFAULT 0",
	"ALTER TABLE replication_sources ADD COLUMN last_sync_jobs_failed INTEGER DEFAULT 0",
	"ALTER TABLE replication_sources ADD COLUMN last_sync_restore_points INTEGER DEFAULT 0",
	"ALTER TABLE replication_sources ADD COLUMN last_sync_bytes INTEGER DEFAULT 0",
	"ALTER TABLE replication_sources ADD COLUMN last_sync_success_at DATETIME",
	// Scheduled full backups for incremental/differential chains (#322).
	// A second cron expression per job; empty means no scheduled full.
	"ALTER TABLE jobs ADD COLUMN full_backup_schedule TEXT DEFAULT ''",
	// Staging beside local destinations (#366). When set to 1 for a local
	// storage destination, classic folder/file backups stage temporary archives
	// on the destination itself (<path>/.vault-stage) rather than cache pools.
	"ALTER TABLE storage_destinations ADD COLUMN stage_beside_destination INTEGER NOT NULL DEFAULT 0",
	// Auto-include new containers (#324). When enabled, newly discovered
	// containers are automatically added to the job on each backup run.
	"ALTER TABLE jobs ADD COLUMN auto_include_containers INTEGER NOT NULL DEFAULT 0",
	// FUSE read-only mounts (#312). Tracks active and historical mount sessions.
	"CREATE TABLE IF NOT EXISTS mount_sessions (id INTEGER PRIMARY KEY AUTOINCREMENT, job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, restore_point_id INTEGER REFERENCES restore_points(id) ON DELETE CASCADE, storage_dest_id INTEGER NOT NULL REFERENCES storage_destinations(id), mount_path TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active', started_at DATETIME DEFAULT CURRENT_TIMESTAMP, stopped_at DATETIME, last_activity_at DATETIME DEFAULT CURRENT_TIMESTAMP, error TEXT DEFAULT '')",
	"CREATE INDEX IF NOT EXISTS idx_mount_sessions_status ON mount_sessions(status)",
	// Guided AppData Backup migration (#755 / #758 / ADR 0011).
	"ALTER TABLE jobs ADD COLUMN job_kind TEXT NOT NULL DEFAULT 'standard'",
	"ALTER TABLE jobs ADD COLUMN migration_session_id INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN schedule_locked INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE restore_points ADD COLUMN legacy_source TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE restore_points ADD COLUMN legacy_set_id INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE restore_points ADD COLUMN legacy_available INTEGER NOT NULL DEFAULT 1",
	"ALTER TABLE storage_destinations ADD COLUMN read_only INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE storage_destinations ADD COLUMN migration_source TEXT NOT NULL DEFAULT ''",
	"CREATE UNIQUE INDEX IF NOT EXISTS idx_restore_points_legacy_set_unique ON restore_points(legacy_set_id) WHERE legacy_set_id > 0",
	// No Offsite Copy warning (#785). NULL keeps the backend default
	// (local = not offsite; s3/sftp/webdav/smb/nfs = offsite), so existing
	// destinations keep their behaviour until the operator overrides it.
	"ALTER TABLE storage_destinations ADD COLUMN counts_as_offsite INTEGER DEFAULT NULL",
	// Unraid Docker-tab container order, post-start autostart delays and a
	// Job-level default stop timeout (#798). Existing Jobs keep sort_order
	// ("custom"), no delays and the daemon stop timeout; new Jobs get
	// "unraid" from Job Intake.
	"ALTER TABLE jobs ADD COLUMN container_order TEXT NOT NULL DEFAULT 'custom'",
	"ALTER TABLE jobs ADD COLUMN respect_autostart_delays INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE jobs ADD COLUMN default_stop_timeout_seconds INTEGER NOT NULL DEFAULT 0",
	// Restore Points on a PBS Destination (#1128). Why the snapshot cannot be
	// found on the server now, or empty; and the server and datastore where it
	// was last seen. An earlier Vault ignores both.
	"ALTER TABLE restore_points ADD COLUMN unavailable_reason TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE restore_points ADD COLUMN pbs_seen_on TEXT NOT NULL DEFAULT ''",
	// Database Dump size history per (job_id, item_name) for the
	// db_dump_size_drop Anomaly (#790). run_id deliberately has no foreign key:
	// history must outlive Backup Run log retention. Bounded per item by
	// RecordDBDumpSample.
	"CREATE TABLE IF NOT EXISTS db_dump_samples (id INTEGER PRIMARY KEY AUTOINCREMENT, job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, run_id INTEGER NOT NULL, item_name TEXT NOT NULL, kind TEXT NOT NULL DEFAULT '', uncompressed_bytes INTEGER NOT NULL, recorded_at DATETIME NOT NULL, UNIQUE(run_id, item_name))",
	"CREATE INDEX IF NOT EXISTS idx_db_dump_samples_job_item ON db_dump_samples(job_id, item_name, run_id DESC)",
	// Each new sample bounds its item's history: see dbDumpSamplesBoundSQL
	// below, which replaced the db_dump_samples_bound trigger (#979).
	// Notification Channels (#783 / ADR 0015). events is a JSON array of
	// canonical event keys, so later milestones add events without a schema
	// change. config holds provider settings with secrets sealed at rest.
	`CREATE TABLE IF NOT EXISTS notification_channels (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		type TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		builtin INTEGER NOT NULL DEFAULT 0,
		events TEXT NOT NULL DEFAULT '[]',
		min_anomaly_severity TEXT NOT NULL DEFAULT '',
		config TEXT NOT NULL DEFAULT '{}',
		last_sent_at DATETIME,
		last_error TEXT NOT NULL DEFAULT '',
		last_error_at DATETIME,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
	"CREATE UNIQUE INDEX IF NOT EXISTS idx_notification_channels_name ON notification_channels(name COLLATE NOCASE)",
	"CREATE UNIQUE INDEX IF NOT EXISTS idx_notification_channels_unraid ON notification_channels(type) WHERE type = 'unraid'",
	`CREATE TABLE IF NOT EXISTS job_notification_channels (
		job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
		channel_id INTEGER NOT NULL REFERENCES notification_channels(id) ON DELETE CASCADE,
		PRIMARY KEY (job_id, channel_id))`,
	"CREATE INDEX IF NOT EXISTS idx_job_notification_channels_channel ON job_notification_channels(channel_id)",
	// Snapshot-and-Resume (#799, ADR 0017): opt-in per Job, off for existing
	// and new Jobs alike.
	"ALTER TABLE jobs ADD COLUMN snapshot_resume INTEGER NOT NULL DEFAULT 0",
	// Cold VM graceful shutdown timeout and failure policy (#836). Existing
	// Jobs keep the built-in 5-minute wait and the forced power-off.
	"ALTER TABLE jobs ADD COLUMN vm_shutdown_timeout_seconds INTEGER NOT NULL DEFAULT 300",
	"ALTER TABLE jobs ADD COLUMN vm_shutdown_failure_policy TEXT NOT NULL DEFAULT 'force'",
	// Dead Man's Switch check-ins (#788). job_id 0 is the Global switch; any
	// other value is that Job's switch. config holds push_url, sealed at
	// rest. The trigger removes a Job's switch with the Job.
	`CREATE TABLE IF NOT EXISTS dead_mans_switches (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id INTEGER NOT NULL DEFAULT 0 UNIQUE,
		enabled INTEGER NOT NULL DEFAULT 0,
		mode TEXT NOT NULL DEFAULT 'healthchecks',
		config TEXT NOT NULL DEFAULT '{}',
		interval TEXT NOT NULL DEFAULT '15m',
		treat_partial_unhealthy INTEGER NOT NULL DEFAULT 0,
		withhold_unhealthy INTEGER NOT NULL DEFAULT 0,
		partial_healthy INTEGER NOT NULL DEFAULT 0,
		last_ping_at DATETIME,
		last_status TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		last_error_at DATETIME,
		last_warned_at DATETIME,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
	`CREATE TRIGGER IF NOT EXISTS dead_mans_switches_job_deleted AFTER DELETE ON jobs
		BEGIN DELETE FROM dead_mans_switches WHERE job_id = OLD.id; END`,
	// Restore Drills (#793, ADR 0016), mirroring verify_runs. A drill outlives
	// its Restore Point (ON DELETE SET NULL, with the point's timestamp kept),
	// so "Proven restorable as of" survives backup retention; history is
	// pruned by PruneRestoreDrillHistory instead.
	`CREATE TABLE IF NOT EXISTS restore_drill_runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
		restore_point_id INTEGER REFERENCES restore_points(id) ON DELETE SET NULL,
		restore_point_created_at DATETIME,
		trigger TEXT NOT NULL DEFAULT 'manual',
		status TEXT NOT NULL DEFAULT 'running',
		started_at DATETIME NOT NULL,
		completed_at DATETIME,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		summary TEXT NOT NULL DEFAULT '',
		items_total INTEGER NOT NULL DEFAULT 0,
		items_passed INTEGER NOT NULL DEFAULT 0,
		items_failed INTEGER NOT NULL DEFAULT 0,
		items_skipped INTEGER NOT NULL DEFAULT 0)`,
	"CREATE INDEX IF NOT EXISTS idx_restore_drill_runs_job ON restore_drill_runs(job_id, id DESC)",
	"CREATE INDEX IF NOT EXISTS idx_restore_drill_runs_point ON restore_drill_runs(restore_point_id)",
	`CREATE TABLE IF NOT EXISTS restore_drill_items (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		drill_run_id INTEGER NOT NULL REFERENCES restore_drill_runs(id) ON DELETE CASCADE,
		item_name TEXT NOT NULL,
		db_engine TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		image_ref TEXT NOT NULL DEFAULT '',
		used_tag_fallback INTEGER NOT NULL DEFAULT 0,
		oom_killed INTEGER NOT NULL DEFAULT 0,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		probe_detail TEXT NOT NULL DEFAULT '',
		error_summary TEXT NOT NULL DEFAULT '')`,
	"CREATE INDEX IF NOT EXISTS idx_restore_drill_items_run ON restore_drill_items(drill_run_id)",
	"CREATE INDEX IF NOT EXISTS idx_restore_drill_items_item ON restore_drill_items(item_name, status)",
	// Post-backup container auto-update (#801): opt-in per Job, off for
	// existing and new Jobs alike.
	"ALTER TABLE jobs ADD COLUMN auto_update_containers INTEGER NOT NULL DEFAULT 0",
	// Auto-update hardening (#801 review): the health observation window,
	// the crash-safe update journal and what Vault remembers per container.
	"ALTER TABLE jobs ADD COLUMN auto_update_observe_seconds INTEGER NOT NULL DEFAULT 30",
	`CREATE TABLE IF NOT EXISTS container_update_journal (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id INTEGER NOT NULL DEFAULT 0,
		run_id INTEGER NOT NULL DEFAULT 0,
		container_name TEXT NOT NULL,
		original_id TEXT NOT NULL,
		rollback_name TEXT NOT NULL DEFAULT '',
		new_id TEXT NOT NULL DEFAULT '',
		image_ref TEXT NOT NULL DEFAULT '',
		old_image_id TEXT NOT NULL DEFAULT '',
		new_image_id TEXT NOT NULL DEFAULT '',
		old_digest TEXT NOT NULL DEFAULT '',
		new_digest TEXT NOT NULL DEFAULT '',
		hold INTEGER NOT NULL DEFAULT 0,
		phase TEXT NOT NULL,
		repair_attempts INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
	`CREATE TABLE IF NOT EXISTS container_update_state (
		container_name TEXT PRIMARY KEY,
		failed_digest TEXT NOT NULL DEFAULT '',
		failed_error TEXT NOT NULL DEFAULT '',
		failed_at DATETIME,
		private_warned_at DATETIME,
		retained_image_id TEXT NOT NULL DEFAULT '',
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
	// Scheduled Restore Drills (#795): a cron expression per Job, empty
	// (manual only) for existing and new Jobs.
	"ALTER TABLE jobs ADD COLUMN drill_schedule TEXT NOT NULL DEFAULT ''",
	// Custom drill image (#855): whether a drill ran the operator's drill
	// image for the item. Existing rows ran the recorded image.
	"ALTER TABLE restore_drill_items ADD COLUMN custom_image INTEGER NOT NULL DEFAULT 0",
	// Multi-Destination Job fan-out (#803 / ADR 0014). Secondary Destinations
	// attach to a Job via job_destinations (optional per-Destination retention
	// overrides); job_run_destinations tracks per-Destination run outcomes;
	// restore_points.storage_dest_id scopes each Restore Point to the
	// Destination that holds it.
	`CREATE TABLE IF NOT EXISTS job_destinations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
		storage_dest_id INTEGER NOT NULL REFERENCES storage_destinations(id) ON DELETE CASCADE,
		inherit_retention INTEGER NOT NULL DEFAULT 1,
		retention_count INTEGER NOT NULL DEFAULT 0,
		retention_days INTEGER NOT NULL DEFAULT 0,
		keep_latest INTEGER NOT NULL DEFAULT 0,
		keep_daily INTEGER NOT NULL DEFAULT 0,
		keep_weekly INTEGER NOT NULL DEFAULT 0,
		keep_monthly INTEGER NOT NULL DEFAULT 0,
		keep_yearly INTEGER NOT NULL DEFAULT 0,
		sort_order INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(job_id, storage_dest_id))`,
	"CREATE INDEX IF NOT EXISTS idx_job_destinations_job ON job_destinations(job_id, sort_order, id)",
	"CREATE INDEX IF NOT EXISTS idx_job_destinations_dest ON job_destinations(storage_dest_id)",
	`CREATE TABLE IF NOT EXISTS job_run_destinations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job_run_id INTEGER NOT NULL REFERENCES job_runs(id) ON DELETE CASCADE,
		storage_dest_id INTEGER NOT NULL,
		storage_dest_name TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL,
		status TEXT NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		restore_point_id INTEGER NOT NULL DEFAULT 0,
		size_bytes INTEGER NOT NULL DEFAULT 0,
		started_at DATETIME,
		completed_at DATETIME,
		UNIQUE(job_run_id, storage_dest_id))`,
	"CREATE INDEX IF NOT EXISTS idx_job_run_destinations_run ON job_run_destinations(job_run_id, id)",
	"ALTER TABLE restore_points ADD COLUMN storage_dest_id INTEGER NOT NULL DEFAULT 0",
	"CREATE INDEX IF NOT EXISTS idx_restore_points_job_dest ON restore_points(job_id, storage_dest_id, created_at DESC, id DESC)",
	"CREATE INDEX IF NOT EXISTS idx_restore_points_dest ON restore_points(storage_dest_id)",
	// Opt-in Digest-Only Container Backups for classic Destinations (#665 / ADR 0018).
	// Existing rows default to 0 (legacy image.tar archive behavior).
	"ALTER TABLE jobs ADD COLUMN container_image_digest_only INTEGER NOT NULL DEFAULT 0",
	// Persist non-fatal verification warnings (e.g. locked encrypted image_ref.json.age
	// whose ciphertext integrity verified under a different passphrase, #665).
	"ALTER TABLE verify_runs ADD COLUMN warnings TEXT NOT NULL DEFAULT ''",
	// Drill Targets (#856): containers an operator designated, with an
	// explicit confirmation, to have their data replaced by Restore Drills;
	// and the designated container a drill item ran in ('' for a Drill
	// Container).
	`CREATE TABLE IF NOT EXISTS drill_targets (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		container_name TEXT NOT NULL UNIQUE,
		container_id TEXT NOT NULL,
		db_kind TEXT NOT NULL,
		confirmed_at DATETIME NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
	"ALTER TABLE restore_drill_items ADD COLUMN designated_container TEXT NOT NULL DEFAULT ''",
	// Whether a drill item changed its Drill Target's data (#856).
	"ALTER TABLE restore_drill_items ADD COLUMN target_changed INTEGER NOT NULL DEFAULT 0",
	// Whether a drill item left its Drill Target not put back (#856).
	"ALTER TABLE restore_drill_items ADD COLUMN target_cleanup_failed INTEGER NOT NULL DEFAULT 0",
	// A container is a Drill Target or a Job's container item, never both
	// (#856). The checks run inside each write, which SQLite serialises, so
	// a designation and a Job save or auto-include cannot both win a race.
	`CREATE TRIGGER IF NOT EXISTS job_items_not_drill_target BEFORE INSERT ON job_items
		WHEN NEW.item_type = 'container' AND EXISTS (SELECT 1 FROM drill_targets WHERE container_name = NEW.item_name)
		BEGIN SELECT RAISE(ABORT, '` + drillTargetClaimedMarker + `'); END`,
	`CREATE TRIGGER IF NOT EXISTS job_items_rename_not_drill_target BEFORE UPDATE OF item_type, item_name ON job_items
		WHEN NEW.item_type = 'container' AND EXISTS (SELECT 1 FROM drill_targets WHERE container_name = NEW.item_name)
		BEGIN SELECT RAISE(ABORT, '` + drillTargetClaimedMarker + `'); END`,
	`CREATE TRIGGER IF NOT EXISTS drill_targets_not_backed_up BEFORE INSERT ON drill_targets
		WHEN EXISTS (SELECT 1 FROM job_items WHERE item_type = 'container' AND item_name = NEW.container_name)
		BEGIN SELECT RAISE(ABORT, '` + drillTargetBackedUpMarker + `'); END`,
	// On-demand health checks (#961): 1 skips the periodic background health
	// check of a Destination that is powered off between backup windows.
	"ALTER TABLE storage_destinations ADD COLUMN health_check_on_demand INTEGER NOT NULL DEFAULT 0",
	// Database Dump history outlives run history (#979): before a run row is
	// purged, its dumps are marked when the run was not an Anomaly Sample
	// Run, so a cancelled or failed run's dump never rejoins the history.
	"ALTER TABLE db_dump_samples ADD COLUMN non_sample_run INTEGER NOT NULL DEFAULT 0",
	`CREATE TRIGGER IF NOT EXISTS job_runs_mark_non_sample_dumps BEFORE DELETE ON job_runs
		WHEN EXISTS (SELECT 1 FROM job_runs r WHERE r.id = OLD.id AND NOT (` + anomalySampleRunSQL + `))
		BEGIN UPDATE db_dump_samples SET non_sample_run = 1 WHERE run_id = OLD.id; END`,
	"DROP TRIGGER IF EXISTS db_dump_samples_bound",
	dbDumpSamplesBoundSQL,
}

// dbDumpSamplesBoundSQL bounds an item's Database Dump history on each new
// sample. A different database kind under the same item name is a different
// database, so older samples of another kind are dropped. Then a sample is
// kept while it is among the item's newest 30 (the staging estimate reads
// the newest), or among its newest 30 from Anomaly Sample Runs, so a run of
// cancelled or failed backups cannot erase the anomaly history (#979).
var dbDumpSamplesBoundSQL = `CREATE TRIGGER IF NOT EXISTS db_dump_samples_bound_979 AFTER INSERT ON db_dump_samples BEGIN
	DELETE FROM db_dump_samples WHERE job_id = NEW.job_id AND item_name = NEW.item_name AND kind <> NEW.kind;
	DELETE FROM db_dump_samples WHERE job_id = NEW.job_id AND item_name = NEW.item_name
	  AND id NOT IN (SELECT id FROM db_dump_samples WHERE job_id = NEW.job_id AND item_name = NEW.item_name ORDER BY run_id DESC LIMIT 30)
	  AND id NOT IN (SELECT s.id FROM db_dump_samples s WHERE s.job_id = NEW.job_id AND s.item_name = NEW.item_name
	    AND s.non_sample_run = 0 AND NOT ` + recordedByNonSampleRunSQL("s.run_id") + `
	    ORDER BY s.run_id DESC LIMIT 30);
	END`

// settingZFSImportMarkerDone records that the one-time ZFS import marker
// migration has run.
const settingZFSImportMarkerDone = "zfs_import_marker_done"

// DiscordBackupMuteMigrationKey records completion of the one-time #656 upgrade.
const DiscordBackupMuteMigrationKey = "discord_backup_mute_migrated"

// migrateDiscordBackupMute preserves the legacy shared mute. The marker and
// Discord preference commit together so a failed rewrite can be retried and a
// later operator choice survives subsequent opens.
func migrateDiscordBackupMute(database *sql.DB) error {
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	marker, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO NOTHING`, DiscordBackupMuteMigrationKey)
	if err != nil {
		return fmt.Errorf("recording migration: %w", err)
	}
	inserted, err := marker.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking migration marker: %w", err)
	}
	if inserted == 0 {
		return nil
	}

	// A missing notifications_enabled setting used to default to true.
	// Any stored value other than "true" previously muted both channels.
	if _, err := tx.Exec(`INSERT INTO settings (key, value)
		SELECT 'discord_notify_on', 'never'
		WHERE EXISTS (SELECT 1 FROM settings WHERE key = 'notifications_enabled' AND value <> 'true')
		  AND EXISTS (SELECT 1 FROM settings WHERE key = 'discord_webhook_url' AND value <> '')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE settings.value <> excluded.value`); err != nil {
		return fmt.Errorf("preserving Discord backup mute: %w", err)
	}
	return tx.Commit()
}

// NotificationChannelsMigrationKey records completion of the one-time #783
// move from the Discord and Unraid settings to Notification Channels.
const NotificationChannelsMigrationKey = "notification_channels_migrated"

// m1NotificationEvents are the canonical events of Milestone 1, in display
// order. The migration writes them as data, so later registry additions do
// not change what an upgraded channel subscribes to.
var m1NotificationEvents = []notifyevents.Event{
	notifyevents.BackupSuccess,
	notifyevents.BackupPartial,
	notifyevents.BackupFailure,
	notifyevents.RestoreSuccess,
	notifyevents.RestoreFailure,
	notifyevents.Anomaly,
}

// unraidNotificationEvents adds missing-item alerts, which always went to
// Unraid whatever its toggle said and never went to Discord.
var unraidNotificationEvents = []notifyevents.Event{
	notifyevents.BackupSuccess,
	notifyevents.BackupPartial,
	notifyevents.BackupFailure,
	notifyevents.ItemsMissing,
	notifyevents.RestoreSuccess,
	notifyevents.RestoreFailure,
	notifyevents.Anomaly,
}

var unraidMutedNotificationEvents = []notifyevents.Event{
	notifyevents.ItemsMissing,
	notifyevents.Anomaly,
}

var discordFailureNotificationEvents = []notifyevents.Event{
	notifyevents.BackupPartial,
	notifyevents.BackupFailure,
	notifyevents.RestoreFailure,
	notifyevents.Anomaly,
}

var discordNeverNotificationEvents = []notifyevents.Event{
	notifyevents.Anomaly,
}

func eventKeyStrings(events []notifyevents.Event) []string {
	keys := make([]string, len(events))
	for i, e := range events {
		keys[i] = string(e)
	}
	return keys
}

// migrateNotificationChannels seeds the built-in Unraid channel and turns a
// configured Discord webhook into a "Discord" channel, once. The marker and
// rows commit together so a failure is retried on the next open. The legacy
// webhook setting is cleared in the same transaction: the channel holds the
// only copy and SealSecretsAtRest seals it, so no plaintext copy lingers and
// the old key can never cause a second delivery.
func migrateNotificationChannels(database *sql.DB) error {
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	marker, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO NOTHING`, NotificationChannelsMigrationKey)
	if err != nil {
		return fmt.Errorf("recording migration: %w", err)
	}
	if inserted, err := marker.RowsAffected(); err != nil {
		return fmt.Errorf("checking migration marker: %w", err)
	} else if inserted == 0 {
		return nil
	}

	setting := func(key, def string) (string, error) {
		var v string
		err := tx.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return def, nil
		}
		return v, err
	}
	// The runner sent Unraid alerts only when the value was exactly "true";
	// a missing setting defaulted to "true".
	unraid, err := setting("notifications_enabled", "true")
	if err != nil {
		return fmt.Errorf("reading Unraid setting: %w", err)
	}
	// The toggle muted Unraid backup and restore alerts only: Anomalies and
	// missing-item alerts still reached Unraid, so a muted install keeps
	// just those.
	unraidEvents := unraidNotificationEvents
	if unraid != "true" {
		unraidEvents = unraidMutedNotificationEvents
	}
	if _, err := tx.Exec(`INSERT INTO notification_channels (name, type, enabled, builtin, events, config)
		VALUES ('Unraid', 'unraid', 1, 1, ?, '{}') ON CONFLICT DO NOTHING`, eventsJSON(eventKeyStrings(unraidEvents))); err != nil {
		return fmt.Errorf("seeding Unraid channel: %w", err)
	}

	webhook, err := setting("discord_webhook_url", "")
	if err != nil {
		return fmt.Errorf("reading Discord webhook: %w", err)
	}
	if strings.TrimSpace(webhook) != "" {
		cfg := map[string]string{"webhook_url": strings.TrimSpace(webhook)}
		var dropped []string
		for field, key := range map[string]string{
			"bot_username":    "discord_bot_username",
			"bot_avatar_url":  "discord_bot_avatar_url",
			"mention_role_id": "discord_mention_role_id",
			"mention_on":      "discord_mention_on",
		} {
			v, err := setting(key, "")
			if err != nil {
				return fmt.Errorf("reading %s: %w", key, err)
			}
			if strings.TrimSpace(v) == "" {
				continue
			}
			if fixed, ok := legacyDiscordOption(field, v); ok {
				cfg[field] = fixed
			} else {
				dropped = append(dropped, field)
			}
		}
		notifyOn, err := setting("discord_notify_on", "always")
		if err != nil {
			return fmt.Errorf("reading Discord preference: %w", err)
		}
		events := m1NotificationEvents
		switch notifyOn {
		case "failure":
			events = discordFailureNotificationEvents
		case "never":
			// "never" muted backup alerts only; Anomalies still reached Discord.
			events = discordNeverNotificationEvents
		}
		rawCfg, _ := json.Marshal(cfg)
		if _, err := tx.Exec(`INSERT INTO notification_channels (name, type, enabled, events, config)
			VALUES ('Discord', 'discord', 1, ?, ?)`, eventsJSON(eventKeyStrings(events)), string(rawCfg)); err != nil {
			return fmt.Errorf("migrating Discord channel: %w", err)
		}
		if _, err := tx.Exec(`UPDATE settings SET value = '' WHERE key = 'discord_webhook_url'`); err != nil {
			return fmt.Errorf("retiring Discord webhook setting: %w", err)
		}
		if len(dropped) > 0 {
			slices.Sort(dropped)
			if err := migrationWarning(tx, "Discord channel: invalid legacy settings dropped",
				"Vault moved the Discord webhook into the Discord Notification Channel but could not use these settings, so they were left out: "+
					strings.Join(dropped, ", ")+". Set them again under Settings → Notifications."); err != nil {
				return err
			}
		}
		if slices.Contains(events, notifyevents.BackupSuccess) {
			var muted int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM jobs WHERE TRIM(LOWER(substr(COALESCE(notify_on, '') || ',', 1,
				instr(COALESCE(notify_on, '') || ',', ',') - 1))) <> 'always'`).Scan(&muted); err != nil {
				return fmt.Errorf("checking Notify On: %w", err)
			}
			if muted > 0 {
				if err := migrationWarning(tx, "Discord now follows each Job's Notify On: success alerts stop for some Jobs",
					fmt.Sprintf("%d Job(s) have Notify On set to Failures only or Never, so the Discord channel no longer receives their backup success alerts. "+
						"Set a Job's Notify On to All backups to keep them.", muted)); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

// VMForcedPoweroffEventMigrationKey records the one-time #836 subscription.
const VMForcedPoweroffEventMigrationKey = "vm_forced_poweroff_event_migrated"

// ContainerUpdateFailedEventMigrationKey records the one-time #801
// subscription.
const ContainerUpdateFailedEventMigrationKey = "container_update_failed_event_migrated"

// DrillFailureEventMigrationKey records the one-time #795 subscription.
const DrillFailureEventMigrationKey = "drill_failure_event_migrated"

type failureChannelEventMigration struct {
	event     notifyevents.Event
	markerKey string
}

// failureChannelEventMigrations lists the one-time subscriptions applied to
// every Notification Channel that already receives backup.failure, in order.
// It runs after migrateNotificationChannels so seeded and migrated channels are
// included; drill.success is opt-in and never added.
var failureChannelEventMigrations = []failureChannelEventMigration{
	{event: notifyevents.VMForcedPoweroff, markerKey: VMForcedPoweroffEventMigrationKey},
	{event: notifyevents.ContainerUpdateFailed, markerKey: ContainerUpdateFailedEventMigrationKey},
	{event: notifyevents.DrillFailure, markerKey: DrillFailureEventMigrationKey},
}

// subscribeFailureChannelsOnce subscribes every channel that receives
// backup.failure to event, once (the marker keeps a later unsubscribe from
// being undone). A row whose events cannot be read is left as it is.
func subscribeFailureChannelsOnce(database *sql.DB, event notifyevents.Event, markerKey string) error {
	if !notifyevents.Known(event) {
		return fmt.Errorf("unknown notification event %q", event)
	}
	eventKey := string(event)
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	marker, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO NOTHING`, markerKey)
	if err != nil {
		return fmt.Errorf("recording migration: %w", err)
	}
	if inserted, err := marker.RowsAffected(); err != nil {
		return fmt.Errorf("checking migration marker: %w", err)
	} else if inserted == 0 {
		return nil
	}

	rows, err := tx.Query(`SELECT id, events FROM notification_channels`)
	if err != nil {
		return fmt.Errorf("reading notification channels: %w", err)
	}
	updates := map[int64]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("reading notification channel: %w", err)
		}
		var events []string
		if json.Unmarshal([]byte(raw), &events) != nil {
			continue
		}
		if slices.Contains(events, string(notifyevents.BackupFailure)) && !slices.Contains(events, eventKey) {
			updates[id] = eventsJSON(append(events, eventKey))
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("reading notification channels: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("reading notification channels: %w", err)
	}
	for id, events := range updates {
		if _, err := tx.Exec(`UPDATE notification_channels SET events = ? WHERE id = ?`, events, id); err != nil {
			return fmt.Errorf("subscribing channel %d to %s: %w", id, eventKey, err)
		}
	}
	return tx.Commit()
}

// legacyDiscordOption repairs a legacy Discord option the old settings page
// never validated. It reports false for a value the channel cannot use, so
// one bad cosmetic setting cannot stop every alert after the upgrade.
func legacyDiscordOption(field, raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	switch field {
	case "bot_username":
		return v, utf8.RuneCountInString(v) <= 80
	case "bot_avatar_url":
		u, err := url.Parse(v)
		return v, err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && len(v) <= 2048
	case "mention_role_id":
		// Accept a pasted role mention, <@&123>, as well as the bare ID.
		v = strings.TrimSuffix(strings.TrimPrefix(v, "<@&"), ">")
		if v == "" || len(v) > 20 {
			return "", false
		}
		for _, r := range v {
			if r < '0' || r > '9' {
				return "", false
			}
		}
		return v, true
	case "mention_on":
		v = strings.ToLower(v)
		return v, v == "never" || v == "failure" || v == "always"
	}
	return v, true
}

// migrationWarning writes an Activity Log warning inside a migration.
func migrationWarning(tx *sql.Tx, message, details string) error {
	if _, err := tx.Exec(`INSERT INTO activity_log (level, category, message, details) VALUES ('warn', 'system', ?, ?)`, message, details); err != nil {
		return fmt.Errorf("recording upgrade notice: %w", err)
	}
	return nil
}

// dataMigrations are idempotent row rewrites, applied after alterMigrations.
// Unlike the ALTER statements these are not expected to fail, so errors are
// logged rather than swallowed.
var dataMigrations = []string{
	// ZFS import marker (#550). Restores trust a ZFS item's name as its target
	// unless the item is marked as imported, because its name then came from a
	// backup. Importers now write the marker; this marks items older importers
	// created, recognised by their job's first run being an imported one. It
	// runs once, so later history purges and retention cannot change an item's
	// provenance. Items whose history was purged before the upgrade cannot be
	// told apart and stay unmarked.
	`UPDATE job_items SET settings = json_set(CASE WHEN COALESCE(settings, '') = '' THEN '{}' ELSE settings END, '$.imported', json('true'))
	  WHERE item_type = 'zfs'
	    AND NOT EXISTS (SELECT 1 FROM settings WHERE key = '` + settingZFSImportMarkerDone + `')
	    AND (COALESCE(settings, '') = '' OR (json_valid(settings) AND json_type(settings) = 'object'))
	    AND (SELECT status FROM job_runs WHERE job_id = job_items.job_id ORDER BY id LIMIT 1) = 'imported'`,
	`INSERT OR IGNORE INTO settings (key, value) VALUES ('` + settingZFSImportMarkerDone + `', '1')`,
	// container_mode canonicalisation (#261). The API's allow-list once named
	// this mode "all_at_once", a value nothing else in the codebase used — the
	// runner has only ever compared against "stop_all", so such a job silently
	// ran sequentially. Converting every row here, once, at upgrade keeps the
	// behaviour change visible and uniform; repairing rows lazily on save
	// would instead make identical data behave differently depending on which
	// jobs an operator happened to edit.
	"UPDATE jobs SET container_mode = 'stop_all' WHERE container_mode = 'all_at_once'",
	// Replication last-successful-sync backfill (#287). last_sync_success_at is
	// a new column, so existing sources that already completed a successful
	// sync before the upgrade would report no successful sync until the next
	// run. Seed it from last_sync_at for rows whose last recorded status was a
	// success, so the UI shows the historical timestamp immediately.
	"UPDATE replication_sources SET last_sync_success_at = last_sync_at WHERE last_sync_success_at IS NULL AND last_sync_status = 'success' AND last_sync_at IS NOT NULL",
	// Anomaly activity category + level normalization (#328 r3 #11, #12).
	// Round 1 (7e62338) fixed the code to write anomaly activity rows at WARN,
	// but rows written before that still sit in activity_log with the
	// non-canonical category 'anomaly' (the console's categories are backup,
	// restore, health, system) and/or level 'info'. Move every anomaly row
	// under the canonical "health" category — anomaly detection is the
	// run/storage health-monitoring subsystem — and promote its remaining
	// INFO rows to WARN so anomaly reports never surface as INFO. The level
	// UPDATE is scoped to anomaly messages so legitimate INFO rows from the
	// health subsystem ("Storage health check ... status=ok", "Health check
	// job=...") are left untouched. Both statements are idempotent: re-running
	// them is a no-op.
	"UPDATE activity_log SET category = 'health' WHERE category = 'anomaly'",
	"UPDATE activity_log SET level = 'warn' WHERE category = 'health' AND level = 'info' AND (message LIKE 'Anomaly %' OR message LIKE '%anomaly(s) acknowledged%')",
	// Escrow confirmations briefly stored the backup passphrase's bcrypt hash
	// instead of a marker of it (#714, unreleased). Drop any record that isn't
	// a 16-character marker; the next deduplicated backup writes a new one.
	"DELETE FROM settings WHERE key LIKE '" + DedupEscrowConfirmedPrefix + "%' AND length(value) <> 16",
	// Retire AppData Backup migration schedule-lock gates (#807 / ADR 0012).
	// Unlock any existing non-history Jobs previously left schedule_locked = 1
	// while keeping disabled legacy_history Jobs locked. Idempotent on re-open.
	"UPDATE jobs SET schedule_locked = 0 WHERE schedule_locked = 1 AND job_kind <> 'legacy_history'",
	// Rename pre-existing default Imported History Jobs created with "(Legacy)"
	// naming so upgraded installations match ADR 0012 terminology without
	// colliding with an existing job name. Idempotent on re-open.
	"UPDATE jobs SET name = substr(name, 1, length(name) - 9) || ' (Imported)' WHERE job_kind = 'legacy_history' AND name LIKE '% (Legacy)' AND NOT EXISTS (SELECT 1 FROM jobs j2 WHERE j2.name = substr(jobs.name, 1, length(jobs.name) - 9) || ' (Imported)')",
	"UPDATE jobs SET description = replace(description, 'AppData Backup legacy history', 'AppData Backup history') WHERE job_kind = 'legacy_history' AND description LIKE '%AppData Backup legacy history%'",
	// Normalize legacy migration_production Jobs to standard (#814 / Spec #813)
	// so migrated Jobs behave identically to native Vault Jobs while preserving
	// their Job Items, Destination, schedule, and Migration Session links.
	// Idempotent on re-open.
	"UPDATE jobs SET job_kind = 'standard', schedule_locked = 0 WHERE job_kind = 'migration_production'",
	// Clear any stale health-check failure or open circuit-breaker state on
	// read-only legacy Destinations (#813). Read-only legacy Destinations are
	// exempt from write-probe health checks, so pre-existing failure state
	// would otherwise remain stuck forever. Idempotent on re-open.
	"UPDATE storage_destinations SET last_health_check_at = NULL, last_health_check_status = '', last_health_check_error = '', consecutive_failures = 0, breaker_state = 'closed', breaker_opened_at = NULL WHERE (read_only = 1 OR TRIM(COALESCE(migration_source, '')) != '') AND (last_health_check_at IS NOT NULL OR COALESCE(last_health_check_status, '') != '' OR COALESCE(last_health_check_error, '') != '' OR COALESCE(consecutive_failures, 0) != 0 OR COALESCE(breaker_state, 'closed') != 'closed' OR breaker_opened_at IS NOT NULL)",
	// Drop Database Dump size history of Job Items that no longer exist
	// (#790), so a re-added item starts a fresh baseline. Idempotent.
	pruneOrphanDBDumpSamplesSQL,
	// Resolve open Anomalies left behind by Jobs and Destinations deleted
	// before their delete did so itself (#989). Idempotent.
	resolveOrphanAnomaliesSQL,
	// Backfill restore_points.storage_dest_id from jobs.storage_dest_id for
	// rows created before multi-Destination fan-out (#803 / ADR 0014).
	// Idempotent: once populated, storage_dest_id > 0 and zero rows match.
	`UPDATE restore_points
	    SET storage_dest_id = COALESCE((SELECT j.storage_dest_id FROM jobs j WHERE j.id = restore_points.job_id), 0)
	  WHERE storage_dest_id = 0
	    AND EXISTS (SELECT 1 FROM jobs j WHERE j.id = restore_points.job_id AND j.storage_dest_id IS NOT NULL AND j.storage_dest_id > 0)`,
}

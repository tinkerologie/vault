package db

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/destsupport"
)

// Job kind constants distinguishing standard jobs from Imported History Jobs.
// JobKindMigrationProduction is retained only for historical database upgrade
// normalization to JobKindStandard (#814).
const (
	JobKindStandard            = "standard"
	JobKindLegacyHistory       = "legacy_history"
	JobKindMigrationProduction = "migration_production"
)

type Job struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	Enabled          bool   `json:"enabled"`
	Schedule         string `json:"schedule"`
	BackupTypeChain  string `json:"backup_type_chain"`
	RetentionCount   int    `json:"retention_count"`
	RetentionDays    int    `json:"retention_days"`
	Compression      string `json:"compression"`
	CompressionLevel string `json:"compression_level"`
	Encryption       string `json:"encryption"`
	ContainerMode    string `json:"container_mode"`
	VMMode           string `json:"vm_mode"`
	PreScript        string `json:"pre_script"`
	PostScript       string `json:"post_script"`
	NotifyOn         string `json:"notify_on"`
	// NotificationChannelIDs is the Job's explicit Notification Channel
	// selection (ADR 0015). Empty means every enabled channel. On write, nil
	// keeps the saved selection and a non-nil slice replaces it.
	NotificationChannelIDs *[]int64 `json:"notification_channel_ids,omitempty"`
	VerifyBackup           bool     `json:"verify_backup"`
	StorageDestID          int64    `json:"storage_dest_id"`
	// SecondaryDestinations attaches optional additional Storage Destinations
	// to this Job (ADR 0014 / #803). Omitted in JSON when empty for backward
	// compatibility. On Update, nil preserves the saved Secondary Destinations
	// and a non-nil slice (including empty) replaces them.
	SecondaryDestinations []JobDestination `json:"secondary_destinations,omitempty"`
	SourceID              int64            `json:"source_id"`
	// DeferRemoteUpload is the retired Deferred Upload setting (#957). The
	// column stays for downgrades; the API no longer reads or returns it,
	// and saving a Job keeps the stored value.
	DeferRemoteUpload bool `json:"-"`
	// Long-Term Retention (LTR) buckets. Each defaults to 0 (disabled).
	// If any of the five is > 0 the runner uses LTR classification and
	// ignores RetentionCount / RetentionDays.
	KeepLatest  int `json:"keep_latest"`
	KeepDaily   int `json:"keep_daily"`
	KeepWeekly  int `json:"keep_weekly"`
	KeepMonthly int `json:"keep_monthly"`
	KeepYearly  int `json:"keep_yearly"`
	// Scheduled verification (Feature A). VerifySchedule is a cron
	// expression; empty means no scheduled verification. VerifyMode is
	// "quick" or "deep".
	VerifySchedule string `json:"verify_schedule"`
	VerifyMode     string `json:"verify_mode"`
	// DrillSchedule is a cron expression for scheduled Restore Drills of the
	// Job's latest Restore Point (#795, ADR 0016); empty means manual only.
	DrillSchedule string `json:"drill_schedule"`
	// FullBackupSchedule is a second cron expression that forces a FULL
	// backup on its own cadence, so an incremental or differential job can
	// keep its chain short without a duplicate job existing purely to run
	// the periodic full (issue #322). Empty means no scheduled full, which
	// is also the only sensible value for a chain that is already "full".
	FullBackupSchedule string `json:"full_backup_schedule"`
	// Retry overrides (Task 7). nil means "use global default" from
	// settings (retry_max_default / retry_delays_default).
	// RetryDelaysOverride stores a JSON array of seconds, e.g. "[60,300]".
	// Pointer types so the JSON API emits null (not {Valid,Int64}) for unset.
	RetryMaxOverride    *int64  `json:"retry_max_override"`
	RetryDelaysOverride *string `json:"retry_delays_override"`
	// AnomalySensitivity is a per-job sensitivity override ("strict",
	// "balanced", "permissive"). Empty string means use the global default.
	AnomalySensitivity string `json:"anomaly_sensitivity"`
	// MaxParallelUploads is the maximum number of concurrent upload workers
	// for this job. 0 is a sentinel meaning "use the default" (resolved via
	// EffectiveUploadConcurrency). Existing rows default to 1 (serial) via the
	// DB column DEFAULT; new rows that don't set this field get 3 from the
	// method.
	MaxParallelUploads int `json:"max_parallel_uploads"`
	// AdaptiveEnabled defers this job's runs while its containers/VMs/folders
	// are actively in use (issue #240); thresholds come from global settings.
	AdaptiveEnabled bool `json:"adaptive_enabled"`
	// AutoIncludeContainers automatically discovers and adds newly created Docker
	// containers to this job on each backup run (issue #324).
	AutoIncludeContainers bool `json:"auto_include_containers"`
	// ContainerImageDigestOnly opts the Job's classic Destinations into
	// Digest-Only Container Backups (#665, ADR 0018): omit image.tar and store
	// only the running container's immutable repository digest when proven,
	// falling back to saving image.tar with a warning for digest-less images.
	// Omitted values default to false (legacy image.tar archive behavior).
	// No-op on Deduplicated Destinations.
	ContainerImageDigestOnly bool `json:"container_image_digest_only"`
	// ContainerOrder picks how container items are ordered (#798):
	// ContainerOrderUnraid follows the Unraid Docker-tab order, falling back
	// to ContainerOrderCustom (sort_order) at run time when userprefs.cfg is
	// absent. Existing Jobs are custom; new Jobs default to unraid.
	ContainerOrder string `json:"container_order"`
	// RespectAutostartDelays applies Unraid's post-start wait from
	// unraid-autostart when Vault restarts containers it stopped (#798).
	// nil on input means "use the default for ContainerOrder"; rows read from
	// the database always carry a value.
	RespectAutostartDelays *bool `json:"respect_autostart_delays"`
	// DefaultStopTimeoutSeconds is the graceful stop timeout for container
	// items without their own stop_timeout_seconds (#798). 0 means Docker's
	// (or the container's) own default; otherwise 1-600. nil on input keeps
	// the saved value on update (0 on create); rows read from the database
	// always carry a value.
	DefaultStopTimeoutSeconds *int `json:"default_stop_timeout_seconds"`
	// SnapshotResume opts the Job's container items into Snapshot-and-Resume
	// (#799, ADR 0017): stop, take a read-only ZFS/btrfs snapshot, start
	// again at once and archive from the snapshot. Items may override it
	// with settings.snapshot_resume ("inherit", "on", "off"). nil on input
	// means off on create and keeps the saved value on update.
	SnapshotResume *bool `json:"snapshot_resume"`
	// AutoUpdateContainers opts the Job's container items into the
	// post-backup auto-update (#801): after a successful backup Vault pulls
	// each container's image tag and, when a newer image arrives, recreates
	// the container on it, rolling back on failure. Items may override it with
	// settings.auto_update ("inherit", "on", "off"). nil on input means off on
	// create and keeps the saved value on update.
	AutoUpdateContainers *bool `json:"auto_update_containers"`
	// AutoUpdateObserveSeconds is how long a container without a Docker
	// HEALTHCHECK must keep running, without a restart, after an
	// auto-update before Vault keeps the new image (#801), 30-300. 0 on
	// input means the default on create and keeps the saved value on update.
	AutoUpdateObserveSeconds int `json:"auto_update_observe_seconds"`
	// VMShutdownTimeoutSeconds is how long a cold VM backup waits for a
	// graceful guest shutdown (#836), 30-3600. 0 on input means the default
	// on create and keeps the saved value on update; rows read from the
	// database always carry a value.
	VMShutdownTimeoutSeconds int `json:"vm_shutdown_timeout_seconds"`
	// VMShutdownFailurePolicy is what a cold VM backup does when the guest
	// does not shut down in time: "force" powers it off and continues,
	// "abort" fails the item without powering it off. Empty on input means
	// "force" on create and keeps the saved value on update.
	VMShutdownFailurePolicy string `json:"vm_shutdown_failure_policy"`
	// Guided AppData Backup migration fields (ADR 0011 / #758).
	JobKind            string    `json:"job_kind"`
	MigrationSessionID int64     `json:"migration_session_id"`
	ScheduleLocked     bool      `json:"schedule_locked"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Container order sources for Job.ContainerOrder (#798).
const (
	ContainerOrderUnraid = "unraid"
	ContainerOrderCustom = "custom"
)

// Cold VM graceful shutdown settings (#836).
const (
	// DefaultVMShutdownTimeoutSeconds is the cold VM graceful shutdown wait
	// before #836 made it configurable, and still the default.
	DefaultVMShutdownTimeoutSeconds = 300
	// VMShutdownPolicyForce powers a VM off when its graceful shutdown
	// fails (the default); VMShutdownPolicyAbort fails the item instead.
	VMShutdownPolicyForce = "force"
	VMShutdownPolicyAbort = "abort"
)

// AutostartDelaysEnabled reports whether Unraid post-start waits apply.
func (j Job) AutostartDelaysEnabled() bool {
	return j.RespectAutostartDelays != nil && *j.RespectAutostartDelays
}

// SnapshotResumeEnabled reports the Job-level Snapshot-and-Resume toggle.
func (j Job) SnapshotResumeEnabled() bool {
	return j.SnapshotResume != nil && *j.SnapshotResume
}

// AutoUpdateContainersEnabled reports the Job-level auto-update toggle.
func (j Job) AutoUpdateContainersEnabled() bool {
	return j.AutoUpdateContainers != nil && *j.AutoUpdateContainers
}

// Post-backup auto-update health observation bounds (#801).
const (
	DefaultAutoUpdateObserveSeconds = 30
	MinAutoUpdateObserveSeconds     = 30
	MaxAutoUpdateObserveSeconds     = 300
)

// EffectiveAutoUpdateObserve returns the auto-update observation window in
// seconds, the default when unset and clamped to its bounds.
func (j Job) EffectiveAutoUpdateObserve() int {
	if j.AutoUpdateObserveSeconds <= 0 {
		return DefaultAutoUpdateObserveSeconds
	}
	return min(max(j.AutoUpdateObserveSeconds, MinAutoUpdateObserveSeconds), MaxAutoUpdateObserveSeconds)
}

// EffectiveVMShutdownTimeout returns the cold VM graceful shutdown wait in
// seconds, the default when unset.
func (j Job) EffectiveVMShutdownTimeout() int {
	if j.VMShutdownTimeoutSeconds <= 0 {
		return DefaultVMShutdownTimeoutSeconds
	}
	return j.VMShutdownTimeoutSeconds
}

// EffectiveVMShutdownPolicy returns the cold VM shutdown failure policy,
// force unless the Job says abort.
func (j Job) EffectiveVMShutdownPolicy() string {
	if j.VMShutdownFailurePolicy == VMShutdownPolicyAbort {
		return VMShutdownPolicyAbort
	}
	return VMShutdownPolicyForce
}

// DefaultStopTimeout returns the Job-level stop timeout in seconds, 0 when
// unset (Docker's default).
func (j Job) DefaultStopTimeout() int {
	if j.DefaultStopTimeoutSeconds == nil {
		return 0
	}
	return *j.DefaultStopTimeoutSeconds
}

// IsLegacyHistory reports whether this job holds imported legacy migration
// history rather than scheduled Vault backup work (ADR 0011).
func (j Job) IsLegacyHistory() bool {
	return j.JobKind == JobKindLegacyHistory
}

// IsProductionLocked reports whether this Job's schedule is locked pending
// guided migration settings review and recovery validation (ADR 0011 / #761).
func (j Job) IsProductionLocked() bool {
	return j.ScheduleLocked
}

// EffectiveUploadConcurrency returns the upload concurrency to use, mapping the
// 0 sentinel ("unset") to the default of 3 and clamping to [1,16].
func (j Job) EffectiveUploadConcurrency() int {
	n := j.MaxParallelUploads
	if n <= 0 {
		n = 3
	}
	if n > 16 {
		n = 16
	}
	return n
}

// AllStorageDestIDs returns the Job's Primary Destination ID (if > 0) followed
// by all attached Secondary Destination IDs in sort order.
func (j Job) AllStorageDestIDs() []int64 {
	out := make([]int64, 0, 1+len(j.SecondaryDestinations))
	if j.StorageDestID > 0 {
		out = append(out, j.StorageDestID)
	}
	for _, sd := range j.SecondaryDestinations {
		if sd.StorageDestID > 0 {
			out = append(out, sd.StorageDestID)
		}
	}
	return out
}

// UsesStorageDestination reports whether destID is this Job's Primary
// Destination or one of its attached Secondary Destinations.
func (j Job) UsesStorageDestination(destID int64) bool {
	if destID <= 0 {
		return false
	}
	if j.StorageDestID == destID {
		return true
	}
	for _, sd := range j.SecondaryDestinations {
		if sd.StorageDestID == destID {
			return true
		}
	}
	return false
}

// JobDestination attaches an optional Secondary Storage Destination to a Job
// (ADR 0014 / #803). When InheritRetention is true (default), the Job's own
// retention policy applies; when false, the override fields govern pruning
// on this Destination independently.
type JobDestination struct {
	ID               int64     `json:"id,omitempty"`
	JobID            int64     `json:"job_id,omitempty"`
	StorageDestID    int64     `json:"storage_dest_id"`
	StorageDestName  string    `json:"storage_dest_name,omitempty"`
	InheritRetention bool      `json:"inherit_retention"`
	RetentionCount   int       `json:"retention_count"`
	RetentionDays    int       `json:"retention_days"`
	KeepLatest       int       `json:"keep_latest"`
	KeepDaily        int       `json:"keep_daily"`
	KeepWeekly       int       `json:"keep_weekly"`
	KeepMonthly      int       `json:"keep_monthly"`
	KeepYearly       int       `json:"keep_yearly"`
	SortOrder        int       `json:"sort_order"`
	CreatedAt        time.Time `json:"created_at,omitempty"`
}

// UnmarshalJSON defaults InheritRetention to true when omitted from JSON so
// callers attaching a Secondary Destination with only storage_dest_id inherit
// the Job's retention policy per ADR 0014.
func (d *JobDestination) UnmarshalJSON(data []byte) error {
	type alias JobDestination
	aux := struct {
		*alias
		InheritRetention *bool `json:"inherit_retention"`
	}{
		alias: (*alias)(d),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.InheritRetention != nil {
		d.InheritRetention = *aux.InheritRetention
	} else {
		d.InheritRetention = true
	}
	return nil
}

// Roles recorded in job_run_destinations.role (#803 / ADR 0014).
const (
	JobRunDestRolePrimary   = "primary"
	JobRunDestRoleSecondary = "secondary"
)

// JobRunDestination records the per-Destination outcome of a Backup Run
// (ADR 0014 / #803).
type JobRunDestination struct {
	ID              int64      `json:"id"`
	JobRunID        int64      `json:"job_run_id"`
	StorageDestID   int64      `json:"storage_dest_id"`
	StorageDestName string     `json:"storage_dest_name"`
	Role            string     `json:"role"`
	Status          string     `json:"status"`
	Error           string     `json:"error,omitempty"`
	RestorePointID  int64      `json:"restore_point_id,omitempty"`
	SizeBytes       int64      `json:"size_bytes"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

type JobItem struct {
	ID        int64  `json:"id"`
	JobID     int64  `json:"job_id"`
	ItemType  string `json:"item_type"`
	ItemName  string `json:"item_name"`
	ItemID    string `json:"item_id"`
	Settings  string `json:"settings"`
	SortOrder int    `json:"sort_order"`
	// MissingSince is set (RFC3339) when a backup run detected this item no
	// longer exists on the system; nil means present/healthy. Drives the
	// stale-item remediation badge. Never auto-removed — the user clears it
	// by removing the item.
	MissingSince *string `json:"missing_since,omitempty"`
}

// ParsedSettings decodes the item's settings blob into a map.
//
// A blank blob is not an error: it means "no settings" and yields an empty
// map. Rows predating settings normalisation store "" rather than "{}", and
// treating that as corruption made every backup run log a malformed-JSON
// warning for a perfectly ordinary item.
//
// Genuinely malformed JSON still returns an error, so real corruption stays
// visible.
func (i JobItem) ParsedSettings() (map[string]any, error) {
	if strings.TrimSpace(i.Settings) == "" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(i.Settings), &out); err != nil {
		return nil, err
	}
	if out == nil { // literal JSON "null"
		out = map[string]any{}
	}
	return out, nil
}

type JobRun struct {
	ID              int64      `json:"id"`
	JobID           int64      `json:"job_id"`
	Status          string     `json:"status"`
	BackupType      string     `json:"backup_type"`
	RunType         string     `json:"run_type"`
	StartedAt       time.Time  `json:"started_at"`
	CompletedAt     *time.Time `json:"completed_at"`
	Log             string     `json:"log"`
	ItemsTotal      int        `json:"items_total"`
	ItemsDone       int        `json:"items_done"`
	ItemsFailed     int        `json:"items_failed"`
	SizeBytes       int64      `json:"size_bytes"`
	DurationSeconds *int       `json:"duration_seconds"`
	// Retry fields (Task 7). RetryOfRunID identifies the original failed
	// run this is a retry of (nil for non-retry runs). RetryAttempt is
	// 0-indexed (0 = first retry, 1 = second, ...). RetryNextAt is set
	// on a failed run when the scheduler should re-fire it later.
	// Pointer types so the JSON API emits null for unset.
	RetryOfRunID *int64     `json:"retry_of_run_id"`
	RetryAttempt int        `json:"retry_attempt"`
	RetryNextAt  *time.Time `json:"retry_next_at"`
	// Stall visibility (#265). StalledAt is set once the runner's watchdog
	// judges a run to have stopped making progress, with StallReason carrying
	// the operator-facing explanation. Status deliberately stays "running":
	// the run genuinely has not finished, and a handler wedged in an
	// uncancellable call may never let it finish. These fields are what let
	// the API and UI tell a working backup apart from a stuck one, which
	// previously read identically.
	StalledAt   *time.Time `json:"stalled_at"`
	StallReason string     `json:"stall_reason"`
	// Review metadata is separate from the original run outcome.
	AcknowledgedAt    *time.Time          `json:"acknowledged_at"`
	AcknowledgedBy    *string             `json:"acknowledged_by"`
	AcknowledgeReason *string             `json:"acknowledge_reason"`
	StopRequestedAt   *time.Time          `json:"stop_requested_at,omitempty"`
	StoppedBy         string              `json:"stopped_by,omitempty"`
	Destinations      []JobRunDestination `json:"destinations,omitempty"`
}

type RestorePoint struct {
	ID                   int64     `json:"id"`
	JobRunID             int64     `json:"job_run_id"`
	JobID                int64     `json:"job_id"`
	StorageDestID        int64     `json:"storage_dest_id"`
	StorageDestName      string    `json:"storage_dest_name,omitempty"`
	BackupType           string    `json:"backup_type"`
	StoragePath          string    `json:"storage_path"`
	Metadata             string    `json:"metadata"`
	SizeBytes            int64     `json:"size_bytes"`
	ParentRestorePointID int64     `json:"parent_restore_point_id"`
	SourceID             int64     `json:"source_id"`
	ManifestID           []byte    `json:"manifest_id,omitempty"`
	LegacySource         string    `json:"legacy_source,omitempty"`
	LegacySetID          int64     `json:"legacy_set_id,omitempty"`
	LegacyAvailable      bool      `json:"legacy_available"`
	CreatedAt            time.Time `json:"created_at"`
	// UnavailableReason says why the snapshot of a point on a PBS Destination
	// was not found the last time Vault looked. Empty means nothing is known to
	// be wrong. The record stays, because the snapshot can come back (#1128).
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	// PBSSeenOn is the server and datastore that last listed the snapshot.
	PBSSeenOn string `json:"-"`
}

// EffectiveStorageDestID returns the Storage Destination ID that holds rp,
// falling back to job.StorageDestID for rows predating #803.
func EffectiveStorageDestID(rp RestorePoint, job Job) int64 {
	if rp.StorageDestID > 0 {
		return rp.StorageDestID
	}
	return job.StorageDestID
}

// IsLegacy reports whether this restore point was imported as read-only legacy
// migration history rather than created by a native Vault backup run (ADR 0011).
func (rp RestorePoint) IsLegacy() bool {
	return rp.LegacySource != "" || rp.LegacySetID != 0
}

// Available reports whether nothing is known to be wrong with the backup of this
// Restore Point. Whoever picks the newest Restore Point to restore or to show as
// the latest one skips those that are not.
func (rp RestorePoint) Available() bool { return rp.UnavailableReason == "" }

// CountsAsBackup reports whether the Restore Point is a sign of life of its Job.
// One imported from PBS is not: its time comes from another server.
func (rp RestorePoint) CountsAsBackup() bool { return rp.Available() && !rp.ImportedFromPBS() }

// NewestAvailable returns the first available Restore Point of a list that has
// the newest first, or nil.
func NewestAvailable(points []RestorePoint) *RestorePoint {
	for i := range points {
		if points[i].Available() {
			return &points[i]
		}
	}
	return nil
}

type StorageDestination struct {
	ID                    int64      `json:"id"`
	Name                  string     `json:"name"`
	Type                  string     `json:"type"`
	Config                string     `json:"config"`
	DedupEnabled          bool       `json:"dedup_enabled"`
	LastHealthCheckAt     *time.Time `json:"last_health_check_at"`
	LastHealthCheckStatus string     `json:"last_health_check_status"`
	LastHealthCheckError  string     `json:"last_health_check_error"`
	ConsecutiveFailures   int        `json:"consecutive_failures"`
	BreakerState          string     `json:"breaker_state"`
	BreakerOpenedAt       *time.Time `json:"breaker_opened_at,omitempty"`
	BackupDatabaseEnabled bool       `json:"backup_database_enabled"`
	// Capacity (spec 2026-05-26). Six new columns mirror the
	// LastHealthCheck* pattern: four nullable numeric/time fields
	// (pointer types so SQL NULL round-trips cleanly through database/sql)
	// plus two plain TEXT columns defaulting to ''. CapacityProbedAt == nil
	// means "never probed"; the API returns capacity:null in that case.
	CapacityTotalBytes *int64     `json:"capacity_total_bytes,omitempty"`
	CapacityUsedBytes  *int64     `json:"capacity_used_bytes,omitempty"`
	CapacityFreeBytes  *int64     `json:"capacity_free_bytes,omitempty"`
	CapacityProbedAt   *time.Time `json:"capacity_probed_at,omitempty"`
	CapacitySource     string     `json:"capacity_source"`
	CapacityError      string     `json:"capacity_error"`
	// AnomalySensitivity is a per-destination sensitivity override
	// ("strict", "balanced", "permissive"). Empty string means use the
	// global default.
	AnomalySensitivity string `json:"anomaly_sensitivity"`
	// StageBesideDestination specifies whether classic backups using this local
	// destination should stage temporary files beside the destination (<path>/.vault-stage)
	// rather than on discovered cache pools (issue #366).
	StageBesideDestination bool `json:"stage_beside_destination"`
	// ReadOnly and MigrationSource mark read-only legacy storage destinations
	// created during guided migration (ADR 0011 / #758).
	ReadOnly        bool   `json:"read_only"`
	MigrationSource string `json:"migration_source,omitempty"`
	// CountsAsOffsite overrides whether Restore Points here count as an
	// offsite copy (#785). nil uses the backend default; see IsOffsite.
	CountsAsOffsite *bool `json:"counts_as_offsite"`
	// HealthCheckOnDemand turns off the periodic background health check for
	// this Destination (#961), for storage that is powered off between
	// backup windows. Its health is then checked only when a run starts or
	// the operator asks.
	HealthCheckOnDemand bool      `json:"health_check_on_demand"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Check returns a *destsupport.UnsupportedError when the Destination does not
// support action.
func (d StorageDestination) Check(action destsupport.Action) error {
	return destsupport.Check(d.Type, d.DedupEnabled, action)
}

// Supports reports whether the Destination supports action.
func (d StorageDestination) Supports(action destsupport.Action) bool {
	return destsupport.Supports(d.Type, d.DedupEnabled, action)
}

// Support returns what the Destination supports, as the API reports it.
func (d StorageDestination) Support() map[destsupport.Action]bool {
	return destsupport.All(d.Type, d.DedupEnabled)
}

// offsiteBackendTypes are the backends that default to an offsite copy: they
// write to another machine. A local path is on this server unless the
// operator says otherwise (an Unassigned Devices drive taken off-site).
var offsiteBackendTypes = map[string]bool{
	"s3":     true,
	"sftp":   true,
	"webdav": true,
	"smb":    true,
	"nfs":    true,
	"gdrive": true,
	"pbs":    true,
}

// IsOffsite reports whether Restore Points on this destination count as an
// offsite copy: the explicit override when set, else the backend default.
func (d StorageDestination) IsOffsite() bool {
	if d.CountsAsOffsite != nil {
		return *d.CountsAsOffsite
	}
	return offsiteBackendTypes[d.Type]
}

// IsReadOnlyLegacy reports whether this storage destination is a read-only
// legacy migration source that Vault must never mutate or clean up (ADR 0011).
func (d StorageDestination) IsReadOnlyLegacy() bool {
	return d.ReadOnly || d.MigrationSource != ""
}

type ActivityLogEntry struct {
	ID        int64     `json:"id"`
	Level     string    `json:"level"`
	Category  string    `json:"category"`
	Message   string    `json:"message"`
	Details   string    `json:"details"`
	CreatedAt time.Time `json:"created_at"`
	// RunGone marks an entry whose run, and so its run log, has since been deleted.
	RunGone bool `json:"run_gone,omitempty"`
}

// RunLogEntry is one line in a run's streaming log (issue #328).
// Entries cascade-delete with their job_runs row.
type RunLogEntry struct {
	ID      int64     `json:"id"`
	RunID   int64     `json:"run_id"`
	Ts      time.Time `json:"ts"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	Data    string    `json:"data"`
}

// VerifyRun records one execution of restore-point verification. Mode is
// "quick" (storage HEAD + size compare) or "deep" (full read + SHA-256
// re-compute). Status transitions running -> passed | failed | cancelled.
type VerifyRun struct {
	ID             int64      `json:"id"`
	RestorePointID int64      `json:"restore_point_id"`
	Mode           string     `json:"mode"`
	Status         string     `json:"status"`
	FilesChecked   int        `json:"files_checked"`
	FilesFailed    int        `json:"files_failed"`
	BytesRead      int64      `json:"bytes_read"`
	StartedAt      time.Time  `json:"started_at"`
	CompletedAt    *time.Time `json:"completed_at"`
	ErrorSummary   string     `json:"error_summary"`
	Warnings       string     `json:"warnings,omitempty"`
}

// Anomaly represents a detected anomaly event in the system.
// state is one of: open, resolved, acknowledged, expected.
type Anomaly struct {
	ID             int64      `json:"id"`
	Fingerprint    string     `json:"fingerprint"`
	Detector       string     `json:"detector"`
	Severity       string     `json:"severity"`
	ScopeKind      string     `json:"scope_kind"`
	ScopeID        int64      `json:"scope_id"`
	Metric         string     `json:"metric"`
	Observed       float64    `json:"observed"`
	Expected       *float64   `json:"expected,omitempty"`
	Deviation      *float64   `json:"deviation,omitempty"`
	JobRunID       *int64     `json:"job_run_id,omitempty"`
	Summary        string     `json:"summary"`
	Details        string     `json:"details"`
	State          string     `json:"state"`
	FirstSeenAt    time.Time  `json:"first_seen_at"`
	LastSeenAt     time.Time  `json:"last_seen_at"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
	AcknowledgedAt *time.Time `json:"acknowledged_at,omitempty"`
	AckAction      string     `json:"ack_action,omitempty"`
	AckBy          string     `json:"ack_by,omitempty"`
	AckReason      string     `json:"ack_reason,omitempty"`
	NotifiedAt     *time.Time `json:"notified_at,omitempty"`
}

// JobBaseline holds the statistical baseline for a single job, computed
// from its historical run samples. Used by drift detectors to score new runs.
type JobBaseline struct {
	JobID          int64     `json:"job_id"`
	SampleCount    int       `json:"sample_count"`
	BytesMedian    float64   `json:"bytes_median"`
	BytesMAD       float64   `json:"bytes_mad"`
	DurationMedian float64   `json:"duration_median"`
	DurationMAD    float64   `json:"duration_mad"`
	FailureRate    float64   `json:"failure_rate"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CapacitySample is a single point-in-time capacity measurement for a
// storage destination. The sampler appends rows; the detector reads them
// to compute a linear regression over a rolling window.
type CapacitySample struct {
	ID         int64     `json:"id"`
	DestID     int64     `json:"dest_id"`
	SampledAt  time.Time `json:"sampled_at"`
	FreeBytes  int64     `json:"free_bytes"`
	TotalBytes int64     `json:"total_bytes"`
}

// ReplicationSource represents a remote Vault server that this instance pulls
// backups from for disaster recovery. Only jobs created on the remote server
// (source_id == 0 there) are imported; its own replicas are skipped (#440).
type ReplicationSource struct {
	ID             int64      `json:"id"`
	Name           string     `json:"name"`
	Type           string     `json:"type"`
	URL            string     `json:"url"`
	Config         string     `json:"config"`
	StorageDestID  int64      `json:"storage_dest_id"`
	Schedule       string     `json:"schedule"`
	Enabled        bool       `json:"enabled"`
	LastSyncAt     *time.Time `json:"last_sync_at"`
	LastSyncStatus string     `json:"last_sync_status"`
	LastSyncError  string     `json:"last_sync_error"`
	// Per-sync summary of the most recent run (#287), persisted so the UI can
	// show an explicit up-to-date / synced / failed state on load, not only
	// via the transient completion event. LastSyncSuccessAt is the last time a
	// sync fully succeeded (nil until the first clean sync).
	LastSyncJobsSynced    int        `json:"last_sync_jobs_synced"`
	LastSyncJobsFailed    int        `json:"last_sync_jobs_failed"`
	LastSyncRestorePoints int        `json:"last_sync_restore_points"`
	LastSyncBytes         int64      `json:"last_sync_bytes"`
	LastSyncSuccessAt     *time.Time `json:"last_sync_success_at"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// MountSession records an active or past FUSE mount of a backup restore point (#312).
type MountSession struct {
	ID             int64      `json:"id"`
	JobID          int64      `json:"job_id"`
	JobName        string     `json:"job_name,omitempty"`
	RestorePointID *int64     `json:"restore_point_id,omitempty"`
	StorageDestID  int64      `json:"storage_dest_id"`
	StorageName    string     `json:"storage_name,omitempty"`
	MountPath      string     `json:"mount_path"`
	Status         string     `json:"status"` // active, stopped, crashed, failed
	StartedAt      time.Time  `json:"started_at"`
	StoppedAt      *time.Time `json:"stopped_at,omitempty"`
	LastActivityAt time.Time  `json:"last_activity_at"`
	Error          string     `json:"error,omitempty"`
}

// IgnoredItem represents a discovered container or VM explicitly excluded by
// the operator from backup protection tracking and automatic container
// inclusion (#834).
type IgnoredItem struct {
	ItemType  string    `json:"item_type"`
	ItemName  string    `json:"item_name"`
	CreatedAt time.Time `json:"created_at"`
}

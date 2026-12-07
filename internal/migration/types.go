package migration

import (
	"errors"
	"time"
)

// Domain constants for AppData Backup guided migration.
const (
	SourceKindAppdataBackup     = "appdata.backup"
	SourceKindAppdataBackupBeta = "appdata.backup.beta"
	SourceKindManual            = "manual"

	SessionStatusDiscovered         = "discovered"
	SessionStatusNeedsAttention     = "needs_attention"
	SessionStatusNeedsReview        = "needs_review"
	SessionStatusReadyForBackup     = "ready_for_backup"
	SessionStatusValidationRequired = "validation_required"
	SessionStatusReadyForCutover    = "ready_for_cutover"
	SessionStatusCompleted          = "completed"
	SessionStatusSourceUnavailable  = "source_unavailable"
	SessionStatusCancelled          = "cancelled"

	ReviewStatusPending   = "pending"
	ReviewStatusCompleted = "completed"

	ReviewResolutionPending  = "pending"
	ReviewResolutionAccepted = "accepted"
	ReviewResolutionReplaced = "replaced"
	ReviewResolutionRemoved  = "removed"

	SetStateOK         = "ok"
	SetStateFailed     = "failed"
	SetStateIncomplete = "incomplete"
	SetStateFlashOnly  = "flash_only"

	ArtifactTypeContainerArchive = "container_archive"
	ArtifactTypeTemplate         = "template"
	ArtifactTypeExtraFiles       = "extra_files"
	ArtifactTypeVMMetadata       = "vm_metadata"
	ArtifactTypeFlashBackup      = "flash_backup"
	ArtifactTypeConfig           = "config"
	ArtifactTypeLog              = "log"
	ArtifactTypeDebugLog         = "debug_log"
	ArtifactTypeChecksums        = "checksums"
	ArtifactTypeFlashOnlyMarker  = "flash_only_marker"
	ArtifactTypeUnknown          = "unknown"

	IntegrityStatusUnchecked   = "unchecked"
	IntegrityStatusChecking    = "checking"
	IntegrityStatusVerified    = "verified"
	IntegrityStatusUnverified  = "unverified"
	IntegrityStatusFailed      = "failed"
	IntegrityStatusUnavailable = "unavailable"
	// IntegrityStatusMissing is retained as an alias for unavailable artifacts.
	IntegrityStatusMissing = IntegrityStatusUnavailable

	WarningSeverityInfo    = "info"
	WarningSeverityWarning = "warning"
	WarningSeverityError   = "error"

	ReconstructModeCreateNew      = "create_new"
	ReconstructModeAppendExisting = "append_existing"
	ReconstructModeSkip           = "skip"
)

// Sentinel errors returned by Service methods for HTTP status mapping.
var (
	ErrInvalidInput         = errors.New("invalid migration input")
	ErrNotFound             = errors.New("migration session not found")
	ErrSourceNotFound       = errors.New("AppData Backup source not found")
	ErrOperationCancelled   = errors.New("migration operation cancelled")
	ErrHostileArchive       = errors.New("archive failed safety validation")
	ErrUnsupportedArtifact  = errors.New("artifact format does not support archive browsing")
	ErrConflict             = errors.New("migration naming or destination conflict")
	ErrSourceUnavailable    = errors.New("legacy artifact source is unavailable")
	ErrIntegrityFailed      = errors.New("legacy artifact failed integrity verification")
	ErrDestinationCollision = errors.New("restore destination already contains conflicting files")
	ErrInPlaceUnsupported   = errors.New("artifact type is not eligible for in-place restoration")
	ErrUnsafeInPlaceTarget  = errors.New("in-place restore target path failed safety validation")
	ErrApprovalPlanMismatch = errors.New("in-place restore plan changed since approval; a new review is required")
	ErrApprovalExpired      = errors.New("in-place restore approval has expired; a new review is required")
	ErrApprovalConsumed     = errors.New("in-place restore approval has already been used")
)

// Warning describes a non-fatal issue, unsupported input, or source-loss notice.
// Warnings must never contain secrets, credentials, or hook script paths/contents.
type Warning struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Subject  string `json:"subject,omitempty"`
}

// PluginCandidate represents a well-known local AppData Backup plugin config path.
type PluginCandidate struct {
	SourceKind string
	ConfigPath string
}

// DetectResult is returned by GET /api/v1/migrations/appdata/detect.
type DetectResult struct {
	Detected bool             `json:"detected"`
	Sources  []DetectedSource `json:"sources"`
}

// DetectedSource describes one automatically detected AppData Backup installation.
type DetectedSource struct {
	SourceKind string                    `json:"source_kind"`
	ConfigPath string                    `json:"config_path"`
	Readable   bool                      `json:"readable"`
	Schedules  []DetectedScheduleSummary `json:"schedules"`
	Warnings   []Warning                 `json:"warnings"`
}

// DetectedScheduleSummary is a lightweight schedule preview for detection results.
type DetectedScheduleSummary struct {
	ScheduleKey string `json:"schedule_key"`
	Label       string `json:"label"`
	SourceRoot  string `json:"source_root"`
	Accessible  bool   `json:"accessible"`
}

// DiscoverRequest is the JSON body for POST /api/v1/migrations/appdata/sessions/discover.
type DiscoverRequest struct {
	Mode       string `json:"mode"` // "auto" or "manual"
	ConfigPath string `json:"config_path,omitempty"`
	SourcePath string `json:"source_path,omitempty"`
}

// ScheduleSettingsSummary is the allowlisted, redacted summary of one AppData Backup
// schedule's settings. It intentionally omits raw config blobs, credentials, and
// hook script paths or contents.
type ScheduleSettingsSummary struct {
	SettingsVersion        int                          `json:"settings_version,omitempty"`
	ScheduleKey            string                       `json:"schedule_key"`
	Label                  string                       `json:"label"`
	Destination            string                       `json:"destination"`
	AllowedSources         []string                     `json:"allowed_sources,omitempty"`
	BackupMethod           string                       `json:"backup_method,omitempty"`
	SnapshotMode           bool                         `json:"snapshot_mode"`
	Compression            string                       `json:"compression,omitempty"`
	CompressionCPULimit    int                          `json:"compression_cpu_limit,omitempty"`
	FlashBackup            bool                         `json:"flash_backup"`
	HasFlashBackupCopy     bool                         `json:"has_flash_backup_copy"`
	BackupVMMeta           bool                         `json:"backup_vm_meta"`
	IncludeFiles           []string                     `json:"include_files,omitempty"`
	GlobalExclusions       []string                     `json:"global_exclusions,omitempty"`
	IgnoreExclusionCase    bool                         `json:"ignore_exclusion_case"`
	Frequency              string                       `json:"frequency,omitempty"`
	FrequencyWeekday       int                          `json:"frequency_weekday,omitempty"`
	FrequencyDayOfMonth    int                          `json:"frequency_day_of_month,omitempty"`
	FrequencyHour          int                          `json:"frequency_hour,omitempty"`
	FrequencyMinute        int                          `json:"frequency_minute,omitempty"`
	FrequencyCustom        string                       `json:"frequency_custom,omitempty"`
	RetentionMode          string                       `json:"retention_mode,omitempty"`
	DeleteBackupsOlderThan int                          `json:"delete_backups_older_than,omitempty"`
	KeepMinBackups         int                          `json:"keep_min_backups,omitempty"`
	KeepDaily              int                          `json:"keep_daily,omitempty"`
	KeepWeekly             int                          `json:"keep_weekly,omitempty"`
	KeepMonthly            int                          `json:"keep_monthly,omitempty"`
	KeepYearly             int                          `json:"keep_yearly,omitempty"`
	Notification           string                       `json:"notification,omitempty"`
	SuccessLogWanted       bool                         `json:"success_log_wanted"`
	UpdateLogWanted        bool                         `json:"update_log_wanted"`
	ContainerOrderMode     string                       `json:"container_order_mode,omitempty"`
	ContainerOrder         []string                     `json:"container_order,omitempty"`
	ExtraContainers        []string                     `json:"extra_containers,omitempty"`
	DefaultSkip            bool                         `json:"default_skip"`
	DefaultDontStop        bool                         `json:"default_dont_stop"`
	DefaultVerifyBackup    bool                         `json:"default_verify_backup"`
	DefaultIgnoreErrors    bool                         `json:"default_ignore_errors"`
	DefaultUpdateContainer bool                         `json:"default_update_container"`
	DefaultSkipBackup      bool                         `json:"default_skip_backup"`
	DefaultBackupExtVols   bool                         `json:"default_backup_ext_volumes"`
	ContainerOverrides     map[string]ContainerOverride `json:"container_overrides,omitempty"`
	ConfiguredHookSlots    []string                     `json:"configured_hook_slots,omitempty"`
}

// ContainerOverride holds allowlisted per-container settings from AppData Backup.
type ContainerOverride struct {
	Skip             string   `json:"skip,omitempty"`
	SkipBackup       string   `json:"skip_backup,omitempty"`
	Group            string   `json:"group,omitempty"`
	BackupExtVolumes string   `json:"backup_ext_volumes,omitempty"`
	UpdateContainer  string   `json:"update_container,omitempty"`
	Exclude          []string `json:"exclude,omitempty"`
	VerifyBackup     string   `json:"verify_backup,omitempty"`
	IgnoreErrors     string   `json:"ignore_errors,omitempty"`
	DontStop         string   `json:"dont_stop,omitempty"`
}

// SessionSummary aggregates inventory counts across a MigrationSession.
type SessionSummary struct {
	ScheduleCount        int   `json:"schedule_count"`
	SetCount             int   `json:"set_count"`
	SetsOK               int   `json:"sets_ok"`
	SetsFailed           int   `json:"sets_failed"`
	SetsIncomplete       int   `json:"sets_incomplete"`
	SetsFlashOnly        int   `json:"sets_flash_only"`
	SetsUnavailable      int   `json:"sets_unavailable"`
	ImportedSetCount     int   `json:"imported_set_count"`
	ArtifactCount        int   `json:"artifact_count"`
	ContainerArchives    int   `json:"container_archives"`
	Templates            int   `json:"templates"`
	ExtraFiles           int   `json:"extra_files"`
	VMMetadata           int   `json:"vm_metadata"`
	FlashBackups         int   `json:"flash_backups"`
	UnsupportedCount     int   `json:"unsupported_count"`
	TotalSizeBytes       int64 `json:"total_size_bytes"`
	WarningCount         int   `json:"warning_count"`
	ArtifactsUnchecked   int   `json:"artifacts_unchecked"`
	ArtifactsChecking    int   `json:"artifacts_checking"`
	ArtifactsVerified    int   `json:"artifacts_verified"`
	ArtifactsUnverified  int   `json:"artifacts_unverified"`
	ArtifactsFailed      int   `json:"artifacts_failed"`
	ArtifactsUnavailable int   `json:"artifacts_unavailable"`
}

// SessionListItem is a concise view returned by GET /api/v1/migrations/appdata/sessions.
type SessionListItem struct {
	ID                 int64          `json:"id"`
	SourceIdentity     string         `json:"source_identity"`
	SourceKind         string         `json:"source_kind"`
	ConfigPath         string         `json:"config_path"`
	Status             string         `json:"status"`
	NeedsAttention     bool           `json:"needs_attention"`
	HasImportedHistory bool           `json:"has_imported_history"`
	HasLinkedVaultJob  bool           `json:"has_linked_vault_job"`
	Summary            SessionSummary `json:"summary"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// SessionView is the full hydrated view of a MigrationSession with schedules, sets, and artifacts.
type SessionView struct {
	ID                 int64          `json:"id"`
	SourceIdentity     string         `json:"source_identity"`
	SourceKind         string         `json:"source_kind"`
	ConfigPath         string         `json:"config_path"`
	Status             string         `json:"status"`
	ActiveOperation    string         `json:"active_operation,omitempty"`
	NeedsAttention     bool           `json:"needs_attention"`
	Warnings           []Warning      `json:"warnings"`
	Summary            SessionSummary `json:"summary"`
	Schedules          []ScheduleView `json:"schedules"`
	Sets               []SetView      `json:"sets"`
	Reviews            []ReviewView   `json:"reviews"`
	CutoverConfirmedAt *time.Time     `json:"cutover_confirmed_at,omitempty"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// TranslationNote describes a non-blocking advisory note when an AppData Backup
// setting does not map 1:1 to a Vault Job setting (ADR 0012 / #810).
type TranslationNote struct {
	Key         string `json:"key"`
	Category    string `json:"category"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// PreviewItem describes a candidate Vault Job Item (container, Flash Drive Backup,
// or custom folder) discovered from AppData Backup configuration or backup sets.
type PreviewItem struct {
	Key        string `json:"key"`
	ItemType   string `json:"item_type"`
	ItemName   string `json:"item_name"`
	Group      string `json:"group,omitempty"`
	Path       string `json:"path,omitempty"`
	Preset     string `json:"preset,omitempty"`
	Stale      bool   `json:"stale,omitempty"`
	PreChecked bool   `json:"pre_checked"`
}

// ScheduleView is a hydrated schedule inside SessionView.
type ScheduleView struct {
	ID                        int64                    `json:"id"`
	ScheduleKey               string                   `json:"schedule_key"`
	SourceRoot                string                   `json:"source_root"`
	Label                     string                   `json:"label"`
	LegacyJobID               int64                    `json:"legacy_job_id"`
	ProductionJobID           int64                    `json:"production_job_id"`
	ProductionDestID          int64                    `json:"production_dest_id"`
	ProposedLegacyJobName     string                   `json:"proposed_legacy_job_name"`
	ProposedProductionJobName string                   `json:"proposed_production_job_name"`
	ProposedDestName          string                   `json:"proposed_dest_name"`
	SettingsSummary           *ScheduleSettingsSummary `json:"settings_summary,omitempty"`
	ReviewStatus              string                   `json:"review_status"`
	ValidationStatus          string                   `json:"validation_status"`
	ReadinessStatus           string                   `json:"readiness_status"`
	ScheduleLocked            bool                     `json:"schedule_locked"`
	ScheduleEnabled           bool                     `json:"schedule_enabled"`
	Notes                     []TranslationNote        `json:"notes"`
	MissingContainers         []string                 `json:"missing_containers"`
	PreviewContainers         []string                 `json:"preview_containers,omitempty"`
	PreviewItems              []PreviewItem            `json:"preview_items,omitempty"`
}

// SetView is a hydrated backup set inside SessionView.
type SetView struct {
	ID                     int64          `json:"id"`
	ScheduleKey            string         `json:"schedule_key"`
	SetName                string         `json:"set_name"`
	SetPath                string         `json:"set_path"`
	OriginalTimestamp      *time.Time     `json:"original_timestamp,omitempty"`
	SetState               string         `json:"set_state"`
	FlashOnly              bool           `json:"flash_only"`
	SizeBytes              int64          `json:"size_bytes"`
	Available              bool           `json:"available"`
	ImportedRestorePointID int64          `json:"imported_restore_point_id"`
	Warnings               []Warning      `json:"warnings"`
	Artifacts              []ArtifactView `json:"artifacts"`
}

// ArtifactView is a hydrated artifact inside SetView.
type ArtifactView struct {
	ID              int64      `json:"id"`
	SetID           int64      `json:"set_id"`
	ArtifactName    string     `json:"artifact_name"`
	ArtifactType    string     `json:"artifact_type"`
	ContainerName   string     `json:"container_name,omitempty"`
	Compression     string     `json:"compression,omitempty"`
	SizeBytes       int64      `json:"size_bytes"`
	SHA256Expected  string     `json:"sha256_expected,omitempty"`
	IntegrityStatus string     `json:"integrity_status"`
	IntegrityError  string     `json:"integrity_error,omitempty"`
	Available       bool       `json:"available"`
	Supported       bool       `json:"supported"`
	Warnings        []Warning  `json:"warnings"`
	VerifiedAt      *time.Time `json:"verified_at,omitempty"`
}

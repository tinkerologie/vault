package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/scheduler"
)

// MaxJobNameLen bounds the job name so a pathological value cannot bloat the
// row or break list rendering. Exported because it is part of what a caller
// must know to submit a Job that will be accepted.
const MaxJobNameLen = 255

// retryMaxLimit mirrors the bound the UI enforces on the same input, so an API
// client cannot persist a value the UI would reject.
const retryMaxLimit = 10

// maxRetention is the most a retention number can be. It is far above any real
// policy; a greater number is a typing error.
const maxRetention = 100000

// maxParallelUploadsLimit is the ceiling MaxParallelUploads is clamped to.
// Job.EffectiveUploadConcurrency bounds it to [1,16] again at use time.
const maxParallelUploadsLimit = 16

// jobEnums lists the accepted values for each free-string job field. Anything
// outside these sets used to persist verbatim and only fail later inside the
// engine, where the error is far from the user's action.
var jobEnums = map[string][]string{
	"backup_type_chain": {"full", "incremental", "differential"},
	"compression":       {"none", "gzip", "zstd"},
	"encryption":        {"none", "age"},
	// "stop_all" is the canonical value everywhere else — config.ContainerStopAll,
	// the runner's batch path, and the value BackupModeSelector.svelte submits.
	// This list said "all_at_once", so saving a job in Batch mode was rejected
	// (issue #261).
	"container_mode": {"one_by_one", "stop_all"},
	// #798: "unraid" follows the Docker-tab order, "custom" the item order.
	"container_order": {db.ContainerOrderUnraid, db.ContainerOrderCustom},
	"vm_mode":         {"snapshot", "cold"},
	"verify_mode":     {"quick", "deep"},
	"notify_on":       {"always", "failure", "never"},
	// #836: what a cold VM backup does when the guest does not shut down.
	"vm_shutdown_failure_policy": {db.VMShutdownPolicyForce, db.VMShutdownPolicyAbort},
}

// validateEnum reports whether value is allowed for field. An empty value is
// accepted: the DB layer applies the column default, and the wizard omits
// fields that do not apply to the selected item types.
func validateEnum(field, value string) error {
	if value == "" {
		return nil
	}
	allowed, ok := jobEnums[field]
	if !ok {
		return nil
	}
	if slices.Contains(allowed, value) {
		return nil
	}
	return invalid(field, "invalid %s %q (expected one of: %s)", field, value, strings.Join(allowed, ", "))
}

// normalize validates a Job's caller-supplied fields and rewrites the ones
// that are clamped rather than rejected, in place. It returns a
// *ValidationError for anything the caller must fix.
//
// Validation and normalisation are one step on purpose: every field that is
// checked is also the field that is trimmed or clamped, and splitting them
// invites a caller to run one without the other — which is how a
// whitespace-only schedule used to reach the scheduler.
func normalize(job *db.Job) error {
	if err := normalizeName(&job.Name); err != nil {
		return err
	}
	// Normalize the schedule in place so a whitespace-only value is stored as
	// "" (manual-only). Otherwise it would pass validation (ValidateSchedule
	// trims internally) yet persist as non-empty, and the scheduler's
	// `Schedule != ""` check would then try to cron-parse "   ", fail, and
	// leave the job marked scheduled but never actually running.
	job.Schedule = strings.TrimSpace(job.Schedule)
	if err := scheduler.ValidateSchedule(job.Schedule); err != nil {
		return invalidCause("schedule", err, "invalid schedule: %s", err.Error())
	}
	// The secondary schedules get the same treatment, for the same reason: an
	// unparseable verify or full-backup cron leaves the job looking scheduled
	// while that entry never registers (#322).
	job.VerifySchedule = strings.TrimSpace(job.VerifySchedule)
	if err := scheduler.ValidateSchedule(job.VerifySchedule); err != nil {
		return invalidCause("verify_schedule", err, "invalid verify schedule: %s", err.Error())
	}
	job.DrillSchedule = strings.TrimSpace(job.DrillSchedule)
	if err := scheduler.ValidateSchedule(job.DrillSchedule); err != nil {
		return invalidCause("drill_schedule", err, "invalid drill schedule: %s", err.Error())
	}
	job.FullBackupSchedule = strings.TrimSpace(job.FullBackupSchedule)
	// A "full" chain has nothing to schedule a full *alongside* — every run is
	// already a full — so the field is dropped rather than silently doubling
	// the job's cadence. Only incremental and differential chains validate it.
	if job.BackupTypeChain == "" || job.BackupTypeChain == "full" {
		job.FullBackupSchedule = ""
	} else if err := scheduler.ValidateSchedule(job.FullBackupSchedule); err != nil {
		return invalidCause("full_backup_schedule", err, "invalid full backup schedule: %s", err.Error())
	}
	for field, value := range map[string]string{
		"backup_type_chain":          job.BackupTypeChain,
		"compression":                job.Compression,
		"encryption":                 job.Encryption,
		"container_mode":             job.ContainerMode,
		"container_order":            job.ContainerOrder,
		"vm_mode":                    job.VMMode,
		"verify_mode":                job.VerifyMode,
		"notify_on":                  job.NotifyOn,
		"vm_shutdown_failure_policy": job.VMShutdownFailurePolicy,
	} {
		if err := validateEnum(field, value); err != nil {
			return err
		}
	}

	for _, f := range []struct {
		name  string
		value int
	}{
		{"retention_count", job.RetentionCount}, {"retention_days", job.RetentionDays},
		{"keep_latest", job.KeepLatest}, {"keep_daily", job.KeepDaily}, {"keep_weekly", job.KeepWeekly},
		{"keep_monthly", job.KeepMonthly}, {"keep_yearly", job.KeepYearly},
	} {
		if f.value < 0 {
			return invalid(f.name, "%s must not be negative", f.name)
		}
		if f.value > maxRetention {
			return invalid(f.name, "%s must be %d or less", f.name, maxRetention)
		}
	}
	if job.RetryMaxOverride != nil && (*job.RetryMaxOverride < 0 || *job.RetryMaxOverride > retryMaxLimit) {
		return invalid("retry_max_override",
			"retry_max_override must be between 0 and %d", retryMaxLimit)
	}

	// max_parallel_uploads is deliberately CLAMPED rather than rejected —
	// Job.EffectiveUploadConcurrency bounds it to [1,16] at use time, and
	// rejecting here would break that contract.
	if job.MaxParallelUploads > maxParallelUploadsLimit {
		job.MaxParallelUploads = maxParallelUploadsLimit
	}
	if job.MaxParallelUploads < 0 {
		job.MaxParallelUploads = 0
	}

	if err := validateStopTimeout("default_stop_timeout_seconds", job.DefaultStopTimeout()); err != nil {
		return err
	}

	// 0 means the default (create) or the saved value (update).
	if t := job.AutoUpdateObserveSeconds; t != 0 && (t < db.MinAutoUpdateObserveSeconds || t > db.MaxAutoUpdateObserveSeconds) {
		return invalid("auto_update_observe_seconds", "auto_update_observe_seconds must be between %d and %d seconds",
			db.MinAutoUpdateObserveSeconds, db.MaxAutoUpdateObserveSeconds)
	}
	if t := job.VMShutdownTimeoutSeconds; t != 0 && (t < MinVMShutdownTimeoutSeconds || t > MaxVMShutdownTimeoutSeconds) {
		return invalid("vm_shutdown_timeout_seconds", "vm_shutdown_timeout_seconds must be between %d and %d seconds",
			MinVMShutdownTimeoutSeconds, MaxVMShutdownTimeoutSeconds)
	}

	job.CompressionLevel = normalizeCompressionLevel(job.Compression, job.CompressionLevel)
	if err := normalizeSecondaryDestinations(job); err != nil {
		return err
	}
	return nil
}

// normalizeName trims and checks a Job name in place.
func normalizeName(name *string) error {
	*name = strings.TrimSpace(*name)
	if *name == "" {
		return invalid("name", "name is required")
	}
	if len(*name) > MaxJobNameLen {
		return invalid("name", "name must be %d characters or fewer", MaxJobNameLen)
	}
	return nil
}

// normalizeSecondaryDestinations validates and normalizes a Job's optional
// Secondary Destinations (#803 / ADR 0014). A nil slice is preserved so Update
// callers that omit the field keep the saved selection.
func normalizeSecondaryDestinations(job *db.Job) error {
	if len(job.SecondaryDestinations) == 0 {
		return nil
	}
	if job.IsLegacyHistory() {
		return invalid("secondary_destinations", "legacy history jobs cannot have secondary destinations")
	}
	if job.SourceID != 0 {
		return invalid("secondary_destinations", "replicated jobs cannot have secondary destinations")
	}
	seen := make(map[int64]struct{}, len(job.SecondaryDestinations))
	for i := range job.SecondaryDestinations {
		sd := &job.SecondaryDestinations[i]
		if sd.StorageDestID <= 0 {
			return invalid("secondary_destinations", "secondary destination storage_dest_id must be a positive integer")
		}
		if job.StorageDestID > 0 && sd.StorageDestID == job.StorageDestID {
			return invalid("secondary_destinations", "secondary destination %d cannot match the primary storage destination", sd.StorageDestID)
		}
		if _, dup := seen[sd.StorageDestID]; dup {
			return invalid("secondary_destinations", "duplicate secondary destination %d", sd.StorageDestID)
		}
		seen[sd.StorageDestID] = struct{}{}
		sd.SortOrder = i
		if sd.InheritRetention {
			sd.RetentionCount = 0
			sd.RetentionDays = 0
			sd.KeepLatest = 0
			sd.KeepDaily = 0
			sd.KeepWeekly = 0
			sd.KeepMonthly = 0
			sd.KeepYearly = 0
			continue
		}
		if sd.RetentionCount < 0 {
			return invalid("secondary_destinations", "secondary destination %d retention_count must not be negative", sd.StorageDestID)
		}
		if sd.RetentionDays < 0 {
			return invalid("secondary_destinations", "secondary destination %d retention_days must not be negative", sd.StorageDestID)
		}
		if sd.KeepLatest < 0 || sd.KeepDaily < 0 || sd.KeepWeekly < 0 || sd.KeepMonthly < 0 || sd.KeepYearly < 0 {
			return invalid("secondary_destinations", "secondary destination %d LTR retention buckets must not be negative", sd.StorageDestID)
		}
		if max(sd.RetentionCount, sd.RetentionDays, sd.KeepLatest, sd.KeepDaily, sd.KeepWeekly, sd.KeepMonthly, sd.KeepYearly) > maxRetention {
			return invalid("secondary_destinations", "secondary destination %d retention numbers must be %d or less", sd.StorageDestID, maxRetention)
		}
	}
	return nil
}

// Bounds of a cold VM graceful shutdown timeout (#836).
const (
	MinVMShutdownTimeoutSeconds = 30
	MaxVMShutdownTimeoutSeconds = 3600
)

// MaxStopTimeoutSeconds bounds a graceful container stop timeout (#798); the
// engine owns the cap.
const MaxStopTimeoutSeconds = engine.MaxStopTimeoutSeconds

// validateStopTimeout accepts 0 (use the next fallback) or 1 to
// MaxStopTimeoutSeconds seconds.
func validateStopTimeout(field string, seconds int) error {
	if seconds < 0 || seconds > MaxStopTimeoutSeconds {
		return invalid(field, "%s must be between 1 and %d seconds, or 0 for the default", field, MaxStopTimeoutSeconds)
	}
	return nil
}

// validateContainerItemSettings checks the per-container orchestration
// overrides (#798). Settings that do not parse are left to the existing
// item handling, which treats them as empty.
func validateContainerItemSettings(items []db.JobItem) error {
	if err := validateContainerItemFields(items); err != nil {
		return err
	}
	return validateGroupsBackSomethingUp(items)
}

// validateGroupsBackSomethingUp rejects a Container Group whose containers
// are all Coordinate stop/start only (#800): such a group would stop and
// start its containers on every run without backing anything up.
func validateGroupsBackSomethingUp(items []db.JobItem) error {
	backed := map[string]bool{}
	var groups []string
	for _, item := range items {
		g := item.ContainerGroup()
		if g == "" {
			continue
		}
		if _, seen := backed[g]; !seen {
			groups = append(groups, g)
		}
		backed[g] = backed[g] || !item.IsCoordinateOnly()
	}
	for _, g := range groups {
		if !backed[g] {
			return invalid("skip_backup", "Container Group %q has no container that is backed up: clear Coordinate stop/start only on at least one of its containers", g)
		}
	}
	return nil
}

func validateContainerItemFields(items []db.JobItem) error {
	for _, item := range items {
		if item.ItemType != "container" {
			continue
		}
		settings, err := item.ParsedSettings()
		if err != nil {
			continue
		}
		if v, ok := settings["no_stop"]; ok && v != nil {
			if _, isBool := v.(bool); !isBool {
				return invalid("no_stop", "no_stop for %s must be true or false", item.ItemName)
			}
		}
		if err := validateContainerGroup(item.ItemName, settings); err != nil {
			return err
		}
		if v, ok := settings["snapshot_resume"]; ok && v != nil {
			if s, isStr := v.(string); !isStr || (s != "inherit" && s != "on" && s != "off") {
				return invalid("snapshot_resume", "snapshot_resume for %s must be inherit, on or off", item.ItemName)
			}
		}
		if v, ok := settings["auto_update"]; ok && v != nil {
			if s, isStr := v.(string); !isStr || (s != "inherit" && s != "on" && s != "off") {
				return invalid("auto_update", "auto_update for %s must be inherit, on or off", item.ItemName)
			}
		}
		v, ok := settings["stop_timeout_seconds"]
		if !ok || v == nil {
			continue
		}
		n, isNum := v.(float64)
		if !isNum || n != float64(int(n)) {
			return invalid("stop_timeout_seconds", "stop_timeout_seconds for %s must be a whole number of seconds", item.ItemName)
		}
		if err := validateStopTimeout("stop_timeout_seconds", int(n)); err != nil {
			return err
		}
	}
	return nil
}

// validateContainerGroup checks Container Group membership (#800): group is
// a name of at most db.MaxContainerGroupNameRunes runes without control
// characters, and skip_backup (Coordinate stop/start only) is a boolean that
// may be true only for a grouped container.
func validateContainerGroup(name string, settings map[string]any) error {
	if v, ok := settings["group"]; ok && v != nil {
		g, isStr := v.(string)
		if !isStr {
			return invalid("group", "group for %s must be a name", name)
		}
		if utf8.RuneCountInString(strings.TrimSpace(g)) > db.MaxContainerGroupNameRunes {
			return invalid("group", "group for %s must be at most %d characters", name, db.MaxContainerGroupNameRunes)
		}
		if strings.IndexFunc(g, unicode.IsControl) >= 0 {
			return invalid("group", "group for %s must not contain control characters", name)
		}
	}
	if v, ok := settings["skip_backup"]; ok && v != nil {
		skip, isBool := v.(bool)
		if !isBool {
			return invalid("skip_backup", "skip_backup for %s must be true or false", name)
		}
		if skip && db.ContainerGroupName(settings) == "" {
			return invalid("skip_backup", "skip_backup for %s needs a Container Group: a container that is not backed up is only stopped and started with its group", name)
		}
	}
	return nil
}

// validateDrillImageSettings checks a container item's custom drill image
// (#855): when set, an image reference such as postgres:16. Only a container
// item has one. Surrounding spaces are not part of the reference, so a value
// with them is refused rather than silently changed in the stored blob.
func validateDrillImageSettings(items []db.JobItem) error {
	for _, item := range items {
		settings, err := item.ParsedSettings()
		if err != nil {
			continue
		}
		v, ok := settings["drill_image"]
		if !ok || v == nil {
			continue
		}
		ref, isStr := v.(string)
		if !isStr {
			return invalid("drill_image", "drill_image for %s must be an image name", item.ItemName)
		}
		if ref == "" {
			continue
		}
		if item.ItemType != "container" {
			return invalid("drill_image", "drill_image for %s: only a container item has a drill image", item.ItemName)
		}
		if err := engine.ValidateDrillImageRef(ref); err != nil {
			return invalid("drill_image", "drill_image for %s: %s", item.ItemName, err.Error())
		}
	}
	return nil
}

// maxDrillTargetName bounds a drill_target container name.
const maxDrillTargetName = 255

// validDrillTargetName reports whether name is a Docker container name.
func validDrillTargetName(name string) bool {
	if name == "" || len(name) > maxDrillTargetName {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || (i > 0 && strings.ContainsRune("_.-", r))
		if !ok {
			return false
		}
	}
	return true
}

// checkDrillTargets checks Drill Targets (#856) against the items: a
// designated container is never a Job item, since drills replace its data;
// and an item's drill_target names a designated container of the item's
// database family, on a container item without a drill_image.
func (i *Intake) checkDrillTargets(items []db.JobItem) error {
	targets, err := i.db.ListDrillTargets(context.Background())
	if err != nil {
		return fmt.Errorf("reading the drill targets: %w", err)
	}
	byName := make(map[string]db.DrillTarget, len(targets))
	for _, t := range targets {
		byName[t.ContainerName] = t
	}
	for _, item := range items {
		if _, ok := byName[item.ItemName]; ok && item.ItemType == "container" {
			return invalid("items", "%s is a drill target: Restore Drills replace its data, so a Job cannot back it up; remove it as a drill target in Disaster Recovery first", item.ItemName)
		}
		settings, err := item.ParsedSettings()
		if err != nil {
			continue
		}
		v, ok := settings["drill_target"]
		if !ok || v == nil {
			continue
		}
		name, isStr := v.(string)
		if !isStr {
			return invalid("drill_target", "drill_target for %s must be a container name", item.ItemName)
		}
		if name == "" {
			continue
		}
		if item.ItemType != "container" {
			return invalid("drill_target", "drill_target for %s: only a container item has a drill target", item.ItemName)
		}
		if !validDrillTargetName(name) {
			return invalid("drill_target", "drill_target for %s must be a container name", item.ItemName)
		}
		if img, _ := settings["drill_image"].(string); img != "" {
			return invalid("drill_target", "%s has a drill image and a drill target; choose one", item.ItemName)
		}
		if name == item.ItemName {
			return invalid("drill_target", "%s cannot be its own drill target", item.ItemName)
		}
		t, ok := byName[name]
		if !ok {
			return invalid("drill_target", "drill_target for %s: %s is not a drill target; add it in Disaster Recovery first", item.ItemName, name)
		}
		kind, _ := settings["database_kind"].(string)
		if kind == "" {
			image, _ := settings["image"].(string)
			kind = string(engine.DetectDatabaseByImage(image))
		}
		if kind != "" && !engine.SameDrillFamily(engine.DatabaseKind(kind), engine.DatabaseKind(t.DBKind)) {
			return invalid("drill_target", "drill_target for %s: %s is a drill target for %s dumps, not %s", item.ItemName, name, t.DBKind, kind)
		}
	}
	return nil
}

// validateSQLiteItemSettings checks the per-item SQLite Online Backup switch
// (#791): when present it must be a boolean, on container and folder items.
func validateSQLiteItemSettings(items []db.JobItem) error {
	for _, item := range items {
		if item.ItemType != "container" && item.ItemType != "folder" {
			continue
		}
		settings, err := item.ParsedSettings()
		if err != nil {
			continue
		}
		if v, ok := settings["sqlite_online_backup"]; ok && v != nil {
			if _, isBool := v.(bool); !isBool {
				return invalid("sqlite_online_backup", "sqlite_online_backup for %s must be true or false", item.ItemName)
			}
		}
	}
	return nil
}

// normalizeCompressionLevel constrains the level to the known set so junk values
// never persist. The level only applies to gzip/zstd, so it is cleared for any
// other algorithm (none/unknown) and for an empty/"default"/unknown level (the
// engine's default); otherwise the recognised fastest/better/best is kept.
func normalizeCompressionLevel(compression, level string) string {
	if compression != "gzip" && compression != "zstd" {
		return ""
	}
	switch level {
	case "fastest", "better", "best":
		return level
	default:
		return ""
	}
}

// folderSourcePath extracts the on-array source path of a folder item, from
// its settings JSON if present and otherwise from an absolute ItemID/ItemName.
func folderSourcePath(item db.JobItem) (string, error) {
	var settings struct {
		Path string `json:"path"`
	}
	if item.Settings != "" {
		if err := json.Unmarshal([]byte(item.Settings), &settings); err != nil {
			return "", err
		}
	}
	if path := strings.TrimSpace(settings.Path); path != "" {
		return path, nil
	}
	if path := strings.TrimSpace(item.ItemID); strings.HasPrefix(path, "/") {
		return path, nil
	}
	if path := strings.TrimSpace(item.ItemName); strings.HasPrefix(path, "/") {
		return path, nil
	}
	return "", nil
}

// pathsOverlap reports whether two paths are equal or one is nested inside the
// other (after cleaning).
func pathsOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || isSubPath(a, b) || isSubPath(b, a)
}

// isSubPath reports whether child is strictly inside parent.
func isSubPath(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolvePath resolves symlinks best-effort so a symlinked destination inside a
// source tree can't slip past the overlap check. When the leaf doesn't exist
// yet (e.g. a not-yet-created backup destination) it resolves the longest
// existing ancestor — catching a symlinked parent — and rejoins the remaining
// tail, falling back to a lexical clean only if nothing in the chain exists.
func resolvePath(p string) string {
	p = filepath.Clean(p)
	cur, tail := p, ""
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p // reached the root without finding an existing path
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}

// folderSourceOverlap returns a reason and true when destPath is the same as,
// inside, or a parent of any folder/flash item's source path — the classic
// "backing itself up" footgun where each run archives the previous run's output
// and the source grows without bound. Flash items are folder-typed, so the
// "folder" guard covers them. An empty destPath (a remote destination with no
// on-array path) never overlaps. Symlinks are resolved so a symlinked
// destination inside a source can't evade the check.
func folderSourceOverlap(destPath string, items []db.JobItem) (string, bool) {
	if strings.TrimSpace(destPath) == "" {
		return "", false
	}
	dest := resolvePath(destPath)
	for _, it := range items {
		if it.ItemType != "folder" {
			continue
		}
		sourcePath, err := folderSourcePath(it)
		if err != nil || sourcePath == "" {
			continue
		}
		if pathsOverlap(resolvePath(sourcePath), dest) {
			return fmt.Sprintf(
				"backup destination %q overlaps the backup source %q — the job would back up into its own source; choose a destination outside the source tree",
				filepath.Clean(destPath), filepath.Clean(sourcePath)), true
		}
	}
	return "", false
}

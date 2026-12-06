package migration

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const maxConfigFileBytes = 2 * 1024 * 1024 // 2 MiB safety cap

// flexInt decodes a PHP-generated JSON value that may be an integer, float, or string.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == `""` {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("invalid integer string %q: %w", s, err)
		}
		*f = flexInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexInt(n)
		return nil
	}
	var fl float64
	if err := json.Unmarshal(data, &fl); err != nil {
		return err
	}
	*f = flexInt(int(fl))
	return nil
}

// flexPathList decodes either a JSON array of strings or a newline-delimited string.
type flexPathList []string

func (f *flexPathList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == `""` {
		*f = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []string
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			item = strings.TrimSpace(item)
			if item != "" {
				out = append(out, item)
			}
		}
		*f = out
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	*f = out
	return nil
}

// rawAppdataConfig is the strictly allowlisted schema for AppData Backup config.json.
// Unknown keys are ignored during unmarshaling and never persisted.
type rawAppdataConfig struct {
	SettingsVersion flexInt `json:"settingsVersion"`

	// Core & destination
	Destination         string       `json:"destination"`
	AllowedSources      flexPathList `json:"allowedSources"`
	BackupMethod        string       `json:"backupMethod"`
	SnapshotMode        string       `json:"snapshotMode"`
	Compression         string       `json:"compression"`
	CompressionCPULimit flexInt      `json:"compressionCpuLimit"`
	FlashBackup         string       `json:"flashBackup"`
	FlashBackupCopy     string       `json:"flashBackupCopy"`
	BackupVMMeta        string       `json:"backupVMMeta"`
	IncludeFiles        flexPathList `json:"includeFiles"`
	GlobalExclusions    flexPathList `json:"globalExclusions"`
	IgnoreExclusionCase string       `json:"ignoreExclusionCase"`

	// Main schedule
	BackupFrequency           string  `json:"backupFrequency"`
	BackupFrequencyWeekday    flexInt `json:"backupFrequencyWeekday"`
	BackupFrequencyDayOfMonth flexInt `json:"backupFrequencyDayOfMonth"`
	BackupFrequencyHour       flexInt `json:"backupFrequencyHour"`
	BackupFrequencyMinute     flexInt `json:"backupFrequencyMinute"`
	BackupFrequencyCustom     string  `json:"backupFrequencyCustom"`

	// Retention
	RetentionMode          string  `json:"retentionMode"`
	DeleteBackupsOlderThan flexInt `json:"deleteBackupsOlderThan"`
	KeepMinBackups         flexInt `json:"keepMinBackups"`
	KeepDaily              flexInt `json:"keepDaily"`
	KeepWeekly             flexInt `json:"keepWeekly"`
	KeepMonthly            flexInt `json:"keepMonthly"`
	KeepYearly             flexInt `json:"keepYearly"`

	// Notifications
	Notification     string `json:"notification"`
	SuccessLogWanted string `json:"successLogWanted"`
	UpdateLogWanted  string `json:"updateLogWanted"`

	// Containers
	Defaults          rawContainerDefaults           `json:"defaults"`
	ContainerOrderMod string                         `json:"containerOrderMode"`
	ContainerOrder    []string                       `json:"containerOrder"`
	ContainerSettings map[string]rawContainerSetting `json:"containerSettings"`

	// Hook scripts — ONLY checked for non-empty presence; paths/contents are never persisted or logged.
	PreRunScript              string `json:"preRunScript"`
	PreBackupScript           string `json:"preBackupScript"`
	PreContainerBackupScript  string `json:"preContainerBackupScript"`
	PostContainerBackupScript string `json:"postContainerBackupScript"`
	PostBackupScript          string `json:"postBackupScript"`
	PostRunScript             string `json:"postRunScript"`

	// Extra schedule
	ExtraSchedule               string                         `json:"extraSchedule"`
	ExtraDestination            string                         `json:"extraDestination"`
	ExtraFrequency              string                         `json:"extraFrequency"`
	ExtraFrequencyWeekday       flexInt                        `json:"extraFrequencyWeekday"`
	ExtraFrequencyDayOfMonth    flexInt                        `json:"extraFrequencyDayOfMonth"`
	ExtraFrequencyHour          flexInt                        `json:"extraFrequencyHour"`
	ExtraFrequencyMinute        flexInt                        `json:"extraFrequencyMinute"`
	ExtraFrequencyCustom        string                         `json:"extraFrequencyCustom"`
	ExtraRetentionMode          string                         `json:"extraRetentionMode"`
	ExtraDeleteBackupsOlderThan flexInt                        `json:"extraDeleteBackupsOlderThan"`
	ExtraKeepMinBackups         flexInt                        `json:"extraKeepMinBackups"`
	ExtraKeepDaily              flexInt                        `json:"extraKeepDaily"`
	ExtraKeepWeekly             flexInt                        `json:"extraKeepWeekly"`
	ExtraKeepMonthly            flexInt                        `json:"extraKeepMonthly"`
	ExtraKeepYearly             flexInt                        `json:"extraKeepYearly"`
	ExtraContainers             []string                       `json:"extraContainers"`
	ExtraContainerOrder         []string                       `json:"extraContainerOrder"`
	ExtraContainerSettings      map[string]rawContainerSetting `json:"extraContainerSettings"`
	ExtraBackupMethod           string                         `json:"extraBackupMethod"`
	ExtraSnapshotMode           string                         `json:"extraSnapshotMode"`
	ExtraCompression            string                         `json:"extraCompression"`
	ExtraCompressionCPULimit    flexInt                        `json:"extraCompressionCpuLimit"`
	ExtraNotification           string                         `json:"extraNotification"`
	ExtraSuccessLogWanted       string                         `json:"extraSuccessLogWanted"`
	ExtraUpdateLogWanted        string                         `json:"extraUpdateLogWanted"`
	ExtraFlashBackup            string                         `json:"extraFlashBackup"`
	ExtraFlashBackupCopy        string                         `json:"extraFlashBackupCopy"`
	ExtraBackupVMMeta           string                         `json:"extraBackupVMMeta"`
	ExtraIncludeFiles           flexPathList                   `json:"extraIncludeFiles"`
	ExtraGlobalExclusionsOwn    string                         `json:"extraGlobalExclusionsOwn"`
	ExtraGlobalExclusions       flexPathList                   `json:"extraGlobalExclusions"`
	ExtraScripts                string                         `json:"extraScripts"`
	ExtraPreRunScript           string                         `json:"extraPreRunScript"`
	ExtraPreBackupScript        string                         `json:"extraPreBackupScript"`
	ExtraPreContainerScript     string                         `json:"extraPreContainerBackupScript"`
	ExtraPostContainerScript    string                         `json:"extraPostContainerBackupScript"`
	ExtraPostBackupScript       string                         `json:"extraPostBackupScript"`
	ExtraPostRunScript          string                         `json:"extraPostRunScript"`
	ExtraDefaultUpdateContainer string                         `json:"extraDefaultUpdateContainer"`
	ExtraDefaultDontStop        string                         `json:"extraDefaultDontStop"`
	ExtraDefaultVerifyBackup    string                         `json:"extraDefaultVerifyBackup"`
	ExtraDefaultIgnoreErrors    string                         `json:"extraDefaultIgnoreBackupErrors"`
}

type rawContainerDefaults struct {
	Skip             string       `json:"skip"`
	DontStop         string       `json:"dontStop"`
	VerifyBackup     string       `json:"verifyBackup"`
	IgnoreErrors     string       `json:"ignoreBackupErrors"`
	UpdateContainer  string       `json:"updateContainer"`
	SkipBackup       string       `json:"skipBackup"`
	Group            string       `json:"group"`
	BackupExtVolumes string       `json:"backupExtVolumes"`
	Exclude          flexPathList `json:"exclude"`
}

type rawContainerSetting struct {
	Skip             string       `json:"skip"`
	SkipBackup       string       `json:"skipBackup"`
	Group            string       `json:"group"`
	BackupExtVolumes string       `json:"backupExtVolumes"`
	UpdateContainer  string       `json:"updateContainer"`
	Exclude          flexPathList `json:"exclude"`
	VerifyBackup     string       `json:"verifyBackup"`
	IgnoreErrors     string       `json:"ignoreBackupErrors"`
	DontStop         string       `json:"dontStop"`
}

// ParsedConfig is the sanitized, allowlisted result of reading an AppData Backup config.json.
type ParsedConfig struct {
	SettingsVersion int
	Schedules       []ScheduleSettingsSummary
	Warnings        []Warning
}

func isYes(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "yes")
}

func fallbackStr(val, fb string) string {
	if strings.TrimSpace(val) == "" {
		return fb
	}
	return strings.TrimSpace(val)
}

func hasDcronSuffix(expr string) bool {
	upper := strings.ToUpper(expr)
	return strings.Contains(upper, "ID=") || strings.Contains(upper, "AFTER=") || strings.Contains(upper, "FREQ=")
}

func collectHookSlots(hooks map[string]string) []string {
	var slots []string
	for slot, val := range hooks {
		if strings.TrimSpace(val) != "" {
			slots = append(slots, slot)
		}
	}
	sort.Strings(slots)
	return slots
}

func convertContainerSettings(in map[string]rawContainerSetting) map[string]ContainerOverride {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]ContainerOverride, len(in))
	for name, s := range in {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		out[name] = ContainerOverride{
			Skip:             strings.TrimSpace(s.Skip),
			SkipBackup:       strings.TrimSpace(s.SkipBackup),
			Group:            strings.TrimSpace(s.Group),
			BackupExtVolumes: strings.TrimSpace(s.BackupExtVolumes),
			UpdateContainer:  strings.TrimSpace(s.UpdateContainer),
			Exclude:          []string(s.Exclude),
			VerifyBackup:     strings.TrimSpace(s.VerifyBackup),
			IgnoreErrors:     strings.TrimSpace(s.IgnoreErrors),
			DontStop:         strings.TrimSpace(s.DontStop),
		}
	}
	return out
}

// ParseConfigFile safely reads and parses an AppData Backup config.json file.
// It rejects symlinks, enforces a size cap, and uses a strict allowlisted schema.
func ParseConfigFile(path string) (ParsedConfig, error) {
	parentRoot, base, err := openPinnedParent(path)
	if err != nil {
		return ParsedConfig{}, fmt.Errorf("stat config file: %w", err)
	}
	defer parentRoot.Close()

	info, err := parentRoot.Lstat(base)
	if err != nil {
		return ParsedConfig{}, fmt.Errorf("stat config file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ParsedConfig{}, fmt.Errorf("%w: config path must not be a symlink", ErrInvalidInput)
	}
	if info.IsDir() {
		return ParsedConfig{}, fmt.Errorf("%w: config path must be a regular file", ErrInvalidInput)
	}
	if info.Size() > maxConfigFileBytes {
		return ParsedConfig{}, fmt.Errorf("%w: config file exceeds maximum allowed size", ErrInvalidInput)
	}

	f, err := parentRoot.Open(base)
	if err != nil {
		return ParsedConfig{}, fmt.Errorf("open config file: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
	if err != nil {
		return ParsedConfig{}, fmt.Errorf("read config file: %w", err)
	}
	if len(data) > maxConfigFileBytes {
		return ParsedConfig{}, fmt.Errorf("%w: config file exceeds maximum allowed size", ErrInvalidInput)
	}
	return ParseConfigBytes(data)
}

// ParseConfigBytes parses AppData Backup config.json bytes using an allowlisted schema.
func ParseConfigBytes(data []byte) (ParsedConfig, error) {
	var raw rawAppdataConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return ParsedConfig{}, fmt.Errorf("%w: invalid AppData Backup JSON configuration", ErrInvalidInput)
	}

	var parsed ParsedConfig
	parsed.SettingsVersion = int(raw.SettingsVersion)

	if parsed.SettingsVersion != 0 && parsed.SettingsVersion != 3 {
		parsed.Warnings = append(parsed.Warnings, Warning{
			Code:     "unsupported_settings_version",
			Severity: WarningSeverityWarning,
			Message:  fmt.Sprintf("Configuration uses settingsVersion %d; Vault expects settingsVersion 3 and may require manual review.", parsed.SettingsVersion),
			Subject:  "config",
		})
	}

	mainHooks := collectHookSlots(map[string]string{
		"preRunScript":              raw.PreRunScript,
		"preBackupScript":           raw.PreBackupScript,
		"preContainerBackupScript":  raw.PreContainerBackupScript,
		"postContainerBackupScript": raw.PostContainerBackupScript,
		"postBackupScript":          raw.PostBackupScript,
		"postRunScript":             raw.PostRunScript,
	})

	mainDest := cleanOptionalPath(raw.Destination)
	mainSched := ScheduleSettingsSummary{
		SettingsVersion:        parsed.SettingsVersion,
		ScheduleKey:            "main",
		Label:                  "Main schedule",
		Destination:            mainDest,
		AllowedSources:         []string(raw.AllowedSources),
		BackupMethod:           strings.TrimSpace(raw.BackupMethod),
		SnapshotMode:           isYes(raw.SnapshotMode),
		Compression:            strings.TrimSpace(raw.Compression),
		CompressionCPULimit:    int(raw.CompressionCPULimit),
		FlashBackup:            isYes(raw.FlashBackup),
		HasFlashBackupCopy:     strings.TrimSpace(raw.FlashBackupCopy) != "",
		BackupVMMeta:           isYes(raw.BackupVMMeta),
		IncludeFiles:           []string(raw.IncludeFiles),
		GlobalExclusions:       []string(raw.GlobalExclusions),
		IgnoreExclusionCase:    isYes(raw.IgnoreExclusionCase),
		Frequency:              strings.TrimSpace(raw.BackupFrequency),
		FrequencyWeekday:       int(raw.BackupFrequencyWeekday),
		FrequencyDayOfMonth:    int(raw.BackupFrequencyDayOfMonth),
		FrequencyHour:          int(raw.BackupFrequencyHour),
		FrequencyMinute:        int(raw.BackupFrequencyMinute),
		FrequencyCustom:        strings.TrimSpace(raw.BackupFrequencyCustom),
		RetentionMode:          strings.TrimSpace(raw.RetentionMode),
		DeleteBackupsOlderThan: int(raw.DeleteBackupsOlderThan),
		KeepMinBackups:         int(raw.KeepMinBackups),
		KeepDaily:              int(raw.KeepDaily),
		KeepWeekly:             int(raw.KeepWeekly),
		KeepMonthly:            int(raw.KeepMonthly),
		KeepYearly:             int(raw.KeepYearly),
		Notification:           strings.TrimSpace(raw.Notification),
		SuccessLogWanted:       isYes(raw.SuccessLogWanted),
		UpdateLogWanted:        isYes(raw.UpdateLogWanted),
		ContainerOrderMode:     strings.TrimSpace(raw.ContainerOrderMod),
		ContainerOrder:         raw.ContainerOrder,
		DefaultSkip:            isYes(raw.Defaults.Skip),
		DefaultDontStop:        isYes(raw.Defaults.DontStop),
		DefaultVerifyBackup:    isYes(raw.Defaults.VerifyBackup),
		DefaultIgnoreErrors:    isYes(raw.Defaults.IgnoreErrors),
		DefaultUpdateContainer: isYes(raw.Defaults.UpdateContainer),
		DefaultSkipBackup:      isYes(raw.Defaults.SkipBackup),
		DefaultBackupExtVols:   isYes(raw.Defaults.BackupExtVolumes),
		ContainerOverrides:     convertContainerSettings(raw.ContainerSettings),
		ConfiguredHookSlots:    mainHooks,
	}

	if mainSched.Destination == "" {
		parsed.Warnings = append(parsed.Warnings, Warning{
			Code:     "missing_destination",
			Severity: WarningSeverityWarning,
			Message:  "Main schedule has no destination path configured.",
			Subject:  "main",
		})
	}
	if len(mainHooks) > 0 {
		parsed.Warnings = append(parsed.Warnings, Warning{
			Code:     "hook_scripts_present",
			Severity: WarningSeverityInfo,
			Message:  fmt.Sprintf("Main schedule defines %d custom hook script slot(s); scripts are never executed or imported automatically.", len(mainHooks)),
			Subject:  "main",
		})
	}
	if mainSched.Frequency == "custom" && hasDcronSuffix(mainSched.FrequencyCustom) {
		parsed.Warnings = append(parsed.Warnings, Warning{
			Code:     "dcron_extended_syntax",
			Severity: WarningSeverityWarning,
			Message:  "Main schedule uses dcron-specific directives (ID=/AFTER=/FREQ=) that require review before scheduling in Vault.",
			Subject:  "main",
		})
	}
	parsed.Schedules = append(parsed.Schedules, mainSched)

	if isYes(raw.ExtraSchedule) {
		extraDest := cleanOptionalPath(raw.ExtraDestination)
		var extraHooks []string
		if strings.EqualFold(strings.TrimSpace(raw.ExtraScripts), "own") {
			extraHooks = collectHookSlots(map[string]string{
				"preRunScript":              raw.ExtraPreRunScript,
				"preBackupScript":           raw.ExtraPreBackupScript,
				"preContainerBackupScript":  raw.ExtraPreContainerScript,
				"postContainerBackupScript": raw.ExtraPostContainerScript,
				"postBackupScript":          raw.ExtraPostBackupScript,
				"postRunScript":             raw.ExtraPostRunScript,
			})
		} else {
			extraHooks = mainHooks
		}

		extraExclusions := []string(raw.GlobalExclusions)
		if isYes(raw.ExtraGlobalExclusionsOwn) {
			extraExclusions = []string(raw.ExtraGlobalExclusions)
		}
		extraOrder := raw.ExtraContainerOrder
		if len(extraOrder) == 0 {
			extraOrder = raw.ContainerOrder
		}

		extraSched := ScheduleSettingsSummary{
			SettingsVersion:        parsed.SettingsVersion,
			ScheduleKey:            "extra",
			Label:                  "Extra schedule",
			Destination:            extraDest,
			AllowedSources:         []string(raw.AllowedSources),
			BackupMethod:           fallbackStr(raw.ExtraBackupMethod, mainSched.BackupMethod),
			SnapshotMode:           isYes(fallbackStr(raw.ExtraSnapshotMode, raw.SnapshotMode)),
			Compression:            fallbackStr(raw.ExtraCompression, mainSched.Compression),
			CompressionCPULimit:    int(raw.ExtraCompressionCPULimit),
			FlashBackup:            isYes(raw.ExtraFlashBackup),
			HasFlashBackupCopy:     strings.TrimSpace(raw.ExtraFlashBackupCopy) != "",
			BackupVMMeta:           isYes(raw.ExtraBackupVMMeta),
			IncludeFiles:           []string(raw.ExtraIncludeFiles),
			GlobalExclusions:       extraExclusions,
			IgnoreExclusionCase:    mainSched.IgnoreExclusionCase,
			Frequency:              strings.TrimSpace(raw.ExtraFrequency),
			FrequencyWeekday:       int(raw.ExtraFrequencyWeekday),
			FrequencyDayOfMonth:    int(raw.ExtraFrequencyDayOfMonth),
			FrequencyHour:          int(raw.ExtraFrequencyHour),
			FrequencyMinute:        int(raw.ExtraFrequencyMinute),
			FrequencyCustom:        strings.TrimSpace(raw.ExtraFrequencyCustom),
			RetentionMode:          fallbackStr(raw.ExtraRetentionMode, mainSched.RetentionMode),
			DeleteBackupsOlderThan: int(raw.ExtraDeleteBackupsOlderThan),
			KeepMinBackups:         int(raw.ExtraKeepMinBackups),
			KeepDaily:              int(raw.ExtraKeepDaily),
			KeepWeekly:             int(raw.ExtraKeepWeekly),
			KeepMonthly:            int(raw.ExtraKeepMonthly),
			KeepYearly:             int(raw.ExtraKeepYearly),
			Notification:           fallbackStr(raw.ExtraNotification, mainSched.Notification),
			SuccessLogWanted:       isYes(fallbackStr(raw.ExtraSuccessLogWanted, raw.SuccessLogWanted)),
			UpdateLogWanted:        isYes(fallbackStr(raw.ExtraUpdateLogWanted, raw.UpdateLogWanted)),
			ContainerOrderMode:     mainSched.ContainerOrderMode,
			ContainerOrder:         extraOrder,
			ExtraContainers:        raw.ExtraContainers,
			DefaultDontStop:        isYes(fallbackStr(raw.ExtraDefaultDontStop, raw.Defaults.DontStop)),
			DefaultVerifyBackup:    isYes(fallbackStr(raw.ExtraDefaultVerifyBackup, raw.Defaults.VerifyBackup)),
			DefaultIgnoreErrors:    isYes(fallbackStr(raw.ExtraDefaultIgnoreErrors, raw.Defaults.IgnoreErrors)),
			DefaultUpdateContainer: isYes(fallbackStr(raw.ExtraDefaultUpdateContainer, raw.Defaults.UpdateContainer)),
			ContainerOverrides:     convertContainerSettings(raw.ExtraContainerSettings),
			ConfiguredHookSlots:    extraHooks,
		}
		switch extraSched.Destination {
		case "":
			parsed.Warnings = append(parsed.Warnings, Warning{
				Code:     "missing_destination",
				Severity: WarningSeverityWarning,
				Message:  "Extra schedule is enabled but has no destination path configured.",
				Subject:  "extra",
			})
		case mainSched.Destination:
			parsed.Warnings = append(parsed.Warnings, Warning{
				Code:     "duplicate_destination",
				Severity: WarningSeverityWarning,
				Message:  "Extra schedule shares the same destination path as the main schedule.",
				Subject:  "extra",
			})
		}
		if len(extraHooks) > 0 {
			parsed.Warnings = append(parsed.Warnings, Warning{
				Code:     "hook_scripts_present",
				Severity: WarningSeverityInfo,
				Message:  fmt.Sprintf("Extra schedule defines %d custom hook script slot(s); scripts are never executed or imported automatically.", len(extraHooks)),
				Subject:  "extra",
			})
		}
		if extraSched.Frequency == "custom" && hasDcronSuffix(extraSched.FrequencyCustom) {
			parsed.Warnings = append(parsed.Warnings, Warning{
				Code:     "dcron_extended_syntax",
				Severity: WarningSeverityWarning,
				Message:  "Extra schedule uses dcron-specific directives (ID=/AFTER=/FREQ=) that require review before scheduling in Vault.",
				Subject:  "extra",
			})
		}
		parsed.Schedules = append(parsed.Schedules, extraSched)
	}

	return parsed, nil
}

func cleanOptionalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

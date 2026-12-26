package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/memlimit"
	"github.com/tinkerologie/vault/internal/safepath"
)

// settingRule checks a value for one setting and returns the form to store. Its
// error follows the setting's name, as in "retry_max_default must be …".
type settingRule func(value string) (string, error)

// settingRules holds every setting that PUT /settings accepts (#1056). A value
// passes when the code that reads the setting can use it as it is.
var settingRules = map[string]settingRule{
	"history_retention_days":              wholeNumber(0, 36500), // 0 keeps everything.
	"log_level":                           logLevelRule,
	"storage_verbose_logging":             boolRule,
	"replication_enabled":                 orEmpty(boolRule), // Empty: on when a Replication Source exists.
	"fuse_mount_base_dir":                 orEmpty(mountBaseDirRule),
	"fuse_mount_idle_minutes":             wholeNumber(0, minutesPerYear), // 0 never unmounts.
	health.SetupChecklistDismissedSetting: boolRule,
	health.OffsiteAcknowledgedSetting:     boolRule,
	"memory_limit_mb":                     memoryLimitRule,

	// What the Dashboard counts and shows.
	"container_backup_enabled": boolRule,
	"vm_backup_enabled":        boolRule,
	"folder_backup_enabled":    boolRule,
	"flash_backup_enabled":     boolRule,
	"backup_rule_enabled":      boolRule,
	"backup_rule_goal":         orEmpty(oneOf("local", "offsite", "full")),

	"adaptive_idle_cpu_percent":       wholeNumber(0, 100_000), // Percent of one core.
	"adaptive_idle_net_kbps":          wholeNumber(0, math.MaxInt32),
	"adaptive_folder_idle_minutes":    wholeNumber(0, minutesPerYear),
	"adaptive_recheck_minutes":        wholeNumber(0, minutesPerYear),
	"adaptive_max_postpone_minutes":   wholeNumber(0, minutesPerYear),
	"auto_throttle_enabled":           boolRule,
	"auto_throttle_link_mbps":         wholeNumber(0, 1_000_000),
	"auto_throttle_floor_mbps":        wholeNumber(0, 1_000_000),
	"retry_max_default":               wholeNumber(0, 100),
	"retry_delays_default":            retryDelaysRule,
	"breaker_fail_threshold":          wholeNumber(1, 1000),
	"breaker_close_successes":         wholeNumber(1, 1000),
	"dedup_compaction_min_dead_ratio": ratioRule,
	"global_exclude_paths":            orEmpty(pathListRule),
	"label_exclusions_enabled":        boolRule,
	drill.SettingEnabled:              boolRule,
	drill.SettingContainerMemoryMiB:   wholeNumber(drill.MinContainerMemoryMiB, drill.MaxContainerMemoryMiB),
	drill.SettingContainerTimeoutMinute: wholeNumber(
		drill.MinContainerTimeout, drill.MaxContainerTimeout),

	"anomaly_detection_enabled":   boolRule,
	"anomaly_sensitivity_default": oneOf("strict", "balanced", "permissive"),
	"anomaly_notify_min_severity": oneOf("info", "warning", "critical"),
}

const (
	minutesPerYear = 365 * 24 * 60
	secondsPerYear = minutesPerYear * 60
)

// orEmpty also accepts an empty value, for a setting where that has a meaning.
func orEmpty(rule settingRule) settingRule {
	return func(v string) (string, error) {
		if strings.TrimSpace(v) == "" {
			return "", nil
		}
		return rule(v)
	}
}

func boolRule(v string) (string, error) {
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return "", errors.New("must be true or false")
	}
	return strconv.FormatBool(b), nil
}

func wholeNumber(low, high int) settingRule {
	return func(v string) (string, error) {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < low || n > high {
			return "", fmt.Errorf("must be a whole number from %d to %d", low, high)
		}
		return strconv.Itoa(n), nil
	}
}

func oneOf(allowed ...string) settingRule {
	return func(v string) (string, error) {
		v = strings.ToLower(strings.TrimSpace(v))
		if !slices.Contains(allowed, v) {
			return "", fmt.Errorf("must be one of %s", strings.Join(allowed, ", "))
		}
		return v, nil
	}
}

func logLevelRule(v string) (string, error) {
	if strings.EqualFold(strings.TrimSpace(v), "warning") {
		v = "warn"
	}
	return oneOf("debug", "info", "warn", "error")(v)
}

func memoryLimitRule(v string) (string, error) {
	n, err := memlimit.ParseMB(v)
	if err != nil {
		return "", fmt.Errorf("must be 0 (off) or a whole number of MiB from %d to %d", memlimit.MinMB, memlimit.MaxMB)
	}
	return strconv.FormatInt(n, 10), nil
}

func ratioRule(v string) (string, error) {
	v = strings.TrimSpace(v)
	if f, err := strconv.ParseFloat(v, 64); err != nil || math.IsNaN(f) || f < 0 || f > 1 {
		return "", errors.New("must be a number from 0 to 1")
	}
	return v, nil
}

// retryDelaysRule refuses an empty list, with which Vault would retry at once.
func retryDelaysRule(v string) (string, error) {
	var delays []int
	err := json.Unmarshal([]byte(v), &delays)
	outside := func(n int) bool { return n < 0 || n > secondsPerYear }
	if err != nil || len(delays) == 0 || slices.ContainsFunc(delays, outside) {
		return "", errors.New("must be a JSON list of one or more delays in seconds, such as [900,3600]")
	}
	return strings.TrimSpace(v), nil
}

func pathListRule(v string) (string, error) {
	var paths []string
	if err := json.Unmarshal([]byte(v), &paths); err != nil {
		return "", errors.New(`must be a JSON list of paths, such as ["/mnt/user/media"]`)
	}
	return strings.TrimSpace(v), nil
}

func mountBaseDirRule(v string) (string, error) {
	if !filepath.IsAbs(v) || safepath.RejectControlChars(v) != nil || safepath.IsProtectedSystemPath(filepath.Clean(v)) {
		return "", errors.New("must be the full path of a folder outside the system folders")
	}
	return v, nil
}

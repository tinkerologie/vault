package handlers

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/docsmeta"
)

func putSettings(h *SettingsHandler, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(body)))
	return w
}

// Issue #1056: every documented setting that PUT /settings may change has a
// rule, and the rule accepts the default.
func TestSettingRulesCoverTheCatalog(t *testing.T) {
	t.Parallel()
	for _, s := range docsmeta.AppSettings {
		rule, ok := settingRules[s.Key]
		if s.Group == docsmeta.GroupInternal || protectedSettingKeys[s.Key] {
			if ok {
				t.Errorf("%s has a rule, but PUT /settings must not change it", s.Key)
			}
			continue
		}
		if !ok {
			t.Errorf("%s has no rule", s.Key)
			continue
		}
		if got, err := rule(s.Default); err != nil || got != s.Default {
			t.Errorf("%s: rule(%q) = %q, %v; want the default unchanged", s.Key, s.Default, got, err)
		}
	}
}

func TestSettingsUpdateRefusesInvalidValues(t *testing.T) {
	t.Parallel()
	h := newTestSettingsHandler(t)
	for key, values := range map[string][]string{
		"no_such_setting":                 {"x"},
		"history_retention_days":          {"-5", "abc", "", "99999999999999999999"},
		"storage_verbose_logging":         {"maybe", ""},
		"replication_enabled":             {"maybe"},
		"backup_rule_goal":                {"moon"},
		"fuse_mount_base_dir":             {"relative", "/etc/vault", "/mnt/a\nb"},
		"fuse_mount_idle_minutes":         {"-1"},
		"memory_limit_mb":                 {"1", "1.5"},
		"adaptive_recheck_minutes":        {"-1", "9223372036854775807"},
		"retry_max_default":               {"-1", "1000000"},
		"retry_delays_default":            {"nope", "[-5]", "[]", "null"},
		"breaker_fail_threshold":          {"0"},
		"dedup_compaction_min_dead_ratio": {"7", "-1", "NaN", "x"},
		"global_exclude_paths":            {"{broken", "[1]"},
		"anomaly_sensitivity_default":     {"extreme", ""},
		"anomaly_notify_min_severity":     {"none"},
	} {
		for _, v := range values {
			body := `{"log_level":"debug",` + strconv.Quote(key) + `:` + strconv.Quote(v) + `}`
			if w := putSettings(h, body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), key) {
				t.Errorf("%s=%q: %d %s, want 400 that names the setting", key, v, w.Code, w.Body)
			}
		}
	}
	if v, _ := h.db.GetSetting("log_level", ""); v == "debug" {
		t.Errorf("a refused update stored log_level = %q", v)
	}
}

// Values that the web UI sends, or that empty means something for.
func TestSettingsUpdateAcceptsWhatTheUISends(t *testing.T) {
	t.Parallel()
	h := newTestSettingsHandler(t)
	for key, values := range map[string][]string{
		"history_retention_days":          {"30", "730", "0"},
		"replication_enabled":             {"true", "false", ""},
		"container_backup_enabled":        {"false"},
		"vm_backup_enabled":               {"false"},
		"folder_backup_enabled":           {"false"},
		"flash_backup_enabled":            {"false"},
		"backup_rule_enabled":             {"false"},
		"backup_rule_goal":                {"local", "offsite", "full", ""},
		"fuse_mount_base_dir":             {"/mnt/user/mounts", ""},
		"auto_throttle_link_mbps":         {"0", "1000"},
		"retry_max_default":               {"0", "10"},
		"retry_delays_default":            {"[60,300,900]"},
		"dedup_compaction_min_dead_ratio": {"0.00", "0.50", "1.00"},
		"global_exclude_paths":            {`["*.tmp","/mnt/user/media"]`, "[]"},
		"anomaly_notify_min_severity":     {"info", "warning", "critical"},
	} {
		for _, v := range values {
			w := putSettings(h, `{`+strconv.Quote(key)+`:`+strconv.Quote(v)+`}`)
			if stored, _ := h.db.GetSetting(key, "unset"); w.Code != http.StatusOK || stored != v {
				t.Errorf("%s=%q: %d, stored %q: %s", key, v, w.Code, stored, w.Body)
			}
		}
	}
}

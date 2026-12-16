package drkit

import (
	"net/url"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
)

// NotificationChannel holds a Notification Channel's non-secret configuration
// and the secret fields an operator must re-enter after a rebuild (#847).
type NotificationChannel struct {
	Name               string            `json:"name"`
	Type               string            `json:"type"`
	Enabled            bool              `json:"enabled"`
	Events             []string          `json:"events"`
	MinAnomalySeverity string            `json:"min_anomaly_severity,omitempty"`
	Details            map[string]any    `json:"details"`
	Secrets            map[string]string `json:"secrets"`
}

// DeadMansSwitch holds the Global and per-Job Dead Man's Switch configurations
// without their push URLs (#847).
type DeadMansSwitch struct {
	Global *GlobalDeadMansSwitch `json:"global,omitempty"`
	Jobs   []JobDeadMansSwitch   `json:"jobs"`
}

// GlobalDeadMansSwitch holds the non-secret configuration of the Global Dead
// Man's Switch. PushURL is always SecretPlaceholder when set.
type GlobalDeadMansSwitch struct {
	Enabled               bool   `json:"enabled"`
	Mode                  string `json:"mode"`
	Interval              string `json:"interval"`
	TreatPartialUnhealthy bool   `json:"treat_partial_unhealthy"`
	WithholdUnhealthy     bool   `json:"withhold_unhealthy"`
	PushURL               string `json:"push_url,omitempty"`
}

// JobDeadMansSwitch holds the non-secret configuration of a per-Job Dead Man's
// Switch. PushURL is always SecretPlaceholder when set.
type JobDeadMansSwitch struct {
	JobName        string `json:"job_name"`
	Enabled        bool   `json:"enabled"`
	Mode           string `json:"mode"`
	PartialHealthy bool   `json:"partial_healthy"`
	PushURL        string `json:"push_url,omitempty"`
}

// channelPublicFields lists, per notification provider, the config fields that
// are safe to export into the Disaster Recovery Kit (#847). Any field not
// listed here stays omitted by default until classified.
var channelPublicFields = map[string][]string{
	"unraid":   {},
	"discord":  {"bot_username", "bot_avatar_url", "mention_on", "mention_role_id"},
	"email":    {"host", "port", "tls_mode", "username", "from", "to"},
	"gotify":   {"server_url", "priority"},
	"ntfy":     {"server_url", "username", "priority"},
	"pushover": {"device", "sound", "priority", "retry", "expire"},
	"slack":    {},
	"telegram": {"chat_id", "message_thread_id"},
	"webhook":  {},
}

// channelSecretFields lists, per notification provider, the secret and
// secret-equivalent fields that appear only as SecretPlaceholder (#847).
// channelAlwaysSecret entries are always listed; optional secrets appear when
// configured on the channel.
var channelSecretFields = map[string][]string{
	"unraid":   {},
	"discord":  {"webhook_url"},
	"email":    {"password"},
	"gotify":   {"token"},
	"ntfy":     {"topic", "token", "password"},
	"pushover": {"token", "user_key"},
	"slack":    {"webhook_url"},
	"telegram": {"token"},
	"webhook":  {"webhook_url", "auth_header", "secret"},
}

var channelAlwaysSecret = map[string]bool{
	"discord/webhook_url": true,
	"gotify/token":        true,
	"ntfy/topic":          true,
	"pushover/token":      true,
	"pushover/user_key":   true,
	"slack/webhook_url":   true,
	"telegram/token":      true,
	"webhook/webhook_url": true,
}

// channelURLFields hold URLs whose userinfo, query, and fragment are stripped
// before export.
var channelURLFields = map[string]bool{
	"server_url":     true,
	"bot_avatar_url": true,
}

func describeNotificationChannel(ch db.NotificationChannel) NotificationChannel {
	typ := strings.ToLower(ch.Type)
	cfg := parseConfig(ch.Config)
	events := slices.Clone(ch.Events)
	if events == nil {
		events = []string{}
	}
	out := NotificationChannel{
		Name:               ch.Name,
		Type:               typ,
		Enabled:            ch.Enabled,
		Events:             events,
		MinAnomalySeverity: ch.MinAnomalySeverity,
		Details:            map[string]any{},
		Secrets:            map[string]string{},
	}

	urlPassword := false
	for _, field := range channelPublicFields[typ] {
		v, ok := lookup(cfg, field)
		if !ok {
			continue
		}
		if s, isStr := v.(string); isStr && channelURLFields[field] {
			if strings.HasPrefix(s, sealedPrefix) {
				if field == "server_url" {
					out.Secrets[field] = SecretPlaceholder
				}
				continue
			}
			if u, err := url.Parse(strings.TrimSpace(s)); err == nil && u.User != nil {
				if _, hasPw := u.User.Password(); hasPw {
					urlPassword = true
				}
			}
			if cleaned := cleanURL(strings.TrimSpace(s)); cleaned != "" {
				out.Details[field] = cleaned
			}
			continue
		}
		if clean, keep := publicValue(field, v); keep {
			out.Details[field] = clean
		}
	}

	for _, field := range channelSecretFields[typ] {
		v, _ := lookup(cfg, field)
		if hasSecretValue(v) || channelAlwaysSecret[typ+"/"+field] || (typ == "ntfy" && field == "password" && urlPassword) {
			out.Secrets[field] = SecretPlaceholder
		}
	}
	return out
}

func hasSecretValue(v any) bool {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val) != ""
	case map[string]any, []any:
		return true
	default:
		return false
	}
}

func describeGlobalDeadMansSwitch(sw db.DeadMansSwitch) *GlobalDeadMansSwitch {
	if sw.ID == 0 {
		return nil
	}
	out := &GlobalDeadMansSwitch{
		Enabled:               sw.Enabled,
		Mode:                  sw.Mode,
		Interval:              sw.Interval,
		TreatPartialUnhealthy: sw.TreatPartialUnhealthy,
		WithholdUnhealthy:     sw.WithholdUnhealthy,
	}
	if sw.PushURL() != "" || credentials.IsLocked(sw.Config) || sw.Enabled {
		out.PushURL = SecretPlaceholder
	}
	return out
}

func describeJobDeadMansSwitch(jobName string, sw db.DeadMansSwitch) JobDeadMansSwitch {
	out := JobDeadMansSwitch{
		JobName:        jobName,
		Enabled:        sw.Enabled,
		Mode:           sw.Mode,
		PartialHealthy: sw.PartialHealthy,
	}
	if sw.PushURL() != "" || credentials.IsLocked(sw.Config) || sw.Enabled {
		out.PushURL = SecretPlaceholder
	}
	return out
}

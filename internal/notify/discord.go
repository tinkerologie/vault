package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
)

// Discord embed colours (decimal RGB).
const (
	ColorSuccess = 5763719  // #57F287 green
	ColorWarning = 16776960 // #FFFF00 yellow
	ColorDanger  = 15548997 // #ED4245 red
	ColorInfo    = 5793266  // #5865F2 blurple
)

// discordHosts are the canonical hosts Discord issues webhook URLs on.
var discordHosts = []string{"discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com"}

// DiscordField is one field in an embed.
type DiscordField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

// DiscordEmbed is a single rich embed.
type DiscordEmbed struct {
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Color       int            `json:"color"`
	Fields      []DiscordField `json:"fields,omitempty"`
	Timestamp   string         `json:"timestamp,omitempty"`
	Footer      *DiscordFooter `json:"footer,omitempty"`
}

// DiscordFooter is the footer section of an embed.
type DiscordFooter struct {
	Text string `json:"text"`
}

// DiscordPayload is the JSON body of a webhook execution.
type DiscordPayload struct {
	Username        string                  `json:"username,omitempty"`
	AvatarURL       string                  `json:"avatar_url,omitempty"`
	Content         string                  `json:"content,omitempty"`
	Embeds          []DiscordEmbed          `json:"embeds"`
	AllowedMentions *DiscordAllowedMentions `json:"allowed_mentions,omitempty"`
}

// DiscordAllowedMentions controls which mentions in the message content may
// notify. Vault always sends an empty Parse list so @everyone, @here and
// blanket role pings never fire, and whitelists only the configured role.
type DiscordAllowedMentions struct {
	Parse []string `json:"parse"`
	Roles []string `json:"roles,omitempty"`
}

type discordProvider struct{}

func init() { mustRegisterProvider(discordProvider{}) }

func (discordProvider) Type() string  { return "discord" }
func (discordProvider) Label() string { return "Discord" }

// The webhook URL is itself the secret and Discord's hosts are fixed, so no
// other field can redirect it.
func (discordProvider) DestinationFields() []string { return []string{} }

func (discordProvider) Validate(cfg Config) error {
	if !cfg.Sealed("webhook_url") {
		raw := cfg.String("webhook_url")
		if raw == "" {
			return errors.New("webhook_url is required")
		}
		if _, err := normalizeDiscordWebhookURL(raw); err != nil {
			return err
		}
	}
	if len([]rune(cfg.String("bot_username"))) > 80 {
		return errors.New("bot_username must be at most 80 characters")
	}
	if avatar := cfg.String("bot_avatar_url"); avatar != "" && !validAvatarURL(avatar) {
		return errors.New("bot_avatar_url must be an http(s) URL")
	}
	if role := cfg.String("mention_role_id"); role != "" && sanitizeSnowflake(role) == "" {
		return errors.New("mention_role_id must be a Discord role ID (digits only)")
	}
	switch cfg.String("mention_on") {
	case "", "never", "failure", "always":
	default:
		return errors.New("mention_on must be never, failure or always")
	}
	return nil
}

func validAvatarURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && len(s) <= 2048
}

// avatarOrEmpty drops an avatar Discord would reject, so it can't fail a send.
func avatarOrEmpty(s string) string {
	if validAvatarURL(s) {
		return s
	}
	return ""
}

// normalizeDiscordWebhookURL accepts a Discord webhook URL in any of its
// published shapes and returns the canonical https://discord.com form.
func normalizeDiscordWebhookURL(webhookURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(webhookURL))
	if err != nil {
		return "", errors.New("webhook_url is not a valid URL")
	}
	if parsed.Scheme != "https" {
		return "", errors.New("webhook_url must use https")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("webhook_url must not include credentials, query strings, or fragments")
	}
	host := strings.ToLower(parsed.Hostname())
	allowed := false
	for _, h := range discordHosts {
		allowed = allowed || host == h
	}
	if !allowed || (parsed.Port() != "" && parsed.Port() != "443") {
		return "", errors.New("webhook_url must point to a Discord host")
	}
	segments := strings.Split(strings.Trim(parsed.EscapedPath(), "/"), "/")
	var id, token string
	switch {
	case len(segments) == 4 && segments[0] == "api" && segments[1] == "webhooks":
		id, token = segments[2], segments[3]
	case len(segments) == 5 && segments[0] == "api" && strings.HasPrefix(segments[1], "v") && segments[2] == "webhooks":
		id, token = segments[3], segments[4]
	default:
		return "", errors.New("webhook_url must match the Discord webhook format")
	}
	if id == "" || token == "" {
		return "", errors.New("webhook_url must include a webhook ID and token")
	}
	return "https://discord.com/api/webhooks/" + url.PathEscape(id) + "/" + url.PathEscape(token), nil
}

func discordColor(m Message) int {
	switch m.Severity {
	case SeveritySuccess:
		return ColorSuccess
	case SeverityWarning:
		return ColorWarning
	case SeverityCritical:
		return ColorDanger
	default:
		return ColorInfo
	}
}

func discordPayload(cfg Config, m Message) DiscordPayload {
	embed := DiscordEmbed{
		Title:       truncate(m.Title, 256),
		Description: truncate(m.Source, 4096),
		Color:       discordColor(m),
		Footer:      &DiscordFooter{Text: "Vault Backup Manager"},
	}
	if embed.Description == "" && m.Event == "" {
		embed.Description = m.Body
	}
	if !m.Time.IsZero() {
		embed.Timestamp = m.Time.UTC().Format(time.RFC3339)
	} else {
		embed.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	for _, f := range m.Fields {
		embed.Fields = append(embed.Fields, DiscordField{
			Name:   truncate(f.Name, 256),
			Value:  truncate(f.Value, 1024),
			Inline: len(f.Value) <= 40,
		})
	}
	payload := DiscordPayload{
		Username:        truncate(cfg.String("bot_username"), 80),
		AvatarURL:       avatarOrEmpty(cfg.String("bot_avatar_url")),
		Embeds:          []DiscordEmbed{embed},
		AllowedMentions: &DiscordAllowedMentions{Parse: []string{}},
	}
	if role := sanitizeSnowflake(cfg.String("mention_role_id")); role != "" && shouldMention(cfg.String("mention_on"), m) {
		payload.Content = "<@&" + role + ">"
		payload.AllowedMentions.Roles = []string{role}
	}
	return payload
}

// shouldMention applies mention_on: "always" pings on every message,
// "failure" only for warnings and failures; anything else never pings. A
// channel test never pings.
func shouldMention(mentionOn string, m Message) bool {
	if m.Event == "" {
		return false
	}
	switch mentionOn {
	case "always":
		return true
	case "failure":
		return m.Severity == SeverityWarning || m.Severity == SeverityCritical
	default:
		return false
	}
}

func (discordProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	target, err := normalizeDiscordWebhookURL(cfg.String("webhook_url"))
	if err != nil {
		return err
	}
	body, err := json.Marshal(discordPayload(cfg, m))
	if err != nil {
		return fmt.Errorf("encode Discord message: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("build Discord request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := outbound.NewSaaS(discordHosts, env.Outbound).Do(req)
	if err != nil {
		return fmt.Errorf("discord: %w%s", err, discordReason(resp, cfg))
	}
	return nil
}

// discordReason extracts Discord's own error message, such as "Unknown
// Webhook", from an error response.
func discordReason(resp *outbound.Response, cfg Config) string {
	if resp == nil {
		return ""
	}
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(resp.Body, &body) != nil || body.Message == "" {
		return ""
	}
	// Redacted before it is shortened, so a cut cannot leave a prefix of
	// an echoed secret.
	return " (" + truncate(redactText(body.Message, cfg), 120) + ")"
}

// sanitizeSnowflake returns s only when it is a plausible Discord snowflake
// (digits only); otherwise "". It keeps arbitrary text out of mentions.
func sanitizeSnowflake(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 20 {
		return ""
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return s
}

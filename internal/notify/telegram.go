package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/tinkerologie/vault/internal/outbound"
)

var telegramHostsAllowed = []string{"api.telegram.org"}

var (
	// A bot token is the bot's numeric ID, a colon and a secret
	// (123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11).
	telegramTokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,64}$`)
	// A chat is a numeric ID (negative for groups and channels) or a public
	// channel's @username.
	telegramChatID   = regexp.MustCompile(`^-?[0-9]{1,20}$`)
	telegramUsername = regexp.MustCompile(`^@[A-Za-z][A-Za-z0-9_]{3,31}$`)
)

// Budgets that keep the visible text within sendMessage's 4,096 characters
// (counted after entity parsing): 256 + 1,000 + 10 × (64 + 200 + 3) + line
// breaks stays below it.
const (
	telegramMaxTitle      = 256
	telegramMaxSummary    = 1000
	telegramMaxFields     = 10
	telegramMaxFieldName  = 64
	telegramMaxFieldValue = 200
)

type telegramProvider struct{}

func init() { mustRegisterProvider(telegramProvider{}) }

func (telegramProvider) Type() string  { return "telegram" }
func (telegramProvider) Label() string { return "Telegram" }

// The bot token always goes to api.telegram.org; a new chat ID moves alerts,
// not the token.
func (telegramProvider) DestinationFields() []string { return []string{} }

func (telegramProvider) Validate(cfg Config) error {
	if !cfg.Sealed("token") && !telegramTokenRe.MatchString(cfg.String("token")) {
		return errors.New("token is required: the bot token from @BotFather (123456:ABC…)")
	}
	if _, ok := telegramChat(cfg.String("chat_id")); !ok {
		return errors.New("chat_id is required: a numeric chat ID (such as -1001234567890) or a channel @username")
	}
	if n, ok, err := cfg.Int("message_thread_id"); ok && (err != nil || n < 1) {
		return errors.New("message_thread_id must be a positive whole number (the forum topic ID)")
	}
	return nil
}

// telegramChat returns the chat to send to: a signed 64-bit chat ID as a
// number, or a public channel's @username as a string.
func telegramChat(chat string) (any, bool) {
	if telegramUsername.MatchString(chat) {
		return chat, true
	}
	if !telegramChatID.MatchString(chat) {
		return nil, false
	}
	id, err := strconv.ParseInt(chat, 10, 64)
	if err != nil {
		return nil, false
	}
	return id, true
}

// telegramEscape escapes text for parse_mode HTML: every <, > and & outside
// a tag must be an entity.
func telegramEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// telegramText renders a message as Telegram HTML. Every piece of message
// text is truncated first and escaped afterwards, so a cut never splits an
// entity; only Vault's own <b> and <i> tags are markup.
func telegramText(m Message) string {
	var b strings.Builder
	title := m.Title
	if title == "" {
		title = "Vault"
	}
	b.WriteString("<b>" + telegramEscape(truncate(title, telegramMaxTitle)) + "</b>")
	summary := m.Subject
	if m.Body != "" && m.Body != m.Subject {
		summary = strings.TrimSpace(summary + "\n" + m.Body)
	}
	if summary != "" {
		b.WriteString("\n" + telegramEscape(truncate(summary, telegramMaxSummary)))
	}
	fields := m.Fields
	if len(fields) > telegramMaxFields {
		fields = fields[:telegramMaxFields]
	}
	if len(fields) > 0 {
		b.WriteString("\n")
	}
	for _, f := range fields {
		b.WriteString("\n<b>" + telegramEscape(truncate(f.Name, telegramMaxFieldName)) + ":</b> " +
			telegramEscape(truncate(f.Value, telegramMaxFieldValue)))
	}
	return b.String()
}

type telegramLinkPreview struct {
	IsDisabled bool `json:"is_disabled"`
}

type telegramMessage struct {
	ChatID             any                 `json:"chat_id"`
	MessageThreadID    int64               `json:"message_thread_id,omitempty"`
	Text               string              `json:"text"`
	ParseMode          string              `json:"parse_mode"`
	LinkPreviewOptions telegramLinkPreview `json:"link_preview_options"`
}

func (telegramProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	token := cfg.String("token")
	if !telegramTokenRe.MatchString(token) {
		return errors.New("telegram: bot token is not set")
	}
	body := telegramMessage{
		Text:               telegramText(m),
		ParseMode:          "HTML",
		LinkPreviewOptions: telegramLinkPreview{IsDisabled: true},
	}
	chat, ok := telegramChat(cfg.String("chat_id"))
	if !ok {
		return errors.New("telegram: chat_id is not set")
	}
	body.ChatID = chat
	if n, ok, err := cfg.Int("message_thread_id"); ok && err == nil && n > 0 {
		body.MessageThreadID = int64(n)
	}
	// The token is part of the path; outbound strips URLs from transport
	// errors and Deliver redacts the token from anything else.
	target := "https://api.telegram.org/bot" + token + "/sendMessage"
	resp, err := postJSON(ctx, outbound.NewSaaS(telegramHostsAllowed, env.Outbound), target, nil, body)
	if err != nil {
		return fmt.Errorf("telegram: %w%s", err, reasonFrom(resp, cfg, "description"))
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal(resp.Body, &result) != nil || !result.OK {
		return fmt.Errorf("telegram: message was not accepted%s", reasonFrom(resp, cfg, "description"))
	}
	return nil
}

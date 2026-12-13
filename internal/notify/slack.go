package notify

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/tinkerologie/vault/internal/outbound"
)

var slackHostsAllowed = []string{"hooks.slack.com"}

// Block Kit limits (docs.slack.dev/reference/block-kit).
const (
	slackMaxHeader      = 150
	slackMaxSectionText = 3000
	slackMaxFields      = 10
	slackMaxFieldText   = 2000
	slackMaxBlocks      = 50
)

var (
	slackPathPart = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	// slackErrorCode matches Slack's plain-text error codes, such as
	// "no_service"; any other body is not echoed.
	slackErrorCode = regexp.MustCompile(`^[a-z_]{1,64}$`)
)

type slackProvider struct{}

func init() { mustRegisterProvider(slackProvider{}) }

func (slackProvider) Type() string  { return "slack" }
func (slackProvider) Label() string { return "Slack" }

// The webhook URL is the secret and its host is fixed.
func (slackProvider) DestinationFields() []string { return []string{} }

func (slackProvider) Validate(cfg Config) error {
	if cfg.Sealed("webhook_url") {
		return nil
	}
	_, err := slackWebhookURL(cfg.String("webhook_url"))
	return err
}

// slackWebhookURL accepts only an incoming webhook URL of the form
// https://hooks.slack.com/services/T…/B…/….
func slackWebhookURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("webhook_url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("webhook_url is not a valid URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", errors.New("webhook_url must not include credentials, query strings, or fragments")
	}
	if err := outbound.NewSaaS(slackHostsAllowed, outbound.Options{}).CheckURL(raw); err != nil {
		return "", errors.New("webhook_url must be an https://hooks.slack.com/services/… URL")
	}
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(parts) != 4 || parts[0] != "services" {
		return "", errors.New("webhook_url must be a Slack incoming webhook (https://hooks.slack.com/services/…)")
	}
	for _, p := range parts[1:] {
		if !slackPathPart.MatchString(p) {
			return "", errors.New("webhook_url must be a Slack incoming webhook (https://hooks.slack.com/services/…)")
		}
	}
	return "https://hooks.slack.com/" + strings.Join(parts, "/"), nil
}

// slackEscape escapes the three characters Slack's mrkdwn treats as markup.
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// truncateEscaped shortens escaped text to maxLen runes without leaving half
// of an entity such as "&amp;" at the cut.
func truncateEscaped(s string, maxLen int) string {
	out := truncate(s, maxLen)
	if out == s {
		return s
	}
	body := strings.TrimSuffix(out, "…")
	if i := strings.LastIndex(body, "&"); i >= 0 && !strings.Contains(body[i:], ";") {
		body = body[:i]
	}
	return body + "…"
}

type slackTextObject struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Emoji bool   `json:"emoji,omitempty"`
}

type slackBlock struct {
	Type     string            `json:"type"`
	Text     *slackTextObject  `json:"text,omitempty"`
	Fields   []slackTextObject `json:"fields,omitempty"`
	Elements []slackTextObject `json:"elements,omitempty"`
}

type slackMessage struct {
	Text   string       `json:"text"`
	Blocks []slackBlock `json:"blocks"`
}

func slackPayload(m Message) slackMessage {
	title := m.Title
	if title == "" {
		title = "Vault"
	}
	out := slackMessage{
		// The fallback shows in notifications and clients without Block Kit.
		Text: truncateEscaped(slackEscape(title+"\n"+m.Subject), slackMaxSectionText),
		Blocks: []slackBlock{{
			Type: "header",
			Text: &slackTextObject{Type: "plain_text", Text: truncate(title, slackMaxHeader), Emoji: true},
		}},
	}
	summary := m.Subject
	if m.Body != "" && m.Body != m.Subject {
		summary = strings.TrimSpace(summary + "\n" + m.Body)
	}
	if summary != "" {
		out.Blocks = append(out.Blocks, slackBlock{
			Type: "section",
			Text: &slackTextObject{Type: "plain_text", Text: truncate(summary, slackMaxSectionText), Emoji: true},
		})
	}
	// Field sections share the 50-block limit with the header, the summary
	// and the context footer; fields that don't fit are counted instead.
	capacity := (slackMaxBlocks - len(out.Blocks) - 1) * slackMaxFields
	src := m.Fields
	more := 0
	if len(src) > capacity {
		more = len(src) - (capacity - 1)
		src = src[:capacity-1]
	}
	var fields []slackTextObject
	for _, f := range src {
		text := truncateEscaped("*"+slackEscape(f.Name)+"*\n"+slackEscape(f.Value), slackMaxFieldText)
		fields = append(fields, slackTextObject{Type: "mrkdwn", Text: text})
	}
	if more > 0 {
		fields = append(fields, slackTextObject{Type: "mrkdwn", Text: fmt.Sprintf("…and %d more fields", more)})
	}
	for len(fields) > 0 {
		n := min(len(fields), slackMaxFields)
		out.Blocks = append(out.Blocks, slackBlock{Type: "section", Fields: fields[:n]})
		fields = fields[n:]
	}
	footer := "Vault Backup Manager"
	if m.Source != "" {
		footer += " · " + m.Source
	}
	out.Blocks = append(out.Blocks, slackBlock{
		Type:     "context",
		Elements: []slackTextObject{{Type: "mrkdwn", Text: truncateEscaped(slackEscape(footer), slackMaxFieldText)}},
	})
	return out
}

func (slackProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	target, err := slackWebhookURL(cfg.String("webhook_url"))
	if err != nil {
		return err
	}
	resp, err := postJSON(ctx, outbound.NewSaaS(slackHostsAllowed, env.Outbound), target, nil, slackPayload(m))
	if err != nil {
		return fmt.Errorf("slack: %w%s", err, slackReason(resp))
	}
	return nil
}

// slackReason returns Slack's plain-text error code, such as "no_service".
func slackReason(resp *outbound.Response) string {
	if resp == nil {
		return ""
	}
	if code := strings.TrimSpace(string(resp.Body)); slackErrorCode.MatchString(code) {
		return " (" + code + ")"
	}
	return ""
}

package notify

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/outbound"
)

// ntfyDefaultServer is used when a channel names no server.
const ntfyDefaultServer = "https://ntfy.sh"

// ntfyMaxMessageBytes keeps a message under ntfy's 4,096-byte limit, above
// which the server turns it into an attachment.
const ntfyMaxMessageBytes = 4000

// ntfyTopic is ntfy's own topic name rule.
var ntfyTopic = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)

type ntfyProvider struct{}

func init() { mustRegisterProvider(ntfyProvider{}) }

func (ntfyProvider) Type() string  { return "ntfy" }
func (ntfyProvider) Label() string { return "ntfy" }

// The token or password goes to the server, so changing it needs the
// secrets re-entered. A new topic on the same server does not.
func (ntfyProvider) DestinationFields() []string { return []string{"server_url"} }

func (ntfyProvider) Validate(cfg Config) error {
	if server := cfg.String("server_url"); server != "" {
		if err := checkServerURL("server_url", server); err != nil {
			return err
		}
	}
	if !ntfyTopic.MatchString(cfg.String("topic")) {
		return errors.New("topic is required: 1 to 64 letters, digits, hyphens or underscores")
	}
	hasToken := cfg.String("token") != ""
	hasUser, hasPassword := cfg.String("username") != "", cfg.String("password") != ""
	switch {
	case hasToken && (hasUser || hasPassword):
		return errors.New("use either an access token or a username and password, not both")
	case hasUser != hasPassword:
		return errors.New("enter both a username and a password, or neither")
	}
	if !validHeaderValue(cfg.String("username")) || len(cfg.String("username")) > 128 {
		return errors.New("username must be at most 128 characters on one line")
	}
	if !cfg.Sealed("token") && (!validHeaderValue(cfg.String("token")) || len(cfg.String("token")) > 256) {
		return errors.New("token must be at most 256 characters on one line")
	}
	return intInRange(cfg, "priority", 1, 5)
}

// ntfyPriority maps severity to ntfy's 1 (min) to 5 (max) scale; 3 is
// ntfy's default.
func ntfyPriority(cfg Config, m Message) int {
	def := 3
	switch m.Severity {
	case SeverityCritical:
		def = 4
	case SeveritySuccess:
		def = 2
	}
	return intOr(cfg, "priority", 1, 5, def)
}

type ntfyMessage struct {
	Topic    string   `json:"topic"`
	Title    string   `json:"title,omitempty"`
	Message  string   `json:"message"`
	Priority int      `json:"priority"`
	Tags     []string `json:"tags,omitempty"`
}

func (ntfyProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	server := cfg.String("server_url")
	if server == "" {
		server = ntfyDefaultServer
	}
	topic := cfg.String("topic")
	if !ntfyTopic.MatchString(topic) {
		return errors.New("ntfy: topic is not set")
	}
	target, err := joinPath(server, "/")
	if err != nil {
		return fmt.Errorf("ntfy: %w", err)
	}
	header := http.Header{}
	switch token, user := cfg.String("token"), cfg.String("username"); {
	case token != "":
		header.Set("Authorization", "Bearer "+token)
	case user != "":
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+cfg.String("password"))))
	}
	body := ntfyMessage{
		Topic:    topic,
		Title:    truncate(m.Title, 250),
		Message:  format.Truncate(plainBody(m), ntfyMaxMessageBytes, "…"),
		Priority: ntfyPriority(cfg, m),
		Tags:     []string{"vault"},
	}
	resp, err := postJSON(ctx, outbound.NewEndpoint(env.Outbound), target, header, body)
	if err != nil {
		return fmt.Errorf("ntfy: %w%s", err, reasonFrom(resp, cfg, "error"))
	}
	return nil
}

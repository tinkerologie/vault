package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/outbound"
)

// gotifyMaxMessageBytes bounds a Gotify message. Gotify has no documented
// limit; this keeps alerts readable and requests small.
const gotifyMaxMessageBytes = 8000

type gotifyProvider struct{}

func init() { mustRegisterProvider(gotifyProvider{}) }

func (gotifyProvider) Type() string  { return "gotify" }
func (gotifyProvider) Label() string { return "Gotify" }

// The application token goes to the server, so moving the server needs the
// token re-entered.
func (gotifyProvider) DestinationFields() []string { return []string{"server_url"} }

func (gotifyProvider) Validate(cfg Config) error {
	server := cfg.String("server_url")
	if server == "" {
		return errors.New("server_url is required")
	}
	if err := checkServerURL("server_url", server); err != nil {
		return err
	}
	if !cfg.Sealed("token") {
		token := cfg.String("token")
		if token == "" {
			return errors.New("token is required: the Gotify application token")
		}
		if !validHeaderValue(token) || len(token) > 256 {
			return errors.New("token must be at most 256 characters on one line")
		}
	}
	return intInRange(cfg, "priority", 0, 10)
}

// gotifyPriority maps severity onto Gotify's 0–10 scale. The Android app is
// silent below 4 and treats 8 and above as high importance.
func gotifyPriority(cfg Config, m Message) int {
	def := 4
	switch m.Severity {
	case SeverityCritical:
		def = 8
	case SeverityWarning:
		def = 5
	case SeveritySuccess:
		def = 2
	}
	return intOr(cfg, "priority", 0, 10, def)
}

type gotifyMessage struct {
	Title    string         `json:"title"`
	Message  string         `json:"message"`
	Priority int            `json:"priority"`
	Extras   map[string]any `json:"extras"`
}

func (gotifyProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	token := cfg.String("token")
	if token == "" || !validHeaderValue(token) {
		return errors.New("gotify: token is not set")
	}
	target, err := joinPath(cfg.String("server_url"), "/message")
	if err != nil {
		return fmt.Errorf("gotify: %w", err)
	}
	// The token travels only in the header, never in the query string, so it
	// stays out of reverse-proxy access logs.
	header := http.Header{"X-Gotify-Key": []string{token}}
	body := gotifyMessage{
		Title:    truncate(m.Title, 250),
		Message:  format.Truncate(plainBody(m), gotifyMaxMessageBytes, "…"),
		Priority: gotifyPriority(cfg, m),
		Extras:   map[string]any{"client::display": map[string]string{"contentType": "text/plain"}},
	}
	resp, err := postJSON(ctx, outbound.NewEndpoint(env.Outbound), target, header, body)
	if err != nil {
		return fmt.Errorf("gotify: %w%s", err, reasonFrom(resp, cfg, "errorDescription", "error"))
	}
	return nil
}

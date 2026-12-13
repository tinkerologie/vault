package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/outbound"
)

// Helpers shared by the HTTP push providers (#786): ntfy, Pushover, Gotify,
// Slack, Telegram and Generic Webhook.

// errNotANumber reports an integer setting holding something else.
var errNotANumber = errors.New("must be a whole number")

// Int reads an integer setting. The web form sends numbers as strings, the
// API may send JSON numbers; both are accepted. ok is false when the setting
// is absent or blank.
func (c Config) Int(key string) (n int, ok bool, err error) {
	switch v := c[key].(type) {
	case nil:
		return 0, false, nil
	case float64:
		if v != math.Trunc(v) || math.Abs(v) > 1<<31 {
			return 0, true, errNotANumber
		}
		return int(v), true, nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, false, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, true, errNotANumber
		}
		return n, true, nil
	default:
		return 0, true, errNotANumber
	}
}

// intInRange validates an optional integer setting.
func intInRange(cfg Config, key string, lo, hi int) error {
	n, ok, err := cfg.Int(key)
	if !ok {
		return nil
	}
	if err != nil || n < lo || n > hi {
		return fmt.Errorf("%s must be a whole number from %d to %d", key, lo, hi)
	}
	return nil
}

// intOr returns an integer setting when it is present and within range,
// otherwise def. Sends use it so a bad stored value never fails a delivery.
func intOr(cfg Config, key string, lo, hi, def int) int {
	n, ok, err := cfg.Int(key)
	if !ok || err != nil || n < lo || n > hi {
		return def
	}
	return n
}

// plainBody renders a message as plain text: the summary, the detail and
// one "Name: Value" line per field.
func plainBody(m Message) string {
	var b strings.Builder
	write := func(s string) {
		if s == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s)
	}
	write(m.Subject)
	if m.Body != "" && m.Body != m.Subject {
		write(m.Body)
	}
	for _, f := range m.Fields {
		write(f.Name + ": " + f.Value)
	}
	return b.String()
}

// checkServerURL validates an operator-chosen server address for the user
// endpoint tier: http(s), no login, no query string or fragment, and not a
// literal address the tier refuses. Host names are checked at connect time.
func checkServerURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s must be a URL such as https://host", field)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return fmt.Errorf("%s must not include a query string or fragment", field)
	}
	if err := outbound.NewEndpoint(outbound.Options{}).CheckURL(raw); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// joinPath appends an API path to a server URL that may itself live under a
// sub-path, such as https://host/gotify/.
func joinPath(server, path string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil || u.Host == "" {
		return "", errors.New("server address is not a valid URL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawPath = ""
	return u.String(), nil
}

// validHeaderValue rejects values that could split or corrupt a header.
func validHeaderValue(s string) bool {
	for _, r := range s {
		if r == '\r' || r == '\n' || r == 0 || (unicode.IsControl(r) && r != '\t') {
			return false
		}
	}
	return true
}

// postJSON sends v as a JSON POST through client and returns the response.
// HTTP errors return both the response and the error, as outbound.Client.Do.
func postJSON(ctx context.Context, client *outbound.Client, target string, header http.Header, v any) (*outbound.Response, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode message: %w", err)
	}
	return post(ctx, client, target, header, "application/json", body)
}

func post(ctx context.Context, client *outbound.Client, target string, header http.Header, contentType string, body []byte) (*outbound.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		// The URL holds secrets for some providers; never echo it.
		return nil, errors.New("build request")
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "Vault")
	return client.Do(req)
}

// reasonFrom picks a provider's own error text out of a JSON error body,
// trying each key in turn, and returns it as " (reason)" or "". The text is
// redacted of cfg's secrets before it is shortened, so a cut never leaves a
// secret's prefix that exact redaction could no longer match.
func reasonFrom(resp *outbound.Response, cfg Config, keys ...string) string {
	if resp == nil || len(resp.Body) == 0 {
		return ""
	}
	var body map[string]any
	if json.Unmarshal(resp.Body, &body) != nil {
		return ""
	}
	for _, k := range keys {
		switch v := body[k].(type) {
		case string:
			if s := cleanReason(redactText(v, cfg)); s != "" {
				return " (" + s + ")"
			}
		case []any:
			parts := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok {
					if s = cleanReason(redactText(s, cfg)); s != "" {
						parts = append(parts, s)
					}
				}
			}
			if len(parts) > 0 {
				return " (" + truncate(strings.Join(parts, "; "), 160) + ")"
			}
		}
	}
	return ""
}

// redactText replaces every secret value of cfg in s, as SafeError does for
// a whole error.
func redactText(s string, cfg Config) string {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return ""
	}
	return outbound.Redact(errors.New(s), credentials.SecretValues(string(raw))...).Error()
}

// cleanReason keeps a provider's error text short and on one line. Redact
// the text first (redactText): shortening can cut a secret.
func cleanReason(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }), " ")
	return truncate(s, 160)
}

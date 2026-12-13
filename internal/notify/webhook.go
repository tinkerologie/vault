package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
)

// WebhookSchemaVersion is the Generic Webhook envelope version. Additive
// fields keep it; a breaking change bumps it.
const WebhookSchemaVersion = 1

// WebhookSignatureHeader carries "sha256=<hex>", the HMAC-SHA256 of the raw
// request body keyed with the channel's secret.
const WebhookSignatureHeader = "X-Vault-Signature-256"

// Generic Webhook setting limits.
const (
	webhookMaxAuthHeader = 4096
	webhookMinSecret     = 16
	webhookMaxSecret     = 512
)

// WebhookEnvelope is the JSON body a Generic Webhook receives.
type WebhookEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	Event         string `json:"event"`
	Severity      string `json:"severity"`
	Title         string `json:"title"`
	Summary       string `json:"summary"`
	Details       string `json:"details"`
	Timestamp     string `json:"timestamp"`
	// Job names the Job for Backup Run events; null otherwise.
	Job    *string `json:"job"`
	Fields []Field `json:"fields"`
}

type webhookProvider struct{}

func init() { mustRegisterProvider(webhookProvider{}) }

func (webhookProvider) Type() string  { return "webhook" }
func (webhookProvider) Label() string { return "Generic Webhook" }

// The URL is itself masked (its path or query often holds a token), so the
// credentials package already treats a retyped URL on another origin as a
// destination change; no visible field moves the secrets.
func (webhookProvider) DestinationFields() []string { return []string{} }

func (webhookProvider) Validate(cfg Config) error {
	if !cfg.Sealed("webhook_url") {
		if err := checkWebhookURL(cfg.String("webhook_url")); err != nil {
			return err
		}
	}
	if h := cfg.String("auth_header"); h != "" && !cfg.Sealed("auth_header") {
		if !validHeaderValue(h) || len(h) > webhookMaxAuthHeader {
			return fmt.Errorf("auth_header must be one line of at most %d characters", webhookMaxAuthHeader)
		}
	}
	if s := cfg.String("secret"); s != "" && !cfg.Sealed("secret") {
		if len(s) < webhookMinSecret || len(s) > webhookMaxSecret {
			return fmt.Errorf("secret must be %d to %d characters", webhookMinSecret, webhookMaxSecret)
		}
	}
	return nil
}

func checkWebhookURL(raw string) error {
	if raw == "" {
		return errors.New("webhook_url is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("webhook_url must be a URL such as https://host/path")
	}
	if u.Fragment != "" {
		return errors.New("webhook_url must not include a fragment")
	}
	if err := outbound.NewEndpoint(outbound.Options{}).CheckURL(raw); err != nil {
		return fmt.Errorf("webhook_url: %w", err)
	}
	return nil
}

func webhookEnvelope(m Message) WebhookEnvelope {
	event := string(m.Event)
	if event == "" {
		event = "test"
	}
	ts := m.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	env := WebhookEnvelope{
		SchemaVersion: WebhookSchemaVersion,
		Event:         event,
		Severity:      string(m.Severity),
		Title:         m.Title,
		Summary:       m.Subject,
		Details:       m.Body,
		Timestamp:     ts.UTC().Format(time.RFC3339),
		Fields:        m.Fields,
	}
	if env.Fields == nil {
		env.Fields = []Field{}
	}
	if spec, ok := LookupEvent(m.Event); ok && spec.Group == "Backup Run" && m.Source != "" {
		job := m.Source
		env.Job = &job
	}
	return env
}

// webhookSignature returns the X-Vault-Signature-256 value for body.
func webhookSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (webhookProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	target := cfg.String("webhook_url")
	if err := checkWebhookURL(target); err != nil {
		return err
	}
	envelope := webhookEnvelope(m)
	body, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("webhook: encode message: %w", err)
	}
	header := http.Header{}
	header.Set("X-Vault-Event", envelope.Event)
	if h := cfg.String("auth_header"); h != "" && validHeaderValue(h) {
		header.Set("Authorization", h)
	}
	if s := cfg.String("secret"); s != "" {
		header.Set(WebhookSignatureHeader, webhookSignature(s, body))
	}
	// A receiver's error body is arbitrary, so only the status is reported.
	if _, err := post(ctx, outbound.NewEndpoint(env.Outbound), strings.TrimSpace(target), header, "application/json", body); err != nil {
		return fmt.Errorf("webhook: %w", err)
	}
	return nil
}

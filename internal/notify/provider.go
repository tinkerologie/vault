package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/outbound"
)

// Config is a channel's provider settings, decoded from its JSON config.
type Config map[string]any

// ParseConfig decodes a channel config. It must be a JSON object.
func ParseConfig(raw string) (Config, error) {
	if strings.TrimSpace(raw) == "" {
		return Config{}, nil
	}
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil || c == nil {
		return nil, errors.New("config must be a JSON object")
	}
	return c, nil
}

// String returns a trimmed string field, or "" when absent or not a string.
func (c Config) String(key string) string {
	s, _ := c[key].(string)
	return strings.TrimSpace(s)
}

// Sealed reports whether a field still holds a sealed secret, which happens
// when this server's vault.key cannot open it (Credentials Locked).
func (c Config) Sealed(key string) bool {
	s, _ := c[key].(string)
	return credentials.IsSealedValue(s)
}

// Env carries what providers need from the host. The zero value is
// production; tests replace the transport and the Unraid helper.
type Env struct {
	// Outbound tunes every HTTP client a provider builds.
	Outbound outbound.Options
	// Unraid replaces the Unraid notify helper.
	Unraid func(event, subject, description string, importance Importance) error
}

// Provider delivers messages for one channel type. Later milestones add
// providers with RegisterProvider; see ADR 0015 for the contract.
type Provider interface {
	// Type is the stored channel type, such as "discord".
	Type() string
	// Label is the display name, such as "Discord".
	Label() string
	// Validate checks a config before it is saved or a draft is tested.
	// Fields that are still sealed (Credentials Locked) must be accepted as
	// they are. Deliver does not call it.
	Validate(cfg Config) error
	// DestinationFields names the visible config fields that decide where
	// the channel's secrets are sent, such as a server URL. Changing one
	// requires re-entering the secrets (credentials.MergeConfigEdit). Masked
	// URL fields (webhook_url) are always checked by origin, so they need not
	// be listed. Return an empty slice only when no visible field moves the
	// secrets, as for a fixed SaaS host.
	DestinationFields() []string
	// Send delivers msg. It must respect ctx, use the outbound transport for
	// network access, and return errors that carry no secrets or URLs. It
	// checks the settings it cannot do without (the destination) and leaves
	// out optional settings that are invalid rather than failing.
	Send(ctx context.Context, env Env, cfg Config, msg Message) error
}

var providers = struct {
	sync.RWMutex
	byType map[string]Provider
}{byType: map[string]Provider{}}

// RegisterProvider makes a provider available. Call it from an init function.
func RegisterProvider(p Provider) error {
	providers.Lock()
	defer providers.Unlock()
	if _, dup := providers.byType[p.Type()]; dup {
		return fmt.Errorf("notification provider %q is already registered", p.Type())
	}
	providers.byType[p.Type()] = p
	return nil
}

func mustRegisterProvider(p Provider) {
	if err := RegisterProvider(p); err != nil {
		panic(err)
	}
}

// LookupProvider returns the provider for a channel type.
func LookupProvider(typ string) (Provider, bool) {
	providers.RLock()
	defer providers.RUnlock()
	p, ok := providers.byType[typ]
	return p, ok
}

// ProviderInfo describes a provider for the API.
type ProviderInfo struct {
	Type  string `json:"type"`
	Label string `json:"label"`
}

// Providers lists the registered providers, sorted by type.
func Providers() []ProviderInfo {
	providers.RLock()
	defer providers.RUnlock()
	out := make([]ProviderInfo, 0, len(providers.byType))
	for _, p := range providers.byType {
		out = append(out, ProviderInfo{Type: p.Type(), Label: p.Label()})
	}
	slices.SortFunc(out, func(a, b ProviderInfo) int { return strings.Compare(a.Type, b.Type) })
	return out
}

// ErrUnknownProvider reports a channel type no provider handles.
var ErrUnknownProvider = errors.New("unknown notification channel type")

// Deliver sends msg through the provider for typ using the opened config. A
// config the server key cannot open is refused with credentials.ErrLocked.
// The returned error is safe to log and show: URLs are stripped and every
// secret in the config is redacted.
func Deliver(ctx context.Context, env Env, typ, config string, msg Message) error {
	p, ok := LookupProvider(typ)
	if !ok {
		return ErrUnknownProvider
	}
	if credentials.IsLocked(config) {
		return credentials.ErrLocked
	}
	cfg, err := ParseConfig(config)
	if err != nil {
		return err
	}
	// Validate runs when a channel is saved or a draft is tested, not here:
	// a stored channel must keep sending even if a cosmetic setting it holds
	// (from an upgrade, say) would no longer pass. Send enforces what it needs.
	return SafeError(p.Send(ctx, env, cfg, msg), config)
}

// SafeError strips URLs from err and redacts the config's secrets.
func SafeError(err error, config string) error {
	return outbound.Redact(outbound.Sanitize(err), credentials.SecretValues(config)...)
}

// Warner is implemented by providers whose warnings their destination
// fields cannot show, such as an SMTP host sent to without TLS.
type Warner interface {
	Warnings(cfg Config) []string
}

// Warnings returns operator-facing warnings for a config, such as an
// unencrypted http:// destination on the LAN.
func Warnings(typ string, cfg Config) []string {
	p, ok := LookupProvider(typ)
	if !ok {
		return nil
	}
	if w, ok := p.(Warner); ok {
		return w.Warnings(cfg)
	}
	var out []string
	fields := p.DestinationFields()
	// A masked URL (a Generic Webhook's webhook_url) is a destination too.
	for k := range cfg {
		if credentials.IsMaskedKey(k) && strings.HasSuffix(strings.ToLower(k), "_url") {
			fields = append(fields, k)
		}
	}
	for _, f := range fields {
		if outbound.IsPlaintext(cfg.String(f)) {
			out = append(out, "plaintext_lan")
			break
		}
	}
	return out
}

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"

	"github.com/tinkerologie/vault/internal/outbound"
)

// pushoverAPI is Pushover's message endpoint; it is fixed, so the SaaS tier
// reaches it over https only.
const pushoverAPI = "https://api.pushover.net/1/messages.json"

var pushoverHostsAllowed = []string{"api.pushover.net"}

// Pushover limits (https://pushover.net/api#limits) and emergency bounds.
const (
	pushoverMaxMessage    = 1024
	pushoverMaxTitle      = 250
	pushoverEmergency     = 2
	pushoverMinRetry      = 30
	pushoverMaxExpire     = 10800
	pushoverDefaultRetry  = 60
	pushoverDefaultExpire = 3600
)

var (
	// App tokens and user or group keys are 30 letters and digits.
	pushoverKey = regexp.MustCompile(`^[A-Za-z0-9]{30}$`)
	// One or more device names, comma separated, as the API accepts.
	pushoverDevices = regexp.MustCompile(`^[A-Za-z0-9_-]{1,25}(,[A-Za-z0-9_-]{1,25})*$`)
	pushoverSound   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

type pushoverProvider struct{}

func init() { mustRegisterProvider(pushoverProvider{}) }

func (pushoverProvider) Type() string  { return "pushover" }
func (pushoverProvider) Label() string { return "Pushover" }

// Pushover's host is fixed, so no visible field moves the secrets.
func (pushoverProvider) DestinationFields() []string { return []string{} }

func (pushoverProvider) Validate(cfg Config) error {
	for _, k := range []struct{ key, label string }{{"token", "token (application API token)"}, {"user_key", "user_key"}} {
		if cfg.Sealed(k.key) {
			continue
		}
		if !pushoverKey.MatchString(cfg.String(k.key)) {
			return fmt.Errorf("%s is required: 30 letters and digits", k.label)
		}
	}
	if d := cfg.String("device"); d != "" && !pushoverDevices.MatchString(d) {
		return errors.New("device must be one or more device names (letters, digits, - or _, up to 25 each), separated by commas")
	}
	if s := cfg.String("sound"); s != "" && !pushoverSound.MatchString(s) {
		return errors.New("sound must be a Pushover sound name")
	}
	if err := intInRange(cfg, "priority", -2, 2); err != nil {
		return err
	}
	if err := intInRange(cfg, "retry", pushoverMinRetry, pushoverMaxExpire); err != nil {
		return fmt.Errorf("retry must be at least %d seconds (and at most %d)", pushoverMinRetry, pushoverMaxExpire)
	}
	if err := intInRange(cfg, "expire", 1, pushoverMaxExpire); err != nil {
		return fmt.Errorf("expire must be at most %d seconds (3 hours)", pushoverMaxExpire)
	}
	return nil
}

// pushoverPriority maps severity onto Pushover's -2..2 scale: failures are
// high (1, bypassing quiet hours), successes low (-1, no sound).
func pushoverPriority(cfg Config, m Message) int {
	def := 0
	switch m.Severity {
	case SeverityCritical:
		def = 1
	case SeveritySuccess:
		def = -1
	}
	return intOr(cfg, "priority", -2, 2, def)
}

func pushoverValues(cfg Config, m Message) url.Values {
	v := url.Values{}
	v.Set("token", cfg.String("token"))
	v.Set("user", cfg.String("user_key"))
	title := truncate(m.Title, pushoverMaxTitle)
	if title == "" {
		title = "Vault"
	}
	v.Set("title", title)
	v.Set("message", truncate(plainBody(m), pushoverMaxMessage))
	if !m.Time.IsZero() {
		v.Set("timestamp", strconv.FormatInt(m.Time.Unix(), 10))
	}
	if d := cfg.String("device"); pushoverDevices.MatchString(d) {
		v.Set("device", d)
	}
	if s := cfg.String("sound"); pushoverSound.MatchString(s) {
		v.Set("sound", s)
	}
	priority := pushoverPriority(cfg, m)
	v.Set("priority", strconv.Itoa(priority))
	if priority == pushoverEmergency {
		// Emergency alerts repeat until acknowledged; Pushover refuses them
		// without retry (at least 30 s) and expire (at most 3 hours).
		v.Set("retry", strconv.Itoa(intOr(cfg, "retry", pushoverMinRetry, pushoverMaxExpire, pushoverDefaultRetry)))
		v.Set("expire", strconv.Itoa(intOr(cfg, "expire", 1, pushoverMaxExpire, pushoverDefaultExpire)))
	}
	return v
}

func (pushoverProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	if cfg.String("token") == "" || cfg.String("user_key") == "" {
		return errors.New("pushover: token and user_key are not set")
	}
	form := pushoverValues(cfg, m)
	resp, err := post(ctx, outbound.NewSaaS(pushoverHostsAllowed, env.Outbound), pushoverAPI, nil,
		"application/x-www-form-urlencoded", []byte(form.Encode()))
	if err != nil {
		return fmt.Errorf("pushover: %w%s", err, reasonFrom(resp, cfg, "errors"))
	}
	var status struct {
		Status int `json:"status"`
	}
	if json.Unmarshal(resp.Body, &status) != nil || status.Status != 1 {
		return fmt.Errorf("pushover: message was not accepted%s", reasonFrom(resp, cfg, "errors"))
	}
	return nil
}

// Package dms implements the Dead Man's Switch: outbound push check-ins to an
// external monitor (Healthchecks.io, Uptime Kuma or any URL) so the operator
// is alerted when Vault stops checking in or reports bad news (#788).
//
// There are two scopes. The Global Dead Man's Switch checks in on a fixed
// interval with the installation's backup posture. A per-Job Dead Man's
// Switch follows one Job's Backup Runs. Every request goes through the user
// endpoint tier of the shared outbound transport (ADR 0015), so the SSRF
// policy, redirect refusal and URL-free errors apply unchanged.
package dms

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/outbound"
)

// Protocol modes. Each decides how a signal becomes a request.
const (
	// ModeHealthchecks POSTs a plain-text summary to the ping URL, with
	// /start and /fail path suffixes (Healthchecks.io Pinging API).
	ModeHealthchecks = "healthchecks"
	// ModeUptimeKuma GETs the push URL with status=up|down and msg set in
	// the query; the path is never changed (Uptime Kuma push monitor).
	ModeUptimeKuma = "uptime_kuma"
	// ModeGeneric GETs the URL exactly as entered, only when healthy.
	ModeGeneric = "generic"
)

// Modes lists the protocol modes in display order.
var Modes = []string{ModeHealthchecks, ModeUptimeKuma, ModeGeneric}

// ValidMode reports whether m is a supported protocol mode.
func ValidMode(m string) bool {
	switch m {
	case ModeHealthchecks, ModeUptimeKuma, ModeGeneric:
		return true
	}
	return false
}

// Signal is what a check-in tells the monitor.
type Signal int

const (
	// SignalStart marks a Backup Run starting (Healthchecks.io only).
	SignalStart Signal = iota
	// SignalHealthy reports success.
	SignalHealthy
	// SignalFail reports failure.
	SignalFail
)

func (s Signal) String() string {
	switch s {
	case SignalStart:
		return "start"
	case SignalHealthy:
		return "healthy"
	case SignalFail:
		return "fail"
	}
	return "unknown"
}

const (
	// MaxSummaryBytes caps a Healthchecks.io request body. The hosted
	// service stores the first 100 kB; Vault's summaries are far shorter.
	MaxSummaryBytes = 10 << 10
	// MaxKumaMsgRunes caps Uptime Kuma's msg parameter.
	MaxKumaMsgRunes = 250
	// MaxURLLength bounds a stored push URL.
	MaxURLLength = 2048
	// RetryDelay is the wait before the single retry of a transient error.
	RetryDelay = 3 * time.Second
)

// Result describes one Send. Sent is false when the mode withholds the
// signal (Generic URL never reports failure; only Healthchecks.io has a
// start signal), in which case nothing was requested.
type Result struct {
	Sent       bool
	StatusCode int
	Latency    time.Duration
}

// Client sends check-ins through the user endpoint tier.
type Client struct {
	http  *outbound.Client
	sleep func(ctx context.Context, d time.Duration) error
}

// NewClient returns a Client. The zero Options is production behaviour;
// tests inject a resolver and dialer through outboundtest.
func NewClient(opts outbound.Options) *Client {
	opts.Timeout = outbound.DefaultTimeout
	return &Client{http: outbound.NewEndpoint(opts), sleep: sleepContext}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ErrMonitorRejected reports a 2xx answer that says the ping was ignored,
// such as Healthchecks.io's "OK (not found)" for an unknown check.
var ErrMonitorRejected = errors.New("monitor ignored the ping")

// Validate checks a mode and push URL before they are saved: the mode is
// known, the URL is http(s) without a login or fragment, within
// MaxURLLength, and passes the transport's static address rules.
func Validate(mode, pushURL string) error {
	if !ValidMode(mode) {
		return errors.New("mode must be healthchecks, uptime_kuma or generic")
	}
	raw := strings.TrimSpace(pushURL)
	if raw == "" {
		return errors.New("push URL is required")
	}
	if len(raw) > MaxURLLength {
		return fmt.Errorf("push URL must be at most %d characters", MaxURLLength)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("push URL is not valid")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("push URL must not contain a fragment (#)")
	}
	if err := outbound.NewEndpoint(outbound.Options{}).CheckURL(raw); err != nil {
		return fmt.Errorf("push URL: %w", err)
	}
	return nil
}

// Send delivers one signal. A network error or 5xx answer is retried once
// after RetryDelay; a 4xx, a redirect, a policy refusal or a rejected ping
// is not. The error never contains the push URL.
func (c *Client) Send(ctx context.Context, mode, pushURL string, sig Signal, summary string) (Result, error) {
	method, target, body, ok, err := buildRequest(mode, strings.TrimSpace(pushURL), sig, summary)
	if err != nil || !ok {
		return Result{}, err
	}
	res, err := c.attempt(ctx, method, target, body)
	if err != nil && retryable(err) {
		if serr := c.sleep(ctx, RetryDelay); serr != nil {
			return res, serr
		}
		res, err = c.attempt(ctx, method, target, body)
	}
	return res, outbound.Redact(err, append([]string{pushURL}, secretParts(pushURL)...)...)
}

func (c *Client) attempt(ctx context.Context, method, target string, body []byte) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return Result{}, errors.New("push URL is not valid")
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		req.Body = http.NoBody
	}
	req.Header.Set("User-Agent", "Vault")
	start := time.Now()
	resp, err := c.http.Do(req)
	res := Result{Sent: true, Latency: time.Since(start)}
	if resp != nil {
		res.StatusCode = resp.StatusCode
	}
	if err == nil && resp != nil {
		if b := strings.TrimSpace(string(resp.Body)); strings.HasPrefix(b, "OK (") {
			// Healthchecks.io: "OK (not found)", "OK (rate limited)".
			return res, fmt.Errorf("%w: %s", ErrMonitorRejected, strings.TrimSuffix(strings.TrimPrefix(b, "OK ("), ")"))
		}
	}
	return res, err
}

// retryable reports a transient failure: a 5xx answer or a network error.
// A policy refusal, 4xx, redirect or rejected ping would fail again.
func retryable(err error) bool {
	var se *outbound.StatusError
	switch {
	case errors.As(err, &se):
		return se.Code >= 500
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, outbound.ErrBlockedAddress), errors.Is(err, outbound.ErrPlaintextPublic),
		errors.Is(err, outbound.ErrSchemeNotAllowed), errors.Is(err, outbound.ErrUserinfo),
		errors.Is(err, outbound.ErrRedirect), errors.Is(err, ErrMonitorRejected):
		return false
	}
	var dnsErr *net.DNSError
	return !errors.As(err, &dnsErr) || !dnsErr.IsNotFound
}

// buildRequest turns a signal into a request. ok is false when the mode
// withholds the signal.
func buildRequest(mode, pushURL string, sig Signal, summary string) (method, target string, body []byte, ok bool, err error) {
	u, perr := url.Parse(pushURL)
	if perr != nil || u.Host == "" {
		return "", "", nil, false, errors.New("push URL is not valid")
	}
	switch mode {
	case ModeHealthchecks:
		switch sig {
		case SignalStart:
			u.Path = strings.TrimSuffix(u.Path, "/") + "/start"
		case SignalFail:
			u.Path = strings.TrimSuffix(u.Path, "/") + "/fail"
		}
		u.RawPath = ""
		return http.MethodPost, u.String(), []byte(capBytes(summary, MaxSummaryBytes)), true, nil
	case ModeUptimeKuma:
		if sig == SignalStart {
			return "", "", nil, false, nil
		}
		q := u.Query()
		q.Set("status", "up")
		if sig == SignalFail {
			q.Set("status", "down")
		}
		q.Set("msg", capRunes(summary, MaxKumaMsgRunes))
		u.RawQuery = q.Encode()
		return http.MethodGet, u.String(), nil, true, nil
	case ModeGeneric:
		if sig != SignalHealthy {
			return "", "", nil, false, nil
		}
		return http.MethodGet, pushURL, nil, true, nil
	}
	return "", "", nil, false, errors.New("unknown Dead Man's Switch mode")
}

// capBytes returns the longest valid UTF-8 prefix of s within n bytes.
func capBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// secretParts returns the path segments and query values of a push URL, the
// places a token lives, so an echoed token is redacted from errors too.
func secretParts(pushURL string) []string {
	u, err := url.Parse(strings.TrimSpace(pushURL))
	if err != nil {
		return nil
	}
	var out []string
	for seg := range strings.SplitSeq(u.Path, "/") {
		if len(seg) >= 8 {
			out = append(out, seg)
		}
	}
	for _, vs := range u.Query() {
		for _, v := range vs {
			if len(v) >= 8 {
				out = append(out, v)
			}
		}
	}
	return out
}

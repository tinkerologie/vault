package dms

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

// monitorFake records requests the way the real monitors receive them.
type monitorFake struct {
	mu       sync.Mutex
	requests []recorded
	// replies are served in order; the last one repeats.
	replies []reply
}

type recorded struct {
	Method, Path, RawQuery, ContentType, Body string
}

type reply struct {
	status int
	body   string
}

func (f *monitorFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recorded{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), string(raw)})
	rep := reply{status: http.StatusOK, body: "OK"}
	if n := len(f.requests); len(f.replies) > 0 {
		rep = f.replies[min(n, len(f.replies))-1]
	}
	f.mu.Unlock()
	w.WriteHeader(rep.status)
	_, _ = io.WriteString(w, rep.body)
}

func (f *monitorFake) got() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

// newFake serves the monitor on "monitor.example" (public, https) and
// "kuma.lan" (private LAN, plain http allowed).
func newFake(t *testing.T, replies ...reply) (*monitorFake, *Client, *[]time.Duration) {
	t.Helper()
	fake := &monitorFake{replies: replies}
	srv := outboundtest.New(t, fake, map[string]string{
		"monitor.example": "203.0.113.10",
		"kuma.lan":        "192.168.1.20",
		"metadata.lan":    "169.254.169.254",
	})
	c := NewClient(srv.Options())
	var slept []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	return fake, c, &slept
}

func TestHealthchecksSignals(t *testing.T) {
	fake, c, _ := newFake(t)
	base := "https://monitor.example/ping/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278"
	ctx := context.Background()
	for _, sig := range []Signal{SignalStart, SignalHealthy, SignalFail} {
		res, err := c.Send(ctx, ModeHealthchecks, base, sig, "Job \"Appdata\": partial (1/5 items failed)")
		if err != nil || !res.Sent || res.StatusCode != 200 {
			t.Fatalf("%v: res=%+v err=%v", sig, res, err)
		}
	}
	got := fake.got()
	wantPaths := []string{
		"/ping/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278/start",
		"/ping/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278",
		"/ping/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278/fail",
	}
	for i, r := range got {
		if r.Method != http.MethodPost || r.Path != wantPaths[i] {
			t.Errorf("request %d = %s %s, want POST %s", i, r.Method, r.Path, wantPaths[i])
		}
		if !strings.HasPrefix(r.ContentType, "text/plain") {
			t.Errorf("content type = %q", r.ContentType)
		}
		if r.Body != `Job "Appdata": partial (1/5 items failed)` {
			t.Errorf("body = %q", r.Body)
		}
	}
}

func TestHealthchecksKeepsQueryAndTrailingSlash(t *testing.T) {
	fake, c, _ := newFake(t)
	_, err := c.Send(context.Background(), ModeHealthchecks, "https://monitor.example/fqOOd6/db-backup/?create=1", SignalFail, "x")
	if err != nil {
		t.Fatal(err)
	}
	r := fake.got()[0]
	if r.Path != "/fqOOd6/db-backup/fail" || r.RawQuery != "create=1" {
		t.Errorf("got %s ? %s", r.Path, r.RawQuery)
	}
}

func TestHealthchecksBodyCapped(t *testing.T) {
	fake, c, _ := newFake(t)
	long := strings.Repeat("é", MaxSummaryBytes) // 2 bytes each
	if _, err := c.Send(context.Background(), ModeHealthchecks, "https://monitor.example/u", SignalHealthy, long); err != nil {
		t.Fatal(err)
	}
	body := fake.got()[0].Body
	if len(body) > MaxSummaryBytes || !strings.HasPrefix(long, body) || len(body) < MaxSummaryBytes-2 {
		t.Errorf("body length %d, want a valid UTF-8 prefix of at most %d bytes", len(body), MaxSummaryBytes)
	}
}

func TestHealthchecksNotFoundBodyIsADeliveryError(t *testing.T) {
	// hc-ping.com answers an unknown UUID with 200 and "OK (not found)".
	fake, c, slept := newFake(t, reply{200, "OK (not found)"})
	res, err := c.Send(context.Background(), ModeHealthchecks, "https://monitor.example/u", SignalHealthy, "x")
	if err == nil || !strings.Contains(err.Error(), "not found") || res.StatusCode != 200 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(fake.got()) != 1 || len(*slept) != 0 {
		t.Errorf("a configuration answer must not be retried: %d requests", len(fake.got()))
	}
}

func TestUptimeKumaSignals(t *testing.T) {
	fake, c, _ := newFake(t, reply{200, `{"ok":true}`})
	push := "http://kuma.lan:3001/api/push/AbCdEf123?status=up&msg=OK&ping="
	ctx := context.Background()
	if res, err := c.Send(ctx, ModeUptimeKuma, push, SignalStart, "starting"); err != nil || res.Sent {
		t.Fatalf("start must be a no-op for Uptime Kuma: %+v %v", res, err)
	}
	if _, err := c.Send(ctx, ModeUptimeKuma, push, SignalHealthy, "Vault: OK (4 jobs healthy)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx, ModeUptimeKuma, push, SignalFail, strings.Repeat("x", 400)); err != nil {
		t.Fatal(err)
	}
	got := fake.got()
	if len(got) != 2 {
		t.Fatalf("requests = %d", len(got))
	}
	for _, r := range got {
		if r.Method != http.MethodGet || r.Path != "/api/push/AbCdEf123" || r.Body != "" {
			t.Errorf("request = %+v", r)
		}
	}
	up := parseQuery(t, got[0].RawQuery)
	if up["status"] != "up" || up["msg"] != "Vault: OK (4 jobs healthy)" || up["ping"] != "" {
		t.Errorf("up query = %v", up)
	}
	down := parseQuery(t, got[1].RawQuery)
	if down["status"] != "down" || len([]rune(down["msg"])) != MaxKumaMsgRunes {
		t.Errorf("down query status=%q msg length=%d", down["status"], len([]rune(down["msg"])))
	}
}

func TestUptimeKumaUnknownTokenIsNotRetried(t *testing.T) {
	fake, c, slept := newFake(t, reply{404, `{"ok":false,"msg":"Monitor not found or not active."}`})
	res, err := c.Send(context.Background(), ModeUptimeKuma, "http://kuma.lan/api/push/tok", SignalHealthy, "x")
	var se *outbound.StatusError
	if !errors.As(err, &se) || se.Code != 404 || res.StatusCode != 404 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(fake.got()) != 1 || len(*slept) != 0 {
		t.Errorf("4xx must not be retried")
	}
}

func TestGenericSendsOnlyWhenHealthy(t *testing.T) {
	fake, c, _ := newFake(t)
	push := "https://monitor.example/beat/abc?token=xyz&x=1"
	ctx := context.Background()
	for _, sig := range []Signal{SignalStart, SignalFail} {
		if res, err := c.Send(ctx, ModeGeneric, push, sig, "unhealthy"); err != nil || res.Sent {
			t.Fatalf("%v must be withheld: %+v %v", sig, res, err)
		}
	}
	if _, err := c.Send(ctx, ModeGeneric, push, SignalHealthy, "ok"); err != nil {
		t.Fatal(err)
	}
	got := fake.got()
	if len(got) != 1 || got[0].Method != http.MethodGet || got[0].Path != "/beat/abc" || got[0].RawQuery != "token=xyz&x=1" {
		t.Errorf("requests = %+v", got)
	}
}

func TestRetriesOnceAfterTransientError(t *testing.T) {
	fake, c, slept := newFake(t, reply{503, "busy"}, reply{200, "OK"})
	res, err := c.Send(context.Background(), ModeHealthchecks, "https://monitor.example/u", SignalHealthy, "x")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(fake.got()) != 2 || len(*slept) != 1 || (*slept)[0] != RetryDelay {
		t.Errorf("requests=%d sleeps=%v", len(fake.got()), *slept)
	}
}

func TestRetriesOnlyOnce(t *testing.T) {
	fake, c, _ := newFake(t, reply{500, "down"})
	_, err := c.Send(context.Background(), ModeGeneric, "https://monitor.example/u", SignalHealthy, "x")
	if err == nil || len(fake.got()) != 2 {
		t.Fatalf("err=%v requests=%d", err, len(fake.got()))
	}
}

func TestBlockedAndPlaintextPublicAreRefused(t *testing.T) {
	fake, c, slept := newFake(t)
	ctx := context.Background()
	if _, err := c.Send(ctx, ModeGeneric, "http://metadata.lan/latest", SignalHealthy, "x"); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Errorf("metadata: %v", err)
	}
	if _, err := c.Send(ctx, ModeGeneric, "http://monitor.example/u", SignalHealthy, "x"); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Errorf("plain public: %v", err)
	}
	if len(fake.got()) != 0 || len(*slept) != 0 {
		t.Errorf("policy refusals must not reach the network or retry")
	}
}

func TestErrorsNeverContainThePushURL(t *testing.T) {
	_, c, _ := newFake(t)
	secret := "https://unknown.example/ping/SECRET-TOKEN-123"
	_, err := c.Send(context.Background(), ModeHealthchecks, secret, SignalHealthy, "x")
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN-123") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendHonoursCancellationDuringRetryWait(t *testing.T) {
	fake, c, _ := newFake(t, reply{502, ""})
	ctx, cancel := context.WithCancel(context.Background())
	c.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := c.Send(ctx, ModeHealthchecks, "https://monitor.example/u", SignalHealthy, "x")
	if !errors.Is(err, context.Canceled) || len(fake.got()) != 1 {
		t.Fatalf("err=%v requests=%d", err, len(fake.got()))
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		mode, raw string
		ok        bool
	}{
		{ModeHealthchecks, "https://hc-ping.com/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278", true},
		{ModeUptimeKuma, "http://192.168.1.20:3001/api/push/abc?status=up&msg=OK&ping=", true},
		{ModeGeneric, "https://example.com/beat", true},
		{"pagerduty", "https://example.com/x", false},
		{ModeGeneric, "", false},
		{ModeGeneric, "ftp://example.com/x", false},
		{ModeGeneric, "https://user:pw@example.com/x", false},
		{ModeGeneric, "http://127.0.0.1/x", false},
		{ModeGeneric, "http://8.8.8.8/x", false},
		{ModeGeneric, "https://example.com/" + strings.Repeat("a", MaxURLLength), false},
		{ModeGeneric, "https://example.com/x#frag", false},
	} {
		err := Validate(tc.mode, tc.raw)
		if (err == nil) != tc.ok {
			t.Errorf("Validate(%q, %q) = %v, want ok=%v", tc.mode, tc.raw, err, tc.ok)
		}
	}
}

func parseQuery(t *testing.T, raw string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for kv := range strings.SplitSeq(raw, "&") {
		k, v, _ := strings.Cut(kv, "=")
		dv, err := url.QueryUnescape(v)
		if err != nil {
			t.Fatalf("query %q: %v", raw, err)
		}
		out[k] = dv
	}
	return out
}

func TestSleepContext(t *testing.T) {
	if err := sleepContext(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("elapsed sleep = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepContext(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sleep = %v", err)
	}
}

func TestCapBytesKeepsValidUTF8(t *testing.T) {
	// "é" is two bytes; cutting through it must drop the whole rune.
	if got := capBytes("aé", 2); got != "a" {
		t.Fatalf("capBytes = %q", got)
	}
}

func TestBuildRequestRefusesBadInput(t *testing.T) {
	if _, _, _, _, err := buildRequest("smoke", "https://monitor.example/x", SignalHealthy, ""); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if _, _, _, _, err := buildRequest(ModeGeneric, "/no-host", SignalHealthy, ""); err == nil {
		t.Fatal("URL without a host accepted")
	}
	if err := Validate(ModeGeneric, "https://monitor.example/%zz"); err == nil {
		t.Fatal("unparsable URL accepted")
	}
}

func TestSecretPartsIncludesQueryTokens(t *testing.T) {
	got := secretParts("https://monitor.example/api/push/short?token=abcdefgh1234&x=1")
	if !slices.Contains(got, "abcdefgh1234") || slices.Contains(got, "1") {
		t.Fatalf("secretParts = %v", got)
	}
	if secretParts("https://monitor.example/%zz") != nil {
		t.Fatal("unparsable URL produced parts")
	}
}

// hangingClient serves a monitor that accepts the request and never
// answers, with the given per-attempt timeout.
func hangingClient(t *testing.T, timeout time.Duration) (*Client, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	release := make(chan struct{})
	srv := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}), map[string]string{"monitor.example": "203.0.113.10"})
	// Cleanups run last-in first-out: free the hung handlers before the
	// server shuts down and waits for them.
	t.Cleanup(func() { close(release) })
	opts := srv.Options()
	opts.Timeout = timeout
	c := &Client{http: outbound.NewEndpoint(opts), sleep: func(context.Context, time.Duration) error { return nil }}
	return c, &hits
}

func TestTimedOutAttemptIsRetriedOnce(t *testing.T) {
	c, hits := hangingClient(t, 50*time.Millisecond)
	_, err := c.Send(context.Background(), ModeHealthchecks, "https://monitor.example/ping/abcdefgh-uuid", SignalHealthy, "x")
	if err == nil || hits.Load() != 2 {
		t.Fatalf("hits=%d err=%v", hits.Load(), err)
	}
	if strings.Contains(err.Error(), "abcdefgh-uuid") {
		t.Fatalf("error leaks the token: %v", err)
	}
}

func TestCallerDeadlineIsNotRetried(t *testing.T) {
	c, hits := hangingClient(t, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Send(ctx, ModeHealthchecks, "https://monitor.example/ping/x", SignalHealthy, "x"); err == nil {
		t.Fatal("no error")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}

func TestRejectedPingNeverEchoesTheBody(t *testing.T) {
	for body, want := range map[string]string{
		"OK (not found)":    "monitor ignored the ping: check not found",
		"OK (rate limited)": "monitor ignored the ping: rate limited",
		"OK (\x1b[31m" + strings.Repeat("attacker text ", 200) + ")": "monitor ignored the ping",
	} {
		_, c, _ := newFake(t, reply{200, body})
		_, err := c.Send(context.Background(), ModeHealthchecks, "https://monitor.example/u", SignalHealthy, "x")
		if err == nil || err.Error() != want || !errors.Is(err, ErrMonitorRejected) {
			t.Errorf("%.20q: err = %v, want %q", body, err, want)
		}
	}
}

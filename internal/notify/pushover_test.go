package notify

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/outbound"
)

const (
	pushoverAppToken = "azGDORePK8gMaC0QOYAMyEEuzJnyUi"
	pushoverUserKey  = "uQiRzpo4DXghDmr9QzzfQu27cmVRsG"
	pushoverOK       = `{"status":1,"request":"647d2300-702c-4b38-8b2f-d56326ae460b"}`
)

var pushoverHosts = map[string]string{"api.pushover.net": "104.20.27.32"}

func pushoverCfg(extra string) string {
	return `{"token":"` + pushoverAppToken + `","user_key":"` + pushoverUserKey + `"` + extra + `}`
}

func pushoverForm(t *testing.T, r recordedRequest) url.Values {
	t.Helper()
	if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatalf("content type = %q", r.Header.Get("Content-Type"))
	}
	v, err := url.ParseQuery(string(r.Body))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPushoverPostsFormToMessagesAPI(t *testing.T) {
	f := newFakeProvider(t, pushoverHosts, http.StatusOK, pushoverOK, "application/json")
	if err := deliver(t, f.env, "pushover", pushoverCfg(`,"device":"iphone,ipad","sound":"siren"`), backupMsg(t, "failed")); err != nil {
		t.Fatal(err)
	}
	r := f.last(t)
	if r.Method != http.MethodPost || r.Path != "/1/messages.json" || r.Query != "" {
		t.Fatalf("request = %s %s ?%s", r.Method, r.Path, r.Query)
	}
	v := pushoverForm(t, r)
	if v.Get("token") != pushoverAppToken || v.Get("user") != pushoverUserKey {
		t.Fatalf("credentials = %q %q", v.Get("token"), v.Get("user"))
	}
	if v.Get("priority") != "1" || v.Get("device") != "iphone,ipad" || v.Get("sound") != "siren" {
		t.Fatalf("form = %v", v)
	}
	if !strings.Contains(v.Get("title"), "Backup Failed") || !strings.Contains(v.Get("message"), "Failed Items: plex") || v.Get("timestamp") == "" {
		t.Fatalf("form = %v", v)
	}
	if v.Has("retry") || v.Has("expire") {
		t.Fatalf("retry/expire sent without emergency priority: %v", v)
	}
}

func TestPushoverSeverityMappingAndLimits(t *testing.T) {
	f := newFakeProvider(t, pushoverHosts, http.StatusOK, pushoverOK, "application/json")
	for status, want := range map[string]string{"completed": "-1", "partial": "0", "failed": "1"} {
		if err := deliver(t, f.env, "pushover", pushoverCfg(""), backupMsg(t, status)); err != nil {
			t.Fatal(err)
		}
		if got := pushoverForm(t, f.last(t)).Get("priority"); got != want {
			t.Errorf("%s priority = %s, want %s", status, got, want)
		}
	}
	long := TestMessage()
	long.Title = strings.Repeat("T", 400)
	long.Body = strings.Repeat("é", 3000)
	if err := deliver(t, f.env, "pushover", pushoverCfg(""), long); err != nil {
		t.Fatal(err)
	}
	v := pushoverForm(t, f.last(t))
	if n := len([]rune(v.Get("title"))); n > 250 {
		t.Errorf("title runes = %d", n)
	}
	if n := len([]rune(v.Get("message"))); n > 1024 {
		t.Errorf("message runes = %d", n)
	}
}

func TestPushoverEmergencyPriorityBounds(t *testing.T) {
	f := newFakeProvider(t, pushoverHosts, http.StatusOK, `{"status":1,"request":"647d2300-702c-4b38-8b2f-d56326ae460b","receipt":"rLqVuqTRh62UzxtmqiaLzQmVcPgiCy"}`, "application/json")
	cases := []struct {
		extra, retry, expire string
	}{
		{`,"priority":"2"`, "60", "3600"},
		{`,"priority":"2","retry":"30","expire":"10800"`, "30", "10800"},
		// Stored values outside Pushover's bounds fall back to the defaults
		// rather than failing provider validation.
		{`,"priority":"2","retry":"5","expire":"99999"`, "60", "3600"},
	}
	for _, c := range cases {
		if err := deliver(t, f.env, "pushover", pushoverCfg(c.extra), backupMsg(t, "completed")); err != nil {
			t.Fatal(err)
		}
		v := pushoverForm(t, f.last(t))
		if v.Get("priority") != "2" || v.Get("retry") != c.retry || v.Get("expire") != c.expire {
			t.Errorf("%s: form = %v", c.extra, v)
		}
	}
}

func TestPushoverErrorsAreReportedWithoutSecrets(t *testing.T) {
	f := newFakeProvider(t, pushoverHosts, http.StatusBadRequest,
		`{"user":"invalid","errors":["user identifier is not a valid user, group, or subscribed user key: `+pushoverUserKey+`"],"status":0,"request":"5042853c-402d-4a18-abcb-168734a801de"}`, "application/json")
	err := deliver(t, f.env, "pushover", pushoverCfg(""), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "not a valid user") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), pushoverUserKey) || strings.Contains(err.Error(), pushoverAppToken) {
		t.Fatalf("error leaks: %v", err)
	}
	// A 200 whose status is not 1 is still a failure.
	f.respond(http.StatusOK, `{"status":0,"errors":["application token is invalid"],"request":"x"}`)
	err = deliver(t, f.env, "pushover", pushoverCfg(""), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "application token is invalid") {
		t.Fatalf("status 0 err = %v", err)
	}
}

func TestPushoverUsesOnlyTheFixedHTTPSHost(t *testing.T) {
	f := newFakeProvider(t, map[string]string{"api.pushover.net": "10.0.0.5"}, http.StatusOK, pushoverOK, "application/json")
	// The SaaS tier reaches the canonical host name over https only.
	if err := deliver(t, f.env, "pushover", pushoverCfg(""), TestMessage()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(f.server.Dialled()[0], ":443") {
		t.Fatalf("dialled %v", f.server.Dialled())
	}
	var se *outbound.StatusError
	f.respond(http.StatusTooManyRequests, `{"status":0,"errors":["over quota"]}`)
	if err := deliver(t, f.env, "pushover", pushoverCfg(""), TestMessage()); !errors.As(err, &se) || se.Code != 429 {
		t.Fatalf("err = %v", err)
	}
}

func TestPushoverValidate(t *testing.T) {
	p, ok := LookupProvider("pushover")
	if !ok {
		t.Fatal("pushover is not registered")
	}
	good := Config{"token": pushoverAppToken, "user_key": pushoverUserKey}
	with := func(kv ...string) Config {
		c := Config{}
		for k, v := range good {
			c[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			c[kv[i]] = kv[i+1]
		}
		return c
	}
	for _, c := range []Config{
		good,
		with("priority", "-2", "device", "phone_1,tablet-2", "sound", "pushover"),
		with("priority", "2"),
		with("priority", "2", "retry", "30", "expire", "10800"),
		with("token", sealedValue, "user_key", sealedValue),
	} {
		if err := p.Validate(c); err != nil {
			t.Errorf("Validate(%v) = %v", c, err)
		}
	}
	for name, c := range map[string]Config{
		"no token":     with("token", ""),
		"no user":      with("user_key", ""),
		"short token":  with("token", "abc"),
		"bad user":     with("user_key", strings.Repeat("!", 30)),
		"priority 3":   with("priority", "3"),
		"priority -3":  with("priority", "-3"),
		"retry 29":     with("priority", "2", "retry", "29"),
		"expire 10801": with("priority", "2", "expire", "10801"),
		"expire 0":     with("priority", "2", "expire", "0"),
		"bad device":   with("device", "my phone"),
		"long device":  with("device", strings.Repeat("a", 26)),
		"bad sound":    with("sound", "siren!"),
	} {
		if err := p.Validate(c); err == nil {
			t.Errorf("%s: accepted %v", name, c)
		}
	}
	if got := p.DestinationFields(); got == nil || len(got) != 0 {
		t.Fatalf("DestinationFields = %#v", got)
	}
}

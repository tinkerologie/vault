package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/notify/smtptest"
)

const emailPassword = "smtp-api-fixture-pass-7781"

// newEmailFixture is a channel fixture whose outbound transport reaches the
// in-memory SMTP server.
func newEmailFixture(t *testing.T) (*channelFixture, *smtptest.Server) {
	t.Helper()
	f := &channelFixture{t: t, paths: make(chan string, 32)}
	f.db = newTestDB(t)
	f.db.SetCredentialKey([]byte("0123456789abcdef0123456789abcdef"))
	smtp := smtptest.New(t)
	h := NewNotificationHandler(f.db)
	h.SetEnv(notify.Env{Outbound: smtp.Options()})
	h.SetConfigChangeHook(func() { f.changes.Add(1) })
	r := chi.NewRouter()
	r.Get("/channels", h.List)
	r.Post("/channels", h.Create)
	r.Post("/channels/test", h.TestDraft)
	r.Get("/channels/{id}", h.Get)
	r.Put("/channels/{id}", h.Update)
	r.Post("/channels/{id}/test", h.TestSaved)
	f.router = r
	return f, smtp
}

func emailBody(fields string) string {
	return `{"name":"Mail","type":"email","events":["backup.failure"],"config":{` + fields + `}}`
}

const emailFields = `"host":"mail.example","port":"587","tls_mode":"starttls","username":"vault@example.com","password":"` + emailPassword + `","from":"vault@example.com","to":"ops@example.com"`

func TestEmailChannelMasksAndSealsThePassword(t *testing.T) {
	f, _ := newEmailFixture(t)
	chID := f.create(emailBody(emailFields))

	w, out := f.do(http.MethodGet, "/channels/"+id(chID), "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), emailPassword) {
		t.Fatalf("get = %d, leaks password: %v", w.Code, strings.Contains(w.Body.String(), emailPassword))
	}
	cfg, _ := json.Marshal(out["config"])
	if !strings.Contains(string(cfg), credentials.RedactionMarker) || !strings.Contains(string(cfg), `"host":"mail.example"`) {
		t.Fatalf("config = %s", cfg)
	}
	stored, err := f.db.GetNotificationChannel(chID)
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := f.db.QueryRow(`SELECT config FROM notification_channels WHERE id = ?`, chID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, emailPassword) || !strings.Contains(stored.Config, emailPassword) {
		t.Fatalf("password is not sealed at rest: %s", raw)
	}
}

func TestEmailChannelRetargetingIsRefused(t *testing.T) {
	f, smtp := newEmailFixture(t)
	chID := f.create(emailBody(emailFields))
	kept := strings.Replace(emailFields, emailPassword, credentials.RedactionMarker, 1)

	for name, fields := range map[string]string{
		"host": strings.Replace(kept, "mail.example", "mail.lan", 1),
		"port": strings.Replace(kept, `"587"`, `"2525"`, 1),
	} {
		if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), emailBody(fields)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "re-enter") {
			t.Errorf("PUT moving %s with a kept password = %d %s", name, w.Code, w.Body.String())
		}
		draft := `{"id":` + id(chID) + `,"type":"email","config":{` + fields + `}}`
		if w, _ := f.do(http.MethodPost, "/channels/test", draft); w.Code != http.StatusBadRequest {
			t.Errorf("draft test moving %s with a kept password = %d %s", name, w.Code, w.Body.String())
		}
	}
	if got := smtp.Dialled(); len(got) != 0 {
		t.Fatalf("a refused retarget reached a server: %v", got)
	}

	// The same server keeps the stored password, for a draft test and a save.
	draft := `{"id":` + id(chID) + `,"type":"email","config":{` + strings.Replace(kept, "ops@example.com", "noc@example.com", 1) + `}}`
	if w, _ := f.do(http.MethodPost, "/channels/test", draft); w.Code != http.StatusOK {
		t.Fatalf("draft test on the same server = %d %s", w.Code, w.Body.String())
	}
	if s := smtp.Last(); s.AuthPass != emailPassword || strings.Join(s.Rcpts, ",") != "noc@example.com" {
		t.Fatalf("draft test session = %+v", s)
	}
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), emailBody(strings.Replace(kept, "ops@example.com", "noc@example.com", 1))); w.Code != http.StatusOK {
		t.Fatalf("PUT on the same server = %d %s", w.Code, w.Body.String())
	}
	// A retyped password may go to a new server.
	moved := strings.Replace(emailFields, "mail.example", "mail.lan", 1)
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), emailBody(moved)); w.Code != http.StatusOK {
		t.Fatalf("PUT with a retyped password = %d %s", w.Code, w.Body.String())
	}
	if stored, _ := f.db.GetNotificationChannel(chID); !strings.Contains(stored.Config, emailPassword) || !strings.Contains(stored.Config, "mail.lan") {
		t.Fatalf("stored config = %s", stored.Config)
	}
}

func TestEmailChannelTestsAndWarnings(t *testing.T) {
	f, smtp := newEmailFixture(t)
	chID := f.create(emailBody(emailFields))
	if w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", ""); w.Code != http.StatusOK {
		t.Fatalf("saved test = %d %s", w.Code, w.Body.String())
	}
	if s := smtp.Last(); !s.StartTLS || s.AuthPass != emailPassword || !strings.Contains(s.Data, "multipart/alternative") {
		t.Fatalf("saved test session = %+v", s)
	}

	smtp.AuthFail = true
	w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", "")
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), emailPassword) {
		t.Fatalf("failed saved test = %d %s", w.Code, w.Body.String())
	}
	_, out := f.do(http.MethodGet, "/channels/"+id(chID), "")
	if msg, _ := out["last_error"].(string); msg == "" || strings.Contains(msg, emailPassword) {
		t.Fatalf("last_error = %q", msg)
	}

	relay := `"host":"mail.lan","port":"25","tls_mode":"none","from":"vault@example.com","to":"ops@example.com"`
	w, out = f.do(http.MethodPost, "/channels", `{"name":"Relay","type":"email","config":{`+relay+`}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create relay = %d %s", w.Code, w.Body.String())
	}
	if warnings, _ := out["warnings"].([]any); len(warnings) != 1 || warnings[0] != "plaintext_lan" {
		t.Fatalf("relay warnings = %v", out["warnings"])
	}

	for name, body := range map[string]string{
		"plaintext to a public host": `{"name":"X","type":"email","config":{"host":"198.51.100.7","tls_mode":"none","from":"vault@example.com","to":"ops@example.com"}}`,
		"password without TLS":       `{"name":"X","type":"email","config":{"host":"mail.lan","tls_mode":"none","username":"u","password":"p","from":"vault@example.com","to":"ops@example.com"}}`,
		"header injection in to":     `{"name":"X","type":"email","config":{"host":"mail.lan","from":"vault@example.com","to":"ops@example.com\r\nBcc: x@example.net"}}`,
	} {
		if w, _ := f.do(http.MethodPost, "/channels", body); w.Code != http.StatusBadRequest {
			t.Errorf("create %s = %d %s", name, w.Code, w.Body.String())
		}
	}
}

// Changing the encryption mode can change the port a blank-port channel
// connects to (587 → 465 → 25), so it counts as a new destination: the
// password must be entered again. A switch to None is refused either way,
// since None never carries a password.
func TestEmailChannelTLSModeChangeNeedsThePassword(t *testing.T) {
	f, smtp := newEmailFixture(t)
	blankPort := strings.Replace(emailFields, `"port":"587",`, "", 1)
	chID := f.create(emailBody(blankPort))
	kept := strings.Replace(blankPort, emailPassword, credentials.RedactionMarker, 1)

	for _, mode := range []string{"smtps", "none"} {
		fields := strings.Replace(kept, `"tls_mode":"starttls"`, `"tls_mode":"`+mode+`"`, 1)
		if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), emailBody(fields)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "re-enter") {
			t.Errorf("PUT tls_mode=%s with a kept password = %d %s", mode, w.Code, w.Body.String())
		}
		draft := `{"id":` + id(chID) + `,"type":"email","config":{` + fields + `}}`
		if w, _ := f.do(http.MethodPost, "/channels/test", draft); w.Code != http.StatusBadRequest {
			t.Errorf("draft test tls_mode=%s with a kept password = %d %s", mode, w.Code, w.Body.String())
		}
	}

	// None with the password retyped is still refused: it would travel unencrypted.
	none := strings.Replace(blankPort, `"tls_mode":"starttls"`, `"tls_mode":"none"`, 1)
	for _, path := range []string{"/channels/" + id(chID), "/channels/test"} {
		method, body := http.MethodPut, emailBody(none)
		if path == "/channels/test" {
			method, body = http.MethodPost, `{"id":`+id(chID)+`,"type":"email","config":{`+none+`}}`
		}
		if w, _ := f.do(method, path, body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "STARTTLS or SMTPS") {
			t.Errorf("%s %s to None with a password = %d %s", method, path, w.Code, w.Body.String())
		}
	}
	if got := smtp.Dialled(); len(got) != 0 {
		t.Fatalf("a refused change reached a server: %v", got)
	}

	// A retyped password may follow the new mode.
	smtps := strings.Replace(blankPort, `"tls_mode":"starttls"`, `"tls_mode":"smtps"`, 1)
	if w, _ := f.do(http.MethodPut, "/channels/"+id(chID), emailBody(smtps)); w.Code != http.StatusOK {
		t.Fatalf("PUT tls_mode=smtps with the password = %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.do(http.MethodPost, "/channels/"+id(chID)+"/test", ""); w.Code != http.StatusOK {
		t.Fatalf("saved SMTPS test = %d %s", w.Code, w.Body.String())
	}
	if got := smtp.Dialled(); len(got) != 1 || got[0] != "198.51.100.7:465" {
		t.Fatalf("dialled %v, want the SMTPS default port", got)
	}
	if s := smtp.Last(); !s.ImplicitTLS || s.AuthPass != emailPassword {
		t.Fatalf("SMTPS session = %+v", s)
	}
}

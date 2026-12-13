package notify

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/notify/smtptest"
	"github.com/tinkerologie/vault/internal/outbound"
)

const testSMTPPassword = "smtp-fixture-password-9431"

func emailConfig(t *testing.T, fields map[string]any) string {
	t.Helper()
	cfg := map[string]any{
		"host":     "mail.example",
		"port":     "587",
		"tls_mode": "starttls",
		"username": "vault@example.com",
		"password": testSMTPPassword,
		"from":     "Vault <vault@example.com>",
		"to":       "ops@example.com, oncall@example.org",
	}
	for k, v := range fields {
		if v == nil {
			delete(cfg, k)
			continue
		}
		cfg[k] = v
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// parts splits a received message into its text/plain and text/html bodies.
func emailParts(t *testing.T, data string) (*mail.Message, map[string]string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("read message: %v\n%s", err, data)
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("Content-Type = %q, want multipart/alternative", msg.Header.Get("Content-Type"))
	}
	out := map[string]string{}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		body, _ := io.ReadAll(p) // multipart decodes quoted-printable
		out[ct] = string(body)
	}
	return msg, out
}

func TestEmailDeliversMultipartOverStartTLS(t *testing.T) {
	f := smtptest.New(t)
	m, _ := BackupMessage(BackupOutcome{JobName: "Nightly <b>", Status: "failed", Failed: 2})
	if err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), m); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	s := f.Last()
	if !s.StartTLS || s.ImplicitTLS {
		t.Fatalf("session TLS = starttls %v implicit %v, want STARTTLS", s.StartTLS, s.ImplicitTLS)
	}
	if s.AuthUser != "vault@example.com" || s.AuthPass != testSMTPPassword {
		t.Fatalf("auth = %q/%q", s.AuthUser, s.AuthPass)
	}
	if s.MailFrom != "vault@example.com" {
		t.Fatalf("MAIL FROM = %q", s.MailFrom)
	}
	if strings.Join(s.Rcpts, ",") != "ops@example.com,oncall@example.org" {
		t.Fatalf("RCPT TO = %v", s.Rcpts)
	}
	if got := f.Dialled(); len(got) != 1 || got[0] != "198.51.100.7:587" {
		t.Fatalf("dialled %v, want the resolved public address on 587", got)
	}
	msg, parts := emailParts(t, s.Data)
	dec := new(mime.WordDecoder)
	subject, _ := dec.DecodeHeader(msg.Header.Get("Subject"))
	if subject != "[Vault] Backup job 'Nightly <b>' failed" {
		t.Fatalf("Subject = %q", subject)
	}
	if !strings.Contains(parts["text/plain"], "Backup Failed") || !strings.Contains(parts["text/plain"], "Duration:") {
		t.Fatalf("text part = %q", parts["text/plain"])
	}
	html := parts["text/html"]
	if !strings.Contains(html, "Nightly &lt;b&gt;") || strings.Contains(html, "Nightly <b>") {
		t.Fatalf("html part does not escape the Job name: %q", html)
	}
}

func TestEmailImplicitTLSAndPlainLANRelay(t *testing.T) {
	f := smtptest.New(t)
	cfg := emailConfig(t, map[string]any{"tls_mode": "smtps", "port": "465"})
	if err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", cfg, TestMessage()); err != nil {
		t.Fatalf("SMTPS Deliver: %v", err)
	}
	if s := f.Last(); !s.ImplicitTLS || s.AuthPass != testSMTPPassword {
		t.Fatalf("SMTPS session = %+v", s)
	}

	relay := emailConfig(t, map[string]any{"tls_mode": "none", "host": "mail.lan", "port": "25", "username": nil, "password": nil})
	if err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", relay, TestMessage()); err != nil {
		t.Fatalf("LAN relay Deliver: %v", err)
	}
	if s := f.Last(); s.StartTLS || s.ImplicitTLS || s.AuthMech != "" || len(s.Rcpts) != 2 {
		t.Fatalf("relay session = %+v", s)
	}
}

func TestEmailDialPolicy(t *testing.T) {
	f := smtptest.New(t)
	cases := []struct {
		name string
		cfg  map[string]any
		want error
	}{
		{"plaintext to a public host", map[string]any{"tls_mode": "none", "username": nil, "password": nil}, outbound.ErrPlaintextPublic},
		{"loopback", map[string]any{"host": "mail.loop"}, outbound.ErrBlockedAddress},
		{"cloud metadata", map[string]any{"host": "mail.meta", "tls_mode": "smtps", "port": "465"}, outbound.ErrBlockedAddress},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, tc.cfg), TestMessage())
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	if got := f.Dialled(); len(got) != 0 {
		t.Fatalf("refused destinations were dialled: %v", got)
	}
}

func TestEmailRefusesWithoutStartTLS(t *testing.T) {
	f := smtptest.New(t)
	f.NoStartTLS = true
	err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("err = %v, want a STARTTLS refusal", err)
	}
	if s := f.Last(); s.AuthPass != "" || s.Data != "" {
		t.Fatalf("credentials or mail sent without TLS: %+v", s)
	}
}

func TestEmailErrorsNeverLeakThePassword(t *testing.T) {
	f := smtptest.New(t)
	f.AuthFail = true
	err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if err == nil {
		t.Fatal("expected an authentication error")
	}
	if strings.Contains(err.Error(), testSMTPPassword) {
		t.Fatalf("error leaks the password: %v", err)
	}

	f.AuthFail, f.RcptFail = false, true
	err = Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if err == nil || strings.Contains(err.Error(), testSMTPPassword) {
		t.Fatalf("rcpt failure err = %v", err)
	}
}

func TestEmailSendRefusesPasswordWithoutEncryption(t *testing.T) {
	f := smtptest.New(t)
	cfg := emailConfig(t, map[string]any{"tls_mode": "none", "host": "mail.lan", "port": "25"})
	err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", cfg, TestMessage())
	if err == nil || !strings.Contains(err.Error(), "STARTTLS or SMTPS") {
		t.Fatalf("err = %v, want refusal to send a password unencrypted", err)
	}
	if got := f.Dialled(); len(got) != 0 {
		t.Fatalf("dialled %v", got)
	}
}

func TestEmailHeaderInjectionIsNeutralised(t *testing.T) {
	f := smtptest.New(t)
	m := TestMessage()
	m.Subject = "Hello\r\nBcc: victim@example.net\r\nX-Evil: 1"
	if err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), m); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	s := f.Last()
	msg, _ := emailParts(t, s.Data)
	if msg.Header.Get("Bcc") != "" || msg.Header.Get("X-Evil") != "" {
		t.Fatalf("injected headers reached the message: %v", msg.Header)
	}
	if strings.Join(s.Rcpts, ",") != "ops@example.com,oncall@example.org" {
		t.Fatalf("injected recipient reached the envelope: %v", s.Rcpts)
	}
}

func TestEmailValidate(t *testing.T) {
	p, ok := LookupProvider("email")
	if !ok {
		t.Fatal("email provider is not registered")
	}
	many := make([]string, 0, maxEmailRecipients+1)
	for i := range maxEmailRecipients + 1 {
		many = append(many, "r"+string(rune('a'+i%26))+strings.Repeat("x", i/26)+"@example.com")
	}
	sealed := "vault-sealed:v1:" + strings.Repeat("A", 40)
	cases := []struct {
		name string
		cfg  map[string]any
		want string // "" means valid
	}{
		{"valid", nil, ""},
		{"no credentials", map[string]any{"username": nil, "password": nil}, ""},
		{"default port", map[string]any{"port": nil}, ""},
		{"numeric port", map[string]any{"port": 2525}, ""},
		{"sealed password while locked", map[string]any{"password": sealed}, ""},
		{"lan relay", map[string]any{"tls_mode": "none", "host": "192.168.1.5", "username": nil, "password": nil}, ""},
		{"default tls mode", map[string]any{"tls_mode": nil}, ""},
		{"smtps default port", map[string]any{"tls_mode": "smtps", "port": nil}, ""},
		{"relay default port", map[string]any{"tls_mode": "none", "host": "mail.lan", "port": nil, "username": nil, "password": nil}, ""},
		{"boolean port", map[string]any{"port": true}, "port must be"},
		{"long host", map[string]any{"host": strings.Repeat("a.", 127) + "com"}, "host must be"},
		{"hyphen label", map[string]any{"host": "-mail.example"}, "host must be"},
		{"empty label", map[string]any{"host": "mail..example"}, "host must be"},
		{"control in username", map[string]any{"username": "a\nb"}, "username is not valid"},
		{"missing host", map[string]any{"host": nil}, "host is required"},
		{"host with scheme", map[string]any{"host": "smtp://mail.example"}, "host must be"},
		{"host with port", map[string]any{"host": "mail.example:25"}, "host must be"},
		{"loopback literal", map[string]any{"host": "127.0.0.1"}, "loopback"},
		{"public literal plaintext", map[string]any{"host": "198.51.100.7", "tls_mode": "none", "username": nil, "password": nil}, "private LAN"},
		{"bad port", map[string]any{"port": "70000"}, "port must be"},
		{"text port", map[string]any{"port": "smtp"}, "port must be"},
		{"bad tls mode", map[string]any{"tls_mode": "ssl"}, "tls_mode must be"},
		{"password without tls", map[string]any{"tls_mode": "none", "host": "mail.lan"}, "STARTTLS or SMTPS"},
		{"password without username", map[string]any{"username": nil}, "username"},
		{"username without password", map[string]any{"password": nil}, "password"},
		{"missing from", map[string]any{"from": nil}, "from is required"},
		{"bad from", map[string]any{"from": "not an address"}, "from must be"},
		{"two from", map[string]any{"from": "a@example.com, b@example.com"}, "from must be"},
		{"missing to", map[string]any{"to": nil}, "to is required"},
		{"bad to", map[string]any{"to": "ops@example.com, nope"}, "to must be"},
		{"crlf in to", map[string]any{"to": "ops@example.com\r\nBcc: x@example.net"}, "to must be"},
		{"crlf in from", map[string]any{"from": "vault@example.com\nBcc: x@example.net"}, "from must be"},
		{"too many to", map[string]any{"to": strings.Join(many, ",")}, "at most"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig(emailConfig(t, tc.cfg))
			if err != nil {
				t.Fatal(err)
			}
			err = p.Validate(cfg)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Validate: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("Validate err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestEmailDestinationAndWarnings(t *testing.T) {
	p, _ := LookupProvider("email")
	if got := strings.Join(p.DestinationFields(), ","); got != "host,port,tls_mode" {
		t.Fatalf("DestinationFields = %q", got)
	}
	plain, _ := ParseConfig(emailConfig(t, map[string]any{"tls_mode": "none"}))
	if got := Warnings("email", plain); len(got) != 1 || got[0] != "plaintext_lan" {
		t.Fatalf("Warnings(none) = %v", got)
	}
	secure, _ := ParseConfig(emailConfig(t, nil))
	if got := Warnings("email", secure); len(got) != 0 {
		t.Fatalf("Warnings(starttls) = %v", got)
	}
	if p.Label() != "Email (SMTP)" {
		t.Fatalf("Label = %q", p.Label())
	}
}

func TestEmailUnresponsiveServerIsBounded(t *testing.T) {
	f := smtptest.New(t)
	f.Silent = true
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := Deliver(ctx, Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("delivery ignored its deadline for %v", elapsed)
	}
}

func TestEmailImplicitTLSVerifiesTheCertificate(t *testing.T) {
	f := smtptest.New(t)
	env := Env{Outbound: f.Options()}
	env.Outbound.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12} // system roots: the fake's CA is unknown
	cfg := emailConfig(t, map[string]any{"tls_mode": "smtps", "port": "465"})
	// net.Pipe has no buffer, so the client's alert and the server's flight
	// can block each other; the short deadline ends that, as TCP would.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := Deliver(ctx, env, "email", cfg, TestMessage())
	if err == nil || !strings.Contains(err.Error(), "TLS handshake") {
		t.Fatalf("err = %v, want a TLS handshake failure", err)
	}
	if strings.Contains(err.Error(), testSMTPPassword) {
		t.Fatalf("error leaks the password: %v", err)
	}
}

func TestEmailSubjectFallsBackToTitle(t *testing.T) {
	m := Message{Title: "Line one\nLine two\t" + strings.Repeat("x", 300)}
	got := emailSubject(m)
	if strings.ContainsAny(got, "\r\n\t") || !strings.HasPrefix(got, "[Vault] Line one Line two x") {
		t.Fatalf("emailSubject = %q", got)
	}
	if n := len([]rune(got)); n > maxEmailSubject {
		t.Fatalf("subject has %d runes, want at most %d", n, maxEmailSubject)
	}
}

func TestDeadlineConnClampsDeadlines(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	limit := time.Now().Add(50 * time.Millisecond)
	c := &deadlineConn{Conn: a, limit: limit}
	if got := c.clamp(time.Time{}); !got.Equal(limit) {
		t.Fatalf("clamp(zero) = %v, want the limit", got)
	}
	if got := c.clamp(limit.Add(time.Hour)); !got.Equal(limit) {
		t.Fatalf("clamp(later) = %v, want the limit", got)
	}
	earlier := limit.Add(-time.Millisecond)
	if got := c.clamp(earlier); !got.Equal(earlier) {
		t.Fatalf("clamp(earlier) = %v", got)
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	if _, err := c.Read(buf); err == nil {
		t.Fatal("a cleared deadline outlived the delivery limit")
	}
	unbounded := &deadlineConn{Conn: a}
	if got := unbounded.clamp(earlier); !got.Equal(earlier) {
		t.Fatalf("no limit changed the deadline to %v", got)
	}
}

func TestEmailAuthMechanisms(t *testing.T) {
	f := smtptest.New(t)
	f.LoginOnly = true
	if err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage()); err != nil {
		t.Fatalf("LOGIN-only server: %v", err)
	}
	if s := f.Last(); s.AuthMech != "LOGIN" || s.AuthUser != "vault@example.com" || s.AuthPass != testSMTPPassword {
		t.Fatalf("LOGIN session = %+v", s)
	}

	f.LoginOnly, f.NoAuth = false, true
	err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if err == nil || !strings.Contains(err.Error(), "AUTH") {
		t.Fatalf("server without AUTH: err = %v", err)
	}
	if s := f.Last(); s.Data != "" {
		t.Fatal("mail was sent although the server could not authenticate")
	}
}

func TestEmailHugeReplyIsBoundedAndTruncated(t *testing.T) {
	f := smtptest.New(t)
	f.HugeGreeting = true
	err := Deliver(context.Background(), Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if !errors.Is(err, ErrSMTPReplyTooLarge) {
		t.Fatalf("err = %v, want ErrSMTPReplyTooLarge", err)
	}
	if n := len(err.Error()); n > maxEmailErrorBytes+64 {
		t.Fatalf("error text is %d bytes, want it short", n)
	}
}

func TestEmailErrorTextIsTruncated(t *testing.T) {
	long := errors.New(strings.Repeat("x", 10_000))
	got := truncateError(long)
	if len(got.Error()) > maxEmailErrorBytes {
		t.Fatalf("truncated error is %d bytes", len(got.Error()))
	}
	if !errors.Is(got, long) {
		t.Fatal("truncation lost the error chain")
	}
	short := errors.New("short")
	if truncateError(short) != short || truncateError(nil) != nil {
		t.Fatal("short errors must pass through unchanged")
	}
}

func TestEmailStopsPromptlyWhenCancelled(t *testing.T) {
	f := smtptest.New(t)
	f.Silent = true
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	err := Deliver(ctx, Env{Outbound: f.Options()}, "email", emailConfig(t, nil), TestMessage())
	if err == nil {
		t.Fatal("expected the cancelled delivery to fail")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancelled delivery kept running for %v", elapsed)
	}
}

func TestEmailCertificateVerification(t *testing.T) {
	cases := []struct {
		name      string
		mode      map[string]any
		untrusted bool
	}{
		{"STARTTLS untrusted CA", nil, true},
		{"STARTTLS wrong host name", nil, false},
		{"SMTPS untrusted CA", map[string]any{"tls_mode": "smtps", "port": "465"}, true},
		{"SMTPS wrong host name", map[string]any{"tls_mode": "smtps", "port": "465"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := smtptest.New(t)
			f.UntrustedCert, f.WrongNameCert = tc.untrusted, !tc.untrusted
			// net.Pipe has no buffer, so the client's alert and the server's
			// flight can block each other; the deadline ends that, as TCP would.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := Deliver(ctx, Env{Outbound: f.Options()}, "email", emailConfig(t, tc.mode), TestMessage())
			if err == nil || !strings.Contains(err.Error(), "certificate") {
				t.Fatalf("err = %v, want a certificate verification failure", err)
			}
			if strings.Contains(err.Error(), testSMTPPassword) {
				t.Fatalf("error leaks the password: %v", err)
			}
			if s := f.Last(); s.AuthPass != "" || s.Data != "" {
				t.Fatalf("credentials or mail sent after a failed verification: %+v", s)
			}
		})
	}
}

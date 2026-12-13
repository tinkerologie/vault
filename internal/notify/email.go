package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/mail"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	gomail "github.com/wneessen/go-mail"

	"github.com/tinkerologie/vault/internal/outbound"
)

// SMTPTimeout bounds one email delivery, connection to the server's final
// reply. Mail servers greet and accept data more slowly than webhooks, so
// it is longer than outbound.DefaultTimeout.
const SMTPTimeout = 15 * time.Second

// maxEmailRecipients caps the "to" list. A household alert has a few readers;
// a long list is a mistake or an attempt to use Vault as a mail cannon.
const maxEmailRecipients = 10

// maxEmailField caps the length of the from and to settings.
const maxEmailField = 2048

// maxEmailSubject caps the subject in runes.
const maxEmailSubject = 200

// maxSMTPReadBytes is the most one delivery reads from the server: the TLS
// handshake (a certificate chain is a few KB) plus a handful of short
// replies. Like the 4 KB HTTP response cap (ADR 0015), it stops a hostile or
// broken server from feeding the daemon an endless reply.
const maxSMTPReadBytes = 64 << 10

// maxEmailErrorBytes caps the error text a delivery returns, which is stored
// as the channel's last_error, logged and shown by the test endpoint.
const maxEmailErrorBytes = 512

// ErrSMTPReplyTooLarge reports a server that sent more than a delivery reads.
var ErrSMTPReplyTooLarge = errors.New("mail server sent more data than Vault reads from it")

// TLS modes for the tls_mode setting.
const (
	emailTLSStartTLS = "starttls" // explicit TLS on the submission port (RFC 3207), required
	emailTLSImplicit = "smtps"    // TLS from the first byte (RFC 8314)
	emailTLSNone     = "none"     // no encryption; private LAN relays only
)

type emailProvider struct{}

func init() { mustRegisterProvider(emailProvider{}) }

func (emailProvider) Type() string  { return "email" }
func (emailProvider) Label() string { return "Email (SMTP)" }

// The host and port decide who receives the stored password. The TLS mode
// counts too: a blank port follows the mode (587, 465 or 25), so changing it
// moves the password to another port, and None would drop encryption.
func (emailProvider) DestinationFields() []string { return []string{"host", "port", "tls_mode"} }

// Warnings reports an unencrypted LAN relay, which DestinationFields alone
// cannot show because the host is not a URL.
func (emailProvider) Warnings(cfg Config) []string {
	if emailTLSMode(cfg) == emailTLSNone {
		return []string{"plaintext_lan"}
	}
	return nil
}

// emailSettings is a config checked enough to send.
type emailSettings struct {
	host     string
	port     int
	mode     string
	username string
	password string
	from     *mail.Address
	to       []*mail.Address
}

func emailTLSMode(cfg Config) string {
	if mode := strings.ToLower(cfg.String("tls_mode")); mode != "" {
		return mode
	}
	return emailTLSStartTLS
}

// parseEmail checks everything delivery cannot do without. Validate adds the
// checks that only make sense before saving.
func parseEmail(cfg Config) (emailSettings, error) {
	s := emailSettings{
		host:     strings.TrimSuffix(strings.ToLower(cfg.String("host")), "."),
		mode:     emailTLSMode(cfg),
		username: cfg.String("username"),
		password: cfg.String("password"),
	}
	if err := checkEmailHost(s.host); err != nil {
		return s, err
	}
	switch s.mode {
	case emailTLSStartTLS, emailTLSImplicit, emailTLSNone:
	default:
		return s, errors.New("tls_mode must be starttls, smtps or none")
	}
	port, err := emailPort(cfg, s.mode)
	if err != nil {
		return s, err
	}
	s.port = port
	// A password is never sent where anyone on the wire could read it.
	if s.mode == emailTLSNone && s.password != "" {
		return s, errors.New("a password can only be sent over STARTTLS or SMTPS; remove it or choose an encrypted TLS mode")
	}
	if s.from, err = parseFrom(cfg.String("from")); err != nil {
		return s, err
	}
	if s.to, err = parseRecipients(cfg.String("to")); err != nil {
		return s, err
	}
	return s, nil
}

func checkEmailHost(host string) error {
	if host == "" {
		return errors.New("host is required")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if outbound.Classify(ip) == outbound.AddrBlocked {
			return outbound.ErrBlockedAddress
		}
		return nil
	}
	if len(host) > 253 {
		return errors.New("host must be a host name or IP address")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("host must be a host name or IP address, without a scheme or port")
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
				return errors.New("host must be a host name or IP address, without a scheme or port")
			}
		}
	}
	return nil
}

// emailPort reads the port, which the API may send as a string or a number.
// Without one, the mode's standard port is used.
func emailPort(cfg Config, mode string) (int, error) {
	var raw string
	switch v := cfg["port"].(type) {
	case nil:
	case string:
		raw = strings.TrimSpace(v)
	case float64:
		raw = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return 0, errors.New("port must be a number from 1 to 65535")
	}
	if raw == "" {
		switch mode {
		case emailTLSImplicit:
			return 465, nil
		case emailTLSNone:
			return 25, nil
		default:
			return 587, nil
		}
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New("port must be a number from 1 to 65535")
	}
	return port, nil
}

// hasControl reports characters that could end a header line or smuggle
// another header in, which net/mail would otherwise tolerate in some forms.
func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func parseFrom(raw string) (*mail.Address, error) {
	if raw == "" {
		return nil, errors.New("from is required")
	}
	if len(raw) > maxEmailField || hasControl(raw) {
		return nil, errors.New("from must be one email address, such as vault@example.com")
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil {
		return nil, errors.New("from must be one email address, such as vault@example.com")
	}
	return addr, nil
}

func parseRecipients(raw string) ([]*mail.Address, error) {
	if raw == "" {
		return nil, errors.New("to is required")
	}
	if len(raw) > maxEmailField || hasControl(raw) {
		return nil, errors.New("to must be a comma-separated list of email addresses")
	}
	list, err := mail.ParseAddressList(raw)
	if err != nil || len(list) == 0 {
		return nil, errors.New("to must be a comma-separated list of email addresses")
	}
	if len(list) > maxEmailRecipients {
		return nil, fmt.Errorf("to may list at most %d addresses", maxEmailRecipients)
	}
	return list, nil
}

func (emailProvider) Validate(cfg Config) error {
	// A sealed (Credentials Locked) password still counts as present.
	saved := cfg
	if cfg.Sealed("password") {
		saved = Config{}
		for k, v := range cfg {
			saved[k] = v
		}
		saved["password"] = "locked"
	}
	s, err := parseEmail(saved)
	if err != nil {
		return err
	}
	if ip, perr := netip.ParseAddr(s.host); perr == nil && s.mode == emailTLSNone && outbound.Classify(ip) == outbound.AddrPublic {
		return outbound.ErrPlaintextPublic
	}
	switch {
	case s.password != "" && s.username == "":
		return errors.New("username is required with a password")
	case s.username != "" && s.password == "":
		return errors.New("password is required with a username")
	case len(s.username) > 320 || hasControl(s.username):
		return errors.New("username is not valid")
	}
	return nil
}

// Send delivers m. Its error is redacted and truncated here, before
// truncation could cut a secret short of what SafeError would match.
func (emailProvider) Send(ctx context.Context, env Env, cfg Config, m Message) error {
	s, err := parseEmail(cfg)
	if err != nil {
		return err
	}
	return truncateError(outbound.Redact(sendEmail(ctx, env, s, m), s.password))
}

func sendEmail(ctx context.Context, env Env, s emailSettings, m Message) error {
	ctx, cancel := context.WithTimeout(ctx, SMTPTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()

	opts := env.Outbound
	if opts.Timeout <= 0 {
		opts.Timeout = SMTPTimeout
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.TLSConfig != nil {
		tlsConfig = opts.TLSConfig.Clone()
	}
	tlsConfig.ServerName = s.host

	// Every address the host resolves to is checked when it is dialled. Only
	// the none mode may connect unencrypted, and only to private LAN hosts:
	// STARTTLS is mandatory, so nothing but the greeting precedes encryption.
	dial := outbound.NewEndpoint(opts).DialContext(s.mode == emailTLSNone)
	var stops []func() bool
	defer func() {
		for _, stop := range stops {
			stop()
		}
	}()
	dialFn := func(dialCtx context.Context, network, address string) (net.Conn, error) {
		raw, err := dial(dialCtx, network, address)
		if err != nil {
			return nil, err
		}
		// go-mail uses its context only to dial; after that it relies on
		// deadlines. Closing the connection when the delivery's context ends
		// makes shutdown and abandoned tests stop at once.
		stops = append(stops, context.AfterFunc(ctx, func() { _ = raw.Close() }))
		// go-mail resets deadlines per command; clamp them to the delivery's,
		// and bound what the server can make Vault read.
		var conn net.Conn = &deadlineConn{Conn: raw, limit: deadline, budget: maxSMTPReadBytes}
		if s.mode != emailTLSImplicit {
			return conn, nil
		}
		tc := tls.Client(conn, tlsConfig)
		if err := tc.HandshakeContext(dialCtx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("TLS handshake: %w", err)
		}
		return tc, nil
	}

	clientOpts := []gomail.Option{
		gomail.WithPort(s.port),
		gomail.WithTimeout(SMTPTimeout),
		gomail.WithDialContextFunc(dialFn),
		gomail.WithTLSConfig(tlsConfig),
	}
	switch s.mode {
	case emailTLSImplicit:
		// The dialer has already wrapped the connection in TLS.
		clientOpts = append(clientOpts, gomail.WithSSL())
	case emailTLSNone:
		clientOpts = append(clientOpts, gomail.WithTLSPolicy(gomail.NoTLS))
	default:
		clientOpts = append(clientOpts, gomail.WithTLSPolicy(gomail.TLSMandatory))
	}
	if s.username != "" {
		// PLAIN and LOGIN refuse to run without TLS, so a password is never
		// sent in the clear even if a server advertises them.
		clientOpts = append(clientOpts,
			gomail.WithUsername(s.username), gomail.WithPassword(s.password),
			gomail.WithOpportunisticSMTPAuth(gomail.SMTPAuthSCRAMSHA256, gomail.SMTPAuthSCRAMSHA1,
				gomail.SMTPAuthPlain, gomail.SMTPAuthLogin, gomail.SMTPAuthCramMD5))
	} else {
		clientOpts = append(clientOpts, gomail.WithSMTPAuth(gomail.SMTPAuthNoAuth))
	}
	client, err := gomail.NewClient(s.host, clientOpts...)
	if err != nil {
		return fmt.Errorf("email: %w", err)
	}

	msg, err := emailMessage(s, m)
	if err != nil {
		return err
	}
	smtpClient, err := client.DialToSMTPClientWithContext(ctx)
	if err != nil {
		return fmt.Errorf("email: connect: %w", err)
	}
	sendErr := client.SendWithSMTPClient(smtpClient, msg)
	// Once the server has accepted the message, a failed QUIT (a server that
	// hangs up without a TLS close) does not undo the delivery.
	_ = client.CloseWithSMTPClient(smtpClient)
	if sendErr != nil {
		return fmt.Errorf("email: send: %w", sendErr)
	}
	return nil
}

// deadlineConn keeps every deadline go-mail sets within the delivery's and
// stops reading once budget bytes have arrived (0 means no budget).
type deadlineConn struct {
	net.Conn
	limit  time.Time
	budget int64
	read   int64
}

func (c *deadlineConn) Read(p []byte) (int, error) {
	if c.budget > 0 {
		left := c.budget - c.read
		if left <= 0 {
			return 0, ErrSMTPReplyTooLarge
		}
		if int64(len(p)) > left {
			p = p[:left]
		}
	}
	n, err := c.Conn.Read(p)
	c.read += int64(n)
	return n, err
}

// truncateError caps an error's text at maxEmailErrorBytes, on a character
// boundary, keeping the error chain for errors.Is.
func truncateError(err error) error {
	if err == nil || len(err.Error()) <= maxEmailErrorBytes {
		return err
	}
	msg := err.Error()
	cut := maxEmailErrorBytes - len("…")
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return &truncatedError{msg: msg[:cut] + "…", err: err}
}

type truncatedError struct {
	msg string
	err error
}

func (e *truncatedError) Error() string { return e.msg }
func (e *truncatedError) Unwrap() error { return e.err }

func (c *deadlineConn) clamp(t time.Time) time.Time {
	if !c.limit.IsZero() && (t.IsZero() || t.After(c.limit)) {
		return c.limit
	}
	return t
}

func (c *deadlineConn) SetDeadline(t time.Time) error { return c.Conn.SetDeadline(c.clamp(t)) }
func (c *deadlineConn) SetReadDeadline(t time.Time) error {
	return c.Conn.SetReadDeadline(c.clamp(t))
}

func (c *deadlineConn) SetWriteDeadline(t time.Time) error {
	return c.Conn.SetWriteDeadline(c.clamp(t))
}

// emailSubject is a single header-safe line: control characters (CR, LF,
// tabs) become spaces, so a Job or item name can never start a new header.
func emailSubject(m Message) string {
	subject := m.Subject
	if subject == "" {
		subject = m.Title
	}
	subject = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, subject)), " ")
	return truncate("[Vault] "+subject, maxEmailSubject)
}

func emailMessage(s emailSettings, m Message) (*gomail.Msg, error) {
	msg := gomail.NewMsg(gomail.WithNoDefaultUserAgent())
	if err := msg.From(s.from.String()); err != nil {
		return nil, errors.New("from is not a valid email address")
	}
	to := make([]string, 0, len(s.to))
	for _, a := range s.to {
		to = append(to, a.String())
	}
	if err := msg.To(to...); err != nil {
		return nil, errors.New("to is not a valid list of email addresses")
	}
	msg.Subject(emailSubject(m))
	when := m.Time
	if when.IsZero() {
		when = time.Now()
	}
	msg.SetDateWithValue(when)
	msg.SetMessageID()
	html, err := emailHTML(m, when)
	if err != nil {
		return nil, err
	}
	msg.SetBodyString(gomail.TypeTextPlain, emailText(m, when))
	msg.AddAlternativeString(gomail.TypeTextHTML, html)
	return msg, nil
}

func emailText(m Message, when time.Time) string {
	var b strings.Builder
	b.WriteString(m.Title + "\n\n")
	if m.Subject != "" {
		b.WriteString(m.Subject + "\n")
	}
	if m.Body != "" && m.Body != m.Subject {
		b.WriteString(m.Body + "\n")
	}
	if len(m.Fields) > 0 {
		b.WriteString("\n")
		for _, f := range m.Fields {
			b.WriteString(f.Name + ": " + f.Value + "\n")
		}
	}
	b.WriteString("\nSent by Vault Backup Manager at " + when.UTC().Format(time.RFC1123) + "\n")
	return b.String()
}

// emailTemplate escapes every value: Job, item and Anomaly text is shown as
// text, never markup.
var emailTemplate = template.Must(template.New("email").Parse(`<!DOCTYPE html>
<html><body style="font-family:sans-serif;color:#1f2933">
<h2 style="margin:0 0 8px">{{.Title}}</h2>
{{if .Subject}}<p style="margin:0 0 8px">{{.Subject}}</p>{{end}}
{{if .Body}}<p style="margin:0 0 12px">{{.Body}}</p>{{end}}
{{if .Fields}}<table cellpadding="4" style="border-collapse:collapse">
{{range .Fields}}<tr><th align="left" style="padding-right:12px">{{.Name}}</th><td>{{.Value}}</td></tr>
{{end}}</table>{{end}}
<p style="margin-top:16px;font-size:12px;color:#6b7280">Sent by Vault Backup Manager at {{.When}}</p>
</body></html>
`))

func emailHTML(m Message, when time.Time) (string, error) {
	body := m.Body
	if body == m.Subject {
		body = ""
	}
	var b bytes.Buffer
	err := emailTemplate.Execute(&b, struct {
		Title, Subject, Body, When string
		Fields                     []Field
	}{m.Title, m.Subject, body, when.UTC().Format(time.RFC1123), m.Fields})
	if err != nil {
		return "", fmt.Errorf("render email: %w", err)
	}
	return b.String(), nil
}

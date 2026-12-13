// Package smtptest is an in-memory SMTP server for tests of the Email
// Notification Channel. It speaks RFC 5321 replies, RFC 3207 STARTTLS, RFC
// 8314 implicit TLS (port 465) and RFC 4954 AUTH PLAIN/LOGIN, and is reached
// through the real outbound address policy: a static resolver maps test host
// names to realistic addresses (public, private LAN or blocked), the policy
// checks them exactly as in production, then the injected dialer hands the
// client one end of a net.Pipe served by the fake.
package smtptest

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

// Server is the fake. Host names: mail.example (public 198.51.100.7),
// mail.lan (private 192.168.1.25), mail.loop (127.0.0.1) and mail.meta
// (169.254.169.254).
type Server struct {
	t         testing.TB
	cert      tls.Certificate
	untrusted tls.Certificate // valid names, but from a CA the client doesn't trust
	wrongName tls.Certificate // trusted CA, but issued for other.example only
	roots     *x509.CertPool
	resolver  outboundtest.StaticResolver

	// Behaviour switches, set before sending.
	NoStartTLS bool
	NoAuth     bool
	LoginOnly  bool // advertise only AUTH LOGIN, as Microsoft 365 does
	AuthFail   bool
	RcptFail   bool
	Silent     bool // accept the connection but never greet
	// HugeGreeting sends a 1 MiB greeting line, as a hostile server might.
	HugeGreeting bool
	// UntrustedCert presents a certificate from an unknown CA.
	UntrustedCert bool
	// WrongNameCert presents a trusted certificate that doesn't cover the
	// dialled host name.
	WrongNameCert bool

	mu       sync.Mutex
	dialled  []string
	sessions []*Session
}

// Session is what one connection carried.
type Session struct {
	ImplicitTLS bool
	StartTLS    bool
	AuthUser    string
	AuthPass    string
	AuthMech    string
	MailFrom    string
	Rcpts       []string
	// Data is the message as sent after DATA, without dot-stuffing.
	Data string
}

// New returns a fake whose TLS certificate is valid for every test host.
func New(t testing.TB) *Server {
	t.Helper()
	f := &Server{t: t, resolver: outboundtest.StaticResolver{
		"mail.lan":     {netip.MustParseAddr("192.168.1.25")},
		"mail.example": {netip.MustParseAddr("198.51.100.7")},
		"mail.loop":    {netip.MustParseAddr("127.0.0.1")},
		"mail.meta":    {netip.MustParseAddr("169.254.169.254")},
	}}
	names := []string{"mail.lan", "mail.example", "mail.loop", "mail.meta"}
	f.cert, f.roots = smtpCertificate(t, names)
	f.untrusted, _ = smtpCertificate(t, names)
	f.wrongName, _ = smtpCertificate(t, []string{"other.example"})
	f.roots.AddCert(f.wrongName.Leaf)
	return f
}

// Options returns outbound transport options that resolve through the
// fake's host table and dial the fake. Port 465 speaks implicit TLS.
func (f *Server) Options() outbound.Options {
	return outbound.Options{
		Resolver:  f.resolver,
		Dial:      f.dial,
		TLSConfig: &tls.Config{RootCAs: f.roots, MinVersion: tls.VersionTLS12},
	}
}

func (f *Server) dial(_ context.Context, _, address string) (net.Conn, error) {
	f.mu.Lock()
	f.dialled = append(f.dialled, address)
	f.mu.Unlock()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	client, server := net.Pipe()
	sess := &Session{}
	f.mu.Lock()
	f.sessions = append(f.sessions, sess)
	f.mu.Unlock()
	go f.serve(newQueuedConn(server), sess, port == "465")
	return client, nil
}

// Dialled returns every address the transport connected to, in order.
func (f *Server) Dialled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dialled...)
}

// Last returns a copy of the most recent session.
func (f *Server) Last() *Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) == 0 {
		f.t.Fatal("no SMTP session was opened")
	}
	s := *f.sessions[len(f.sessions)-1]
	return &s
}

func (f *Server) serve(conn net.Conn, sess *Session, implicitTLS bool) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if implicitTLS {
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{f.serverCert()}, MinVersion: tls.VersionTLS12})
		if err := tc.Handshake(); err != nil {
			return
		}
		conn = tc
		f.update(func() { sess.ImplicitTLS = true })
	}
	if f.Silent {
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	reply := func(lines ...string) {
		for _, l := range lines {
			_, _ = w.WriteString(l + "\r\n")
		}
		_ = w.Flush()
	}
	if f.HugeGreeting {
		_, _ = w.WriteString("220 " + strings.Repeat("A", 1<<20) + "\r\n")
		_ = w.Flush()
		return
	}
	reply("220 mail.example ESMTP fake")
	encrypted := implicitTLS
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch verb {
		case "EHLO", "HELO":
			lines := []string{"250-mail.example greets you"}
			if !encrypted && !f.NoStartTLS {
				lines = append(lines, "250-STARTTLS")
			}
			switch {
			case f.NoAuth:
			case f.LoginOnly:
				lines = append(lines, "250-AUTH LOGIN XOAUTH2")
			default:
				lines = append(lines, "250-AUTH PLAIN LOGIN")
			}
			lines = append(lines, "250 8BITMIME")
			reply(lines...)
		case "STARTTLS":
			reply("220 2.0.0 Ready to start TLS")
			tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{f.serverCert()}, MinVersion: tls.VersionTLS12})
			if err := tc.Handshake(); err != nil {
				return
			}
			conn, encrypted = tc, true
			r, w = bufio.NewReader(conn), bufio.NewWriter(conn)
			f.update(func() { sess.StartTLS = true })
		case "AUTH":
			fields := strings.Fields(line)
			mech := strings.ToUpper(fields[1])
			var user, pass string
			switch mech {
			case "PLAIN":
				resp := ""
				if len(fields) > 2 {
					resp = fields[2]
				} else {
					reply("334 ")
					resp, _ = r.ReadString('\n')
				}
				raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(resp))
				parts := strings.Split(string(raw), "\x00")
				if len(parts) == 3 {
					user, pass = parts[1], parts[2]
				}
			case "LOGIN":
				reply("334 VXNlcm5hbWU6")
				u, _ := r.ReadString('\n')
				reply("334 UGFzc3dvcmQ6")
				p, _ := r.ReadString('\n')
				ub, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(u))
				pb, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(p))
				user, pass = string(ub), string(pb)
			}
			f.update(func() { sess.AuthMech, sess.AuthUser, sess.AuthPass = mech, user, pass })
			if f.AuthFail {
				reply("535 5.7.8 Authentication credentials invalid")
				continue
			}
			reply("235 2.7.0 Authentication successful")
		case "MAIL":
			f.update(func() { sess.MailFrom = smtpPath(line) })
			reply("250 2.1.0 OK")
		case "RCPT":
			if f.RcptFail {
				reply("550 5.1.1 No such user")
				continue
			}
			f.update(func() { sess.Rcpts = append(sess.Rcpts, smtpPath(line)) })
			reply("250 2.1.5 OK")
		case "DATA":
			reply("354 End data with <CR><LF>.<CR><LF>")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			f.update(func() { sess.Data = b.String() })
			reply("250 2.0.0 OK queued")
		case "RSET", "NOOP":
			reply("250 2.0.0 OK")
		case "QUIT":
			reply("221 2.0.0 Bye")
			return
		default:
			reply("502 5.5.2 Command not recognized")
		}
	}
}

func (f *Server) serverCert() tls.Certificate {
	switch {
	case f.UntrustedCert:
		return f.untrusted
	case f.WrongNameCert:
		return f.wrongName
	}
	return f.cert
}

func (f *Server) update(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// smtpPath extracts the address from "MAIL FROM:<a@b> SIZE=1".
func smtpPath(line string) string {
	start, end := strings.Index(line, "<"), strings.Index(line, ">")
	if start < 0 || end < start {
		return ""
	}
	return line[start+1 : end]
}

func smtpCertificate(t testing.TB, names []string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "smtpfake"},
		DNSNames:              names,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

// queuedConn makes the server's writes asynchronous, as a TCP send buffer
// does. A bare net.Pipe blocks each write until it is read, so a client that
// aborts a TLS handshake mid-flight (to send an alert) would deadlock with a
// server still writing its certificate chain.
type queuedConn struct {
	net.Conn
	queue  chan []byte
	mu     sync.Mutex
	closed bool
}

func newQueuedConn(c net.Conn) *queuedConn {
	q := &queuedConn{Conn: c, queue: make(chan []byte, 64)}
	go func() {
		defer c.Close()
		for b := range q.queue {
			if _, err := c.Write(b); err != nil {
				for range q.queue { // drain until Close
				}
				return
			}
		}
	}()
	return q
}

func (q *queuedConn) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, net.ErrClosed
	}
	q.queue <- append([]byte(nil), p...)
	return len(p), nil
}

// Close flushes queued writes, then closes the connection.
func (q *queuedConn) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		close(q.queue)
	}
	return nil
}

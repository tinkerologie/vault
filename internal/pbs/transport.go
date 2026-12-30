package pbs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
)

const (
	// connectTimeout bounds the start of a session. PBS can wait for a lock on
	// the group before it answers.
	connectTimeout = 2 * time.Minute
	// A session is pinged when nothing arrives for this long. The pings keep a
	// router from forgetting a connection that is idle between two items, and
	// find a server that is gone.
	pingInterval = 30 * time.Second
	pingTimeout  = time.Minute
)

// newTLSConfig is the trust decision for every connection to the server.
func newTLSConfig(host, fingerprint string) (*tls.Config, error) {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if fingerprint == "" {
		return cfg, nil
	}
	want, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(fingerprint), ":", ""))
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("the certificate fingerprint must be a SHA-256 fingerprint of 64 hexadecimal digits")
	}
	// The fingerprint replaces the check of the authorities and the host name.
	cfg.InsecureSkipVerify = true // #nosec G402 -- VerifyConnection pins the certificate
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		got := sha256.Sum256(cs.PeerCertificates[0].Raw)
		if !bytes.Equal(got[:], want) {
			return &CertificateError{Presented: formatFingerprint(got), Pinned: true, reason: "it does not match the configured fingerprint"}
		}
		return nil
	}
	return cfg, nil
}

func formatFingerprint(sum [sha256.Size]byte) string {
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = hex.EncodeToString([]byte{b})
	}
	return strings.Join(parts, ":")
}

// connectionError turns a failed certificate check into a CertificateError.
func connectionError(err error) error {
	var verify *tls.CertificateVerificationError
	if errors.As(err, &verify) && len(verify.UnverifiedCertificates) > 0 {
		return &CertificateError{Presented: formatFingerprint(sha256.Sum256(verify.UnverifiedCertificates[0].Raw)), reason: verify.Err.Error()}
	}
	return fmt.Errorf("connecting to Proxmox Backup Server: %w", err)
}

// session is one upgraded connection: HTTP/2 requests over a socket that
// started as HTTP/1.1. The server ends the backup or the reader when the
// connection closes. It is safe for concurrent use.
type session struct {
	conn *http.ClientConn
	host string
}

// openSession connects and upgrades to one of the two PBS session protocols.
// ctx covers the start only.
func (c *Client) openSession(ctx context.Context, path, protocol string, ref Ref, missing error) (*session, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	raw, err := (&tls.Dialer{Config: c.tls}).DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, connectionError(err)
	}
	s, err := c.upgrade(ctx, raw, path, protocol, ref, missing)
	if err != nil {
		_ = raw.Close()
		if ctxErr := context.Cause(ctx); ctxErr != nil {
			return nil, fmt.Errorf("starting the session: %w", ctxErr)
		}
		return nil, err
	}
	return s, nil
}

func (c *Client) upgrade(ctx context.Context, raw net.Conn, path, protocol string, ref Ref, missing error) (*session, error) {
	// Closing the connection is the only way to interrupt the exchange below.
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()

	q := ref.query()
	q.Set("store", c.datastore)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+c.addr+"/api2/json/"+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", protocol)
	if err := c.authorize(ctx, req.Header); err != nil {
		return nil, err
	}
	if err := req.Write(raw); err != nil {
		return nil, connectionError(err)
	}
	br := bufio.NewReader(raw)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, connectionError(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		return nil, serverError(resp, missing)
	}

	// From here on the socket speaks HTTP/2. Go's transport calls that
	// "unencrypted HTTP/2" because the TLS layer is not its own.
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{
		Protocols:          protocols,
		DisableCompression: true,
		HTTP2:              &http.HTTP2Config{SendPingTimeout: pingInterval, PingTimeout: pingTimeout},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return &upgradedConn{Conn: raw, r: br}, nil
		},
	}
	conn, err := transport.NewClientConn(ctx, "http", c.addr)
	if err != nil {
		return nil, connectionError(err)
	}
	if !stop() {
		_ = conn.Close()
		return nil, context.Cause(ctx)
	}
	return &session{conn: conn, host: c.addr}, nil
}

// upgradedConn first returns what was read ahead with the HTTP/1.1 answer.
type upgradedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *upgradedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (s *session) close() { _ = s.conn.Close() }

// do sends one request and returns the open answer. Every byte of a session
// passes through here, so a bandwidth limit belongs around body and Body.
func (s *session) do(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, missing error) (*http.Response, error) {
	target := "http://" + s.host + "/" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := s.conn.RoundTrip(req)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("the connection to Proxmox Backup Server failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, serverError(resp, missing)
	}
	return resp, nil
}

// post sends a request whose answer is a small JSON value, or nothing.
func (s *session) post(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, out any) error {
	resp, err := s.do(ctx, method, path, query, body, contentType, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := bounded.ReadAll(resp.Body, 1<<20)
	if err != nil {
		return fmt.Errorf("reading the answer of Proxmox Backup Server: %w", err)
	}
	if out == nil {
		return nil
	}
	envelope := struct {
		Data any `json:"data"`
	}{out}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("reading the answer of Proxmox Backup Server: %w", err)
	}
	return nil
}

// get downloads one object of at most limit bytes.
func (s *session) get(ctx context.Context, path string, query url.Values, limit int64, missing error) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, path, query, nil, "", missing)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := bounded.ReadAll(resp.Body, limit)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("downloading from Proxmox Backup Server: %w", err)
	}
	return raw, nil
}

// Package outbound is the one HTTP (and raw TCP) client Vault uses to reach
// third-party services such as Notification Channels and Dead Man's Switch
// monitors. It enforces the two-tier SSRF policy from ADR 0015:
//
//   - The fixed SaaS tier (Discord, Slack, Pushover, Telegram) only talks
//     https:// to a strict list of canonical host names.
//   - The user endpoint tier (ntfy, Gotify, Generic Webhook, SMTP, Dead Man's
//     Switch) talks to any host the operator names, but every resolved address
//     is checked at connect time: loopback, link-local, cloud metadata,
//     unspecified, broadcast and multicast addresses are always refused;
//     private LAN addresses (RFC 1918, Tailscale CGNAT, IPv6 ULA) are allowed
//     over plain http; public addresses require https.
//
// Both tiers ignore proxy environment variables, never follow redirects, cap
// response bodies and strip URLs from errors so tokens embedded in webhook
// paths or query strings never reach logs, the UI or diagnostics.
package outbound

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

// DefaultTimeout bounds one outbound request, connection to last byte.
const DefaultTimeout = 10 * time.Second

// MaxResponseBytes is the most of a response body the client reads.
const MaxResponseBytes = 4 << 10

var (
	// ErrBlockedAddress reports a destination that resolves only to addresses
	// Vault never connects to, such as loopback or cloud metadata.
	ErrBlockedAddress = errors.New("destination resolves to a loopback, link-local, metadata or multicast address, which Vault does not contact")
	// ErrPlaintextPublic reports plain http (or unencrypted SMTP) to a host
	// outside the private LAN.
	ErrPlaintextPublic = errors.New("unencrypted connections are allowed only to private LAN addresses; use https")
	// ErrSchemeNotAllowed reports a URL scheme the tier does not accept.
	ErrSchemeNotAllowed = errors.New("URL scheme is not allowed")
	// ErrHostNotAllowed reports a fixed SaaS URL outside its canonical hosts.
	ErrHostNotAllowed = errors.New("URL host is not an allowed service host")
	// ErrUserinfo reports a URL with an inline login.
	ErrUserinfo = errors.New("URL must not contain a user name or password")
	// ErrRedirect reports a redirect response, which is never followed.
	ErrRedirect = errors.New("endpoint answered with a redirect, which Vault does not follow")
)

// StatusError reports an HTTP error status (4xx or 5xx).
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("endpoint returned HTTP %d", e.Code)
}

// AddrClass is how the transport treats an IP address.
type AddrClass int

const (
	// AddrBlocked addresses are never contacted.
	AddrBlocked AddrClass = iota
	// AddrPrivate addresses are on the private LAN; plain http is allowed.
	AddrPrivate
	// AddrPublic addresses require an encrypted connection.
	AddrPublic
)

func (c AddrClass) String() string {
	switch c {
	case AddrBlocked:
		return "blocked"
	case AddrPrivate:
		return "private"
	case AddrPublic:
		return "public"
	default:
		return "unknown"
	}
}

var (
	// AWS publishes its instance metadata service at this IPv6 address, inside
	// the ULA range that is otherwise treated as private.
	awsMetadataV6 = netip.MustParseAddr("fd00:ec2::254")
	// "This network" (RFC 1122): 0.0.0.0/8 is never a valid destination.
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	// Tailscale and other carrier-grade NAT overlays (RFC 6598).
	cgnat     = netip.MustParsePrefix("100.64.0.0/10")
	broadcast = netip.MustParseAddr("255.255.255.255")
	// Inside 100.64/10 but not a LAN peer: Tailscale's local service
	// (Quad100) and Alibaba Cloud's instance metadata.
	blockedCGNAT = []netip.Addr{netip.MustParseAddr("100.100.100.100"), netip.MustParseAddr("100.100.100.200")}

	// IPv6 forms that carry an IPv4 address (RFC 6052, 4291, 3056, 7915).
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	v4Compatible   = netip.MustParsePrefix("::/96")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	siit           = netip.MustParsePrefix("::ffff:0:0:0/96")
)

// Classify reports how the transport treats ip. An IPv6 address that embeds
// an IPv4 address (NAT64, IPv4-compatible, 6to4, SIIT) is judged by the
// IPv4 address, since a translator or tunnel may deliver it there.
func Classify(ip netip.Addr) AddrClass {
	ip = ip.Unmap()
	switch {
	case !ip.IsValid(), ip.IsUnspecified(), ip.IsLoopback(),
		ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast(), ip.IsInterfaceLocalMulticast(),
		ip.IsMulticast(), ip == broadcast, ip == awsMetadataV6, thisNetwork.Contains(ip),
		slices.Contains(blockedCGNAT, ip):
		return AddrBlocked
	}
	if embedded := embeddedIPv4(ip); len(embedded) > 0 {
		class := AddrPublic
		for _, v4 := range embedded {
			class = min(class, Classify(v4))
		}
		return class
	}
	switch {
	case ip.IsPrivate(), cgnat.Contains(ip):
		return AddrPrivate
	default:
		return AddrPublic
	}
}

// embeddedIPv4 returns the IPv4 addresses an IPv6 address may stand for.
// The local-use NAT64 prefix may embed at either of two offsets, so both are
// returned and the strictest class wins.
func embeddedIPv4(ip netip.Addr) []netip.Addr {
	if !ip.Is6() {
		return nil
	}
	b := ip.As16()
	last := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	switch {
	case nat64WellKnown.Contains(ip), v4Compatible.Contains(ip), siit.Contains(ip):
		return []netip.Addr{last}
	case nat64Local.Contains(ip):
		return []netip.Addr{netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]}), last}
	case sixToFour.Contains(ip):
		return []netip.Addr{netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})}
	}
	return nil
}

// Resolver looks up a host's addresses. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// DialFunc opens a connection to a checked "ip:port" address.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Options tune a Client. The zero value is production behaviour; tests inject
// a resolver and dialer (see outboundtest) without bypassing the checks.
type Options struct {
	// Timeout bounds each request. Zero means DefaultTimeout.
	Timeout time.Duration
	// Resolver replaces the system resolver.
	Resolver Resolver
	// Dial replaces the system dialer. It receives only addresses that have
	// passed the policy check.
	Dial DialFunc
	// TLSConfig replaces the default TLS settings.
	TLSConfig *tls.Config
	// HostNetworks replaces the networks treated as this server itself. Nil
	// reads the live interface list on every dial (see HostNetworks).
	HostNetworks func() []netip.Prefix
}

// Response is a completed request with its body already read (and capped).
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// Client sends requests under one tier's policy.
type Client struct {
	saasHosts map[string]bool // nil for the user endpoint tier
	timeout   time.Duration
	resolver  Resolver
	dial      DialFunc
	hostNets  func() []netip.Prefix
	secure    *http.Client
	plain     *http.Client
}

// NewSaaS returns a fixed SaaS tier client that only reaches the given host
// names over https.
func NewSaaS(hosts []string, opts Options) *Client {
	c := newClient(opts)
	c.saasHosts = make(map[string]bool, len(hosts))
	for _, h := range hosts {
		c.saasHosts[strings.ToLower(h)] = true
	}
	return c
}

// NewEndpoint returns a user endpoint tier client.
func NewEndpoint(opts Options) *Client {
	return newClient(opts)
}

func newClient(opts Options) *Client {
	c := &Client{timeout: opts.Timeout, resolver: opts.Resolver, dial: opts.Dial, hostNets: opts.HostNetworks}
	if c.hostNets == nil {
		c.hostNets = HostNetworks
	}
	if c.timeout <= 0 {
		c.timeout = DefaultTimeout
	}
	if c.resolver == nil {
		c.resolver = net.DefaultResolver
	}
	c.secure = c.httpClient(false, opts.TLSConfig)
	c.plain = c.httpClient(true, opts.TLSConfig)
	return c
}

func (c *Client) httpClient(plaintext bool, tlsConfig *tls.Config) *http.Client {
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		tlsConfig = tlsConfig.Clone()
	}
	transport := &http.Transport{
		// Never use HTTP(S)_PROXY: a proxy would make the connection, so the
		// address checks below would test the proxy instead of the target.
		Proxy:                 nil,
		DialContext:           c.DialContext(plaintext),
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   c.timeout,
		ResponseHeaderTimeout: c.timeout,
		ForceAttemptHTTP2:     true,
		// Alerts are rare; keeping idle connections would only hold sockets
		// and goroutines open between them.
		DisableKeepAlives: true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   c.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// CheckURL validates raw against the tier's static rules: scheme, inline
// login, SaaS host allowlist, and literal IP addresses. Host names are checked
// again at connect time, after resolution.
func (c *Client) CheckURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("URL is not valid")
	}
	return c.checkURL(u)
}

func (c *Client) checkURL(u *url.URL) error {
	scheme := strings.ToLower(u.Scheme)
	if u.User != nil {
		return ErrUserinfo
	}
	if u.Hostname() == "" {
		return errors.New("URL must include a host")
	}
	if c.saasHosts != nil {
		if scheme != "https" {
			return fmt.Errorf("%w: use https", ErrSchemeNotAllowed)
		}
		if !c.saasHosts[strings.ToLower(u.Hostname())] || (u.Port() != "" && u.Port() != "443") {
			return ErrHostNotAllowed
		}
		return nil
	}
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("%w: use http or https", ErrSchemeNotAllowed)
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return c.checkAddr(ip, scheme == "http")
	}
	return nil
}

func checkAddr(ip netip.Addr, plaintext bool) error {
	switch Classify(ip) {
	case AddrBlocked:
		return ErrBlockedAddress
	case AddrPublic:
		if plaintext {
			return ErrPlaintextPublic
		}
	}
	return nil
}

// IsPlaintext reports whether raw is a plain http URL, for the UI's
// unencrypted LAN warning.
func IsPlaintext(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Scheme, "http")
}

// Do sends req and returns its response with the body read and capped at
// MaxResponseBytes. A redirect or an HTTP error status returns both the
// response and an error. Errors never contain the request URL.
func (c *Client) Do(req *http.Request) (*Response, error) {
	if err := c.checkURL(req.URL); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(req.Context(), c.timeout)
	defer cancel()
	client := c.secure
	if strings.EqualFold(req.URL.Scheme, "http") {
		client = c.plain
	}
	// The URL was checked above and every resolved address is checked again
	// at connect time by DialContext, so the request cannot reach a host the
	// policy refuses.
	resp, err := client.Do(req.WithContext(ctx)) // #nosec G107,G704 -- destination validated by checkURL and the dial-time address policy
	if err != nil {
		return nil, Sanitize(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	if err != nil {
		return nil, Sanitize(fmt.Errorf("read response: %w", err))
	}
	out := &Response{StatusCode: resp.StatusCode, Header: resp.Header, Body: body}
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return out, ErrRedirect
	case resp.StatusCode >= 400:
		return out, &StatusError{Code: resp.StatusCode}
	}
	return out, nil
}

// DialContext returns a dialer that applies the address policy to every
// resolved address before connecting. plaintext marks a connection that will
// not be encrypted, which is allowed only to private LAN addresses. SMTP
// clients use it directly.
func (c *Client) DialContext(plaintext bool) DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("dial: %w", err)
		}
		var addrs []netip.Addr
		if ip, perr := netip.ParseAddr(host); perr == nil {
			addrs = []netip.Addr{ip}
		} else {
			addrs, err = c.resolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("resolve host: %w", err)
			}
		}
		lastErr := ErrBlockedAddress
		for _, ip := range addrs {
			if err := c.checkAddr(ip, plaintext); err != nil {
				lastErr = err
				continue
			}
			target := net.JoinHostPort(ip.Unmap().String(), port)
			conn, err := c.dialChecked(ctx, network, target, plaintext)
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func (c *Client) dialChecked(ctx context.Context, network, address string, plaintext bool) (net.Conn, error) {
	if c.dial != nil {
		return c.dial(ctx, network, address)
	}
	d := &net.Dialer{
		Timeout: c.timeout,
		// Belt and braces: re-check the exact socket address at connect time.
		Control: func(network, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("dial address %q is not an IP address and port", address)
			}
			return c.checkAddr(ap.Addr(), plaintext)
		},
	}
	return d.DialContext(ctx, network, address)
}

// CheckDialAddress applies the address policy, including this server's own
// networks, to an "ip:port" socket address. Clients that dial without the
// transport (raw TCP providers) call it before connecting.
func CheckDialAddress(_, address string, plaintext bool) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("dial address %q is not an IP address and port", address)
	}
	return (&Client{hostNets: HostNetworks}).checkAddr(ap.Addr(), plaintext)
}

// checkAddr applies Classify, then refuses this server's own addresses and
// its Docker bridge networks: reaching them would turn an alert into a
// request to Vault's own host or its containers' private network.
func (c *Client) checkAddr(ip netip.Addr, plaintext bool) error {
	if err := checkAddr(ip, plaintext); err != nil {
		return err
	}
	ip = ip.Unmap()
	for _, p := range c.hostNets() {
		if p.Contains(ip) {
			return fmt.Errorf("%w: it belongs to this server", ErrBlockedAddress)
		}
	}
	return nil
}

// HostNetworks returns this server's own interface addresses and the
// subnets of its Docker bridges (docker0 and br-*). The list is read on each
// call so networks created after start-up are covered.
func HostNetworks() []netip.Prefix {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		out = append(out, hostPrefixes(iface.Name, addrs)...)
	}
	return out
}

// hostPrefixes turns one interface's addresses into blocked prefixes: the
// address itself, or the whole subnet for a Docker bridge.
func hostPrefixes(name string, addrs []net.Addr) []netip.Prefix {
	bridge := name == "docker0" || strings.HasPrefix(name, "br-")
	var out []netip.Prefix
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		bits := ip.BitLen()
		if bridge {
			ones, _ := n.Mask.Size()
			if ip.Is4() && ones > 32 {
				ones -= 96
			}
			bits = ones
		}
		if p, err := ip.Prefix(bits); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// Sanitize removes the URL from a *url.Error (or anything carrying one) so a
// token in a webhook path or query string cannot leak through an error
// message. The returned error keeps the inner error chain for errors.Is.
func Sanitize(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return &requestError{op: ue.Op, err: innerOrGeneric(ue.Err)}
	}
	var carrier interface {
		error
		URL() string
	}
	if errors.As(err, &carrier) {
		return &requestError{op: "request", err: innerOrGeneric(errors.Unwrap(carrier))}
	}
	return err
}

func innerOrGeneric(err error) error {
	if err == nil {
		return errors.New("unknown error")
	}
	return err
}

type requestError struct {
	op  string
	err error
}

func (e *requestError) Error() string {
	return strings.ToLower(e.op) + " request failed: " + e.err.Error()
}

func (e *requestError) Unwrap() error { return e.err }

// Redact replaces every non-trivial secret in err's message with a marker,
// keeping the error chain. Providers pass the secrets they sent so an echoed
// token in a provider's error body cannot leak either.
func Redact(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	changed := false
	for _, s := range secrets {
		if len(s) < 4 || !strings.Contains(msg, s) {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[redacted]")
		changed = true
	}
	if !changed {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

package outbound_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want outbound.AddrClass
	}{
		{"127.0.0.1", outbound.AddrBlocked},
		{"127.8.9.10", outbound.AddrBlocked},
		{"::1", outbound.AddrBlocked},
		{"::ffff:127.0.0.1", outbound.AddrBlocked},
		{"169.254.169.254", outbound.AddrBlocked},
		{"169.254.10.1", outbound.AddrBlocked},
		{"fe80::1", outbound.AddrBlocked},
		{"fd00:ec2::254", outbound.AddrBlocked},
		{"0.0.0.0", outbound.AddrBlocked},
		{"0.1.2.3", outbound.AddrBlocked},
		{"::", outbound.AddrBlocked},
		{"224.0.0.1", outbound.AddrBlocked},
		{"239.255.255.250", outbound.AddrBlocked},
		{"ff02::1", outbound.AddrBlocked},
		{"255.255.255.255", outbound.AddrBlocked},
		{"10.0.0.1", outbound.AddrPrivate},
		{"172.16.5.4", outbound.AddrPrivate},
		{"172.31.255.254", outbound.AddrPrivate},
		{"192.168.1.20", outbound.AddrPrivate},
		{"::ffff:192.168.1.20", outbound.AddrPrivate},
		{"100.64.0.1", outbound.AddrPrivate},
		{"100.127.255.254", outbound.AddrPrivate},
		{"fd7a:115c:a1e0::1", outbound.AddrPrivate},
		{"8.8.8.8", outbound.AddrPublic},
		{"172.32.0.1", outbound.AddrPublic},
		{"100.128.0.1", outbound.AddrPublic},
		{"2606:4700::1111", outbound.AddrPublic},
		// Tailscale Quad100 and Alibaba Cloud metadata sit inside 100.64/10.
		{"100.100.100.100", outbound.AddrBlocked},
		{"100.100.100.200", outbound.AddrBlocked},
		// IPv6 forms that carry an IPv4 address are judged by that address.
		{"64:ff9b::7f00:1", outbound.AddrBlocked},
		{"64:ff9b::a9fe:a9fe", outbound.AddrBlocked},
		{"64:ff9b::808:808", outbound.AddrPublic},
		{"64:ff9b::c0a8:114", outbound.AddrPrivate},
		{"64:ff9b:1:7f00:1::", outbound.AddrBlocked},
		{"64:ff9b:1::7f00:1", outbound.AddrBlocked},
		{"::7f00:1", outbound.AddrBlocked},
		{"::a9fe:a9fe", outbound.AddrBlocked},
		{"2002:a9fe:a9fe::1", outbound.AddrBlocked},
		{"2002:7f00:1::1", outbound.AddrBlocked},
		{"2002:808:808::1", outbound.AddrPublic},
		{"::ffff:0:7f00:1", outbound.AddrBlocked},
		{"::ffff:0:a9fe:a9fe", outbound.AddrBlocked},
	} {
		got := outbound.Classify(netip.MustParseAddr(tc.addr))
		if got != tc.want {
			t.Errorf("Classify(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func okHandler(hits *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "ok")
	})
}

func get(t *testing.T, c *outbound.Client, raw string) (*outbound.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(req)
}

func TestEndpointAllowsPlainHTTPOnPrivateLAN(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"ntfy.lan": "192.168.1.20", "tail.net": "100.100.1.2"})
	c := outbound.NewEndpoint(srv.Options())
	for _, raw := range []string{"http://ntfy.lan/topic", "http://tail.net:8080/x", "http://192.168.1.20/literal"} {
		resp, err := get(t, c, raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if resp.StatusCode != http.StatusOK || string(resp.Body) != "ok" {
			t.Fatalf("%s: got %d %q", raw, resp.StatusCode, resp.Body)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("server saw %d requests, want 3", hits.Load())
	}
}

func TestEndpointRequiresHTTPSForPublicHosts(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"example.com": "93.184.216.34"})
	c := outbound.NewEndpoint(srv.Options())
	if _, err := get(t, c, "http://example.com/hook"); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Fatalf("plain http to a public host: err = %v, want ErrPlaintextPublic", err)
	}
	if _, err := get(t, c, "http://8.8.8.8/hook"); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Fatalf("plain http to a public literal: err = %v, want ErrPlaintextPublic", err)
	}
	if hits.Load() != 0 {
		t.Fatal("a refused plaintext request reached the server")
	}
	resp, err := get(t, c, "https://example.com/hook")
	if err != nil {
		t.Fatalf("https to a public host: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestEndpointBlocksLoopbackLinkLocalMetadataAndMulticast(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{
		"loop.test":      "127.0.0.1",
		"meta.test":      "169.254.169.254",
		"v6meta.test":    "fd00:ec2::254",
		"linklocal.test": "fe80::1",
		"multi.test":     "224.0.0.251",
	})
	c := outbound.NewEndpoint(srv.Options())
	for _, raw := range []string{
		"https://loop.test/", "http://loop.test/", "https://meta.test/latest/meta-data",
		"https://v6meta.test/", "https://linklocal.test/", "https://multi.test/",
		"http://127.0.0.1/", "https://[::1]/", "http://169.254.169.254/",
	} {
		if _, err := get(t, c, raw); !errors.Is(err, outbound.ErrBlockedAddress) {
			t.Errorf("%s: err = %v, want ErrBlockedAddress", raw, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked requests reached the server %d times", hits.Load())
	}
}

func TestEndpointSkipsBlockedRecordsInMixedAnswer(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"mixed.lan": "169.254.169.254,192.168.1.30"})
	resp, err := get(t, outbound.NewEndpoint(srv.Options()), "http://mixed.lan/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := srv.Dialled(); len(got) != 1 || !strings.HasPrefix(got[0], "192.168.1.30:") {
		t.Fatalf("dialled %v, want only the private address", got)
	}
}

func TestEndpointRejectsBadURLs(t *testing.T) {
	c := outbound.NewEndpoint(outbound.Options{})
	for _, raw := range []string{"ftp://host/x", "file:///etc/passwd", "https://user:pw@host/x", "https:///nohost", "gopher://x"} {
		if err := c.CheckURL(raw); err == nil {
			t.Errorf("CheckURL(%q) accepted", raw)
		}
	}
	for _, raw := range []string{"https://ntfy.sh/topic", "http://192.168.1.5:8080/x", "http://nas.local/x"} {
		if err := c.CheckURL(raw); err != nil {
			t.Errorf("CheckURL(%q) = %v", raw, err)
		}
	}
	if err := c.CheckURL("http://8.8.8.8/x"); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Errorf("CheckURL public plaintext literal = %v", err)
	}
	if err := c.CheckURL("https://127.0.0.1/x"); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Errorf("CheckURL loopback literal = %v", err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var followed atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/target", http.StatusFound)
	})
	mux.HandleFunc("/target", func(http.ResponseWriter, *http.Request) { followed.Add(1) })
	srv := outboundtest.New(t, mux, map[string]string{"hook.lan": "10.1.1.1"})
	resp, err := get(t, outbound.NewEndpoint(srv.Options()), "http://hook.lan/start")
	if !errors.Is(err, outbound.ErrRedirect) {
		t.Fatalf("err = %v, want ErrRedirect", err)
	}
	if resp == nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("resp = %+v, want the 302 response", resp)
	}
	if followed.Load() != 0 {
		t.Fatal("redirect target was requested")
	}
}

func TestResponseBodyIsCapped(t *testing.T) {
	big := strings.Repeat("x", 3*outbound.MaxResponseBytes)
	srv := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, big)
	}), map[string]string{"big.lan": "10.0.0.9"})
	resp, err := get(t, outbound.NewEndpoint(srv.Options()), "http://big.lan/")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Body) != outbound.MaxResponseBytes {
		t.Fatalf("body = %d bytes, want %d", len(resp.Body), outbound.MaxResponseBytes)
	}
}

func TestStatusErrorKeepsResponse(t *testing.T) {
	srv := outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"bad token"}`)
	}), map[string]string{"api.lan": "10.0.0.2"})
	resp, err := get(t, outbound.NewEndpoint(srv.Options()), "http://api.lan/")
	var se *outbound.StatusError
	if !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("err = %v, want StatusError 401", err)
	}
	if resp == nil || !strings.Contains(string(resp.Body), "bad token") {
		t.Fatalf("response body not returned with the status error: %+v", resp)
	}
}

func TestTimeoutIsEnforced(t *testing.T) {
	release := make(chan struct{})
	srv := outboundtest.New(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}), map[string]string{"slow.lan": "10.0.0.3"})
	defer close(release)
	opts := srv.Options()
	opts.Timeout = 50 * time.Millisecond
	_, err := get(t, outbound.NewEndpoint(opts), "http://slow.lan/")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestErrorsNeverCarryTheURL(t *testing.T) {
	const token = "s3cr3t-T0KEN-path"
	opts := outbound.Options{
		Resolver: outboundtest.StaticResolver{"down.lan": {netip.MustParseAddr("10.9.9.9")}},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		},
	}
	_, err := get(t, outbound.NewEndpoint(opts), "http://down.lan/hook/"+token+"?key="+token)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "down.lan/hook") {
		t.Fatalf("error leaks the URL: %v", err)
	}
	var ue interface{ URL() string }
	if errors.As(err, &ue) {
		t.Fatal("error still exposes the URL")
	}
}

func TestSanitize(t *testing.T) {
	if outbound.Sanitize(nil) != nil {
		t.Fatal("Sanitize(nil) != nil")
	}
	inner := errors.New("dial tcp 10.0.0.1:443: connect: connection refused")
	got := outbound.Sanitize(&urlError{op: "Post", url: "https://discord.com/api/webhooks/1/tok", err: inner})
	if strings.Contains(got.Error(), "webhooks") || !errors.Is(got, inner) {
		t.Fatalf("Sanitize = %v", got)
	}
	plain := errors.New("plain")
	if outbound.Sanitize(plain) != plain {
		t.Fatal("an error without a URL should pass through")
	}
}

func TestRedact(t *testing.T) {
	err := errors.New("telegram said: bot123:ABC is invalid for https://x/bot123:ABC")
	got := outbound.Redact(err, "bot123:ABC", "", "zz")
	if strings.Contains(got.Error(), "bot123:ABC") {
		t.Fatalf("Redact left the secret: %v", got)
	}
	if outbound.Redact(nil, "a") != nil {
		t.Fatal("Redact(nil) != nil")
	}
	if !errors.Is(outbound.Redact(outbound.ErrRedirect, "x"), outbound.ErrRedirect) {
		t.Fatal("Redact must keep the error chain")
	}
}

// urlError mimics *url.Error without importing net/url into the assertion.
type urlError struct {
	op, url string
	err     error
}

func (e *urlError) Error() string { return e.op + " " + e.url + ": " + e.err.Error() }
func (e *urlError) Unwrap() error { return e.err }
func (e *urlError) URL() string   { return e.url }

func TestSaaSTier(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"discord.com": "162.159.128.233", "evil.example": "203.0.113.9"})
	c := outbound.NewSaaS([]string{"discord.com", "discordapp.com"}, srv.Options())
	if _, err := get(t, c, "https://discord.com/api/webhooks/1/x"); err != nil {
		t.Fatalf("allowed host: %v", err)
	}
	if _, err := get(t, c, "https://DISCORD.com/api/webhooks/1/x"); err != nil {
		t.Fatalf("host case must not matter: %v", err)
	}
	for raw, want := range map[string]error{
		"http://discord.com/api/webhooks/1/x":      outbound.ErrSchemeNotAllowed,
		"https://evil.example/api/webhooks/1/x":    outbound.ErrHostNotAllowed,
		"https://discord.com.evil.example/x":       outbound.ErrHostNotAllowed,
		"https://discord.com:8443/api/webhooks/1/": outbound.ErrHostNotAllowed,
		"https://u:p@discord.com/api/webhooks/1/x": outbound.ErrUserinfo,
	} {
		if _, err := get(t, c, raw); !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", raw, err, want)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("server saw %d requests, want 2", hits.Load())
	}
}

func TestSaaSTierStillBlocksInternalAddresses(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"discord.com": "127.0.0.1"})
	if _, err := get(t, outbound.NewSaaS([]string{"discord.com"}, srv.Options()), "https://discord.com/x"); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Fatalf("err = %v, want ErrBlockedAddress", err)
	}
}

func TestProxyEnvironmentIsIgnored(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://203.0.113.50:3128")
	t.Setenv("HTTPS_PROXY", "http://203.0.113.50:3128")
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"ntfy.lan": "192.168.1.20"})
	if _, err := get(t, outbound.NewEndpoint(srv.Options()), "http://ntfy.lan/x"); err != nil {
		t.Fatal(err)
	}
	for _, addr := range srv.Dialled() {
		if strings.HasPrefix(addr, "203.0.113.50") {
			t.Fatal("request went through the proxy")
		}
	}
}

func TestDialContextForNonHTTPProtocols(t *testing.T) {
	srv := outboundtest.New(t, http.NotFoundHandler(), map[string]string{"smtp.lan": "192.168.1.25", "smtp.example": "198.51.100.7", "smtp.loop": "127.0.0.1"})
	c := outbound.NewEndpoint(srv.Options())
	ctx := context.Background()
	conn, err := c.DialContext(true)(ctx, "tcp", "smtp.lan:25")
	if err != nil {
		t.Fatalf("plaintext dial to LAN relay: %v", err)
	}
	_ = conn.Close()
	if _, err := c.DialContext(true)(ctx, "tcp", "smtp.example:25"); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Fatalf("plaintext dial to public: %v", err)
	}
	conn, err = c.DialContext(false)(ctx, "tcp", "smtp.example:465")
	if err != nil {
		t.Fatalf("TLS dial to public: %v", err)
	}
	_ = conn.Close()
	if _, err := c.DialContext(false)(ctx, "tcp", "smtp.loop:465"); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Fatalf("dial to loopback: %v", err)
	}
	if _, err := c.DialContext(false)(ctx, "tcp", "no-port"); err == nil {
		t.Fatal("dial without a port accepted")
	}
}

func TestResolverFailureIsReported(t *testing.T) {
	opts := outbound.Options{Resolver: outboundtest.StaticResolver{}}
	_, err := get(t, outbound.NewEndpoint(opts), "https://unknown.lan/")
	if err == nil || strings.Contains(err.Error(), "unknown.lan/") {
		t.Fatalf("err = %v", err)
	}
}

func TestDefaultDialerRefusesBlockedAddresses(t *testing.T) {
	// No injected resolver or dialer: the production path. A literal loopback
	// address must be refused before any socket is opened.
	c := outbound.NewEndpoint(outbound.Options{Timeout: time.Second})
	if _, err := get(t, c, "http://127.0.0.1:1/"); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Fatalf("err = %v", err)
	}
	if err := outbound.CheckDialAddress("tcp", "127.0.0.1:80", false); !errors.Is(err, outbound.ErrBlockedAddress) {
		t.Fatalf("control check loopback = %v", err)
	}
	if err := outbound.CheckDialAddress("tcp", "8.8.8.8:80", true); !errors.Is(err, outbound.ErrPlaintextPublic) {
		t.Fatalf("control check public plaintext = %v", err)
	}
	if err := outbound.CheckDialAddress("tcp", "192.168.0.1:80", true); err != nil {
		t.Fatalf("control check private plaintext = %v", err)
	}
	if err := outbound.CheckDialAddress("tcp", "bad", false); err == nil {
		t.Fatal("control check accepted a malformed address")
	}
}

func TestAddrClassString(t *testing.T) {
	for c, want := range map[outbound.AddrClass]string{outbound.AddrBlocked: "blocked", outbound.AddrPrivate: "private", outbound.AddrPublic: "public", outbound.AddrClass(99): "unknown"} {
		if c.String() != want {
			t.Errorf("%d.String() = %q", c, c.String())
		}
	}
}

func TestIsPlaintext(t *testing.T) {
	if !outbound.IsPlaintext("http://nas.lan/x") || outbound.IsPlaintext("https://nas.lan") || outbound.IsPlaintext("::bad") {
		t.Fatal("IsPlaintext misclassified")
	}
}

func TestHostPrefixes(t *testing.T) {
	ipnet := func(s string) net.Addr {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		return n
	}
	for _, tc := range []struct {
		name  string
		addrs []net.Addr
		want  []string
	}{
		{"eth0", []net.Addr{ipnet("192.168.1.20/24"), ipnet("fd12::5/64")}, []string{"192.168.1.20/32", "fd12::5/128"}},
		{"docker0", []net.Addr{ipnet("172.17.0.1/16")}, []string{"172.17.0.0/16"}},
		{"br-3f2a", []net.Addr{ipnet("172.18.0.1/16"), ipnet("fd00:d0c::1/64")}, []string{"172.18.0.0/16", "fd00:d0c::/64"}},
		{"br0", []net.Addr{ipnet("192.168.1.2/24")}, []string{"192.168.1.2/32"}},
		{"lo", []net.Addr{&net.IPAddr{IP: net.IPv4(127, 0, 0, 1)}}, nil},
		// An IPv4 bridge address reported in 16-byte form with a 16-byte mask.
		{"br-16byte", []net.Addr{&net.IPNet{IP: net.ParseIP("172.19.0.1"), Mask: net.CIDRMask(112, 128)}}, []string{"172.19.0.0/16"}},
		{"eth1", []net.Addr{&net.IPNet{IP: net.IP{1, 2, 3}, Mask: net.CIDRMask(24, 32)}}, nil},
	} {
		var got []string
		for _, p := range outbound.HostPrefixes(tc.name, tc.addrs) {
			got = append(got, p.String())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: prefixes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Vault's own address and its Docker bridges are not alert destinations:
// reaching them would be a request to Vault's host or its containers.
func TestEndpointRefusesThisServer(t *testing.T) {
	var hits atomic.Int32
	srv := outboundtest.New(t, okHandler(&hits), map[string]string{"self.lan": "192.168.1.2", "app.docker": "172.17.0.5", "ntfy.lan": "192.168.1.20"})
	opts := srv.Options()
	opts.HostNetworks = func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("192.168.1.2/32"), netip.MustParsePrefix("172.17.0.0/16")}
	}
	c := outbound.NewEndpoint(opts)
	for _, raw := range []string{"http://self.lan/x", "http://192.168.1.2/x", "https://app.docker/x", "http://[::ffff:192.168.1.2]/x"} {
		if _, err := get(t, c, raw); !errors.Is(err, outbound.ErrBlockedAddress) {
			t.Errorf("%s: err = %v, want ErrBlockedAddress", raw, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("a request to this server got through")
	}
	if _, err := get(t, c, "http://ntfy.lan/x"); err != nil {
		t.Fatalf("another LAN host: %v", err)
	}
}

func TestLiveHostNetworksCoverLoopbackAndDialCheck(t *testing.T) {
	nets := outbound.HostNetworks()
	if !slices.ContainsFunc(nets, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr("127.0.0.1")) }) {
		t.Skipf("no loopback interface listed: %v", nets)
	}
	if err := outbound.CheckDialAddress("tcp", "8.8.8.8:443", false); err != nil {
		t.Fatalf("public https dial refused: %v", err)
	}
}
